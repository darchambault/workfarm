//go:build !linux && !windows

package procguard

import (
	"os/exec"
	"syscall"
)

// setPdeathsig gives workgate a process group of its own so that cancel can
// end the command under it too.
func setPdeathsig(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
