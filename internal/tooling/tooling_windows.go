package tooling

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

func editorRoots() []string {
	var roots []string
	for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("LOCALAPPDATA")} {
		if base != "" {
			roots = append(roots, filepath.Join(base, "Unity", "Hub", "Editor"))
		}
	}
	// Unity Hub's "installs location" setting, when moved.
	if b, err := os.ReadFile(filepath.Join(os.Getenv("APPDATA"), "UnityHub", "secondaryInstallPath.json")); err == nil {
		var p string
		if json.Unmarshal(b, &p) == nil && p != "" {
			roots = append(roots, p)
		}
	}
	return roots
}

func editorPaths(dir string) (exe, data string) {
	return filepath.Join(dir, "Editor", "Unity.exe"), filepath.Join(dir, "Editor", "Data")
}

// unityLicensed reports whether a licence is activated for this user: the
// Hub's entitlement licence, or a serial-based Unity_lic.ulf.
func unityLicensed() bool {
	if m, _ := filepath.Glob(filepath.Join(os.Getenv("LOCALAPPDATA"), "Unity", "licenses", "*.xml")); len(m) > 0 {
		return true
	}
	_, err := os.Stat(filepath.Join(os.Getenv("ProgramData"), "Unity", "Unity_lic.ulf"))
	return err == nil
}

func toolchains() []string {
	var out []string
	vswhere := filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft Visual Studio", "Installer", "vswhere.exe")
	if b, err := exec.Command(vswhere, "-products", "*", "-latest", "-requires",
		"Microsoft.VisualStudio.Component.VC.Tools.x86.x64", "-property", "installationPath").Output(); err == nil && strings.TrimSpace(string(b)) != "" {
		out = append(out, "msvc")
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows Kits\Installed Roots`, registry.QUERY_VALUE|registry.WOW64_32KEY); err == nil {
		root, _, err := k.GetStringValue("KitsRoot10")
		k.Close()
		if err == nil {
			vers, _ := filepath.Glob(filepath.Join(root, "Include", "10.*"))
			for _, v := range vers {
				// os.Stat ignores case on Windows; Glob does not.
				if _, err := os.Stat(filepath.Join(v, "um", "windows.h")); err == nil {
					out = append(out, "windows-sdk")
					break
				}
			}
		}
	}
	return out
}
