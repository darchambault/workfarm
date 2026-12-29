package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/darchambault/workfarm/internal/execjob"
	"github.com/darchambault/workfarm/internal/manifest"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/store"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// FindRoot walks up from dir to the folder holding workfarm.toml.
func FindRoot(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, project.FileName)); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ErrNoProject
		}
		dir = parent
	}
}

// RunOptions controls Run.
type RunOptions struct {
	Root    string   // project root; found from the working directory if empty
	Host    string   // host name; the only paired host if empty
	Pulls   []string // extra pull paths
	Command []string
	Detach  bool // return once the job is queued
	// AfterSend, if set, is called once the worker has every file, with
	// the project root: the CLI starts background sync there.
	AfterSend func(root string)
}

// RunResult is how a run ended.
type RunResult struct {
	JobID    string
	Host     string
	End      *wfpb.JobEnd
	Results  string // folder the pulls were assembled in, if any
	ExitCode int
}

// Run snapshots the project, sends what the worker lacks, submits the
// command, streams its output to c.Out and pulls its results.
func (c *Controller) Run(ctx context.Context, o RunOptions) (*RunResult, error) {
	root := o.Root
	if root == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		if root, err = FindRoot(wd); err != nil {
			return nil, err
		}
	}
	cfg, err := project.Load(root)
	if err != nil {
		return nil, err
	}
	entry, ok := cfg.Match(o.Command)
	if !ok {
		return nil, fmt.Errorf("command is not allowlisted in %s: add an [[allow]] entry that matches it", filepath.Join(root, project.FileName))
	}
	for _, p := range o.Pulls {
		if _, err := project.CleanRel(filepath.ToSlash(p)); err != nil {
			return nil, fmt.Errorf("--pull: %w", err)
		}
	}
	var host trust.Host
	if o.Host == LocalHost {
		return c.runLocal(ctx, root, cfg, entry, o)
	}
	if o.Host == "auto" {
		h, cands, err := c.Choose(ctx, root, cfg, *entry, c.localEnabled(cfg) && !o.Detach)
		c.reportChoice(cands)
		if err != nil {
			return nil, err
		}
		if h.Name == LocalHost && slices.ContainsFunc(cands, func(cd Candidate) bool { return cd.Local && cd.Chosen }) {
			return c.runLocal(ctx, root, cfg, entry, o)
		}
		host = h
	} else if host, err = c.Hosts.Find(o.Host); err != nil {
		return nil, err
	}

	snap, src, err := c.snapshot(root, cfg, true)
	if err != nil {
		return nil, err
	}

	pulls := make([]string, len(o.Pulls))
	for i, p := range o.Pulls {
		pulls[i] = strings.TrimSuffix(filepath.ToSlash(p), "/")
	}
	req := &wfpb.SubmitRequest{
		Snapshot: snap,
		Command:  o.Command,
		Source: &wfpb.SourceIdentity{
			HostId: c.HostName, Path: root, Branch: src.Branch, Commit: src.Commit, Dirty: src.Dirty,
		},
		Pulls: pulls,
	}
	// A worker installing an update refuses jobs for a moment, and its
	// daemon restarts: wait, connect again and resubmit.
	var conn *Conn
	var sub *wfpb.SubmitResponse
	waitUntil := time.Now().Add(UpdateWait)
	waiting := false
	for {
		if conn, err = c.Connect(ctx, host); err != nil {
			var te *TransportError
			if !waiting || !errors.As(err, &te) || time.Now().After(waitUntil) {
				return nil, err
			}
		} else if err = c.sendSnapshot(ctx, conn, root, snap); err != nil {
			conn.Close()
			if !waiting || !isTransport(err) || time.Now().After(waitUntil) {
				return nil, err
			}
		} else {
			if o.AfterSend != nil {
				o.AfterSend(root)
				o.AfterSend = nil
			}
			if sub, err = conn.Jobs.Submit(ctx, req); err == nil {
				break
			}
			conn.Close()
			updating := status.Code(err) == codes.Unavailable && strings.HasPrefix(status.Convert(err).Message(), "updating")
			switch {
			case (updating || waiting && isTransport(err)) && time.Now().Before(waitUntil):
				if !waiting {
					c.say("%s: %s; waiting up to %s", host.Name, statusMessage(err), UpdateWait)
				}
			case isTransport(err):
				return nil, &TransportError{fmt.Errorf("submit: %w", err)}
			default:
				return nil, fmt.Errorf("%s refused the job: %s", host.Name, statusMessage(err))
			}
		}
		waiting = true
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	defer conn.Close()
	res := &RunResult{JobID: sub.JobId, Host: host.Name}
	c.saveJob(JobRecord{ID: sub.JobId, Host: host.Name, Root: root, Allow: sub.AllowName,
		Command: o.Command, Created: time.Now().UTC()})
	c.say("job %s on %s (%s), working copy %s", sub.JobId, host.Name, sub.AllowName, sub.WorkSlug)
	if o.Detach {
		c.say("detached: `workfarm attach %s` follows it, `workfarm cancel %s` stops it", shortID(sub.JobId), shortID(sub.JobId))
		return res, nil
	}

	ref := JobRef{ID: sub.JobId, Host: host, Root: root}
	end, err := c.follow(ctx, conn, sub.JobId, c.logFile(root, nil, ref))
	if err != nil {
		return res, &TransportError{fmt.Errorf("lost the connection to %s; job %s keeps running there: %w", host.Name, sub.JobId, err)}
	}
	return c.finish(ctx, conn, res, end, root, nil), nil
}

