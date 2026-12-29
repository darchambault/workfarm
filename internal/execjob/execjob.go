// Package execjob is `workfarm exec`: the part of a job that runs inside
// the worker's workgate hold. It materializes the working copy, runs the
// prepare hook and the command, and hashes the pull paths into the store
// before the hold ends, so the next job cannot change them first.
package execjob

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/darchambault/workfarm/internal/fsutil"
	"github.com/darchambault/workfarm/internal/jobs"
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/store"
	"github.com/darchambault/workfarm/internal/wfpb"
	"github.com/darchambault/workfarm/internal/workcopy"
)

// Exit codes exec uses for its own failures, beside the command's own.
const (
	ExitInternal = 125
	ExitNotFound = 127
)

// Run executes the job in dir, writing progress to log (the job's log, as
// stderr), and returns the process exit code.
func Run(dir jobs.Dir, blobs store.Store, log io.Writer) int {
	say := func(format string, args ...any) {
		fmt.Fprintf(log, "[workfarm] "+format+"\n", args...)
	}
	fail := func(phase string, code int, err error) int {
		say("%s failed: %v", phase, err)
		dir.WriteResult(jobs.Result{Phase: phase, ExitCode: code, Reason: fmt.Sprintf("%s failed: %v", phase, err), Ended: time.Now().UTC()})
		return code
	}

	if err := dir.WriteStarted(jobs.Started{At: time.Now().UTC()}); err != nil {
		return fail("materialize", ExitInternal, err)
	}
	job, err := dir.ReadJob()
	if err != nil {
		return fail("materialize", ExitInternal, err)
	}
	cfg, err := project.Load(filepath.Dir(dir.ConfigPath()))
	if err != nil {
		return fail("materialize", ExitInternal, err)
	}
	snap, err := dir.ReadSnapshot()
	if err != nil {
		return fail("materialize", ExitInternal, err)
	}

	start := time.Now()
	wc := workcopy.New(job.WorkDir)
	stats, err := wc.Materialize(snap, blobs, cfg)
	if err != nil {
		return fail("materialize", ExitInternal, err)
	}
	say("working copy %s: %s in %s", job.WorkSlug, stats, time.Since(start).Round(time.Millisecond))

	env := append(os.Environ(), "WORKFARM=1", "WORKFARM_JOB="+job.ID, "WORKFARM_ALLOW="+job.AllowName)
	if len(cfg.Prepare.Command) > 0 {
		say("prepare: %s", quote(cfg.Prepare.Command))
		if code, err := runCmd(cfg.Prepare.Command, job.WorkDir, env, log); err != nil || code != 0 {
			if err == nil {
				err = fmt.Errorf("exit code %d", code)
			}
			if code == 0 {
				code = ExitNotFound
			}
			return fail("prepare", code, err)
		}
	}

	say("run: %s", quote(job.Command))
	code, err := runCmd(job.Command, job.WorkDir, env, log)
	if err != nil {
		return fail("command", ExitNotFound, err)
	}

	// Files the job changed in the snapshot (a player build rewrites
	// ProjectSettings, Unity reimports) must not leak into the next run.
	if drifted, err := wc.CheckDrift(snap); err != nil {
		say("checking for files the job changed failed: %v", err)
	} else if len(drifted) > 0 {
		shown := drifted
		if len(shown) > 10 {
			shown = shown[:10]
		}
		more := ""
		if len(drifted) > len(shown) {
			more = fmt.Sprintf(" and %d more", len(drifted)-len(shown))
		}
		say("the job changed %d files of the snapshot; the next run restores them: %s%s", len(drifted), strings.Join(shown, ", "), more)
		fsutil.WriteJSON(filepath.Join(string(dir), "drifted.json"), drifted)
	}

	if len(job.Pulls) > 0 {
		out, err := collect(job.WorkDir, job.Pulls, blobs, say)
		if err != nil {
			say("collecting outputs failed: %v", err)
		} else if err := dir.WriteOutputs(out); err != nil {
			say("recording outputs failed: %v", err)
		}
	}
	dir.WriteResult(jobs.Result{Phase: "command", ExitCode: code, Ended: time.Now().UTC()})
	return code
}

// runCmd runs argv in dir with stdout and stderr going to out. err is set
// only when the command could not start.
func runCmd(argv []string, dir string, env []string, out io.Writer) (int, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	err := cmd.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 0, err
	}
	return 0, nil
}

// collect hashes every file under the pull paths into the store and
// returns their manifest, paths relative to the working copy.
func collect(root string, pulls []string, blobs store.Store, say func(string, ...any)) (*wfpb.Manifest, error) {
	m := &wfpb.Manifest{}
	seen := map[string]bool{}
	var total int64
	for _, p := range pulls {
		rel, err := project.CleanRel(p)
		if err != nil {
			return nil, err
		}
		base := filepath.Join(root, filepath.FromSlash(rel))
		if _, err := os.Lstat(base); errors.Is(err, os.ErrNotExist) {
			say("pull %s: nothing there", rel)
			continue
		}
		err = filepath.WalkDir(base, func(full string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			r, err := filepath.Rel(root, full)
			if err != nil {
				return err
			}
			r = filepath.ToSlash(r)
			if seen[r] {
				return nil
			}
			seen[r] = true
			h, size, err := blobs.AddFile(full)
			if err != nil {
				return err
			}
			info, _ := d.Info()
			mode := uint32(0o644)
			if info != nil {
				mode = uint32(info.Mode().Perm())
			}
			m.Files = append(m.Files, &wfpb.FileEntry{Path: r, Size: size, Hash: h, Mode: mode})
			total += size
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	say("outputs: %d files, %s", len(m.Files), Bytes(total))
	return m, nil
}

// quote renders argv for a log line.
func quote(argv []string) string {
	s := ""
	for i, a := range argv {
		if i > 0 {
			s += " "
		}
		if a == "" || containsSpace(a) {
			s += fmt.Sprintf("%q", a)
		} else {
			s += a
		}
	}
	return s
}

func containsSpace(s string) bool {
	for _, c := range s {
		if c == ' ' || c == '\t' || c == '"' {
			return true
		}
	}
	return false
}

// Bytes renders a size for people.
func Bytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
