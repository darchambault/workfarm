// Package dispatch is the dispatcher's core: the one queue, and the one set
// of locks, for every machine in the farm.
//
// Runners hold no queue and take no locks. They run the job they are handed
// and report back. Choosing a machine for a job and taking its locks there is
// a single step, saved before any runner hears of it.
//
// Two rules keep that safe when something stops:
//
//   - A lock is released only when a runner says the job has ended or that it
//     does not have it. Silence never releases a lock.
//   - After a restart nothing starts on a runner until that runner has
//     connected and said what it is running.
//
// Locks are kept per runner: "gpu" on one machine and "gpu" on another are
// different locks.
package dispatch

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"
)

// State is where a job is in its life.
type State string

const (
	Waiting  State = "waiting"  // in the queue, holding nothing
	Assigned State = "assigned" // locks held, the runner has not confirmed yet
	Running  State = "running"  // locks held, the runner has it
	Finished State = "finished" // the command ran; ExitCode is its own
	Failed   State = "failed"   // ended around the command; see Reason
	Lost     State = "lost"     // the runner no longer has it and cannot say how it ended
	Canceled State = "canceled"
)

// Held reports whether a job in this state holds its locks.
func (s State) Held() bool { return s == Assigned || s == Running }

// Ended reports whether the state is final.
func (s State) Ended() bool { return s != Waiting && !s.Held() }

// Priorities, as in workgate: 1 is the highest.
const (
	PriorityHighest = 1
	PriorityDefault = 3
	PriorityLowest  = 5
)

// Spec is what a submitter asks for.
type Spec struct {
	Command []string `json:"command"`
	Dir     string   `json:"dir,omitempty"`     // the source folder
	Project string   `json:"project,omitempty"` // for display and filtering
	Label   string   `json:"label,omitempty"`
	// Allow is the project's [[allow]] entry the command matched. Only such a
	// job can leave this machine.
	Allow string   `json:"allow,omitempty"`
	Pulls []string `json:"pulls,omitempty"` // extra paths to bring back
	// Env is the submitter's environment, for a job that runs on this
	// machine. It can hold secrets, so the API never shows it.
	Env      []string `json:"env,omitempty"`
	Priority int      `json:"priority"` // 0 means PriorityDefault
	Claims   []Claim  `json:"claims,omitempty"`
	// Runners that can run the job; empty means any.
	Runners []string `json:"runners,omitempty"`
	// RuledOut says why the other machines cannot, for people to read.
	RuledOut []string `json:"ruled_out,omitempty"`
	// Pin, when set, is the only runner that may take the job, even while
	// that runner is paused.
	Pin string `json:"pin,omitempty"`
	// Size is a class from project.Sizes, or empty. SizeFirm makes it count
	// more than earlier runs of the command.
	Size     string `json:"size,omitempty"`
	SizeFirm bool   `json:"size_firm,omitempty"`
	// Cores and RAMGB are what the job keeps busy; 0 means it does not say.
	Cores int `json:"cores,omitempty"`
	RAMGB int `json:"ram_gb,omitempty"`
	// Here runs the command exactly as given: on the dispatcher's machine, in
	// Dir, with the named claims only, even if a project lists it.
	Here bool `json:"here,omitempty"`
	// Split keeps the command's error output apart from its output.
	Split bool `json:"split,omitempty"`
	// Tied cancels the job when the command that submitted it is gone.
	Tied bool `json:"tied,omitempty"`
	// Rerun puts a lost job back in the queue, once.
	Rerun bool `json:"rerun,omitempty"`
}

