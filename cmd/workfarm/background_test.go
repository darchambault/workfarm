package main

import (
	"testing"

	"github.com/darchambault/workfarm/internal/dispatch"
)

func TestMayLockHere(t *testing.T) {
	runners := []dispatch.Runner{{Name: "here", Local: true, Online: true}, {Name: "there"}}
	for _, c := range []struct {
		state  dispatch.State
		runner string
		want   int
	}{
		{dispatch.Waiting, "", 1},
		{dispatch.Waiting, "there", 1}, // from an earlier attempt: it may come here next
		{dispatch.Assigned, "here", 1},
		{dispatch.Running, "here", 1},
		{dispatch.Running, "there", 0}, // also while that machine is offline
		{dispatch.Running, "unknown", 1},
	} {
		if got := mayLockHere(runners, []dispatch.Job{{State: c.state, Runner: c.runner}}); got != c.want {
			t.Errorf("%s on %q: %d, want %d", c.state, c.runner, got, c.want)
		}
	}
}
