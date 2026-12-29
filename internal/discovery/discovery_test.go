package discovery

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestTextRoundTrip(t *testing.T) {
	r := Record{ID: "abc123", Version: "0.1.0", ProtoMin: 1, ProtoMax: 2, OS: "windows", Cores: 12,
		RAMGB: 16, DiskFreeGB: 133, GPU: "NVIDIA GeForce GTX 1080", Queue: 3, Jobs: 1,
		Unity: []string{"6000.7.1f1", "6000.7.0f1"}, Toolchains: []string{"msvc"}}
	if got := Parse(r.Text()); !reflect.DeepEqual(got, r) {
		t.Errorf("round trip: %+v, want %+v", got, r)
	}
	if got := Parse([]string{"id=X", "future=1"}); got.ID != "x" || got.Queue != -1 {
		t.Errorf("unknown keys and defaults: %+v", got)
	}
	for _, s := range r.Text() {
		if len(s) > 255 {
			t.Errorf("TXT string over 255 bytes: %d", len(s))
		}
	}
}

// Announce and browse on this machine. Some networks and CI hosts block
// multicast, so not hearing the record skips rather than fails.
func TestAnnounceAndBrowse(t *testing.T) {
	if testing.Short() {
		t.Skip("multicast")
	}
	a, err := Announce("workfarm-test", 47999, Record{ID: "feedface", Version: "t", Cores: 1, Queue: -1})
	if err != nil {
		t.Skipf("cannot announce here: %v", err)
	}
	defer a.Close()
	fs, err := Browse(context.Background(), 1500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		if f.Record.ID == "feedface" {
			if f.Port != 47999 || f.Instance != "workfarm-test" {
				t.Errorf("found %+v", f)
			}
			t.Logf("found at %s", f.Address())
			return
		}
	}
	t.Skipf("did not hear the announcement (multicast blocked?); heard %d others", len(fs))
}
