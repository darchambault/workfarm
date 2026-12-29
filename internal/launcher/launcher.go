package launcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/darchambault/workfarm/internal/awake"
	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/release"
	"github.com/darchambault/workfarm/internal/version"
)

// Options configures Run.
type Options struct {
	Layout     Layout
	DaemonArgs []string // after `workfarm daemon`
	StayAwake  bool     // hold the machine awake on AC power while running
	// TaskName is the Task Scheduler task that starts the launcher. A new
	// launcher is started through it, so it stays under the task's restart
	// policy. Empty: the new launcher is started directly.
	TaskName string
	Version  string // this launcher's version
	Log      *log.Logger
}

type evKind int

const (
	evHello evKind = iota
	evReady
	evSwap
	evTakeover
)

type event struct {
	kind evKind
	msg  Msg
	c    *conn
}

type child struct {
	cmd     *exec.Cmd
	version string
	conn    *conn
	exited  chan struct{}
	err     error
	tail    *tail
	guard   *jobGuard
	since   time.Time
}

func (c *child) alive() bool {
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

func (c *child) kill() {
	if c.guard != nil && c.guard.kill() == nil {
		return
	}
	c.cmd.Process.Kill()
}

type launcher struct {
	o       Options
	token   string
	st      State
	events  chan event
	pending []event
	d       *child
	swapped time.Time // when the running version was swapped in
}

// stability is how long a freshly swapped-in daemon must keep running for
// the update to count; an exit before then rolls it back.
const stability = 2 * time.Minute

// Run starts the daemon and keeps it running until ctx ends or a newer
// launcher takes over. If another launcher is running, Run takes over from
// it first: the machine is held awake from the start, so the hand-over never
// lets it sleep.
func Run(ctx context.Context, o Options) error {
	if o.Log == nil {
		o.Log = log.New(os.Stderr, "", log.LstdFlags)
	}
	if o.Layout.GOOS == "" {
		o.Layout.GOOS = goos
	}
	l := &launcher{o: o, token: newToken(), events: make(chan event, 16)}
	unhold := awake.Hold()
	defer func() { unhold() }()

	if err := os.MkdirAll(o.Layout.dir(), 0o755); err != nil {
		return err
	}
	unlock, err := l.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	removeRetry(o.Layout.Launcher() + ".old")

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer lis.Close()
	if err := fsutil.WriteJSON(o.Layout.controlFile(), controlInfo{Addr: lis.Addr().String(), Token: l.token, PID: os.Getpid(), Version: o.Version}); err != nil {
		return err
	}
	go l.accept(lis)

	if err := l.loadState(); err != nil {
		return err
	}
	if o.StayAwake {
		go awake.WhileOnAC(ctx)
	}
	l.o.Log.Printf("workfarm-launcher %s: daemon %s from %s", o.Version, l.st.Active, o.Layout.Daemon())

	l.d = l.startUntilHealthy(ctx, l.st.Active)
	if l.d == nil {
		return ctx.Err()
	}
	unhold()
	unhold = func() {}
	return l.loop(ctx)
}

// lock takes the launcher lock, taking over from a running launcher if
// needed.
func (l *launcher) lock(ctx context.Context) (func(), error) {
	path := l.o.Layout.lockFile()
	unlock, ok, err := fsutil.TryLock(path)
	if err != nil {
		return nil, err
	}
	if ok {
		return unlock, nil
	}
	var info controlInfo
	if err := fsutil.ReadJSON(l.o.Layout.controlFile(), &info); err != nil {
		return nil, fmt.Errorf("another launcher holds %s but left no control file: %w", path, err)
	}
	l.o.Log.Printf("taking over from launcher %s (pid %d)", info.Version, info.PID)
	nc, err := net.DialTimeout("tcp", info.Addr, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("reach the running launcher: %w", err)
	}
	c := newConn(nc)
	defer nc.Close()
	if err := c.send(Msg{Op: OpTakeover, Token: info.Token, Version: l.o.Version, PID: os.Getpid()}); err != nil {
		return nil, err
	}
	nc.SetReadDeadline(time.Now().Add(30 * time.Second))
	reply, err := c.recv()
	if err != nil || !reply.OK {
		return nil, fmt.Errorf("the running launcher refused to hand over: %v%s", err, reply.Error)
	}
	// It now stops its daemon (letting running jobs end) and exits.
	for {
		unlock, ok, err := fsutil.TryLock(path)
		if err != nil {
			return nil, err
		}
		if ok {
			return unlock, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (l *launcher) accept(lis net.Listener) {
	for {
		nc, err := lis.Accept()
		if err != nil {
			return
		}
		go l.serve(newConn(nc))
	}
}

// serve reads one control connection: a daemon (hello, then ready and
// swaps) or a launcher taking over.
func (l *launcher) serve(c *conn) {
	defer c.c.Close()
	c.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	first, err := c.recv()
	c.c.SetReadDeadline(time.Time{})
	if err != nil || first.Token != l.token {
		c.send(Msg{Error: "bad token"})
		return
	}
	switch first.Op {
	case OpTakeover:
		l.events <- event{kind: evTakeover, msg: first, c: c}
		// Keep the connection open until the reply is sent.
		c.recv()
		return
	case OpHello:
		l.events <- event{kind: evHello, msg: first, c: c}
	default:
		return
	}
	for {
		m, err := c.recv()
		if err != nil {
			return
		}
		switch m.Op {
		case OpReady:
			l.events <- event{kind: evReady, msg: m, c: c}
		case OpSwap:
			l.events <- event{kind: evSwap, msg: m, c: c}
		}
	}
}

func (l *launcher) saveState() {
	if err := fsutil.WriteJSON(l.o.Layout.StateFile(), l.st); err != nil {
		l.o.Log.Printf("save state: %v", err)
	}
}

// loadState reads the state and makes sure the running version also sits in
// versions\, so there is always something to go back to.
func (l *launcher) loadState() error {
	l.st = ReadState(l.o.Layout)
	if l.st.Bad == nil {
		l.st.Bad = map[string]string{}
	}
	lay := l.o.Layout
	if _, err := os.Stat(lay.Daemon()); err != nil {
		// A swap may have stopped between moving the old binary away and
		// putting the new one in place.
		if l.st.Active != "" && exists(lay.Version(release.KindDaemon, l.st.Active)) {
			if err := install(lay.Version(release.KindDaemon, l.st.Active), lay.Daemon()); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("no daemon at %s", lay.Daemon())
		}
	}
	v, err := binaryVersion(lay.Daemon())
	if err != nil {
		return err
	}
	if v != l.st.Active {
		l.st.Active = v
	}
	if keep := lay.Version(release.KindDaemon, v); !exists(keep) {
		if err := os.MkdirAll(filepath.Dir(keep), 0o755); err != nil {
			return err
		}
		if err := copyFile(lay.Daemon(), keep); err != nil {
			return err
		}
	}
	l.st.Launcher = l.o.Version
	l.saveState()
	return nil
}

// binaryVersion asks a workfarm binary its version.
func binaryVersion(path string) (string, error) {
	out, err := exec.Command(path, "version").Output()
	if err != nil {
		return "", fmt.Errorf("%s version: %w", path, err)
	}
	f := strings.Fields(string(out))
	if len(f) < 2 || f[0] != "workfarm" {
		return "", fmt.Errorf("%s version: unexpected output %q", path, out)
	}
	return f[1], nil
}

// start runs the daemon binary and waits until it is healthy: it said hello
// with the expected version, reported ready, and its port accepts.
func (l *launcher) start(v string) (*child, error) {
	lay := l.o.Layout
	cmd := exec.Command(lay.Daemon(), append([]string{"daemon"}, l.o.DaemonArgs...)...)
	addr := ""
	var info controlInfo
	if fsutil.ReadJSON(lay.controlFile(), &info) == nil {
		addr = info.Addr
	}
	cmd.Env = append(os.Environ(), EnvAddr+"="+addr, EnvToken+"="+l.token, EnvInstall+"="+lay.Install)
	cmd.Dir = lay.Install
	logf, err := os.OpenFile(lay.DaemonLog(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	t := &tail{max: 4 << 10}
	cmd.Stdout = io.MultiWriter(logf, t)
	cmd.Stderr = cmd.Stdout
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		logf.Close()
		return nil, fmt.Errorf("start %s: %w", lay.Daemon(), err)
	}
	c := &child{cmd: cmd, version: v, exited: make(chan struct{}), tail: t, since: time.Now()}
	c.guard = newJobGuard(cmd.Process)
	go func() {
		c.err = cmd.Wait()
		logf.Close()
		close(c.exited)
	}()

	fail := func(why string) (*child, error) {
		if c.alive() {
			c.kill()
			<-c.exited
		}
		if out := strings.TrimSpace(t.String()); out != "" {
			why += "; last output: " + lastLines(out, 3)
		}
		return nil, errors.New(why)
	}
	deadline := time.NewTimer(HealthTimeout)
	defer deadline.Stop()
	for {
		select {
		case ev := <-l.events:
			switch {
			case ev.kind == evHello && ev.msg.PID == cmd.Process.Pid:
				if ev.msg.Version != v {
					ev.c.send(Msg{Error: "unexpected version"})
					return fail(fmt.Sprintf("it reported version %s, not %s", ev.msg.Version, v))
				}
				c.conn = ev.c
				ev.c.send(Msg{OK: true, Launcher: l.o.Version})
			case ev.kind == evReady && c.conn != nil && ev.c == c.conn:
				nc, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(ev.msg.Port)), 5*time.Second)
				if err != nil {
					return fail(fmt.Sprintf("it reported ready, but its port %d does not accept: %v", ev.msg.Port, err))
				}
				nc.Close()
				return c, nil
			case ev.kind == evHello:
				ev.c.send(Msg{Error: "not the daemon this launcher started"})
			default:
				l.pending = append(l.pending, ev)
			}
		case <-c.exited:
			return fail(fmt.Sprintf("it exited (%s) before it was ready", exitText(c.err)))
		case <-deadline.C:
			return fail(fmt.Sprintf("it did not report ready within %s", HealthTimeout))
		}
	}
}

// startUntilHealthy starts version v, retrying with a growing pause, until
// it is healthy or ctx ends.
func (l *launcher) startUntilHealthy(ctx context.Context, v string) *child {
	pause := time.Second
	for {
		c, err := l.start(v)
		if err == nil {
			return c
		}
		l.o.Log.Printf("daemon %s did not start: %v; retrying in %s", v, err, pause)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pause):
		}
		pause = min(pause*2, time.Minute)
	}
}

func (l *launcher) next(ctx context.Context) (event, bool) {
	if len(l.pending) > 0 {
		ev := l.pending[0]
		l.pending = l.pending[1:]
		return ev, true
	}
	select {
	case ev := <-l.events:
		return ev, true
	default:
		return event{}, false
	}
}

func (l *launcher) loop(ctx context.Context) error {
	for {
		if ev, ok := l.next(ctx); ok {
			if done := l.handle(ctx, ev); done {
				return nil
			}
			continue
		}
		select {
		case ev := <-l.events:
			l.pending = append(l.pending, ev)
		case <-l.d.exited:
			l.daemonExited(ctx)
			if l.d == nil {
				return ctx.Err()
			}
		case <-ctx.Done():
			l.stopDaemon(10 * time.Second)
			return nil
		}
	}
}

// handle acts on one control event; it reports true when this launcher
// should exit.
func (l *launcher) handle(ctx context.Context, ev event) bool {
	switch ev.kind {
	case evTakeover:
		l.o.Log.Printf("launcher %s (pid %d) takes over; stopping the daemon", ev.msg.Version, ev.msg.PID)
		ev.c.send(Msg{OK: true})
		hold := awake.Hold()
		defer hold()
		l.stopDaemon(0)
		return true
	case evSwap:
		if ev.c != l.d.conn {
			ev.c.send(Msg{Op: OpSwap, Error: "not from the running daemon"})
			return false
		}
		switch ev.msg.Kind {
		case release.KindDaemon:
			l.swapDaemon(ctx, ev)
		case release.KindLauncher:
			return l.swapLauncher(ctx, ev)
		default:
			ev.c.send(Msg{Op: OpSwap, Error: "unknown kind " + ev.msg.Kind})
		}
	case evHello:
		ev.c.send(Msg{Error: "not the daemon this launcher started"})
	}
	return false
}

// stopDaemon asks the daemon to finish its jobs and exit, and waits; after
// grace (0: no limit) it kills it.
func (l *launcher) stopDaemon(grace time.Duration) {
	d := l.d
	if d == nil || !d.alive() {
		return
	}
	if d.conn != nil {
		d.conn.send(Msg{Op: OpStop})
	} else {
		d.kill()
	}
	var timeout <-chan time.Time
	if grace > 0 {
		timeout = time.After(grace)
	}
	select {
	case <-d.exited:
	case <-timeout:
		d.kill()
		<-d.exited
	}
}

func (l *launcher) daemonExited(ctx context.Context) {
	d := l.d
	l.o.Log.Printf("daemon %s exited (%s)", d.version, exitText(d.err))
	if !l.swapped.IsZero() && time.Since(l.swapped) < stability && l.st.Previous != "" {
		reason := fmt.Sprintf("it exited (%s) %s after it started", exitText(d.err), time.Since(d.since).Round(time.Second))
		if out := strings.TrimSpace(d.tail.String()); out != "" {
			reason += "; last output: " + lastLines(out, 3)
		}
		l.rollBack(ctx, d.version, reason)
		return
	}
	hold := awake.Hold()
	defer hold()
	select {
	case <-ctx.Done():
		l.d = nil
		return
	case <-time.After(time.Second):
	}
	l.d = l.startUntilHealthy(ctx, l.st.Active)
}

// swapDaemon installs a staged daemon version and health-checks it.
func (l *launcher) swapDaemon(ctx context.Context, ev event) {
	lay := l.o.Layout
	v := ev.msg.Version
	staged := lay.Version(release.KindDaemon, v)
	if !exists(staged) {
		ev.c.send(Msg{Op: OpSwap, Error: "nothing staged at " + staged})
		return
	}
	if why, bad := l.st.Bad[BadKey(release.KindDaemon, v)]; bad && ev.msg.MarkBad == "" {
		ev.c.send(Msg{Op: OpSwap, Error: "version " + v + " is marked bad: " + why})
		return
	}
	hold := awake.Hold()
	defer hold()
	ev.c.send(Msg{Op: OpSwap, OK: true})
	old := l.st.Active
	l.o.Log.Printf("swap: daemon %s -> %s", old, v)
	// The daemon exits by itself once the launcher agreed.
	select {
	case <-l.d.exited:
	case <-time.After(time.Minute):
		l.d.kill()
		<-l.d.exited
	}
	if ev.msg.MarkBad != "" {
		l.st.Bad[BadKey(release.KindDaemon, ev.msg.MarkBad)] = ev.msg.BadReason
	}
	if err := install(staged, lay.Daemon()); err != nil {
		l.o.Log.Printf("swap: install %s: %v", v, err)
		l.fail(release.KindDaemon, v, "it could not be put in place: "+err.Error())
		l.restore(ctx, old)
		return
	}
	c, err := l.start(v)
	if err != nil {
		l.o.Log.Printf("swap: daemon %s failed its health check: %v", v, err)
		l.fail(release.KindDaemon, v, err.Error())
		l.restore(ctx, old)
		return
	}
	l.d = c
	l.swapped = time.Now()
	if _, oldBad := l.st.Bad[BadKey(release.KindDaemon, old)]; !oldBad {
		l.st.Previous = old
	}
	l.st.Active = v
	l.saveState()
	l.prune()
	l.o.Log.Printf("swap: daemon %s is healthy", v)
}

// rollBack goes back to the previous version after the running one failed.
func (l *launcher) rollBack(ctx context.Context, bad, reason string) {
	hold := awake.Hold()
	defer hold()
	l.o.Log.Printf("daemon %s failed after the update: %s; going back to %s", bad, reason, l.st.Previous)
	l.fail(release.KindDaemon, bad, reason)
	prev := l.st.Previous
	l.st.Previous = ""
	l.restore(ctx, prev)
}

// restore puts version v back and starts it.
func (l *launcher) restore(ctx context.Context, v string) {
	lay := l.o.Layout
	if err := install(lay.Version(release.KindDaemon, v), lay.Daemon()); err != nil {
		l.o.Log.Printf("restore %s: %v", v, err)
	}
	l.st.Active = v
	l.swapped = time.Time{}
	l.saveState()
	l.d = l.startUntilHealthy(ctx, v)
}

func (l *launcher) fail(kind, v, reason string) {
	l.st.Bad[BadKey(kind, v)] = reason
	l.st.Failure = &Failure{Kind: kind, Version: v, Reason: reason, At: time.Now().UTC()}
	l.saveState()
}

// swapLauncher replaces this launcher by the rename trick: the running
// binary moves to .old, the new one takes its path, and a new launcher
// started from it takes over. If none takes over within a minute, the old
// binary goes back.
func (l *launcher) swapLauncher(ctx context.Context, ev event) bool {
	lay := l.o.Layout
	v := ev.msg.Version
	staged := lay.Version(release.KindLauncher, v)
	if !exists(staged) {
		ev.c.send(Msg{Op: OpSwap, Error: "nothing staged at " + staged})
		return false
	}
	hold := awake.Hold()
	defer hold()
	self, old := lay.Launcher(), lay.Launcher()+".old"
	os.Remove(old)
	if err := os.Rename(self, old); err != nil {
		ev.c.send(Msg{Op: OpSwap, Error: "rename the running launcher: " + err.Error()})
		return false
	}
	undo := func(why string) {
		os.Remove(self)
		os.Rename(old, self)
		l.fail(release.KindLauncher, v, why)
		l.o.Log.Printf("launcher %s: %s; kept %s", v, why, l.o.Version)
	}
	if err := copyFile(staged, self); err != nil {
		undo("it could not be put in place: " + err.Error())
		ev.c.send(Msg{Op: OpSwap, Error: err.Error()})
		return false
	}
	ev.c.send(Msg{Op: OpSwap, OK: true})
	l.o.Log.Printf("swap: launcher %s -> %s", l.o.Version, v)
	var spawned *exec.Cmd
	if l.o.TaskName != "" {
		if out, err := exec.Command("schtasks", "/run", "/tn", l.o.TaskName).CombinedOutput(); err != nil {
			undo(fmt.Sprintf("the task %q did not start it: %v %s", l.o.TaskName, err, strings.TrimSpace(string(out))))
			return false
		}
	} else {
		spawned = exec.Command(self, os.Args[1:]...)
		detach(spawned)
		if err := spawned.Start(); err != nil {
			undo("it did not start: " + err.Error())
			return false
		}
		go spawned.Wait()
	}
	timeout := time.After(time.Minute)
	for {
		select {
		case e := <-l.events:
			if e.kind == evTakeover {
				return l.handle(ctx, e)
			}
			l.pending = append(l.pending, e)
		case <-timeout:
			if spawned != nil && spawned.Process != nil {
				spawned.Process.Kill()
			}
			undo("the new launcher did not take over within a minute")
			return false
		case <-ctx.Done():
			undo("canceled")
			return true
		}
	}
}

// prune keeps the active and previous daemon versions and the running
// launcher's, and removes the rest.
func (l *launcher) prune() {
	dir := filepath.Join(l.o.Layout.Install, "versions")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	keep := map[string]bool{l.st.Active: true, l.st.Previous: true, "launcher-" + l.o.Version: true}
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() || keep[name] || strings.HasSuffix(name, ".tmp") {
			continue
		}
		// Keep what is staged and not yet installed.
		if v, ok := strings.CutPrefix(name, "launcher-"); ok {
			if version.Compare(v, l.o.Version) > 0 {
				continue
			}
		} else if version.Compare(name, l.st.Active) > 0 {
			continue
		}
		os.RemoveAll(filepath.Join(dir, name))
	}
}

// ---- helpers ---------------------------------------------------------------

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// install copies src over dst, retrying while Windows still holds dst
// after its process exited.
func install(src, dst string) error {
	tmp := dst + ".new"
	if err := copyFile(src, tmp); err != nil {
		return err
	}
	var err error
	for i := 0; i < 40; i++ {
		if err = os.Rename(tmp, dst); err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	os.Remove(tmp)
	return err
}

func removeRetry(p string) {
	for i := 0; i < 20; i++ {
		if err := os.Remove(p); err == nil || errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func exitText(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return fmt.Sprintf("exit code %d", ee.ExitCode())
	}
	if err == nil {
		return "exit code 0"
	}
	return err.Error()
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// tail keeps the last max bytes written.
type tail struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