// UpdateWait is how long run waits for a worker that is installing an
// update.
const UpdateWait = 3 * time.Minute

// snapshot hashes the project's file set, through the hash cache.
func (c *Controller) snapshot(root string, cfg *project.Config, report bool) (*wfpb.Manifest, manifest.Source, error) {
	start := time.Now()
	files, src, err := manifest.FileSet(root, cfg)
	if err != nil {
		return nil, src, err
	}
	cache := manifest.OpenCache(filepath.Join(c.Home, "cache", cacheName(root)))
	snap, err := manifest.Hash(root, files, cache)
	if err != nil {
		return nil, src, err
	}
	if err := cache.Save(files); err != nil {
		c.say("warning: could not save the hash cache: %v", err)
	}
	if report {
		var total int64
		for _, f := range snap.Files {
			total += f.Size
		}
		c.say("snapshot: %d files, %s, in %s", len(snap.Files), execjob.Bytes(total), time.Since(start).Round(time.Millisecond))
	}
	return snap, src, nil
}

// reportChoice says which worker --host auto took, and why the others lost.
func (c *Controller) reportChoice(cands []Candidate) {
	if len(cands) < 2 {
		for _, cd := range cands {
			if cd.Chosen {
				c.say("host auto: %s (%s)", cd.Host.Name, describe(cd))
			}
		}
		return
	}
	for _, cd := range cands {
		mark := "  "
		if cd.Chosen {
			mark = "->"
		}
		c.say("host auto: %s %s: %s", mark, cd.Host.Name, describe(cd))
	}
}

func describe(cd Candidate) string {
	switch {
	case cd.Err != nil:
		return fmt.Sprintf("unreachable (%v)", cd.Err)
	case len(cd.Lacks) > 0:
		return "lacks " + strings.Join(cd.Lacks, ", ")
	}
	q := fmt.Sprintf("%d in its queue", cd.Queue)
	if !cd.Status.QueueComplete {
		q = fmt.Sprintf("%d workfarm jobs in its queue", cd.Queue)
	}
	return fmt.Sprintf("%s, %.1f of %d cores free", q, cd.Free, cd.Status.Cores)
}

// shortID is the part of a job id that is enough to name it: the random
// suffix.
func shortID(id string) string {
	if i := strings.LastIndexByte(id, '-'); i >= 0 {
		return id[i+1:]
	}
	return id
}

func stateWord(s wfpb.JobState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "JOB_STATE_"))
}

func exitCode(e *wfpb.JobEnd) int {
	switch e.State {
	case wfpb.JobState_JOB_STATE_FINISHED:
		return int(e.ExitCode)
	case wfpb.JobState_JOB_STATE_CANCELED:
		return 130
	}
	if e.ExitCode > 0 && e.ExitCode < 255 {
		return int(e.ExitCode)
	}
	return 1
}

func statusMessage(err error) string {
	return status.Convert(err).Message()
}

// cacheName names the hash cache file of a project root.
func cacheName(root string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(root))))
	return hex.EncodeToString(sum[:8]) + ".gob"
}

