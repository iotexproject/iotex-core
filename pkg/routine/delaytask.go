// Copyright (c) 2018 IoTeX
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package routine

import (
	"context"
	"sync"
	"time"

	"github.com/facebookgo/clock"

	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
)

var _ lifecycle.StartStopper = (*DelayTask)(nil)

// DelayTaskOption is option to DelayTask.
type DelayTaskOption interface {
	SetDelayTaskOption(*DelayTask)
}

// DelayTask represents a timeout task
type DelayTask struct {
	cb       Task
	duration time.Duration
	ch       chan struct{}
	stopOnce sync.Once
	clock    clock.Clock
}

// NewDelayTask creates an instance of DelayTask
func NewDelayTask(cb Task, d time.Duration, ops ...DelayTaskOption) *DelayTask {
	dt := &DelayTask{
		cb:       cb,
		duration: d,
		ch:       make(chan struct{}),
		clock:    clock.New(),
	}
	for _, opt := range ops {
		opt.SetDelayTaskOption(dt)
	}
	return dt
}

// Start executes the delayed task after given timeout.
func (t *DelayTask) Start(ctx context.Context) error {
	ready := make(chan struct{})
	go func() {
		timer := t.clock.Timer(t.duration)
		defer timer.Stop()
		close(ready)
		select {
		case <-ctx.Done():
			return
		case <-t.ch:
			return
		case <-timer.C:
			t.cb()
		}
	}()

	<-ready
	return nil
}

// Stop stops the timeout
func (t *DelayTask) Stop(ctx context.Context) error {
	t.stopOnce.Do(func() {
		close(t.ch)
	})
	return nil
}
