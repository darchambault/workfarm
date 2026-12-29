package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"

	"github.com/darchambault/workfarm/internal/controller"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/release"
	"github.com/darchambault/workfarm/internal/trust"
)

const releaseUsage = `usage:
  workfarm release keygen --store [--name <name>] [--pub <file>]
                                            create the release key in the Windows key store:
                                            non-exportable, Windows confirms every signature
  workfarm release keygen <key file>        create a release key file (and <key file>.pub)
  workfarm release build --version <x.y.z> [--launcher] [--os <os>] [--arch <arch>] [--source <dir>]
                                            build from source and sign
  workfarm release add [--kind daemon|launcher] [--version <x.y.z>] [--os <os>] [--arch <arch>] <binary>
                                            sign a binary built elsewhere
  workfarm release list
  workfarm release trust <key file>.pub     (on a worker) accept releases signed by this key
build, add and rollback take --key <file> or --key store:<name>, default
$WORKFARM_RELEASE_KEY, else the key store's workfarm-release key.`

func cmdRelease(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, releaseUsage)
		return exitUsage
	}
	switch args[0] {
	case "keygen":
		return releaseKeygen(args[1:])
	case "build":
		return releaseBuild(args[1:])
	case "add":
		return releaseAdd(args[1:])
	case "list":
		return releaseList(args[1:])
	case "trust":
		return releaseTrust(args[1:])
	}
	fmt.Fprintln(os.Stderr, releaseUsage)
	return exitUsage
}

func releaseKeygen(args []string) int {
	fs := newFlags("release keygen")
	store := fs.Bool("store", false, "create the key in the Windows key store")
	name := fs.String("name", release.DefaultStoreKey, "the key's name in the store")
	pubFile := fs.String("pub", filepath.Join(home.Controller(root()), "release.pub"), "where to write the public key (for `workfarm install --release-key`)")
	pos, err := parseInterleaved(fs, args)
	if err != nil || (*store && len(pos) != 0) || (!*store && len(pos) != 1) {
		return fail(exitUsage, "release keygen --store [--name <name>] [--pub <file>] | release keygen <key file>")
	}
	if *store {
		k, err := release.CreateStoreKey(*name, true)
		if err != nil {
			return fail(exitInternal, "%v", err)
		}
		if err := release.WritePublic(*pubFile, k.Public()); err != nil {
			return fail(exitInternal, "%v", err)
		}
		fmt.Printf("Release key %s created in the Windows key store as %q; it cannot be exported.\n", release.KeyID(k.Public()), *name)
		fmt.Printf("Windows asks you to confirm each signature. Its public half is in %s: give it to `workfarm install --release-key` or `workfarm release trust` on each worker.\n", *pubFile)
		return 0
	}
	args = pos
	k, err := release.NewFileKey(args[0])
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	fmt.Printf("Release key %s written to %s, its public half to %s.pub.\n", release.KeyID(k.Public()), args[0], args[0])
	fmt.Println("Whoever can read the key file can install code on every worker that trusts it: keep it off workers and out of repositories.")
	return 0
}

func loadSigner(spec string) (release.Signer, error) {
	if spec == "" {
		spec = os.Getenv("WORKFARM_RELEASE_KEY")
	}
	s, err := release.OpenSigner(spec)
	if err == nil {
		if _, isStore := s.(*release.StoreKey); isStore {
			fmt.Fprintln(os.Stderr, "Signing with the key store's release key: confirm in the Windows dialog.")
		}
	}
	return s, err
}

