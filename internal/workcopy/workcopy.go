// Package workcopy brings a worker's warm working copy to a snapshot.
//
// Materializing is the only step that writes into a working copy, and it
// runs only inside the job's workgate hold. It leaves unchanged files
// completely untouched (mtime included), so MSBuild and Unity keep their
// incremental state; writes changed files through a temporary name and a
// rename, giving them the current time; deletes only files it wrote itself;
// and never touches preserve folders.
package workcopy

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/store"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// written is what materializing recorded about a file it wrote.
type written struct {
	Hash  string
	Size  int64
	MTime int64
}

// state is the working copy's record of the files workfarm wrote.
type state struct {
	Files map[string]written
}

// Copy is one working copy: its folder and the state file beside it.
type Copy struct {
	Dir       string
	StatePath string
}

// New returns the working copy at dir, with its state at dir + ".wfstate".
func New(dir string) Copy {
	return Copy{Dir: dir, StatePath: dir + ".wfstate"}
}

func (c Copy) load() (*state, error) {
	st := &state{Files: map[string]written{}}
	data, err := os.ReadFile(c.StatePath)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	} else if err != nil {
		return nil, err
	}
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(st); err != nil {
		// A damaged state only costs a slower run: every file is checked.
		return &state{Files: map[string]written{}}, nil
	}
	return st, nil
}

func (c Copy) save(st *state) error {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(st); err != nil {
		return err
	}
	return fsutil.WriteAtomic(c.StatePath, buf.Bytes(), 0o644)
}

// Stats reports what one materialize did.
type Stats struct {
	Written   int // files created or rewritten
	Restored  int // of those, files a job had changed since the last run
	Deleted   int // files the previous snapshot held and this one lacks
	Unchanged int
}

func (s Stats) String() string {
	return fmt.Sprintf("%d written (%d restored after a job changed them), %d deleted, %d unchanged",
		s.Written, s.Restored, s.Deleted, s.Unchanged)
}

// Validate checks every path in m before anything is written: each must be
// a clean relative path, outside the preserve folders, and on Windows no
// two may differ only in case.
func Validate(m *wfpb.Manifest, cfg *project.Config) error {
	seen := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		p, err := project.CleanRel(f.Path)
		if err != nil {
			return err
		}
		if p != f.Path {
			return fmt.Errorf("path %q is not in canonical form", f.Path)
		}
		if !store.ValidHash(f.Hash) {
			return fmt.Errorf("path %q has an invalid hash", f.Path)
		}
		if cfg != nil && cfg.Preserved(p) {
			return fmt.Errorf("path %q lies under a preserve folder", p)
		}
		key := p
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			key = strings.ToLower(p)
		}
		if other, ok := seen[key]; ok {
			return fmt.Errorf("paths %q and %q differ only in case, which this worker cannot hold", other, p)
		}
		seen[key] = p
	}
	// A file may not also be a folder of another file ("a" and "a/b").
	for _, f := range m.Files {
		for dir := path.Dir(f.Path); dir != "."; dir = path.Dir(dir) {
			k := dir
			if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
				k = strings.ToLower(dir)
			}
			if _, ok := seen[k]; ok {
				return fmt.Errorf("path %q is both a file and a folder of %q", dir, f.Path)
			}
		}
	}
	return nil
}

