package dispatch

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// pair is Aurora with its dispatcher and illumia, with a clock to turn.
func pair(t *testing.T) (*farm, *time.Time) {
	f := newFarm(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }
	f.ok(f.AddRunner("aurora", true))
	f.ok(f.AddRunner("illumia", false))
	f.connect("aurora")
	f.connect("illumia")
	f.load("aurora", 0)
	f.load("illumia", 0)
	return f, &now
}

func (f *farm) load(r string, busy int) {
	f.t.Helper()
	s := Specs{Cores: 32, RAMTotalMB: 64 << 10}
	if r == "illumia" {
		s = Specs{Cores: 12, RAMTotalMB: 16 << 10}
	}
	f.ok(f.Machine(r, s, Load{BusyPercent: busy, RAMFreeMB: s.RAMTotalMB * 3 / 4}))
}

// run takes a job through minutes of work on the machine it is pinned to.
func (f *farm) ran(now *time.Time, runner, command string, minutes float64, code int) {
	f.t.Helper()
	j, err := f.Submit(Spec{Command: []string{command}, Pin: runner})
	f.ok(err)
	f.report(j.ID, Running)
	*now = now.Add(time.Duration(minutes * float64(time.Minute)))
	_, err = f.Reported(runner, Report{JobID: j.ID, Attempt: 1, State: Finished, ExitCode: code})
	f.ok(err)
}

func (f *farm) plan(id string) string {
	for _, j := range f.Snapshot().Jobs {
		if j.ID == id {
			return Describe(j.Plan)
		}
	}
	return ""
}

func TestShortJobsMoveOverAndLongOnesWait(t *testing.T) {
	for _, c := range []struct {
		size string
		left float64 // minutes that aurora's gpu stays taken
		want string
	}{
		{"tiny", 1, "wait"}, {"tiny", 5, "illumia"}, {"small", 5, "wait"}, {"small", 20, "illumia"},
		{"large", 60, "wait"}, {"large", 180, "illumia"},
	} {
		f, now := pair(t)
		for range 3 {
			f.ran(now, "aurora", "x", c.left, 0)
		}
		first := f.submit(Spec{Pin: "aurora"}, "gpu")
		f.report(first, Running)
		next, err := f.Submit(Spec{Command: []string{"y"}, Size: c.size, Claims: []Claim{{Resource: "gpu"}}})
		f.ok(err)
		// Only here does a known ratio matter: the runs above are all aurora's,
		// so illumia is judged by its cores, at 12/32.
		if c.want == "wait" {
			f.want(next.ID, Waiting, "")
			f.report(first, Finished)
			f.want(next.ID, Assigned, "aurora")
		} else {
			f.want(next.ID, Assigned, c.want)
		}
	}
}

func TestOwnTimesReplaceTheSize(t *testing.T) {
	f, now := pair(t)
	expected := func(s Spec) float64 {
		s.Command = []string{"y"}
		j, err := f.Submit(s)
		f.ok(err)
		f.report(j.ID, Canceled)
		return j.Expected
	}
	large := Spec{Size: "large", Pin: "aurora"}
	if got := expected(large); got != 60 {
		t.Errorf("a first guess of %v min, want 60", got)
	}
	f.ran(now, "aurora", "y", 10, 0)
	f.ran(now, "aurora", "y", 0.1, 1) // failed early: says nothing
	f.ran(now, "aurora", "y", 12, 0)
	if got := expected(large); got != 60 {
		t.Errorf("%v min after two runs, want 60", got)
	}
	f.ran(now, "aurora", "y", 90, 0)
	if got := expected(large); got != 12 {
		t.Errorf("%v min after three runs, want the median, 12", got)
	}
	if got := expected(Spec{Size: "tiny", SizeFirm: true, Pin: "aurora"}); got != 1 {
		t.Errorf("%v min with --size tiny, want 1", got)
	}
	// Never run on illumia: judged by the cores, 12 of 32, plus the files.
	if got := expected(Spec{Pin: "illumia"}); got != 32.5 {
		t.Errorf("%v min on illumia, want 32.5", got)
	}
	for range 3 {
		f.ran(now, "illumia", "y", 24, 0)
	}
	if got := expected(Spec{Pin: "illumia"}); got != 24.5 {
		t.Errorf("%v min on illumia, want its own 24.5", got)
	}
	// Another command on illumia now goes by the measured ratio, one half.
	if j, _ := f.Submit(Spec{Command: []string{"z"}, Size: "small", Pin: "illumia"}); j.Expected != 10.5 {
		t.Errorf("%v min, want 10.5", j.Expected)
	}
	f.restart()
	f.ok(f.AddRunner("aurora", true))
	f.connect("aurora")
	f.connect("illumia")
	if got := expected(large); got != 12 {
		t.Errorf("%v min after a restart, want 12", got)
	}
}

