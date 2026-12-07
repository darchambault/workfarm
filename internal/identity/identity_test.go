package identity

import "testing"

func TestPairCode(t *testing.T) {
	a := PairCode("aa", "bb")
	if a != PairCode("AA", "BB") {
		t.Error("code depends on case")
	}
	if a == PairCode("bb", "aa") || a == PairCode("aa", "bc") {
		t.Error("code does not bind both fingerprints in order")
	}
	if len(a) != 9 || a[4] != '-' {
		t.Errorf("code shape %q", a)
	}
	if NormalizeCode(" "+a[:4]+a[5:]+" ") != a {
		t.Error("NormalizeCode")
	}
}

func TestLoadOrCreateIsStable(t *testing.T) {
	dir := t.TempDir()
	a, err := LoadOrCreate(dir, "x", "test")
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreate(dir, "x", "test")
	if err != nil {
		t.Fatal(err)
	}
	if a.Fingerprint != b.Fingerprint || len(a.Fingerprint) != 64 {
		t.Fatalf("fingerprints %s vs %s", a.Fingerprint, b.Fingerprint)
	}
}
