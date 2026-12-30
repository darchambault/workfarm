package dispatch

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The environment of a job is on disk only as long as the job needs it.
func TestEnvIsForgotten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d", "queue.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	found := func() bool {
		files, _ := filepath.Glob(path + "*")
		for _, f := range files {
			if b, _ := os.ReadFile(f); bytes.Contains(b, []byte("s3cret-value")) {
				return true
			}
		}
		return false
	}
	j := &Job{ID: "a", Seq: 1, State: Waiting}
	j.Spec.Env = []string{"KEY=s3cret-value"}
	for _, state := range []State{Waiting, Running} {
		j.State = state
		if err := s.save(map[string]*Job{"a": j}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if !found() {
		t.Fatal("the test does not see the value while the job runs")
	}
	j.State = Finished
	if err := s.save(map[string]*Job{"a": j}, nil); err != nil {
		t.Fatal(err)
	}
	if found() {
		t.Error("the value is still on disk after the job ended")
	}
}
