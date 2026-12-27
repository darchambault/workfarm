package awake

import "testing"

func TestHoldsNest(t *testing.T) {
	a := Hold()
	b := Hold()
	a()
	a()
	if holds != 1 {
		t.Fatalf("holds = %d after releasing one of two, want 1", holds)
	}
	b()
	if holds != 0 {
		t.Fatalf("holds = %d after releasing both, want 0", holds)
	}
}
