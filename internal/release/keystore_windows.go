package release

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The Windows key store (CNG, Microsoft Software Key Storage Provider) keeps
// the release key non-exportable, and with a protected key Windows asks for
// confirmation in a dialog every time it signs: an agent can build a release,
// but only a person at the controller publishes one. The signatures are
// plain ECDSA P-256, which every daemon verifies the same way on any system.

var (
	ncrypt                  = windows.NewLazySystemDLL("ncrypt.dll")
	procOpenStorageProvider = ncrypt.NewProc("NCryptOpenStorageProvider")
	procCreatePersistedKey  = ncrypt.NewProc("NCryptCreatePersistedKey")
	procOpenKey             = ncrypt.NewProc("NCryptOpenKey")
	procSetProperty         = ncrypt.NewProc("NCryptSetProperty")
	procFinalizeKey         = ncrypt.NewProc("NCryptFinalizeKey")
	procExportKey           = ncrypt.NewProc("NCryptExportKey")
	procSignHash            = ncrypt.NewProc("NCryptSignHash")
	procDeleteKey           = ncrypt.NewProc("NCryptDeleteKey")
	procFreeObject          = ncrypt.NewProc("NCryptFreeObject")
	errKeyNotFound          = errors.New("no such key in the Windows key store")
)

const (
	nteBadKeyset        = 0x80090016
	nteExists           = 0x8009000F
	ncryptPersistFlag   = 0x80000000
	ncryptUIProtectFlag = 0x1
	eccP256PublicMagic  = 0x31534345 // BCRYPT_ECDSA_PUBLIC_P256_MAGIC "ECS1"
)

type uiPolicy struct {
	version      uint32
	flags        uint32
	creatorTitle *uint16
	friendlyName *uint16
	description  *uint16
}

func call(p *windows.LazyProc, args ...uintptr) error {
	r, _, _ := p.Call(args...)
	if r != 0 {
		if r == nteBadKeyset {
			return errKeyNotFound
		}
		return fmt.Errorf("%s: %w", p.Name, syscall.Errno(r))
	}
	return nil
}

func provider() (uintptr, error) {
	var h uintptr
	name, _ := windows.UTF16PtrFromString("Microsoft Software Key Storage Provider")
	if err := call(procOpenStorageProvider, uintptr(unsafe.Pointer(&h)), uintptr(unsafe.Pointer(name)), 0); err != nil {
		return 0, err
	}
	return h, nil
}

func free(h uintptr) { procFreeObject.Call(h) }

// StoreKey is a release key in the Windows key store.
type StoreKey struct {
	Name string
	pub  *ecdsa.PublicKey
}

// CreateStoreKey creates a non-exportable ECDSA P-256 key named name.
// protect asks Windows to confirm every use in a dialog; tests pass false.
func CreateStoreKey(name string, protect bool) (*StoreKey, error) {
	prov, err := provider()
	if err != nil {
		return nil, err
	}
	defer free(prov)
	alg, _ := windows.UTF16PtrFromString("ECDSA_P256")
	kn, _ := windows.UTF16PtrFromString(name)
	var h uintptr
	r, _, _ := procCreatePersistedKey.Call(prov, uintptr(unsafe.Pointer(&h)), uintptr(unsafe.Pointer(alg)), uintptr(unsafe.Pointer(kn)), 0, 0)
	if r == nteExists {
		return nil, fmt.Errorf("the Windows key store already has a key named %q", name)
	} else if r != 0 {
		return nil, fmt.Errorf("NCryptCreatePersistedKey: %w", syscall.Errno(r))
	}
	defer free(h)
	if protect {
		title, _ := windows.UTF16PtrFromString("workfarm release key")
		friendly, _ := windows.UTF16PtrFromString("workfarm release key")
		desc, _ := windows.UTF16PtrFromString("Signs workfarm releases that workers install. Allow only a release you started.")
		pol := uiPolicy{version: 1, flags: ncryptUIProtectFlag, creatorTitle: title, friendlyName: friendly, description: desc}
		prop, _ := windows.UTF16PtrFromString("UI Policy")
		if err := call(procSetProperty, h, uintptr(unsafe.Pointer(prop)), uintptr(unsafe.Pointer(&pol)), unsafe.Sizeof(pol), ncryptPersistFlag); err != nil {
			return nil, err
		}
	}
	// The export policy stays at its default: the private key cannot leave
	// the store.
	if err := call(procFinalizeKey, h, 0); err != nil {
		return nil, err
	}
	pub, err := exportPublic(h)
	if err != nil {
		return nil, err
	}
	return &StoreKey{Name: name, pub: pub}, nil
}

// OpenStoreKey opens a key CreateStoreKey made.
func OpenStoreKey(name string) (*StoreKey, error) {
	h, prov, err := openKey(name)
	if err != nil {
		return nil, err
	}
	defer free(prov)
	defer free(h)
	pub, err := exportPublic(h)
	if err != nil {
		return nil, err
	}
	return &StoreKey{Name: name, pub: pub}, nil
}

// DeleteStoreKey removes a key from the store.
func DeleteStoreKey(name string) error {
	h, prov, err := openKey(name)
	if err != nil {
		return err
	}
	defer free(prov)
	return call(procDeleteKey, h, 0) // frees h
}

func openKey(name string) (h, prov uintptr, err error) {
	prov, err = provider()
	if err != nil {
		return 0, 0, err
	}
	kn, _ := windows.UTF16PtrFromString(name)
	if err := call(procOpenKey, prov, uintptr(unsafe.Pointer(&h)), uintptr(unsafe.Pointer(kn)), 0, 0); err != nil {
		free(prov)
		return 0, 0, err
	}
	return h, prov, nil
}

func exportPublic(h uintptr) (*ecdsa.PublicKey, error) {
	blobType, _ := windows.UTF16PtrFromString("ECCPUBLICBLOB")
	buf := make([]byte, 128)
	var n uint32
	if err := call(procExportKey, h, 0, uintptr(unsafe.Pointer(blobType)), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n)), 0); err != nil {
		return nil, err
	}
	buf = buf[:n]
	if len(buf) != 8+64 || binary.LittleEndian.Uint32(buf) != eccP256PublicMagic || binary.LittleEndian.Uint32(buf[4:]) != 32 {
		return nil, errors.New("the key store returned an unexpected public key")
	}
	return &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(buf[8:40]), Y: new(big.Int).SetBytes(buf[40:72])}, nil
}

func (k *StoreKey) Public() *ecdsa.PublicKey { return k.pub }

// Sign signs a SHA-256 digest. For a protected key Windows shows its
// confirmation dialog first; declining it fails the signature.
func (k *StoreKey) Sign(digest []byte) ([]byte, error) {
	h, prov, err := openKey(k.Name)
	if err != nil {
		return nil, err
	}
	defer free(prov)
	defer free(h)
	sig := make([]byte, 64)
	var n uint32
	if err := call(procSignHash, h, 0, uintptr(unsafe.Pointer(&digest[0])), uintptr(len(digest)),
		uintptr(unsafe.Pointer(&sig[0])), uintptr(len(sig)), uintptr(unsafe.Pointer(&n)), 0); err != nil {
		return nil, fmt.Errorf("the Windows key store did not sign (declined?): %w", err)
	}
	if n != 64 {
		return nil, errors.New("the key store returned an unexpected signature")
	}
	// CNG gives r||s; daemons verify the usual ASN.1 form.
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	return asn1.Marshal(struct{ R, S *big.Int }{r, s})
}

// StoreSupported reports whether this system has a key store workfarm can
// sign with.
const StoreSupported = true
