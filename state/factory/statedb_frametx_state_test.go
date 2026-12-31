// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTryFrameTxStateHeightDoesNotWaitForCommit(t *testing.T) {
	r := require.New(t)
	sdb := &stateDB{currentChainHeight: 10}
	height, available := sdb.TryFrameTxStateHeight()
	r.True(available)
	r.EqualValues(10, height)

	sdb.mutex.Lock()
	observed := make(chan bool, 1)
	go func() {
		_, available := sdb.TryFrameTxStateHeight()
		observed <- available
	}()
	select {
	case available = <-observed:
		sdb.currentChainHeight++
		sdb.mutex.Unlock()
		r.False(available)
	case <-time.After(time.Second):
		sdb.mutex.Unlock()
		t.Fatal("the FrameTx state observation waited for the writer")
	}
	height, available = sdb.TryFrameTxStateHeight()
	r.True(available)
	r.EqualValues(11, height)
}
