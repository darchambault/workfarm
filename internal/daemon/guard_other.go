//go:build !windows

package daemon

import (
	"os"
	"os/exec"
	"syscall"
)

// childGuard on other systems relies on the parent-death signal (Linux);
// workgate runs in a process group of its own, which kill ends whole.
type childGuard struct{ proc *os.Process }

func setupChild(cmd *exec.Cmd) { setPdeathsig(cmd) }

func newChildGuard(proc *os.Process) (*childGuard, error) { return &childGuard{proc: proc}, nil }

func (g *childGuard) kill() error { return syscall.Kill(-g.proc.Pid, syscall.SIGKILL) }

func (g *childGuard) close() {}
