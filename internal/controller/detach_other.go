//go:build !windows

package controller

import (
	"os/exec"
	"syscall"
)

// Detach lets a background process outlive the terminal that started it.
func Detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
