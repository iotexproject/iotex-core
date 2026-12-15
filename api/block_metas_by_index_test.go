// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"math/big"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
)

// newBlockMetaTestBlock deterministically builds the block stored at height, so
// that two calls with the same height yield blocks with identical metadata.
func newBlockMetaTestBlock(t *testing.T, height uint64) *block.Block {
	t.Helper()
	acts := make([]*action.SealedEnvelope, 0, height)
	for nonce := uint64(1); nonce <= height; nonce++ {
		tsf, err := action.SignedTransfer(
			identityset.Address(1).String(), identityset.PrivateKey(0), nonce,
			new(big.Int).SetUint64(height*1000+nonce), nil, 20000+height, big.NewInt(1),
		)
		require.NoError(t, err)
		acts = append(acts, tsf)
	}
	blk, err := block.NewTestingBuilder().
		SetHeight(height).
		SetTimeStamp(time.Unix(1700000000+int64(height)*5, 0).UTC()).
		AddActions(acts...).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	return &blk
}

func newBlockMetaTestReceipts(height uint64) []*action.Receipt {
	receipts := make([]*action.Receipt, 0, height)
	for i := uint64(0); i < height; i++ {
		receipts = append(receipts, &action.Receipt{BlockHeight: height, GasConsumed: 10000 + height})
	}
	return receipts
}

func TestBlockMetasByIndexStreamsOneBlockAtATime(t *testing.T) {
	const (
		tipHeight = uint64(12)
		start     = uint64(3)
		// reaches past the tip, so the range is clamped to [start, tipHeight]
		count = uint64(50)
	)
	numBlocks := int(tipHeight - start + 1)

	// The reference result goes through the materializing BlockByHeightRange
	// path that GetBlockMetas used before, on independently built blocks.
	var expected []*iotextypes.BlockMeta
	{
		ctrl := gomock.NewController(t)
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		dao := mock_blockdao.NewMockBlockDAO(ctrl)
		core := &coreService{bc: bc, dao: dao, cfg: Config{RangeQueryLimit: 100}}
		bc.EXPECT().TipHeight().Return(tipHeight).AnyTimes()
		dao.EXPECT().GetBlockByHeight(gomock.Any()).DoAndReturn(func(height uint64) (*block.Block, error) {
			return newBlockMetaTestBlock(t, height), nil
		}).Times(numBlocks)
		dao.EXPECT().GetReceipts(gomock.Any()).DoAndReturn(func(height uint64) ([]*action.Receipt, error) {
			return newBlockMetaTestReceipts(height), nil
		}).Times(numBlocks)
		blkStores, err := core.BlockByHeightRange(start, count)
		require.NoError(t, err)
		require.Len(t, blkStores, numBlocks)
		for _, blkStore := range blkStores {
			expected = append(expected, generateBlockMeta(blkStore))
		}
	}

	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	core := &coreService{bc: bc, dao: dao, cfg: Config{RangeQueryLimit: 100}}
	bc.EXPECT().TipHeight().Return(tipHeight).AnyTimes()

	// Every block and receipt handed out by the DAO carries a finalizer, so
	// loaded-collected is the number still reachable. Before serving a height,
	// the DAO waits for the garbage collector to reclaim everything it served
	// earlier, which can only happen if the caller has dropped those blocks.
	var (
		loadedBlocks, collectedBlocks     atomic.Int64
		loadedReceipts, collectedReceipts atomic.Int64
		maxRetainedBlocks                 int64
		heights                           []uint64
	)
	waitForCollection := func(loaded, collected *atomic.Int64) int64 {
		deadline := time.Now().Add(10 * time.Second)
		for collected.Load() < loaded.Load() && time.Now().Before(deadline) {
			runtime.GC()
			time.Sleep(time.Millisecond)
		}
		return loaded.Load() - collected.Load()
	}
	dao.EXPECT().GetBlockByHeight(gomock.Any()).DoAndReturn(func(height uint64) (*block.Block, error) {
		retained := waitForCollection(&loadedBlocks, &collectedBlocks)
		if retained > maxRetainedBlocks {
			maxRetainedBlocks = retained
		}
		require.Zero(t, retained, "%d earlier blocks still retained when loading height %d", retained, height)
		require.Zero(t, waitForCollection(&loadedReceipts, &collectedReceipts), "earlier receipts still retained when loading height %d", height)
		heights = append(heights, height)
		blk := newBlockMetaTestBlock(t, height)
		loadedBlocks.Add(1)
		runtime.SetFinalizer(blk, func(*block.Block) { collectedBlocks.Add(1) })
		return blk, nil
	}).Times(numBlocks)
	dao.EXPECT().GetReceipts(gomock.Any()).DoAndReturn(func(height uint64) ([]*action.Receipt, error) {
		receipts := newBlockMetaTestReceipts(height)
		for _, receipt := range receipts {
			loadedReceipts.Add(1)
			runtime.SetFinalizer(receipt, func(*action.Receipt) { collectedReceipts.Add(1) })
		}
		return receipts, nil
	}).Times(numBlocks)

	metas, err := core.BlockMetasByIndex(start, count)
	require.NoError(t, err)

	// blocks are loaded strictly one height at a time, in ascending order
	require.Len(t, heights, numBlocks)
	for i, height := range heights {
		require.Equal(t, start+uint64(i), height)
	}
	require.Zero(t, maxRetainedBlocks)

	// and the result is exactly what the materializing path produces
	require.Len(t, metas, len(expected))
	for i := range expected {
		require.Equal(t, start+uint64(i), metas[i].Height)
		require.EqualValues(t, metas[i].Height, metas[i].NumActions)
		require.NotZero(t, metas[i].GasUsed)
		require.True(t, proto.Equal(expected[i], metas[i]), "block meta %d differs: want %v, got %v", i, expected[i], metas[i])
	}

	// nothing but the small metas outlives the call
	require.Zero(t, waitForCollection(&loadedBlocks, &collectedBlocks))
	require.Zero(t, waitForCollection(&loadedReceipts, &collectedReceipts))
	runtime.KeepAlive(metas)
}

