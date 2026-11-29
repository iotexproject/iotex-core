// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blocksync

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestObserveHeightPlansSyncAheadOfOwnRequests(t *testing.T) {
	cfg := Config{BufferSize: 200, IntervalSize: 20}
	tip := uint64(10)
	bs := &blockSyncer{cfg: cfg, buf: newBlockBuffer(cfg.BufferSize, cfg.IntervalSize), tipHeightHandler: func() uint64 { return tip }}
	// Without a hint a fresh node plans one speculative interval per tick.
	require.Len(t, bs.buf.GetBlocksIntervalsToSync(tip, bs.TargetHeight()), 1)

	bs.ObserveHeight(1000)
	// The hint is clamped to the buffer window, like a too-far block.
	require.Equal(t, tip+cfg.BufferSize, bs.TargetHeight())
	intervals := bs.buf.GetBlocksIntervalsToSync(tip, bs.TargetHeight())
	require.Len(t, intervals, int(cfg.BufferSize/cfg.IntervalSize))
	require.Equal(t, tip+1, intervals[0].Start)
	require.Equal(t, tip+cfg.BufferSize, intervals[len(intervals)-1].End)

	// A lower hint never moves the target back.
	bs.ObserveHeight(tip + 5)
	require.Equal(t, tip+cfg.BufferSize, bs.TargetHeight())
}
