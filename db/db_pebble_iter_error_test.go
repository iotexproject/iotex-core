// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package db

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/stretchr/testify/require"
)

// A storage read error part way through Filter or ForEach must be returned,
// not passed off as the end of the data.
func TestPebbleIterationReportsReadErrors(t *testing.T) {
	const ns, n = "ns", 2000
	var failReads atomic.Bool
	inj := errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
		if failReads.Load() && op == errorfs.OpFileReadAt && strings.HasSuffix(path, ".sst") {
			return errorfs.ErrInjected
		}
		return nil
	})
	cfg := DefaultConfig
	cfg.DbPath = t.TempDir()
	open := func() *PebbleDB {
		db := NewPebbleDB(cfg)
		db.fs = errorfs.Wrap(vfs.Default, inj)
		require.NoError(t, db.Start(context.Background()))
		return db
	}
	db := open()
	for i := 0; i < n; i++ {
		require.NoError(t, db.Put(ns, []byte(fmt.Sprintf("key-%05d", i)), make([]byte, 100)))
	}
	// move the data to a table on disk, and reopen with an empty block cache
	require.NoError(t, db.db.Flush())
	require.NoError(t, db.Stop(context.Background()))
	db = open()
	defer db.Stop(context.Background())
	// open the table and load the first data block, then fail every disk read
	_, err := db.Get(ns, []byte("key-00000"))
	require.NoError(t, err)
	failReads.Store(true)
	defer failReads.Store(false)

	keys, _, err := db.Filter(ns, func(k, v []byte) bool { return true }, nil, nil)
	require.ErrorIs(t, err, errorfs.ErrInjected, "Filter returned %d of %d keys without an error", len(keys), n)

	seen := 0
	err = db.ForEach(ns, func(k, v []byte) error { seen++; return nil })
	require.ErrorIs(t, err, errorfs.ErrInjected, "ForEach visited %d of %d keys without an error", seen, n)
}