func TestBlockMetasByIndexErrors(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	core := &coreService{bc: bc, dao: dao, cfg: Config{RangeQueryLimit: 10}}
	bc.EXPECT().TipHeight().Return(uint64(5)).AnyTimes()

	// range validation matches BlockByHeightRange, and happens before any load
	for _, tc := range []struct {
		name         string
		start, count uint64
		msg          string
	}{
		{"ZeroCount", 1, 0, "count must be greater than zero"},
		{"CountExceedsLimit", 1, 11, "range exceeds the limit"},
		{"StartExceedsTip", 6, 1, "start height should not exceed tip height"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metas, err := core.BlockMetasByIndex(tc.start, tc.count)
			require.Nil(t, metas)
			require.ErrorIs(t, err, errInvalidFormat)
			require.ErrorContains(t, err, tc.msg)
			_, rangeErr := core.BlockByHeightRange(tc.start, tc.count)
			require.EqualError(t, err, rangeErr.Error())
		})
	}

	// a failure part-way through the range discards the partial result and
	// stops loading further heights
	t.Run("LoadFailsMidRange", func(t *testing.T) {
		dao.EXPECT().GetBlockByHeight(uint64(1)).Return(newBlockMetaTestBlock(t, 1), nil)
		dao.EXPECT().GetReceipts(uint64(1)).Return(newBlockMetaTestReceipts(1), nil)
		dao.EXPECT().GetBlockByHeight(uint64(2)).Return(newBlockMetaTestBlock(t, 2), nil)
		dao.EXPECT().GetReceipts(uint64(2)).Return(nil, errors.New("receipts unavailable"))
		metas, err := core.BlockMetasByIndex(1, 5)
		require.Nil(t, metas)
		require.ErrorIs(t, err, ErrNotFound)
		require.ErrorContains(t, err, "receipts unavailable")
	})
}
