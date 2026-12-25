// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
)

func TestFrameTxRPCTransactionMarshal(t *testing.T) {
	r := require.New(t)
	sender := common.HexToAddress("0x000000000000000000000000000000000000cafe")
	target := common.HexToAddress("0x000000000000000000000000000000000000b0b1")
	ethTx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   7,
		Sender:  sender,
		Fees: types.Fees{
			MaxFee:               uint256.NewInt(100_000_000),
			MaxPriorityFeePerGas: uint256.NewInt(2),
		},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
			{Mode: types.ModeSender, Target: &target, Value: uint256.NewInt(1234), GasLimits: types.Limits{Execution: 30_000}},
		},
	})
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ethTx)
	r.NoError(err)
	r.Nil(selp.SrcPubkey())

	res, err := (&getTransactionResult{
		ethTx:   ethTx,
		receipt: &action.Receipt{BlockHeight: 42, TxIndex: 1, GasConsumed: 45_000, EffectiveGasPrice: uint256.NewInt(12).ToBig()},
		pubkey:  selp.SrcPubkey(),
	}).MarshalJSON()
	r.NoError(err)

	var decoded map[string]any
	r.NoError(json.Unmarshal(res, &decoded))
	r.Equal("0x6", decoded["type"])
	r.Equal(sender.Hex(), decoded["from"])
	r.Equal("0x7", decoded["nonce"])
	r.Equal("0x1251", decoded["chainId"])
	r.Equal("0x5f5e100", decoded["maxFee"])
	r.Equal("0xc", decoded["gasPrice"])
	frames, ok := decoded["frames"].([]any)
	r.True(ok)
	r.Len(frames, 2)

	// Receipt helper must not panic when ethTx.To() is nil (FrameTx) and must
	// expose payer + per-frame frameReceipts on FrameTx receipts (IIP-64 / P2-11).
	receipt := &action.Receipt{
		Status:            0, // overall failure while frame 0/1 succeeded
		BlockHeight:       42,
		TxIndex:           1,
		GasConsumed:       45_000,
		EffectiveGasPrice: uint256.NewInt(12).ToBig(),
		Payer:             selp.SenderAddress().String(),
		FrameReceipts: []*action.FrameReceipt{
			{Status: 1, GasUsed: 20_000},
			{Status: 0, GasUsed: 25_000},
		},
	}
	to, contractAddr, err := getRecipientAndContractAddrFromAction(selp, receipt)
	r.NoError(err)
	r.Nil(to)
	r.Nil(contractAddr)

	receiptJSON, err := (&getReceiptResult{
		from:            selp.SenderAddress(),
		to:              to,
		contractAddress: contractAddr,
		receipt:         receipt,
		txType:          uint(ethTx.Type()),
	}).MarshalJSON()
	r.NoError(err)
	var decodedReceipt map[string]any
	r.NoError(json.Unmarshal(receiptJSON, &decodedReceipt))
	r.Equal("0x6", decodedReceipt["type"])
	r.Nil(decodedReceipt["to"])
	r.Equal(strings.ToLower(sender.Hex()), decodedReceipt["from"])
	r.Equal(strings.ToLower(sender.Hex()), decodedReceipt["payer"])
	frList, ok := decodedReceipt["frameReceipts"].([]any)
	r.True(ok)
	r.Len(frList, 2)
	r.Equal("0x1", frList[0].(map[string]any)["status"])
	r.Equal("0x4e20", frList[0].(map[string]any)["gasUsed"])
	r.Equal("0x0", frList[1].(map[string]any)["status"])
	r.Equal("0x61a8", frList[1].(map[string]any)["gasUsed"])

	// Non-FrameTx receipt omits payer and frameReceipts completely.
	plainReceiptJSON, err := (&getReceiptResult{
		from:    selp.SenderAddress(),
		receipt: &action.Receipt{Status: 1, BlockHeight: 42, GasConsumed: 21_000},
		txType:  types.DynamicFeeTxType,
	}).MarshalJSON()
	r.NoError(err)
	var decodedPlain map[string]any
	r.NoError(json.Unmarshal(plainReceiptJSON, &decodedPlain))
	_, hasPayer := decodedPlain["payer"]
	_, hasFrameReceipts := decodedPlain["frameReceipts"]
	r.False(hasPayer)
	r.False(hasFrameReceipts)
}
