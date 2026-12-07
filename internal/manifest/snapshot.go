// Package manifest builds snapshots on the controller: the file set of a
// project, hashed into a manifest of (path, size, mode, SHA-256), with a
// hash cache so that an unchanged file is never read again.
package manifest

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/store"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// denyNames are secret files that never leave the controller, matched
// against each path's last component.
var denyNames = []string{".env*", "*.pfx", "*.pem", "*.p12", "*.key", "id_*", "credentials*.json"}

// denyPaths are matched against the whole relative path.
var denyPaths = []string{".claude/settings.local.json", ".git/**", ".workfarm/**"}

// Denied reports whether rel is on the built-in deny list.
func Denied(rel string) bool {
	base := path.Base(rel)
	for _, g := range denyNames {
		if ok, _ := path.Match(g, base); ok {
			return true
		}
	}
	return project.MatchAny(denyPaths, rel)
}

// Source describes where a snapshot came from, for the run's metadata.
type Source struct {
	Git    bool
	Branch string
	Commit string
	Dirty  bool
}

// FileSet lists the project's files, relative and '/'-separated: from git
// when root is in a work tree (tracked plus untracked-but-not-ignored),
// else from the include and exclude globs. Deny-listed files are dropped;
// a file under a preserve folder is an error.
func FileSet(root string, cfg *project.Config) ([]string, Source, error) {
	var (
		files []string
		src   Source
		err   error
	)
	if isGitRoot(root) {
		files, err = gitFiles(root)
		if err != nil {
			return nil, src, err
		}
		src = gitSource(root)
	} else {
		files, err = walkFiles(root, cfg)
		if err != nil {
			return nil, src, err
		}
	}
	var (
		out       []string
		preserved []string
	)
	for _, f := range files {
		if Denied(f) || project.MatchAny(cfg.Files.Exclude, f) {
			continue
		}
		if cfg.Preserved(f) {
			preserved = append(preserved, f)
			continue
		}
		out = append(out, f)
	}
	if len(preserved) > 0 {
		return nil, src, fmt.Errorf("the file set includes files under preserve folders, which the worker keeps as they are; "+
			"exclude them or change [files].preserve: %s", listSome(preserved))
	}
	sort.Strings(out)
	return out, src, nil
}

func listSome(ps []string) string {
	if len(ps) > 5 {
		return strings.Join(ps[:5], ", ") + fmt.Sprintf(" and %d more", len(ps)-5)
	}
	return strings.Join(ps, ", ")
}

