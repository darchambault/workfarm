package runner

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/darchambault/workfarm/internal/dispatch"
	"github.com/darchambault/workfarm/internal/localhttp"
)

const callTimeout = 20 * time.Second

// Client is the dispatcher's side of the runner whose folder is Dir.
type Client struct{ Dir string }

func (c Client) call(ctx context.Context, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := localhttp.Client{Dir: c.Dir}.Call(ctx, http.MethodPost, path, in, out)
	if errors.Is(err, localhttp.ErrNotRunning) {
		return errors.New("the runner is not running: start it with `workfarm runner`")
	}
	return err
}

// Check implements dispatch.Machine.
func (c Client) Check(ctx context.Context, held []string) (acc dispatch.Account, err error) {
	err = c.call(ctx, "/check", held, &acc)
	return acc, err
}

// Start implements dispatch.Machine.
func (c Client) Start(ctx context.Context, j dispatch.Job) error {
	err := c.call(context.WithoutCancel(ctx), "/start", j, nil)
	var e *localhttp.Error
	if errors.As(err, &e) && e.Code == http.StatusUnprocessableEntity {
		return dispatch.Refused{Err: err}
	}
	return err
}

// Stop implements dispatch.Machine.
func (c Client) Stop(ctx context.Context, id string) error { return c.call(ctx, "/stop", id, nil) }
