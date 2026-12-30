package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/farm"
	"github.com/darchambault/workfarm/internal/localhttp"
	"github.com/darchambault/workfarm/internal/wgstatus"
)

// The stand-in for workgate: this same program under the name "workgate". It
// takes workgate's arguments and sends the work to the dispatcher, so scripts
// that call workgate share the one queue. It behaves as workgate does where
// that matters to a script: the command runs here, in this folder, with only
// the named resources; its output and error output stay apart; its exit code
// comes back; and stopping this program stops the command.

const standInUsage = `workgate is now a stand-in: workfarm's dispatcher has the queue.

  workgate run <resource>[,<resource>...] [--label "<description>"] [--priority <1-5>]
               [--tag <name>]... [--block-tag <name>]... [--block-all] -- <command> [args...]
  workgate status [<resource>] [--recent[=<count>]] [--json]
  workgate monitor
  workgate priority <id> <1-5>

Use workfarm run, queue, monitor and priority in new scripts.
` + "`workfarm replace-workgate --undo` brings workgate back.\n"

// exitInterrupted is workgate's exit code after Ctrl+C.
const exitInterrupted = 130

func gateSay(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[workgate] "+format+"\n", args...)
}

func gateFail(code int, format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "workgate: "+format+"\n", args...)
	return code
}

func standIn(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, standInUsage)
		return exitUsage
	}
	switch args[0] {
	case wgstatus.StandInFlag:
		fmt.Println(wgstatus.StandInAnswer)
		return 0
	case "run":
		return standInRun(args[1:])
	case "status":
		return standInStatus(args[1:])
	case "monitor":
		return cmdMonitor(nil)
	case "priority":
		return cmdPriority(args[1:])
	case "help", "-h", "--help":
		fmt.Print(standInUsage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "workgate: unknown command %q\n\n%s", args[0], standInUsage)
	return exitUsage
}

