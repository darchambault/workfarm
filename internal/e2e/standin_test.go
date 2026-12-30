package e2e

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/darchambault/workfarm/internal/dispatch"
)

// gated runs the program at gate, wherever it is, as a script would.
func (f *farmRig) gated(gate, dir string, args ...string) (stdout, stderr string, code int) {
	f.t.Helper()
	cmd := f.command(args...)
	cmd.Path, cmd.Args[0], cmd.Dir = gate, gate, dir
	var o, e lockedBuffer
	cmd.Stdout, cmd.Stderr = &o, &e
	cmd.Run()
	return o.String(), e.String(), cmd.ProcessState.ExitCode()
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err == nil {
		os.MkdirAll(filepath.Dir(dst), 0o755)
		err = os.WriteFile(dst, b, 0o755)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestFarmStandIn(t *testing.T) {
	t.Parallel()
	gate := filepath.Join(t.TempDir(), exe("workgate"))
	copyFile(t, bin.workgate, gate)
	f := newFarm(t, gate) // this runner went through the real one until now
	if out, code := f.cli("replace-workgate", "--workgate", gate, "--undo"); code == 0 {
		t.Fatalf("undid what was not done\n%s", out)
	}
	if out, code := f.cli("replace-workgate", "--workgate", gate); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if out, code := f.cli("replace-workgate", "--workgate", gate); code != 0 || !strings.Contains(out, "already") {
		t.Fatalf("exit %d\n%s", code, out)
	}

	// The project lists testjob for any machine; through the stand-in it runs
	// here, in the folder it was given in.
	sub := filepath.Join(f.proj, "deep er")
	os.MkdirAll(sub, 0o755)
	stdout, stderr, code := f.gated(gate, sub, "run", "gpu,unity", "--label", "two words", "--priority=2", "--", bin.testjob, "7", "touch=here.txt", "env=FARM_TEST")
	if code != 7 {
		t.Fatalf("exit %d, want 7\n%s%s", code, stdout, stderr)
	}
	has(t, stdout, "run: 1", "env: from the terminal")
	has(t, stderr, "stderr line", `[workgate] Acquired "gpu", "unity"`, `[workgate] Released "gpu", "unity"`)
	if strings.Contains(stdout, "stderr line") || strings.Contains(stdout, "[work") || strings.Count(stderr, "Acquired") != 1 {
		t.Errorf("mixed up output\n--- out\n%s--- err\n%s", stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(sub, "here.txt")); err != nil {
		t.Error(err)
	}

	for _, args := range [][]string{{}, {"nope"}, {"run", "gpu"}, {"run", "--", "x"}, {"run", "gpu", "--"}, {"run", "gpu", "--priority", "9", "--", "x"}} {
		if _, stderr, code := f.gated(gate, sub, args...); code != 2 || stderr == "" {
			t.Errorf("%q: exit %d, want 2\n%s", args, code, stderr)
		}
	}
	if _, stderr, code := f.gated(gate, sub, "run", "gpu", "--", "no-such-program"); code != 127 {
		t.Errorf("exit %d, want 127\n%s", code, stderr)
	}

	// It waits behind a job of the dispatcher, and shows both as workgate does.
	first := f.queue("--host", "local", "--resource", "gpu", "--", bin.testjob, "0", "sleep=60s")
	f.until("the first runs", func(s dispatch.Snapshot) bool { return job(s, first).State == dispatch.Running })
	second := f.command("run", "gpu", "--label", "behind", "--", bin.testjob, "0", "sleep=60s")
	second.Path, second.Args[0] = gate, gate
	var said lockedBuffer
	second.Stdout, second.Stderr = io.Discard, &said
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { second.Process.Kill(); second.Wait() })
	f.until("the second waits", func(s dispatch.Snapshot) bool { return len(s.Jobs) == 2 })
	stdout, _, _ = f.gated(gate, sub, "status", "GPU", "--json")
	var doc struct {
		Resources []struct {
			Resource         string
			Running, Waiting []struct {
				ID, Label, Command string
				Priority           int
				AcquiredAt         string `json:"acquired_at"`
			}
		}
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if len(doc.Resources) != 1 || len(doc.Resources[0].Running) != 1 || len(doc.Resources[0].Waiting) != 1 ||
		doc.Resources[0].Running[0].AcquiredAt == "" || doc.Resources[0].Waiting[0].Label != "behind" {
		t.Fatalf("status: %s", stdout)
	}
	if out, code := f.cli("replace-workgate", "--workgate", gate, "--undo"); code == 0 {
		t.Fatalf("undone while jobs run\n%s", out)
	}
	f.cli("cancel", first)
	f.until("the second runs", func(s dispatch.Snapshot) bool { return len(s.Jobs) == 1 && s.Jobs[0].State == dispatch.Running })
	has(t, said.String(), "Queued for")

	if runtime.GOOS != "windows" { // Go cannot send a Ctrl+C there
		second.Process.Signal(os.Interrupt)
		second.Wait()
		if c := second.ProcessState.ExitCode(); c != 130 {
			t.Errorf("exit %d after an interrupt, want 130\n%s", c, &said)
		}
	} else {
		f.cli("cancel", func() string { s, _ := f.state(); return s.Jobs[0].ID }())
	}
	f.until("the job is gone", func(s dispatch.Snapshot) bool { return len(s.Jobs) == 0 })

	if out, code := f.cli("replace-workgate", "--workgate", gate, "--undo"); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	a, _ := os.ReadFile(gate)
	b, _ := os.ReadFile(bin.workgate)
	if string(a) != string(b) {
		t.Error("the real workgate did not come back")
	}
	if out, code := f.cli("run", "--host", "local", "--resource", "gpu", "--", bin.testjob, "0"); code != 0 || !strings.Contains(out, "[workgate] Acquired") {
		t.Errorf("exit %d, want a job through workgate again\n%s", code, out)
	}
}

// start leaves both programs running, brings one back that dies, and stop
// ends them.
func TestFarmStartStop(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.makeProject()
	f := &farmRig{rig: r, home: filepath.Join(r.root, "near"), log: &lockedBuffer{}}
	t.Cleanup(func() { f.cli("stop", "--force") })
	if out, code := f.cli("stop"); code != 0 || !strings.Contains(out, "was not running") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{"Started the runner", "runner is running already"} {
		if out, code := f.cli("start"); code != 0 || !strings.Contains(out, want) {
			t.Fatalf("exit %d, want %q\n%s", code, want, out)
		}
	}
	online := func(s dispatch.Snapshot) bool {
		return len(s.Runners) == 1 && s.Runners[0].Online && s.Runners[0].Specs != nil
	}
	f.until("the runner is online", online)
	if runtime.GOOS == "linux" {
		out, err := exec.Command("pgrep", "-f", "^"+bin.workfarm+" dispatcher$").Output()
		if err != nil {
			t.Fatal("no dispatcher process:", err)
		}
		for _, pid := range strings.Fields(string(out)) {
			env, _ := os.ReadFile("/proc/" + pid + "/environ")
			if strings.Contains(string(env), "WORKFARM_HOME="+f.home+"\x00") {
				exec.Command("kill", "-9", pid).Run()
			}
		}
		time.Sleep(300 * time.Millisecond)
		f.until("the dispatcher is back", online)
	}
	id := f.queue("--host", "local", "--resource", "workfarm-test", "--", bin.testjob, "0", "sleep=60s")
	f.until("it runs", func(s dispatch.Snapshot) bool { return job(s, id).State == dispatch.Running })
	if out, code := f.cli("stop"); code != 1 || !strings.Contains(out, "1 job") {
		t.Fatalf("exit %d, want a refusal\n%s", code, out)
	}
	if out, code := f.cli("start"); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	s := f.until("the runner is online", online)
	if job(s, id).State != dispatch.Running {
		t.Errorf("the job did not go on: %+v", job(s, id))
	}
	if out, code := f.cli("stop", "--force"); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if _, err := f.state(); err == nil {
		t.Error("the dispatcher still answers")
	}
}
