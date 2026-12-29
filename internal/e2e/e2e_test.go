// Package e2e runs a controller and a daemon against each other on
// loopback, with a stand-in for workgate, through pairing, snapshots,
// materializing, live output, exit codes and pulls.
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/daemon"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/manifest"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/wfpb"
)

var bin struct{ workfarm, workgate, testjob string }

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "workfarm-e2e-bin")
	if err != nil {
		panic(err)
	}
	bin.workfarm = filepath.Join(dir, exe("workfarm"))
	bin.workgate = filepath.Join(dir, exe("fakeworkgate"))
	bin.testjob = filepath.Join(dir, exe("testjob"))
	for out, pkg := range map[string]string{
		bin.workfarm: "github.com/darchambault/workfarm/cmd/workfarm",
		bin.workgate: "github.com/darchambault/workfarm/internal/testutil/fakeworkgate",
		bin.testjob:  "github.com/darchambault/workfarm/internal/testutil/testjob",
	} {
		if b, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n%s", pkg, err, b)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type rig struct {
	t      *testing.T
	root   string
	addr   string
	dtrust trust.Daemon
	ctrl   *controller.Controller
	out    *bytes.Buffer
	errs   *bytes.Buffer
	proj   string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root := t.TempDir()
	addr, dtrust := startDaemon(t, filepath.Join(root, "worker"))
	c, err := controller.New(filepath.Join(root, "ctrl"))
	if err != nil {
		t.Fatal(err)
	}
	c.NoDiscovery = true
	r := &rig{t: t, root: root, addr: addr, dtrust: dtrust,
		ctrl: c, out: &bytes.Buffer{}, errs: &bytes.Buffer{}}
	c.Out, c.Err = r.out, r.errs
	return r
}

// startDaemon runs a daemon on loopback with its data under workerRoot.
func startDaemon(t *testing.T, workerRoot string) (string, trust.Daemon) {
	t.Helper()
	return startDaemonWith(t, workerRoot, bin.workgate)
}

func startDaemonWith(t *testing.T, workerRoot, workgate string) (string, trust.Daemon) {
	t.Helper()
	d, err := daemon.New(daemon.Config{
		Home: home.Daemon(workerRoot), RootHome: workerRoot,
		Workgate: workgate, Exe: bin.workfarm,
		Log: log.New(io.Discard, "", 0), NoAnnounce: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go d.ServeListener(ctx, lis)
	return lis.Addr().String(), trust.Daemon{Dir: home.Daemon(workerRoot)}
}

// pair pairs c with the daemon, approving on the worker side.
func (r *rig) pair(c *controller.Controller, name string) error {
	return pairWith(c, r.addr, r.dtrust, name)
}

// pairWith pairs c with the daemon at addr, approving on the worker side.
func pairWith(c *controller.Controller, addr string, dt trust.Daemon, name string) error {
	done := make(chan error, 1)
	go func() {
		_, err := c.Pair(context.Background(), controller.PairOptions{Address: addr, Name: name, Timeout: 20 * time.Second})
		done <- err
	}()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			return err
		default:
		}
		if rs, _ := dt.Requests(); len(rs) > 0 {
			if _, err := dt.Approve(rs[0].Code); err != nil {
				return err
			}
			return <-done
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("no pairing request arrived")
}

func (r *rig) write(rel, content string) {
	r.t.Helper()
	p := filepath.Join(r.proj, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) git(args ...string) {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.proj}, args...)...)
	if b, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, b)
	}
}

func (r *rig) makeProject() {
	r.proj = filepath.Join(r.root, "proj")
	os.MkdirAll(r.proj, 0o755)
	r.git("init", "-q")
	r.write("workfarm.toml", fmt.Sprintf(`
[files]
exclude  = ["skip/**"]
preserve = ["cache/**", "out/**"]

[[allow]]
name    = "testjob"
command = [%q, "*"]
pull    = ["out"]
`, bin.testjob))
	r.write(".gitignore", "ignored.txt\n")
	r.write("a.txt", "alpha\n")
	r.write("sub/b.txt", "bravo\n")
	r.write(".env", "SECRET=1\n")
	r.write("ignored.txt", "ignored\n")
	r.write("skip/x.txt", "excluded\n")
	r.git("add", "workfarm.toml", ".gitignore", "a.txt", "sub/b.txt")
	r.write("c.txt", "untracked but not ignored\n")
}

