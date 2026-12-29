package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/darchambault/workfarm/internal/version"
)

// Signed is a release on disk: its manifest, the signed bytes, the
// signature and the binary's path.
type Signed struct {
	Manifest Manifest
	Doc, Sig []byte
	Path     string // the binary
}

// Store keeps the controller's signed releases, one folder each:
// <dir>/<kind>-<version>-<os>-<arch>/{manifest.json, manifest.sig, binary}.
type Store struct{ Dir string }

func folder(m Manifest) string {
	return fmt.Sprintf("%s-%s-%s-%s", m.Kind, m.Version, m.OS, m.Arch)
}

// Add signs binary as a release and keeps a copy. m's hash and size are
// filled in from the file.
func (s Store) Add(signer Signer, m Manifest, binary string) (Signed, error) {
	sum, size, err := HashFile(binary)
	if err != nil {
		return Signed{}, err
	}
	m.SHA256, m.Size = sum, size
	if m.Created.IsZero() {
		m.Created = time.Now().UTC().Truncate(time.Second)
	}
	doc, sig, err := SignManifest(signer, m)
	if err != nil {
		return Signed{}, err
	}
	dir := filepath.Join(s.Dir, folder(m))
	if _, err := os.Stat(dir); err == nil {
		return Signed{}, fmt.Errorf("release %s %s for %s/%s already exists; give a higher version", m.Kind, m.Version, m.OS, m.Arch)
	}
	tmp := dir + ".tmp"
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return Signed{}, err
	}
	dst := filepath.Join(tmp, Binary(m.Kind, m.OS))
	if err := copyFile(binary, dst); err != nil {
		return Signed{}, err
	}
	if err := os.WriteFile(filepath.Join(tmp, "manifest.json"), doc, 0o644); err != nil {
		return Signed{}, err
	}
	if err := os.WriteFile(filepath.Join(tmp, "manifest.sig"), sig, 0o644); err != nil {
		return Signed{}, err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return Signed{}, err
	}
	return Signed{Manifest: m, Doc: doc, Sig: sig, Path: filepath.Join(dir, Binary(m.Kind, m.OS))}, nil
}

// List returns every release, newest first within each kind.
func (s Store) List() ([]Signed, error) {
	ents, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Signed
	for _, e := range ents {
		if !e.IsDir() || filepath.Ext(e.Name()) == ".tmp" {
			continue
		}
		dir := filepath.Join(s.Dir, e.Name())
		doc, err1 := os.ReadFile(filepath.Join(dir, "manifest.json"))
		sig, err2 := os.ReadFile(filepath.Join(dir, "manifest.sig"))
		if err1 != nil || err2 != nil {
			continue
		}
		var m Manifest
		if err := json.Unmarshal(doc, &m); err != nil {
			continue
		}
		out = append(out, Signed{Manifest: m, Doc: doc, Sig: sig, Path: filepath.Join(dir, Binary(m.Kind, m.OS))})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Manifest, out[j].Manifest
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return version.Compare(a.Version, b.Version) > 0
	})
	return out, nil
}

// Latest is the newest release of kind for a platform.
func (s Store) Latest(kind, goos, arch string) (Signed, bool) {
	all, _ := s.List()
	for _, r := range all {
		if r.Manifest.Kind == kind && r.Manifest.OS == goos && r.Manifest.Arch == arch {
			return r, true
		}
	}
	return Signed{}, false
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
