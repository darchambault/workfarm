package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/darchambault/workfarm/internal/manifest"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/sysinfo"
	"github.com/darchambault/workfarm/internal/tooling"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/version"
	"github.com/darchambault/workfarm/internal/wfpb"
	"github.com/darchambault/workfarm/internal/wgstatus"
)

// LocalHost is the --host value, and the candidate name, for running on
// the controller itself, in the project folder, under its own workgate.
const LocalHost = "local"

// localStatus describes this machine the way a worker's status does, with
// its workgate queues on the given resources. busy is a load sample.
func (c *Controller) localStatus(resources []string, busy int) *wfpb.WorkerStatus {
	in := sysinfo.Read(c.Home)
	st := &wfpb.WorkerStatus{Version: version.Version, Os: in.OS, Arch: in.Arch, Cores: int32(in.Cores),
		BusyPercent: int32(busy), RamTotalMb: in.RAMTotalMB, RamFreeMb: in.RAMFreeMB, Gpus: in.GPUs}
	tl := tooling.Detect()
	for _, u := range tl.Unity {
		st.Unity = append(st.Unity, &wfpb.UnityEditor{Version: u.Version, Modules: u.Modules})
	}
	st.UnityLicensed, st.Toolchains = tl.UnityLicensed, tl.Toolchains
	qs, ok := wgstatus.Read(c.LocalWorkgate)
	st.QueueComplete = ok
	for i, q := range wgstatus.For(qs, resources) {
		r := resources[i]
		st.Queues = append(st.Queues, &wfpb.ResourceQueue{Resource: r, Running: int32(q.Running), Waiting: int32(q.Waiting)})
	}
	return st
}

// localEnabled reports whether --host auto may choose this machine.
func (c *Controller) localEnabled(cfg *project.Config) bool {
	return c.LocalWorkgate != "" && (cfg.Local.Auto == nil || *cfg.Local.Auto)
}

func (c *Controller) localCandidate(root string, cfg *project.Config, entry project.Allow, busy int) Candidate {
	resources := append([]string{cfg.LocalResource(root)}, entry.Resources...)
	st := c.localStatus(resources, busy)
	cand := Candidate{Host: trust.Host{Name: LocalHost}, Local: true, Status: st,
		Lacks: entry.Missing(tooling.MachineOf(st))}
	if !st.QueueComplete {
		cand.Err = errors.New("its workgate could not report its queue")
	}
	for _, q := range st.Queues {
		cand.Queue = max(cand.Queue, int(q.Running+q.Waiting))
	}
	cand.Free = float64(st.Cores)
	if busy >= 0 {
		cand.Free = float64(st.Cores) * float64(100-busy) / 100
	}
	return cand
}

// runLocal runs the command in the project folder itself, under this
// machine's workgate, as `workgate run` would from a terminal. Nothing is
// sent or pulled: the results are already where the command writes them.
func (c *Controller) runLocal(ctx context.Context, root string, cfg *project.Config, entry *project.Allow, o RunOptions) (*RunResult, error) {
	if c.LocalWorkgate == "" {
		return nil, errors.New("--host local needs workgate on this machine's PATH")
	}
	if o.Detach {
		return nil, errors.New("--detach needs a worker: a local run ends with this command")
	}
	resolved, err := entry.ResolveUnity(func(rel string) ([]byte, error) {
		return os.ReadFile(root + string(os.PathSeparator) + rel)
	})
	if err != nil {
		return nil, err
	}
	resources := append([]string{cfg.LocalResource(root)}, entry.Resources...)
	if len(resources) > 4 {
		return nil, fmt.Errorf("[[allow]] %q names too many resources (workgate takes up to 4 with the folder's own)", entry.Name)
	}
	if lacks := resolved.Missing(tooling.MachineOf(c.localStatus(nil, -1))); len(lacks) > 0 {
		return nil, fmt.Errorf("this machine lacks what [[allow]] %q needs: %s", entry.Name, strings.Join(lacks, "; "))
	}
	if len(o.Pulls) > 0 || len(entry.Pull) > 0 {
		c.say("local run: results stay where the command writes them")
	}
	_, src, _ := manifest.FileSet(root, cfg)
	label := "workfarm: " + entry.Name
	if src.Branch != "" {
		label += " [" + src.Branch + "]"
	}
	args := append([]string{"run", strings.Join(resources, ","), "--label", label, "--"}, o.Command...)
	c.say("local: workgate run %s -- %s", strings.Join(resources, ","), strings.Join(o.Command, " "))
	cmd := exec.CommandContext(ctx, c.LocalWorkgate, args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "WORKFARM=1", "WORKFARM_LOCAL=1", "WORKFARM_ALLOW="+entry.Name)
	cmd.Stdout, cmd.Stderr = c.Out, c.Out
	cmd.Stdin = os.Stdin
	err = cmd.Run()
	res := &RunResult{Host: LocalHost}
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitCode()
	case err != nil:
		return nil, fmt.Errorf("workgate: %w", err)
	}
	return res, nil
}
