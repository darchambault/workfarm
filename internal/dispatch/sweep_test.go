package dispatch

import (
	"testing"
	"time"
)

// A tied job ends with the command that waits for it, and only then.
func TestAPISweep(t *testing.T) {
	f := newFarm(t, "aurora")
	a, c := serve(t, f)
	now := time.Now()
	a.now = func() time.Time { return now }
	const patience = time.Minute
	submit := func(tied bool) string {
		j, err := f.Submit(Spec{Command: []string{"x"}, Tied: tied, Claims: []Claim{{Resource: "gpu"}}})
		f.ok(err)
		return j.ID
	}
	free, heard, silent := submit(false), submit(true), submit(true)
	canceled := func(id string) bool {
		j, err := f.Job(id)
		f.ok(err)
		return j.State == Canceled || j.CancelRequested
	}
	sweep := func(step time.Duration) {
		now = now.Add(step)
		f.ok(a.Sweep(patience))
	}
	sweep(0)
	for range 12 {
		c.want(200, "POST", "/api/jobs/"+heard+"/alive", "{}")
		sweep(6 * time.Second)
	}
	if canceled(free) || canceled(heard) || !canceled(silent) {
		t.Fatalf("canceled: free %v, heard %v, silent %v", canceled(free), canceled(heard), canceled(silent))
	}
	// The machine slept for an hour: nobody could have been heard.
	sweep(time.Hour)
	if canceled(heard) {
		t.Fatal("canceled after a sleep")
	}
	for range 12 {
		sweep(6 * time.Second)
	}
	if !canceled(heard) {
		t.Fatal("still there after its command went silent")
	}
}
