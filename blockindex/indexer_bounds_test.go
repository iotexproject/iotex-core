// Copyright (c) 2023 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockindex

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/db"
)

func TestActionIndexHashLength(t *testing.T) {
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
	store := db.NewBoltDB(cfg)
	require.NoError(t, store.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, store.Stop(context.Background())) })
	idx := &blockIndexer{kvStore: store}
	for _, length := range []int{0, 1, 19, 20, 31, 33, 64} {
		_, err := idx.GetActionIndex(make([]byte, length))
		require.ErrorIs(t, err, db.ErrInvalid)
	}
	h := make([]byte, 32)
	expected := &ActionIndex{blkHeight: 1, txNumber: 2}
	require.NoError(t, idx.kvStore.Put(_actionToBlockHashNS, h[_hashOffset:], expected.Serialize()))
	actual, err := idx.GetActionIndex(h)
	require.NoError(t, err)
	require.Equal(t, expected, actual)
}

func TestActionRangeBounds(t *testing.T) {
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
	store := db.NewBoltDB(cfg)
	require.NoError(t, store.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, store.Stop(context.Background())) })
	addr := hash.Hash160b([]byte("address"))
	counting, err := db.NewCountingIndexNX(store, addr[:])
	require.NoError(t, err)
	for _, value := range []byte{1, 2, 3} {
		require.NoError(t, counting.Add([]byte{value}, false))
	}
	idx := &blockIndexer{kvStore: store, tac: counting}
	values, err := idx.GetActionsByAddress(addr, 1, ^uint64(0))
	require.NoError(t, err)
	require.Equal(t, [][]byte{{2}, {3}}, values)
	_, err = idx.GetActionsByAddress(addr, ^uint64(0), 2)
	require.ErrorIs(t, err, db.ErrInvalid)
	_, err = idx.GetActionHashFromIndex(1, ^uint64(0))
	require.ErrorIs(t, err, db.ErrInvalid)
	values, err = idx.GetActionHashFromIndex(1, 2)
	require.NoError(t, err)
	require.Equal(t, [][]byte{{2}, {3}}, values)
}
