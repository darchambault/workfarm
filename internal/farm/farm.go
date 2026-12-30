// Package farm is the dispatcher program: the queue and the locks of
// internal/dispatch, this machine's runner and every paired worker driven from
// them, and the local interface that the commands use.
package farm

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/localhttp"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/runner"
	"github.com/darchambault/workfarm/internal/trust"
)

// Port is where the dispatcher answers, if nothing else on this machine does.
const Port = 47821

// Options configures Serve.
type Options struct {
	Root       string // the data root
	Name       string // this machine's name as a runner; default: its host name
	Controller *controller.Controller
	Log        *log.Logger
	Pace       dispatch.Pace // default: 1 s, and 15 s for a worker that is offline
	// Rescan is how often newly paired workers are looked for; default 30 s.
	Rescan time.Duration
	// Patience is how long a tied job goes on without a sign of the command
	// that submitted it; default 1 minute.
	Patience time.Duration
}

type server struct {
	Options
	d *dispatch.Dispatcher
}

// Serve runs the dispatcher until ctx ends. Jobs keep running without it.
func Serve(ctx context.Context, o Options) error {
	if o.Name == "" {
		o.Name, _ = os.Hostname()
	}
	if o.Name == "" {
		o.Name = controller.LocalHost
	}
	if o.Pace == (dispatch.Pace{}) {
		o.Pace = dispatch.Pace{Every: time.Second, Offline: 15 * time.Second}
	}
	if o.Rescan == 0 {
		o.Rescan = 30 * time.Second
	}
	if o.Patience == 0 {
		o.Patience = time.Minute
	}
	dir := home.Dispatcher(o.Root)
	// The place comes first: two dispatchers on one queue would each give the
	// same locks out.
	l, err := localhttp.Listen(dir, Port)
	if err != nil {
		return err
	}
	d, err := dispatch.Open(filepath.Join(dir, "queue.db"))
	if err != nil {
		l.Close()
		return err
	}
	defer d.Close()
	s := &server{o, d}
	if err := d.AddRunner(o.Name, true); err != nil {
		l.Close()
		return err
	}
	api, err := dispatch.NewAPI(d, l.Token)
	if err != nil {
		l.Close()
		return err
	}
	api.Prepare, api.Log = s.prepare, s.copyLog

	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	local := o.Pace
	local.Offline = min(local.Offline, 2*time.Second)
	wg.Go(func() {
		dispatch.Drive(ctx, d, o.Name, runner.Client{Dir: home.Runner(o.Root)}, local, o.Log.Printf)
	})
	wg.Go(func() { s.driveWorkers(ctx, &wg) })
	wg.Go(func() {
		for {
			if err := api.Sweep(o.Patience); err != nil {
				o.Log.Printf("canceling abandoned jobs: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(o.Patience / 10):
			}
		}
	})
	o.Log.Printf("the dispatcher is ready on %s", l.Addr())
	return l.Serve(ctx, api)
}

// driveWorkers drives every paired worker, starting and stopping as they are
// paired and unpaired.
func (s *server) driveWorkers(ctx context.Context, wg *sync.WaitGroup) {
	driven := map[string]context.CancelFunc{}
	for {
		hosts, err := s.Controller.Hosts.List()
		if err != nil {
			s.Log.Printf("reading the paired workers: %v", err)
		} else {
			for name, stop := range driven {
				if !slices.ContainsFunc(hosts, func(h trust.Host) bool { return h.Name == name }) {
					s.Log.Printf("%s is no longer paired", name)
					stop()
					delete(driven, name)
				}
			}
			for _, h := range hosts {
				if driven[h.Name] != nil {
					continue
				}
				if strings.EqualFold(h.Name, s.Name) {
					s.Log.Printf("the worker %s has this machine's name, so it gets no jobs: pair it under another", h.Name)
					continue
				}
				if err := s.d.AddRunner(h.Name, false); err != nil {
					s.Log.Printf("%s: %v", h.Name, err)
					continue
				}
				hctx, stop := context.WithCancel(ctx)
				driven[h.Name] = stop
				wg.Go(func() {
					w := s.Controller.NewWorker(h)
					defer w.Close()
					dispatch.Drive(hctx, s.d, h.Name, w, s.Pace, s.Log.Printf)
					if ctx.Err() == nil {
						s.d.Disconnected(h.Name, "it is no longer paired")
					}
				})
			}
		}
		select {
		case <-ctx.Done():
			for _, stop := range driven {
				stop()
			}
			return
		case <-time.After(s.Rescan):
		}
	}
}

// prepare completes a submitted job: which project it belongs to, what it must
// lock, and which machines can run it.
//
// A command that the project's workfarm.toml lists can run on any machine that
// has what its entry requires. Any other command runs on this machine only, in
// the folder it was given from.
func (s *server) prepare(j dispatch.Spec) (dispatch.Spec, error) {
	if len(j.Command) == 0 {
		return j, errors.New("no command")
	}
	if !filepath.IsAbs(j.Dir) {
		return j, fmt.Errorf("the folder %q is not a full path", j.Dir)
	}
	runners := s.d.Snapshot().Runners
	if j.Pin != "" {
		name, err := match(runners, j.Pin)
		if err != nil {
			return j, err
		}
		j.Pin = name
	}
	j.Allow, j.Runners, j.RuledOut = "", nil, nil
	cfg, entry, root, err := listed(j.Dir, j.Command)
	if j.Here {
		// Not a matter for the project's workfarm.toml, not even a broken one.
		if j.Pin != "" && j.Pin != s.Name {
			return j, fmt.Errorf("this command runs on %s only", s.Name)
		}
		if j.Project = ""; root != "" {
			j.Project = filepath.Base(root)
		}
		j.Runners = []string{s.Name}
		j.RuledOut = []string{"every other machine: the command was given to run in its own folder"}
		return j, nil
	}
	if err != nil {
		return j, err
	}
	if entry == nil {
		if j.Pin != "" && j.Pin != s.Name {
			return j, fmt.Errorf("only a command listed in the project's %s can run on %s: add an [[allow]] entry that matches it", project.FileName, j.Pin)
		}
		j.Runners = []string{s.Name}
		j.RuledOut = []string{"every other machine: the command is not listed in a " + project.FileName}
		return j, nil
	}
	resolved, err := entry.ResolveUnity(func(rel string) ([]byte, error) {
		return os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	})
	if err != nil {
		return j, err
	}
	for i, p := range j.Pulls {
		if j.Pulls[i], err = project.CleanRel(strings.TrimSuffix(filepath.ToSlash(p), "/")); err != nil {
			return j, fmt.Errorf("--pull: %w", err)
		}
	}
	if entry.Pin != "" && j.Pin == "" {
		if j.Pin, err = match(runners, entry.Pin); err != nil {
			return j, fmt.Errorf("[[allow]] %q is pinned: %w", entry.Name, err)
		}
	}
	if j.Size == "" {
		j.Size = entry.Size
	}
	j.Cores, j.RAMGB, j.Rerun = entry.Cores, entry.RAMGB, entry.Rerun
	if entry.Exclusive && !slices.ContainsFunc(j.Claims, func(c dispatch.Claim) bool { return c.Resource == dispatch.Everything }) {
		j.Claims = append(j.Claims, dispatch.Claim{Resource: dispatch.Everything})
	}
	j.Dir, j.Allow, j.Project = root, entry.Name, filepath.Base(root)
	if j.Label == "" {
		j.Label = entry.Name
	}
	for _, r := range append([]string{cfg.LocalResource(root)}, entry.Resources...) {
		if !slices.ContainsFunc(j.Claims, func(c dispatch.Claim) bool { return strings.EqualFold(c.Resource, r) }) {
			j.Claims = append(j.Claims, dispatch.Claim{Resource: r})
		}
	}
	var why []string
	for _, r := range runners {
		switch {
		case r.Local && j.Pin != r.Name && cfg.Local.Auto != nil && !*cfg.Local.Auto:
			why = append(why, fmt.Sprintf("%s: the project keeps jobs off it unless they are sent there (local.auto)", r.Name))
		case r.Specs == nil && r.Note != "":
			why = append(why, fmt.Sprintf("%s: %s", r.Name, r.Note))
		case r.Specs == nil:
			why = append(why, r.Name+": it has not connected yet")
		default:
			if lacks := resolved.Missing(machineOf(r.Specs)); len(lacks) > 0 {
				why = append(why, fmt.Sprintf("%s lacks %s", r.Name, strings.Join(lacks, ", ")))
				continue
			}
			j.Runners = append(j.Runners, r.Name)
		}
	}
	j.RuledOut = why
	if j.Pin != "" && !slices.Contains(j.Runners, j.Pin) {
		return j, fmt.Errorf("%s cannot run %q (%s)", j.Pin, entry.Name, strings.Join(why, "; "))
	}
	if len(j.Runners) == 0 {
		return j, fmt.Errorf("no machine can run %q (%s)", entry.Name, strings.Join(why, "; "))
	}
	return j, nil
}

// listed finds the project around dir and the entry that lists the command.
// entry is nil when there is no project or no such entry.
func listed(dir string, command []string) (*project.Config, *project.Allow, string, error) {
	root, err := controller.FindRoot(dir)
	if errors.Is(err, controller.ErrNoProject) {
		return nil, nil, "", nil
	}
	if err != nil {
		return nil, nil, "", err
	}
	cfg, err := project.Load(root)
	if err != nil {
		return nil, nil, "", err
	}
	entry, ok := cfg.Match(command)
	if !ok {
		return cfg, nil, root, nil
	}
	return cfg, entry, root, nil
}

// match finds a runner by name, in any case; "local" is this machine.
func match(rs []dispatch.Runner, name string) (string, error) {
	var names []string
	for _, r := range rs {
		if strings.EqualFold(r.Name, name) || r.Local && strings.EqualFold(name, controller.LocalHost) {
			return r.Name, nil
		}
		names = append(names, r.Name)
	}
	return "", fmt.Errorf("no machine is named %q: there is %s", name, strings.Join(names, ", "))
}

func machineOf(s *dispatch.Specs) project.Machine {
	return project.Machine{RAMTotalMB: s.RAMTotalMB, GPUs: len(s.GPUs), Unity: s.Unity,
		UnityLicensed: s.UnityLicensed, Toolchains: s.Toolchains}
}
