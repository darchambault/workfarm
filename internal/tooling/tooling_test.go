package tooling

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestModules(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{
		"WindowsStandaloneSupport/Variations/win64_player_development_mono",
		"WindowsStandaloneSupport/Variations/win64_player_nondevelopment_il2cpp",
		"LinuxStandaloneSupport/Variations/linux64_player_development_mono",
		"WebGLSupport/BuildTools",
		"Unknown/x",
	} {
		os.MkdirAll(filepath.Join(dir, filepath.FromSlash(p)), 0o755)
	}
	got := modules(dir)
	want := []string{"linux-mono", "webgl", "windows-il2cpp", "windows-mono"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("modules = %v, want %v", got, want)
	}
}

func TestDetect(t *testing.T) {
	// Reports what this machine has; checks only that it does not fail.
	tl := Detect()
	t.Logf("unity %v (licensed %v), toolchains %v", tl.Unity, tl.UnityLicensed, tl.Toolchains)
}
