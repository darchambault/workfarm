package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// handOverProtocol is the first protocol in which a worker takes jobs from a
// dispatcher.
const handOverProtocol = 2

const (
	checkTimeout = 20 * time.Second
	specsEvery   = 5 * time.Second
)

// Worker is a paired worker as a dispatcher's runner.
type Worker struct {
	c    *Controller
	host trust.Host

	mu      sync.Mutex
	conn    *Conn
	specsAt time.Time
}

// NewWorker returns the runner for a paired worker. It connects when used.
func (c *Controller) NewWorker(h trust.Host) *Worker { return &Worker{c: c, host: h} }

// Close drops the connection.
func (w *Worker) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.drop()
}

func (w *Worker) drop() {
	if w.conn != nil {
		w.conn.Close()
		w.conn = nil
	}
}

func (w *Worker) connect(ctx context.Context) (*Conn, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn != nil {
		return w.conn, nil
	}
	h := w.host
	if saved, err := w.c.Hosts.Find(h.Name); err == nil {
		h = saved // its address may have changed
	}
	conn, err := w.c.Connect(ctx, h)
	if err != nil {
		return nil, err
	}
	if conn.Hello.Protocol < handOverProtocol {
		conn.Close()
		return nil, fmt.Errorf("it runs workfarm %s, which is too old to take jobs from the dispatcher", conn.Hello.Version)
	}
	w.conn, w.specsAt = conn, time.Time{}
	return conn, nil
}

// Check implements dispatch.Machine.
func (w *Worker) Check(ctx context.Context, held []string) (dispatch.Account, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	var acc dispatch.Account
	conn, err := w.connect(ctx)
	if err != nil {
		return acc, err
	}
	list, err := conn.Jobs.List(ctx, &wfpb.ListJobsRequest{HandedOver: true, JobIds: held})
	if err != nil {
		// A hand-over in progress has its own connection, so this one can go.
		w.Close()
		return acc, errors.New(statusMessage(err))
	}
	for _, in := range list.Jobs {
		acc.Jobs = append(acc.Jobs, reportOf(in))
	}
	if time.Since(w.specsAt) >= specsEvery {
		if st, err := wfpb.NewWorkerClient(conn.cc).Status(ctx, &wfpb.WorkerStatusRequest{}); err == nil {
			w.specsAt = time.Now()
			acc.Specs, acc.Load = specsOf(st)
		}
	}
	return acc, nil
}

func reportOf(in *wfpb.JobInfo) dispatch.Report {
	r := dispatch.Report{JobID: in.Id, Attempt: int(in.Attempt), ExitCode: int(in.ExitCode), Reason: in.Reason}
	switch in.State {
	case wfpb.JobState_JOB_STATE_FINISHED:
		r.State = dispatch.Finished
	case wfpb.JobState_JOB_STATE_FAILED:
		r.State = dispatch.Failed
	case wfpb.JobState_JOB_STATE_LOST:
		r.State = dispatch.Lost
	case wfpb.JobState_JOB_STATE_CANCELED:
		r.State = dispatch.Canceled
	default: // the worker has it, even if its workgate makes it wait
		r.State = dispatch.Running
	}
	return r
}

func specsOf(st *wfpb.WorkerStatus) (*dispatch.Specs, *dispatch.Load) {
	s := &dispatch.Specs{Version: st.Version, OS: st.Os, Arch: st.Arch, Cores: int(st.Cores), RAMTotalMB: st.RamTotalMb,
		GPUs: st.Gpus, UnityLicensed: st.UnityLicensed, Toolchains: st.Toolchains}
	for _, u := range st.Unity {
		if s.Unity == nil {
			s.Unity = map[string][]string{}
		}
		s.Unity[u.Version] = u.Modules
	}
	return s, &dispatch.Load{At: time.Now().UTC(), BusyPercent: int(st.BusyPercent), RAMFreeMB: st.RamFreeMb, DiskFreeMB: st.DiskFreeMb}
}

// Start implements dispatch.Machine: it sends the project as it is now, then
// hands the job over. It has a connection of its own, because sending can take
// minutes.
func (w *Worker) Start(ctx context.Context, j dispatch.Job) error {
	root := j.Spec.Dir
	cfg, err := project.Load(root)
	if err != nil {
		return dispatch.Refused{Err: err}
	}
	snap, src, err := w.c.snapshot(root, cfg, false)
	if err != nil {
		return dispatch.Refused{Err: fmt.Errorf("snapshot of %s: %w", root, err)}
	}
	h := w.host
	if saved, err := w.c.Hosts.Find(h.Name); err == nil {
		h = saved
	}
	conn, err := w.c.Connect(ctx, h)
	if err != nil {
		return dispatch.NotSent{Err: err}
	}
	defer conn.Close()
	if err := w.c.sendSnapshot(ctx, conn, root, snap); err != nil {
		var te *TransportError
		if errors.As(err, &te) || isTransport(err) {
			return dispatch.NotSent{Err: err}
		}
		return dispatch.Refused{Err: err}
	}
	if ctx.Err() != nil {
		return dispatch.NotSent{Err: ctx.Err()}
	}
	req := &wfpb.SubmitRequest{Snapshot: snap, Command: j.Spec.Command, JobId: j.ID, Attempt: int32(j.Attempt),
		Source: &wfpb.SourceIdentity{HostId: w.c.HostName, Path: root, Branch: src.Branch, Commit: src.Commit, Dirty: src.Dirty}}
	here := cfg.LocalResource(root) // this machine's folder; the worker has its own copy
	for _, c := range j.Spec.Claims {
		if !strings.EqualFold(c.Resource, here) {
			req.Claims = append(req.Claims, &wfpb.ResourceClaim{Resource: c.Resource, Shared: c.Shared})
		}
	}
	for _, p := range j.Spec.Pulls {
		req.Pulls = append(req.Pulls, strings.TrimSuffix(filepath.ToSlash(p), "/"))
	}
	// Not cut short by a cancel: the worker might take the job all the same.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	sub, err := conn.Jobs.Submit(sctx, req)
	if err != nil {
		if isTransport(err) || status.Code(err) == codes.Unknown {
			return errors.New(statusMessage(err))
		}
		return dispatch.Refused{Err: fmt.Errorf("%s refused the job: %s", h.Name, statusMessage(err))}
	}
	// So that attach, logs and results find it.
	w.c.saveJob(JobRecord{ID: j.ID, Host: h.Name, Root: root, Allow: sub.AllowName, Command: j.Spec.Command, Created: j.Created})
	return nil
}

// Stop implements dispatch.Machine.
func (w *Worker) Stop(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	conn, err := w.connect(ctx)
	if err != nil {
		return err
	}
	if _, err := conn.Jobs.Cancel(ctx, &wfpb.CancelJobRequest{JobId: id}); err != nil && !notFound(err) {
		return errors.New(statusMessage(err))
	}
	return nil
}

// CopyLog copies a job's output from the worker that has it, following it
// until the job ends.
func (c *Controller) CopyLog(ctx context.Context, h trust.Host, id string, out io.Writer) error {
	conn, err := c.Connect(ctx, h)
	if err != nil {
		return err
	}
	defer conn.Close()
	stream, err := conn.Jobs.Attach(ctx, &wfpb.AttachRequest{JobId: id})
	if err != nil {
		return errors.New(statusMessage(err))
	}
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errors.New(statusMessage(err))
		}
		switch e := ev.Event.(type) {
		case *wfpb.AttachEvent_Output:
			if _, err := out.Write(e.Output); err != nil {
				return err
			}
		case *wfpb.AttachEvent_End:
			return nil
		}
	}
}
