package project

import "testing"

func TestMatch(t *testing.T) {
	c, err := Parse("t", []byte(`
[[allow]]
name = "exact"
command = ["dotnet", "test"]

[[allow]]
name = "wild"
command = ["powershell", "-File", "tools/validate.ps1", "*"]
`))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		cmd  []string
		want string
	}{
		{[]string{"dotnet", "test"}, "exact"},
		{[]string{"dotnet", "test", "--filter", "x"}, ""},
		{[]string{"dotnet"}, ""},
		{[]string{"powershell", "-File", "tools/validate.ps1"}, "wild"},
		{[]string{"powershell", "-File", "tools/validate.ps1", "-Scope", "Full"}, "wild"},
		{[]string{"powershell", "-File", "tools/other.ps1"}, ""},
		{[]string{"powershell", "-Command", "tools/validate.ps1"}, ""},
	}
	for _, tc := range cases {
		a, ok := c.Match(tc.cmd)
		got := ""
		if ok {
			got = a.Name
		}
		if got != tc.want {
			t.Errorf("Match(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

func TestParseRejects(t *testing.T) {
	for name, src := range map[string]string{
		"wild first":  "[[allow]]\nname='a'\ncommand=['*']",
		"wild middle": "[[allow]]\nname='a'\ncommand=['x','*','y']",
		"no name":     "[[allow]]\ncommand=['x']",
		"dup":         "[[allow]]\nname='a'\ncommand=['x']\n[[allow]]\nname='a'\ncommand=['y']",
		"unknown key": "[files]\nexclud=['x']",
		"bad pull":    "[[allow]]\nname='a'\ncommand=['x']\npull=['../up']",
		"bad res":     "[[allow]]\nname='a'\ncommand=['x']\nresources=['a b']",
	} {
		if _, err := Parse(name, []byte(src)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPreserved(t *testing.T) {
	c := &Config{Files: Files{Preserve: []string{"Library/**", "**/bin/**", "Temp"}}}
	for p, want := range map[string]bool{
		"Library":           true,
		"Library/a/b.asset": true,
		"src/Foo/bin/x.dll": true,
		"src/Foo/bin":       true,
		"Temp/x":            true,
		"Assets/Library.cs": false,
		"src/binary/x":      false,
	} {
		if got := c.Preserved(p); got != want {
			t.Errorf("Preserved(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestCleanRel(t *testing.T) {
	for _, p := range []string{"a", "a/b.txt", "dir/"} {
		if _, err := CleanRel(p); err != nil {
			t.Errorf("CleanRel(%q): %v", p, err)
		}
	}
	for _, p := range []string{"", "/abs", "../x", "a/../b", "a//b", `a\b`, "C:/x", "a/./b", "file.txt:stream", "trail. ", "dot."} {
		if _, err := CleanRel(p); err == nil {
			t.Errorf("CleanRel(%q) accepted", p)
		}
	}
}

func TestPlacementKeys(t *testing.T) {
	const head = "[[allow]]\nname = \"a\"\ncommand = [\"x\"]\n"
	c, err := Parse("t", []byte(head+"size = \"very-large\"\ncores = 6\nram_gb = 10\npin = \"aurora\"\nexclusive = true\nrerun = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a := c.Allow[0]; a.Size != "very-large" || a.Cores != 6 || a.RAMGB != 10 || a.Pin != "aurora" || !a.Exclusive || !a.Rerun {
		t.Errorf("%+v", a)
	}
	for _, bad := range []string{`size = "huge"`, "cores = -1", "exclusive = true"} {
		if _, err := Parse("t", []byte(head+bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}
