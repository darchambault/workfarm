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
}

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

// Requires lists what a worker must have. Only checked from the Unity jobs
// milestone; parsed now so files written for later milestones load.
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
}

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
		for _, r := range a.Resources {
			if !resourceName.MatchString(r) {
				return fmt.Errorf("[[allow]] %q: invalid resource name %q", a.Name, r)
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
	RAMTotalMB uint64
	GPUs       int
}

// Missing lists what the machine lacks to run this entry; empty means it
// fits. Unity, its modules and toolchains are matched in a later milestone
// and refused for now when named.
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
	if a.Requires.Unity != "" {
		out = append(out, "Unity "+a.Requires.Unity+" (Unity workers are not supported yet)")
	}
	for _, mod := range a.Requires.UnityModules {
		out = append(out, "the Unity "+mod+" module (not detected yet)")
	}
	for _, t := range a.Requires.Toolchains {
		out = append(out, "the "+t+" toolchain (not detected yet)")
	}
	return out
}
