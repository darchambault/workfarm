package dispatch

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/darchambault/workfarm/internal/project"
)

// How a machine is chosen: the one expected to finish the job first,
//
//	finish = wait for a place + sending the files + work / machine speed
//
// counted in minutes from now. The work comes from earlier runs of the same
// command, else from the job's size class.

// sizeMinutes is the first guess for a size class, on the dispatcher's machine.
var sizeMinutes = map[string]float64{"tiny": 1, "small": 5, "medium": 20, "large": 60, "very-large": 180}

const (
	enoughRuns  = 3    // successful runs before a command's own times count
	keptRuns    = 9    // per command and machine
	historyRead = 3000 // ended jobs looked at when the dispatcher starts
	sendMinutes = 0.5
	// A job that says nothing about its cores is taken to keep this many busy.
	// It never waits for them, but it counts as slower where they are missing.
	usualCores = 8
	// After this long, a job no longer waits for a machine that is busy with
	// work the dispatcher does not know.
	loadPatience = 30 * time.Minute
)

// Option is what the dispatcher expects of a job on one machine.
type Option struct {
	Runner  string  `json:"runner"`
	StartIn float64 `json:"start_in"`        // minutes until it can start there
	Minutes float64 `json:"minutes"`         // how long it then takes, files included
	Basis   string  `json:"basis"`           // where the time comes from
	Rough   bool    `json:"rough,omitempty"` // neither a size nor an earlier run to go by
	Note    string  `json:"note,omitempty"`  // what it waits for, when no lock

	ready bool
}

// Finish is when the job would be done there, in minutes from now.
func (o Option) Finish() float64 { return o.StartIn + o.Minutes }

// history has the minutes that successful runs took, by command and machine,
// the latest last.
type history map[string]map[string][]float64

func historyKey(j *Job) string {
	return j.Spec.Project + "\x00" + strings.Join(j.Spec.Command, "\x00")
}

func (h history) add(j *Job) {
	if j.State != Finished || j.ExitCode != 0 || j.Started.IsZero() {
		return
	}
	k := historyKey(j)
	if h[k] == nil {
		h[k] = map[string][]float64{}
	}
	runs := append(h[k][j.Runner], j.Ended.Sub(j.Started).Minutes())
	h[k][j.Runner] = runs[max(0, len(runs)-keptRuns):]
}

func median(v []float64) float64 {
	s := slices.Sorted(slices.Values(v))
	if n := len(s); n%2 == 0 {
		return (s[n/2-1] + s[n/2]) / 2
	}
	return s[len(s)/2]
}

// slot is a job's place on a machine: running, or waiting with a claim to it.
type slot struct {
	job        *Job
	cores      int // declared, or the usual number
	declared   bool
	ramMB      uint64
	start, end float64
}

// planner weighs the machines during one walk through the queue.
type planner struct {
	d       *Dispatcher
	now     time.Time
	runners map[string]*Runner
	local   *Runner
	slots   map[string][]slot
}

func (d *Dispatcher) planner(runners []*Runner) *planner {
	p := &planner{d: d, now: d.now(), runners: map[string]*Runner{}, slots: map[string][]slot{}}
	for _, r := range runners {
		if p.runners[r.Name] = r; r.Local {
			p.local = r
		}
	}
	return p
}

// capacity is what jobs may use of a machine. A quarter of the dispatcher's
// own machine is left to the person who works there.
func capacity(r *Runner) (cores int, ramMB uint64) {
	if r.Specs == nil {
		return 0, 0
	}
	cores, ramMB = r.Specs.Cores, r.Specs.RAMTotalMB
	if r.Local {
		cores, ramMB = cores-cores/4, ramMB-ramMB/4
	}
	return cores, ramMB
}

// speed is relative to the dispatcher's machine: measured where the same
// commands ran on both, else judged by the cores.
func (p *planner) speed(r *Runner) float64 {
	if r.Local || p.local == nil {
		return 1
	}
	var ratios []float64
	for _, by := range p.d.past {
		if here, there := by[p.local.Name], by[r.Name]; len(here) > 0 && len(there) > 0 {
			ratios = append(ratios, median(here)/max(median(there), 0.01))
		}
	}
	v := 1.0
	if len(ratios) > 0 {
		v = median(ratios)
	} else if r.Specs != nil && p.local.Specs != nil && r.Specs.Cores > 0 && p.local.Specs.Cores > 0 {
		v = float64(r.Specs.Cores) / float64(p.local.Specs.Cores)
	}
	return min(max(v, 0.05), 4)
}

