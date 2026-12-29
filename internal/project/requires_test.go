package project

import (
	"errors"
	"strings"
	"testing"
)

func TestMissingUnity(t *testing.T) {
	m := Machine{RAMTotalMB: 16384, GPUs: 1, UnityLicensed: true,
		Unity:      map[string][]string{"6000.7.1f1": {"windows-mono"}, "6000.5.5f1": {"windows-il2cpp", "windows-mono"}},
		Toolchains: []string{"msvc"}}
	for _, c := range []struct {
		req  Requires
		want string // substring of the joined result; "" = fits
	}{
		{Requires{Unity: "6000.7.1f1"}, ""},
		{Requires{Unity: "6000.7"}, ""},
		{Requires{Unity: "6000.8.0f1"}, "Unity 6000.8.0f1 (it has: 6000.5.5f1, 6000.7.1f1)"},
		{Requires{Unity: "6000.7.1f1", UnityModules: []string{"windows-il2cpp"}}, "the windows-il2cpp module for Unity 6000.7.1f1"},
		{Requires{UnityModules: []string{"windows-il2cpp"}}, ""},
		{Requires{Unity: "6000.5.5f1", Toolchains: []string{"msvc", "windows-sdk"}}, "the windows-sdk toolchain"},
	} {
		got := strings.Join(Allow{Name: "x", Requires: c.req}.Missing(m), "; ")
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%+v: missing %q, want %q", c.req, got, c.want)
		}
	}
	m.UnityLicensed = false
	if got := (Allow{Requires: Requires{Unity: "6000.7"}}).Missing(m); len(got) != 1 || !strings.Contains(got[0], "licence") {
		t.Errorf("unlicensed: %v", got)
	}
	if got := (Allow{Requires: Requires{Unity: "6000.7"}}).Missing(Machine{}); len(got) != 1 || !strings.Contains(got[0], "it has: none") {
		t.Errorf("no editor: %v", got)
	}
}

func TestResolveUnity(t *testing.T) {
	a := Allow{Name: "u", Requires: Requires{Unity: UnityFromProject}}
	r, err := a.ResolveUnity(func(rel string) ([]byte, error) {
		if rel != ProjectVersionFile {
			t.Fatalf("read %s", rel)
		}
		return []byte("m_EditorVersion: 6000.7.1f1\r\nm_EditorVersionWithRevision: 6000.7.1f1 (d6f3d73be958)\r\n"), nil
	})
	if err != nil || r.Requires.Unity != "6000.7.1f1" {
		t.Fatalf("resolve: %+v %v", r.Requires, err)
	}
	if _, err := a.ResolveUnity(func(string) ([]byte, error) { return nil, errors.New("no file") }); err == nil {
		t.Error("no ProjectVersion.txt resolved")
	}
	if _, err := Parse("t", []byte("[[allow]]\nname='x'\ncommand=['a']\n[allow.requires]\nunity_modules=['windows-msvc']\n")); err == nil {
		t.Error("an unknown module was accepted")
	}
}

func TestLocalResource(t *testing.T) {
	c := &Config{}
	for in, want := range map[string]string{
		`D:\Projects\airport`: "d-projects-airport",
		`D:\Projects\airport\.claude\worktrees\workfarm-config\`: "d-projects-airport-claude-worktrees-workfarm-config",
	} {
		if got := c.LocalResource(in); got != want {
			t.Errorf("LocalResource(%s) = %s, want %s", in, got, want)
		}
	}
	c.Local.Resource = "mine"
	if c.LocalResource(`D:\x`) != "mine" {
		t.Error("[local] resource ignored")
	}
}
