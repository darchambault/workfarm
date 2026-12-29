package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/darchambault/workfarm/internal/discovery"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/sysinfo"
	"github.com/darchambault/workfarm/internal/tooling"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// browseWait is how long the controller listens for announcements.
const browseWait = 700 * time.Millisecond

// Discover lists the daemons announcing themselves on the local network.
func (c *Controller) Discover(ctx context.Context) ([]discovery.Found, error) {
	if c.NoDiscovery {
		return nil, nil
	}
	return discovery.Browse(ctx, browseWait)
}

// relocate looks for a paired host on the network under a new address, for
// when its saved address no longer answers (DHCP gave it another one). The
// pinned certificate still decides whether the new address is the host.
func (c *Controller) relocate(ctx context.Context, h trust.Host) (trust.Host, bool) {
	found, err := c.Discover(ctx)
	if err != nil {
		return h, false
	}
	for _, f := range found {
		if strings.EqualFold(f.Record.ID, h.Fingerprint) && f.Address() != h.Address {
			moved := h
			moved.Address = f.Address()
			return moved, true
		}
	}
	return h, false
}

// Candidate is a paired worker as --host auto weighed it.
type Candidate struct {
	Host   trust.Host
	Status *wfpb.WorkerStatus
	Lacks  []string // requirements it does not meet
	Err    error    // could not be reached
	Queue  int      // workloads running or waiting on the job's resources
	Free   float64  // free cores
	Chosen bool
	Local  bool // this machine, run in the project folder itself
}

// ErrNoWorker means no paired worker can take the job.
var ErrNoWorker = errors.New("no paired worker can run this job")

// Choose picks a worker for an allowlist entry: among paired workers that
// answer and meet its requirements, the shortest workgate queue on the job's
// resources, then the most free cores. It returns every candidate, for the
// report.
//
// With local set, this machine is weighed too, by the same measures; on a
// tie a worker wins, since sending the work away is the point.
func (c *Controller) Choose(ctx context.Context, root string, cfg *project.Config, entry project.Allow, local bool) (trust.Host, []Candidate, error) {
	hosts, err := c.Hosts.List()
	if err != nil {
		return trust.Host{}, nil, err
	}
	if len(hosts) == 0 && !local {
		return trust.Host{}, nil, errors.New("no worker is paired yet: run `workfarm pair`")
	}
	busy := make(chan int, 1)
	if local {
		go func() { busy <- sysinfo.SampleBusy(time.Second) }()
	}
	entry, err = entry.ResolveUnity(func(rel string) ([]byte, error) {
		return os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	})
	if err != nil {
		return trust.Host{}, nil, err
	}
	cands := make([]Candidate, len(hosts))
	done := make(chan struct{}, len(hosts))
	for i, h := range hosts {
		go func() {
			defer func() { done <- struct{}{} }()
			cand := &cands[i]
			cand.Host = h
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			conn, err := c.Connect(cctx, h)
			if err != nil {
				cand.Err = err
				return
			}
			defer conn.Close()
			cand.Host = conn.Host
			st, err := wfpb.NewWorkerClient(conn.cc).Status(cctx, &wfpb.WorkerStatusRequest{SourcePath: root, Resources: entry.Resources})
			if err != nil {
				cand.Err = fmt.Errorf("status: %s", statusMessage(err))
				return
			}
			cand.Status = st
			cand.Lacks = entry.Missing(tooling.MachineOf(st))
			for _, q := range st.Queues {
				cand.Queue = max(cand.Queue, int(q.Running+q.Waiting))
			}
			cand.Free = float64(st.Cores)
			if st.BusyPercent >= 0 {
				cand.Free = float64(st.Cores) * float64(100-st.BusyPercent) / 100
			}
		}()
	}
	for range hosts {
		<-done
	}
	if local {
		cands = append(cands, c.localCandidate(root, cfg, entry, <-busy))
	}
	var fit []*Candidate
	for i := range cands {
		if cands[i].Err == nil && len(cands[i].Lacks) == 0 {
			fit = append(fit, &cands[i])
		}
	}
	if len(fit) == 0 {
		var why []string
		for _, cd := range cands {
			switch {
			case cd.Err != nil:
				why = append(why, fmt.Sprintf("%s: unreachable (%v)", cd.Host.Name, cd.Err))
			default:
				why = append(why, fmt.Sprintf("%s: lacks %s", cd.Host.Name, strings.Join(cd.Lacks, ", ")))
			}
		}
		return trust.Host{}, cands, fmt.Errorf("%w %q: %s", ErrNoWorker, entry.Name, strings.Join(why, "; "))
	}
	sort.SliceStable(fit, func(i, j int) bool {
		if fit[i].Queue != fit[j].Queue {
			return fit[i].Queue < fit[j].Queue
		}
		return fit[i].Free > fit[j].Free
	})
	fit[0].Chosen = true
	return fit[0].Host, cands, nil
}
