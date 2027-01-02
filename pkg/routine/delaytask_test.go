// Copyright (c) 2018 IoTeX
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package routine_test

import (
	"context"
	"testing"
	"time"

	"github.com/facebookgo/clock"
	"github.com/stretchr/testify/assert"

	"github.com/iotexproject/iotex-core/v2/pkg/routine"
)

func TestDelayTaskTimeout(t *testing.T) {
	c := make(chan bool)
	ctx := context.Background()
	ck := clock.NewMock()
	task := routine.NewDelayTask(func() { c <- true }, 100*time.Millisecond, routine.WithClock(ck))
	task.Start(ctx)
	defer func() {
		task.Stop(ctx)
	}()

	ck.Add(1 * time.Second)
	assert.True(t, <-c, "Do executed")
}

func TestDelayTaskStop(t *testing.T) {
	c := make(chan bool)
	ctx := context.Background()
	task := routine.NewDelayTask(func() { c <- true }, 100*time.Millisecond)
	task.Start(ctx)
	task.Stop(ctx)

	select {
	case <-c:
		t.Fail()
	case <-time.After(600 * time.Millisecond):
	}
}

func TestDelayTaskStopIdempotent(t *testing.T) {
	fired := make(chan struct{}, 1)
	ctx := context.Background()
	ck := clock.NewMock()
	task := routine.NewDelayTask(func() { fired <- struct{}{} }, 50*time.Millisecond, routine.WithClock(ck))
	assert.NoError(t, task.Start(ctx))

	ck.Add(100 * time.Millisecond)
	<-fired

	// Calling Stop multiple times after fire must not deadlock.
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(t, task.Stop(ctx))
		assert.NoError(t, task.Stop(ctx))
		assert.NoError(t, task.Stop(ctx))
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("DelayTask.Stop deadlocked on repeated calls")
	}
}
