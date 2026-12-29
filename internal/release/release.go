// Package release signs and checks workfarm releases: a binary plus a
// manifest naming its version, protocol range, platform and SHA-256, signed
// with an ECDSA P-256 release key that is separate from every pairing
// certificate. A daemon installs only what that key signed.
package release

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/darchambault/workfarm/internal/version"
)

// Kinds of release.
const (
	KindDaemon   = "daemon"   // workfarm.exe: controller CLI and daemon
	KindLauncher = "launcher" // workfarm-launcher.exe
	KindRollback = "rollback" // a signed instruction, not a binary
)

// Manifest describes one signed binary.
type Manifest struct {
	Kind        string    `json:"kind"`
	Version     string    `json:"version"`
	ProtocolMin uint32    `json:"protocol_min,omitempty"`
	ProtocolMax uint32    `json:"protocol_max,omitempty"`
	OS          string    `json:"os"`
	Arch        string    `json:"arch"`
	SHA256      string    `json:"sha256"`
	Size        int64     `json:"size"`
	Created     time.Time `json:"created"`
}

// Rollback is a signed instruction to go back to an earlier version on one
// daemon. It is the only way a daemon goes to a lower version.
type Rollback struct {
	Kind     string    `json:"kind"` // KindRollback
	DaemonID string    `json:"daemon_id"`
	Target   string    `json:"target"`
	Reason   string    `json:"reason,omitempty"`
	Issued   time.Time `json:"issued"`
}

// RollbackMaxAge bounds how old a rollback instruction may be, so one seen
// on the wire cannot be replayed later.
const RollbackMaxAge = time.Hour

