package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/farm"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/localhttp"
	"github.com/darchambault/workfarm/internal/runner"
)

// ---- the dispatcher and this machine's runner --------------------------------

func cmdDispatcher(args []string) int {
	fs := newFlags("dispatcher")
	name := fs.String("name", "", "this machine's name in the farm (default: its host name)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	c, code := newController()
	if c == nil {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := farm.Serve(ctx, farm.Options{Root: root(), Name: *name, Controller: c, Log: log.New(os.Stderr, "", log.LstdFlags)})
	if errors.Is(err, localhttp.ErrRunning) {
		return fail(1, "the dispatcher is already running")
	}
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	return 0
}

func cmdRunner(args []string) int {
	fs := newFlags("runner")
	wg := fs.String("workgate", "auto", "also run jobs through this workgate, for programs that still use it: a path, none, or auto for the one on PATH")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	l := log.New(os.Stderr, "", log.LstdFlags)
	gate := *wg
	switch gate {
	case "none":
		gate = ""
	case "auto":
		gate, _ = exec.LookPath("workgate")
	default:
		p, err := exec.LookPath(gate)
		if err != nil {
			return fail(exitUsage, "--workgate: %v", err)
		}
		gate = p
	}
	dir := home.Runner(root())
	place, err := localhttp.Listen(dir, 0)
	if errors.Is(err, localhttp.ErrRunning) {
		return fail(1, "the runner is already running")
	}
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	r, err := runner.New(dir, gate, l)
	if err != nil {
		place.Close()
		return fail(exitInternal, "%v", err)
	}
	if gate != "" {
		l.Printf("jobs also go through %s", gate)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	l.Printf("the runner is ready; its jobs end if it stops")
	if err := place.Serve(ctx, r.Handler(place.Token)); err != nil {
		return fail(exitInternal, "%v", err)
	}
	return 0
}

// ---- run -------------------------------------------------------------------

// claimFlags are run's flags that name what a job needs, as workgate has them.
type claimFlags struct {
	resources, tags, blockTags multiFlag
	blockAll                   bool
}

func (f *claimFlags) register(fs *flag.FlagSet) {
	fs.Var(&f.resources, "resource", "a named resource the job needs to itself, or several with commas (repeatable)")
	fs.Var(&f.tags, "tag", "share this tag with other jobs (repeatable)")
	fs.Var(&f.blockTags, "block-tag", "run alone among the jobs with this tag (repeatable)")
	fs.BoolVar(&f.blockAll, "block-all", false, "run alone on the machine")
}

func (f *claimFlags) claims() []dispatch.Claim {
	var out []dispatch.Claim
	for _, list := range f.resources {
		for _, r := range strings.Split(list, ",") {
			out = append(out, dispatch.Claim{Resource: strings.TrimSpace(r)})
		}
	}
	for _, t := range f.tags {
		out = append(out, dispatch.Claim{Resource: dispatch.TagPrefix + t, Shared: true})
	}
	for _, t := range f.blockTags {
		out = append(out, dispatch.Claim{Resource: dispatch.TagPrefix + t})
	}
	if f.blockAll {
		out = append(out, dispatch.Claim{Resource: dispatch.Everything})
	}
	return out
}

func say(format string, args ...any) { fmt.Fprintf(os.Stderr, "[workfarm] "+format+"\n", args...) }

// runDispatched queues a job with the dispatcher and follows it to its end.
func runDispatched(ctx context.Context, cl farm.Client, c *controller.Controller, s dispatch.Spec, detach bool) int {
	wd, err := os.Getwd()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	s.Dir, s.Env = wd, os.Environ()
	j, err := cl.Submit(ctx, s)
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	if j.Spec.Allow != "" && slices.ContainsFunc(j.Spec.Runners, func(r string) bool { _, err := c.Hosts.Find(r); return err == nil }) {
		startWatcher(c, j.Spec.Dir)
	}
	if detach {
		say("job %s is queued: `workfarm attach %s` follows it, `workfarm cancel %s` stops it", j.ID, shortID(j.ID), shortID(j.ID))
		return 0
	}
	return followDispatched(ctx, cl, c, j)
}

// followDispatched waits for a job to start, shows its output wherever it runs
// and exits as it does.
func followDispatched(ctx context.Context, cl farm.Client, c *controller.Controller, j dispatch.Job) int {
	id := j.ID
	broken := func(err error) int {
		if ctx.Err() != nil {
			fmt.Fprintf(os.Stderr, "workfarm: detached from job %s; it goes on without this command\n", id)
		} else {
			fmt.Fprintf(os.Stderr, "workfarm: %v\nworkfarm: job %s goes on without this command\n", err, id)
		}
		fmt.Fprintf(os.Stderr, "workfarm: `workfarm attach %s` follows it again; `workfarm cancel %s` stops it\n", shortID(id), shortID(id))
		return exitTransport
	}
	said := ""
	tell := func(msg string) {
		if msg != said {
			said = msg
			say("%s", msg)
		}
	}
	for {
		var local bool
		err := cl.Watch(ctx, id, func(now dispatch.Job) bool {
			j = now
			if j.State == dispatch.Running || j.State.Ended() {
				return false
			}
			if st, err := cl.State(ctx); err == nil {
				tell(standing(st, j))
			}
			return true
		})
		if err != nil {
			return broken(err)
		}
		if st, err := cl.State(ctx); err == nil {
			for _, r := range st.Runners {
				local = local || r.Local && r.Name == j.Runner
			}
		} else {
			return broken(err)
		}
		switch {
		case local && !j.Started.IsZero():
			tell(runsOn(j))
			if j, err = cl.FollowLocal(ctx, j, os.Stdout, os.Stderr); err != nil {
				return broken(err)
			}
			if !j.State.Ended() {
				tell(fmt.Sprintf("job %s went back to the queue", id))
				continue
			}
		case !local && ranRemotely(j):
			if !j.Started.IsZero() {
				tell(runsOn(j))
			}
			h, err := c.Hosts.Find(j.Runner)
			if err != nil {
				return fail(exitInternal, "%v", err)
			}
			attempt := j.Attempt
			res, err := c.Attach(ctx, controller.JobRef{ID: id, Host: h, Root: j.Spec.Dir})
			if err != nil && j.State.Ended() {
				return report(j) // refused before the worker made a log
			}
			if err != nil {
				return broken(err)
			}
			// The dispatcher has the last word: a lost job may run again.
			err = cl.Watch(ctx, id, func(now dispatch.Job) bool { j = now; return j.State.Held() && j.Attempt == attempt })
			if err != nil {
				return broken(err)
			}
			if !j.State.Ended() {
				tell(fmt.Sprintf("job %s went back to the queue", id))
				continue
			}
			return res.ExitCode
		}
		return report(j)
	}
}

// ranRemotely reports whether the worker may have a log to show.
func ranRemotely(j dispatch.Job) bool {
	return j.Runner != "" && (j.State == dispatch.Running || j.State.Ended())
}

func report(j dispatch.Job) int {
	switch j.State {
	case dispatch.Finished:
		say("job %s finished with exit code %d", j.ID, j.ExitCode)
		return j.ExitCode
	case dispatch.Canceled:
		say("job %s was canceled", j.ID)
		return 130
	}
	say("job %s %s: %s", j.ID, j.State, j.Reason)
	if j.ExitCode > 0 && j.ExitCode < 255 {
		return j.ExitCode
	}
	return 1
}

// standing says in one line what a job that has not started waits for.
func standing(s dispatch.Snapshot, j dispatch.Job) string {
	if j.State == dispatch.Assigned {
		return fmt.Sprintf("job %s: handing it to %s", j.ID, j.Runner)
	}
	msg := fmt.Sprintf("job %s is queued", j.ID)
	if why := waitsFor(s, j); why != "" {
		msg += ": " + why
	}
	return msg
}

func usable(r dispatch.Runner, j dispatch.Job) bool {
	if j.Spec.Pin != "" {
		return j.Spec.Pin == r.Name
	}
	return len(j.Spec.Runners) == 0 || slices.Contains(j.Spec.Runners, r.Name)
}

// waitsFor names, for each machine that could take the job, what is in its way.
func waitsFor(s dispatch.Snapshot, j dispatch.Job) string {
	var out []string
	for _, r := range s.Runners {
		if !usable(r, j) {
			continue
		}
		switch {
		case !r.Online:
			out = append(out, r.Name+" is offline")
			continue
		case r.Paused && j.Spec.Pin != r.Name:
			out = append(out, r.Name+" is paused")
			continue
		}
		var held []string
		for _, l := range s.Locks {
			if l.Runner == r.Name && len(l.Holders) > 0 && slices.Contains(l.Waiters, j.ID) {
				held = append(held, fmt.Sprintf("%s (held by %s)", l.Resource, shortID(l.Holders[0])))
			}
		}
		if i := slices.IndexFunc(j.Plan, func(o dispatch.Option) bool { return o.Runner == r.Name && o.Note != "" }); len(held) == 0 && i >= 0 {
			out = append(out, j.Plan[i].Note+" on "+r.Name)
		} else if len(held) == 0 {
			out = append(out, "its turn on "+r.Name)
		} else {
			out = append(out, strings.Join(held, ", ")+" on "+r.Name)
		}
	}
	if len(out) == 0 {
		return ""
	}
	text := "waiting for " + strings.Join(out, "; ")
	if len(j.Plan) > 0 && !j.Plan[0].Rough {
		text += " [best: " + dispatch.Describe(j.Plan[:1]) + "]"
	}
	return text
}

// runsOn says where a job runs, and why there if there was a choice.
func runsOn(j dispatch.Job) string {
	s := fmt.Sprintf("job %s runs on %s", j.ID, j.Runner)
	if len(j.Plan) > 1 {
		s += ": " + dispatch.Describe(j.Plan)
	}
	return s
}

func shortID(id string) string { return id[strings.LastIndexByte(id, '-')+1:] }

// ---- looking at the queue and changing it ------------------------------------

func farmFailure(err error) int {
	if errors.Is(err, localhttp.ErrNotRunning) {
		return fail(exitTransport, "the dispatcher is not running: start it with `workfarm dispatcher`")
	}
	return fail(exitInternal, "%v", err)
}

func cmdQueue(args []string) int {
	fs := newFlags("queue")
	asJSON := fs.Bool("json", false, "print the live state as JSON")
	recent := fs.Int("recent", 5, "how many ended jobs to show")
	machine := fs.String("machine", "", "only jobs that are on, or could go to, this machine")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	ctx, cl := context.Background(), farm.Client{Root: root()}
	s, old, err := look(ctx, cl, *recent, *machine)
	if err != nil {
		return farmFailure(err)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(s)
		return 0
	}
	printQueue(os.Stdout, s, old, time.Now())
	return 0
}

// cmdMonitor is queue, drawn again whenever something changes.
func cmdMonitor(args []string) int {
	fs := newFlags("monitor")
	recent := fs.Int("recent", 5, "how many ended jobs to show")
	machine := fs.String("machine", "", "only jobs that are on, or could go to, this machine")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	cl := farm.Client{Root: root()}
	for {
		s, old, err := look(ctx, cl, *recent, *machine)
		var b strings.Builder
		b.WriteString("\x1b[H\x1b[2J")
		if errors.Is(err, localhttp.ErrNotRunning) {
			b.WriteString("The dispatcher is not running. Jobs that already run go on without it.\n")
		} else if err != nil && ctx.Err() == nil {
			return farmFailure(err)
		} else {
			printQueue(&b, s, old, time.Now())
		}
		if ctx.Err() != nil {
			return 0
		}
		os.Stdout.WriteString(b.String())
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(time.Second):
		}
	}
}

func look(ctx context.Context, cl farm.Client, recent int, machine string) (s dispatch.Snapshot, old []dispatch.Job, err error) {
	if s, err = cl.State(ctx); err != nil {
		return s, nil, err
	}
	if recent > 0 {
		if old, err = cl.History(ctx, recent); err != nil {
			return s, nil, err
		}
	}
	if machine == "" {
		return s, old, nil
	}
	if machine, err = cl.Machine(ctx, machine); err != nil {
		return s, nil, err
	}
	s.Runners = slices.DeleteFunc(s.Runners, func(r dispatch.Runner) bool { return r.Name != machine })
	s.Locks = slices.DeleteFunc(s.Locks, func(l dispatch.Lock) bool { return l.Runner != machine })
	s.Jobs = slices.DeleteFunc(s.Jobs, func(j dispatch.Job) bool {
		if j.State.Held() {
			return j.Runner != machine
		}
		return !usable(dispatch.Runner{Name: machine}, j)
	})
	old = slices.DeleteFunc(old, func(j dispatch.Job) bool { return j.Runner != machine })
	return s, old, nil
}

func printQueue(out io.Writer, s dispatch.Snapshot, old []dispatch.Job, now time.Time) {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	defer w.Flush()
	fmt.Fprintln(w, "MACHINE\tSTATE\tBUSY\tFREE RAM\tCORES")
	for _, r := range s.Runners {
		state, busy, ram, cores := "online", "-", "-", "-"
		if !r.Online {
			state = "offline"
		}
		if r.Paused {
			state += ", paused"
		}
		if r.Specs != nil {
			cores = strconv.Itoa(r.Specs.Cores)
		}
		if r.Online && r.Load != nil {
			if r.Load.BusyPercent >= 0 {
				busy = fmt.Sprintf("%d%%", r.Load.BusyPercent)
			}
			ram = fmt.Sprintf("%.1f GB", float64(r.Load.RAMFreeMB)/1024)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Name, state, busy, ram, cores)
	}
	for _, r := range s.Runners {
		if !r.Online && r.Note != "" {
			fmt.Fprintf(w, "  %s: %s\n", r.Name, r.Note)
		}
	}
	section := func(title string, f func(dispatch.Job) bool, line func(dispatch.Job) string, jobs []dispatch.Job) {
		first := true
		for _, j := range jobs {
			if !f(j) {
				continue
			}
			if first {
				fmt.Fprintf(w, "\n%s\n", title)
				first = false
			}
			fmt.Fprintf(w, "  %s\tP%d\t%s\t%s\n", shortID(j.ID), j.Spec.Priority, line(j), describeJob(j))
		}
	}
	section("RUNNING", func(j dispatch.Job) bool { return j.State.Held() }, func(j dispatch.Job) string {
		if j.State == dispatch.Assigned {
			return "going to " + j.Runner
		}
		word := "on "
		if j.CancelRequested {
			word = "stopping on "
		}
		s := fmt.Sprintf("%s%s, %s", word, j.Runner, now.Sub(j.Started).Round(time.Second))
		if len(j.Plan) > 0 && !j.Plan[0].Rough {
			s += fmt.Sprintf(" of about %.0f min", max(j.Expected, 1))
		}
		return s
	}, s.Jobs)
	section("WAITING", func(j dispatch.Job) bool { return j.State == dispatch.Waiting },
		func(j dispatch.Job) string { return waitsFor(s, j) }, s.Jobs)
	section("RECENT", func(dispatch.Job) bool { return true }, func(j dispatch.Job) string {
		word := string(j.State)
		if j.State == dispatch.Finished {
			word = fmt.Sprintf("exit %d", j.ExitCode)
		}
		if j.Runner != "" {
			word += " on " + j.Runner
		}
		if !j.Started.IsZero() {
			word += ", " + j.Ended.Sub(j.Started).Round(time.Second).String()
		}
		return word
	}, old)
}

func describeJob(j dispatch.Job) string {
	d := j.Spec.Label
	if d == "" {
		d = strings.Join(j.Spec.Command, " ")
	}
	if j.Spec.Project != "" {
		d = j.Spec.Project + ": " + d
	}
	if j.Spec.Pin != "" {
		d += " [pinned to " + j.Spec.Pin + "]"
	}
	return d
}

// cmdUI opens the dashboard with a one-time key.
func cmdUI(args []string) int {
	fs := newFlags("ui")
	show := fs.Bool("print", false, "print the link, which works once and for a minute, instead of opening it")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	link, err := farm.Client{Root: root()}.Dashboard(context.Background())
	if err != nil {
		return farmFailure(err)
	}
	if *show {
		fmt.Println(link)
		return 0
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", link)
	case "darwin":
		cmd = exec.Command("open", link)
	default:
		cmd = exec.Command("xdg-open", link)
	}
	if err := cmd.Start(); err != nil {
		return fail(exitInternal, "could not open a browser: %v; `workfarm ui --print` prints the link", err)
	}
	return 0
}

func cmdPriority(args []string) int {
	if len(args) != 2 {
		return fail(exitUsage, "usage: workfarm priority <job> <1-5>")
	}
	level, err := strconv.Atoi(args[1])
	if err != nil {
		return fail(exitUsage, "the priority is a number from 1 (highest) to 5")
	}
	return changeJob(args[0], func(ctx context.Context, cl farm.Client, j dispatch.Job) (string, error) {
		return fmt.Sprintf("Job %s now has priority %d.", j.ID, level), cl.SetPriority(ctx, j.ID, level)
	})
}

func cmdMove(args []string) int {
	if len(args) != 2 {
		return fail(exitUsage, "usage: workfarm move <job> <machine>|any")
	}
	to := args[1]
	if to == "any" {
		to = ""
	}
	return changeJob(args[0], func(ctx context.Context, cl farm.Client, j dispatch.Job) (string, error) {
		name, err := cl.Pin(ctx, j.ID, to)
		if name == "" {
			return fmt.Sprintf("The dispatcher chooses the machine for job %s.", j.ID), err
		}
		return fmt.Sprintf("Job %s runs on %s only.", j.ID, name), err
	})
}

func changeJob(arg string, f func(context.Context, farm.Client, dispatch.Job) (string, error)) int {
	ctx, cl := context.Background(), farm.Client{Root: root()}
	j, err := cl.Find(ctx, arg)
	if err != nil {
		return farmFailure(err)
	}
	if j.State.Ended() {
		return fail(1, "job %s has ended", j.ID)
	}
	msg, err := f(ctx, cl, j)
	if err != nil {
		return farmFailure(err)
	}
	fmt.Println(msg)
	return 0
}

func cmdPause(args []string, paused bool) int {
	if len(args) != 1 {
		return fail(exitUsage, "usage: workfarm pause|resume <machine>")
	}
	name, err := farm.Client{Root: root()}.Pause(context.Background(), args[0], paused)
	if err != nil {
		return farmFailure(err)
	}
	if paused {
		fmt.Printf("%s gets no new jobs, except ones pinned to it. What runs there goes on.\n", name)
	} else {
		fmt.Printf("%s gets jobs again.\n", name)
	}
	return 0
}

// dispatched finds the job that the arguments of attach, logs or cancel name
// with the dispatcher. It returns false when there is no dispatcher, it has no
// such job, or --host asks for a worker directly.
func dispatched(args []string) (farm.Client, dispatch.Job, bool) {
	cl := farm.Client{Root: root()}
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return cl, dispatch.Job{}, false
	}
	j, err := cl.Find(context.Background(), args[0])
	return cl, j, err == nil
}

func attachDispatched(cl farm.Client, j dispatch.Job) int {
	c, code := newController()
	if c == nil {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return followDispatched(ctx, cl, c, j)
}

func cancelDispatched(cl farm.Client, j dispatch.Job) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if j.State.Ended() {
		fmt.Printf("Job %s had already ended (%s).\n", j.ID, j.State)
		return 0
	}
	if err := cl.Cancel(ctx, j.ID); err != nil {
		return farmFailure(err)
	}
	wait, stopWait := context.WithTimeout(ctx, 15*time.Second)
	defer stopWait()
	if err := cl.Watch(wait, j.ID, func(now dispatch.Job) bool { j = now; return true }); err != nil {
		fmt.Printf("Asked for job %s to stop; it still runs on %s.\n", j.ID, j.Runner)
		return 1
	}
	if j.State == dispatch.Canceled {
		fmt.Printf("Canceled job %s.\n", j.ID)
	} else {
		fmt.Printf("Job %s ended before it could be canceled (%s).\n", j.ID, j.State)
	}
	return 0
}

// logsLocal prints the log so far of a job that ran on this machine.
func logsLocal(cl farm.Client, j dispatch.Job) int {
	f, err := os.Open(cl.LocalLog(j.ID))
	if errors.Is(err, os.ErrNotExist) {
		say("job %s has no output on this machine (%s)", j.ID, j.State)
		return 0
	}
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	defer f.Close()
	io.Copy(os.Stdout, f)
	if e, err := os.Open(cl.LocalErr(j.ID)); err == nil {
		defer e.Close()
		io.Copy(os.Stderr, e)
	}
	if !j.State.Ended() {
		say("job %s has not ended; `workfarm attach %s` follows it", j.ID, shortID(j.ID))
	}
	return 0
}
