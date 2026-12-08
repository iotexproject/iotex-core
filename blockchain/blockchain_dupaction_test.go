// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockchain_test

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestValidateBlockDuplicateAction checks that ValidateBlock rejects a
// repeated action from Okhotsk on and leaves earlier heights to the rules they
// were produced under.
func TestValidateBlockDuplicateAction(t *testing.T) {
	const blkHeight = 1
	// setup returns a chain with no block validator, so ValidateBlock's own
	// checks are the only ones run, with the honest block and its twins
	setup := func(t *testing.T, okhotskHeight uint64) (blockchain.Blockchain, *block.Block, func(...int) *block.Block) {
		r := require.New(t)
		g := genesis.TestDefault()
		g.OkhotskBlockHeight = okhotskHeight
		ctx := context.Background()
		dao := blockdao.NewBlockDAOWithIndexersAndCache(newCommitTestStore(t), nil, 16)
		bc := blockchain.NewBlockchain(blockchain.DefaultConfig, g, dao, nil)
		r.NoError(bc.Start(ctx))
		t.Cleanup(func() { r.NoError(bc.Stop(ctx)) })

		acts := make([]*action.SealedEnvelope, 0, 3)
		for nonce := uint64(1); nonce <= 3; nonce++ {
			act, err := action.SignedTransfer(identityset.Address(1).String(), identityset.PrivateKey(0),
				nonce, big.NewInt(1), nil, 100000, big.NewInt(10))
			r.NoError(err)
			acts = append(acts, act)
		}
		blk, err := block.NewTestingBuilder().
			SetHeight(blkHeight).
			SetVersion(1).
			SetPrevBlockHash(g.Hash()).
			SetTimeStamp(time.Unix(1700000001, 0)).
			AddActions(acts...).
			SignAndBuild(identityset.PrivateKey(1))
		r.NoError(err)
		// twin reuses the honest header over the actions at the given indices
		twin := func(idx ...int) *block.Block {
			dup := blk
			dup.Actions = make([]*action.SealedEnvelope, 0, len(idx))
			for _, i := range idx {
				dup.Actions = append(dup.Actions, acts[i])
			}
			return &dup
		}
		return bc, &blk, twin
	}

	t.Run("rejected from Okhotsk on", func(t *testing.T) {
		for _, okhotskHeight := range []uint64{0, blkHeight} {
			r := require.New(t)
			bc, blk, twin := setup(t, okhotskHeight)
			r.NoError(bc.ValidateBlock(blk))

			dup := twin(0, 1, 2, 2)
			// same header and tx root as the honest block
			r.Equal(blk.HashBlock(), dup.HashBlock())
			r.NoError(dup.VerifyTxRoot())
			r.ErrorIs(bc.ValidateBlock(dup), block.ErrDuplicateAction)
			// a repeat that also breaks the tx root fails on the root first
			r.ErrorIs(bc.ValidateBlock(twin(0, 0, 1, 2)), block.ErrTxRootMismatch)
			// the honest block is unaffected
			r.NoError(bc.ValidateBlock(blk))
		}
	})
	t.Run("not checked before Okhotsk", func(t *testing.T) {
		r := require.New(t)
		bc, blk, twin := setup(t, blkHeight+1)
		r.NoError(bc.ValidateBlock(blk))
		// pre-Okhotsk blocks pass the duplicate check untouched
		r.NoError(bc.ValidateBlock(twin(0, 1, 2, 2)))
		// while the tx root is still enforced
		r.ErrorIs(bc.ValidateBlock(twin(0, 1)), block.ErrTxRootMismatch)
	})
}
