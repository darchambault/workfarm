package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/trust"
	"github.com/darchambault/workfarm/internal/watch"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// SyncResult is how sending the snapshot to one worker went.
type SyncResult struct {
	Host trust.Host
	Err  error
}

// Sync snapshots the project and sends each worker the files it lacks, so
// the next run finds nothing left to send. hosts empty means every paired
// worker; an unreachable one is reported and skipped.
func (c *Controller) Sync(ctx context.Context, root string, hosts []trust.Host) ([]SyncResult, error) {
	cfg, err := project.Load(root)
	if err != nil {
		return nil, err
	}
	snap, _, err := c.snapshot(root, cfg, true)
	if err != nil {
		return nil, err
	}
	return c.syncSnapshot(ctx, root, snap, hosts)
}

func (c *Controller) syncSnapshot(ctx context.Context, root string, snap *wfpb.Manifest, hosts []trust.Host) ([]SyncResult, error) {
	if len(hosts) == 0 {
		hs, err := c.Hosts.List()
		if err != nil {
			return nil, err
		}
		if len(hs) == 0 {
			return nil, errors.New("no worker is paired yet: run `workfarm pair`")
		}
		hosts = hs
	}
	out := make([]SyncResult, len(hosts))
	for i, h := range hosts {
		out[i].Host = h
		cctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		conn, err := c.Connect(cctx, h)
		if err == nil {
			c.say("sync to %s:", h.Name)
			err = c.sendSnapshot(cctx, conn, root, snap)
			conn.Close()
		}
		cancel()
		out[i].Err = err
	}
	return out, nil
}

// digest names a snapshot's content, to skip a sync that would send nothing.
func digest(m *wfpb.Manifest) string {
	files := append([]*wfpb.FileEntry{}, m.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s\x00%s\x00%o\n", f.Path, f.Hash, f.Mode)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ErrWatching means a watcher already runs for the project.
var ErrWatching = errors.New("a watcher already runs for this project")

func (c *Controller) watchFiles(root string) (lock, info string) {
	base := filepath.Join(c.Home, "watch", strings.TrimSuffix(cacheName(root), ".gob"))
	return base + ".lock", base + ".json"
}

// WatchInfo is what a running watcher records about itself.
type WatchInfo struct {
	PID     int       `json:"pid"`
	Root    string    `json:"root"`
	Started time.Time `json:"started"`
	Log     string    `json:"log"`
}

// WatchOptions controls Watch.
type WatchOptions struct {
	Root  string
	Idle  time.Duration // stop after this long without a change; 0: never
	Quiet time.Duration // wait for changes to settle this long before syncing
}

// Watch syncs the project to every paired worker now and again whenever its
// files change, until ctx ends or it has been idle for o.Idle. Only one
// watcher runs per project.
func (c *Controller) Watch(ctx context.Context, o WatchOptions) error {
	if o.Quiet == 0 {
		o.Quiet = 1500 * time.Millisecond
	}
	cfg, err := project.Load(o.Root)
	if err != nil {
		return err
	}
	lockPath, infoPath := c.watchFiles(o.Root)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return err
	}
	unlock, ok, err := fsutil.TryLock(lockPath)
	if err != nil {
		return err
	}
	if !ok {
		return ErrWatching
	}
	defer unlock()
	fsutil.WriteJSON(infoPath, WatchInfo{PID: os.Getpid(), Root: o.Root, Started: time.Now().UTC(), Log: watchLog(lockPath)})
	defer os.Remove(infoPath)

	skip := func(rel string) bool {
		return watch.Under(rel, ".git") || watch.Under(rel, ".workfarm") || cfg.Preserved(rel)
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	changes, err := watch.Changes(wctx, o.Root, skip)
	if err != nil {
		return fmt.Errorf("watch %s: %w", o.Root, err)
	}
	c.say("watching %s", o.Root)

	sent := map[string]string{} // host fingerprint -> digest last sent
	syncNow := func() {
		cfg2, err := project.Load(o.Root)
		if err != nil {
			c.say("sync skipped: %v", err)
			return
		}
		cfg = cfg2
		snap, _, err := c.snapshot(o.Root, cfg, false)
		if err != nil {
			c.say("sync skipped: %v", err)
			return
		}
		d := digest(snap)
		hosts, _ := c.Hosts.List()
		var todo []trust.Host
		for _, h := range hosts {
			if sent[h.Fingerprint] != d {
				todo = append(todo, h)
			}
		}
		if len(todo) == 0 {
			return
		}
		res, err := c.syncSnapshot(wctx, o.Root, snap, todo)
		if err != nil {
			c.say("sync: %v", err)
			return
		}
		for _, r := range res {
			if r.Err != nil {
				c.say("sync to %s failed: %v", r.Host.Name, r.Err)
				continue
			}
			sent[r.Host.Fingerprint] = d
		}
	}
	syncNow()

	idle := time.NewTimer(o.Idle)
	if o.Idle == 0 {
		idle.Stop()
	}
	// A worker that was unreachable gets another try now and then even
	// without a change.
	retry := time.NewTicker(5 * time.Minute)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-idle.C:
			c.say("no change for %s; stopping", o.Idle)
			return nil
		case <-retry.C:
			syncNow()
		case _, ok := <-changes:
			if !ok {
				return fmt.Errorf("watching %s stopped", o.Root)
			}
			// Let a burst of writes (a checkout, a build) settle.
			settle := time.NewTimer(o.Quiet)
			deadline := time.After(20 * o.Quiet)
		quiet:
			for {
				select {
				case <-changes:
					settle.Reset(o.Quiet)
				case <-settle.C:
					break quiet
				case <-deadline:
					break quiet
				case <-ctx.Done():
					return nil
				}
			}
			if o.Idle > 0 {
				idle.Reset(o.Idle)
			}
			syncNow()
		}
	}
}

func watchLog(lockPath string) string { return strings.TrimSuffix(lockPath, ".lock") + ".log" }

// Watching reports the watcher running for root, if any.
func (c *Controller) Watching(root string) (WatchInfo, bool) {
	lockPath, infoPath := c.watchFiles(root)
	unlock, ok, err := fsutil.TryLock(lockPath)
	if err != nil {
		return WatchInfo{}, false
	}
	if ok {
		unlock()
		return WatchInfo{}, false
	}
	var in WatchInfo
	fsutil.ReadJSON(infoPath, &in)
	return in, true
}

// StartWatcher starts a background `workfarm watch` for root unless one
// already runs. It stops by itself after idle without a change.
func (c *Controller) StartWatcher(exe, root string, idle time.Duration) (bool, error) {
	if _, running := c.Watching(root); running {
		return false, nil
	}
	lockPath, _ := c.watchFiles(root)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return false, err
	}
	logf, err := os.OpenFile(watchLog(lockPath), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return false, err
	}
	defer logf.Close()
	cmd := exec.Command(exe, "watch", "--idle", idle.String(), root)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "WORKFARM_HOME="+filepath.Dir(c.Home))
	Detach(cmd)
	if err := cmd.Start(); err != nil {
		return false, err
	}
	return true, cmd.Process.Release()
}
