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

// KillChildren ends the processes under the first one, which is left to end
// by itself. It returns false if there were none, or this system cannot tell.
func (g *Guard) KillChildren() bool { return false }

// FixBatch does nothing: only Windows has batch files.
func FixBatch(*exec.Cmd) {}