// Job is one job as the dispatcher knows it.
type Job struct {
	ID    string `json:"id"`
	Seq   int64  `json:"seq"` // arrival order
	Spec  Spec   `json:"spec"`
	State State  `json:"state"`
	// Runner holds the job's locks, or held them when it ended.
	Runner string `json:"runner,omitempty"`
	// Attempt counts hand-overs. A report about an earlier one is stale.
	Attempt int `json:"attempt,omitempty"`
	// Plan is how the machines compared: for a job with a machine, when it got
	// it, that one first; for a waiting job, now, the best first. Expected is
	// how many minutes the job should take where it is.
	Plan            []Option  `json:"plan,omitempty"`
	Expected        float64   `json:"expected,omitempty"`
	CancelRequested bool      `json:"cancel_requested,omitempty"`
	Reruns          int       `json:"reruns,omitempty"`
	ExitCode        int       `json:"exit_code"`
	Reason          string    `json:"reason,omitempty"`
	Created         time.Time `json:"created"`
	Started         time.Time `json:"started,omitzero"`
	Ended           time.Time `json:"ended,omitzero"`
}

// before is the queue order: priority, then arrival.
func before(a, b *Job) int {
	return cmp.Or(cmp.Compare(a.Spec.Priority, b.Spec.Priority), cmp.Compare(a.Seq, b.Seq))
}

// mayUse reports whether the job is allowed on the runner at all.
func (j *Job) mayUse(runner string) bool {
	if j.Spec.Pin != "" {
		return j.Spec.Pin == runner
	}
	return len(j.Spec.Runners) == 0 || slices.Contains(j.Spec.Runners, runner)
}

// Runner is a machine that takes jobs.
type Runner struct {
	Name   string `json:"name"`
	Online bool   `json:"online"`
	Paused bool   `json:"paused"`
	Local  bool   `json:"local,omitempty"` // the machine the dispatcher is on
	// Note says why the runner is offline, if anyone knows.
	Note  string `json:"note,omitempty"`
	Specs *Specs `json:"specs,omitempty"` // nil until it has connected once
	Load  *Load  `json:"load,omitempty"`
}

// Specs is what a machine has. It is saved, so that a job can be matched to a
// machine that is switched off right now.
type Specs struct {
	Version       string              `json:"version,omitempty"`
	OS            string              `json:"os"`
	Arch          string              `json:"arch"`
	Cores         int                 `json:"cores"`
	RAMTotalMB    uint64              `json:"ram_total_mb"`
	GPUs          []string            `json:"gpus,omitempty"`
	Unity         map[string][]string `json:"unity,omitempty"` // version -> modules
	UnityLicensed bool                `json:"unity_licensed,omitempty"`
	Toolchains    []string            `json:"toolchains,omitempty"`
}

// Load is how busy a machine is. It is not saved.
type Load struct {
	At          time.Time `json:"at"`
	BusyPercent int       `json:"busy_percent"` // -1: unknown
	RAMFreeMB   uint64    `json:"ram_free_mb"`
	DiskFreeMB  uint64    `json:"disk_free_mb,omitempty"`
}

// Report is a runner's word on one job it was handed.
type Report struct {
	JobID    string `json:"job_id"`
	Attempt  int    `json:"attempt"`
	State    State  `json:"state"` // Assigned (still on its way), Running, or an ended state
	ExitCode int    `json:"exit_code"`
	Reason   string `json:"reason,omitempty"`
}

// Order tells a runner to do something with a job.
type Order struct {
	Job  Job
	Stop bool // false: start it
}

// Lock is one held or wanted resource on one runner.
type Lock struct {
	Runner   string   `json:"runner"`
	Resource string   `json:"resource"`
	Holders  []string `json:"holders"` // job ids; several only for a shared claim
	Waiters  []string `json:"waiters"` // in queue order
}

// Snapshot is the whole live state at one moment.
type Snapshot struct {
	Runners []Runner `json:"runners"`
	Jobs    []Job    `json:"jobs"` // held first, then the queue in order
	Locks   []Lock   `json:"locks"`
}

var (
	ErrNoJob    = errors.New("no such job")
	ErrNoRunner = errors.New("no such runner")
	ErrStarted  = errors.New("the job has already been handed to a runner")
	errSave     = errors.New("saving the queue")
)

// Dispatcher owns the queue and the locks. It is safe for concurrent use.
type Dispatcher struct {
	mu      sync.Mutex
	store   *store
	now     func() time.Time
	jobs    map[string]*Job // live jobs only; ended ones are in the store
	runners map[string]*Runner
	seq     int64
	past    history
	busy    map[string]float64  // CPU use in percent, smoothed
	plans   map[string][]Option // what the last look at the queue expects, per waiting job
	changed chan struct{}       // closed and replaced on every change
}