func releaseBuild(args []string) int {
	fs := newFlags("release build")
	key := fs.String("key", "", "release key: a file, or store:<name>")
	ver := fs.String("version", "", "release version, MAJOR.MINOR.PATCH")
	withLauncher := fs.Bool("launcher", false, "also release workfarm-launcher (it rarely needs to change)")
	goos := fs.String("os", runtime.GOOS, "target OS")
	arch := fs.String("arch", runtime.GOARCH, "target architecture")
	src := fs.String("source", ".", "the workfarm source folder")
	if pos, err := parseInterleaved(fs, args); err != nil || len(pos) != 0 || *ver == "" {
		return fail(exitUsage, "release build --version <x.y.z> [--key <file>] [--launcher]")
	}
	signer, err := loadSigner(*key)
	if err != nil {
		return fail(exitUsage, "%v", err)
	}
	c, code := newController()
	if c == nil {
		return code
	}
	tmp, err := os.MkdirTemp("", "workfarm-release")
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	defer os.RemoveAll(tmp)
	kinds := []string{release.KindDaemon}
	if *withLauncher {
		kinds = append(kinds, release.KindLauncher)
	}
	for _, kind := range kinds {
		pkg := "./cmd/workfarm"
		if kind == release.KindLauncher {
			pkg = "./cmd/workfarm-launcher"
		}
		out := filepath.Join(tmp, release.Binary(kind, *goos))
		cmd := exec.Command("go", "build", "-trimpath",
			"-ldflags", "-s -w -X github.com/darchambault/workfarm/internal/version.Version="+*ver, "-o", out, pkg)
		cmd.Dir = *src
		cmd.Env = append(os.Environ(), "GOOS="+*goos, "GOARCH="+*arch, "CGO_ENABLED=0")
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return fail(exitInternal, "build %s: %v", pkg, err)
		}
		if code := addRelease(c, signer, release.Manifest{Kind: kind, Version: *ver, OS: *goos, Arch: *arch}, out); code != 0 {
			return code
		}
	}
	return 0
}

func addRelease(c *controller.Controller, signer release.Signer, m release.Manifest, binary string) int {
	if m.Kind == release.KindDaemon {
		m.ProtocolMin, m.ProtocolMax = protocolOf(binary, m.OS)
	}
	r, err := c.Releases().Add(signer, m, binary)
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	fmt.Printf("Signed %s %s for %s/%s (%d bytes, sha256 %s) with key %s.\n", r.Manifest.Kind, r.Manifest.Version,
		r.Manifest.OS, r.Manifest.Arch, r.Manifest.Size, r.Manifest.SHA256[:12], release.KeyID(signer.Public()))
	fmt.Println("Paired workers that trust the key get it the next time this controller connects.")
	return 0
}

// protocolOf asks a workfarm binary for its protocol range when it can run
// here.
func protocolOf(binary, goos string) (uint32, uint32) {
	if goos != runtime.GOOS {
		return 0, 0
	}
	out, err := exec.Command(binary, "version").Output()
	if err != nil {
		return 0, 0
	}
	var lo, hi uint32
	if i := strings.Index(string(out), "(protocol "); i >= 0 {
		fmt.Sscanf(string(out)[i:], "(protocol %d-%d)", &lo, &hi)
	}
	return lo, hi
}

func releaseAdd(args []string) int {
	fs := newFlags("release add")
	key := fs.String("key", "", "release key: a file, or store:<name>")
	kind := fs.String("kind", release.KindDaemon, "daemon or launcher")
	ver := fs.String("version", "", "release version (default: ask the binary)")
	goos := fs.String("os", runtime.GOOS, "target OS")
	arch := fs.String("arch", runtime.GOARCH, "target architecture")
	pos, err := parseInterleaved(fs, args)
	if err != nil || len(pos) != 1 {
		return fail(exitUsage, "release add [--kind daemon|launcher] [--version <x.y.z>] <binary>")
	}
	signer, err := loadSigner(*key)
	if err != nil {
		return fail(exitUsage, "%v", err)
	}
	if *ver == "" {
		arg := "version"
		if *kind == release.KindLauncher {
			arg = "--version"
		}
		out, err := exec.Command(pos[0], arg).Output()
		f := strings.Fields(string(out))
		if err != nil || len(f) < 2 {
			return fail(exitUsage, "could not ask %s its version; give --version", pos[0])
		}
		*ver = f[1]
	}
	c, code := newController()
	if c == nil {
		return code
	}
	return addRelease(c, signer, release.Manifest{Kind: *kind, Version: *ver, OS: *goos, Arch: *arch}, pos[0])
}

