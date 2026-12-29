// Command fakeworkgate stands in for workgate in tests: it accepts
// `run <resources> [--label <text>] -- <command> [args...]`, prints the same
// acquire and release lines, and runs the command, exiting with its code.
// `status` prints the file $FAKEWORKGATE_STATUS names (nothing without
// it), like a workgate without --json, which it refuses.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
)

func main() {
	args := os.Args[1:]
	if len(args) >= 1 && args[0] == "status" {
		if len(args) > 1 {
			os.Exit(2)
		}
		if p := os.Getenv("FAKEWORKGATE_STATUS"); p != "" {
			b, _ := os.ReadFile(p)
			os.Stdout.Write(b)
		}
		return
	}
	if len(args) < 3 || args[0] != "run" {
		fmt.Fprintln(os.Stderr, "fakeworkgate: usage: run <resources> [--label <text>] -- <command>")
		os.Exit(2)
	}
	res := args[1]
	i := 2
	for i < len(args) && args[i] != "--" {
		i++
	}
	if i >= len(args)-1 {
		os.Exit(2)
	}
	fmt.Fprintf(os.Stderr, "[workgate] Acquired %q\n", res)
	cmd := exec.Command(args[i+1], args[i+2:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	err := cmd.Run()
	fmt.Fprintf(os.Stderr, "[workgate] Released %q\n", res)
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		os.Exit(ee.ExitCode())
	} else if err != nil {
		os.Exit(127)
	}
}
