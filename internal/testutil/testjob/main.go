// Command testjob is the job tests run on the worker: it prints the files
// it sees, writes out/artifact.txt, counts its runs in cache/count.txt
// (a preserve folder), optionally rewrites a tracked file, and exits with
// the code given as its first argument.
package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func main() {
	code := 0
	if len(os.Args) > 1 {
		code, _ = strconv.Atoi(os.Args[1])
	}
	filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			fmt.Println("file:", filepath.ToSlash(p))
		}
		return nil
	})
	os.MkdirAll("out", 0o755)
	os.WriteFile("out/artifact.txt", []byte("artifact\n"), 0o644)
	os.MkdirAll("cache", 0o755)
	n := 0
	if b, err := os.ReadFile("cache/count.txt"); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	n++
	os.WriteFile("cache/count.txt", []byte(strconv.Itoa(n)), 0o644)
	fmt.Println("run:", n)
	for _, a := range os.Args[2:] {
		if rest, ok := strings.CutPrefix(a, "mutate="); ok {
			os.WriteFile(rest, []byte("mutated by the job\n"), 0o644)
		}
	}
	fmt.Fprintln(os.Stderr, "stderr line")
	os.Exit(code)
}
