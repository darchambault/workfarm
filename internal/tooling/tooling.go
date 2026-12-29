// Package tooling finds what a worker has for jobs that need more than a
// shell: Unity editors and their build-target modules, a Unity licence for
// this user, and C++ toolchains. The daemon reports it in its status and its
// mDNS record, and checks allowlist requirements against it.
package tooling

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Unity is one installed editor.
type Unity struct {
	Version string
	Path    string   // the editor executable
	Modules []string // build targets, e.g. windows-mono, windows-il2cpp
}

// Tools is what Detect found.
type Tools struct {
	Unity         []Unity
	UnityLicensed bool
	Toolchains    []string // msvc, windows-sdk
}

var (
	mu       sync.Mutex
	cached   Tools
	cachedAt time.Time
)

// Detect looks for editors, licence and toolchains, at most once a minute.
func Detect() Tools {
	mu.Lock()
	defer mu.Unlock()
	if time.Since(cachedAt) < time.Minute {
		return cached
	}
	t := Tools{UnityLicensed: unityLicensed()}
	seen := map[string]bool{}
	for _, root := range editorRoots() {
		ents, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if !e.IsDir() || seen[e.Name()] {
				continue
			}
			exe, data := editorPaths(filepath.Join(root, e.Name()))
			if _, err := os.Stat(exe); err != nil {
				continue
			}
			seen[e.Name()] = true
			t.Unity = append(t.Unity, Unity{Version: e.Name(), Path: exe, Modules: modules(filepath.Join(data, "PlaybackEngines"))})
		}
	}
	sort.Slice(t.Unity, func(i, j int) bool { return t.Unity[i].Version > t.Unity[j].Version })
	t.Toolchains = toolchains()
	cached, cachedAt = t, time.Now()
	return t
}

// engines maps a PlaybackEngines folder (lower case) to its module name
// stem; standalone targets split into -mono and -il2cpp by their variations.
var engines = map[string]string{
	"windowsstandalonesupport": "windows",
	"linuxstandalonesupport":   "linux",
	"macstandalonesupport":     "mac",
	"androidplayer":            "android",
	"iossupport":               "ios",
	"webglsupport":             "webgl",
}

func modules(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		stem, ok := engines[strings.ToLower(e.Name())]
		if !ok || !e.IsDir() {
			continue
		}
		switch stem {
		case "windows", "linux", "mac":
			vars, _ := os.ReadDir(filepath.Join(dir, e.Name(), "Variations"))
			mono, il2cpp := false, false
			for _, v := range vars {
				n := strings.ToLower(v.Name())
				mono = mono || strings.HasSuffix(n, "_mono")
				il2cpp = il2cpp || strings.HasSuffix(n, "_il2cpp")
			}
			if mono {
				out = append(out, stem+"-mono")
			}
			if il2cpp {
				out = append(out, stem+"-il2cpp")
			}
		default:
			out = append(out, stem)
		}
	}
	sort.Strings(out)
	return out
}

// Versions lists the editor versions found.
func (t Tools) Versions() []string {
	var out []string
	for _, u := range t.Unity {
		out = append(out, u.Version)
	}
	return out
}
