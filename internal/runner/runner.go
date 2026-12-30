// Package runner runs a dispatcher's jobs on the dispatcher's own machine, in
// the project folder itself. It is a program of its own, so that the
// dispatcher can be restarted or updated while jobs run.
//
// It has no queue and takes no locks: it runs what it is handed at once, and
// says what it has when asked.
package runner

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/darchambault/workfarm/internal/awake"
	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/jobs"
	"github.com/darchambault/workfarm/internal/procguard"
	"github.com/darchambault/workfarm/internal/sysinfo"
	"github.com/darchambault/workfarm/internal/tooling"
	"github.com/darchambault/workfarm/internal/version"
	"github.com/darchambault/workfarm/internal/wgstatus"
)

// keepFor is how long an ended job's record and log stay.
const keepFor = 30 * 24 * time.Hour

const specsEvery = 5 * time.Second

// gateGrace is how long workgate gets to end by itself after a cancel.
const gateGrace = 5 * time.Second

// Runner is this machine's runner.
type Runner struct {
	dir string // home.Runner
	// workgate, if set, is the workgate that jobs also go through, for as long
	// as other programs on this machine still use it.
	workgate string
	log      *log.Logger

	mu      sync.Mutex
	live    map[string]*process
	specsAt time.Time
	tools   tooling.Tools
	toolsAt time.Time
}

type process struct {
	attempt  int
	cmd      *exec.Cmd
	guard    *procguard.Guard
	argv     []string
	canceled bool
}

// New opens the runner's folder. Jobs that a previous runner left unfinished
// ended with it, and are recorded as lost.
func New(dir, workgate string, l *log.Logger) (*Runner, error) {
	r := &Runner{dir: dir, workgate: workgate, log: l, live: map[string]*process{}}
	if err := os.MkdirAll(r.jobsDir(), 0o700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.jobsDir())
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || !jobs.ValidID(e.Name()) {
			continue
		}
		j, err := r.readJob(e.Name())
		if err != nil {
			continue
		}
		if end, ended := r.readEnd(j.ID); ended {
			if info, err := os.Stat(r.path(j.ID, "end.json")); err == nil && time.Since(info.ModTime()) > keepFor {
				os.RemoveAll(filepath.Join(r.jobsDir(), end.JobID))
			}
			continue
		}
		lost := dispatch.Report{JobID: j.ID, Attempt: j.Attempt, State: dispatch.Lost, ExitCode: 1, Reason: "the runner stopped while the job ran"}
		if err := r.writeEnd(lost); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *Runner) jobsDir() string             { return filepath.Join(r.dir, "jobs") }
func (r *Runner) path(id, name string) string { return filepath.Join(r.jobsDir(), id, name) }
func (r *Runner) writeEnd(e dispatch.Report) error {
	return fsutil.WriteJSON(r.path(e.JobID, "end.json"), e)
}

// ErrPath is where the runner in dir keeps the error output of a job that has
// it apart (Spec.Split).
func ErrPath(dir, id string) string { return LogPath(dir, id) + ".err" }

// LogPath is where the runner in dir keeps a job's output.
func LogPath(dir, id string) string { return filepath.Join(dir, "jobs", id, "log") }

func (r *Runner) readJob(id string) (dispatch.Job, error) {
	var j dispatch.Job
	return j, fsutil.ReadJSON(r.path(id, "job.json"), &j)
}

func (r *Runner) readEnd(id string) (dispatch.Report, bool) {
	var e dispatch.Report
	return e, fsutil.ReadJSON(r.path(id, "end.json"), &e) == nil
}

// account is what the runner has: every live job, and the held ones that have
// ended.
func (r *Runner) account(held []string) dispatch.Account {
	r.mu.Lock()
	defer r.mu.Unlock()
	acc := dispatch.Account{Jobs: []dispatch.Report{}}
	for id, p := range r.live {
		acc.Jobs = append(acc.Jobs, dispatch.Report{JobID: id, Attempt: p.attempt, State: dispatch.Running})
	}
	for _, id := range held {
		if r.live[id] == nil && jobs.ValidID(id) {
			if e, ok := r.readEnd(id); ok {
				acc.Jobs = append(acc.Jobs, e)
			}
		}
	}
	if time.Since(r.specsAt) >= specsEvery {
		r.specsAt = time.Now()
		acc.Specs, acc.Load = r.machine()
	}
	return acc
}

