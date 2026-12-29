package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/launcher"
	"github.com/darchambault/workfarm/internal/release"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/wfpb"
)

func build(t *testing.T, out, pkg, ver string) string {
	t.Helper()
	args := []string{"build", "-o", out}
	if ver != "" {
		args = append(args, "-ldflags", "-X github.com/darchambault/workfarm/internal/version.Version="+ver)
	}
	if b, err := exec.Command("go", append(args, pkg)...).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, b)
	}
	return out
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type install struct {
	t        *testing.T
	lay      launcher.Layout
	addr     string
	port     int
	key      release.FileKey
	ctrl     *controller.Controller
	errs     *syncBuffer
	launched []*exec.Cmd
	logs     *syncBuffer
}

// startLauncher runs a launcher as a worker's logon task would.
func (in *install) startLauncher() *exec.Cmd {
	in.t.Helper()
	cmd := exec.Command(in.lay.Launcher(), "--", "--listen", in.addr, "--no-announce", "--workgate", bin.workgate)
	cmd.Env = append(os.Environ(), "WORKFARM_HOME="+in.lay.Data)
	cmd.Stdout, cmd.Stderr = in.logs, in.logs
	if err := cmd.Start(); err != nil {
		in.t.Fatal(err)
	}
	in.launched = append(in.launched, cmd)
	in.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd
}

