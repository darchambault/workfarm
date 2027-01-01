package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/farm"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/localhttp"
	"github.com/darchambault/workfarm/internal/procguard"
	"github.com/darchambault/workfarm/internal/runner"
	"github.com/darchambault/workfarm/internal/wgstatus"
)

// kept are the programs that start and stop work on, in starting order.
var kept = []string{"dispatcher", "runner"}

func keptDir(what string) string {
	if what == "runner" {
		return home.Runner(root())
	}
	return home.Dispatcher(root())
}

func keptLog(what string) string { return filepath.Join(keptDir(what), what+".log") }

// cmdStart starts the dispatcher and the runner in the background.
func cmdStart(args []string) int {
	fs := newFlags("start")
	at := fs.Bool("at-logon", false, "also do this at every logon (Windows)")
	notAt := fs.Bool("not-at-logon", false, "no longer do this at logon; nothing is started now")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *at && *notAt {
		return exitUsage
	}
	exe, err := os.Executable()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	if *at || *notAt {
		if err := startAtLogon(exe, *at); err != nil {
			return fail(exitInternal, "%v", err)
		}
		if *notAt {
			fmt.Println("workfarm no longer starts at logon.")
			return 0
		}
		fmt.Println("workfarm starts at every logon.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, what := range kept {
		cl := localhttp.Client{Dir: keptDir(what)}
		if _, err := cl.URL(); err == nil && answers(ctx, what) {
			fmt.Printf("The %s is running already.\n", what)
			continue
		}
		cmd := exec.Command(exe, "keep", what)
		cmd.Dir = root()
		if err := os.MkdirAll(cmd.Dir, 0o755); err != nil {
			return fail(exitInternal, "%v", err)
		}
		controller.Detach(cmd)
		if err := cmd.Start(); err != nil {
			return fail(exitInternal, "start the %s: %v", what, err)
		}
		cmd.Process.Release()
		for !answers(ctx, what) {
			select {
			case <-ctx.Done():
				return fail(1, "the %s did not start: see %s", what, keptLog(what))
			case <-time.After(200 * time.Millisecond):
			}
		}
		fmt.Printf("Started the %s; log: %s\n", what, keptLog(what))
	}
	return 0
}

func answers(ctx context.Context, what string) bool {
	if what == "runner" {
		_, err := runner.Client{Dir: keptDir(what)}.Check(ctx, nil)
		return err == nil
	}
	return farm.Client{Root: root()}.Running(ctx)
}

// cmdKeep runs the dispatcher or the runner and starts it again if it fails.
// It ends when that program ends well, which `workfarm stop` makes it do.
func cmdKeep(args []string) int {
	if len(args) != 1 || !slices.Contains(kept, args[0]) {
		return fail(exitUsage, "keep is run by `workfarm start`: workfarm keep dispatcher|runner")
	}
	what := args[0]
	exe, err := os.Executable()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	if err := os.MkdirAll(keptDir(what), 0o700); err != nil {
		return fail(exitInternal, "%v", err)
	}
	path := keptLog(what)
	if in, err := os.Stat(path); err == nil && in.Size() > 5<<20 {
		os.Rename(path, path+".old")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	defer f.Close()
	l := log.New(f, "", log.LstdFlags)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	wait := time.Second
	for {
		began := time.Now()
		cmd := exec.Command(exe, what)
		cmd.Stdout, cmd.Stderr = f, f
		procguard.Setup(cmd)
		err := cmd.Start()
		if err == nil {
			guard, gerr := procguard.New(cmd.Process)
			if gerr != nil {
				l.Printf("could not tie the %s to its keeper: %v", what, gerr)
			}
			err = cmd.Wait()
			if guard != nil {
				guard.Close()
			}
		}
		if err == nil || ctx.Err() != nil {
			return 0
		}
		if time.Since(began) > time.Minute {
			wait = time.Second
		}
		l.Printf("the %s ended: %v; starting it again in %s", what, err, wait)
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(wait):
		}
		wait = min(2*wait, time.Minute)
	}
}

func cmdStop(args []string) int {
	fs := newFlags("stop")
	force := fs.Bool("force", false, "also when jobs run on this machine: they end")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The dispatcher goes first, so that no job starts after the look.
	if err := shutDown(ctx, "dispatcher"); err != nil {
		return fail(1, "stop the dispatcher: %v", err)
	}
	acc, err := runner.Client{Dir: keptDir("runner")}.Check(ctx, nil)
	if err == nil && len(acc.Jobs) > 0 && !*force {
		return fail(1, "the dispatcher is stopped, but the runner still runs %d job(s): `workfarm start` goes on with them, `workfarm stop --force` ends them", len(acc.Jobs))
	}
	if err := shutDown(ctx, "runner"); err != nil {
		return fail(1, "stop the runner: %v", err)
	}
	return 0
}

func shutDown(ctx context.Context, what string) error {
	err := localhttp.Client{Dir: keptDir(what)}.Shutdown(ctx)
	if errors.Is(err, localhttp.ErrNotRunning) {
		fmt.Printf("The %s was not running.\n", what)
		return nil
	}
	if err == nil {
		fmt.Printf("Stopped the %s.\n", what)
	}
	return err
}

// ---- workgate's place --------------------------------------------------------

// setAside is where the real workgate waits while the stand-in has its place.
func setAside(gate string) string {
	ext := filepath.Ext(gate)
	return strings.TrimSuffix(gate, ext) + "-original" + ext
}

// gateIdle checks that a workgate has nothing running or waiting.
func gateIdle(gate string) error {
	qs, ok := wgstatus.Read(gate)
	if !ok {
		return fmt.Errorf("%s does not report its queue", gate)
	}
	for name, q := range qs {
		if q.Running+q.Waiting > 0 {
			return fmt.Errorf("workgate is in use (%s: %d running, %d waiting): try again when its queue is empty", name, q.Running, q.Waiting)
		}
	}
	return nil
}

// mayLockHere counts the live jobs that hold locks on this machine or may
// still get them. A job that another machine has holds its locks there.
func mayLockHere(runners []dispatch.Runner, jobs []dispatch.Job) int {
	n := 0
	for _, j := range jobs {
		elsewhere := slices.ContainsFunc(runners, func(r dispatch.Runner) bool { return r.Name == j.Runner && !r.Local })
		if j.State == dispatch.Waiting || !elsewhere {
			n++
		}
	}
	return n
}

func cmdReplaceWorkgate(args []string) int {
	fs := newFlags("replace-workgate")
	undo := fs.Bool("undo", false, "bring the real workgate back")
	path := fs.String("workgate", "", "the workgate program (default: the one on PATH)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	gate := *path
	if gate == "" {
		p, err := exec.LookPath("workgate")
		if err != nil {
			return fail(1, "workgate is not on the PATH")
		}
		gate = p
	}
	gate, err := filepath.Abs(gate)
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	ctx, aside, is := context.Background(), setAside(gate), wgstatus.StandIn(gate)
	if *undo {
		if !is {
			return fail(1, "%s is not the stand-in", gate)
		}
		// Those jobs hold locks that the real workgate would not know of.
		s, err := farm.Client{Root: root()}.State(ctx)
		if err != nil {
			return fail(1, "the dispatcher must answer, to be sure that nothing runs: %v", err)
		}
		if n := mayLockHere(s.Runners, s.Jobs); n > 0 {
			return fail(1, "the dispatcher still has %d job(s) that run here or wait: try again when they are done", n)
		}
		if _, err := os.Stat(aside); err != nil {
			return fail(1, "the real workgate is not at %s", aside)
		}
		if err := swapIn(aside, gate); err != nil {
			return fail(exitInternal, "%v", err)
		}
		fmt.Printf("workgate is back at %s.\n", gate)
		return 0
	}
	if is {
		fmt.Println("The stand-in has workgate's place already.")
		return 0
	}
	s, err := farm.Client{Root: root()}.State(ctx)
	if err != nil {
		return fail(1, "start the dispatcher first, with `workfarm start`: %v", err)
	}
	if !slices.ContainsFunc(s.Runners, func(r dispatch.Runner) bool { return r.Local && r.Online }) {
		return fail(1, "this machine's runner is not online: start it with `workfarm start`")
	}
	if err := gateIdle(gate); err != nil {
		return fail(1, "%v", err)
	}
	self, err := os.Executable()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	fresh := gate + ".new"
	if err := copyProgram(self, fresh); err != nil {
		return fail(exitInternal, "%v", err)
	}
	if err := os.Rename(gate, aside); err != nil {
		os.Remove(fresh)
		return fail(exitInternal, "%v", err)
	}
	back := func(why error) int {
		if err := swapIn(aside, gate); err != nil {
			return fail(exitInternal, "%v; and putting workgate back failed: %v; it is at %s", why, err, aside)
		}
		os.Remove(fresh)
		return fail(1, "%v; workgate keeps its place", why)
	}
	// Somebody may have started one between the look and the rename.
	if err := gateIdle(aside); err != nil {
		return back(err)
	}
	if err := os.Rename(fresh, gate); err != nil {
		return back(err)
	}
	if !wgstatus.StandIn(gate) {
		return back(errors.New("the stand-in does not work"))
	}
	fmt.Printf("%s now sends its work to the dispatcher. The real one is kept as %s; `workfarm replace-workgate --undo` brings it back.\n", gate, aside)
	return 0
}

// swapIn moves src to dst, whose program may be running: Windows lets a
// running program be renamed, not overwritten.
func swapIn(src, dst string) error {
	old := fmt.Sprintf("%s.old-%d", dst, time.Now().UnixNano())
	moved := os.Rename(dst, old) == nil
	if err := os.Rename(src, dst); err != nil {
		if moved {
			os.Rename(old, dst)
		}
		return err
	}
	os.Remove(old) // fails while it runs; then it only takes up space
	return nil
}

func copyProgram(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o755)
}

const logonTask = "workfarm-dispatcher"

// startAtLogon registers, or removes, the task that runs `workfarm start`.
func startAtLogon(exe string, on bool) error {
	if runtime.GOOS != "windows" {
		return errors.New("--at-logon works on Windows only; elsewhere, run `workfarm start` from your session's startup")
	}
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	script := "Unregister-ScheduledTask -TaskName " + q(logonTask) + " -Confirm:$false -ErrorAction SilentlyContinue; exit 0"
	if on {
		script = fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$a = New-ScheduledTaskAction -Execute %s -Argument 'start' -WorkingDirectory %s
$t = New-ScheduledTaskTrigger -AtLogOn -User $user
$s = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
$p = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName %s -Action $a -Trigger $t -Settings $s -Principal $p -Force | Out-Null
`, q(exe), q(filepath.Dir(exe)), q(logonTask))
	}
	if out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput(); err != nil {
		return fmt.Errorf("the logon task: %v\n%s", err, out)
	}
	return nil
}
