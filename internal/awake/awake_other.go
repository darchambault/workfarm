//go:build !windows

package awake

// Other platforms rely on the machine's own power settings for now.
func set(on bool) {}

func onAC() bool { return true }