// work is how long the job takes on r when it has the cores it needs.
func (p *planner) work(j *Job, r *Runner) (minutes float64, basis string, rough bool) {
	guess, sized := sizeMinutes[j.Spec.Size]
	if !sized {
		guess = sizeMinutes["medium"]
	}
	if !j.Spec.SizeFirm {
		runs := p.d.past[historyKey(j)]
		if v := runs[r.Name]; len(v) >= enoughRuns {
			return median(v), fmt.Sprintf("%d earlier runs", len(v)), false
		}
		best := ""
		for name, v := range runs {
			if p.runners[name] != nil && len(v) >= enoughRuns && (best == "" || len(v) > len(runs[best]) || len(v) == len(runs[best]) && name < best) {
				best = name
			}
		}
		if best != "" {
			return median(runs[best]) * p.speed(p.runners[best]) / p.speed(r), "earlier runs on " + best, false
		}
	}
	if sized {
		return guess / p.speed(r), "size " + j.Spec.Size, false
	}
	return guess / p.speed(r), "no size given", true
}

func (p *planner) slot(j *Job, r *Runner) slot {
	s := slot{job: j, cores: j.Spec.Cores, declared: j.Spec.Cores > 0, ramMB: uint64(j.Spec.RAMGB) << 10}
	if !s.declared {
		s.cores = usualCores
	}
	if total, _ := capacity(r); total > 0 {
		s.cores = min(s.cores, total)
	}
	return s
}

// holds records a job that a runner has.
func (p *planner) holds(j *Job) {
	r := p.runners[j.Runner]
	if r == nil {
		return
	}
	expected := j.Expected
	if expected == 0 {
		expected, _, _ = p.work(j, r)
	}
	ran := 0.0
	if !j.Started.IsZero() {
		ran = p.now.Sub(j.Started).Minutes()
	}
	s := p.slot(j, r)
	// The longer a job is over its time, the longer it is expected to go on.
	s.end = max(expected-ran, ran/4, 0.1)
	p.slots[r.Name] = append(p.slots[r.Name], s)
}

// weigh says when the job could start on r, and how long it would take.
func (p *planner) weigh(j *Job, r *Runner) Option {
	o := Option{Runner: r.Name}
	o.Minutes, o.Basis, o.Rough = p.work(j, r)
	slots, me := p.slots[r.Name], p.slot(j, r)
	cores, ram := capacity(r)
	blocked := false
	for _, s := range slots {
		if conflict(j.Spec.Claims, s.job.Spec.Claims) {
			blocked = true
			o.StartIn = max(o.StartIn, s.end)
		}
	}
	// used is what declared needs take at one moment.
	used := func(at float64, all bool) (c int, m uint64) {
		for _, s := range slots {
			if s.start <= at && at < s.end {
				if s.declared || all {
					c += s.cores
				}
				m += s.ramMB
			}
		}
		return c, m
	}
	me.ramMB = min(me.ramMB, ram)
	fits := func(at float64) bool {
		points := []float64{at}
		for _, s := range slots {
			if s.start > at && s.start < at+o.Minutes {
				points = append(points, s.start)
			}
		}
		for _, t := range points {
			c, m := used(t, false)
			if me.declared && cores > 0 && c+me.cores > cores || me.ramMB > 0 && m+me.ramMB > ram {
				return false
			}
		}
		return true
	}
	if me.declared || me.ramMB > 0 {
		times := []float64{o.StartIn}
		for _, s := range slots {
			if s.end > o.StartIn {
				times = append(times, s.end)
			}
		}
		slices.Sort(times)
		for _, t := range times {
			if o.StartIn = t; fits(t) {
				break
			}
		}
		if o.StartIn > 0 && !blocked {
			o.Note = "free cores or memory"
		}
	}
	real, known := p.d.busy[r.Name]
	real *= float64(cores) / 100
	if r.Specs != nil {
		real *= float64(r.Specs.Cores) / float64(max(cores, 1))
	}
	// What the machine really has in use counts too, unless a person sent the
	// job there.
	if o.StartIn == 0 && !blocked && j.Spec.Pin == "" && p.now.Sub(j.Created) < loadPatience && r.Load != nil {
		if me.declared && known && real+float64(me.cores) > float64(cores) || me.ramMB > r.Load.RAMFreeMB {
			o.StartIn, o.Note = 5, "the machine to be less busy"
		}
	}
	if !me.declared {
		share := 1.0
		if cores == 0 {
			share = 1 / float64(1+len(slots))
		} else {
			c, _ := used(o.StartIn, true)
			taken := float64(c)
			if o.StartIn == 0 && known {
				taken = max(taken, real)
			}
			share = min(max((float64(cores)-taken)/float64(me.cores), 0.1), 1)
		}
		o.Minutes /= share
	}
	if !r.Local {
		o.Minutes += sendMinutes
	}
	o.ready = !blocked && o.StartIn == 0
	o.StartIn, o.Minutes = round(o.StartIn), round(o.Minutes)
	return o
}

