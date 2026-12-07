//go:build !windows

package daemon

import "os/exec"

type childGuard struct{}

func setupChild(cmd *exec.Cmd) { setPdeathsig(cmd) }

func newChildGuard(pid int) (*childGuard, error) { return &childGuard{}, nil }

func (g *childGuard) close() {}
