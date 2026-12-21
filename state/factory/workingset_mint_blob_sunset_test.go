// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestMint_BlobSunsetDoesNotDeleteQueue verifies the fork-boundary mint guard:
//  1. A blob whose nonce is already consumed (e.g. confirmed in block H-1 before
//     the actpool resets) is skipped without popping the sender or deleting its
//     queue, so valid later nonces can still be minted in block H.
//  2. An unconfirmed blob skips the sender without deleting its queue, leaving
//     eviction to Reset against committed state.
func TestMint_BlobSunsetDoesNotDeleteQueue(t *testing.T) {
	r := require.New(t)
	c := newCapChain(t)
	sdb := c.proposer.(*stateDB)

	ctx := protocol.WithRegistry(c.ctx(), sdb.registry)
	g := genesis.MustExtractGenesisContext(ctx)
	g.ToBeEnabledBlockHeight = c.tip.Height + 1
	ctx = protocol.WithFeatureCtx(genesis.WithGenesisContext(ctx, g))
	r.True(protocol.MustGetFeatureCtx(ctx).DisableBlobAndKZG)

	ws, err := sdb.newWorkingSet(ctx, c.tip.Height+1)
	r.NoError(err)
	defer ws.Close()

	fee := new(big.Int).Mul(big.NewInt(2), big.NewInt(action.InitialBaseFee))
	makeBlob := func(nonce uint64) *action.SealedEnvelope {
		elp := (&action.EnvelopeBuilder{}).SetTxType(action.BlobTxType).SetChainID(1).
			SetNonce(nonce).SetGasLimit(100000).SetDynamicGas(fee, fee).
			SetBlobTxData(uint256.NewInt(10), []common.Hash{{1}}, nil).
			SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(29).String(), nil)).Build()
		selp, err := action.Sign(elp, identityset.PrivateKey(25))
		r.NoError(err)
		return selp
	}

	pending := c.pendingNonce(25)
	r.Greater(pending, uint64(0), "fixture sender must have a consumed nonce below pending")

	// Case 1: consumed blob nonce (already included in H-1) -> skip without pop or delete.
	consumedBlob := makeBlob(pending - 1)
	pop, del, receipt, err := ws.validateAndRun(ctx, sdb.registry, consumedBlob, protocol.MustGetBlockCtx(ctx).GasLimit, 0, 6, true)
	r.NoError(err)
	r.False(pop, "consumed blob must not pop the sender so later valid nonces can mint")
	r.False(del, "mint guard must never delete the sender's actpool queue")
	r.Nil(receipt)

	// Case 2: unconfirmed blob nonce -> pop sender for this block, still do not delete queue.
	unconfirmedBlob := makeBlob(pending)
	pop, del, receipt, err = ws.validateAndRun(ctx, sdb.registry, unconfirmedBlob, protocol.MustGetBlockCtx(ctx).GasLimit, 0, 6, true)
	r.NoError(err)
	r.True(pop, "unconfirmed blob must skip the sender for this block")
	r.False(del, "mint guard must leave queue eviction to Reset")
	r.Nil(receipt)
}
