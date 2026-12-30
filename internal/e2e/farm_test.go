package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/home"
)

// farmRig is a dispatcher and a runner as programs of their own, with one
// paired worker, "far", beside this machine, "near".
type farmRig struct {
	*rig
	home string
	dir  string // where commands are given; empty: the project
	disp *exec.Cmd
	run_ *exec.Cmd
	log  *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func newFarm(t *testing.T, workgate string) *farmRig {
	t.Helper()
	r := newRig(t)
	f := &farmRig{rig: r, home: filepath.Join(r.root, "near"), log: &lockedBuffer{}}
	c, err := controller.New(home.Controller(f.home))
	if err != nil {
		t.Fatal(err)
	}
	c.NoDiscovery, c.Err = true, f.log
	if err := r.pair(c, "far"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()
	r.write(".gitignore", "ignored.txt\nout/\ncache/\n") // local jobs write into the project
	f.startDispatcher()
	f.run_ = f.start("runner", "--workgate", workgate)
	t.Cleanup(func() {
		if t.Failed() {
			q, _ := f.cli("queue", "--recent", "20")
			t.Logf("dispatcher and runner:\n%s\n%s", f.log, q)
		}
	})
	f.until("both machines are online", func(s dispatch.Snapshot) bool {
		return len(s.Runners) == 2 && s.Runners[0].Online && s.Runners[1].Online && s.Runners[0].Specs != nil && s.Runners[1].Specs != nil
	})
	return f
}

func (f *farmRig) command(args ...string) *exec.Cmd {
	cmd := exec.Command(bin.workfarm, args...)
	if cmd.Dir = f.dir; f.dir == "" {
		cmd.Dir = f.proj
	}
	cmd.Env = append(os.Environ(), "WORKFARM_HOME="+f.home, "WORKFARM_WATCH=0", "FARM_TEST=from the terminal")
	return cmd
}

func (f *farmRig) start(args ...string) *exec.Cmd {
	f.t.Helper()
	cmd := f.command(args...)
	cmd.Dir = f.root
	cmd.Stdout, cmd.Stderr = f.log, f.log
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd
}

func (f *farmRig) startDispatcher() { f.disp = f.start("dispatcher", "--name", "near") }

func (f *farmRig) state() (s dispatch.Snapshot, err error) {
	out, err := f.command("queue", "--json").Output()
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(out, &s)
}

func (f *farmRig) until(what string, ok func(dispatch.Snapshot) bool) dispatch.Snapshot {
	f.t.Helper()
	var s dispatch.Snapshot
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		var err error
		if s, err = f.state(); err == nil && ok(s) {
			return s
		}
	}
	f.t.Fatalf("never saw that %s: %+v", what, s)
	return s
}

// cli runs a command to its end and returns its output and exit code.
func (f *farmRig) cli(args ...string) (string, int) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := f.command(args...)
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	stop := context.AfterFunc(ctx, func() { cmd.Process.Kill() })
	defer stop()
	cmd.Wait()
	return out.String(), cmd.ProcessState.ExitCode()
}

func (f *farmRig) queue(args ...string) string {
	f.t.Helper()
	out, code := f.cli(append([]string{"run", "--detach"}, args...)...)
	if code != 0 {
		f.t.Fatalf("run --detach %v: exit %d\n%s", args, code, out)
	}
	return strings.Fields(strings.SplitN(out, "job ", 2)[1])[0]
}