// Open loads the dispatcher's state from the database at path. Every runner
// starts offline, so jobs that were running keep their locks and nothing new
// starts until the runners connect.
func Open(path string) (*Dispatcher, error) {
	st, err := openStore(path)
	if err != nil {
		return nil, err
	}
	d := &Dispatcher{store: st, past: history{}, busy: map[string]float64{}, now: time.Now, changed: make(chan struct{})}
	if d.jobs, d.runners, d.seq, err = st.load(); err != nil {
		st.close()
		return nil, err
	}
	old, err := st.history(historyRead)
	if err != nil {
		st.close()
		return nil, err
	}
	for i := range slices.Backward(old) {
		d.past.add(&old[i])
	}
	return d, nil
}

// Close closes the database. Jobs and locks stay as they are.
func (d *Dispatcher) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.store.close()
}

// Changed returns a channel that is closed at the next change. Take it
// before reading the state, so that no change is missed in between.
func (d *Dispatcher) Changed() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.changed
}

// edit is a set of changes that is saved as a whole before it takes effect,
// so memory never runs ahead of the disk.
type edit struct {
	jobs    map[string]*Job
	runners map[string]*Runner
}

func (d *Dispatcher) begin() *edit {
	return &edit{jobs: map[string]*Job{}, runners: map[string]*Runner{}}
}

// job returns the edit's own copy of a live job, or nil.
func (e *edit) job(d *Dispatcher, id string) *Job {
	if j := e.jobs[id]; j != nil {
		return j
	}
	j := d.jobs[id]
	if j == nil {
		return nil
	}
	c := *j
	e.jobs[id] = &c
	return &c
}

func (e *edit) runner(d *Dispatcher, name string) *Runner {
	if r := e.runners[name]; r != nil {
		return r
	}
	r := d.runners[name]
	if r == nil {
		return nil
	}
	c := *r
	e.runners[name] = &c
	return &c
}

// commit places what can start after the edit, saves everything in one
// transaction, and only then applies it. An edit that changes nothing is
// dropped. Callers hold d.mu.
func (d *Dispatcher) commit(e *edit) error {
	d.place(e)
	maps.DeleteFunc(e.jobs, func(id string, j *Job) bool { return reflect.DeepEqual(j, d.jobs[id]) })
	maps.DeleteFunc(e.runners, func(n string, r *Runner) bool { return reflect.DeepEqual(r, d.runners[n]) })
	if len(e.jobs) == 0 && len(e.runners) == 0 {
		return nil
	}
	if err := d.store.save(e.jobs, e.runners); err != nil {
		return fmt.Errorf("%w: %w", errSave, err)
	}
	for id, j := range e.jobs {
		if j.State.Ended() {
			delete(d.jobs, id)
			d.past.add(j)
		} else {
			d.jobs[id] = j
		}
	}
	maps.Copy(d.runners, e.runners)
	d.signal()
	return nil
}

func (d *Dispatcher) signal() {
	close(d.changed)
	d.changed = make(chan struct{})
}

// view is the live state as it will be once e is applied.
func (d *Dispatcher) view(e *edit) (jobs []*Job, runners []*Runner) {
	all := maps.Clone(d.jobs)
	maps.Copy(all, e.jobs)
	for _, j := range all {
		if !j.State.Ended() {
			jobs = append(jobs, j)
		}
	}
	slices.SortFunc(jobs, before)
	rs := maps.Clone(d.runners)
	maps.Copy(rs, e.runners)
	for _, r := range rs {
		runners = append(runners, r)
	}
	slices.SortFunc(runners, func(a, b *Runner) int { return cmp.Compare(a.Name, b.Name) })
	return jobs, runners
}