// standInSpec reads the arguments of `workgate run`.
func standInSpec(args []string) (dispatch.Spec, error) {
	cut := slices.Index(args, "--")
	if cut < 0 {
		return dispatch.Spec{}, errors.New("missing -- before the command to run")
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f claimFlags
	fs.Var(&f.tags, "tag", "")
	fs.Var(&f.blockTags, "block-tag", "")
	fs.BoolVar(&f.blockAll, "block-all", false, "")
	label := fs.String("label", "", "")
	priority := fs.String("priority", "3", "")
	names, err := parseInterleaved(fs, args[:cut])
	switch {
	case err != nil:
		return dispatch.Spec{}, err
	case len(names) == 0:
		return dispatch.Spec{}, errors.New("missing resource name")
	case len(names) > 1:
		return dispatch.Spec{}, fmt.Errorf("unexpected argument %q (child command must follow --)", names[1])
	case cut == len(args)-1:
		return dispatch.Spec{}, errors.New("no command given after --")
	}
	level, err := strconv.Atoi(*priority)
	if err != nil || level < dispatch.PriorityHighest || level > dispatch.PriorityLowest {
		return dispatch.Spec{}, fmt.Errorf("invalid priority %q: use 1 (highest) to 5 (lowest)", *priority)
	}
	f.resources = names
	return dispatch.Spec{Command: args[cut+1:], Label: *label, Priority: level, Claims: f.claims(),
		Here: true, Split: true, Tied: true}, nil
}

func quoteClaims(cs []dispatch.Claim) string {
	var out []string
	for _, c := range cs {
		out = append(out, strconv.Quote(c.Resource))
	}
	return strings.Join(out, ", ")
}

func standInRun(args []string) int {
	s, err := standInSpec(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "workgate: %v\n\n%s", err, standInUsage)
		return exitUsage
	}
	if s.Dir, err = os.Getwd(); err != nil {
		return gateFail(exitInternal, "error: %v", err)
	}
	s.Env = os.Environ()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cl := farm.Client{Root: root()}
	gateSay("workfarm's dispatcher runs this now; `workfarm run` does the same")
	if err := waitForDispatcher(ctx, cl, gateSay); ctx.Err() != nil {
		return exitInterrupted
	} else if err != nil {
		return gateFail(exitInternal, "error: %v", err)
	}
	j, err := cl.Submit(ctx, s)
	var refused *localhttp.Error
	if errors.As(err, &refused) && refused.Code < 500 {
		return gateFail(exitUsage, "%v", err)
	}
	if err != nil {
		return gateFail(exitInternal, "error: %v", err)
	}

	beat, stopBeat := context.WithCancel(context.Background())
	defer stopBeat()
	go func() {
		for {
			cl.Alive(beat, j.ID) // a miss is made up for by the next
			select {
			case <-beat.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	}()

	interrupted := func() int {
		gateSay("Interrupted; stopping the command")
		wait, stopWait := context.WithTimeout(context.Background(), 20*time.Second)
		defer stopWait()
		if err := cl.Cancel(wait, j.ID); err == nil {
			cl.Watch(wait, j.ID, func(dispatch.Job) bool { return true })
		}
		return exitInterrupted
	}
	said := false
	for {
		err := cl.Watch(ctx, j.ID, func(now dispatch.Job) bool {
			j = now
			if j.State == dispatch.Waiting && !said {
				said = true
				why := ""
				if st, err := cl.State(ctx); err == nil {
					why = ": " + waitsFor(st, j)
				}
				gateSay("Queued for %s%s", quoteClaims(s.Claims), why)
			}
			return j.State == dispatch.Waiting || j.State == dispatch.Assigned
		})
		if err == nil && !j.Started.IsZero() {
			gateSay("Acquired %s", quoteClaims(s.Claims))
			j, err = cl.FollowLocal(ctx, j, os.Stdout, os.Stderr)
		}
		if ctx.Err() != nil {
			return interrupted()
		}
		if err != nil {
			return gateFail(exitInternal, "error: %v; job %s may still run (`workfarm queue`)", err, j.ID)
		}
		if j.State.Ended() {
			break
		}
	}
	switch j.State {
	case dispatch.Finished:
		gateSay("Released %s", quoteClaims(s.Claims))
		return j.ExitCode
	case dispatch.Canceled:
		gateSay("Canceled")
		return exitInterrupted
	}
	if j.ExitCode > 0 {
		return gateFail(j.ExitCode, "%s", j.Reason)
	}
	return gateFail(exitInternal, "%s", j.Reason)
}

// waitForDispatcher returns once the dispatcher answers, or with ctx's error.
// Nothing runs without it: going around it would go around the locks.
func waitForDispatcher(ctx context.Context, cl farm.Client, say func(string, ...any)) error {
	for said := false; !cl.Running(ctx); said = true {
		if _, err := (localhttp.Client{Dir: keptDir("dispatcher")}).URL(); errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("this account may not use the dispatcher: %w", err)
		}
		if !said {
			say("waiting for workfarm's dispatcher, which is not running: `workfarm start` starts it")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return ctx.Err()
}

// gateDoc is `workgate status --json`.
type gateDoc struct {
	Resources []gateResource `json:"resources"`
}

type gateResource struct {
	Resource string    `json:"resource"`
	Running  []gateJob `json:"running"`
	Waiting  []gateJob `json:"waiting"`
}

type gateJob struct {
	ID         string   `json:"id"`
	Label      string   `json:"label,omitempty"`
	Priority   int      `json:"priority"`
	CreatedAt  string   `json:"created_at"`
	AcquiredAt string   `json:"acquired_at,omitempty"`
	Resources  []string `json:"resources,omitempty"`
	Command    string   `json:"command,omitempty"`
}

// gateStatus is this machine's part of the live state, as workgate tells it.
func gateStatus(s dispatch.Snapshot, only string) gateDoc {
	jobs := map[string]gateJob{}
	for _, j := range s.Jobs {
		g := gateJob{ID: shortID(j.ID), Label: j.Spec.Label, Priority: j.Spec.Priority,
			CreatedAt: j.Created.Format(time.RFC3339Nano), Command: strings.Join(j.Spec.Command, " ")}
		if !j.Started.IsZero() {
			g.AcquiredAt = j.Started.Format(time.RFC3339Nano)
		}
		if len(j.Spec.Claims) > 1 {
			for _, c := range j.Spec.Claims {
				g.Resources = append(g.Resources, c.Resource)
			}
		}
		jobs[j.ID] = g
	}
	local := ""
	for _, r := range s.Runners {
		if r.Local {
			local = r.Name
		}
	}
	doc := gateDoc{Resources: []gateResource{}}
	for _, l := range s.Locks {
		if l.Runner != local || only != "" && !strings.EqualFold(l.Resource, only) {
			continue
		}
		r := gateResource{Resource: l.Resource, Running: []gateJob{}, Waiting: []gateJob{}}
		for _, id := range l.Holders {
			r.Running = append(r.Running, jobs[id])
		}
		for _, id := range l.Waiters {
			r.Waiting = append(r.Waiting, jobs[id])
		}
		doc.Resources = append(doc.Resources, r)
	}
	return doc
}

func standInStatus(args []string) int {
	recent, asJSON, only := 0, false, ""
	for _, a := range args {
		n, isRecent := strings.CutPrefix(a, "--recent=")
		switch {
		case a == "--json":
			asJSON = true
		case a == "--recent":
			recent = 5
		case isRecent:
			var err error
			if recent, err = strconv.Atoi(n); err != nil || recent < 1 {
				return gateFail(exitUsage, "invalid count %q", n)
			}
		case strings.HasPrefix(a, "-") || only != "":
			return gateFail(exitUsage, "unexpected argument %q", a)
		default:
			only = a
		}
	}
	s, old, err := look(context.Background(), farm.Client{Root: root()}, recent, "local")
	if err != nil {
		return farmFailure(err)
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(gateStatus(s, only))
		return 0
	}
	if only != "" {
		has := func(j dispatch.Job) bool {
			return slices.ContainsFunc(j.Spec.Claims, func(c dispatch.Claim) bool { return strings.EqualFold(c.Resource, only) })
		}
		s.Jobs = slices.DeleteFunc(s.Jobs, func(j dispatch.Job) bool { return !has(j) })
		old = slices.DeleteFunc(old, func(j dispatch.Job) bool { return !has(j) })
	}
	printQueue(os.Stdout, s, old, time.Now())
	return 0
}
