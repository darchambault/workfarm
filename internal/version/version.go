// Package version holds the release version and the protocol range.
package version

// Version is the release version, set at build time with
// -ldflags "-X github.com/darchambault/workfarm/internal/version.Version=...".
var Version = "0.1.0-dev"

// The protocol versions this build speaks. A daemon keeps at least the two
// previous versions so a controller one release behind keeps working.
const (
	ProtocolMin uint32 = 1
	ProtocolMax uint32 = 1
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
