//go:build linux

package procguard

import (
	"os/exec"
	"syscall"
)

// setPdeathsig ends workgate if the daemon dies, and gives it a process
// group of its own so that cancel can end the command under it too.
func setPdeathsig(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM, Setpgid: true}
}
