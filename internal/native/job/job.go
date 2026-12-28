// Package job runs one background operation at a time and reports its progress.
package job

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrRunning means another operation has not finished yet.
var ErrRunning = errors.New("another operation is already running")

// Step is one part of an operation.
type Step struct {
	Label string
	Run   func(context.Context) error
}

// Stage is the visible state of a step.
type Stage struct {
	Label string
	// State is "remaining", "active", "complete", or "failed".
	State string
}

// Progress is a snapshot of an operation.
type Progress struct {
	Title string
	// State is "running", "complete", or "failed".
	State  string
	Stages []Stage
	Err    error
}

// Runner keeps the running or last operation. Its zero value is ready to use.
type Runner struct {
	mu      sync.Mutex
	current *Progress
	done    chan struct{}
}

// Start runs the steps in order until one fails. The operation does not depend
// on the request that started it.
func (r *Runner) Start(ctx context.Context, title string, timeout time.Duration, steps []Step) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current != nil && r.current.State == "running" {
		return ErrRunning
	}
	current := &Progress{Title: title, State: "running"}
	for _, step := range steps {
		current.Stages = append(current.Stages, Stage{Label: step.Label, State: "remaining"})
	}
	done := make(chan struct{})
	r.current, r.done = current, done
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		for i, step := range steps {
			r.update(func() { current.Stages[i].State = "active" })
			if err := step.Run(ctx); err != nil {
				r.update(func() {
					current.Stages[i].State = "failed"
					current.State, current.Err = "failed", err
				})
				return
			}
			r.update(func() { current.Stages[i].State = "complete" })
		}
		r.update(func() { current.State = "complete" })
	}()
	return nil
}

func (r *Runner) update(change func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
}

// Progress returns the running or last operation of this process.
func (r *Runner) Progress() (Progress, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil {
		return Progress{}, false
	}
	snapshot := *r.current
	snapshot.Stages = append([]Stage(nil), r.current.Stages...)
	return snapshot, true
}

// Wait blocks until a running operation has ended.
func (r *Runner) Wait(ctx context.Context) error {
	r.mu.Lock()
	done := r.done
	r.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
