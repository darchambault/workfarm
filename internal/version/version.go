// Package version holds the release version and the protocol range.
package version

import (
	"strconv"
	"strings"
)

// Version is the release version, set at build time with
// -ldflags "-X github.com/darchambault/workfarm/internal/version.Version=...".
var Version = "0.5.0-dev"

// The protocol versions this build speaks. A daemon keeps at least the two
// previous versions so a controller one release behind keeps working.
//
//	1  the first
//	2  the worker takes jobs from a dispatcher (SubmitRequest.job_id)
const (
	ProtocolMin uint32 = 1
	ProtocolMax uint32 = 2
)

// Negotiate returns the highest version both ranges contain, or 0.
func Negotiate(min, max uint32) uint32 {
	hi := max
	if ProtocolMax < hi {
		hi = ProtocolMax
	}
	lo := min
	if ProtocolMin > lo {
		lo = ProtocolMin
	}
	if hi < lo {
		return 0
	}
	return hi
}

// Compare orders two release versions, semantic-versioning style:
// MAJOR.MINOR.PATCH, then a pre-release suffix (-dev, -dbfd650) sorts below
// the plain version, and build metadata (+...) is ignored. It returns -1, 0
// or +1. A version that does not parse sorts below every one that does.
func Compare(a, b string) int {
	pa, oka := parse(a)
	pb, okb := parse(b)
	switch {
	case !oka && !okb:
		return 0
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := 0; i < 3; i++ {
		if pa.n[i] != pb.n[i] {
			if pa.n[i] < pb.n[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case pa.pre == pb.pre:
		return 0
	case pa.pre == "":
		return 1
	case pb.pre == "":
		return -1
	case pa.pre < pb.pre:
		return -1
	}
	return 1
}

// IsRelease reports whether v is a plain MAJOR.MINOR.PATCH version, the
// only kind a signed release may carry.
func IsRelease(v string) bool {
	p, ok := parse(v)
	return ok && p.pre == "" && !strings.Contains(v, "+")
}

type parsed struct {
	n   [3]uint64
	pre string
}

func parse(v string) (parsed, bool) {
	var p parsed
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		v, p.pre = v[:i], v[i+1:]
		if p.pre == "" {
			return p, false
		}
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return p, false
	}
	for i, s := range parts {
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil || (len(s) > 1 && s[0] == '0') {
			return p, false
		}
		p.n[i] = n
	}
	return p, true
}
