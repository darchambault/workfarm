// Package project reads workfarm.toml, the file at a project's root that
// declares its file set, the folders to keep, the prepare hook, the allowed
// commands and the results to bring back.
package project

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/bmatcuk/doublestar/v4"
)

// FileName is the configuration file at a project's root.
const FileName = "workfarm.toml"

// Config is a parsed workfarm.toml.
type Config struct {
	Files   Files   `toml:"files"`
	Prepare Prepare `toml:"prepare"`
	Outputs Outputs `toml:"outputs"`
	Allow   []Allow `toml:"allow"`
	Local   Local   `toml:"local"`
}

// Local controls running an allowed command on the controller itself
// (--host local, or --host auto choosing it).
type Local struct {
	// Resource is the workgate resource that serializes heavy work in this
	// folder; the default is the folder's full path, lower-cased, with
	// every run of characters outside [a-z0-9] turned into one hyphen.
	Resource string `toml:"resource"`
	// Auto false keeps --host auto from choosing this machine.
	Auto *bool `toml:"auto"`
}

// LocalResource is the workgate resource for running in root itself.
func (c *Config) LocalResource(root string) string {
	if c.Local.Resource != "" {
		return c.Local.Resource
	}
	full := strings.ToLower(strings.TrimRight(filepath.Clean(root), `\/`))
	slug := strings.Trim(nonSlug.ReplaceAllString(full, "-"), "-")
	if len(slug) > 64 {
		slug = strings.TrimLeft(slug[len(slug)-64:], "-")
	}
	return slug
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Files refines the file set.
type Files struct {
	// Include applies only without git; the default is everything.
	Include []string `toml:"include"`
	Exclude []string `toml:"exclude"`
	// Preserve names folders the worker keeps between runs (build output,
	// Unity Library). They never enter a snapshot and are never touched by
	// materializing.
	Preserve []string `toml:"preserve"`
}

// Prepare is the hook run inside the workgate hold, after materializing and
// before the command.
type Prepare struct {
	Command []string `toml:"command"`
}

// Outputs controls kept results.
type Outputs struct {
	Keep int `toml:"keep"`
}

// Requires lists what a worker must have. unity is an editor version, a
// version prefix ("6000.7"), or "project" for the one the project's
// ProjectVersion.txt names; unity_modules are build targets (windows-mono,
// windows-il2cpp, linux-mono, ...); toolchains are msvc and windows-sdk.
type Requires struct {
	Unity        string   `toml:"unity"`
	UnityModules []string `toml:"unity_modules"`
	Toolchains   []string `toml:"toolchains"`
	GPU          bool     `toml:"gpu"`
	MinRAMGB     int      `toml:"min_ram_gb"`
}

// Allow is one allowlist entry.
type Allow struct {
	Name string `toml:"name"`
	// Command is a fixed prefix; a final "*" allows any further arguments.
	Command   []string `toml:"command"`
	Pull      []string `toml:"pull"`
	Resources []string `toml:"resources"`
	Requires  Requires `toml:"requires"`
	MinRAMGB  int      `toml:"min_ram_gb"`
	// For the dispatcher's choice. Size is a class from Sizes; Cores and RAMGB
	// are what the job keeps busy.
	Size  string `toml:"size"`
	Cores int    `toml:"cores"`
	RAMGB int    `toml:"ram_gb"`
	// Pin is the one machine to run on, unless --host names another.
	Pin string `toml:"pin"`
	// Exclusive lets nothing else run there meanwhile.
	Exclusive bool `toml:"exclusive"`
	// Rerun runs the job again, once, if its machine loses it.
	Rerun bool `toml:"rerun"`
}

// Sizes are the classes of work: under 2 minutes on the dispatcher's machine,
// up to 10, up to 40, up to 120, and longer.
var Sizes = []string{"tiny", "small", "medium", "large", "very-large"}

var resourceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// Parse reads a workfarm.toml from data; name is used in messages.
func Parse(name string, data []byte) (*Config, error) {
	var c Config
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if un := md.Undecoded(); len(un) > 0 {
		keys := make([]string, len(un))
		for i, k := range un {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("%s: unknown keys: %s", name, strings.Join(keys, ", "))
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &c, nil
}

// Load reads root/workfarm.toml.
func Load(root string) (*Config, error) {
	p := filepath.Join(root, FileName)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return Parse(p, data)
}

func (c *Config) validate() error {
	if c.Local.Resource != "" && !resourceName.MatchString(c.Local.Resource) {
		return fmt.Errorf("[local] resource: invalid resource name %q", c.Local.Resource)
	}
	for _, g := range append(append(append([]string{}, c.Files.Include...), c.Files.Exclude...), c.Files.Preserve...) {
		if !doublestar.ValidatePattern(g) {
			return fmt.Errorf("invalid glob %q", g)
		}
	}
	names := map[string]bool{}
	for i, a := range c.Allow {
		if a.Name == "" {
			return fmt.Errorf("[[allow]] #%d has no name", i+1)
		}
		if names[a.Name] {
			return fmt.Errorf("[[allow]] name %q appears twice", a.Name)
		}
		names[a.Name] = true
		if len(a.Command) == 0 || a.Command[0] == "*" {
			return fmt.Errorf("[[allow]] %q needs a command that starts with a fixed program", a.Name)
		}
		for j, arg := range a.Command {
			if arg == "*" && j != len(a.Command)-1 {
				return fmt.Errorf("[[allow]] %q: \"*\" may only end the command", a.Name)
			}
		}
		if a.Size != "" && !slices.Contains(Sizes, a.Size) {
			return fmt.Errorf("[[allow]] %q: unknown size %q (known: %s)", a.Name, a.Size, strings.Join(Sizes, ", "))
		}
		if a.Cores < 0 || a.RAMGB < 0 {
			return fmt.Errorf("[[allow]] %q: cores and ram_gb cannot be negative", a.Name)
		}
		if a.Exclusive && a.Pin == "" {
			return fmt.Errorf("[[allow]] %q: exclusive needs pin, the machine to run on", a.Name)
		}
		for _, r := range a.Resources {
			if !resourceName.MatchString(r) {
				return fmt.Errorf("[[allow]] %q: invalid resource name %q", a.Name, r)
			}
		}
		for _, mod := range a.Requires.UnityModules {
			if !slices.Contains(UnityModules, mod) {
				return fmt.Errorf("[[allow]] %q: unknown Unity module %q (known: %s)", a.Name, mod, strings.Join(UnityModules, ", "))
			}
		}
		for _, tc := range a.Requires.Toolchains {
			if !slices.Contains(Toolchains, tc) {
				return fmt.Errorf("[[allow]] %q: unknown toolchain %q (known: %s)", a.Name, tc, strings.Join(Toolchains, ", "))
			}
		}
		for _, p := range a.Pull {
			if _, err := CleanRel(p); err != nil {
				return fmt.Errorf("[[allow]] %q: pull %q: %w", a.Name, p, err)
			}
		}
	}
	return nil
}

// Match returns the allowlist entry whose command matches cmd: every fixed
// argument equal, and either the same length or a final "*" taking the rest.
func (c *Config) Match(cmd []string) (*Allow, bool) {
	for i := range c.Allow {
		if matches(c.Allow[i].Command, cmd) {
			return &c.Allow[i], true
		}
	}
	return nil, false
}

func matches(pattern, cmd []string) bool {
	wild := len(pattern) > 0 && pattern[len(pattern)-1] == "*"
	fixed := pattern
	if wild {
		fixed = pattern[:len(pattern)-1]
	}
	if len(cmd) < len(fixed) || (!wild && len(cmd) != len(fixed)) {
		return false
	}
	for i, a := range fixed {
		if cmd[i] != a {
			return false
		}
	}
	return true
}

// Preserved reports whether the relative path p lies under a preserve glob.
// A glob such as "Library/**" covers the folder and everything under it.
func (c *Config) Preserved(p string) bool {
	return MatchAny(c.Files.Preserve, p)
}

// MatchAny reports whether p, or any folder above it, matches one of globs.
func MatchAny(globs []string, p string) bool {
	for _, g := range globs {
		if ok, _ := doublestar.Match(g, p); ok {
			return true
		}
		// "Library/**" should also match the folder "Library" itself, and
		// "art/x" should cover files under that folder.
		for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if ok, _ := doublestar.Match(g, dir); ok {
				return true
			}
		}
	}
	return false
}

// CleanRel checks a relative, '/'-separated path from a peer or a config
// file: no absolute paths, drive letters, backslashes, "..", empty
// components or alternate data streams, so it can never leave its root.
func CleanRel(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.ContainsAny(p, "\\:\x00") {
		return "", fmt.Errorf("path %q contains a backslash, colon or NUL", p)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path %q is absolute", p)
	}
	p = strings.TrimSuffix(p, "/")
	for _, part := range strings.Split(p, "/") {
		switch part {
		case "", ".", "..":
			return "", fmt.Errorf("path %q has an empty, '.' or '..' component", p)
		}
		if strings.HasSuffix(part, " ") || strings.HasSuffix(part, ".") {
			// Windows silently strips these, which would alias another path.
			return "", fmt.Errorf("path %q has a component ending in a space or dot", p)
		}
	}
	return p, nil
}

// Machine is what a worker has, as far as requirements go.
type Machine struct {
	RAMTotalMB    uint64
	GPUs          int
	Unity         map[string][]string // editor version -> its modules
	UnityLicensed bool
	Toolchains    []string
}

// UnityModules are the build targets requires.unity_modules can name.
var UnityModules = []string{"windows-mono", "windows-il2cpp", "linux-mono", "linux-il2cpp", "mac-mono", "mac-il2cpp", "android", "ios", "webgl"}

// Toolchains are what requires.toolchains can name.
var Toolchains = []string{"msvc", "windows-sdk"}

// UnityFromProject is the requires.unity value that means "the editor
// version in ProjectSettings/ProjectVersion.txt".
const UnityFromProject = "project"

// ProjectVersionFile is where a Unity project names its editor.
const ProjectVersionFile = "ProjectSettings/ProjectVersion.txt"

// ParseProjectVersion reads the editor version from ProjectVersion.txt.
func ParseProjectVersion(data []byte) (string, error) {
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "m_EditorVersion:"); ok {
			if v = strings.TrimSpace(v); v != "" {
				return v, nil
			}
		}
	}
	return "", fmt.Errorf("%s names no m_EditorVersion", ProjectVersionFile)
}