// place walks the queue in order and assigns every job that can start.
//
// A job that cannot start holds its place on each runner it may use: later
// jobs that conflict with it do not pass it there. Otherwise a stream of
// small jobs could keep one that needs several locks waiting forever.
func (d *Dispatcher) place(e *edit) {
	jobs, runners := d.view(e)
	p := d.planner(runners)
	for _, j := range jobs {
		if j.State.Held() {
			p.holds(j)
		}
	}
	d.plans = map[string][]Option{}
	for _, w := range jobs {
		if w.State != Waiting {
			continue
		}
		options, start, waitFor := p.choose(w, runners)
		if !start {
			d.plans[w.ID] = options
			p.reserve(w, runners, options, waitFor)
			continue
		}
		j := e.job(d, w.ID)
		j.State, j.Runner = Assigned, options[0].Runner
		j.Plan, j.Expected = options, options[0].Minutes
		j.Attempt++
		p.holds(j)
	}
}

// Submit adds a job to the queue and returns it, perhaps already assigned.
func (d *Dispatcher) Submit(s Spec) (Job, error) {
	if len(s.Command) == 0 {
		return Job{}, errors.New("no command")
	}
	if s.Priority == 0 {
		s.Priority = PriorityDefault
	}
	if err := checkPriority(s.Priority); err != nil {
		return Job{}, err
	}
	if err := checkSize(s.Size); err != nil {
		return Job{}, err
	}
	if s.Cores < 0 || s.RAMGB < 0 {
		return Job{}, errors.New("cores and ram_gb cannot be negative")
	}
	claims, err := normalizeClaims(s.Claims)
	if err != nil {
		return Job{}, err
	}
	s.Claims = claims
	s.Command, s.Runners = slices.Clone(s.Command), slices.Clone(s.Runners)
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.Pin != "" && d.runners[s.Pin] == nil {
		return Job{}, fmt.Errorf("%w: %s", ErrNoRunner, s.Pin)
	}
	e := d.begin()
	j := &Job{ID: newID(d.now()), Seq: d.seq + 1, Spec: s, State: Waiting, Created: d.now().UTC()}
	e.jobs[j.ID] = j
	if err := d.commit(e); err != nil {
		return Job{}, err
	}
	d.seq++
	return *j, nil
}

// Cancel takes a waiting job out of the queue. A job a runner has keeps its
// locks until the runner says it stopped.
func (d *Dispatcher) Cancel(id string) error {
	return d.change(id, func(j *Job) error {
		if j.State == Waiting {
			d.end(j, Canceled, 0, "canceled while waiting")
		} else {
			j.CancelRequested = true
		}
		return nil
	})
}

// SetPriority moves a waiting job in the queue. On a job that has started it
// is accepted and changes nothing, since nothing is ever preempted.
func (d *Dispatcher) SetPriority(id string, level int) error {
	if err := checkPriority(level); err != nil {
		return err
	}
	return d.change(id, func(j *Job) error { j.Spec.Priority = level; return nil })
}

// Pin sends a waiting job to one runner only; an empty name gives the choice
// back to the dispatcher. A pin to a runner the job's requirements ruled out
// is refused.
func (d *Dispatcher) Pin(id, runner string) error {
	return d.change(id, func(j *Job) error {
		if j.State != Waiting {
			return ErrStarted
		}
		if runner != "" {
			if d.runners[runner] == nil {
				return fmt.Errorf("%w: %s", ErrNoRunner, runner)
			}
			if len(j.Spec.Runners) > 0 && !slices.Contains(j.Spec.Runners, runner) {
				return fmt.Errorf("%s cannot run this job", runner)
			}
		}
		j.Spec.Pin = runner
		return nil
	})
}

func (d *Dispatcher) change(id string, f func(*Job) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.begin()
	j := e.job(d, id)
	if j == nil {
		return fmt.Errorf("%w: %s", ErrNoJob, id)
	}
	if err := f(j); err != nil {
		return err
	}
	return d.commit(e)
}

