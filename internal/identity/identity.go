// Package identity creates and loads the self-signed certificates that the
// controller and the daemon pin to each other, and derives the fingerprints
// and pairing codes shown to people.
package identity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base32"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/darchambault/workfarm/internal/fsutil"
)

// Identity is one side's certificate and key.
type Identity struct {
	Cert        tls.Certificate
	Fingerprint string // hex SHA-256 of the certificate DER
}

// LoadOrCreate loads the certificate pair at dir/name.crt and dir/name.key,
// creating it on first use. commonName only matters on creation.
func LoadOrCreate(dir, name, commonName string) (*Identity, error) {
	crtPath := filepath.Join(dir, name+".crt")
	keyPath := filepath.Join(dir, name+".key")
	if _, err := os.Stat(crtPath); errors.Is(err, os.ErrNotExist) {
		if err := create(crtPath, keyPath, commonName); err != nil {
			return nil, err
		}
	}
	cert, err := tls.LoadX509KeyPair(crtPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load identity %s: %w", crtPath, err)
	}
	return &Identity{Cert: cert, Fingerprint: Fingerprint(cert.Certificate[0])}, nil
}

func create(crtPath, keyPath, commonName string) error {
	// Whoever can read the key can act as this side.
	if err := fsutil.PrivateDir(filepath.Dir(crtPath)); err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    now.Add(-time.Hour),
		// Pinned, never chain-validated: the lifetime only has to outlast use.
		NotAfter:    now.AddDate(100, 0, 0),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:    []string{"workfarm"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := writeAtomic(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return err
	}
	return writeAtomic(crtPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Fingerprint is the hex SHA-256 of a certificate's DER bytes.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// Short is the abbreviated fingerprint used in listings and paths.
func Short(fp string) string {
	if len(fp) > 12 {
		return fp[:12]
	}
	return fp
}

// PairCode is the short code both sides show during pairing. It covers both
// fingerprints, so a machine in the middle, which must present its own
// certificate to each side, makes the two codes differ.
func PairCode(controllerFP, daemonFP string) string {
	sum := sha256.Sum256([]byte("workfarm-pair\x00" + strings.ToLower(controllerFP) + "\x00" + strings.ToLower(daemonFP)))
	s := base32.StdEncoding.EncodeToString(sum[:])[:8]
	return s[:4] + "-" + s[4:]
}

// NormalizeCode lets people type a code in any case, with or without the dash.
func NormalizeCode(code string) string {
	c := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), "-", ""))
	if len(c) != 8 {
		return c
	}
	return c[:4] + "-" + c[4:]
}
