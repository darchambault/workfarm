package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/jobs"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// JobRecord is the controller's own note of a job it submitted, so that
// attach, logs, cancel and results know which worker holds it and which
// project its results belong in. Stored as <home>/jobs/<id>.json.
type JobRecord struct {
	ID      string    `json:"id"`
	Host    string    `json:"host"`
	Root    string    `json:"root"`
	Allow   string    `json:"allow"`
	Command []string  `json:"command"`
	Created time.Time `json:"created"`
}

func (c *Controller) jobsDir() string { return filepath.Join(c.Home, "jobs") }

func (c *Controller) saveJob(r JobRecord) {
	if err := fsutil.WriteJSON(filepath.Join(c.jobsDir(), r.ID+".json"), r); err != nil {
		c.say("warning: could not record job %s locally: %v", r.ID, err)
	}
}

// ErrAmbiguousJob is returned when a short job id matches several jobs.
var ErrAmbiguousJob = errors.New("ambiguous job id")

// JobRef names a job on a worker.
type JobRef struct {
	ID   string
	Host trust.Host
	Root string // project the job came from, if this controller knows it
}

// ResolveJob finds a job by its full id or by a unique ending of it, such as
// the six characters after the last dash. host, if given, names the worker
// for a job this controller has no record of.
func (c *Controller) ResolveJob(arg, host string) (JobRef, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return JobRef{}, errors.New("give a job id")
	}
	var matches []JobRecord
	entries, _ := os.ReadDir(c.jobsDir())
	for _, e := range entries {
		id := strings.TrimSuffix(e.Name(), ".json")
		if !jobs.ValidID(id) || !(id == arg || strings.HasSuffix(id, arg) || strings.HasPrefix(id, arg)) {
			continue
		}
		var r JobRecord
		if fsutil.ReadJSON(filepath.Join(c.jobsDir(), e.Name()), &r) != nil {
			continue
		}
		if host != "" && !strings.EqualFold(r.Host, host) {
			continue
		}
		if id == arg {
			matches = []JobRecord{r}
			break
		}
		matches = append(matches, r)
	}
	switch {
	case len(matches) == 1:
		h, err := c.Hosts.Find(matches[0].Host)
		if err != nil {
			return JobRef{}, fmt.Errorf("job %s ran on %s: %w", matches[0].ID, matches[0].Host, err)
		}
		return JobRef{ID: matches[0].ID, Host: h, Root: matches[0].Root}, nil
	case len(matches) > 1:
		var ids []string
		for _, m := range matches {
			ids = append(ids, m.ID)
		}
		sort.Strings(ids)
		return JobRef{}, fmt.Errorf("%w %q: it matches %s", ErrAmbiguousJob, arg, strings.Join(ids, ", "))
	}
	// Not submitted from here (or the record is gone): take it as a full id.
	if !jobs.ValidID(arg) {
		return JobRef{}, fmt.Errorf("no job %q in this controller's records; give the full id, and --host if several workers are paired", arg)
	}
	h, err := c.Hosts.Find(host)
	if err != nil {
		return JobRef{}, err
	}
	return JobRef{ID: arg, Host: h}, nil
}

// connectJob connects to the job's worker, wrapping failures as transport
// errors.
func (c *Controller) connectJob(ctx context.Context, ref JobRef) (*Conn, error) {
	return c.Connect(ctx, ref.Host)
}

func notFound(err error) bool { return status.Code(err) == codes.NotFound }

func (c *Controller) rpcErr(ref JobRef, what string, err error) error {
	if isTransport(err) {
		return &TransportError{fmt.Errorf("%s: lost the connection to %s: %w", what, ref.Host.Name, err)}
	}
	if notFound(err) {
		return fmt.Errorf("%s has no job %s of this controller's", ref.Host.Name, ref.ID)
	}
	return fmt.Errorf("%s: %s", what, statusMessage(err))
}