func releaseList(args []string) int {
	if len(args) != 0 {
		return fail(exitUsage, "release list takes no arguments")
	}
	c, code := newController()
	if c == nil {
		return code
	}
	all, err := c.Releases().List()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	if len(all) == 0 {
		fmt.Println("No releases yet: `workfarm release build --version <x.y.z>` makes one.")
		return 0
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tVERSION\tPLATFORM\tSIZE\tSHA256\tCREATED")
	for _, r := range all {
		m := r.Manifest
		fmt.Fprintf(tw, "%s\t%s\t%s/%s\t%d\t%s\t%s\n", m.Kind, m.Version, m.OS, m.Arch, m.Size, m.SHA256[:12], m.Created.Local().Format("Jan 02 15:04"))
	}
	tw.Flush()
	return 0
}

func releaseTrust(args []string) int {
	if len(args) != 1 {
		return fail(exitUsage, "release trust <key file>.pub")
	}
	b, err := os.ReadFile(args[0])
	if err != nil {
		return fail(exitUsage, "%v", err)
	}
	pub, err := release.ParsePublic(b)
	if err != nil {
		return fail(exitUsage, "%s: %v", args[0], err)
	}
	dir := home.Daemon(root())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(exitInternal, "%v", err)
	}
	dst := filepath.Join(dir, "release.pub")
	if old, err := release.LoadPublic(dst); err == nil && old != nil && release.KeyID(old) != release.KeyID(pub) {
		fmt.Printf("Replacing release key %s.\n", release.KeyID(old))
	}
	if err := release.WritePublic(dst, pub); err != nil {
		return fail(exitInternal, "%v", err)
	}
	fmt.Printf("This worker now accepts releases signed by key %s. A running daemon picks it up when it restarts.\n", release.KeyID(pub))
	return 0
}

// cmdUpdate offers this controller's releases to workers and shows where
// their updates stand.
func cmdUpdate(args []string) int {
	fs := newFlags("update")
	host := fs.String("host", "", "only this worker")
	if pos, err := parseInterleaved(fs, args); err != nil || len(pos) != 0 {
		return fail(exitUsage, "update [--host <name>]")
	}
	c, code := newController()
	if c == nil {
		return code
	}
	hosts, err := c.Hosts.List()
	if err != nil {
		return fail(exitInternal, "%v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	failed := 0
	for _, h := range hosts {
		if *host != "" && !strings.EqualFold(h.Name, *host) {
			continue
		}
		st, conn, err := c.UpdateStatus(ctx, h)
		if err != nil {
			fmt.Fprintf(os.Stderr, "workfarm: %s: %v\n", h.Name, err)
			failed++
			continue
		}
		conn.Close()
		printUpdateStatus(h, st)
	}
	if failed > 0 {
		return exitTransport
	}
	return 0
}

func printUpdateStatus(h trust.Host, st interface {
	GetVersion() string
	GetLauncherVersion() string
	GetStaged() string
	GetState() string
	GetLastFailure() string
	GetOnDisk() []string
	GetReleaseKey() string
}) {
	launcher := st.GetLauncherVersion()
	if launcher == "" {
		launcher = "none"
	}
	key := st.GetReleaseKey()
	if key == "" {
		key = "none (updates refused)"
	}
	fmt.Printf("%s: workfarm %s, launcher %s, release key %s\n", h.Name, st.GetVersion(), launcher, key)
	fmt.Printf("  state: %s\n", st.GetState())
	if s := st.GetStaged(); s != "" {
		fmt.Printf("  staged: %s\n", s)
	}
	if len(st.GetOnDisk()) > 0 {
		fmt.Printf("  on disk: %s\n", strings.Join(st.GetOnDisk(), ", "))
	}
	if f := st.GetLastFailure(); f != "" {
		fmt.Printf("  last failure: %s\n", f)
	}
}

func cmdRollback(args []string) int {
	fs := newFlags("rollback")
	host := fs.String("host", "", "the worker")
	to := fs.String("to", "", "the version to go back to (one kept on the worker)")
	key := fs.String("key", "", "release key: a file, or store:<name>")
	reason := fs.String("reason", "", "why, recorded on the worker")
	if pos, err := parseInterleaved(fs, args); err != nil || len(pos) != 0 || *to == "" {
		return fail(exitUsage, "rollback --to <x.y.z> [--host <name>] [--key <file>] [--reason <text>]")
	}
	signer, err := loadSigner(*key)
	if err != nil {
		return fail(exitUsage, "%v", err)
	}
	c, code := newController()
	if c == nil {
		return code
	}
	h, err := c.Hosts.Find(*host)
	if err != nil {
		return fail(exitUsage, "%v", err)
	}
	st, err := c.Rollback(context.Background(), h, signer, *to, *reason)
	if err != nil {
		return fail(1, "%s: %v", h.Name, err)
	}
	fmt.Printf("%s goes back to %s once its running jobs end; the version it leaves is marked bad.\n", h.Name, *to)
	printUpdateStatus(h, st)
	return 0
}
