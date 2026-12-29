package dispatch

import (
	"errors"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"
)

type farm struct {
	*Dispatcher
	t    *testing.T
	path string
}

func newFarm(t *testing.T, runners ...string) *farm {
	t.Helper()
	f := &farm{t: t, path: filepath.Join(t.TempDir(), "with space", "queue.db")}
	f.open()
	for _, r := range runners {
		f.ok(f.AddRunner(r, false))
		f.connect(r)
	}
	return f
}

func (f *farm) open() {
	f.t.Helper()
	d, err := Open(f.path, nil)
	f.ok(err)
	f.Dispatcher = d
	f.t.Cleanup(func() { d.Close() })
}

func (f *farm) restart() { f.t.Helper(); f.ok(f.Close()); f.open() }

func (f *farm) ok(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *farm) connect(r string, has ...Report) []Report {
	f.t.Helper()
	stop, err := f.Connected(r, has)
	f.ok(err)
	return stop
}

func (f *farm) submit(s Spec, resources ...string) string {
	f.t.Helper()
	s.Command = []string{"x"}
	for _, r := range resources {
		s.Claims = append(s.Claims, Claim{Resource: r})
	}
	j, err := f.Submit(s)
	f.ok(err)
	return j.ID
}

func (f *farm) report(id string, s State) {
	f.t.Helper()
	j, err := f.Job(id)
	f.ok(err)
	took, err := f.Reported(j.Runner, Report{JobID: id, Attempt: j.Attempt, State: s})
	f.ok(err)
	if !took {
		f.t.Fatalf("report %s on %s was ignored", s, id)
	}
}

func (f *farm) want(id string, s State, runner string) {
	f.t.Helper()
	j, err := f.Job(id)
	f.ok(err)
	if j.State != s || j.Runner != runner {
		f.t.Fatalf("job is %s on %q, want %s on %q", j.State, j.Runner, s, runner)
	}
}

func TestSecondMachineTakesWhatTheFirstCannot(t *testing.T) {
	f := newFarm(t, "aurora", "illumia")
	a, b, c := f.submit(Spec{}, "gpu"), f.submit(Spec{}, "gpu"), f.submit(Spec{}, "gpu")
	f.want(a, Assigned, "aurora")
	f.want(b, Assigned, "illumia")
	f.want(c, Waiting, "")
	f.report(b, Finished)
	f.want(c, Assigned, "illumia") // decided only when a machine freed up
}

func TestPriorityThenArrival(t *testing.T) {
	f := newFarm(t, "aurora")
	a := f.submit(Spec{}, "gpu")
	b, c, d := f.submit(Spec{}, "gpu"), f.submit(Spec{}, "gpu"), f.submit(Spec{Priority: 1}, "gpu")
	f.report(a, Finished)
	f.want(d, Assigned, "aurora")
	f.ok(f.SetPriority(c, 2))
	f.report(d, Finished)
	f.want(c, Assigned, "aurora")
	f.want(b, Waiting, "")
}

func TestWaiterKeepsItsPlaceOnAnIdleLock(t *testing.T) {
	f := newFarm(t, "aurora")
	a := f.submit(Spec{}, "p")
	both := f.submit(Spec{}, "p", "gpu")
	gpu := f.submit(Spec{}, "gpu")
	other := f.submit(Spec{}, "q")
	f.want(gpu, Waiting, "") // does not pass the job that needs both
	f.want(other, Assigned, "aurora")
	f.report(a, Finished)
	f.want(both, Assigned, "aurora")
}

func TestTagsAndBlockAll(t *testing.T) {
	f := newFarm(t, "aurora", "illumia")
	tag := func(shared bool) Spec {
		return Spec{Pin: "aurora", Claims: []Claim{{Resource: "tag:p", Shared: shared}}}
	}
	a, b := f.submit(tag(true), "w1"), f.submit(tag(true), "w2")
	f.want(a, Assigned, "aurora")
	f.want(b, Assigned, "aurora")
	bench := f.submit(tag(false), "w3")
	late := f.submit(tag(true), "w4")
	f.want(bench, Waiting, "")
	f.want(late, Waiting, "")
	f.report(a, Finished)
	f.report(b, Finished)
	f.want(bench, Assigned, "aurora")
	all := f.submit(Spec{Pin: "aurora"}, Everything)
	f.want(all, Waiting, "")
	f.want(f.submit(Spec{}, "z"), Assigned, "illumia") // held back on aurora only
}

