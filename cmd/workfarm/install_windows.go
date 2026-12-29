package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/darchambault/workfarm/internal/awake"
	"github.com/darchambault/workfarm/internal/daemon"
	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/launcher"
	"github.com/darchambault/workfarm/internal/release"
)

// cmdInstall sets a worker up once: programs under
// %LOCALAPPDATA%\Programs\workfarm, a logon task for the launcher, the
// firewall rules and the release key. Everything after that comes as
// signed updates.
func cmdInstall(args []string) int {
	fs := newFlags("install")
	keyFile := fs.String("release-key", "", "the release public key (<key file>.pub) this worker trusts")
	wg := fs.String("workgate", "", "path to workgate (default: found on PATH)")
	stayAwake := fs.Bool("stay-awake", false, "keep this machine from idle sleep on AC power while workfarm runs")
	task := fs.String("task", "workfarm", "the Task Scheduler task name")
	noFirewall := fs.Bool("no-firewall", false, "do not add the firewall rules (they need one administrator prompt)")
	if pos, err := parseInterleaved(fs, args); err != nil || len(pos) != 0 {
		return fail(exitUsage, "install --release-key <file>.pub [--workgate <path>] [--stay-awake] [--no-firewall]")
	}
	// Moving from a running daemon to the launcher must not let the
	// machine sleep in between.
	defer awake.Hold()()
	r := root()
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		return fail(exitInternal, "LOCALAPPDATA is not set")
	}
	lay := launcher.Layout{Install: filepath.Join(local, "Programs", "workfarm"), Data: r, GOOS: "windows"}
	self, err := os.Executable()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	launcherSrc := filepath.Join(filepath.Dir(self), "workfarm-launcher.exe")
	if _, err := os.Stat(launcherSrc); err != nil {
		return fail(exitUsage, "workfarm-launcher.exe must sit beside %s", self)
	}

	// The release key.
	keyDst := filepath.Join(home.Daemon(r), "release.pub")
	switch {
	case *keyFile != "":
		if code := releaseTrust([]string{*keyFile}); code != 0 {
			return code
		}
	default:
		if k, _ := release.LoadPublic(keyDst); k == nil {
			fmt.Println("No release key given: this worker refuses updates until `workfarm release trust <file>.pub`.")
		}
	}

	// A running launcher means workfarm is installed: it updates itself.
	if unlock, ok, err := fsutil.TryLock(filepath.Join(r, "launcher", "launcher.lock")); err == nil {
		if !ok {
			return fail(1, "workfarm-launcher is running already; it installs updates by itself (`workfarm update` on the controller)")
		}
		unlock()
	}

	if err := os.MkdirAll(filepath.Join(lay.Install, "versions"), 0o755); err != nil {
		return fail(exitInternal, "%v", err)
	}
	if !strings.EqualFold(self, lay.Daemon()) {
		if err := copyExe(self, lay.Daemon()); err != nil {
			return fail(exitInternal, "copy workfarm: %v (is a daemon running from there? stop it first)", err)
		}
	}
	if !strings.EqualFold(launcherSrc, lay.Launcher()) {
		if err := copyExe(launcherSrc, lay.Launcher()); err != nil {
			return fail(exitInternal, "copy workfarm-launcher: %v", err)
		}
	}
	fmt.Printf("Installed workfarm and workfarm-launcher in %s.\n", lay.Install)

	// The logon task.
	largs := []string{"--task", psQuote(*task)}
	if *stayAwake {
		largs = append(largs, "--stay-awake")
	}
	if *wg != "" {
		largs = append(largs, "--", "--workgate", psQuote(*wg))
	}
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$a = New-ScheduledTaskAction -Execute %s -Argument %s -WorkingDirectory %s
$t = New-ScheduledTaskTrigger -AtLogOn -User $user
$s = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit 0 -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -MultipleInstances Parallel
$p = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName %s -Action $a -Trigger $t -Settings $s -Principal $p -Force | Out-Null
`, psString(lay.Launcher()), psString(strings.Join(largs, " ")), psString(lay.Install), psString(*task))
	if out, err := powershell(script); err != nil {
		return fail(exitInternal, "register the logon task: %v\n%s", err, out)
	}
	fmt.Printf("Registered the logon task %q (restarts on failure, runs on battery).\n", *task)

	// The firewall rules, for the daemon's fixed path.
	if !*noFirewall {
		fw := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$exe = %s
foreach ($r in @(@{n='workfarm-daemon'; d='workfarm daemon'; p='TCP'; port=%d}, @{n='workfarm-mdns'; d='workfarm daemon (mDNS discovery)'; p='UDP'; port=5353})) {
  Remove-NetFirewallRule -Name $r.n -ErrorAction SilentlyContinue
  New-NetFirewallRule -Name $r.n -DisplayName $r.d -Direction Inbound -Protocol $r.p -LocalPort $r.port -Program $exe -Profile Private -Action Allow | Out-Null
}
`, psString(lay.Daemon()), daemon.DefaultPort)
		if out, err := powershell(fw); err != nil {
			fmt.Println("Adding the firewall rules needs administrator rights; Windows will ask once.")
			tmp := filepath.Join(os.TempDir(), "workfarm-firewall.ps1")
			os.WriteFile(tmp, []byte(fw), 0o644)
			defer os.Remove(tmp)
			elev := fmt.Sprintf(`$p = Start-Process powershell -Verb RunAs -Wait -PassThru -ArgumentList '-NoProfile','-ExecutionPolicy','Bypass','-File',%s; exit $p.ExitCode`, psString(tmp))
			if out2, err2 := powershell(elev); err2 != nil {
				return fail(exitInternal, "add the firewall rules: %v\n%s%s", err2, out, out2)
			}
		}
		fmt.Printf("Firewall: TCP %d and UDP 5353 (discovery) open to %s on private networks.\n", daemon.DefaultPort, lay.Daemon())
	}

	if out, err := powershell("Start-ScheduledTask -TaskName " + psString(*task)); err != nil {
		return fail(exitInternal, "start the task: %v\n%s", err, out)
	}
	fmt.Println("Started. Logs:", lay.LauncherLog(), "and", lay.DaemonLog())
	if _, err := exec.LookPath("workgate"); err != nil && *wg == "" {
		fmt.Println("Missing: workgate is not on PATH; give --workgate <path> or install it.")
	}
	fmt.Printf("Optional: exclude the data folder from Defender's real-time scan, as administrator:\n  Add-MpPreference -ExclusionPath '%s'\n", r)
	return 0
}

func copyExe(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func powershell(script string) (string, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	return string(out), err
}

// psString quotes s as a PowerShell single-quoted string.
func psString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// psQuote quotes a command-line argument for the launcher.
func psQuote(s string) string {
	if !strings.ContainsAny(s, " \t\"") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}
