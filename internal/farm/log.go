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
	path := runner.LogPath(home.Runner(s.Root), j.ID)
	var f *os.File
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	for {
		// The state first, so that what follows an end is all of the output.
		now, err := s.d.Job(j.ID)
		if err != nil {
			return err
		}
		over := !now.State.Held() || now.Attempt != j.Attempt
		if f == nil {
			if f, err = os.Open(path); err != nil {
				f = nil
				if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			} else if in, err := f.Stat(); err == nil && in.Size() > logTail {
				f.Seek(-logTail, io.SeekEnd)
				fmt.Fprintf(out, "[workfarm] the last %d KB; `workfarm logs %s` has all of it\n", logTail>>10, j.ID)
			}
		}
		if f != nil {
			if _, err := io.Copy(out, f); err != nil {
				return err
			}
		}
		if over {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}
