// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package batch

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCachedBatchSnapshotHotPath(t *testing.T) {
	const count = 20000
	var cb *cachedBatch
	allocs := testing.AllocsPerRun(3, func() {
		cb = NewCachedBatch().(*cachedBatch)
		for i := 0; i < count; i++ {
			cb.Snapshot()
		}
	})
	require.Less(t, allocs, float64(150), "snapshot metadata should only allocate when slices grow")
	cb = NewCachedBatch().(*cachedBatch)
	cb.Put("ns", []byte("key"), []byte("before"), "")
	start := time.Now()
	for i := 0; i < count; i++ {
		cb.Snapshot()
	}
	elapsed := time.Since(start)
	t.Logf("%d snapshots: %s, %.0f allocations including construction", count, elapsed, allocs)
	require.Less(t, elapsed, 100*time.Millisecond)
	for _, cache := range cb.caches[1:] {
		require.Nil(t, cache)
	}
	cb.Delete("ns", []byte("key"), "")
	require.NoError(t, cb.RevertSnapshot(count/2))
	value, err := cb.Get("ns", []byte("key"))
	require.NoError(t, err)
	require.Equal(t, "before", string(value))
	cb.Put("ns", []byte("key"), []byte("after"), "")
	cb.ResetSnapshots()
	value, err = cb.Get("ns", []byte("key"))
	require.NoError(t, err)
	require.Equal(t, "after", string(value))
	// Reset an entirely empty batch, and a batch first written after a snapshot.
	for _, write := range []bool{false, true} {
		cb.Clear()
		for i := 0; i < count; i++ {
			cb.Snapshot()
		}
		if write {
			cb.Delete("ns", []byte("key"), "")
		}
		cb.ResetSnapshots()
		_, err := cb.Get("ns", []byte("key"))
		if write {
			require.ErrorIs(t, err, ErrAlreadyDeleted)
		} else {
			require.ErrorIs(t, err, ErrNotExist)
		}
		id := cb.Snapshot()
		cb.Put("ns", []byte("new"), []byte("value"), "")
		require.NoError(t, cb.RevertSnapshot(id))
		_, err = cb.Get("ns", []byte("new"))
		require.ErrorIs(t, err, ErrNotExist)
	}
}
