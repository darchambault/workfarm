package workcopy

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/store"
	"github.com/darchambault/workfarm/internal/wfpb"
)

type fixture struct {
	t     *testing.T
	blobs store.Store
	src   string
}

func newFixture(t *testing.T) *fixture {
	return &fixture{t: t, blobs: store.Store{Dir: t.TempDir()}, src: t.TempDir()}
}

// entry stores content and returns its manifest entry.
func (f *fixture) entry(rel, content string) *wfpb.FileEntry {
	f.t.Helper()
	p := filepath.Join(f.src, filepath.Base(rel)+".src")
	os.WriteFile(p, []byte(content), 0o644)
	h, n, err := f.blobs.AddFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	return &wfpb.FileEntry{Path: rel, Size: n, Hash: h, Mode: 0o644}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func TestMaterialize(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "wc")
	cfg := &project.Config{Files: project.Files{Preserve: []string{"Library/**"}}}
	wc := New(dir)

	m1 := &wfpb.Manifest{Files: []*wfpb.FileEntry{f.entry("a.txt", "a1"), f.entry("d/b.txt", "b1"), f.entry("gone/c.txt", "c1")}}
	st, err := wc.Materialize(m1, f.blobs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if st.Written != 3 {
		t.Fatalf("first: %+v", st)
	}
	// Files workfarm did not write, and a preserve folder.
	os.MkdirAll(filepath.Join(dir, "Library"), 0o755)
	os.WriteFile(filepath.Join(dir, "Library", "cache.bin"), []byte("warm"), 0o644)
	os.WriteFile(filepath.Join(dir, "assetpack.dat"), []byte("installed by hand"), 0o644)
	bInfo, _ := os.Stat(filepath.Join(dir, "d", "b.txt"))

	m2 := &wfpb.Manifest{Files: []*wfpb.FileEntry{f.entry("a.txt", "a2"), f.entry("d/b.txt", "b1")}}
	st, err = wc.Materialize(m2, f.blobs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if st.Written != 1 || st.Deleted != 1 || st.Unchanged != 1 {
		t.Fatalf("second: %+v", st)
	}
	if read(t, filepath.Join(dir, "a.txt")) != "a2" {
		t.Error("a.txt not updated")
	}
	if _, err := os.Stat(filepath.Join(dir, "gone")); !os.IsNotExist(err) {
		t.Error("empty folder of a deleted file remains")
	}
	if read(t, filepath.Join(dir, "Library", "cache.bin")) != "warm" || read(t, filepath.Join(dir, "assetpack.dat")) != "installed by hand" {
		t.Error("materialize touched files it did not write")
	}
	bInfo2, _ := os.Stat(filepath.Join(dir, "d", "b.txt"))
	if !bInfo.ModTime().Equal(bInfo2.ModTime()) {
		t.Error("unchanged file was rewritten")
	}

	// A job edits a tracked file: it is reported as drifted, and the next
	// materialize restores it. Rewriting identical content is not drift.
	os.WriteFile(filepath.Join(dir, "d", "b.txt"), []byte("job wrote this"), 0o644)
	if d, err := wc.CheckDrift(m2); err != nil || len(d) != 1 || d[0] != "d/b.txt" {
		t.Fatalf("drift = %v, %v", d, err)
	}
	st, err = wc.Materialize(m2, f.blobs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if st.Restored != 1 || read(t, filepath.Join(dir, "d", "b.txt")) != "b1" {
		t.Fatalf("drift not restored: %+v", st)
	}

	// A job deletes a tracked file: also restored.
	os.Remove(filepath.Join(dir, "a.txt"))
	if st, _ = wc.Materialize(m2, f.blobs, cfg); st.Restored != 1 || read(t, filepath.Join(dir, "a.txt")) != "a2" {
		t.Fatalf("deleted file not restored: %+v", st)
	}
}

func TestFirstRunKeepsIdenticalFiles(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("same"), 0o644)
	before, _ := os.Stat(filepath.Join(dir, "a.txt"))
	st, err := New(dir).Materialize(&wfpb.Manifest{Files: []*wfpb.FileEntry{f.entry("a.txt", "same")}}, f.blobs, nil)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(filepath.Join(dir, "a.txt"))
	if st.Unchanged != 1 || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("identical file rewritten: %+v", st)
	}
}

func TestValidate(t *testing.T) {
	h := "0000000000000000000000000000000000000000000000000000000000000000"
	e := func(p string) *wfpb.FileEntry { return &wfpb.FileEntry{Path: p, Hash: h} }
	cfg := &project.Config{Files: project.Files{Preserve: []string{"Library/**"}}}
	bad := map[string][]*wfpb.FileEntry{
		"escape":         {e("../x")},
		"absolute":       {e("/x")},
		"file as folder": {e("a"), e("a/b")},
		"preserve":       {e("Library/x")},
		"bad hash":       {{Path: "x", Hash: "zz"}},
	}
	if runtime.GOOS == "windows" {
		bad["case"] = []*wfpb.FileEntry{e("A.txt"), e("a.txt")}
	}
	for name, files := range bad {
		if err := Validate(&wfpb.Manifest{Files: files}, cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := Validate(&wfpb.Manifest{Files: []*wfpb.FileEntry{e("a/b"), e("a/c")}}, cfg); err != nil {
		t.Error(err)
	}
}
