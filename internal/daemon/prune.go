package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/darchambault/workfarm/internal/identity"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// Files beside a working copy folder: the materialize record, and the
// source path its last job named.
const (
	stateSuffix  = ".wfstate"
	sourceSuffix = ".wfsource"
)

// DefaultPruneDays is how long a working copy must go unused before prune
// offers to remove it.
const DefaultPruneDays = 30

func (d *Daemon) isPruning(dir string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pruning[dir]
}

// inUse reports whether a queued or running job holds the working copy.
func (d *Daemon) inUse(dir string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, p := range d.running {
		if strings.EqualFold(p.workDir, dir) {
			return true
		}
	}
	return false
}

// lastUsed is when a job last named the working copy: the newest of its
// side files, else the folder itself.
func lastUsed(dir string) time.Time {
	var t time.Time
	for _, p := range []string{dir + sourceSuffix, dir + stateSuffix, dir} {
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(t) {
			t = fi.ModTime()
		}
	}
	return t
}

func dirSize(dir string) uint64 {
	var n uint64
	filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if fi, err := e.Info(); err == nil {
				n += uint64(fi.Size())
			}
		}
		return nil
	})
	return n
}

func (w *workerSvc) Prune(ctx context.Context, req *wfpb.PruneRequest) (*wfpb.PruneResponse, error) {
	d := w.d
	cid := peerID(ctx)
	days := int(req.UnusedDays)
	if days == 0 {
		days = DefaultPruneDays
	}
	if days < 1 {
		return nil, status.Errorf(codes.InvalidArgument, "unused_days must be at least 1")
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	root := filepath.Join(d.cfg.Home, "work", identity.Short(cid))
	ents, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	resp := &wfpb.PruneResponse{}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		used := lastUsed(dir)
		wanted := slices.Contains(req.Remove, e.Name())
		if used.After(cutoff) && !wanted {
			continue
		}
		src, _ := os.ReadFile(dir + sourceSuffix)
		info := &wfpb.WorkCopyInfo{Slug: e.Name(), SourcePath: string(src), LastUsedUnix: used.Unix()}
		if !wanted {
			info.SizeBytes = dirSize(dir)
			resp.Copies = append(resp.Copies, info)
			continue
		}
		info.SizeBytes = dirSize(dir)
		if reason := d.removeCopy(dir, cutoff); reason != "" {
			info.KeptBecause = reason
		} else {
			info.Removed = true
			d.cfg.Log.Printf("prune: removed working copy %s (%s) for %s", e.Name(), string(src), identity.Short(cid))
		}
		resp.Copies = append(resp.Copies, info)
	}
	for _, name := range req.Remove {
		if !slices.ContainsFunc(resp.Copies, func(c *wfpb.WorkCopyInfo) bool { return c.Slug == name }) {
			resp.Copies = append(resp.Copies, &wfpb.WorkCopyInfo{Slug: name, KeptBecause: "no such working copy"})
		}
	}
	sort.Slice(resp.Copies, func(i, j int) bool { return resp.Copies[i].LastUsedUnix < resp.Copies[j].LastUsedUnix })
	return resp, nil
}

// removeCopy deletes a working copy and its side files unless it was used
// since cutoff or a job holds it; it returns why it kept it.
func (d *Daemon) removeCopy(dir string, cutoff time.Time) string {
	d.submitMu.Lock()
	switch {
	case d.inUse(dir):
		d.submitMu.Unlock()
		return "a job is queued or running in it"
	case lastUsed(dir).After(cutoff):
		d.submitMu.Unlock()
		return "it was used since it was listed"
	}
	d.mu.Lock()
	d.pruning[dir] = true
	d.mu.Unlock()
	d.submitMu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.pruning, dir)
		d.mu.Unlock()
	}()
	if err := os.RemoveAll(dir); err != nil {
		return "removing it failed partway, so run prune again: " + err.Error()
	}
	os.Remove(dir + stateSuffix)
	os.Remove(dir + sourceSuffix)
	return ""
}
