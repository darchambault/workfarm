package e2e

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// syncBuffer is a bytes.Buffer safe to read while a run writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *rig) logs(ref controller.JobRef) (string, *wfpb.JobEnd) {
	r.t.Helper()
	var out bytes.Buffer
	saved := r.ctrl.Out
	r.ctrl.Out = &out
	defer func() { r.ctrl.Out = saved }()
	end, err := r.ctrl.Logs(context.Background(), ref)
	if err != nil {
		r.t.Fatalf("logs: %v", err)
	}
	return out.String(), end
}

// The milestone 2 check: closing the controller mid-run leaves the job
// running, and reattaching shows the full log and the right exit code.
func TestJobOutlivesTheController(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()

	live := &syncBuffer{}
	r.ctrl.Out = live
	ctx, closeController := context.WithCancel(context.Background())
	done := make(chan struct{})
	var res *controller.RunResult
	var runErr error
	go func() {
		defer close(done)
		res, runErr = r.ctrl.Run(ctx, controller.RunOptions{
			Root: r.proj, Command: []string{bin.testjob, "7", "sleep=1500ms"},
		})
	}()
	waitFor(t, "the job to start", func() bool { return strings.Contains(live.String(), "before sleep") })
	closeController()
	<-done
	var te *controller.TransportError
	if !errors.As(runErr, &te) || res == nil || res.JobID == "" {
		t.Fatalf("run after the controller closed: res %+v, err %v", res, runErr)
	}
	if strings.Contains(live.String(), "after sleep") {
		t.Fatal("the run kept following after the controller closed")
	}

	// Reattach by the short id, as a person would type it.
	ref, err := r.ctrl.ResolveJob(res.JobID[len(res.JobID)-6:], "")
	if err != nil {
		t.Fatal(err)
	}
	if ref.ID != res.JobID || ref.Root != r.proj {
		t.Fatalf("resolved %+v, want job %s in %s", ref, res.JobID, r.proj)
	}
	var out bytes.Buffer
	r.ctrl.Out = &out
	att, err := r.ctrl.Attach(context.Background(), ref)
	if err != nil {
		t.Fatalf("attach: %v\n%s", err, r.errs)
	}
	if att.ExitCode != 7 || att.End.State != wfpb.JobState_JOB_STATE_FINISHED {
		t.Fatalf("attach: exit %d, state %v; want 7, finished", att.ExitCode, att.End.State)
	}
	full := out.String()
	for _, want := range []string{"[workgate] Acquired", "file: a.txt", "before sleep", "after sleep", "stderr line"} {
		if !strings.Contains(full, want) {
			t.Errorf("reattached log lacks %q:\n%s", want, full)
		}
	}
	if strings.Count(full, "before sleep") != 1 {
		t.Errorf("log replayed more than once:\n%s", full)
	}
	results := filepath.Join(r.proj, ".workfarm", "results", "loop")
	if _, err := os.Stat(filepath.Join(results, res.JobID, "out", "artifact.txt")); err != nil {
		t.Errorf("attach did not pull the results: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(results, res.JobID+".log")); err != nil || !strings.Contains(string(b), "after sleep") {
		t.Errorf("log copy beside the results: %v\n%s", err, b)
	}

	// logs prints the same log without following; jobs lists the job.
	text, end := r.logs(ref)
	if end == nil || !strings.Contains(text, "after sleep") {
		t.Errorf("logs: end %v\n%s", end, text)
	}
	lists, err := r.ctrl.Jobs(context.Background(), "", 0)
	if err != nil || len(lists) != 1 || lists[0].Err != nil || len(lists[0].Jobs) != 1 {
		t.Fatalf("jobs: %+v, %v", lists, err)
	}
	if j := lists[0].Jobs[0]; j.Id != res.JobID || j.ExitCode != 7 || j.SourcePath != r.proj {
		t.Errorf("listed job: %+v", j)
	}

	// results pulls again, into a fresh folder if the first was removed.
	os.RemoveAll(results)
	again, err := r.ctrl.Results(context.Background(), ref)
	if err != nil || again.Results == "" {
		t.Fatalf("results: %+v, %v", again, err)
	}
	if _, err := os.Stat(filepath.Join(results, res.JobID+".log")); err != nil {
		t.Errorf("results did not save the log: %v", err)
	}
}

func TestDetachAndCancel(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()
	marker := filepath.Join(r.root, "slept-through")

	res, err := r.ctrl.Run(context.Background(), controller.RunOptions{
		Root: r.proj, Detach: true, Command: []string{bin.testjob, "0", "sleep=3s", "touch=" + marker},
	})
	if err != nil {
		t.Fatalf("run --detach: %v", err)
	}
	if res.End != nil {
		t.Fatal("run --detach waited for the job")
	}
	ref, err := r.ctrl.ResolveJob(res.JobID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to start", func() bool {
		text, _ := r.logs(ref)
		return strings.Contains(text, "before sleep")
	})
	// Still running, so results refuses and logs reports no end.
	if _, end := r.logs(ref); end != nil {
		t.Fatalf("job ended early: %v", end)
	}
	if _, err := r.ctrl.Results(context.Background(), ref); err == nil {
		t.Fatal("results of a running job should refuse")
	}

	start := time.Now()
	info, err := r.ctrl.Cancel(context.Background(), ref)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if info.State != wfpb.JobState_JOB_STATE_CANCELED {
		t.Fatalf("after cancel: %v (%s)", info.State, info.Reason)
	}
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Errorf("cancel took %v; the sleeping command was not stopped", took)
	}
	time.Sleep(3500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command survived the cancel and slept through")
	}

	att, err := r.ctrl.Attach(context.Background(), ref)
	if err != nil {
		t.Fatalf("attach a canceled job: %v", err)
	}
	if att.ExitCode != 130 {
		t.Errorf("attach a canceled job: exit %d, want 130", att.ExitCode)
	}
	text, _ := r.logs(ref)
	if !strings.Contains(text, "canceled from") {
		t.Errorf("log does not say the job was canceled:\n%s", text)
	}

	// Canceling an ended job changes nothing.
	again, err := r.ctrl.Cancel(context.Background(), ref)
	if err != nil || again.State != wfpb.JobState_JOB_STATE_CANCELED {
		t.Errorf("second cancel: %v, %v", again, err)
	}

	// The working copy is free again: a new job runs.
	r.out.Reset()
	if res := r.run("0"); res.ExitCode != 0 {
		t.Errorf("next job: exit %d\n%s", res.ExitCode, r.errs)
	}
}

func TestResolveJob(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()
	a := r.run("0")
	b := r.run("0")
	if _, err := r.ctrl.ResolveJob(a.JobID[len(a.JobID)-6:], ""); err != nil {
		t.Errorf("short id: %v", err)
	}
	if _, err := r.ctrl.ResolveJob(b.JobID, ""); err != nil {
		t.Errorf("full id: %v", err)
	}
	if _, err := r.ctrl.ResolveJob(a.JobID[:4], ""); !errors.Is(err, controller.ErrAmbiguousJob) {
		t.Errorf("a prefix shared by both jobs: %v, want ambiguous", err)
	}
	if _, err := r.ctrl.ResolveJob("nope", ""); err == nil {
		t.Error("an unknown short id resolved")
	}
	if _, err := r.ctrl.ResolveJob("20260101-000000-abcdef", "elsewhere"); err == nil {
		t.Error("an unknown host resolved")
	}
}

func (s *syncBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}