func (r *rig) run(args ...string) *controller.RunResult {
	r.t.Helper()
	r.out.Reset()
	r.errs.Reset()
	res, err := r.ctrl.Run(context.Background(), controller.RunOptions{
		Root: r.proj, Command: append([]string{bin.testjob}, args...),
	})
	if err != nil {
		r.t.Fatalf("run: %v\nstderr:\n%s\nstdout:\n%s", err, r.errs, r.out)
	}
	return res
}

func (r *rig) workCopy() string {
	r.t.Helper()
	ms, _ := filepath.Glob(filepath.Join(r.root, "worker", "daemon", "work", "*", "wf-proj-*"))
	for _, m := range ms {
		if fi, err := os.Stat(m); err == nil && fi.IsDir() {
			return m
		}
	}
	r.t.Fatal("no working copy")
	return ""
}

func TestRunEndToEnd(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()

	// First run: everything is sent, the exit code comes back, outputs too.
	res := r.run("3")
	if res.ExitCode != 3 {
		t.Fatalf("exit code %d, want 3\n%s%s", res.ExitCode, r.errs, r.out)
	}
	out := r.out.String()
	for _, want := range []string{"file: a.txt", "file: sub/b.txt", "file: c.txt", "file: workfarm.toml", "run: 1", "stderr line", "[workgate] Acquired"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{".env", "ignored.txt", "skip/x.txt"} {
		if strings.Contains(out, "file: "+unwanted) {
			t.Errorf("%s reached the worker:\n%s", unwanted, out)
		}
	}
	art := filepath.Join(r.proj, ".workfarm", "results", "loop", res.JobID, "out", "artifact.txt")
	if b, err := os.ReadFile(art); err != nil || string(b) != "artifact\n" {
		t.Errorf("pulled artifact: %q, %v", b, err)
	}

	wc := r.workCopy()

	// Second run: one changed file travels, a deleted one goes, the warm
	// cache survives, the unchanged file keeps its mtime, and the job
	// changes a tracked file.
	time.Sleep(20 * time.Millisecond)
	r.write("a.txt", "alpha v2\n")
	os.Remove(filepath.Join(r.proj, "c.txt"))
	res = r.run("0", "mutate=sub/b.txt")
	if res.ExitCode != 0 {
		t.Fatalf("exit code %d\n%s%s", res.ExitCode, r.errs, r.out)
	}
	if !strings.Contains(r.errs.String(), "send: 1 files") {
		t.Errorf("expected exactly one file sent:\n%s", r.errs)
	}
	out = r.out.String()
	if !strings.Contains(out, "run: 2") {
		t.Errorf("preserve folder was not kept:\n%s", out)
	}
	if strings.Contains(out, "file: c.txt") {
		t.Errorf("deleted file still in the working copy:\n%s", out)
	}
	if !strings.Contains(out, "1 deleted") {
		t.Errorf("expected one deletion:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(wc, "a.txt")); string(b) != "alpha v2\n" {
		t.Errorf("a.txt on the worker: %q", b)
	}

	if !strings.Contains(r.out.String()+r.errs.String(), "the job changed 1 files of the snapshot; the next run restores them: sub/b.txt") {
		t.Errorf("the job's change to sub/b.txt was not reported:\n%s%s", r.errs, r.out)
	}

	// The third run must restore the job's change to sub/b.txt, and send
	// nothing.
	res = r.run("0")
	if !strings.Contains(r.errs.String(), "send: nothing") {
		t.Errorf("expected nothing to send:\n%s", r.errs)
	}
	if !strings.Contains(r.out.String(), "1 restored") {
		t.Errorf("expected the mutated file to be restored:\n%s", r.out)
	}
	if b, _ := os.ReadFile(filepath.Join(wc, "sub", "b.txt")); string(b) != "bravo\n" {
		t.Errorf("sub/b.txt not restored: %q", b)
	}

	// An unchanged file keeps its mtime across runs.
	aInfo1, _ := os.Stat(filepath.Join(wc, "a.txt"))
	r.run("0")
	aInfo2, _ := os.Stat(filepath.Join(wc, "a.txt"))
	if !aInfo1.ModTime().Equal(aInfo2.ModTime()) {
		t.Errorf("unchanged a.txt was rewritten: %v -> %v", aInfo1.ModTime(), aInfo2.ModTime())
	}

	// Prune: a copy used today is not offered; one unused for 31 days is,
	// and goes on request, side files too.
	h, _ := r.ctrl.Hosts.Find("loop")
	ctx := context.Background()
	if list, err := r.ctrl.Prune(ctx, h, 30, nil); err != nil || len(list.Copies) != 0 {
		t.Fatalf("prune listed a fresh copy: %v %v", list, err)
	}
	old := time.Now().Add(-31 * 24 * time.Hour)
	for _, p := range []string{wc, wc + ".wfstate", wc + ".wfsource"} {
		os.Chtimes(p, old, old)
	}
	list, err := r.ctrl.Prune(ctx, h, 30, nil)
	if err != nil || len(list.Copies) != 1 || list.Copies[0].SizeBytes == 0 || list.Copies[0].SourcePath == "" {
		t.Fatalf("prune list: %v %v", list, err)
	}
	if _, err := os.Stat(wc); err != nil {
		t.Fatal("listing removed the copy")
	}
	pr, err := r.ctrl.Prune(ctx, h, 30, []string{list.Copies[0].Slug, "wf-nothing-00000000"})
	if err != nil || len(pr.Copies) != 2 {
		t.Fatalf("prune: %v %v", pr, err)
	}
	for _, c := range pr.Copies {
		if c.Slug == list.Copies[0].Slug && !c.Removed || c.Slug != list.Copies[0].Slug && c.KeptBecause == "" {
			t.Errorf("prune result: %+v", c)
		}
	}
	for _, p := range []string{wc, wc + ".wfstate", wc + ".wfsource"} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s survived prune", p)
		}
	}
	// The next run rebuilds the copy from scratch.
	if res := r.run("0"); res.ExitCode != 0 {
		t.Fatalf("run after prune: %d\n%s%s", res.ExitCode, r.errs, r.out)
	}
}

