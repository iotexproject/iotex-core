// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
)

func TestWorkingSetSnapshotHotPath(t *testing.T) {
	const count = 20000
	ws := newStateDBWorkingSet(t)
	// Force views to load so the test exercises the views journal as well.
	ws.views.Write("test", mockView("value"))
	value := testString{s: "before"}
	_, err := ws.PutState(&value, protocol.KeyOption([]byte("key")))
	require.NoError(t, err)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	for i := 0; i < count; i++ {
		ws.Snapshot()
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	require.Less(t, after.Mallocs-before.Mallocs, uint64(1000))
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(16<<20))
	t.Logf("%d working set snapshots: %s, %d allocations, %d bytes", count, elapsed, after.Mallocs-before.Mallocs, after.TotalAlloc-before.TotalAlloc)
	require.Less(t, elapsed, 100*time.Millisecond)
	value.s = "after"
	_, err = ws.PutState(&value, protocol.KeyOption([]byte("key")))
	require.NoError(t, err)
	require.NoError(t, ws.Revert(count/2))
	var got testString
	_, err = ws.State(&got, protocol.KeyOption([]byte("key")))
	require.NoError(t, err)
	require.Equal(t, "before", got.s)
}