func TestDeclaredCoresFit(t *testing.T) {
	f, _ := pair(t)
	big := func() string { return f.submit(Spec{Size: "large", Cores: 10, RAMGB: 4}) }
	a, b, c := big(), big(), big()
	f.want(a, Assigned, "aurora")
	f.want(b, Assigned, "aurora") // 20 of the 24 that jobs may have
	f.want(c, Waiting, "")        // an hour's wait beats 160 minutes on illumia
	small := f.submit(Spec{Size: "tiny", Cores: 4})
	f.want(small, Assigned, "aurora") // fits in the gap
	if p := f.plan(c); !strings.HasPrefix(p, "aurora, about 60 min (size large), from 60 min on; illumia") {
		t.Errorf("plan: %s", p)
	}
	f.report(a, Finished)
	f.want(c, Assigned, "aurora") // 24 with the tiny one

	// More than there is: it runs once it has the machine to itself.
	huge := f.submit(Spec{Cores: 100, Pin: "illumia"})
	f.want(huge, Assigned, "illumia")
}

func TestGapsAreNotTakenFromTheOneInFront(t *testing.T) {
	f, _ := pair(t)
	first := f.submit(Spec{Size: "medium", Cores: 14, Pin: "aurora"})
	wide := f.submit(Spec{Size: "medium", Cores: 20, Pin: "aurora"})
	f.want(first, Assigned, "aurora")
	f.want(wide, Waiting, "")
	long := f.submit(Spec{Size: "large", Cores: 8, Pin: "aurora"})
	short := f.submit(Spec{Size: "small", Cores: 8, Pin: "aurora"})
	f.want(long, Waiting, "")
	f.want(short, Assigned, "aurora")
}

func TestBusyMachine(t *testing.T) {
	f, now := pair(t)
	for range 30 {
		f.load("aurora", 99)
	}
	// Says nothing about cores: the slower machine is quicker now.
	f.want(f.submit(Spec{Size: "small"}), Assigned, "illumia")
	// One short peak changes nothing.
	g, _ := pair(t)
	g.load("aurora", 100)
	g.want(g.submit(Spec{Size: "small"}), Assigned, "aurora")

	only := f.submit(Spec{Cores: 8, Runners: []string{"aurora"}})
	f.want(only, Waiting, "")
	sent := f.submit(Spec{Cores: 8, Pin: "aurora"})
	f.want(sent, Assigned, "aurora")
	*now = now.Add(loadPatience)
	f.load("aurora", 99)
	f.want(only, Assigned, "aurora")
}

func TestManyJobsSpread(t *testing.T) {
	f, _ := pair(t)
	n := map[string]int{}
	for i := range 6 {
		j, err := f.Submit(Spec{Command: []string{fmt.Sprint(i)}, Size: "medium"})
		f.ok(err)
		n[j.Runner]++
	}
	if n["aurora"] < 3 || n["illumia"] < 1 {
		t.Errorf("spread: %v", n)
	}
}

func TestBadSize(t *testing.T) {
	f, _ := pair(t)
	if _, err := f.Submit(Spec{Command: []string{"x"}, Size: "enormous"}); err == nil || !strings.Contains(err.Error(), "very-large") {
		t.Errorf("err = %v", err)
	}
}
