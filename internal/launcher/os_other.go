//go:build !windows

package launcher

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

const goos = runtime.GOOS

func hideWindow(cmd *exec.Cmd) {}

func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

type jobGuard struct{}

func newJobGuard(p *os.Process) *jobGuard { return nil }

func (g *jobGuard) kill() error { return errors.New("no job object") }
