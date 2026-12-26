package engine

import (
	"context"
	"errors"
	"time"
)

// ErrBusy is returned by Trigger when a job is already running or queued.
var ErrBusy = errors.New("busy: a check or download is already running")

type job struct {
	acquire bool     // download after checking, even with AutoAcquire off
	names   []string // only these archives (implies acquire)
}

// TriggerCheck queues a check (followed by downloads if AutoAcquire is on).
func (e *Engine) TriggerCheck() error { return e.trigger(job{}) }

// TriggerAcquire queues a check followed by downloads: of the named archives (whatever their
// max-age), or with no names of everything due or missing.
func (e *Engine) TriggerAcquire(names []string) error {
	if len(names) > 0 {
		e.mu.Lock()
		known := map[string]bool{}
		for _, a := range e.archives {
			known[a.Base] = true
		}
		e.mu.Unlock()
		for _, n := range names {
			if !known[n] {
				return ErrUnknownArchive
			}
		}
	}
	return e.trigger(job{acquire: true, names: names})
}

func (e *Engine) trigger(j job) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.queued || e.busy != "" {
		return ErrBusy
	}
	select {
	case e.jobs <- j:
		e.queued = true
		return nil
	default:
		return ErrBusy
	}
}

// Run checks on schedule and runs triggered jobs until ctx is cancelled. A download in
// progress is interrupted and resumes on the next run.
func (e *Engine) Run(ctx context.Context) {
	if err := e.RebuildLibrary(ctx); err != nil {
		e.log.Error("updating library", "err", err)
	}

	// First check: right away, unless the last one (from the state file) is recent.
	wait := time.Duration(0)
	e.mu.Lock()
	if e.lastRun != nil && e.cfg.CheckEvery > 0 {
		wait = max(0, e.cfg.CheckEvery-e.cfg.Now().Sub(*e.lastRun))
	}
	e.mu.Unlock()
	if wait > 0 {
		// Fill in the status from the disk and the server's listings without waiting, but
		// keep the schedule (and don't download) until the next check is due.
		e.runJob(ctx, job{}, false)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	e.setNext(wait)

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			e.runJob(ctx, job{}, true)
		case j := <-e.jobs:
			e.mu.Lock()
			e.queued = false
			e.mu.Unlock()
			e.runJob(ctx, j, true)
		}
		if ctx.Err() != nil {
			return
		}
		// Every job includes a check, so the next scheduled one is a full interval away.
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(e.cfg.CheckEvery)
		e.setNext(e.cfg.CheckEvery)
	}
}

func (e *Engine) runJob(ctx context.Context, j job, mayAcquire bool) {
	if mayAcquire {
		now := e.cfg.Now()
		e.mu.Lock()
		e.lastRun = &now
		e.save()
		e.mu.Unlock()
	}
	if err := e.Check(ctx); err != nil {
		if ctx.Err() == nil {
			e.log.Error("check failed", "err", err)
		}
		return
	}
	if !mayAcquire || !(j.acquire || e.cfg.AutoAcquire) {
		return
	}
	if err := e.Acquire(ctx, j.names); err != nil && ctx.Err() == nil {
		e.log.Error("downloads", "err", err)
	}
}

func (e *Engine) setNext(d time.Duration) {
	t := e.cfg.Now().Add(d)
	e.mu.Lock()
	e.nextCheck = &t
	e.mu.Unlock()
}
