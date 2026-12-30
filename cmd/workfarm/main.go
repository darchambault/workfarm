// Command workfarm runs heavy jobs on another computer on the LAN under that
// computer's own workgate queue. One binary serves both sides: the
// controller commands you run on your machine, and the daemon on a worker.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/darchambault/workfarm/internal/awake"
	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/daemon"
	"github.com/darchambault/workfarm/internal/discovery"
	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/execjob"
	"github.com/darchambault/workfarm/internal/farm"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/identity"
	"github.com/darchambault/workfarm/internal/jobs"
	"github.com/darchambault/workfarm/internal/launcher"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/store"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/version"
	"github.com/darchambault/workfarm/internal/wfpb"
	"github.com/darchambault/workfarm/internal/wgstatus"
)

// Exit codes for workfarm's own failures. A run otherwise exits with the
// job's exit code.
const (
	exitUsage     = 2
	exitInternal  = 125
	exitTransport = 255
)

const usage = `workfarm runs heavy jobs on another computer on the LAN.

On your machine (the controller):
  workfarm pair [<address>[:port] | <name>] [--name <name>]
                                                   pair with a worker (none given: the one
                                                   unpaired worker announcing itself)
  workfarm discover                                workers announcing themselves on the network
  workfarm hosts                                   list paired workers
  workfarm unpair <name>                           forget a worker
  workfarm run [--host <name>|local|auto] [--detach] [--pull <path>]... -- <command> [args...]
  workfarm attach <job>                            replay a job's log, follow it, pull its results
  workfarm logs <job>                              print a job's log so far
  workfarm cancel <job>                            stop a queued or running job
  workfarm jobs [--host <name>] [--limit <n>]      your jobs on each worker
  workfarm results <job>                           pull an ended job's results and log again
  workfarm sync [--host <name>]                    send the project's changes to workers now
  workfarm watch [--stop | --status]               keep sending changes as files change
                                                   (run starts one in the background)
  workfarm release keygen|build|add|list           sign releases that workers install
  workfarm update [--host <name>]                  offer releases now; show each worker's version
  workfarm rollback --to <version> [--host <name>] send a signed instruction to go back
  workfarm prune [--host <name>] [--days <n>] [--yes]
                                                   remove your working copies unused for 30 days

With the dispatcher (one queue and one set of locks for every machine):
  workfarm dispatcher [--name <name>]              run the dispatcher on this machine
  workfarm runner [--workgate <path>|auto|none]    run this machine's own runner beside it
  workfarm start [--at-logon | --not-at-logon]     start both in the background, and keep them
                                                   running; Windows can do it at every logon
  workfarm stop [--force]                          stop both; running jobs here end with --force
  workfarm replace-workgate [--undo]               put a stand-in in workgate's place that sends
                                                   its work to the dispatcher, or take it away
  workfarm run [--host <machine>] [--resource <name>[,<name>...]]... [--tag <name>]...
               [--block-tag <name>]... [--block-all] [--priority <1-5>] [--label <text>]
               [--size tiny|small|medium|large|very-large]
               [--detach] [--direct] -- <command> [args...]
                                                   queue a job; the dispatcher picks the machine.
                                                   A command workfarm.toml does not list runs
                                                   here, in the current folder
  workfarm queue [--machine <name>] [--recent <n>] [--json]
  workfarm monitor [--machine <name>]              the queue, kept up to date
  workfarm ui [--print]                            open the dashboard in the browser
  workfarm priority <job> <1-5>                    move a waiting job in the queue
  workfarm move <job> <machine>|any                send a waiting job to one machine
  workfarm pause|resume <machine>                  stop or resume giving it new jobs

  <job> is a job id or its last six characters. A job outlives the
  connection: if the controller stops or the network drops, the job keeps
  running and attach picks it up again.

On a worker:
  workfarm install --release-key <file>.pub [--workgate <path>] [--stay-awake]
                                                   install the launcher and daemon, start at logon
  workfarm release trust <file>.pub                accept releases signed by this key
  workfarm daemon [--listen <addr>] [--workgate <path>] [--stay-awake] [--no-announce]
  workfarm pending [--open [<duration>]]           pairing requests, paired controllers
  workfarm approve <code>                          approve a pairing request
  workfarm reject <code>                           refuse a pairing request
  workfarm unpair --controller <id>                forget a controller

Either side:
  workfarm id                                      this machine's ids
  workfarm version

Data lives in %LOCALAPPDATA%\workfarm (or $WORKFARM_HOME).
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if name := strings.ToLower(filepath.Base(os.Args[0])); strings.TrimSuffix(name, ".exe") == "workgate" {
		return standIn(args)
	}
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return exitUsage
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "run":
		return cmdRun(rest)
	case "dispatcher":
		return cmdDispatcher(rest)
	case "runner":
		return cmdRunner(rest)
	case "start":
		return cmdStart(rest)
	case "stop":
		return cmdStop(rest)
	case "keep":
		return cmdKeep(rest)
	case "replace-workgate":
		return cmdReplaceWorkgate(rest)
	case "queue":
		return cmdQueue(rest)
	case "monitor":
		return cmdMonitor(rest)
	case "ui":
		return cmdUI(rest)
	case "priority":
		return cmdPriority(rest)
	case "move":
		return cmdMove(rest)
	case "pause":
		return cmdPause(rest, true)
	case "resume":
		return cmdPause(rest, false)
	case "attach":
		return cmdAttach(rest)
	case "logs":
		return cmdLogs(rest)
	case "cancel":
		return cmdCancel(rest)
	case "jobs":
		return cmdJobs(rest)
	case "results":
		return cmdResults(rest)
	case "pair":
		return cmdPair(rest)
	case "discover":
		return cmdDiscover(rest)
	case "sync":
		return cmdSync(rest)
	case "release":
		return cmdRelease(rest)
	case "update":
		return cmdUpdate(rest)
	case "rollback":
		return cmdRollback(rest)
	case "prune":
		return cmdPrune(rest)
	case "install":
		return cmdInstall(rest)
	case "watch":
		return cmdWatch(rest)
	case "hosts":
		return cmdHosts(rest)
	case "unpair":
		return cmdUnpair(rest)
	case "daemon":
		return cmdDaemon(rest)
	case "exec":
		return cmdExec(rest)
	case "pending":
		return cmdPending(rest)
	case "approve":
		return cmdApprove(rest, true)
	case "reject":
		return cmdApprove(rest, false)
	case "id":
		return cmdID(rest)
	case "version", "--version":
		fmt.Printf("workfarm %s (protocol %d-%d)\n", version.Version, version.ProtocolMin, version.ProtocolMax)
		return 0
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "workfarm: unknown command %q\n\n%s", cmd, usage)
	return exitUsage
}

func fail(code int, format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "workfarm: "+format+"\n", args...)
	return code
}

func root() string {
	r, err := home.Root()
	if err != nil {
		fmt.Fprintf(os.Stderr, "workfarm: %v\n", err)
		os.Exit(exitInternal)
	}
	return r
}

func newController() (*controller.Controller, int) {
	c, err := controller.New(home.Controller(root()))
	if err != nil {
		return nil, fail(exitInternal, "%v", err)
	}
	return c, 0
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("workfarm "+name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

// parseInterleaved parses flags that may come before or after positional
// arguments (Go's flag package stops at the first positional one).
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// ---- controller ------------------------------------------------------------

func cmdRun(args []string) int {
	fs := newFlags("run")
	host := fs.String("host", "", "worker to run on, local for this machine, or auto to pick the least busy machine that fits, this one included (default: the only paired worker)")
	detach := fs.Bool("detach", false, "return as soon as the job is queued")
	var pulls multiFlag
	fs.Var(&pulls, "pull", "path in the project to bring back after the job (repeatable)")
	var needs claimFlags
	needs.register(fs)
	priority := fs.Int("priority", 0, "1 (highest) to 5; the default is 3")
	label := fs.String("label", "", "what to call the job in the queue")
	size := fs.String("size", "", "how much work it is, for this run: "+strings.Join(project.Sizes, ", ")+" (default: the project's workfarm.toml, or earlier runs)")
	direct := fs.Bool("direct", false, "do not use the dispatcher, even if it runs")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	command := fs.Args()
	if len(command) == 0 {
		return fail(exitUsage, "run: give the command after --")
	}
	c, code := newController()
	if c == nil {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	gate, gateErr := exec.LookPath("workgate")
	replaced := gateErr == nil && wgstatus.StandIn(gate)
	if replaced && *direct {
		return fail(exitUsage, "--direct would go around the locks: workfarm has replaced workgate on this machine")
	}
	cl := farm.Client{Root: root()}
	if replaced {
		if err := waitForDispatcher(ctx, cl, say); err != nil {
			return fail(exitTransport, "%v", err)
		}
	}
	if !*direct && cl.Running(ctx) {
		s := dispatch.Spec{Command: command, Label: *label, Priority: *priority, Claims: needs.claims(), Pulls: pulls, Pin: *host,
			Size: *size, SizeFirm: *size != ""}
		if s.Pin == "auto" {
			s.Pin = ""
		}
		return runDispatched(ctx, cl, c, s, *detach)
	}
	if len(needs.claims()) > 0 || *priority != 0 || *label != "" || *size != "" {
		return fail(exitUsage, "--resource, --tag, --block-tag, --block-all, --priority, --label and --size need the dispatcher: start it with `workfarm dispatcher`")
	}
	if gateErr == nil {
		c.LocalWorkgate = gate
	}
	res, err := c.Run(ctx, controller.RunOptions{Host: *host, Pulls: pulls, Command: command, Detach: *detach,
		AfterSend: func(root string) { startWatcher(c, root) }})
	if err != nil {
		return runFailure(ctx, res, err)
	}
	return res.ExitCode
}

// startWatcher keeps the project synced in the background after a run, so
// the next run has nothing left to send. WORKFARM_WATCH=0 turns it off.
func startWatcher(c *controller.Controller, root string) {
	if os.Getenv("WORKFARM_WATCH") == "0" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	started, err := c.StartWatcher(exe, root, watchIdle)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[workfarm] background sync did not start: %v\n", err)
	} else if started {
		fmt.Fprintf(os.Stderr, "[workfarm] background sync started: edits are sent as you make them (`workfarm watch --stop` ends it)\n")
	}
}

const watchIdle = 8 * time.Hour

// projectRootArg is the project named on the command line, or the one
// around the working directory.
func projectRootArg(pos []string) (string, error) {
	dir := "."
	if len(pos) == 1 {
		dir = pos[0]
	}
	return controller.FindRoot(dir)
}

func cmdSync(args []string) int {
	fs := newFlags("sync")
	host := fs.String("host", "", "only this worker (default: every paired worker)")
	pos, err := parseInterleaved(fs, args)
	if err != nil || len(pos) > 1 {
		fmt.Fprintln(os.Stderr, "usage: workfarm sync [--host <name>] [<project folder>]")
		return exitUsage
	}
	root, err := projectRootArg(pos)
	if err != nil {
		return fail(exitUsage, "%v", err)
	}
	c, code := newController()
	if c == nil {
		return code
	}
	var hosts []trust.Host
	if *host != "" {
		h, err := c.Hosts.Find(*host)
		if err != nil {
			return fail(exitUsage, "%v", err)
		}
		hosts = []trust.Host{h}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	res, err := c.Sync(ctx, root, hosts)
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	failed := 0
	for _, r := range res {
		if r.Err != nil {
			fmt.Fprintf(os.Stderr, "workfarm: %s: %v\n", r.Host.Name, r.Err)
			failed++
		}
	}
	if failed == len(res) {
		return exitTransport
	}
	return 0
}

func cmdWatch(args []string) int {
	fs := newFlags("watch")
	idle := fs.Duration("idle", 0, "stop after this long without a change (default: never)")
	stopIt := fs.Bool("stop", false, "stop the project's background watcher")
	statusOnly := fs.Bool("status", false, "say whether a watcher runs for the project")
	pos, err := parseInterleaved(fs, args)
	if err != nil || len(pos) > 1 {
		fmt.Fprintln(os.Stderr, "usage: workfarm watch [--idle <duration>] [--stop | --status] [<project folder>]")
		return exitUsage
	}
	root, err := projectRootArg(pos)
	if err != nil {
		return fail(exitUsage, "%v", err)
	}
	c, code := newController()
	if c == nil {
		return code
	}
	if *stopIt || *statusOnly {
		in, running := c.Watching(root)
		if !running {
			fmt.Println("No watcher runs for", root)
			return 0
		}
		if *statusOnly {
			fmt.Printf("A watcher runs for %s (pid %d, since %s); log: %s\n", root, in.PID, in.Started.Local().Format("Jan 02 15:04"), in.Log)
			return 0
		}
		p, err := os.FindProcess(in.PID)
		if err == nil {
			err = p.Kill()
		}
		if err != nil {
			return fail(exitInternal, "stop the watcher (pid %d): %v", in.PID, err)
		}
		fmt.Println("Stopped the watcher for", root)
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := c.Watch(ctx, controller.WatchOptions{Root: root, Idle: *idle}); err != nil {
		if errors.Is(err, controller.ErrWatching) {
			in, _ := c.Watching(root)
			return fail(1, "%v (pid %d)", err, in.PID)
		}
		return fail(exitInternal, "%v", err)
	}
	return 0
}

// runFailure reports a run or attach that did not see its job end. A job
// that was submitted keeps running on the worker.
func runFailure(ctx context.Context, res *controller.RunResult, err error) int {
	var te *controller.TransportError
	if errors.As(err, &te) || ctx.Err() != nil {
		if res != nil && res.JobID != "" {
			if ctx.Err() != nil {
				fmt.Fprintf(os.Stderr, "workfarm: detached from job %s; it continues on %s\n", res.JobID, res.Host)
			} else {
				fmt.Fprintf(os.Stderr, "workfarm: %v\n", err)
				fmt.Fprintf(os.Stderr, "workfarm: job %s continues on %s\n", res.JobID, res.Host)
			}
			fmt.Fprintf(os.Stderr, "workfarm: `workfarm attach %s` follows it again; `workfarm cancel %s` stops it\n", res.JobID, res.JobID)
			return exitTransport
		}
		return fail(exitTransport, "%v", err)
	}
	return fail(exitInternal, "%v", err)
}

// jobArgs parses `<cmd> [--host <name>] <job>`.
func jobArgs(name string, args []string) (*controller.Controller, controller.JobRef, int) {
	fs := newFlags(name)
	host := fs.String("host", "", "worker that holds the job, if this controller has no record of it")
	rest, err := parseInterleaved(fs, args)
	if err != nil || len(rest) != 1 {
		fmt.Fprintf(os.Stderr, "usage: workfarm %s [--host <name>] <job>\n", name)
		return nil, controller.JobRef{}, exitUsage
	}
	c, code := newController()
	if c == nil {
		return nil, controller.JobRef{}, code
	}
	ref, err := c.ResolveJob(rest[0], *host)
	if err != nil {
		return nil, controller.JobRef{}, fail(exitUsage, "%v", err)
	}
	return c, ref, 0
}

func cmdAttach(args []string) int {
	if cl, j, ok := dispatched(args); ok {
		return attachDispatched(cl, j)
	}
	c, ref, code := jobArgs("attach", args)
	if c == nil {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	res, err := c.Attach(ctx, ref)
	if err != nil {
		return runFailure(ctx, res, err)
	}
	return res.ExitCode
}

func cmdLogs(args []string) int {
	if cl, j, ok := dispatched(args); ok {
		if _, err := os.Stat(cl.LocalLog(j.ID)); err == nil || j.Runner == "" {
			return logsLocal(cl, j)
		}
	}
	c, ref, code := jobArgs("logs", args)
	if c == nil {
		return code
	}
	end, err := c.Logs(context.Background(), ref)
	if err != nil {
		return jobFailure(err)
	}
	if end == nil {
		fmt.Fprintf(os.Stderr, "[workfarm] job %s is still running; `workfarm attach %s` follows it\n", ref.ID, ref.ID)
	}
	return 0
}

func jobFailure(err error) int {
	var te *controller.TransportError
	if errors.As(err, &te) {
		return fail(exitTransport, "%v", err)
	}
	return fail(exitInternal, "%v", err)
}

func cmdCancel(args []string) int {
	if cl, j, ok := dispatched(args); ok {
		return cancelDispatched(cl, j)
	}
	c, ref, code := jobArgs("cancel", args)
	if c == nil {
		return code
	}
	info, err := c.Cancel(context.Background(), ref)
	if err != nil {
		return jobFailure(err)
	}
	switch {
	case info.State == wfpb.JobState_JOB_STATE_CANCELED:
		fmt.Printf("Canceled job %s on %s: %s.\n", ref.ID, ref.Host.Name, info.Reason)
	case controller.Ended(info.State):
		fmt.Printf("Job %s on %s had already ended (%s).\n", ref.ID, ref.Host.Name, jobState(info))
	default:
		fmt.Printf("Asked %s to stop job %s; it is still %s.\n", ref.Host.Name, ref.ID, jobState(info))
		return 1
	}
	return 0
}

func jobState(in *wfpb.JobInfo) string {
	st := strings.ToLower(strings.TrimPrefix(in.State.String(), "JOB_STATE_"))
	if in.State == wfpb.JobState_JOB_STATE_FINISHED {
		return fmt.Sprintf("%s, exit %d", st, in.ExitCode)
	}
	return st
}

func cmdJobs(args []string) int {
	fs := newFlags("jobs")
	host := fs.String("host", "", "only this worker")
	limit := fs.Int("limit", 20, "newest jobs to show per worker")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	c, code := newController()
	if c == nil {
		return code
	}
	lists, err := c.Jobs(context.Background(), *host, *limit)
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "JOB\tHOST\tSTATE\tSTARTED\tTOOK\tENTRY\tSOURCE")
	failed := 0
	now := time.Now()
	for _, l := range lists {
		if l.Err != nil {
			fmt.Fprintf(os.Stderr, "workfarm: %s: %v\n", l.Host.Name, l.Err)
			failed++
			continue
		}
		for _, j := range l.Jobs {
			started, took := "-", "-"
			if j.StartedUnix > 0 {
				st := time.Unix(j.StartedUnix, 0)
				started = st.Local().Format("Jan 02 15:04")
				until := now
				if j.EndedUnix > 0 {
					until = time.Unix(j.EndedUnix, 0)
				}
				took = until.Sub(st).Round(time.Second).String()
			}
			src := j.SourcePath
			if j.Branch != "" {
				src += " (" + j.Branch + ")"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", j.Id, l.Host.Name, jobState(j), started, took, j.AllowName, src)
		}
	}
	tw.Flush()
	if failed == len(lists) {
		return exitTransport
	}
	return 0
}

func cmdResults(args []string) int {
	c, ref, code := jobArgs("results", args)
	if c == nil {
		return code
	}
	res, err := c.Results(context.Background(), ref)
	if err != nil {
		return jobFailure(err)
	}
	if res.Results == "" {
		fmt.Fprintf(os.Stderr, "[workfarm] job %s left no outputs\n", ref.ID)
	}
	return 0
}

func withPort(addr string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(strings.Trim(addr, "[]"), strconv.Itoa(daemon.DefaultPort))
}

func cmdPair(args []string) int {
	fs := newFlags("pair")
	name := fs.String("name", "", "name to save the worker under (default: its host name)")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to wait for approval on the worker")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) > 1 {
		return fail(exitUsage, "pair: give one worker, by its address or the name it announces")
	}
	c, code := newController()
	if c == nil {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	addr := ""
	if len(pos) == 1 {
		addr = withPort(pos[0])
	}
	// No address, or a bare name: look for unpaired workers on the network.
	if len(pos) == 0 || (!strings.ContainsAny(pos[0], ".:") && !looksLikeIP(pos[0])) {
		f, err := pickUnpaired(ctx, c, pos)
		if err != nil {
			if len(pos) == 0 {
				return fail(exitUsage, "%v", err)
			}
			// Not announced: maybe a host name the resolver knows.
		} else {
			addr = f.Address()
			if *name == "" {
				*name = f.Instance
			}
		}
	}
	if _, err := c.Pair(ctx, controller.PairOptions{Address: addr, Name: *name, Timeout: *timeout}); err != nil {
		return fail(1, "%v", err)
	}
	return 0
}

func looksLikeIP(s string) bool { return net.ParseIP(s) != nil }

// pickUnpaired finds the one unpaired worker on the network, or the one
// announcing the name given.
func pickUnpaired(ctx context.Context, c *controller.Controller, pos []string) (discovery.Found, error) {
	found, err := c.Discover(ctx)
	if err != nil {
		return discovery.Found{}, fmt.Errorf("looking for workers on the network: %v; give the worker's address", err)
	}
	hosts, _ := c.Hosts.List()
	paired := map[string]bool{}
	for _, h := range hosts {
		paired[strings.ToLower(h.Fingerprint)] = true
	}
	var open []discovery.Found
	for _, f := range found {
		if len(pos) == 1 {
			if strings.EqualFold(f.Instance, pos[0]) {
				return f, nil
			}
			continue
		}
		if !paired[f.Record.ID] {
			open = append(open, f)
		}
	}
	switch {
	case len(pos) == 1:
		return discovery.Found{}, fmt.Errorf("no worker announces itself as %q", pos[0])
	case len(open) == 1:
		return open[0], nil
	case len(open) == 0:
		return discovery.Found{}, errors.New("found no unpaired worker on the network (mDNS may be blocked): give the worker's address, e.g. workfarm pair 192.168.1.20")
	}
	var names []string
	for _, f := range open {
		names = append(names, fmt.Sprintf("%s (%s)", f.Instance, f.Address()))
	}
	return discovery.Found{}, fmt.Errorf("several unpaired workers: %s; name one, e.g. workfarm pair %s", strings.Join(names, ", "), open[0].Instance)
}

// cmdDiscover lists the workers announcing themselves on the network.
func cmdDiscover(args []string) int {
	if len(args) != 0 {
		return fail(exitUsage, "discover takes no arguments")
	}
	c, code := newController()
	if c == nil {
		return code
	}
	found, err := c.Discover(context.Background())
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	if len(found) == 0 {
		fmt.Println("No workers announced themselves. On networks without multicast, pair by address.")
		return 0
	}
	hosts, _ := c.Hosts.List()
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tADDRESS\tID\tVERSION\tCORES\tRAM\tFREE DISK\tGPU\tUNITY\tQUEUE\tPAIRED AS")
	for _, f := range found {
		r := f.Record
		as := "-"
		for _, h := range hosts {
			if strings.EqualFold(h.Fingerprint, r.ID) {
				as = h.Name
			}
		}
		q := strconv.Itoa(r.Queue)
		if r.Queue < 0 {
			q = fmt.Sprintf("%d jobs", r.Jobs)
		}
		gpu := r.GPU
		if gpu == "" {
			gpu = "-"
		}
		unity := strings.Join(r.Unity, ",")
		if unity == "" {
			unity = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%.0f GB\t%.0f GB\t%s\t%s\t%s\t%s\n", f.Instance, f.Address(), identity.Short(r.ID),
			r.Version, r.Cores, r.RAMGB, r.DiskFreeGB, gpu, unity, q, as)
	}
	tw.Flush()
	return 0
}

func cmdHosts(args []string) int {
	if len(args) != 0 {
		return fail(exitUsage, "hosts takes no arguments")
	}
	c, code := newController()
	if c == nil {
		return code
	}
	hs, err := c.Hosts.List()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	if len(hs) == 0 {
		fmt.Println("No paired workers. Pair one with `workfarm pair <address>`.")
		return 0
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tADDRESS\tID\tPAIRED")
	for _, h := range hs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", h.Name, h.Address, identity.Short(h.Fingerprint), h.PairedAt.Local().Format("2006-01-02 15:04"))
	}
	tw.Flush()
	return 0
}

func cmdUnpair(args []string) int {
	fs := newFlags("unpair")
	ctrl := fs.String("controller", "", "on a worker: forget the controller with this id")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return exitUsage
	}
	if *ctrl != "" {
		if len(pos) != 0 {
			return fail(exitUsage, "unpair: give either a worker name or --controller <id>")
		}
		c, err := daemonTrust().Unpair(*ctrl)
		if err != nil {
			return fail(1, "%v", err)
		}
		fmt.Printf("Forgot controller %s (%s). Its next connection will fail.\n", identity.Short(c.Fingerprint), c.HostName)
		return 0
	}
	if len(pos) != 1 {
		return fail(exitUsage, "unpair: give the worker's name (see `workfarm hosts`), or --controller <id> on a worker")
	}
	c, code := newController()
	if c == nil {
		return code
	}
	h, err := c.Unpair(pos[0])
	if err != nil {
		return fail(1, "%v", err)
	}
	fmt.Printf("Forgot worker %s (%s). Run `workfarm unpair --controller %s` on it to remove its pin too.\n",
		h.Name, h.Address, identity.Short(c.ID.Fingerprint))
	return 0
}

// ---- worker ----------------------------------------------------------------

func daemonTrust() trust.Daemon { return trust.Daemon{Dir: home.Daemon(root())} }

func cmdDaemon(args []string) int {
	fs := newFlags("daemon")
	listen := fs.String("listen", fmt.Sprintf(":%d", daemon.DefaultPort), "address to listen on")
	wg := fs.String("workgate", os.Getenv("WORKFARM_WORKGATE"), "path to workgate (default: found on PATH)")
	stayAwake := fs.Bool("stay-awake", false, "keep this machine from idle sleep while the daemon runs on AC power, not only during jobs")
	noAnnounce := fs.Bool("no-announce", false, "do not announce this worker on the network (mDNS)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	cl, err := launcher.FromEnv(version.Version)
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	r := root()
	d, err := daemon.New(daemon.Config{Home: home.Daemon(r), RootHome: r, Listen: *listen, Workgate: *wg, Exe: exe,
		Launcher: cl, NoAnnounce: *noAnnounce})
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	t := daemonTrust()
	if cs, _ := t.Controllers(); len(cs) == 0 {
		fmt.Fprintln(os.Stderr, "No controller is paired yet, so the pairing window is open: run `workfarm pair <this machine>` on your controller.")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *stayAwake {
		go awake.WhileOnAC(ctx)
	}
	if err := d.Serve(ctx); err != nil {
		return fail(exitInternal, "%v", err)
	}
	return 0
}

func cmdExec(args []string) int {
	fs := newFlags("exec")
	h := fs.String("home", "", "data root")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 || *h == "" {
		return fail(exitUsage, "exec is run by the daemon inside a workgate hold: workfarm exec --home <root> <job>")
	}
	id := fs.Arg(0)
	if !jobs.ValidID(id) {
		return fail(exitUsage, "invalid job id %q", id)
	}
	dd := home.Daemon(*h)
	dir := jobs.Dir(filepath.Join(dd, "jobs", id))
	return execjob.Run(dir, store.Store{Dir: filepath.Join(dd, "store")}, os.Stderr)
}

func cmdPending(args []string) int {
	fs := newFlags("pending")
	open := fs.Bool("open", false, "let unknown controllers request pairing for a while")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	t := daemonTrust()
	if *open {
		dur := 15 * time.Minute
		if fs.NArg() == 1 {
			d, err := time.ParseDuration(fs.Arg(0))
			if err != nil || d <= 0 || d > 24*time.Hour {
				return fail(exitUsage, "pending --open: give a duration up to 24h, e.g. 15m")
			}
			dur = d
		} else if fs.NArg() > 1 {
			return exitUsage
		}
		until, err := t.OpenWindow(dur)
		if err != nil {
			return fail(exitInternal, "%v", err)
		}
		fmt.Printf("Pairing window open until %s. Run `workfarm pair <this machine>` on the controller.\n", until.Local().Format("15:04:05"))
		return 0
	}
	rs, err := t.Requests()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	cs, err := t.Controllers()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	if len(rs) == 0 {
		fmt.Println("No pairing requests waiting.")
	} else {
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "CODE\tCONTROLLER\tID\tREQUESTED")
		for _, r := range rs {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Code, r.HostName, identity.Short(r.Fingerprint), r.RequestedAt.Local().Format("15:04:05"))
		}
		tw.Flush()
		fmt.Println("\nIf the code matches the one the controller shows, run `workfarm approve <code>`.")
	}
	if len(cs) > 0 {
		fmt.Println("\nPaired controllers:")
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		for _, c := range cs {
			fmt.Fprintf(tw, "  %s\t%s\tpaired %s\n", identity.Short(c.Fingerprint), c.HostName, c.PairedAt.Local().Format("2006-01-02 15:04"))
		}
		tw.Flush()
	}
	if t.WindowOpen() {
		fmt.Println("\nThe pairing window is open.")
	}
	return 0
}

func cmdApprove(args []string, approve bool) int {
	verb := "approve"
	if !approve {
		verb = "reject"
	}
	if len(args) != 1 {
		return fail(exitUsage, "%s: give the code `workfarm pending` shows", verb)
	}
	code := identity.NormalizeCode(args[0])
	t := daemonTrust()
	if approve {
		c, err := t.Approve(code)
		if err != nil {
			return fail(1, "%v", err)
		}
		fmt.Printf("Paired with controller %s (%s).\n", c.HostName, identity.Short(c.Fingerprint))
		return 0
	}
	if err := t.Reject(code); err != nil {
		return fail(1, "%v", err)
	}
	fmt.Println("Rejected.")
	return 0
}

func cmdID(args []string) int {
	if len(args) != 0 {
		return exitUsage
	}
	r := root()
	host, _ := os.Hostname()
	c, err := identity.LoadOrCreate(home.Controller(r), "controller", "workfarm controller "+host)
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	fmt.Printf("controller id: %s\n", c.Fingerprint)
	if _, err := os.Stat(filepath.Join(home.Daemon(r), "daemon.crt")); err == nil {
		d, err := identity.LoadOrCreate(home.Daemon(r), "daemon", "")
		if err == nil {
			fmt.Printf("daemon id:     %s\n", d.Fingerprint)
		}
	}
	fmt.Printf("data:          %s\n", r)
	return 0
}