// AddRunner makes a runner known, offline until it connects.
func (d *Dispatcher) AddRunner(name string, local bool) error {
	if name == "" {
		return errors.New("a runner needs a name")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.begin()
	r := e.runner(d, name)
	if r == nil {
		r = &Runner{Name: name}
		e.runners[name] = r
	}
	r.Local = local
	return d.commit(e)
}

// Pause stops new jobs from being placed on a runner, except pinned ones.
// Running jobs are not touched.
func (d *Dispatcher) Pause(name string, paused bool) error {
	return d.changeRunner(name, func(r *Runner) { r.Paused = paused })
}

// Disconnected records that a runner cannot be reached, and why. Its jobs may
// still be running, so they keep their locks.
func (d *Dispatcher) Disconnected(name, why string) error {
	return d.changeRunner(name, func(r *Runner) { r.Online, r.Note = false, why })
}

// Undelivered puts a job back in the queue after it certainly never reached
// its runner, which is marked offline.
func (d *Dispatcher) Undelivered(name, id string, attempt int, why string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.begin()
	r, j := e.runner(d, name), e.job(d, id)
	if r == nil {
		return fmt.Errorf("%w: %s", ErrNoRunner, name)
	}
	r.Online, r.Note = false, why
	if j != nil && j.State == Assigned && j.Runner == name && j.Attempt == attempt {
		if j.CancelRequested {
			d.end(j, Canceled, 0, "canceled before it started")
		} else {
			j.State, j.Runner, j.Plan, j.Expected = Waiting, "", nil, 0
		}
	}
	return d.commit(e)
}

// Machine records what a runner has and how busy it is.
func (d *Dispatcher) Machine(name string, s Specs, l Load) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	cur := d.runners[name]
	if cur == nil {
		return fmt.Errorf("%w: %s", ErrNoRunner, name)
	}
	d.observe(name, l)
	if cur.Specs != nil && reflect.DeepEqual(*cur.Specs, s) {
		c := *cur
		c.Load = &l
		d.runners[name] = &c
		d.signal()
		return d.commit(d.begin()) // time has passed: a job may start by now
	}
	e := d.begin()
	r := e.runner(d, name)
	r.Specs, r.Load = &s, &l
	return d.commit(e)
}

func (d *Dispatcher) changeRunner(name string, f func(*Runner)) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.begin()
	r := e.runner(d, name)
	if r == nil {
		return fmt.Errorf("%w: %s", ErrNoRunner, name)
	}
	f(r)
	return d.commit(e)
}

// Connected takes a runner's full account of the jobs it has, running or
// ended and not yet acknowledged, and brings the records in line with it:
//
//   - a job it reports is updated;
//   - a job it never got goes back to its place in the queue, if the runner
//     was offline; one assigned to a runner that is online is still to be sent;
//   - a job it had and no longer knows is lost.
//
// It returns the reported jobs the runner should stop, because the dispatcher
// no longer wants that attempt. The runner must have stopped them before it acts
// on any order, since their locks may already belong to other jobs.
func (d *Dispatcher) Connected(name string, has []Report) (stop []Report, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.begin()
	r := e.runner(d, name)
	if r == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoRunner, name)
	}
	wasOnline := r.Online
	r.Online, r.Note = true, ""
	known := map[string]bool{}
	for _, rep := range has {
		if d.apply(e, name, rep) {
			known[rep.JobID] = true
		} else if !rep.State.Ended() {
			stop = append(stop, rep)
		}
	}
	for id, j := range d.jobs {
		if !j.State.Held() || j.Runner != name || known[id] {
			continue
		}
		c := e.job(d, id)
		switch {
		case c.CancelRequested:
			d.end(c, Canceled, 0, "canceled")
		case c.State == Assigned:
			if !wasOnline {
				c.State, c.Runner = Waiting, ""
			}
		case c.Spec.Rerun && c.Reruns == 0:
			c.State, c.Runner, c.Started = Waiting, "", time.Time{}
			c.Reruns++
		default:
			d.end(c, Lost, 0, name+" no longer has the job")
		}
	}
	return stop, d.commit(e)
}

// Reported takes one report from a connected runner. A stale one, about an
// attempt the dispatcher has moved on from, is ignored and returns false.
func (d *Dispatcher) Reported(name string, rep Report) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.begin()
	if !d.apply(e, name, rep) {
		return false, nil
	}
	return true, d.commit(e)
}