func git(root string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// isGitRoot reports whether root is the top of a git work tree. A project
// nested inside some other repository is treated as a plain folder.
func isGitRoot(root string) bool {
	out, err := git(root, "rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}
	top, err1 := filepath.Abs(strings.TrimSpace(string(out)))
	abs, err2 := filepath.Abs(root)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(filepath.Clean(top), filepath.Clean(abs))
}

func gitFiles(root string) ([]string, error) {
	out, err := git(root, "-c", "core.quotepath=off", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var files []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		files = append(files, p)
	}
	return files, nil
}

func gitSource(root string) Source {
	s := Source{Git: true}
	if out, err := git(root, "rev-parse", "HEAD"); err == nil {
		s.Commit = strings.TrimSpace(string(out))
	}
	if out, err := git(root, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		s.Branch = strings.TrimSpace(string(out))
	}
	if out, err := git(root, "status", "--porcelain", "--untracked-files=normal"); err == nil {
		s.Dirty = len(bytes.TrimSpace(out)) > 0
	}
	return s
}

func walkFiles(root string, cfg *project.Config) ([]string, error) {
	include := cfg.Files.Include
	if len(include) == 0 {
		include = []string{"**"}
	}
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if rel == ".git" || rel == ".workfarm" || cfg.Preserved(rel) || project.MatchAny(cfg.Files.Exclude, rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if project.MatchAny(include, rel) {
			files = append(files, rel)
		}
		return nil
	})
	return files, err
}

// ---- hashing ---------------------------------------------------------------

type cacheKey struct {
	Size  int64
	MTime int64
}

type cacheEntry struct {
	Key  cacheKey
	Hash string
}

// Cache maps paths to their last known (size, mtime) and hash, like git's
// index, so unchanged files are not re-read.
type Cache struct {
	path    string
	mu      sync.Mutex
	entries map[string]cacheEntry
}

// OpenCache loads the cache at file, or starts an empty one.
func OpenCache(file string) *Cache {
	c := &Cache{path: file, entries: map[string]cacheEntry{}}
	if data, err := os.ReadFile(file); err == nil {
		gob.NewDecoder(bytes.NewReader(data)).Decode(&c.entries)
	}
	return c
}

// Save writes the cache back, keeping only the given paths.
func (c *Cache) Save(keep []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	pruned := make(map[string]cacheEntry, len(keep))
	for _, p := range keep {
		if e, ok := c.entries[p]; ok {
			pruned[p] = e
		}
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(pruned); err != nil {
		return err
	}
	return fsutil.WriteAtomic(c.path, buf.Bytes(), 0o644)
}

func (c *Cache) get(p string, k cacheKey) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[p]
	if ok && e.Key == k {
		return e.Hash, true
	}
	return "", false
}

func (c *Cache) put(p string, k cacheKey, h string) {
	c.mu.Lock()
	c.entries[p] = cacheEntry{Key: k, Hash: h}
	c.mu.Unlock()
}

// ErrUnstable lists files that kept changing while they were hashed.
type ErrUnstable struct{ Paths []string }

func (e *ErrUnstable) Error() string {
	return "files kept changing while they were hashed: " + listSome(e.Paths)
}

// ErrUnsupported lists files a snapshot cannot carry (links, devices).
type ErrUnsupported struct{ Paths []string }

func (e *ErrUnsupported) Error() string {
	return "symlinks, junctions and special files are not supported: " + listSome(e.Paths)
}

func statKey(fi fs.FileInfo) cacheKey {
	return cacheKey{Size: fi.Size(), MTime: fi.ModTime().UnixNano()}
}

// Hash builds the manifest of files under root, using cache. A file that
// changes between its hash and the second stat is hashed again, up to three
// tries. Files listed by git but missing on disk (deleted, not committed)
// are left out.
func Hash(root string, files []string, cache *Cache) (*wfpb.Manifest, error) {
	entries := make([]*wfpb.FileEntry, len(files))
	errs := make([]error, len(files))
	var (
		mu          sync.Mutex
		unstable    []string
		unsupported []string
	)
	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < min(8, runtime.NumCPU()); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				e, err := hashOne(root, files[i], cache)
				switch {
				case errors.Is(err, errUnstable):
					mu.Lock()
					unstable = append(unstable, files[i])
					mu.Unlock()
				case errors.Is(err, errUnsupported):
					mu.Lock()
					unsupported = append(unsupported, files[i])
					mu.Unlock()
				case err != nil:
					errs[i] = err
				default:
					entries[i] = e
				}
			}
		}()
	}
	for i := range files {
		work <- i
	}
	close(work)
	wg.Wait()
	if len(unsupported) > 0 {
		sort.Strings(unsupported)
		return nil, &ErrUnsupported{Paths: unsupported}
	}
	if len(unstable) > 0 {
		sort.Strings(unstable)
		return nil, &ErrUnstable{Paths: unstable}
	}
	m := &wfpb.Manifest{}
	for i, e := range entries {
		if errs[i] != nil {
			return nil, errs[i]
		}
		if e != nil {
			m.Files = append(m.Files, e)
		}
	}
	return m, nil
}

var (
	errUnstable    = errors.New("unstable")
	errUnsupported = errors.New("unsupported")
)

func hashOne(root, rel string, cache *Cache) (*wfpb.FileEntry, error) {
	full := filepath.Join(root, filepath.FromSlash(rel))
	for try := 0; try < 3; try++ {
		fi, err := os.Lstat(full)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		if fi.IsDir() {
			// A submodule or nested repository that git lists as one entry.
			return nil, nil
		}
		if !fi.Mode().IsRegular() {
			return nil, errUnsupported
		}
		k := statKey(fi)
		entry := &wfpb.FileEntry{Path: rel, Size: fi.Size(), Mode: uint32(fi.Mode().Perm())}
		if h, ok := cache.get(rel, k); ok {
			entry.Hash = h
			return entry, nil
		}
		h, n, err := store.HashFile(full)
		if err != nil {
			return nil, err
		}
		fi2, err := os.Lstat(full)
		if err != nil {
			return nil, err
		}
		if statKey(fi2) != k || n != k.Size {
			continue
		}
		cache.put(rel, k, h)
		entry.Hash = h
		return entry, nil
	}
	return nil, errUnstable
}

// Hashes lists the distinct hashes in m.
func Hashes(m *wfpb.Manifest) []string {
	seen := make(map[string]bool, len(m.Files))
	var out []string
	for _, f := range m.Files {
		if !seen[f.Hash] {
			seen[f.Hash] = true
			out = append(out, f.Hash)
		}
	}
	return out
}

// Find returns the entry for rel.
func Find(m *wfpb.Manifest, rel string) (*wfpb.FileEntry, bool) {
	for _, f := range m.Files {
		if f.Path == rel {
			return f, true
		}
	}
	return nil, false
}
