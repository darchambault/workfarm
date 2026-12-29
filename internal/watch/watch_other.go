//go:build !windows

package watch

import (
	"context"
	"io/fs"
	"path/filepath"
	"time"
)

// start polls: every two seconds it compares the tree's sizes and modified
// times with the last look. Skipped folders are not walked.
func start(ctx context.Context, root string, notify func(rel string), done func()) error {
	type stamp struct {
		size int64
		mod  time.Time
	}
	scan := func() map[string]stamp {
		m := map[string]stamp{}
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if rel == ".git" || rel == ".workfarm" {
					return filepath.SkipDir
				}
				return nil
			}
			if fi, err := d.Info(); err == nil {
				m[rel] = stamp{fi.Size(), fi.ModTime()}
			}
			return nil
		})
		return m
	}
	last := scan()
	go func() {
		defer done()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			now := scan()
			for p, s := range now {
				if last[p] != s {
					notify(p)
				}
			}
			for p := range last {
				if _, ok := now[p]; !ok {
					notify(p)
				}
			}
			last = now
		}
	}()
	return nil
}