func (d *Dispatcher) apply(e *edit, runner string, rep Report) bool {
	if rep.State == Waiting {
		return false
	}
	cur := d.jobs[rep.JobID]
	if cur == nil || !cur.State.Held() || cur.Runner != runner || cur.Attempt != rep.Attempt {
		return false
	}
	if rep.State == Assigned {
		return true
	}
	j := e.job(d, rep.JobID)
	if j.Started.IsZero() && (rep.State == Running || rep.State == Finished) {
		j.Started = d.now().UTC()
	}
	if rep.State == Running {
		j.State = Running
	} else {
		d.end(j, rep.State, rep.ExitCode, rep.Reason)
	}
	return true
}

func (d *Dispatcher) end(j *Job, s State, code int, reason string) {
	j.State, j.ExitCode, j.Reason, j.Ended = s, code, reason, d.now().UTC()
}

// Orders is what a connected runner still has to do: start the jobs assigned
// to it and stop the canceled ones. It repeats an order until the runner
// reports on it, so a runner must ignore a start it has already seen.
func (d *Dispatcher) Orders(name string) []Order {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := d.runners[name]
	if r == nil || !r.Online {
		return nil
	}
	var out []Order
	for _, j := range d.jobs {
		if j.State.Held() && j.Runner == name && (j.CancelRequested || j.State == Assigned) {
			out = append(out, Order{Job: *j, Stop: j.CancelRequested})
		}
	}
	slices.SortFunc(out, func(a, b Order) int { return before(&a.Job, &b.Job) })
	return out
}

// heldBy lists the jobs a runner has or is about to get.
func (d *Dispatcher) heldBy(name string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	ids := []string{}
	for id, j := range d.jobs {
		if j.State.Held() && j.Runner == name {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// Snapshot returns the live state: runners, jobs and locks.
func (d *Dispatcher) Snapshot() Snapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	jobs, runners := d.view(d.begin())
	slices.SortStableFunc(jobs, func(a, b *Job) int {
		rank := func(j *Job) int {
			if j.State.Held() {
				return 0
			}
			return 1
		}
		return cmp.Compare(rank(a), rank(b))
	})
	s := Snapshot{Runners: []Runner{}, Jobs: []Job{}, Locks: []Lock{}}
	for _, r := range runners {
		s.Runners = append(s.Runners, *r)
		s.Locks = append(s.Locks, locksOn(r.Name, jobs)...)
	}
	for _, j := range jobs {
		c := *j
		if c.State == Waiting {
			c.Plan = d.plans[c.ID]
		}
		s.Jobs = append(s.Jobs, c)
	}
	return s
}

// Job returns a job, live or ended.
func (d *Dispatcher) Job(id string) (Job, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if j := d.jobs[id]; j != nil {
		return *j, nil
	}
	return d.store.job(id)
}

// History returns the most recently ended jobs, newest first.
func (d *Dispatcher) History(limit int) ([]Job, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.store.history(limit)
}

// Change is one manual change, kept so that a surprising placement can be
// traced to whoever asked for it.
type Change struct {
	At     time.Time `json:"at"`
	From   string    `json:"from"` // FromCommand or FromDashboard
	Action string    `json:"action"`
	Target string    `json:"target"` // a job id or a runner
	Detail string    `json:"detail,omitempty"`
}

// Changes returns the latest manual changes, newest first.
func (d *Dispatcher) Changes(limit int) ([]Change, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.store.changes(limit)
}

func (d *Dispatcher) note(from, action, target, detail string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.store.note(Change{At: d.now().UTC(), From: from, Action: action, Target: target, Detail: detail})
}

func checkPriority(n int) error {
	if n < PriorityHighest || n > PriorityLowest {
		return fmt.Errorf("priority %d is not between %d and %d", n, PriorityHighest, PriorityLowest)
	}
	return nil
}

// newID has the shape of a workfarm job id: 20261207-153012-a1b2c3.
func newID(now time.Time) string {
	var b [3]byte
	rand.Read(b[:])
	return now.Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}
