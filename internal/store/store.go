// Package store is the content-addressed blob store both sides keep: one
// file per SHA-256, written once and verified on arrival.
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Store is a folder of blobs named by their hex SHA-256.
type Store struct{ Dir string }

// ValidHash reports whether h looks like a hex SHA-256.
func ValidHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Path is where the blob h lives.
func (s Store) Path(h string) string {
	return filepath.Join(s.Dir, h[:2], h)
}

// Has reports whether the blob h is present.
func (s Store) Has(h string) bool {
	if !ValidHash(h) {
		return false
	}
	_, err := os.Stat(s.Path(h))
	return err == nil
}

// Missing returns the hashes in hs that the store lacks, without duplicates.
func (s Store) Missing(hs []string) []string {
	seen := make(map[string]bool, len(hs))
	var out []string
	for _, h := range hs {
		if seen[h] {
			continue
		}
		seen[h] = true
		if !s.Has(h) {
			out = append(out, h)
		}
	}
	return out
}

// Open opens the blob h for reading.
func (s Store) Open(h string) (*os.File, error) {
	if !ValidHash(h) {
		return nil, fmt.Errorf("invalid hash %q", h)
	}
	return os.Open(s.Path(h))
}

// Writer receives one blob. Commit checks the hash and moves it into place;
// Abort discards it.
type Writer struct {
	s    Store
	want string
	f    *os.File
	h    hashWriter
	done bool
}

type hashWriter interface {
	io.Writer
	Sum([]byte) []byte
}

// Create starts receiving the blob that should hash to want.
func (s Store) Create(want string) (*Writer, error) {
	if !ValidHash(want) {
		return nil, fmt.Errorf("invalid hash %q", want)
	}
	dir := filepath.Join(s.Dir, want[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "."+want[:16]+".*.tmp")
	if err != nil {
		return nil, err
	}
	return &Writer{s: s, want: want, f: f, h: sha256.New()}, nil
}

func (w *Writer) Write(p []byte) (int, error) {
	w.h.Write(p)
	return w.f.Write(p)
}

// ErrHashMismatch means a blob's content did not match its name.
var ErrHashMismatch = errors.New("blob content does not match its hash")

// Commit verifies the content and publishes the blob.
func (w *Writer) Commit() error {
	if w.done {
		return nil
	}
	w.done = true
	name := w.f.Name()
	if err := w.f.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if got := hex.EncodeToString(w.h.Sum(nil)); got != w.want {
		os.Remove(name)
		return fmt.Errorf("%w: expected %s, got %s", ErrHashMismatch, w.want[:12], got[:12])
	}
	if err := os.Rename(name, w.s.Path(w.want)); err != nil {
		os.Remove(name)
		// Another writer may have published the same blob first.
		if w.s.Has(w.want) {
			return nil
		}
		return err
	}
	return nil
}

// Abort discards a partial blob.
func (w *Writer) Abort() {
	if w.done {
		return
	}
	w.done = true
	name := w.f.Name()
	w.f.Close()
	os.Remove(name)
}

// AddFile copies the file at path into the store and returns its hash and
// size. A file already present is not copied again.
func (s Store) AddFile(path string) (string, int64, error) {
	h, size, err := HashFile(path)
	if err != nil {
		return "", 0, err
	}
	if s.Has(h) {
		return h, size, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	w, err := s.Create(h)
	if err != nil {
		return "", 0, err
	}
	if _, err := io.Copy(w, f); err != nil {
		w.Abort()
		return "", 0, err
	}
	if err := w.Commit(); err != nil {
		if errors.Is(err, ErrHashMismatch) {
			return "", 0, fmt.Errorf("%s changed while it was being stored", path)
		}
		return "", 0, err
	}
	return h, size, nil
}

// HashFile returns the hex SHA-256 and size of the file at path.
func HashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// CleanTemp removes partial blobs left by an interrupted transfer.
func (s Store) CleanTemp() {
	filepath.WalkDir(s.Dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".tmp") {
			os.Remove(p)
		}
		return nil
	})
}