func (r *Runner) machine() (*dispatch.Specs, *dispatch.Load) {
	if time.Since(r.toolsAt) > 5*time.Minute {
		r.tools, r.toolsAt = tooling.Detect(), time.Now()
	}
	in := sysinfo.Read(r.dir)
	s := &dispatch.Specs{Version: version.Version, OS: in.OS, Arch: in.Arch, Cores: in.Cores, RAMTotalMB: in.RAMTotalMB,
		GPUs: in.GPUs, UnityLicensed: r.tools.UnityLicensed, Toolchains: r.tools.Toolchains}
	for _, u := range r.tools.Unity {
		if s.Unity == nil {
			s.Unity = map[string][]string{}
		}
		s.Unity[u.Version] = u.Modules
	}
	return s, &dispatch.Load{At: time.Now().UTC(), BusyPercent: in.BusyPct, RAMFreeMB: in.RAMFreeMB, DiskFreeMB: in.DiskFreeMB}
}

var errBusy = errors.New("an earlier attempt of the job has not ended")

// start runs a job. Repeating it for the same attempt does nothing.
func (r *Runner) start(j dispatch.Job) error {
	if !jobs.ValidID(j.ID) || j.Attempt < 1 || len(j.Spec.Command) == 0 {
		return dispatch.Refused{Err: errors.New("invalid job")}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.live[j.ID]; p != nil {
		if p.attempt == j.Attempt {
			return nil
		}
		return errBusy
	}
	if e, ended := r.readEnd(j.ID); ended && e.Attempt == j.Attempt {
		return nil
	}
	if err := os.RemoveAll(filepath.Join(r.jobsDir(), j.ID)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(r.jobsDir(), j.ID), 0o700); err != nil {
		return err
	}
	saved := j
	saved.Spec.Env = nil // it can hold secrets, and is not needed again
	if err := fsutil.WriteJSON(r.path(j.ID, "job.json"), saved); err != nil {
		return err
	}
	p, logf, err := r.launch(j)
	if err != nil {
		// The job is over: say so as its end, not as a failed hand-over.
		r.log.Printf("job %s did not start: %v", j.ID, err)
		return r.writeEnd(dispatch.Report{JobID: j.ID, Attempt: j.Attempt, State: dispatch.Failed, ExitCode: 127, Reason: err.Error()})
	}
	r.live[j.ID] = p
	r.log.Printf("job %s started: %s", j.ID, strings.Join(j.Spec.Command, " "))
	go r.wait(j, p, logf)
	return nil
}

func (r *Runner) launch(j dispatch.Job) (*process, *os.File, error) {
	argv, err := r.argv(j, r.gate())
	if err != nil {
		return nil, nil, err
	}
	env := j.Spec.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	name, err := lookPath(argv[0], j.Spec.Dir, env)
	if err != nil {
		return nil, nil, err
	}
	logf, err := os.OpenFile(r.path(j.ID, "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, err
	}
	errf := logf
	if j.Spec.Split {
		if errf, err = os.OpenFile(ErrPath(r.dir, j.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			logf.Close()
			return nil, nil, err
		}
		defer errf.Close() // the command has its own hold on it
	}
	cmd := exec.Command(name, argv[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = j.Spec.Dir, logf, errf
	cmd.Env = append(env[:len(env):len(env)], "WORKFARM=1", "WORKFARM_LOCAL=1", "WORKFARM_JOB="+j.ID, "WORKFARM_ALLOW="+j.Spec.Allow)
	procguard.Setup(cmd)
	procguard.FixBatch(cmd)
	if err := cmd.Start(); err != nil {
		logf.Close()
		return nil, nil, err
	}
	guard, err := procguard.New(cmd.Process)
	if err != nil {
		r.log.Printf("job %s: could not tie its processes to the runner: %v", j.ID, err)
	}
	return &process{attempt: j.Attempt, cmd: cmd, guard: guard, argv: argv}, logf, nil
}

func (r *Runner) wait(j dispatch.Job, p *process, logf *os.File) {
	defer awake.Hold()()
	err := p.cmd.Wait()
	if p.guard != nil {
		p.guard.Close()
	}
	logf.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	end := dispatch.Report{JobID: j.ID, Attempt: j.Attempt, State: dispatch.Finished}
	var ee *exec.ExitError
	switch {
	case p.canceled:
		end.State, end.ExitCode, end.Reason = dispatch.Canceled, 130, "canceled while running"
	case errors.As(err, &ee):
		end.ExitCode = ee.ExitCode()
	case err != nil:
		end.State, end.ExitCode, end.Reason = dispatch.Failed, 1, err.Error()
	}
	// Until the end is on disk the job counts as running, and its locks stay.
	for err := r.writeEnd(end); err != nil; err = r.writeEnd(end) {
		r.log.Printf("job %s: recording its end: %v; trying again", j.ID, err)
		r.mu.Unlock()
		time.Sleep(5 * time.Second)
		r.mu.Lock()
	}
	delete(r.live, j.ID)
	r.log.Printf("job %s %s, exit %d", j.ID, end.State, end.ExitCode)
}

func (r *Runner) stop(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.live[id]
	if p == nil {
		return nil
	}
	if p.canceled {
		return nil
	}
	p.canceled = true
	// Killed together with its command, workgate leaves its entry behind, and
	// the next job waits a minute for it to go stale. So the command goes
	// first, and workgate gets a moment to clear up.
	if r.workgate != "" && len(p.argv) > 0 && p.argv[0] == r.workgate && p.guard != nil && p.guard.KillChildren() {
		time.AfterFunc(gateGrace, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.live[id] == p {
				p.kill()
			}
		})
		return nil
	}
	return p.kill()
}

func (p *process) kill() error {
	if p.guard != nil && p.guard.Kill() == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

// gate is the workgate to go through now. Once workfarm's stand-in is in its
// place there is none: the stand-in would only send the job back here.
func (r *Runner) gate() string {
	if r.workgate == "" || wgstatus.StandIn(r.workgate) {
		return ""
	}
	return r.workgate
}

// argv is the job's command, through workgate where that is still in use.
func (r *Runner) argv(j dispatch.Job, workgate string) ([]string, error) {
	if workgate == "" || len(j.Spec.Claims) == 0 {
		return j.Spec.Command, nil
	}
	var names, flags []string
	for _, c := range j.Spec.Claims {
		tag, isTag := strings.CutPrefix(c.Resource, dispatch.TagPrefix)
		switch {
		case c.Resource == dispatch.Everything:
			flags = append(flags, "--block-all")
		case isTag && c.Shared:
			flags = append(flags, "--tag", tag)
		case isTag:
			flags = append(flags, "--block-tag", tag)
		case strings.HasPrefix(c.Resource, dispatch.FolderPrefix):
			return nil, fmt.Errorf("workgate cannot hold %q", c.Resource)
		default:
			names = append(names, c.Resource)
		}
	}
	if len(names) == 0 {
		names = []string{"workfarm-" + j.ID} // workgate wants one
	}
	argv := []string{workgate, "run", strings.Join(names, ","), "--priority", strconv.Itoa(j.Spec.Priority)}
	if j.Spec.Label != "" {
		argv = append(argv, "--label", j.Spec.Label)
	}
	argv = append(append(argv, flags...), "--")
	return append(argv, j.Spec.Command...), nil
}

// lookPath finds a program the way the submitter's shell would: by their PATH
// and from their folder, not the runner's.
func lookPath(name, dir string, env []string) (string, error) {
	if filepath.IsAbs(name) {
		return exec.LookPath(name)
	}
	if strings.ContainsAny(name, `/\`) {
		return exec.LookPath(filepath.Join(dir, name))
	}
	list := ""
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if k == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(k, "PATH") {
			list = v
		}
	}
	for _, d := range filepath.SplitList(list) {
		if !filepath.IsAbs(d) {
			continue
		}
		if p, err := exec.LookPath(filepath.Join(d, name)); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%q is not on the PATH", name)
}

// Handler serves the runner to the dispatcher that knows token.
func (r *Runner) Handler(token string) http.Handler {
	mux := http.NewServeMux()
	handle(mux, "/check", func(held []string) (dispatch.Account, error) { return r.account(held), nil })
	handle(mux, "/start", func(j dispatch.Job) (struct{}, error) { return struct{}{}, r.start(j) })
	handle(mux, "/stop", func(id string) (struct{}, error) { return struct{}{}, r.stop(id) })
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(q.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, q)
	})
}

func handle[In, Out any](mux *http.ServeMux, path string, f func(In) (Out, error)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, q *http.Request) {
		var in In
		if err := json.NewDecoder(io.LimitReader(q.Body, 8<<20)).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		out, err := f(in)
		var refused dispatch.Refused
		switch {
		case errors.As(err, &refused):
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(out)
		}
	})
}
