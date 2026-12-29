//go:build !windows

package controller

import (
	"os/exec"
	"syscall"
)

// detach lets a background process outlive the terminal that started it.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
