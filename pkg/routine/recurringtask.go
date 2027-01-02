// Copyright (c) 2018 IoTeX
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package routine

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/facebookgo/clock"

	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
)

var _ lifecycle.StartStopper = (*RecurringTask)(nil)

// RecurringTaskOption is option to RecurringTask.
type RecurringTaskOption interface {
	SetRecurringTaskOption(*RecurringTask)
}

// RecurringTask represents a recurring task
type RecurringTask struct {
	lifecycle.Readiness
	mu         sync.Mutex
	t          Task
	interval   time.Duration
	ticker     *clock.Ticker
	done, exit chan struct{}
	clock      clock.Clock
}

// NewRecurringTask creates an instance of RecurringTask
func NewRecurringTask(t Task, i time.Duration, ops ...RecurringTaskOption) *RecurringTask {
	rt := &RecurringTask{
		t:        t,
		interval: i,
		clock:    clock.New(),
	}
	for _, opt := range ops {
		opt.SetRecurringTaskOption(rt)
	}
	return rt
}

// Start starts the timer
func (t *RecurringTask) Start(_ context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.interval <= 0 {
		return errors.New("recurring task interval must be positive")
	}
	if err := t.TurnOn(); err != nil {
		return err
	}
	done := make(chan struct{})
	exit := make(chan struct{})
	ticker := t.clock.Ticker(t.interval)
	t.done = done
	t.exit = exit
	t.ticker = ticker
	ready := make(chan struct{})
	go func() {
		close(ready)
		for {
			select {
			case <-done:
				close(exit)
				return
			case <-ticker.C:
				t.t()
			}
		}
	}()
	// ensure the goroutine has been running
	<-ready
	return nil
}

// Stop stops the timer
func (t *RecurringTask) Stop(_ context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	// prevent stop is called before start.
	if err := t.TurnOff(); err != nil {
		return err
	}
	if t.ticker != nil {
		t.ticker.Stop()
		t.ticker = nil
	}
	close(t.done)
	// ensure the goroutine has exited
	<-t.exit
	return nil
}
