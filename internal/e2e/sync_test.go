package e2e

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/darchambault/workfarm/internal/controller"
)

// writeConfig gives the project an entry no machine can run beside the
// usual one.
func (r *rig) writeBigConfig() {
	r.write("workfarm.toml", fmt.Sprintf(`
[files]
preserve = ["cache/**", "out/**"]

[[allow]]
name       = "huge"
command    = [%q, "0", "huge"]
min_ram_gb = 100000

[[allow]]
name    = "testjob"
command = [%q, "*"]
pull    = ["out"]
`, bin.testjob, bin.testjob))
}

func TestHostAutoPicksTheIdleWorker(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "busy"); err != nil {
		t.Fatal(err)
	}
	addr2, dt2 := startDaemon(t, filepath.Join(r.root, "worker2"))
	if err := pairWith(r.ctrl, addr2, dt2, "idle"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()
	r.writeBigConfig()

	// Keep "busy" busy on this project's working copy.
	long, err := r.ctrl.Run(context.Background(), controller.RunOptions{
		Root: r.proj, Host: "busy", Detach: true, Command: []string{bin.testjob, "0", "sleep=20s"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ref, _ := r.ctrl.ResolveJob(long.JobID, "")
	waitFor(t, "the long job to start", func() bool {
		text, _ := r.logs(ref)
		return strings.Contains(text, "before sleep")
	})
	defer r.ctrl.Cancel(context.Background(), ref)

	res, err := r.ctrl.Run(context.Background(), controller.RunOptions{
		Root: r.proj, Host: "auto", Command: []string{bin.testjob, "0"},
	})
	if err != nil {
		t.Fatalf("run --host auto: %v\n%s", err, r.errs)
	}
	if res.Host != "idle" {
		t.Errorf("auto chose %s, want the idle worker\n%s", res.Host, r.errs)
	}
	if !strings.Contains(r.errs.String(), "host auto: -> idle") {
		t.Errorf("the choice was not reported:\n%s", r.errs)
	}

	// No worker has the RAM for "huge": auto says so, and a named worker
	// refuses at submit.
	_, err = r.ctrl.Run(context.Background(), controller.RunOptions{
		Root: r.proj, Host: "auto", Command: []string{bin.testjob, "0", "huge"},
	})
	if !errors.Is(err, controller.ErrNoWorker) || !strings.Contains(err.Error(), "100000 GB of RAM") {
		t.Errorf("auto with no fitting worker: %v", err)
	}
	_, err = r.ctrl.Run(context.Background(), controller.RunOptions{
		Root: r.proj, Host: "idle", Command: []string{bin.testjob, "0", "huge"},
	})
	if err == nil || !strings.Contains(err.Error(), "lacks") {
		t.Errorf("a named worker without the RAM: %v", err)
	}
}

// The milestone 3 check: with background sync running, an edit followed by
// a run sends nothing at run time.
func TestEditThenRunSendsNothing(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()

	// The watcher is a controller of its own, as the background process is.
	w, err := controller.New(r.ctrl.Home)
	if err != nil {
		t.Fatal(err)
	}
	w.NoDiscovery = true
	wlog := &syncBuffer{}
	w.Err, w.Out = wlog, wlog
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- w.Watch(ctx, controller.WatchOptions{Root: r.proj, Quiet: 200 * time.Millisecond})
	}()
	waitFor(t, "the first sync", func() bool { return strings.Contains(wlog.String(), "send: ") })
	if _, running := r.ctrl.Watching(r.proj); !running {
		t.Error("Watching does not see the watcher")
	}
	if err := r.ctrl.Watch(context.Background(), controller.WatchOptions{Root: r.proj}); !errors.Is(err, controller.ErrWatching) {
		t.Errorf("a second watcher for the project: %v", err)
	}

	before := strings.Count(wlog.String(), "send: ")
	r.write("a.txt", "edited while watched\n")
	r.write("sub/new.txt", "a new file\n")
	waitFor(t, "the edit to be synced", func() bool {
		return strings.Count(wlog.String(), "send: ") > before && strings.Contains(wlog.String(), "send: 2 files")
	})

	res := r.run("0")
	if !strings.Contains(r.errs.String(), "send: nothing") {
		t.Errorf("the run sent files after the watcher synced:\n%s\nwatcher:\n%s", r.errs, wlog)
	}
	if !strings.Contains(r.out.String(), "file: sub/new.txt") || res.ExitCode != 0 {
		t.Errorf("the job did not see the new file:\n%s", r.out)
	}

	// A write in a preserve folder or under .workfarm starts no sync.
	n := strings.Count(wlog.String(), "sync to ")
	r.write("cache/x.txt", "build output\n")
	r.write(".workfarm/note.txt", "results\n")
	time.Sleep(1500 * time.Millisecond)
	if m := strings.Count(wlog.String(), "sync to "); m != n {
		t.Errorf("a preserved write started a sync:\n%s", wlog)
	}

	stop()
	if err := <-watchDone; err != nil {
		t.Errorf("watch: %v", err)
	}
	if _, running := r.ctrl.Watching(r.proj); running {
		t.Error("the watcher's lock outlived it")
	}
}

func TestSyncSendsAheadOfTheRun(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()
	res, err := r.ctrl.Sync(context.Background(), r.proj, nil)
	if err != nil || len(res) != 1 || res[0].Err != nil {
		t.Fatalf("sync: %+v, %v", res, err)
	}
	r.write("a.txt", "changed\n")
	if _, err := r.ctrl.Sync(context.Background(), r.proj, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.errs.String(), "send: 1 files") {
		t.Errorf("second sync:\n%s", r.errs)
	}
	r.run("0")
	if !strings.Contains(r.errs.String(), "send: nothing") {
		t.Errorf("run after sync:\n%s", r.errs)
	}
}
