package manifest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/darchambault/workfarm/internal/project"
)

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDenied(t *testing.T) {
	for p, want := range map[string]bool{
		".env":                        true,
		"config/.env.local":           true,
		"certs/site.pfx":              true,
		"keys/id_ed25519":             true,
		"credentials-prod.json":       true,
		".claude/settings.local.json": true,
		".git/config":                 true,
		".workfarm/results/x":         true,
		"src/environment.cs":          false,
		".claude/settings.json":       false,
	} {
		if Denied(p) != want {
			t.Errorf("Denied(%q) = %v", p, !want)
		}
	}
}

func TestFileSetWithoutGit(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.txt", "a")
	write(t, root, "Library/big.bin", "x")
	write(t, root, "skip/y", "y")
	write(t, root, ".env", "s")
	cfg := &project.Config{Files: project.Files{Exclude: []string{"skip/**"}, Preserve: []string{"Library/**"}}}
	files, src, err := FileSet(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if src.Git || strings.Join(files, ",") != "a.txt" {
		t.Fatalf("files %v git %v", files, src.Git)
	}
}

func TestFileSetRefusesPreservedFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	if b, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	write(t, root, "a.txt", "a")
	write(t, root, "Library/tracked.asset", "x")
	cfg := &project.Config{Files: project.Files{Preserve: []string{"Library/**"}}}
	if _, _, err := FileSet(root, cfg); err == nil || !strings.Contains(err.Error(), "Library/tracked.asset") {
		t.Fatalf("want a refusal naming the preserved file, got %v", err)
	}
}

func TestHashUsesCache(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.txt", "alpha")
	cache := OpenCache(filepath.Join(t.TempDir(), "c.gob"))
	m1, err := Hash(root, []string{"a.txt", "missing.txt"}, cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(m1.Files) != 1 {
		t.Fatalf("missing file not skipped: %v", m1.Files)
	}
	// Poison the cache entry: an unchanged (size, mtime) must be trusted.
	for k, e := range cache.entries {
		e.Hash = strings.Repeat("ab", 32)
		cache.entries[k] = e
	}
	m2, _ := Hash(root, []string{"a.txt"}, cache)
	if m2.Files[0].Hash != strings.Repeat("ab", 32) {
		t.Fatal("cache was not used for an unchanged file")
	}
}
