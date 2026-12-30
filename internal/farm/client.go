package farm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/home"
	"github.com/darchambault/workfarm/internal/localhttp"
	"github.com/darchambault/workfarm/internal/runner"
)

// Client is a command's way to the dispatcher of the data root Root.
type Client struct{ Root string }

func (c Client) call(ctx context.Context, method, path string, in, out any) error {
	return localhttp.Client{Dir: home.Dispatcher(c.Root)}.Call(ctx, method, path, in, out)
}

// Running reports whether the dispatcher answers.
func (c Client) Running(ctx context.Context) bool {
	_, err := c.State(ctx)
	return err == nil
}

// State returns the live state.
func (c Client) State(ctx context.Context) (s dispatch.Snapshot, err error) {
	err = c.call(ctx, http.MethodGet, "/api/state", nil, &s)
	return s, err
}

// History returns the latest ended jobs, newest first.
func (c Client) History(ctx context.Context, limit int) (js []dispatch.Job, err error) {
	err = c.call(ctx, http.MethodGet, fmt.Sprintf("/api/history?limit=%d", limit), nil, &js)
	return js, err
}

// Submit queues a job.
func (c Client) Submit(ctx context.Context, s dispatch.Spec) (j dispatch.Job, err error) {
	err = c.call(ctx, http.MethodPost, "/api/jobs", s, &j)
	return j, err
}

// Job returns a job by its full id.
func (c Client) Job(ctx context.Context, id string) (j dispatch.Job, err error) {
	err = c.call(ctx, http.MethodGet, "/api/jobs/"+url.PathEscape(id), nil, &j)
	return j, err
}

func (c Client) act(ctx context.Context, id, action string, body map[string]any) error {
	return c.call(ctx, http.MethodPost, "/api/jobs/"+url.PathEscape(id)+"/"+action, body, nil)
}

// Cancel takes a job out of the queue, or asks its runner to stop it.
func (c Client) Cancel(ctx context.Context, id string) error {
	return c.act(ctx, id, "cancel", map[string]any{})
}

// SetPriority changes a waiting job's priority.
func (c Client) SetPriority(ctx context.Context, id string, level int) error {
	return c.act(ctx, id, "priority", map[string]any{"priority": level})
}

// Pin sends a waiting job to one machine; an empty name lets the dispatcher
// choose again.
func (c Client) Pin(ctx context.Context, id, machine string) (string, error) {
	if machine != "" {
		name, err := c.Machine(ctx, machine)
		if err != nil {
			return "", err
		}
		machine = name
	}
	return machine, c.act(ctx, id, "pin", map[string]any{"runner": machine})
}

// Pause stops, or resumes, giving new jobs to a machine.
func (c Client) Pause(ctx context.Context, machine string, paused bool) (string, error) {
	name, err := c.Machine(ctx, machine)
	if err != nil {
		return "", err
	}
	return name, c.call(ctx, http.MethodPost, "/api/runners/"+url.PathEscape(name)+"/pause", map[string]any{"paused": paused}, nil)
}

// Machine is a machine's exact name.
func (c Client) Machine(ctx context.Context, name string) (string, error) {
	s, err := c.State(ctx)
	if err != nil {
		return "", err
	}
	return match(s.Runners, name)
}

// ErrNoJob means that the dispatcher knows no such job.
var ErrNoJob = errors.New("the dispatcher has no such job")

// Find returns the job with this id, or whose id starts or ends with it.
func (c Client) Find(ctx context.Context, arg string) (dispatch.Job, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return dispatch.Job{}, errors.New("give a job id")
	}
	s, err := c.State(ctx)
	if err != nil {
		return dispatch.Job{}, err
	}
	old, err := c.History(ctx, 500)
	if err != nil {
		return dispatch.Job{}, err
	}
	var found []dispatch.Job
	for _, j := range append(s.Jobs, old...) {
		if j.ID == arg {
			return j, nil
		}
		if strings.HasSuffix(j.ID, arg) || strings.HasPrefix(j.ID, arg) {
			found = append(found, j)
		}
	}
	switch len(found) {
	case 0:
		return dispatch.Job{}, fmt.Errorf("%w: %s", ErrNoJob, arg)
	case 1:
		return found[0], nil
	}
	return dispatch.Job{}, fmt.Errorf("%q matches %d jobs: give more of the id", arg, len(found))
}

// patience is how long a command waits for a dispatcher that restarts.
const patience = time.Minute

// Watch calls f with the job each time it is looked at, until f returns false
// or the job has ended (f has seen that too). It rides out a restart of the
// dispatcher.
func (c Client) Watch(ctx context.Context, id string, f func(dispatch.Job) bool) error {
	last := time.Now()
	for {
		j, err := c.Job(ctx, id)
		switch {
		case err == nil:
			last = time.Now()
			if !f(j) || j.State.Ended() {
				return nil
			}
		case ctx.Err() != nil:
			return ctx.Err()
		case !errors.Is(err, localhttp.ErrNotRunning) || time.Since(last) > patience:
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Alive tells the dispatcher that the submitter of a tied job is still there.
func (c Client) Alive(ctx context.Context, id string) error {
	return c.act(ctx, id, "alive", map[string]any{})
}

// LocalErr is where the error output is of a job that has it apart.
func (c Client) LocalErr(id string) string { return runner.ErrPath(home.Runner(c.Root), id) }

// LocalLog is where the log of a job run on this machine is.
func (c Client) LocalLog(id string) string { return runner.LogPath(home.Runner(c.Root), id) }

// FollowLocal copies a local job's log to out until the job ends, and returns
// how it ended. It returns early, with a job that has not ended, if the job
// went back to the queue. errOut gets the error output of a job that has it
// apart.
func (c Client) FollowLocal(ctx context.Context, j dispatch.Job, out, errOut io.Writer) (dispatch.Job, error) {
	logs := []*tail{{path: c.LocalLog(j.ID)}, {path: c.LocalErr(j.ID)}}
	defer logs[0].close()
	defer logs[1].close()
	attempt := j.Attempt
	err := c.Watch(ctx, j.ID, func(now dispatch.Job) bool {
		j = now
		logs[0].copy(out)
		logs[1].copy(errOut)
		return j.State.Held() && j.Attempt == attempt
	})
	return j, err
}

// Dashboard returns a link that opens the dashboard once, within a minute.
func (c Client) Dashboard(ctx context.Context) (string, error) {
	var k struct {
		Key string `json:"key"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/key", nil, &k); err != nil {
		return "", err
	}
	base, err := localhttp.Client{Dir: home.Dispatcher(c.Root)}.URL()
	return base + "/open?key=" + k.Key, err
}
