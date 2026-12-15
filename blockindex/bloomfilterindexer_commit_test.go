// Copyright (c) 2023 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockindex

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
)

type bloomBatchStore struct {
	*db.BoltDB
	writeErr error
}

func (s *bloomBatchStore) WriteBatch(b batch.KVStoreBatch) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	return s.BoltDB.WriteBatch(b)
}

func TestBloomRangeBatchAndRestart(t *testing.T) {
	ctx := context.Background()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
	store := &bloomBatchStore{BoltDB: db.NewBoltDB(cfg)}
	indexCfg := DefaultConfig
	indexCfg.RangeBloomFilterNumElements = 1
	idx, err := NewBloomfilterIndexer(store, indexCfg)
	require.NoError(t, err)
	require.NoError(t, idx.Start(ctx))
	blocks := getTestLogBlocks(t)
	store.writeErr = errors.New("batch write failed")
	require.ErrorIs(t, idx.PutBlock(ctx, blocks[0]), store.writeErr)
	height, err := idx.Height()
	require.NoError(t, err)
	require.Zero(t, height)
	key, err := idx.(*bloomfilterIndexer).totalRange.Get(2)
	require.NoError(t, err)
	require.Equal(t, uint64(0), byteutil.BytesToUint64BigEndian(key))
	_, err = store.Get(RangeBloomFilterNamespace, byteutil.Uint64ToBytesBigEndian(0))
	require.ErrorIs(t, err, db.ErrNotExist)
	_, err = idx.BlockFilterByHeight(1)
	require.ErrorIs(t, err, db.ErrNotExist)
	store.writeErr = nil
	require.NoError(t, idx.PutBlock(ctx, blocks[0]))
	require.NoError(t, idx.Stop(ctx))

	idx, err = NewBloomfilterIndexer(store, indexCfg)
	require.NoError(t, err)
	require.NoError(t, idx.Start(ctx))
	t.Cleanup(func() { require.NoError(t, idx.Stop(ctx)) })
	bfx := idx.(*bloomfilterIndexer)
	require.Equal(t, uint64(2), bfx.curRangeBloomfilter.Start())
	require.Equal(t, uint64(1), byteutil.BytesToUint64BigEndian(bfx.currRangeBfKey))
	require.NoError(t, idx.PutBlock(ctx, blocks[1]))
	require.NoError(t, idx.(*bloomfilterIndexer).DeleteTipBlock(ctx, blocks[1]))
	require.NoError(t, idx.PutBlock(ctx, blocks[1]))
	for height := uint64(1); height <= 2; height++ {
		key, err := bfx.totalRange.Get(height)
		require.NoError(t, err)
		require.Equal(t, height-1, byteutil.BytesToUint64BigEndian(key))
		br, err := newBloomRange(bfx.bfSize, bfx.bfNumHash)
		require.NoError(t, err)
		require.NoError(t, bfx.loadBloomRangeFromDB(br, key))
		require.Equal(t, height, br.Start())
		require.Equal(t, height, br.End())
	}
}

func TestBloomRangeResume(t *testing.T) {
	for _, rollover := range []bool{false, true} {
		t.Run(map[bool]string{false: "partial range", true: "completed range"}[rollover], func(t *testing.T) {
			ctx := context.Background()
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
			store := db.NewBoltDB(cfg)
			indexCfg := DefaultConfig
			indexCfg.RangeBloomFilterNumElements = ^uint64(0)
			if rollover {
				indexCfg.RangeBloomFilterNumElements = 1
			}
			idx, err := NewBloomfilterIndexer(store, indexCfg)
			require.NoError(t, err)
			require.NoError(t, idx.Start(ctx))
			blocks := getTestLogBlocks(t)
			require.NoError(t, idx.PutBlock(ctx, blocks[0]))
			if rollover {
				require.NoError(t, idx.(*bloomfilterIndexer).totalRange.Delete(2))
			}
			require.NoError(t, idx.Stop(ctx))
			idx, err = NewBloomfilterIndexer(store, indexCfg)
			require.NoError(t, err)
			require.NoError(t, idx.Start(ctx))
			t.Cleanup(func() { require.NoError(t, idx.Stop(ctx)) })
			bfx := idx.(*bloomfilterIndexer)
			if rollover {
				require.Equal(t, uint64(2), bfx.curRangeBloomfilter.Start())
			} else {
				require.Equal(t, uint64(1), bfx.curRangeBloomfilter.Start())
			}
			require.NoError(t, idx.PutBlock(ctx, blocks[1]))
			require.NoError(t, idx.(*bloomfilterIndexer).DeleteTipBlock(ctx, blocks[1]))
			require.NoError(t, idx.PutBlock(ctx, blocks[1]))
			key, err := bfx.totalRange.Get(1)
			require.NoError(t, err)
			require.Equal(t, uint64(0), byteutil.BytesToUint64BigEndian(key))
		})
	}
}
