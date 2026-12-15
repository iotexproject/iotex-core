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
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestMint_BlobFeeCapHoldBack checks the producer's blob fee cap hold-back:
// a blob tx whose cap is below the parent block's blob price waits for a
// later block.
func TestMint_BlobFeeCapHoldBack(t *testing.T) {
	r := require.New(t)
	c := newCapChain(t)
	sdb := c.proposer.(*stateDB)

	// a parent excess whose blob price is 2; this block's excess is 0
	var tipExcess uint64
	for protocol.CalcBlobFee(tipExcess).Cmp(big.NewInt(2)) < 0 {
		tipExcess += 1 << 16
	}

	run := func(blobFeeCap uint64) (bool, bool, *action.Receipt) {
		ctx := protocol.WithRegistry(c.ctx(), sdb.registry)
		bc := protocol.MustGetBlockchainCtx(ctx)
		bc.Tip.ExcessBlobGas = tipExcess
		ctx = protocol.WithBlockchainCtx(ctx, bc)
		r.Zero(protocol.MustGetBlockCtx(ctx).ExcessBlobGas)
		ws, err := sdb.newWorkingSet(ctx, c.tip.Height+1)
		r.NoError(err)
		defer ws.Close()
		fee := new(big.Int).Mul(big.NewInt(2), big.NewInt(action.InitialBaseFee))
		elp := (&action.EnvelopeBuilder{}).SetTxType(action.BlobTxType).SetChainID(1).
			SetNonce(c.pendingNonce(25)).SetGasLimit(100000).SetDynamicGas(fee, fee).
			SetBlobTxData(uint256.NewInt(blobFeeCap), []common.Hash{{1}}, nil).
			SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(29).String(), nil)).Build()
		selp, err := action.Sign(elp, identityset.PrivateKey(25))
		r.NoError(err)
		pop, del, receipt, err := ws.validateAndRun(ctx, sdb.registry, selp, protocol.MustGetBlockCtx(ctx).GasLimit, 0, 6, true)
		r.NoError(err)
		return pop, del, receipt
	}

	skipped := skipCount(t, "blob_fee_cap", "Transfer")
	pop, del, receipt := run(1)
	r.True(pop, "the sender waits for a later block")
	r.False(del, "the tx stays in the pool")
	r.Nil(receipt)
	r.Equal(skipped+1, skipCount(t, "blob_fee_cap", "Transfer"))

	pop, del, receipt = run(2)
	r.False(pop)
	r.False(del)
	r.NotNil(receipt)
	r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
	r.Zero(receipt.BlobGasPrice.Cmp(big.NewInt(2)), "blob gas price of the receipt")
}