func TestPinAndPause(t *testing.T) {
	f := newFarm(t, "aurora", "illumia")
	f.ok(f.Pause("aurora", true))
	f.want(f.submit(Spec{}), Assigned, "illumia")
	f.want(f.submit(Spec{Pin: "aurora"}), Assigned, "aurora")
	f.ok(f.Pause("aurora", false))
	hold := f.submit(Spec{Pin: "illumia"}, "gpu")
	w := f.submit(Spec{Pin: "illumia"}, "gpu")
	f.want(w, Waiting, "")
	f.ok(f.Pin(w, "aurora"))
	f.want(w, Assigned, "aurora")
	if err := f.Pin(hold, "aurora"); !errors.Is(err, ErrStarted) {
		t.Fatalf("moving a started job: %v", err)
	}
	if _, err := f.Submit(Spec{Command: []string{"x"}, Pin: "nowhere"}); !errors.Is(err, ErrNoRunner) {
		t.Fatalf("pin to an unknown runner: %v", err)
	}
}

func TestRestartKeepsLocksAndQueue(t *testing.T) {
	f := newFarm(t, "aurora")
	run := f.submit(Spec{}, "gpu")
	f.report(run, Running)
	w1, w2 := f.submit(Spec{}, "gpu"), f.submit(Spec{Priority: 2}, "gpu")
	f.restart()
	free := f.submit(Spec{})
	f.want(run, Running, "aurora")
	f.want(free, Waiting, "") // nothing starts before the runner has spoken
	if o := f.Orders("aurora"); len(o) != 0 {
		t.Fatalf("orders to an offline runner: %v", o)
	}
	f.connect("aurora", Report{JobID: run, Attempt: 1, State: Running})
	f.want(free, Assigned, "aurora")
	f.want(w2, Waiting, "")
	f.report(run, Finished)
	f.want(w2, Assigned, "aurora")
	f.want(w1, Waiting, "")
}

func TestEndedWhileTheDispatcherWasDown(t *testing.T) {
	f := newFarm(t, "aurora")
	run := f.submit(Spec{}, "gpu")
	f.report(run, Running)
	next := f.submit(Spec{}, "gpu")
	f.restart()
	f.connect("aurora", Report{JobID: run, Attempt: 1, State: Finished, ExitCode: 3})
	j, err := f.Job(run)
	f.ok(err)
	if j.State != Finished || j.ExitCode != 3 {
		t.Fatalf("got %s, exit %d", j.State, j.ExitCode)
	}
	f.want(next, Assigned, "aurora")
}

func TestSilenceNeverReleasesALock(t *testing.T) {
	f := newFarm(t, "aurora", "illumia")
	run := f.submit(Spec{Pin: "illumia"}, "gpu")
	f.report(run, Running)
	f.ok(f.Disconnected("illumia", ""))
	pinned := f.submit(Spec{Pin: "illumia"}, "gpu")
	f.want(f.submit(Spec{}, "gpu"), Assigned, "aurora")
	f.want(run, Running, "illumia")
	f.want(pinned, Waiting, "")
	f.connect("illumia") // it restarted and no longer has the job
	f.want(run, Lost, "illumia")
	f.want(pinned, Assigned, "illumia")
}

func TestLostJobRerunsOnceAndStaleReportsAreIgnored(t *testing.T) {
	f := newFarm(t, "aurora")
	id := f.submit(Spec{Rerun: true}, "gpu")
	f.report(id, Running)
	f.connect("aurora")
	f.want(id, Assigned, "aurora")
	if took, err := f.Reported("aurora", Report{JobID: id, Attempt: 1, State: Finished}); err != nil || took {
		t.Fatalf("a report on the first attempt counted: %v, %v", took, err)
	}
	stop := f.connect("aurora", Report{JobID: id, Attempt: 1, State: Running})
	if len(stop) != 1 {
		t.Fatalf("the first attempt should be stopped: %v", stop)
	}
	f.report(id, Running)
	f.connect("aurora")
	f.want(id, Lost, "aurora")
}

func TestUndeliveredJobReturnsToItsPlace(t *testing.T) {
	f := newFarm(t, "aurora", "illumia")
	f.ok(f.Pause("aurora", true))
	id := f.submit(Spec{}, "gpu")
	f.want(id, Assigned, "illumia")
	f.ok(f.Disconnected("illumia", ""))
	f.ok(f.Pause("aurora", false))
	f.want(id, Assigned, "illumia") // it may have arrived, so it stays put
	f.connect("illumia")
	j, _ := f.Job(id)
	if j.State != Assigned || j.Attempt != 2 {
		t.Fatalf("got %s, attempt %d", j.State, j.Attempt)
	}
}

