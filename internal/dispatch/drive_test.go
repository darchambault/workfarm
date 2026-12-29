package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fake is a runner in memory. Its jobs run until the test ends them.
type fake struct {
	mu       sync.Mutex
	jobs     map[string]Report
	starts   []string
	down     bool
	startErr func(Job) error
	slow     chan struct{} // if set, Start waits for it
}

func (m *fake) Check(_ context.Context, held []string) (Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return Account{}, errors.New("no answer")
	}
	var a Account
	for _, r := range m.jobs {
		a.Jobs = append(a.Jobs, r)
	}
	return a, nil
}

func (m *fake) Start(ctx context.Context, j Job) error {
	if m.slow != nil {
		select {
		case <-m.slow:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startErr != nil {
		if err := m.startErr(j); err != nil {
			return err
		}
	}
	m.starts = append(m.starts, j.ID)
	m.jobs[j.ID] = Report{JobID: j.ID, Attempt: j.Attempt, State: Running}
	return nil
}

func (m *fake) Stop(_ context.Context, id string) error { m.end(id, Canceled); return nil }

func (m *fake) end(id string, s State) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.jobs[id]
	r.State = s
	m.jobs[id] = r
}

func (m *fake) set(f func()) { m.mu.Lock(); f(); m.mu.Unlock() }

func driven(t *testing.T, names ...string) (*Dispatcher, map[string]*fake) {
	d, err := Open(filepath.Join(t.TempDir(), "q.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	ms := map[string]*fake{}
	for _, n := range names {
		if err := d.AddRunner(n, false); err != nil {
			t.Fatal(err)
		}
		m := &fake{jobs: map[string]Report{}}
		ms[n] = m
		wg.Go(func() { Drive(ctx, d, n, m, Pace{5 * time.Millisecond, 10 * time.Millisecond}, t.Logf) })
	}
	t.Cleanup(func() { cancel(); wg.Wait(); d.Close() })
	return d, ms
}

func await(t *testing.T, d *Dispatcher, id string, want State) Job {
	t.Helper()
	var j Job
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if j, _ = d.Job(id); j.State == want {
			return j
		}
	}
	t.Fatalf("job is %s (%s), want %s", j.State, j.Reason, want)
	return j
}

func put(t *testing.T, d *Dispatcher, s Spec) string {
	t.Helper()
	s.Command = []string{"x"}
	j, err := d.Submit(s)
	if err != nil {
		t.Fatal(err)
	}
	return j.ID
}

func TestDriveRunsJobsInTurn(t *testing.T) {
	d, ms := driven(t, "a")
	gpu := []Claim{{Resource: "gpu"}}
	one, two := put(t, d, Spec{Claims: gpu}), put(t, d, Spec{Claims: gpu})
	await(t, d, one, Running)
	if j, _ := d.Job(two); j.State != Waiting {
		t.Fatalf("the second job is %s while the first holds the gpu", j.State)
	}
	ms["a"].end(one, Finished)
	await(t, d, one, Finished)
	await(t, d, two, Running)
	if err := d.Cancel(two); err != nil {
		t.Fatal(err)
	}
	await(t, d, two, Canceled)
	if n := len(ms["a"].starts); n != 2 {
		t.Fatalf("%d starts, want 2", n)
	}
}

func TestDriveSilenceKeepsLocks(t *testing.T) {
	d, ms := driven(t, "a")
	id := put(t, d, Spec{Claims: []Claim{{Resource: "gpu"}}})
	await(t, d, id, Running)
	ms["a"].set(func() { ms["a"].down = true })
	next := put(t, d, Spec{Claims: []Claim{{Resource: "gpu"}}})
	time.Sleep(50 * time.Millisecond)
	await(t, d, id, Running)
	await(t, d, next, Waiting)
	ms["a"].set(func() { ms["a"].down = false })
	ms["a"].end(id, Finished)
	await(t, d, next, Running)
}

func TestDriveStartFailures(t *testing.T) {
	d, ms := driven(t, "a", "b")
	ms["a"].set(func() {
		ms["a"].startErr = func(j Job) error {
			if j.Spec.Label == "bad" {
				return Refused{errors.New("not allowed")}
			}
			return NotSent{errors.New("cable")}
		}
	})
	if j := await(t, d, put(t, d, Spec{Label: "bad", Pin: "a"}), Failed); j.Reason != "not allowed" {
		t.Fatalf("reason %q", j.Reason)
	}
	// A job that never got out goes to the other machine, sooner or later.
	if j := await(t, d, put(t, d, Spec{}), Running); j.Runner != "b" {
		t.Fatalf("ran on %s", j.Runner)
	}
}

func TestDriveUncertainStartIsRepeated(t *testing.T) {
	d, ms := driven(t, "a")
	n := 0
	ms["a"].set(func() {
		ms["a"].startErr = func(Job) error {
			if n++; n < 3 {
				return errors.New("timeout")
			}
			return nil
		}
	})
	if j := await(t, d, put(t, d, Spec{}), Running); j.Attempt != 1 {
		t.Fatalf("attempt %d, want 1", j.Attempt)
	}
}

// A long hand-over keeps its job assigned, and can be canceled.
func TestDriveSlowStart(t *testing.T) {
	d, ms := driven(t, "a")
	ms["a"].slow = make(chan struct{})
	id := put(t, d, Spec{})
	time.Sleep(50 * time.Millisecond)
	if j := await(t, d, id, Assigned); j.Attempt != 1 {
		t.Fatalf("attempt %d, want 1", j.Attempt)
	}
	d.Cancel(id)
	await(t, d, id, Canceled)
	if len(ms["a"].starts) != 0 {
		t.Fatal("it started")
	}
}
