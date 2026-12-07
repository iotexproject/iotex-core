// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package erigonstore

import (
	"testing"
	"time"

	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/stretchr/testify/require"
)

func TestErigonSnapshotHotPath(t *testing.T) {
	const count = 20000
	var store *ErigonWorkingSetStore
	allocs := testing.AllocsPerRun(3, func() {
		store = &ErigonWorkingSetStore{backend: &contractBackend{intraBlockState: erigonstate.New(nil)}}
		for i := 0; i < count; i++ {
			store.Snapshot()
		}
	})
	require.Less(t, allocs, float64(80), "Erigon snapshots only append journal positions")
	store = &ErigonWorkingSetStore{backend: &contractBackend{intraBlockState: erigonstate.New(nil)}}
	store.backend.intraBlockState.AddRefund(1)
	start := time.Now()
	for i := 0; i < count; i++ {
		store.Snapshot()
	}
	elapsed := time.Since(start)
	t.Logf("%d Erigon snapshots: %s, %.0f allocations including construction", count, elapsed, allocs)
	require.Less(t, elapsed, 100*time.Millisecond)
	store.backend.intraBlockState.AddRefund(2)
	require.NoError(t, store.RevertSnapshot(count/2))
	require.Equal(t, uint64(1), store.backend.intraBlockState.GetRefund())
	store.backend.intraBlockState.AddRefund(3)
	require.NoError(t, store.RevertSnapshot(0))
	require.Equal(t, uint64(1), store.backend.intraBlockState.GetRefund())
}