// projectRoot is where a job's results go: the project it came from, else
// the project around the working directory.
func projectRoot(ref JobRef) (string, error) {
	if ref.Root != "" {
		if _, err := os.Stat(ref.Root); err == nil {
			return ref.Root, nil
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return FindRoot(wd)
}

// Attach replays a job's log from the start, follows it to the end, then
// pulls its results like run does.
func (c *Controller) Attach(ctx context.Context, ref JobRef) (*RunResult, error) {
	conn, err := c.connectJob(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	res := &RunResult{JobID: ref.ID, Host: ref.Host.Name}
	root, rootErr := projectRoot(ref)
	end, err := c.follow(ctx, conn, ref.ID, c.logFile(root, rootErr, ref))
	if err != nil {
		if isTransport(err) || ctx.Err() != nil {
			return res, &TransportError{fmt.Errorf("lost the connection to %s; job %s keeps running there: %w", ref.Host.Name, ref.ID, err)}
		}
		return nil, c.rpcErr(ref, "attach", err)
	}
	return c.finish(ctx, conn, res, end, root, rootErr), nil
}

// finish pulls an ended job's results and reports how it ended.
func (c *Controller) finish(ctx context.Context, conn *Conn, res *RunResult, end *wfpb.JobEnd, root string, rootErr error) *RunResult {
	res.End = end
	res.ExitCode = exitCode(end)
	if rootErr != nil {
		c.say("results stay on %s: no project to put them in (%v); run `workfarm results %s` from the project", conn.Host.Name, rootErr, res.JobID)
	} else if dir, err := c.pull(ctx, conn, root, res.JobID); err != nil {
		c.say("pulling results failed: %v; retry with `workfarm results %s`", err, res.JobID)
		if res.ExitCode == 0 {
			res.ExitCode = 1
		}
	} else {
		res.Results = dir
	}
	switch end.State {
	case wfpb.JobState_JOB_STATE_FINISHED:
		c.say("job %s finished with exit code %d", res.JobID, end.ExitCode)
	default:
		c.say("job %s %s: %s", res.JobID, stateWord(end.State), end.Reason)
	}
	return res
}

// logFile opens <root>/.workfarm/results/<host>/<job>.log to keep a copy of
// the log beside the job's results. It returns nil when there is no project.
func (c *Controller) logFile(root string, rootErr error, ref JobRef) io.WriteCloser {
	if rootErr != nil {
		return nil
	}
	p := filepath.Join(root, ".workfarm", "results", safeName(ref.Host.Name), ref.ID+".log")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil
	}
	f, err := os.Create(p)
	if err != nil {
		return nil
	}
	return f
}

// Logs prints a job's log so far, without following it.
func (c *Controller) Logs(ctx context.Context, ref JobRef) (*wfpb.JobEnd, error) {
	conn, err := c.connectJob(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stream, err := conn.Jobs.Attach(ctx, &wfpb.AttachRequest{JobId: ref.ID, NoFollow: true})
	if err != nil {
		return nil, c.rpcErr(ref, "logs", err)
	}
	var end *wfpb.JobEnd
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			return end, nil
		}
		if err != nil {
			return nil, c.rpcErr(ref, "logs", err)
		}
		switch e := ev.Event.(type) {
		case *wfpb.AttachEvent_Output:
			c.Out.Write(e.Output)
		case *wfpb.AttachEvent_End:
			end = e.End
		}
	}
}

// Cancel stops a queued or running job.
func (c *Controller) Cancel(ctx context.Context, ref JobRef) (*wfpb.JobInfo, error) {
	conn, err := c.connectJob(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	before, err := conn.Jobs.Get(ctx, &wfpb.GetJobRequest{JobId: ref.ID})
	if err != nil {
		return nil, c.rpcErr(ref, "cancel", err)
	}
	if Ended(before.State) {
		return before, nil
	}
	info, err := conn.Jobs.Cancel(ctx, &wfpb.CancelJobRequest{JobId: ref.ID})
	if err != nil {
		return nil, c.rpcErr(ref, "cancel", err)
	}
	return info, nil
}

// Ended reports whether a job state is final.
func Ended(s wfpb.JobState) bool {
	switch s {
	case wfpb.JobState_JOB_STATE_FINISHED, wfpb.JobState_JOB_STATE_FAILED,
		wfpb.JobState_JOB_STATE_LOST, wfpb.JobState_JOB_STATE_CANCELED:
		return true
	}
	return false
}

// HostJobs is one worker's answer to a job listing.
type HostJobs struct {
	Host trust.Host
	Jobs []*wfpb.JobInfo
	Err  error
}

// Jobs lists this controller's jobs on one worker, or on every paired worker
// when host is empty.
func (c *Controller) Jobs(ctx context.Context, host string, limit int) ([]HostJobs, error) {
	var hosts []trust.Host
	if host != "" {
		h, err := c.Hosts.Find(host)
		if err != nil {
			return nil, err
		}
		hosts = []trust.Host{h}
	} else {
		hs, err := c.Hosts.List()
		if err != nil {
			return nil, err
		}
		if len(hs) == 0 {
			return nil, errors.New("no worker is paired yet: run `workfarm pair <address>`")
		}
		hosts = hs
	}
	out := make([]HostJobs, len(hosts))
	done := make(chan struct{})
	for i, h := range hosts {
		go func() {
			defer func() { done <- struct{}{} }()
			out[i].Host = h
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			conn, err := c.Connect(cctx, h)
			if err != nil {
				out[i].Err = err
				return
			}
			defer conn.Close()
			resp, err := conn.Jobs.List(cctx, &wfpb.ListJobsRequest{Limit: int32(limit)})
			if err != nil {
				out[i].Err = fmt.Errorf("%s", statusMessage(err))
				return
			}
			out[i].Jobs = resp.Jobs
		}()
	}
	for range hosts {
		<-done
	}
	return out, nil
}

// Results pulls an ended job's outputs and log into the project, again if
// they were pulled before.
func (c *Controller) Results(ctx context.Context, ref JobRef) (*RunResult, error) {
	root, err := projectRoot(ref)
	if err != nil {
		return nil, fmt.Errorf("no project to put the results in: %w", err)
	}
	conn, err := c.connectJob(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	info, err := conn.Jobs.Get(ctx, &wfpb.GetJobRequest{JobId: ref.ID})
	if err != nil {
		return nil, c.rpcErr(ref, "results", err)
	}
	if !Ended(info.State) {
		return nil, fmt.Errorf("job %s is still %s on %s: `workfarm attach %s` waits for it and pulls its results",
			ref.ID, stateWord(info.State), ref.Host.Name, ref.ID)
	}
	res := &RunResult{JobID: ref.ID, Host: ref.Host.Name}
	// The whole log, saved beside the results.
	if f := c.logFile(root, nil, ref); f != nil {
		saved := c.Out
		c.Out = io.Discard
		_, err := c.follow(ctx, conn, ref.ID, f)
		c.Out = saved
		if err != nil {
			return nil, c.rpcErr(ref, "results: log", err)
		}
		c.say("log saved to %s", filepath.Join(root, ".workfarm", "results", safeName(ref.Host.Name), ref.ID+".log"))
	}
	end := &wfpb.JobEnd{State: info.State, ExitCode: info.ExitCode, Reason: info.Reason}
	return c.finish(ctx, conn, res, end, root, nil), nil
}
