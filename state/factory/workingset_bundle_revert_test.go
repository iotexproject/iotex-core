// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
)

// TestMint_BundleRevertAfterFinalizedAction covers a bundle that fails after
// one of its actions already ran through. On statedb the pre-bundle snapshot
// reverts cleanly, the bundle is dropped and minting continues. On the erigon
// secondary store FinalizeTx has dropped the revert journal, so the snapshot
// can no longer be reverted; the revert returns that as an error, and Mint
// closes the working set so the erigon read transaction is released before
// the factory stops.
func TestMint_BundleRevertAfterFinalizedAction(t *testing.T) {
	for _, withHistory := range []bool{false, true} {
		name := "statedb"
		if withHistory {
			name = "erigon"
		}
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			// sender 26 runs first and succeeds, sender 28 fails in Handle;
			// both are at their first nonce so the continuity gate lets the
			// bundle run and the revert path is exercised.
			proposer, validator, ctx := newPoisonMintEnv(t, &poisonProtocol{stage: failHandle}, withHistory, context.Background())
			ok, poison := makeTransferFrom(t, 26, 1, 1), makeTransferFrom(t, 28, 1, 1)
			ap := bundleActPool(t, ok, poison)

			var (
				blk      *block.Block
				err      error
				panicked any
			)
			func() {
				defer func() { panicked = recover() }()
				blk, err = proposer.Mint(ctx, ap, identityset.PrivateKey(27))
			}()
			require.Nil(panicked, "bundle revert must not panic")
			require.NoError(err)
			require.Empty(blk.Actions, "the failed or skipped multi-action bundle must be left out")
			require.NoError(validator.Validate(ctx, blk))
		})
	}
}

// Successful bundles leave the rollback budget intact; failed bundles spend it.
func TestMint_SkipsBundleOverRollbackBudget(t *testing.T) {
	for _, priorFailure := range []bool{false, true} {
		name := "after-success"
		if priorFailure {
			name = "after-rollback"
		}
		t.Run(name, func(t *testing.T) {
			proposer, validator, ctx := newPoisonMintEnv(t, &poisonProtocol{stage: failHandle}, false, context.Background())
			blkCtx := protocol.MustGetBlockCtx(ctx)
			g := genesis.TestDefault()
			blkCtx.GasLimit = g.BlockGasLimitByHeight(1)
			ctx = protocol.WithBlockCtx(ctx, blkCtx)
			bp := actpool.NewBundlePool(g)
			prior := action.NewBundle()
			require.NoError(t, prior.Add(makeTransferFrom(t, 26, 1, 1)))
			nonce := uint64(2)
			if priorFailure {
				// The first action consumes gas before the second fails.
				require.NoError(t, prior.Add(makeTransferFrom(t, 28, 1, 1)))
				nonce = 1
			}
			prior.SetTargetBlockHeight(1)
			require.NoError(t, bp.AddBundle(ctx, identityset.Address(26), "prior", prior))
			expensive := signFrom(t, 26, nonce, 1, blkCtx.GasLimit/10, func(b *action.EnvelopeBuilder) *action.EnvelopeBuilder {
				return b.SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(29).String(), nil))
			})
			pending := makeTransferFrom(t, 26, nonce, 1)
			bundle := action.NewBundle()
			require.NoError(t, bundle.Add(expensive))
			bundle.SetTargetBlockHeight(1)
			require.NoError(t, bp.AddBundle(ctx, identityset.Address(26), "expensive", bundle))
			ap := mock_actpool.NewMockActPool(gomock.NewController(t))
			ap.EXPECT().BundlePool().Return(bp)
			ap.EXPECT().PendingActionMap().Return(map[string][]*action.SealedEnvelope{
				identityset.Address(26).String(): {pending},
			})
			blk, err := proposer.Mint(ctx, ap, identityset.PrivateKey(27))
			require.NoError(t, err)
			wantAction := expensive
			if priorFailure {
				require.Len(t, blk.Actions, 1)
				wantAction = pending
			} else {
				require.Len(t, blk.Actions, 2)
			}
			want, err := wantAction.Hash()
			require.NoError(t, err)
			got, err := blk.Actions[len(blk.Actions)-1].Hash()
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.NoError(t, validator.Validate(ctx, blk))
		})
	}
}
