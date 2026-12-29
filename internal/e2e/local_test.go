package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/darchambault/workfarm/internal/controller"
)

// --host local runs in the project folder under this machine's workgate;
// --host auto weighs this machine against the workers.
func TestLocalRuns(t *testing.T) {
	r := newRig(t)
	if err := r.pair(r.ctrl, "loop"); err != nil {
		t.Fatal(err)
	}
	r.makeProject()
	// A local run writes its results into the project itself.
	r.write(".gitignore", "ignored.txt\nout/\ncache/\n")
	ctx := context.Background()
	run := func(host string, args ...string) *controller.RunResult {
		t.Helper()
		r.out.Reset()
		r.errs.Reset()
		res, err := r.ctrl.Run(ctx, controller.RunOptions{Root: r.proj, Host: host, Command: append([]string{bin.testjob}, args...)})
		if err != nil {
			t.Fatalf("run --host %s: %v\n%s%s", host, err, r.errs, r.out)
		}
		return res
	}

	if _, err := r.ctrl.Run(ctx, controller.RunOptions{Root: r.proj, Host: "local", Command: []string{bin.testjob, "0"}}); err == nil {
		t.Fatal("--host local ran without a local workgate")
	}
	r.ctrl.LocalWorkgate = bin.workgate

	res := run("local", "3", "touch=out/local.txt")
	if res.ExitCode != 3 || res.Host != "local" {
		t.Fatalf("local run: %+v\n%s%s", res, r.errs, r.out)
	}
	if _, err := os.Stat(filepath.Join(r.proj, "out", "local.txt")); err != nil {
		t.Errorf("the local run did not work in the project folder: %v", err)
	}
	if !strings.Contains(r.out.String(), `Acquired "`) || strings.Contains(r.errs.String(), "send:") {
		t.Errorf("expected a workgate hold and nothing sent:\n%s%s", r.errs, r.out)
	}

	// Both idle: the worker wins the tie.
	if res := run("auto", "0"); res.Host != "loop" || !strings.Contains(r.errs.String(), "host auto:    local") {
		t.Errorf("idle tie: ran on %s\n%s", res.Host, r.errs)
	}

	// This machine busy on the folder's resource: the worker.
	res0 := filepath.Join(r.root, "status.txt")
	os.WriteFile(res0, []byte("RESOURCE: "+localResource(r.proj)+"\n\nRUNNING\n  abc123   pid 1  00:01    P3  x [y]\n"), 0o644)
	t.Setenv("FAKEWORKGATE_STATUS", res0)
	if res := run("auto", "0"); res.Host != "loop" {
		t.Errorf("busy here: ran on %s\n%s", res.Host, r.errs)
	}
	os.Remove(res0)

	// The worker busy with a job: this machine.
	if _, err := r.ctrl.Run(ctx, controller.RunOptions{Root: r.proj, Host: "loop", Detach: true,
		Command: []string{bin.testjob, "0", "sleep=3s"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if res := run("auto", "0", "touch=out/auto.txt"); res.Host != "local" {
		t.Errorf("worker busy: ran on %s\n%s", res.Host, r.errs)
	}
	if _, err := os.Stat(filepath.Join(r.proj, "out", "auto.txt")); err != nil {
		t.Error("auto did not run here")
	}

	// [local] auto = false keeps auto off this machine.
	cfg, _ := os.ReadFile(filepath.Join(r.proj, "workfarm.toml"))
	r.write("workfarm.toml", string(cfg)+"\n[local]\nauto = false\n")
	if res := run("auto", "0"); res.Host != "loop" {
		t.Errorf("auto = false: ran on %s", res.Host)
	}
	time.Sleep(3 * time.Second)
}

func localResource(root string) string {
	var b strings.Builder
	dash := false
	for _, c := range strings.ToLower(filepath.Clean(root)) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			b.WriteRune(c)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 64 {
		s = strings.TrimLeft(s[len(s)-64:], "-")
	}
	return s
}
