package release

import (
	"errors"
	"strings"
)

// DefaultStoreKey is the name of the release key in the system key store.
const DefaultStoreKey = "workfarm-release"

// OpenSigner opens a release key: "store:<name>" (or "store") is a key in
// the system key store, anything else a key file. Empty means the default
// store key.
func OpenSigner(spec string) (Signer, error) {
	switch {
	case spec == "" || spec == "store":
		spec = "store:" + DefaultStoreKey
	}
	if name, ok := strings.CutPrefix(spec, "store:"); ok {
		k, err := OpenStoreKey(name)
		if errors.Is(err, errKeyNotFound) {
			return nil, errors.New("no release key " + name + " in the system key store: create one with `workfarm release keygen --store`, or give a key file with --key")
		}
		return k, err
	}
	return LoadFileKey(spec)
}