// Materialize brings the working copy to m, reading content from st.
// Call it only while the job holds the working copy's workgate resource.
func (c Copy) Materialize(m *wfpb.Manifest, blobs store.Store, cfg *project.Config) (Stats, error) {
	var stats Stats
	if err := Validate(m, cfg); err != nil {
		return stats, err
	}
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		return stats, err
	}
	old, err := c.load()
	if err != nil {
		return stats, err
	}
	next := &state{Files: make(map[string]written, len(m.Files))}
	want := make(map[string]bool, len(m.Files))

	// Save progress even on failure: files already written are recorded, and
	// the stat check below catches anything half-done next time.
	defer func() {
		for p, w := range old.Files {
			if _, ok := next.Files[p]; !ok && !want[p] {
				if _, err := os.Lstat(c.full(p)); err == nil {
					next.Files[p] = w // still on disk, still ours to delete later
				}
			}
		}
		c.save(next)
	}()

	for _, f := range m.Files {
		want[f.Path] = true
		full := c.full(f.Path)
		prev, wrote := old.Files[f.Path]
		if wrote && prev.Hash == f.Hash {
			if fi, err := os.Lstat(full); err == nil && fi.Mode().IsRegular() &&
				fi.Size() == prev.Size && fi.ModTime().UnixNano() == prev.MTime {
				next.Files[f.Path] = prev
				stats.Unchanged++
				continue
			}
			stats.Restored++
		} else if !wrote {
			// A file workfarm did not write, e.g. from an earlier tool or a
			// first run over an existing folder: keep it if identical.
			if fi, err := os.Lstat(full); err == nil && fi.Mode().IsRegular() && fi.Size() == f.Size {
				if h, _, err := store.HashFile(full); err == nil && h == f.Hash {
					next.Files[f.Path] = written{Hash: f.Hash, Size: fi.Size(), MTime: fi.ModTime().UnixNano()}
					stats.Unchanged++
					continue
				}
			}
		}
		w, err := c.writeFile(f, blobs)
		if err != nil {
			return stats, fmt.Errorf("write %s: %w", f.Path, err)
		}
		next.Files[f.Path] = w
		stats.Written++
	}

	var gone []string
	for p := range old.Files {
		if !want[p] {
			gone = append(gone, p)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(gone)))
	for _, p := range gone {
		if cfg != nil && cfg.Preserved(p) {
			continue
		}
		full := c.full(p)
		if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
			return stats, fmt.Errorf("delete %s: %w", p, err)
		}
		delete(old.Files, p)
		stats.Deleted++
		c.removeEmptyParents(p, cfg)
	}
	return stats, nil
}

func (c Copy) full(rel string) string {
	return filepath.Join(c.Dir, filepath.FromSlash(rel))
}

func (c Copy) writeFile(f *wfpb.FileEntry, blobs store.Store) (written, error) {
	full := c.full(f.Path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return written{}, err
	}
	if fi, err := os.Lstat(full); err == nil && fi.IsDir() {
		return written{}, fmt.Errorf("a folder is in the way")
	}
	src, err := blobs.Open(f.Hash)
	if err != nil {
		return written{}, fmt.Errorf("blob %s missing from the store: %w", f.Hash[:12], err)
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(full), ".wf-*.tmp")
	if err != nil {
		return written{}, err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return written{}, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return written{}, err
	}
	mode := fs.FileMode(0o644)
	if f.Mode&0o111 != 0 {
		mode = 0o755
	}
	os.Chmod(tmpName, mode)
	if err := replace(tmpName, full); err != nil {
		os.Remove(tmpName)
		return written{}, err
	}
	fi, err := os.Lstat(full)
	if err != nil {
		return written{}, err
	}
	return written{Hash: f.Hash, Size: fi.Size(), MTime: fi.ModTime().UnixNano()}, nil
}

// replace renames tmp over dst, clearing a read-only flag in the way.
func replace(tmp, dst string) error {
	err := os.Rename(tmp, dst)
	if err != nil && runtime.GOOS == "windows" {
		if fi, serr := os.Lstat(dst); serr == nil && fi.Mode().Perm()&0o200 == 0 {
			os.Chmod(dst, 0o644)
			err = os.Rename(tmp, dst)
		}
	}
	return err
}

func (c Copy) removeEmptyParents(rel string, cfg *project.Config) {
	for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
		if cfg != nil && cfg.Preserved(dir) {
			return
		}
		if err := os.Remove(c.full(dir)); err != nil {
			return // not empty, or gone
		}
	}
}

// CheckDrift finds the files of snapshot m that a job changed or deleted:
// size or mtime differ from what materializing wrote, and so does the
// content. A file rewritten with identical content is adopted with its new
// time, so it is not rewritten for nothing. The next Materialize restores
// every drifted file.
func (c Copy) CheckDrift(m *wfpb.Manifest) ([]string, error) {
	st, err := c.load()
	if err != nil {
		return nil, err
	}
	var drifted []string
	changed := false
	for _, f := range m.Files {
		w, ok := st.Files[f.Path]
		if !ok {
			continue
		}
		fi, err := os.Lstat(c.full(f.Path))
		if err != nil || !fi.Mode().IsRegular() {
			drifted = append(drifted, f.Path)
			continue
		}
		if fi.Size() == w.Size && fi.ModTime().UnixNano() == w.MTime {
			continue
		}
		if fi.Size() == w.Size {
			if h, _, err := store.HashFile(c.full(f.Path)); err == nil && h == w.Hash {
				w.MTime = fi.ModTime().UnixNano()
				st.Files[f.Path] = w
				changed = true
				continue
			}
		}
		drifted = append(drifted, f.Path)
	}
	if changed {
		if err := c.save(st); err != nil {
			return drifted, err
		}
	}
	sort.Strings(drifted)
	return drifted, nil
}