// ResolveUnity turns requires.unity = "project" into the project's editor
// version, reading ProjectVersion.txt with read. Other values are kept.
func (a Allow) ResolveUnity(read func(rel string) ([]byte, error)) (Allow, error) {
	if a.Requires.Unity != UnityFromProject {
		return a, nil
	}
	data, err := read(ProjectVersionFile)
	if err != nil {
		return a, fmt.Errorf("[[allow]] %q needs the project's Unity version: %w", a.Name, err)
	}
	v, err := ParseProjectVersion(data)
	if err != nil {
		return a, err
	}
	a.Requires.Unity = v
	return a, nil
}

// unityMatches reports whether an installed editor satisfies a requested
// version: the exact version, or every version under a prefix ("6000.7"
// takes any 6000.7.x).
func unityMatches(want, have string) bool {
	return have == want || strings.HasPrefix(have, want+".")
}

// Missing lists what the machine lacks to run this entry; empty means it
// fits. Resolve requires.unity = "project" first (ResolveUnity).
func (a Allow) Missing(m Machine) []string {
	var out []string
	ram := a.MinRAMGB
	if a.Requires.MinRAMGB > ram {
		ram = a.Requires.MinRAMGB
	}
	// Allow a little under the round number: some machines report a few
	// MB less than the installed size.
	if ram > 0 && m.RAMTotalMB+256 < uint64(ram)*1024 {
		out = append(out, fmt.Sprintf("%d GB of RAM (it has %.1f GB)", ram, float64(m.RAMTotalMB)/1024))
	}
	if (a.Requires.GPU || slices.Contains(a.Resources, "gpu")) && m.GPUs == 0 {
		out = append(out, "a GPU")
	}
	if want := a.Requires.Unity; want != "" || len(a.Requires.UnityModules) > 0 {
		var have []string
		for v := range m.Unity {
			have = append(have, v)
		}
		slices.Sort(have)
		// The matching editor with the fewest missing modules decides.
		best, bestMissing := "", []string(nil)
		for _, v := range have {
			if want != "" && !unityMatches(want, v) {
				continue
			}
			var lack []string
			for _, mod := range a.Requires.UnityModules {
				if !slices.Contains(m.Unity[v], mod) {
					lack = append(lack, mod)
				}
			}
			if best == "" || len(lack) < len(bestMissing) {
				best, bestMissing = v, lack
			}
		}
		switch {
		case best == "" && want != "":
			found := "none"
			if len(have) > 0 {
				found = strings.Join(have, ", ")
			}
			out = append(out, fmt.Sprintf("Unity %s (it has: %s)", want, found))
		case best == "":
			out = append(out, "a Unity editor")
		default:
			for _, mod := range bestMissing {
				out = append(out, fmt.Sprintf("the %s module for Unity %s", mod, best))
			}
		}
		if best != "" && !m.UnityLicensed {
			out = append(out, "a Unity licence for the user the daemon runs as")
		}
	}
	for _, t := range a.Requires.Toolchains {
		if !slices.Contains(m.Toolchains, t) {
			out = append(out, "the "+t+" toolchain")
		}
	}
	return out
}
