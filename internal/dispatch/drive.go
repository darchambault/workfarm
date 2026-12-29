package dispatch

import (
	"context"
	"errors"
	"slices"
	"time"
)

// Machine is the dispatcher's hold on one runner, near or far.
type Machine interface {
	// Check returns every job the runner has that has not ended, and how each
	// of the held jobs ended if it did. A held job that is missing from the
	// answer is one the runner does not have.
	Check(ctx context.Context, held []string) (Account, error)
	// Start hands a job over. It must be harmless to repeat for an attempt the
	// runner already has. The error says how sure the failure is: Refused,
	// NotSent, or anything else when the runner may have the job after all.
	Start(ctx context.Context, j Job) error
	// Stop ends a job the runner has.
	Stop(ctx context.Context, id string) error
}

// Account is a runner's answer to Check.
type Account struct {
	Jobs  []Report `json:"jobs"`
	Specs *Specs   `json:"specs,omitempty"` // nil: nothing new to say
	Load  *Load    `json:"load,omitempty"`
}

// Refused is a Start that failed for good: the job cannot run there.
type Refused struct{ Err error }

func (e Refused) Error() string { return e.Err.Error() }
func (e Refused) Unwrap() error { return e.Err }

// NotSent is a Start that failed before the runner heard of the job.
type NotSent struct{ Err error }

func (e NotSent) Error() string { return e.Err.Error() }
func (e NotSent) Unwrap() error { return e.Err }

// Pace is how often Drive asks a runner for its account.
type Pace struct {
	Every   time.Duration // while it answers; changes in the queue wake it sooner
	Offline time.Duration // while it does not
}

type start struct {
	attempt int
	cancel  context.CancelFunc
}

type startEnd struct {
	job Job
	err error
}

// Drive keeps one runner in step with the dispatcher until ctx ends: it asks
// the runner what it has, records that, and passes on the orders that follow.
// It is the only caller of Connected and Disconnected for that runner.
func Drive(ctx context.Context, d *Dispatcher, name string, m Machine, pace Pace, logf func(string, ...any)) {
	starting := map[string]start{}
	ended := make(chan startEnd)
	defer func() {
		for _, s := range starting {
			s.cancel()
		}
		for range starting {
			<-ended
		}
	}()
	check := func(err error) {
		if err != nil {
			logf("%s: %v", name, err)
		}
	}
	online := false
	for {
		changed := d.Changed()
		acc, err := m.Check(ctx, d.heldBy(name))
		if ctx.Err() != nil {
			return
		}
		wait := pace.Every
		if err != nil {
			if online {
				logf("%s is offline: %v", name, err)
			}
			online, wait = false, pace.Offline
			check(d.Disconnected(name, err.Error()))
			changed = nil // a change in the queue does not bring it back
		} else {
			if !online {
				logf("%s is online", name)
			}
			online = true
			check(settle(ctx, d, name, m, acc, starting, ended, logf))
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-timer.C:
		case e := <-ended:
			delete(starting, e.job.ID)
			var refused Refused
			var notSent NotSent
			switch {
			case e.err == nil:
			case errors.As(e.err, &refused):
				_, err := d.Reported(name, Report{JobID: e.job.ID, Attempt: e.job.Attempt, State: Failed, ExitCode: 1, Reason: e.err.Error()})
				check(err)
			case errors.As(e.err, &notSent):
				check(d.Undelivered(name, e.job.ID, e.job.Attempt, e.err.Error()))
				online = false
				pause(ctx, pace.Offline)
			default:
				logf("%s: starting job %s: %v; asking again", name, e.job.ID, e.err)
				pause(ctx, pace.Every)
			}
		}
		timer.Stop()
	}
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// settle records one account and carries out what follows from it.
func settle(ctx context.Context, d *Dispatcher, name string, m Machine, acc Account,
	starting map[string]start, ended chan<- startEnd, logf func(string, ...any)) error {
	has := func(id string, attempt int) bool {
		return slices.ContainsFunc(acc.Jobs, func(r Report) bool { return r.JobID == id && r.Attempt == attempt })
	}
	reports := slices.Clone(acc.Jobs)
	for id, s := range starting {
		if !has(id, s.attempt) {
			reports = append(reports, Report{JobID: id, Attempt: s.attempt, State: Assigned})
		}
	}
	stop, err := d.Connected(name, reports)
	if err != nil {
		return err
	}
	if acc.Specs != nil && acc.Load != nil {
		if err := d.Machine(name, *acc.Specs, *acc.Load); err != nil {
			return err
		}
	}
	for _, r := range stop {
		if s, ok := starting[r.JobID]; ok && s.attempt == r.Attempt {
			s.cancel()
		}
		if has(r.JobID, r.Attempt) {
			logf("%s: stopping job %s, attempt %d, which is no longer wanted there", name, r.JobID, r.Attempt)
			if err := m.Stop(ctx, r.JobID); err != nil {
				return err
			}
		}
	}
	if len(stop) > 0 {
		return nil // orders wait until those are seen to be gone
	}
	for _, o := range d.Orders(name) {
		id, attempt := o.Job.ID, o.Job.Attempt
		s, going := starting[id]
		switch {
		case o.Stop && going:
			s.cancel()
		case o.Stop && has(id, attempt):
			if err := m.Stop(ctx, id); err != nil {
				return err
			}
		case o.Stop && o.Job.State == Assigned:
			// Any attempt to start it ended before the account was taken.
			if _, err := d.Reported(name, Report{JobID: id, Attempt: attempt, State: Canceled, Reason: "canceled before it started"}); err != nil {
				return err
			}
		case !o.Stop && !going && !has(id, attempt):
			sctx, cancel := context.WithCancel(ctx)
			starting[id] = start{attempt, cancel}
			go func() {
				defer cancel()
				ended <- startEnd{o.Job, m.Start(sctx, o.Job)}
			}()
		}
	}
	return nil
}
