// Command workfarm-launcher keeps a worker's workfarm daemon running and
// installs its updates. `workfarm install` registers it to start at logon.
//
//	workfarm-launcher [--install <dir>] [--task <name>] [--stay-awake] [-- <daemon flags>...]
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"

	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/launcher"
	"github.com/darchambault/workfarm/internal/version"
)

func main() {
	fs := flag.NewFlagSet("workfarm-launcher", flag.ContinueOnError)
	exe, _ := os.Executable()
	install := fs.String("install", filepath.Dir(exe), "install folder: the daemon is <install>/workfarm[.exe]")
	task := fs.String("task", "", "the Task Scheduler task that starts this launcher, to start a newer launcher through it")
	stayAwake := fs.Bool("stay-awake", false, "keep the machine from idle sleep while on AC power")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if *showVersion {
		fmt.Printf("workfarm-launcher %s\n", version.Version)
		return
	}
	root, err := home.Root()
	if err != nil {
		fmt.Fprintln(os.Stderr, "workfarm-launcher:", err)
		os.Exit(125)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "workfarm-launcher:", err)
		os.Exit(125)
	}
	lay := launcher.Layout{Install: *install, Data: root}
	logf, err := os.OpenFile(lay.LauncherLog(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "workfarm-launcher:", err)
		os.Exit(125)
	}
	defer logf.Close()
	lg := log.New(io.MultiWriter(logf, os.Stderr), "", log.LstdFlags)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err = launcher.Run(ctx, launcher.Options{
		Layout: lay, DaemonArgs: fs.Args(), StayAwake: *stayAwake, TaskName: *task,
		Version: version.Version, Log: lg,
	})
	if err != nil {
		lg.Printf("workfarm-launcher: %v", err)
		os.Exit(125)
	}
}
