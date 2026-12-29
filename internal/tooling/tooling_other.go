//go:build !windows

package tooling

import (
	"os"
	"path/filepath"
	"runtime"
)

func editorRoots() []string {
	if runtime.GOOS == "darwin" {
		return []string{"/Applications/Unity/Hub/Editor"}
	}
	home, _ := os.UserHomeDir()
	return []string{filepath.Join(home, "Unity", "Hub", "Editor")}
}

func editorPaths(dir string) (exe, data string) {
	if runtime.GOOS == "darwin" {
		app := filepath.Join(dir, "Unity.app", "Contents")
		return filepath.Join(app, "MacOS", "Unity"), app
	}
	return filepath.Join(dir, "Editor", "Unity"), filepath.Join(dir, "Editor", "Data")
}

func unityLicensed() bool {
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		filepath.Join(home, ".local", "share", "unity3d", "Unity", "Unity_lic.ulf"),
		filepath.Join(home, "Library", "Unity", "licenses"),
		"/Library/Application Support/Unity/Unity_lic.ulf",
	} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// toolchains: msvc and the Windows SDK exist only on Windows.
func toolchains() []string { return nil }
