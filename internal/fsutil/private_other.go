//go:build !windows

package fsutil

import "os"

// PrivateDir makes a folder that only this user can open, or closes one that
// is there.
func PrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}
