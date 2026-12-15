// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package dispatcher

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDispatcherConcurrentStart(t *testing.T) {
	d, err := NewDispatcher(DefaultConfig, nil)
	require.NoError(t, err)
	ctx := context.Background()
	var starts atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d.Start(ctx) == nil {
				starts.Add(1)
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, starts.Load())
	require.NoError(t, d.Stop(ctx))
	require.Error(t, d.Start(ctx))
	require.Error(t, d.Stop(ctx))
}

func TestDispatcherStopJoinsQueueWorkers(t *testing.T) {
	dp, err := NewDispatcher(DefaultConfig, nil)
	require.NoError(t, err)
	d := dp.(*IotxDispatcher)
	entered, release := make(chan struct{}), make(chan struct{})
	d.queueMgr.handleMsg = func(*message) {
		close(entered)
		<-release
	}
	ctx := context.Background()
	require.NoError(t, d.Start(ctx))
	require.Error(t, d.Start(ctx))
	d.queueMgr.queues[actionQ] <- &message{}
	<-entered
	done := make(chan error, 1)
	go func() { done <- d.Stop(ctx) }()
	select {
	case <-d.queueMgr.quit:
	case <-time.After(time.Second):
		t.Fatal("queue manager was not stopped")
	}
	select {
	case <-done:
		t.Fatal("Stop returned before the handler completed")
	default:
	}
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Stop did not join the workers")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = d.queueMgr.Stop(ctx)
		}()
	}
	wg.Wait()
}
