package version

import "testing"

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"0.4.0", "0.3.9", 1},
		{"0.4.0", "0.4.0", 0},
		{"0.4.0", "0.4.0+abc", 0},
		{"0.10.0", "0.9.0", 1},
		{"0.1.0-dbfd650", "0.1.0", -1},
		{"0.1.0-dbfd650", "0.0.9", 1},
		{"0.1.0-dev", "0.2.0", -1},
		{"junk", "0.0.1", -1},
		{"1.0.0", "junk", 1},
	} {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	for v, want := range map[string]bool{"0.4.0": true, "0.4.0-rc1": false, "0.4": false, "0.4.0+x": false, "01.2.3": false} {
		if IsRelease(v) != want {
			t.Errorf("IsRelease(%q) != %v", v, want)
		}
	}
}