// Binary is the file name a kind of release installs as.
func Binary(kind, goos string) string {
	name := "workfarm"
	if kind == KindLauncher {
		name = "workfarm-launcher"
	}
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// Signer signs release digests.
type Signer interface {
	Public() *ecdsa.PublicKey
	Sign(digest []byte) ([]byte, error)
}

// domain separates what a release key signs, so a signature over one kind
// of document can never pass as another.
func digest(domain string, doc []byte) []byte {
	h := sha256.New()
	io.WriteString(h, "workfarm "+domain+" v1\n")
	h.Write(doc)
	return h.Sum(nil)
}

// SignManifest signs a manifest; it returns the exact bytes signed.
func SignManifest(s Signer, m Manifest) (doc, sig []byte, err error) {
	if !version.IsRelease(m.Version) {
		return nil, nil, fmt.Errorf("release version %q is not MAJOR.MINOR.PATCH", m.Version)
	}
	if m.Kind != KindDaemon && m.Kind != KindLauncher {
		return nil, nil, fmt.Errorf("unknown release kind %q", m.Kind)
	}
	doc, err = json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	sig, err = s.Sign(digest("release", doc))
	return doc, sig, err
}

// VerifyManifest checks a manifest's signature and parses it.
func VerifyManifest(pub *ecdsa.PublicKey, doc, sig []byte) (Manifest, error) {
	var m Manifest
	if pub == nil {
		return m, errors.New("no release key is set on this worker")
	}
	if !ecdsa.VerifyASN1(pub, digest("release", doc), sig) {
		return m, errors.New("the release is not signed by this worker's release key")
	}
	if err := json.Unmarshal(doc, &m); err != nil {
		return m, fmt.Errorf("release manifest: %w", err)
	}
	if m.Kind != KindDaemon && m.Kind != KindLauncher {
		return m, fmt.Errorf("unknown release kind %q", m.Kind)
	}
	if !version.IsRelease(m.Version) {
		return m, fmt.Errorf("release version %q is not MAJOR.MINOR.PATCH", m.Version)
	}
	if len(m.SHA256) != 64 || m.Size <= 0 {
		return m, errors.New("release manifest has no hash or size")
	}
	return m, nil
}

// SignRollback signs a rollback instruction.
func SignRollback(s Signer, r Rollback) (doc, sig []byte, err error) {
	r.Kind = KindRollback
	doc, err = json.Marshal(r)
	if err != nil {
		return nil, nil, err
	}
	sig, err = s.Sign(digest("rollback", doc))
	return doc, sig, err
}

// VerifyRollback checks a rollback instruction for daemonID.
func VerifyRollback(pub *ecdsa.PublicKey, daemonID string, doc, sig []byte, now time.Time) (Rollback, error) {
	var r Rollback
	if pub == nil {
		return r, errors.New("no release key is set on this worker")
	}
	if !ecdsa.VerifyASN1(pub, digest("rollback", doc), sig) {
		return r, errors.New("the rollback is not signed by this worker's release key")
	}
	if err := json.Unmarshal(doc, &r); err != nil || r.Kind != KindRollback {
		return r, errors.New("not a rollback instruction")
	}
	if r.DaemonID != daemonID {
		return r, errors.New("the rollback names another worker")
	}
	if now.Sub(r.Issued) > RollbackMaxAge || r.Issued.Sub(now) > 5*time.Minute {
		return r, errors.New("the rollback instruction has expired; issue a new one")
	}
	if !version.IsRelease(r.Target) {
		return r, fmt.Errorf("rollback target %q is not a release version", r.Target)
	}
	return r, nil
}

// ---- keys --------------------------------------------------------------------

// FileKey is a release key kept in a PEM file. It suits tests and unattended
// setups; the file must be kept off workers.
type FileKey struct{ k *ecdsa.PrivateKey }

func (f FileKey) Public() *ecdsa.PublicKey { return &f.k.PublicKey }

func (f FileKey) Sign(d []byte) ([]byte, error) { return ecdsa.SignASN1(rand.Reader, f.k, d) }

// NewFileKey creates a key, writes it to path (0600, refusing to overwrite)
// and its public half to path + ".pub".
func NewFileKey(path string) (FileKey, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return FileKey{}, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return FileKey{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return FileKey{}, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return FileKey{}, err
	}
	if err := pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: der}); err != nil {
		f.Close()
		return FileKey{}, err
	}
	if err := f.Close(); err != nil {
		return FileKey{}, err
	}
	key := FileKey{k}
	return key, WritePublic(path+".pub", key.Public())
}

// LoadFileKey reads a key NewFileKey wrote.
func LoadFileKey(path string) (FileKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return FileKey{}, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PRIVATE KEY" {
		return FileKey{}, fmt.Errorf("%s: not a PEM private key", path)
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return FileKey{}, err
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok || ek.Curve != elliptic.P256() {
		return FileKey{}, fmt.Errorf("%s: not an ECDSA P-256 key", path)
	}
	return FileKey{ek}, nil
}

// WritePublic writes a public key as PEM.
func WritePublic(path string, pub *ecdsa.PublicKey) error {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return err
	}
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o644)
}

// ParsePublic reads a PEM public key.
func ParsePublic(b []byte) (*ecdsa.PublicKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PUBLIC KEY" {
		return nil, errors.New("not a PEM public key")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(*ecdsa.PublicKey)
	if !ok || ek.Curve != elliptic.P256() {
		return nil, errors.New("not an ECDSA P-256 public key")
	}
	return ek, nil
}

// LoadPublic reads a PEM public key file; a missing file gives nil, nil.
func LoadPublic(path string) (*ecdsa.PublicKey, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k, err := ParsePublic(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return k, nil
}

// KeyID names a public key: the first 12 hex digits of the SHA-256 of its
// DER encoding.
func KeyID(pub *ecdsa.PublicKey) string {
	if pub == nil {
		return ""
	}
	der, _ := x509.MarshalPKIXPublicKey(pub)
	s := sha256.Sum256(der)
	return hex.EncodeToString(s[:6])
}

// HashFile returns a file's SHA-256 and size.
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
