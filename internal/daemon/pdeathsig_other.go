//go:build !linux && !windows

package daemon

import "os/exec"

func setPdeathsig(cmd *exec.Cmd) {}