func TestDaemonRefusesCommandsOffTheAllowlist(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()
	r.run("0") // stages workfarm.toml in the worker store

	h, _ := r.ctrl.Hosts.Find("loop")
	conn, err := r.ctrl.Connect(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	snap, err := manifest.Hash(r.proj, []string{"workfarm.toml"}, manifest.OpenCache(filepath.Join(r.root, "cache.gob")))
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Jobs.Submit(context.Background(), &wfpb.SubmitRequest{
		Snapshot: snap, Command: []string{"cmd", "/c", "echo", "hi"},
		Source: &wfpb.SourceIdentity{Path: r.proj},
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", err)
	}

	// A path that escapes the working copy is refused before anything runs.
	bad := &wfpb.Manifest{Files: append(snap.Files, &wfpb.FileEntry{Path: "../evil.txt", Hash: snap.Files[0].Hash})}
	_, err = conn.Jobs.Submit(context.Background(), &wfpb.SubmitRequest{
		Snapshot: bad, Command: []string{bin.testjob}, Source: &wfpb.SourceIdentity{Path: r.proj},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("want InvalidArgument for ../ path, got %v", err)
	}
}

func TestUnpairedControllerIsDropped(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	// A second controller that pins the right daemon but was never approved.
	other, err := controller.New(filepath.Join(r.root, "other"))
	if err != nil {
		t.Fatal(err)
	}
	other.NoDiscovery = true
	h, _ := r.ctrl.Hosts.Find("loop")
	if _, err := other.Connect(context.Background(), h); err == nil {
		t.Fatal("an unpaired controller connected")
	}
	// And it cannot even request pairing while the window is closed.
	if _, err := other.Pair(context.Background(), controller.PairOptions{Address: r.addr, Timeout: time.Second}); err == nil {
		t.Fatal("pairing succeeded with the window closed")
	}
	// Once the worker opens the window, it can.
	if _, err := r.dtrust.OpenWindow(time.Minute); err != nil {
		t.Fatal(err)
	}
	other.Err = io.Discard
	if err := r.pair(other, "loop2"); err != nil {
		t.Fatalf("pairing with the window open: %v", err)
	}
}

func TestPinnedDaemonMismatchIsRefused(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	h, _ := r.ctrl.Hosts.Find("loop")
	h.Fingerprint = strings.Repeat("0", 64)
	if _, err := r.ctrl.Connect(context.Background(), h); err == nil {
		t.Fatal("connected to a daemon whose certificate does not match the pin")
	}
}
