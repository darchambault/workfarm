// Package home locates workfarm's data folders.
package home

import (
	"os"
	"path/filepath"
)

// Root is the data folder: $WORKFARM_HOME, else %LOCALAPPDATA%\workfarm on
// Windows (the user cache dir elsewhere).
func Root() (string, error) {
	if h := os.Getenv("WORKFARM_HOME"); h != "" {
		return filepath.Abs(h)
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "workfarm"), nil
}

// Controller is the controller's folder under root: its identity, the hosts
// it has paired with, its hash cache and its store.
func Controller(root string) string { return filepath.Join(root, "controller") }

// Daemon is the daemon's folder under root: its identity, pinned
// controllers, store, working copies and jobs.
func Daemon(root string) string { return filepath.Join(root, "daemon") }

// Dispatcher is the dispatcher's folder under root: its queue and the address
// it answers on.
func Dispatcher(root string) string { return filepath.Join(root, "dispatcher") }

// Runner is the folder of this machine's own runner under root: its jobs,
// their logs and the address it answers on.
func Runner(root string) string { return filepath.Join(root, "runner") }
