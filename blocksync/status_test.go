// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blocksync

import (
	"sync"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

func TestSyncStatusConcurrentAccess(t *testing.T) {
	cfg := DefaultConfig
	cfg.Interval = 0
	bs := &blockSyncer{
		cfg:              cfg,
		buf:              newBlockBuffer(cfg.BufferSize, cfg.IntervalSize),
		tipHeightHandler: func() uint64 { return 1 },
		p2pNeighbor:      func() ([]peer.AddrInfo, error) { return nil, nil },
	}
	blk := blockAtHeight(t, 3, 1)
	var wg sync.WaitGroup
	for _, run := range []func(){
		func() { bs.processBlock("peer", blk) },
		bs.sync,
		bs.syncStageChecker,
		func() { bs.SyncStatus(); bs.BuildReport(); bs.TargetHeight() },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				run()
			}
		}()
	}
	wg.Wait()
	bs.sync()
	start, tip, target, _ := bs.SyncStatus()
	require.EqualValues(t, 1, start)
	require.EqualValues(t, 1, tip)
	require.EqualValues(t, 3, target)
}
