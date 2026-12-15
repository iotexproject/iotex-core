// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blocksync

import (
	"math/big"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestUniQueueCompleteBlockDeduplication(t *testing.T) {
	act, err := action.SignedTransfer(identityset.Address(1).String(), identityset.PrivateKey(0),
		1, big.NewInt(1), nil, 100000, big.NewInt(1))
	require.NoError(t, err)
	newBlock := func(t *testing.T) block.Block {
		t.Helper()
		b, err := block.NewTestingBuilder().SetHeight(12).AddActions(act).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		return b
	}
	base := newBlock(t)
	ts := time.Unix(1, 0)
	en := endorsement.NewEndorsement(ts, identityset.PrivateKey(0).PublicKey(), []byte{1})
	require.NoError(t, base.Finalize([]*endorsement.Endorsement{en}, ts))

	for _, tc := range []struct {
		name   string
		change func(*testing.T, *block.Block)
	}{
		{name: "body", change: func(t *testing.T, b *block.Block) {
			require.NoError(t, b.Finalize([]*endorsement.Endorsement{en}, ts))
			b.Actions = nil
		}},
		{name: "footer timestamp", change: func(t *testing.T, b *block.Block) {
			require.NoError(t, b.Finalize([]*endorsement.Endorsement{en}, ts.Add(time.Second)))
		}},
		{name: "endorsements", change: func(t *testing.T, b *block.Block) {
			require.NoError(t, b.Finalize(nil, ts))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			variant := newBlock(t)
			tc.change(t, &variant)
			require.Equal(t, base.HashBlock(), variant.HashBlock())
			q := newUniQueue()
			require.True(t, q.enque(newPeerBlock("first", &variant)))
			require.True(t, q.enque(newPeerBlock("second", &base)))
			data, err := base.Serialize()
			require.NoError(t, err)
			duplicate, err := (&block.Deserializer{}).DeserializeBlock(data)
			require.NoError(t, err)
			require.False(t, q.enque(newPeerBlock("third", duplicate)))
			blocks, lossy := q.dequeAll()
			require.Len(t, blocks, 2)
			require.False(t, lossy)
			require.Empty(t, q.hashes)
			require.Empty(t, q.perPeer)
			require.True(t, q.enque(newPeerBlock("second", &base)))
		})
	}
}

func TestUniQueueDigestEviction(t *testing.T) {
	q := newUniQueue()
	first := blockAtHeight(t, 12, 0)
	second := *first
	require.NoError(t, second.Finalize(nil, time.Unix(1, 0)))
	require.True(t, q.enque(newPeerBlock("shared", first)))
	require.True(t, q.enque(newPeerBlock("shared", &second)))
	for i := 2; i < maxBlocksPerHeight; i++ {
		require.True(t, q.enque(newPeerBlock(strconv.Itoa(i), blockAtHeight(t, 12, uint64(i)))))
	}
	require.True(t, q.enque(newPeerBlock("next", blockAtHeight(t, 12, 100))))
	require.True(t, q.lossy)
	require.Len(t, q.hashes, maxBlocksPerHeight)
	require.Equal(t, 1, q.perPeer["shared"])
	require.False(t, q.enque(newPeerBlock("duplicate", &second)))
	require.False(t, q.evictOverShare())

	blocks, lossy := q.dequeAll()
	require.Len(t, blocks, maxBlocksPerHeight)
	require.True(t, lossy)
	require.Empty(t, q.blocks)
	require.Empty(t, q.hashes)
	require.Empty(t, q.perPeer)
	require.False(t, q.lossy)
	require.True(t, q.enque(newPeerBlock("shared", first)))
	require.True(t, q.enque(newPeerBlock("shared", &second)))
}

func TestNewBlockSyncerRepeatDecayStep(t *testing.T) {
	for _, step := range []int{-1, 0, 1, 2} {
		t.Run(strconv.Itoa(step), func(t *testing.T) {
			cfg := DefaultConfig
			cfg.RepeatDecayStep = step
			bs, err := NewBlockSyncer(cfg, nil, nil, nil, nil, nil, nil, nil)
			if step <= 0 {
				require.EqualError(t, err, "RepeatDecayStep must be greater than zero")
				require.Nil(t, bs)
			} else {
				require.NoError(t, err)
				require.Equal(t, step, bs.(*blockSyncer).cfg.RepeatDecayStep)
			}
		})
	}
}