func TestCancel(t *testing.T) {
	f := newFarm(t, "aurora")
	run, w := f.submit(Spec{}, "gpu"), f.submit(Spec{}, "gpu")
	f.report(run, Running)
	f.ok(f.Cancel(w))
	f.want(w, Canceled, "")
	next := f.submit(Spec{}, "gpu")
	f.ok(f.Cancel(run))
	f.want(next, Waiting, "") // the lock stays until the runner confirms
	if o := f.Orders("aurora"); len(o) != 1 || !o[0].Stop || o[0].Job.ID != run {
		t.Fatalf("orders: %+v", o)
	}
	f.report(run, Canceled)
	f.want(next, Assigned, "aurora")
	h, err := f.History(10)
	f.ok(err)
	if len(h) != 2 {
		t.Fatalf("history has %d jobs, want 2", len(h))
	}
}

func TestSnapshotLocks(t *testing.T) {
	f := newFarm(t, "aurora")
	a, b := f.submit(Spec{}, "GPU", `folder:D:\Projects\airport`), f.submit(Spec{}, "gpu")
	s := f.Snapshot()
	i := slices.IndexFunc(s.Locks, func(l Lock) bool { return l.Resource == "gpu" })
	if i < 0 || !slices.Equal(s.Locks[i].Holders, []string{a}) || !slices.Equal(s.Locks[i].Waiters, []string{b}) {
		t.Fatalf("locks: %+v", s.Locks)
	}
}

func TestBadClaims(t *testing.T) {
	f := newFarm(t)
	for _, cs := range [][]Claim{{{Resource: "a b"}}, {{Resource: "gpu", Shared: true}}, {{Resource: "gpu"}, {Resource: "GPU"}}, {{Resource: "folder:"}}} {
		if _, err := f.Submit(Spec{Command: []string{"x"}, Claims: cs}); err == nil {
			t.Errorf("%v was accepted", cs)
		}
	}
}

// TestNoOverlapUnderRandomFailures drives random submissions, reports,
// disconnections and restarts, and checks after each step that no two jobs
// that conflict hold locks on one runner.
func TestNoOverlapUnderRandomFailures(t *testing.T) {
	f := newFarm(t, "aurora", "illumia")
	rng := rand.New(rand.NewSource(1))
	names := []string{"aurora", "illumia"}
	has := map[string]map[string]Report{"aurora": {}, "illumia": {}} // what each runner really has
	online := map[string]bool{"aurora": true, "illumia": true}
	deliver := func(r string) {
		for _, o := range f.Orders(r) {
			if _, seen := has[r][o.Job.ID]; !seen {
				rep := Report{JobID: o.Job.ID, Attempt: o.Job.Attempt, State: Running}
				has[r][o.Job.ID] = rep
				f.Reported(r, rep)
			}
		}
	}
	reconnect := func(r string) {
		var reps []Report
		for _, rep := range has[r] {
			reps = append(reps, rep)
		}
		for _, s := range f.connect(r, reps...) {
			delete(has[r], s.JobID)
		}
		online[r] = true
	}
	for step := range 600 {
		r := names[rng.Intn(2)]
		switch rng.Intn(8) {
		case 0, 1, 2:
			pool := []string{"gpu", "p1", "p2", "p3"}
			rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
			res := pool[:1+rng.Intn(2)]
			if rng.Intn(12) == 0 {
				res = []string{Everything}
			}
			f.submit(Spec{Priority: 1 + rng.Intn(5), Rerun: rng.Intn(2) == 0}, res...)
		case 3, 4:
			if online[r] {
				deliver(r)
				for id, rep := range has[r] {
					rep.State = Finished
					f.Reported(r, rep)
					delete(has[r], id)
					break
				}
			}
		case 5:
			f.ok(f.Disconnected(r, ""))
			online[r] = false
		case 6:
			if rng.Intn(4) == 0 {
				clear(has[r]) // the machine restarted
			}
			reconnect(r)
		case 7:
			f.restart()
			online["aurora"], online["illumia"] = false, false
		}
		s := f.Snapshot()
		for i, a := range s.Jobs {
			for _, b := range s.Jobs[i+1:] {
				if a.State.Held() && b.State.Held() && a.Runner == b.Runner && conflict(a.Spec.Claims, b.Spec.Claims) {
					t.Fatalf("step %d: two conflicting jobs hold locks on %s", step, a.Runner)
				}
			}
		}
	}
	reconnect("aurora")
	reconnect("illumia")
	for range 2000 {
		left := 0
		for _, r := range names {
			deliver(r)
			for id, rep := range has[r] {
				rep.State = Finished
				f.Reported(r, rep)
				delete(has[r], id)
			}
		}
		left = len(f.Snapshot().Jobs)
		if left == 0 {
			return
		}
	}
	t.Fatalf("%d jobs never ran", len(f.Snapshot().Jobs))
}
