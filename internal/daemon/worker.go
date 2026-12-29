package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/darchambault/workfarm/internal/discovery"
	"github.com/darchambault/workfarm/internal/procguard"
	"github.com/darchambault/workfarm/internal/sysinfo"
	"github.com/darchambault/workfarm/internal/tooling"
	"github.com/darchambault/workfarm/internal/version"
	"github.com/darchambault/workfarm/internal/wfpb"
	"github.com/darchambault/workfarm/internal/wgstatus"
)

type workerSvc struct {
	wfpb.UnimplementedWorkerServer
	d *Daemon
}

// queueDoc is `workgate status --json`.
type queueDoc struct {
	Resources []struct {
		Resource string            `json:"resource"`
		Running  []json.RawMessage `json:"running"`
		Waiting  []json.RawMessage `json:"waiting"`
	} `json:"resources"`
}

// queueReader caches workgate's queue for a few seconds: the mDNS record and
// every --host auto ask for it.
type queueReader struct {
	mu    sync.Mutex
	at    time.Time
	doc   *queueDoc // nil: this workgate has no status --json
	tried bool
}

func (q *queueReader) read(workgate string) *queueDoc {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.tried && time.Since(q.at) < 3*time.Second {
		return q.doc
	}
	q.tried, q.at, q.doc = true, time.Now(), nil
	if workgate == "" {
		return nil
	}
	cmd := exec.Command(workgate, "status", "--json")
	procguard.Setup(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var doc queueDoc
	if json.Unmarshal(out, &doc) != nil {
		return nil
	}
	return &doc
}

// ownQueue counts the daemon's own jobs per resource: those holding their
// resources and those still waiting for them.
func (d *Daemon) ownQueue() (running, waiting map[string]int) {
	running, waiting = map[string]int{}, map[string]int{}
	d.mu.Lock()
	ids := make([]string, 0, len(d.running))
	for id := range d.running {
		ids = append(ids, id)
	}
	d.mu.Unlock()
	for _, id := range ids {
		dir := d.jobDir(id)
		job, err := dir.ReadJob()
		if err != nil {
			continue
		}
		_, started := dir.ReadStarted()
		for _, r := range job.Resources {
			r = strings.ToLower(r)
			if started {
				running[r]++
			} else {
				waiting[r]++
			}
		}
	}
	return running, waiting
}

// Status reports the machine and the queue a job from this project would
// join.
func (w *workerSvc) Status(ctx context.Context, req *wfpb.WorkerStatusRequest) (*wfpb.WorkerStatus, error) {
	d := w.d
	st := d.machineStatus()
	resources := req.Resources
	if req.SourcePath != "" {
		st.WorkSlug = WorkSlug(peerID(ctx), req.SourcePath)
		resources = append([]string{st.WorkSlug}, resources...)
	}
	st.Queues, st.QueueComplete = d.queues(resources)
	return st, nil
}

func (d *Daemon) machineStatus() *wfpb.WorkerStatus {
	in := sysinfo.Read(d.cfg.Home)
	st := &wfpb.WorkerStatus{
		Version: version.Version, Os: in.OS, Arch: in.Arch, Cores: int32(in.Cores),
		BusyPercent: int32(in.BusyPct), RamTotalMb: in.RAMTotalMB, RamFreeMb: in.RAMFreeMB,
		DiskFreeMb: in.DiskFreeMB, Gpus: in.GPUs,
	}
	tl := tooling.Detect()
	for _, u := range tl.Unity {
		st.Unity = append(st.Unity, &wfpb.UnityEditor{Version: u.Version, Modules: u.Modules})
	}
	st.UnityLicensed, st.Toolchains = tl.UnityLicensed, tl.Toolchains
	ids := map[string]bool{}
	d.mu.Lock()
	for id := range d.running {
		ids[id] = true
	}
	d.mu.Unlock()
	for id := range ids {
		if _, ok := d.jobDir(id).ReadStarted(); ok {
			st.JobsRunning++
		} else {
			st.JobsQueued++
		}
	}
	return st
}

// queues reports running and waiting counts for each resource, from
// workgate when it can say, else from the daemon's own jobs.
func (d *Daemon) queues(resources []string) ([]*wfpb.ResourceQueue, bool) {
	wg, _ := d.workgatePath()
	doc := d.queue.read(wg)
	var out []*wfpb.ResourceQueue
	if doc != nil {
		// A --block-all workload ("*") holds back every workload queued
		// after it, so it counts on each resource.
		qs := map[string]wgstatus.Queue{}
		for _, x := range doc.Resources {
			qs[strings.ToLower(x.Resource)] = wgstatus.Queue{Running: len(x.Running), Waiting: len(x.Waiting)}
		}
		for i, q := range wgstatus.For(qs, resources) {
			out = append(out, &wfpb.ResourceQueue{Resource: resources[i], Running: int32(q.Running), Waiting: int32(q.Waiting)})
		}
		return out, true
	}
	running, waiting := d.ownQueue()
	for _, r := range resources {
		l := strings.ToLower(r)
		out = append(out, &wfpb.ResourceQueue{Resource: r, Running: int32(running[l]), Waiting: int32(waiting[l])})
	}
	return out, false
}

// queueTotal is the number of workloads queued or running on the worker,
// for the mDNS record; -1 when only workfarm's own jobs are known.
func (d *Daemon) queueTotal() (int, bool) {
	wg, _ := d.workgatePath()
	if doc := d.queue.read(wg); doc != nil {
		seen := map[string]bool{}
		n := 0
		for _, r := range doc.Resources {
			for _, list := range [][]json.RawMessage{r.Running, r.Waiting} {
				for _, raw := range list {
					var w struct {
						ID string `json:"id"`
					}
					if json.Unmarshal(raw, &w) == nil && !seen[w.ID] {
						seen[w.ID] = true
						n++
					}
				}
			}
		}
		return n, true
	}
	d.mu.Lock()
	n := len(d.running)
	d.mu.Unlock()
	return n, false
}

// record is the daemon's mDNS announcement.
func (d *Daemon) record() discovery.Record {
	st := d.machineStatus()
	q, known := d.queueTotal()
	if !known {
		q = -1
	}
	gpu := ""
	if len(st.Gpus) > 0 {
		gpu = st.Gpus[0]
	}
	return discovery.Record{
		ID: d.id.Fingerprint, Version: st.Version,
		ProtoMin: int(version.ProtocolMin), ProtoMax: int(version.ProtocolMax),
		OS: st.Os, Cores: int(st.Cores),
		RAMGB:      float64(st.RamTotalMb) / 1024,
		DiskFreeGB: float64(st.DiskFreeMb) / 1024,
		GPU:        gpu, Queue: q, Jobs: int(st.JobsRunning + st.JobsQueued),
		Unity: tooling.UnityVersions(st), Toolchains: st.Toolchains,
	}
}

// announce keeps the daemon on mDNS until ctx ends, refreshing its record
// every 30 seconds. A network without multicast only loses discovery.
func (d *Daemon) announce(ctx context.Context, port int) {
	host, _ := os.Hostname()
	if host == "" {
		host = "workfarm"
	}
	a, err := discovery.Announce(host, port, d.record())
	if err != nil {
		d.cfg.Log.Printf("mDNS announcement off: %v", err)
		return
	}
	defer a.Close()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.Update(d.record())
		}
	}
}
