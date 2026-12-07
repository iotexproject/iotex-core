// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStopJoinsProgressMonitor(t *testing.T) {
	cs := &ChainService{}
	ctx := context.Background()
	require.NoError(t, cs.Start(ctx))
	require.Error(t, cs.Start(ctx))
	require.NoError(t, cs.Stop(ctx))
	require.Nil(t, cs.progressCancel)
	require.NoError(t, cs.Stop(ctx))

	monitorCtx, cancel := context.WithCancel(ctx)
	cs.progressCancel = cancel
	release := make(chan struct{})
	cs.progressWG.Add(1)
	go func() {
		defer cs.progressWG.Done()
		<-monitorCtx.Done()
		<-release
	}()
	done := make(chan error, 1)
	go func() { done <- cs.Stop(ctx) }()
	select {
	case <-monitorCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("progress context was not cancelled")
	}
	select {
	case <-done:
		t.Fatal("Stop returned before the monitor completed")
	default:
	}
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Stop did not join the monitor")
	}
}
