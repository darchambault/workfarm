// Command workfarm runs heavy jobs on another computer on the LAN under that
// computer's own workgate queue. One binary serves both sides: the
// controller commands you run on your machine, and the daemon on a worker.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/darchambault/workfarm/internal/awake"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/daemon"
	"github.com/darchambault/workfarm/internal/execjob"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/identity"
	"github.com/darchambault/workfarm/internal/jobs"
	"github.com/darchambault/workfarm/internal/store"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/version"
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
  workfarm pair <address>[:port] [--name <name>]   pair with a worker
  workfarm hosts                                   list paired workers
  workfarm unpair <name>                           forget a worker
  workfarm run [--host <name>] [--pull <path>]... -- <command> [args...]

On a worker:
  workfarm daemon [--listen <addr>] [--workgate <path>] [--stay-awake]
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
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return exitUsage
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "run":
		return cmdRun(rest)
	case "pair":
		return cmdPair(rest)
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
	host := fs.String("host", "", "worker to run on (default: the only paired worker)")
	var pulls multiFlag
	fs.Var(&pulls, "pull", "path in the project to bring back after the job (repeatable)")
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
	res, err := c.Run(ctx, controller.RunOptions{Host: *host, Pulls: pulls, Command: command})
	if err != nil {
		var te *controller.TransportError
		if errors.As(err, &te) || ctx.Err() != nil {
			if res != nil && res.JobID != "" {
				fmt.Fprintf(os.Stderr, "workfarm: %v\n", err)
				fmt.Fprintf(os.Stderr, "workfarm: job %s continues on %s\n", res.JobID, res.Host)
				return exitTransport
			}
			return fail(exitTransport, "%v", err)
		}
		return fail(exitInternal, "%v", err)
	}
	return res.ExitCode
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
	if len(pos) != 1 {
		return fail(exitUsage, "pair: give the worker's address, e.g. workfarm pair 192.168.1.20")
	}
	c, code := newController()
	if c == nil {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if _, err := c.Pair(ctx, controller.PairOptions{Address: withPort(pos[0]), Name: *name, Timeout: *timeout}); err != nil {
		return fail(1, "%v", err)
	}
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
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	exe, err := os.Executable()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	r := root()
	d, err := daemon.New(daemon.Config{Home: home.Daemon(r), RootHome: r, Listen: *listen, Workgate: *wg, Exe: exe})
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