func has(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func job(s dispatch.Snapshot, id string) dispatch.Job {
	for _, j := range s.Jobs {
		if j.ID == id {
			return j
		}
	}
	return dispatch.Job{}
}

func TestFarmRunsOnBothMachines(t *testing.T) {
	t.Parallel()
	f := newFarm(t, bin.workgate)

	// On the worker: files go there, output, exit code and results come back.
	out, code := f.cli("run", "--host", "far", "--", bin.testjob, "3")
	if code != 3 {
		t.Fatalf("exit %d, want 3\n%s", code, out)
	}
	has(t, out, "file: a.txt", "run: 1", "runs on far")
	if ms, _ := filepath.Glob(filepath.Join(f.proj, ".workfarm", "results", "far", "*", "out", "artifact.txt")); len(ms) != 1 {
		t.Errorf("results did not come back: %v\n%s", ms, out)
	}

	// The worker's workgate holds what was named here too, but not this
	// machine's own folder.
	out, code = f.cli("run", "--host", "far", "--resource", "wf-extra", "--", bin.testjob, "0")
	if code != 0 || strings.Count(out, "wf-extra") != 2 || strings.Contains(out, "testfarmrunsonbothmachines") {
		t.Errorf("exit %d\n%s", code, out)
	}

	// Here: in the project folder itself, through workgate while it is in use.
	out, code = f.cli("run", "--host", "local", "--", bin.testjob, "4", "touch=out/here.txt")
	if code != 4 {
		t.Fatalf("exit %d, want 4\n%s", code, out)
	}
	has(t, out, "runs on near", "[workgate] Acquired", "stderr line")
	if _, err := os.Stat(filepath.Join(f.proj, "out", "here.txt")); err != nil {
		t.Error(err)
	}

	if out, code = f.cli("run", "--host", "far", "--", "other", "command"); code == 0 || !strings.Contains(out, "[[allow]]") {
		t.Errorf("an unlisted command went to a worker: exit %d\n%s", code, out)
	}

	// Any command can run here from any folder, with the terminal's
	// environment.
	f.dir = t.TempDir()
	out, code = f.cli("run", "--resource", "gpu", "--", bin.testjob, "0", "env=FARM_TEST")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	has(t, out, "env: from the terminal", `[workgate] Acquired "gpu"`)
	// The dashboard shows the output of a job from either machine.
	f.dir = ""
	link, code := f.cli("ui", "--print")
	if code != 0 {
		t.Fatal(link)
	}
	jar, _ := cookiejar.New(nil)
	page := &http.Client{Jar: jar, Timeout: 20 * time.Second}
	get := func(url string) string {
		t.Helper()
		res, err := page.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	link = strings.TrimSpace(link)
	has(t, get(link), "<title>workfarm</title>")
	for _, host := range []string{"near", "far"} {
		id := f.queue("--host", host, "--", bin.testjob, "0", "sleep=1s")
		f.until("it runs", func(s dispatch.Snapshot) bool { return job(s, id).State == dispatch.Running })
		has(t, get(link[:strings.Index(link, "/open")]+"/api/jobs/"+id+"/log"), "before sleep", "after sleep")
	}

	// The queue never shows the environment.
	f.queue("--", bin.testjob, "0", "sleep=2s")
	if out, _ := f.cli("queue", "--json"); strings.Contains(out, "from the terminal") || !strings.Contains(out, "sleep") {
		t.Errorf("queue --json: %s", out)
	}
}

func TestFarmQueueAndOverrides(t *testing.T) {
	t.Parallel()
	f := newFarm(t, "none")
	first := f.queue("--host", "near", "--resource", "gpu", "--", bin.testjob, "0", "sleep=60s")
	low := f.queue("--host", "near", "--resource", "gpu", "--", bin.testjob, "7")
	f.until("the first job runs", func(s dispatch.Snapshot) bool { return job(s, first).State == dispatch.Running })
	s, _ := f.state()
	if job(s, low).State != dispatch.Waiting {
		t.Fatalf("the second job is %s while the first holds the gpu", job(s, low).State)
	}
	out, _ := f.cli("queue")
	has(t, out, "RUNNING", "WAITING", "gpu (held by "+first[len(first)-6:]+")")

	// Moved by hand, it runs on the other machine, where nothing is in its way.
	if out, code := f.cli("move", low, "far"); code != 0 {
		t.Fatal(out)
	}
	if out, code := f.cli("attach", low); code != 7 {
		t.Fatalf("exit %d, want 7\n%s", code, out)
	}
	// A paused machine gets nothing.
	if out, code := f.cli("pause", "FAR"); code != 0 {
		t.Fatal(out)
	}
	held := f.queue("--resource", "gpu", "--", bin.testjob, "0")
	time.Sleep(1500 * time.Millisecond)
	if s, _ := f.state(); job(s, held).State != dispatch.Waiting {
		t.Fatalf("the job is %s", job(s, held).State)
	}
	if out, code := f.cli("cancel", first); code != 0 || !strings.Contains(out, "Canceled") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if out, code := f.cli("attach", held); code != 0 || !strings.Contains(out, "runs on near") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if out, code := f.cli("attach", first); code != 130 {
		t.Fatalf("exit %d, want 130\n%s", code, out)
	}
}

// Stopping the dispatcher loses neither the running jobs nor the queue, and
// starts nothing twice.
func TestFarmSurvivesTheDispatcher(t *testing.T) {
	t.Parallel()
	f := newFarm(t, "none")
	go2 := filepath.Join(f.root, "marker")
	near := f.queue("--host", "near", "--resource", "gpu", "--", bin.testjob, "5", "sleep=6s")
	far := f.queue("--host", "far", "--resource", "gpu", "--", bin.testjob, "6", "sleep=6s")
	next := f.queue("--host", "near", "--resource", "gpu", "--", bin.testjob, "0", "touch="+go2)
	f.until("both run", func(s dispatch.Snapshot) bool {
		return job(s, near).State == dispatch.Running && job(s, far).State == dispatch.Running
	})
	follow := make(chan string)
	go func() {
		out, code := f.cli("attach", near)
		if code != 5 {
			out += "\nWRONG EXIT CODE"
		}
		follow <- out
	}()
	time.Sleep(300 * time.Millisecond)
	f.disp.Process.Kill()
	f.disp.Wait()
	time.Sleep(time.Second)
	if _, err := os.Stat(go2); err == nil {
		t.Fatal("the waiting job started without a dispatcher")
	}
	f.startDispatcher()
	s := f.until("the dispatcher is back", func(s dispatch.Snapshot) bool { return len(s.Runners) == 2 })
	if job(s, next).State != dispatch.Waiting {
		t.Fatalf("the waiting job is %q, want waiting", job(s, next).State)
	}
	out := <-follow
	if strings.Contains(out, "WRONG") || strings.Count(out, "before sleep") != 1 || !strings.Contains(out, "after sleep") {
		t.Errorf("the terminal lost the job:\n%s", out)
	}
	if out, code := f.cli("attach", far); code != 6 || strings.Count(out, "before sleep") != 1 {
		t.Errorf("exit %d, want 6\n%s", code, out)
	}
	if out, code := f.cli("attach", next); code != 0 {
		t.Errorf("exit %d\n%s", code, out)
	}
}

// When the runner dies its job is lost, said to be so, and its locks are free.
func TestFarmSurvivesTheRunner(t *testing.T) {
	t.Parallel()
	f := newFarm(t, "none")
	lost := f.queue("--host", "near", "--resource", "gpu", "--", bin.testjob, "0", "sleep=60s")
	next := f.queue("--host", "near", "--resource", "gpu", "--", bin.testjob, "0")
	f.until("it runs", func(s dispatch.Snapshot) bool { return job(s, lost).State == dispatch.Running })
	f.run_.Process.Kill()
	f.run_.Wait()
	s := f.until("the runner is offline", func(s dispatch.Snapshot) bool {
		return !s.Runners[0].Online || !s.Runners[1].Online
	})
	if job(s, lost).State != dispatch.Running || job(s, next).State != dispatch.Waiting {
		t.Fatalf("silence released a lock: %+v", s.Jobs)
	}
	f.start("runner", "--workgate", "none")
	if out, code := f.cli("attach", next); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if out, code := f.cli("attach", lost); code != 1 || !strings.Contains(out, "lost") {
		t.Errorf("exit %d, want 1\n%s", code, out)
	}
}

// Once workgate is gone from a worker, the jobs it is handed run directly.
func TestFarmWorkerWithoutWorkgate(t *testing.T) {
	if _, err := exec.LookPath("workgate"); err == nil {
		t.Skip("this machine has workgate on its PATH")
	}
	t.Parallel()
	f := newFarm(t, "none")
	addr, dt := startDaemonWith(t, filepath.Join(f.root, "bare"), "")
	c, err := controller.New(home.Controller(f.home))
	if err != nil {
		t.Fatal(err)
	}
	c.NoDiscovery, c.Err = true, f.log
	if err := pairWith(c, addr, dt, "bare"); err != nil {
		t.Fatal(err)
	}
	f.disp.Process.Kill() // it would find the new worker by itself, but later
	f.disp.Wait()
	f.startDispatcher()
	f.until("the new worker is online", func(s dispatch.Snapshot) bool {
		return len(s.Runners) == 3 && s.Runners[0].Name == "bare" && s.Runners[0].Specs != nil
	})
	out, code := f.cli("run", "--host", "bare", "--", bin.testjob, "3")
	if code != 3 || strings.Contains(out, "[workgate]") {
		t.Fatalf("exit %d, want 3 and no workgate\n%s", code, out)
	}
	id := f.queue("--host", "bare", "--", bin.testjob, "0", "sleep=60s")
	f.until("it runs", func(s dispatch.Snapshot) bool { return job(s, id).State == dispatch.Running })
	if out, code := f.cli("cancel", id); code != 0 || !strings.Contains(out, "Canceled") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}