// hello connects and returns the daemon's Hello, waiting for it to answer.
func (in *install) hello(want string) *wfpb.HelloResponse {
	in.t.Helper()
	h, _ := in.ctrl.Hosts.Find("w")
	deadline := time.Now().Add(90 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		conn, err := in.ctrl.Connect(ctx, h)
		cancel()
		if err == nil {
			conn.Close()
			if want == "" || conn.Hello.Version == want {
				return conn.Hello
			}
		}
		if time.Now().After(deadline) {
			in.t.Fatalf("the worker did not run %s within 90s (last: %v %v)\ncontroller:\n%s\nlauncher log:\n%s\ndaemon log:\n%s",
				want, err, conn, in.errs, readFile(in.lay.LauncherLog()), readFile(in.lay.DaemonLog()))
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func readFile(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

func newInstall(t *testing.T) *install {
	root := t.TempDir()
	lay := launcher.Layout{Install: filepath.Join(root, "programs"), Data: filepath.Join(root, "data")}
	os.MkdirAll(filepath.Join(lay.Install, "versions"), 0o755)
	build(t, filepath.Join(lay.Install, exe("workfarm")), "github.com/darchambault/workfarm/cmd/workfarm", "0.9.0")
	build(t, filepath.Join(lay.Install, exe("workfarm-launcher")), "github.com/darchambault/workfarm/cmd/workfarm-launcher", "0.9.0")
	key, err := release.NewFileKey(filepath.Join(root, "throwaway-release.key"))
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(home.Daemon(lay.Data), 0o755)
	if err := release.WritePublic(filepath.Join(home.Daemon(lay.Data), "release.pub"), key.Public()); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	in := &install{t: t, lay: lay, port: port, addr: fmt.Sprintf("127.0.0.1:%d", port), key: key, errs: &syncBuffer{}, logs: &syncBuffer{}}
	in.startLauncher()
	t.Cleanup(func() {
		// A launcher started by another (a launcher update) is no child of
		// the test: stop whichever runs now.
		var info struct{ PID int }
		if b, err := os.ReadFile(filepath.Join(lay.Data, "launcher", "control.json")); err == nil {
			json.Unmarshal(b, &info)
			if p, err := os.FindProcess(info.PID); err == nil && info.PID != os.Getpid() {
				p.Kill()
				time.Sleep(500 * time.Millisecond)
			}
		}
	})

	c, err := controller.New(filepath.Join(root, "ctrl"))
	if err != nil {
		t.Fatal(err)
	}
	c.NoDiscovery = true
	c.Err, c.Out = in.errs, in.errs
	in.ctrl = c
	deadline := time.Now().Add(60 * time.Second)
	for {
		err := pairWith(c, in.addr, trust.Daemon{Dir: home.Daemon(lay.Data)}, "w")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pair: %v\nlauncher:\n%s\ndaemon:\n%s", err, readFile(lay.LauncherLog()), readFile(lay.DaemonLog()))
		}
		time.Sleep(300 * time.Millisecond)
	}
	return in
}

func (in *install) add(kind, ver, binary string) {
	in.t.Helper()
	m := release.Manifest{Kind: kind, Version: ver}
	m.OS, m.Arch = goosArch()
	if _, err := in.ctrl.Releases().Add(in.key, m, binary); err != nil {
		in.t.Fatal(err)
	}
}

// The milestone 4 check: a release installs itself, and a deliberately
// broken one rolls back by itself and says why.
func TestSelfUpdateAndRollback(t *testing.T) {
	in := newInstall(t)
	h := in.hello("0.9.0")
	if h.LauncherVersion != "0.9.0" || h.ReleaseKey != release.KeyID(in.key.Public()) {
		t.Fatalf("hello: launcher %q, key %q", h.LauncherVersion, h.ReleaseKey)
	}

	// A good release: offered on connect, installed when idle.
	tmp := t.TempDir()
	in.add(release.KindDaemon, "0.9.1", build(t, filepath.Join(tmp, exe("wf-0.9.1")), "github.com/darchambault/workfarm/cmd/workfarm", "0.9.1"))
	in.hello("0.9.0")
	if !strings.Contains(in.errs.String(), "sent daemon 0.9.1") {
		t.Fatalf("the release was not sent:\n%s", in.errs)
	}
	in.hello("0.9.1")
	st := launcher.ReadState(in.lay)
	if st.Active != "0.9.1" || st.Previous != "0.9.0" {
		t.Errorf("state after the update: %+v", st)
	}

	// A broken release, signed like any other.
	in.add(release.KindDaemon, "0.9.2", build(t, filepath.Join(tmp, exe("wf-0.9.2")), "github.com/darchambault/workfarm/internal/testutil/brokendaemon", ""))
	in.errs.Reset()
	in.hello("")
	deadline := time.Now().Add(90 * time.Second)
	var report string
	for report == "" {
		if time.Now().After(deadline) {
			t.Fatalf("no failure was reported\ncontroller:\n%s\nlauncher log:\n%s", in.errs, readFile(in.lay.LauncherLog()))
		}
		time.Sleep(500 * time.Millisecond)
		h := in.hello("")
		if h.Version != "0.9.1" {
			t.Fatalf("the worker runs %s after a broken release, not 0.9.1", h.Version)
		}
		report = h.UpdateFailure
	}
	for _, want := range []string{"daemon 0.9.2", "rolled back to 0.9.1", "exited (exit code 3) before it was ready", "deliberately broken"} {
		if !strings.Contains(report, want) {
			t.Errorf("the failure report lacks %q: %s", want, report)
		}
	}
	// Reported once to this controller; the bad version is not taken again.
	if h := in.hello("0.9.1"); h.UpdateFailure != "" {
		t.Errorf("the failure was reported twice: %s", h.UpdateFailure)
	}
	in.hello("0.9.1")
	in.hello("0.9.1")
	if n := strings.Count(in.errs.String(), "is marked bad here"); n != 1 {
		t.Errorf("the refused offer was reported %d times:\n%s", n, in.errs)
	}

	// A signed rollback goes back and marks the version it leaves.
	hst, _ := in.ctrl.Hosts.Find("w")
	if _, err := in.ctrl.Rollback(context.Background(), hst, in.key, "0.9.0", "test"); err != nil {
		t.Fatal(err)
	}
	in.hello("0.9.0")
	st = launcher.ReadState(in.lay)
	if _, bad := st.Bad[launcher.BadKey(release.KindDaemon, "0.9.1")]; !bad {
		t.Errorf("0.9.1 is not marked bad after the rollback: %+v", st)
	}
	// One signed by another key is refused.
	other, _ := release.NewFileKey(filepath.Join(tmp, "other.key"))
	if _, err := in.ctrl.Rollback(context.Background(), hst, other, "0.9.1", ""); err == nil || !strings.Contains(err.Error(), "not signed by this worker's release key") {
		t.Errorf("a rollback signed by another key: %v", err)
	}
}

// A second launcher takes over from the first; the worker keeps answering.
func TestLauncherTakeover(t *testing.T) {
	in := newInstall(t)
	in.hello("0.9.0")
	first := in.launched[0]
	done := make(chan error, 1)
	go func() { done <- first.Wait() }()
	in.startLauncher()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatalf("the first launcher did not hand over\n%s", in.logs)
	}
	in.hello("0.9.0")
	if !strings.Contains(readFile(in.lay.LauncherLog()), "takes over") {
		t.Errorf("no takeover in the launcher log:\n%s", readFile(in.lay.LauncherLog()))
	}
}

// A launcher release replaces the launcher by the rename trick.
func TestLauncherUpdate(t *testing.T) {
	in := newInstall(t)
	in.hello("0.9.0")
	tmp := t.TempDir()
	in.add(release.KindLauncher, "0.9.1", build(t, filepath.Join(tmp, exe("launcher-0.9.1")), "github.com/darchambault/workfarm/cmd/workfarm-launcher", "0.9.1"))
	deadline := time.Now().Add(90 * time.Second)
	for {
		if h := in.hello(""); h.LauncherVersion == "0.9.1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the launcher was not updated\ncontroller:\n%s\nlauncher log:\n%s", in.errs, readFile(in.lay.LauncherLog()))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func goosArch() (string, string) { return runtime.GOOS, runtime.GOARCH }
