//go:build !windows

package release

import (
	"crypto/ecdsa"
	"errors"
)

// Signing through a system key store is Windows-only for now; elsewhere use
// a key file. Daemons on every system verify either kind the same way.
var errNoStore = errors.New("the system key store is supported on Windows only; use a key file (release keygen <file>)")

var errKeyNotFound = errNoStore

type StoreKey struct{ Name string }

func CreateStoreKey(name string, protect bool) (*StoreKey, error) { return nil, errNoStore }
func OpenStoreKey(name string) (*StoreKey, error)                 { return nil, errNoStore }
func DeleteStoreKey(name string) error                            { return errNoStore }
func (k *StoreKey) Public() *ecdsa.PublicKey                      { return nil }
func (k *StoreKey) Sign(digest []byte) ([]byte, error)            { return nil, errNoStore }

const StoreSupported = false