func round(v float64) float64 { return math.Round(v*100) / 100 }

// choose returns the options, best first, and whether to start on the first.
// If not, the job waits: for whichever machine is free first, or, when
// waitFor is set, for that machine although another is free now.
func (p *planner) choose(j *Job, runners []*Runner) (options []Option, start bool, waitFor string) {
	for _, r := range runners {
		if r.Online && j.mayUse(r.Name) && (!r.Paused || j.Spec.Pin == r.Name) {
			options = append(options, p.weigh(j, r))
		}
	}
	slices.SortStableFunc(options, func(a, b Option) int {
		return cmp.Or(cmp.Compare(a.Finish(), b.Finish()), cmp.Compare(len(p.slots[a.Runner]), len(p.slots[b.Runner])))
	})
	i := slices.IndexFunc(options, func(o Option) bool { return o.ready })
	if i < 0 {
		return options, false, ""
	}
	// Waiting must be clearly better, by a figure that is more than a guess.
	if best, free := options[0], options[i]; i > 0 && !best.Rough && !free.Rough && best.Finish()*1.1+0.5 < free.Finish() {
		return options, false, best.Runner
	}
	if i > 0 {
		o := options[i]
		options = slices.Insert(slices.Delete(options, i, i+1), 0, o)
	}
	return options, true, ""
}

// reserve gives a waiting job its place: no later job that conflicts with it
// may pass it, and none may take what it needs on the machine it waits for.
func (p *planner) reserve(j *Job, runners []*Runner, options []Option, waitFor string) {
	for _, r := range runners {
		if !j.mayUse(r.Name) || r.Paused && j.Spec.Pin != r.Name || waitFor != "" && r.Name != waitFor {
			continue
		}
		s := slot{job: j, start: math.Inf(1), end: math.Inf(1)}
		for i, o := range options {
			if o.Runner != r.Name {
				continue
			}
			if s.start, s.end = o.StartIn, o.Finish(); i == 0 {
				full := p.slot(j, r)
				s.cores, s.declared, s.ramMB = full.cores, full.declared, full.ramMB
			}
		}
		p.slots[r.Name] = append(p.slots[r.Name], s)
	}
}

// Describe puts the choice in words, for example
// "aurora, about 5 min (size small); illumia would take 13 min".
func Describe(options []Option) string {
	var out []string
	for i, o := range options {
		s := o.Runner + ", about " + spell(o.Minutes) + " (" + o.Basis + ")"
		if i > 0 {
			s = o.Runner + " would take " + spell(o.Minutes)
		}
		if o.StartIn > 0 {
			s += ", from " + spell(o.StartIn) + " on"
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func spell(minutes float64) string {
	switch {
	case minutes < 1:
		return "1 min"
	case minutes < 90:
		return fmt.Sprintf("%.0f min", minutes)
	}
	return fmt.Sprintf("%.1f h", minutes/60)
}

// observe smooths a machine's CPU use, so that a short peak decides nothing.
func (d *Dispatcher) observe(name string, l Load) {
	if l.BusyPercent < 0 {
		delete(d.busy, name)
		return
	}
	v := float64(l.BusyPercent)
	if old, ok := d.busy[name]; ok {
		v = 0.7*old + 0.3*v
	}
	d.busy[name] = v
}

// checkSize refuses an unknown size class.
func checkSize(s string) error {
	if s != "" && !slices.Contains(project.Sizes, s) {
		return fmt.Errorf("unknown size %q (known: %s)", s, strings.Join(project.Sizes, ", "))
	}
	return nil
}
