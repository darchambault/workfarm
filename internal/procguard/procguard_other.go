//go:build !windows

package procguard

import (
	"os"
	"os/exec"
	"syscall"
)

// Guard on other systems relies on the parent-death signal (Linux);
// workgate runs in a process group of its own, which kill ends whole.
type Guard struct{ proc *os.Process }

func Setup(cmd *exec.Cmd) { setPdeathsig(cmd) }

func New(proc *os.Process) (*Guard, error) { return &Guard{proc: proc}, nil }

func (g *Guard) Kill() error { return syscall.Kill(-g.proc.Pid, syscall.SIGKILL) }

func (g *Guard) Close() {}
