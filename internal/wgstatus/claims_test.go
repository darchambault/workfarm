package wgstatus

import (
	"strings"
	"testing"
)

func TestArgs(t *testing.T) {
	for _, c := range []struct {
		resource string
		shared   bool
		want     string
	}{
		{"gpu", false, "gpu|"}, {"*", false, "|--block-all"}, {"tag:net", true, "|--tag net"}, {"tag:net", false, "|--block-tag net"},
		{"folder:/x", false, "error"}, {"--block-all", false, "error"}, {"a,b", false, "error"}, {"", false, "error"}, {"tag:", true, "error"},
	} {
		name, flags, err := Args(c.resource, c.shared)
		got := name + "|" + strings.Join(flags, " ")
		if err != nil {
			got = "error"
		}
		if got != c.want {
			t.Errorf("%q: %s, want %s", c.resource, got, c.want)
		}
	}
}