// sendSnapshot sends the blobs the worker lacks, straight from the project
// files. A file that changed since it was hashed arrives corrupt, is dropped
// by the worker and found missing again; three rounds, then give up.
func (c *Controller) sendSnapshot(ctx context.Context, conn *Conn, root string, snap *wfpb.Manifest) error {
	byHash := map[string]*wfpb.FileEntry{}
	for _, f := range snap.Files {
		if _, ok := byHash[f.Hash]; !ok {
			byHash[f.Hash] = f
		}
	}
	hashes := manifest.Hashes(snap)
	for round := 0; ; round++ {
		have, err := conn.Store.HaveBlobs(ctx, &wfpb.HaveBlobsRequest{Hashes: hashes})
		if err != nil {
			return &TransportError{fmt.Errorf("have-blobs: %w", err)}
		}
		if len(have.Missing) == 0 {
			if round == 0 {
				c.say("send: nothing, the worker has every file")
			}
			return nil
		}
		if round == 3 {
			var paths []string
			for _, h := range have.Missing {
				paths = append(paths, byHash[h].Path)
			}
			return fmt.Errorf("files kept changing while they were sent: %s", strings.Join(paths, ", "))
		}
		var size int64
		for _, h := range have.Missing {
			size += byHash[h].Size
		}
		c.say("send: %d files, %s", len(have.Missing), execjob.Bytes(size))
		start := time.Now()
		stream, err := conn.Store.PutBlobs(ctx)
		if err != nil {
			return &TransportError{err}
		}
		for _, h := range have.Missing {
			f := byHash[h]
			fh, err := os.Open(filepath.Join(root, filepath.FromSlash(f.Path)))
			if err != nil {
				stream.CloseSend()
				return err
			}
			err = store.SendReader(h, fh, stream.Send)
			fh.Close()
			if err != nil {
				if errors.Is(err, io.EOF) {
					_, err = stream.CloseAndRecv()
				}
				return &TransportError{fmt.Errorf("send %s: %w", f.Path, err)}
			}
		}
		if _, err := stream.CloseAndRecv(); err != nil {
			return &TransportError{fmt.Errorf("send: %w", err)}
		}
		c.say("sent in %s", time.Since(start).Round(time.Millisecond))
	}
}

// follow streams the job's log from the start to c.Out, and to keep if
// it is not nil, until the job ends. It closes keep.
func (c *Controller) follow(ctx context.Context, conn *Conn, jobID string, keep io.WriteCloser) (*wfpb.JobEnd, error) {
	if keep != nil {
		defer keep.Close()
	}
	stream, err := conn.Jobs.Attach(ctx, &wfpb.AttachRequest{JobId: jobID})
	if err != nil {
		return nil, err
	}
	for {
		ev, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				err = errors.New("the worker closed the log stream before the job ended")
			}
			return nil, err
		}
		switch e := ev.Event.(type) {
		case *wfpb.AttachEvent_Output:
			c.Out.Write(e.Output)
			if keep != nil {
				keep.Write(e.Output)
			}
		case *wfpb.AttachEvent_End:
			return e.End, nil
		}
	}
}

// pull fetches the job's outputs into .workfarm/results/<host>/<job>/ in
// the project, through the controller's store: only blobs the store lacks
// travel.
func (c *Controller) pull(ctx context.Context, conn *Conn, root, jobID string) (string, error) {
	m, err := conn.Store.OutputManifest(ctx, &wfpb.OutputManifestRequest{JobId: jobID})
	if err != nil {
		return "", err
	}
	if len(m.Files) == 0 {
		return "", nil
	}
	for _, f := range m.Files {
		if _, err := project.CleanRel(f.Path); err != nil || !store.ValidHash(f.Hash) {
			return "", fmt.Errorf("worker sent an invalid output entry %q", f.Path)
		}
	}
	missing := c.Store.Missing(manifest.Hashes(m))
	var size int64
	for _, f := range m.Files {
		size += f.Size
	}
	if len(missing) > 0 {
		stream, err := conn.Store.GetBlobs(ctx, &wfpb.GetBlobsRequest{Hashes: missing})
		if err != nil {
			return "", err
		}
		r := c.Store.NewReceiver()
		defer r.Close()
		for {
			ch, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
			if err := r.Add(ch); err != nil {
				return "", err
			}
		}
		if still := c.Store.Missing(missing); len(still) > 0 {
			return "", fmt.Errorf("%d output blobs did not arrive intact", len(still))
		}
	}
	host := safeName(conn.Host.Name)
	dir := filepath.Join(root, ".workfarm", "results", host, jobID)
	for _, f := range m.Files {
		dst := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := copyBlob(c.Store, f.Hash, dst, f.Mode); err != nil {
			return "", fmt.Errorf("assemble %s: %w", f.Path, err)
		}
	}
	c.say("pulled %d files, %s (%d fetched) into %s", len(m.Files), execjob.Bytes(size), len(missing), dir)
	return dir, nil
}

func safeName(s string) string {
	var b strings.Builder
	for _, ch := range s {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_' || ch == '.' {
			b.WriteRune(ch)
		} else {
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "host"
	}
	return b.String()
}

func copyBlob(s store.Store, h, dst string, mode uint32) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	src, err := s.Open(h)
	if err != nil {
		return err
	}
	defer src.Close()
	perm := os.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
