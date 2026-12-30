package farm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/runner"
)

// logTail is how much of a local log's end the dashboard gets.
const logTail = 1 << 20

// copyLog copies a job's output to out from wherever it runs, until it ends.
func (s *server) copyLog(ctx context.Context, j dispatch.Job, out io.Writer) error {
	if j.Runner != s.Name {
		h, err := s.Controller.Hosts.Find(j.Runner)
		if err != nil {
			return err
		}
		return s.Controller.CopyLog(ctx, h, j.ID, out)
	}
	dir := home.Runner(s.Root)
	logs := []*tail{{path: runner.LogPath(dir, j.ID), last: logTail}, {path: runner.ErrPath(dir, j.ID), last: logTail}}
	defer logs[0].close()
	defer logs[1].close()
	for {
		// The state first, so that what follows an end is all of the output.
		now, err := s.d.Job(j.ID)
		if err != nil {
			return err
		}
		for _, l := range logs {
			if err := l.copy(out); err != nil {
				return err
			}
		}
		if !now.State.Held() || now.Attempt != j.Attempt {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// tail reads a file that is still growing, and may not be there yet.
type tail struct {
	path string
	last int64 // start this far from the end, if the file is longer
	f    *os.File
}

func (t *tail) close() {
	if t.f != nil {
		t.f.Close()
	}
}

// copy copies what is new to out.
func (t *tail) copy(out io.Writer) error {
	if t.f == nil {
		f, err := os.Open(t.path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		t.f = f
		if in, err := f.Stat(); err == nil && t.last > 0 && in.Size() > t.last {
			f.Seek(-t.last, io.SeekEnd)
			fmt.Fprintf(out, "[workfarm] the last %d KB\n", t.last>>10)
		}
	}
	_, err := io.Copy(out, t.f)
	return err
}
