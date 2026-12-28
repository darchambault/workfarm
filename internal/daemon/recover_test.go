package daemon

import (
	"io"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/darchambault/workfarm/internal/jobs"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// A daemon that starts finds the jobs its last run left unended and gives
// each its final state: lost, canceled, or what exec recorded.
func TestRecoverEndsLeftoverJobs(t *testing.T) {
	home := t.TempDir()
	cfg := Config{Home: home, RootHome: home, Log: log.New(io.Discard, "", 0)}
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(id string) jobs.Dir {
		dir := d.jobDir(id)
		os.MkdirAll(string(dir), 0o755)
		dir.WriteJob(&jobs.Job{ID: id})
		os.WriteFile(dir.LogPath(), []byte("halfway\n"), 0o644)
		return dir
	}
	now := time.Now().UTC()
	lost := mk("20261228-100000-aaaaaa")
	lost.WriteStarted(jobs.Started{At: now})
	canceled := mk("20261228-100001-bbbbbb")
	canceled.WriteCancel(jobs.Cancel{By: "Aurora", At: now})
	done := mk("20261228-100002-cccccc")
	done.WriteResult(jobs.Result{Phase: "command", ExitCode: 4, Ended: now})

	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[jobs.Dir]wfpb.JobState{
		lost:     wfpb.JobState_JOB_STATE_LOST,
		canceled: wfpb.JobState_JOB_STATE_CANCELED,
		done:     wfpb.JobState_JOB_STATE_FINISHED,
	} {
		end, ok := dir.ReadEnd()
		if !ok || end.State != want {
			t.Errorf("%s: %v, want %v", dir, end.State, want)
		}
	}
	if e, _ := done.ReadEnd(); e.ExitCode != 4 {
		t.Errorf("finished job exit %d, want 4", e.ExitCode)
	}
	b, _ := os.ReadFile(lost.LogPath())
	if !strings.HasPrefix(string(b), "halfway\n") || !strings.Contains(string(b), "job lost") {
		t.Errorf("lost job's log: %q", b)
	}
}
