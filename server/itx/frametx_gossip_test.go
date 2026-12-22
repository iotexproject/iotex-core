// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
)

func TestActionBroadcastVerifier_FrameTxForkGating(t *testing.T) {
	r := require.New(t)
	senderEth := common.HexToAddress("0x1111111111111111111111111111111111111111")

	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   0,
		Sender:  senderEth,
		Fees: types.Fees{
			MaxFee:               uint256.NewInt(1_000_000_000_000_000),
			MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000),
		},
		Frames: []types.Frame{
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecutionAndPayment,
				GasLimits: types.Limits{Execution: 50_000},
				Value:     new(uint256.Int),
			},
		},
	})
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ftx)
	r.NoError(err)
	pb := selp.Proto()

	// Pre-fork: FrameTx gossip must be rejected.
	preForkVerifier := newActionBroadcastVerifier(4689, func() bool { return false })
	_, err = preForkVerifier(pb)
	r.ErrorIs(err, action.ErrInvalidAct)

	// Post-fork: FrameTx gossip is accepted and returns empty key so dispatcher
	// budgets against the authenticated publisher peer instead of claimed sender.
	postForkVerifier := newActionBroadcastVerifier(4689, func() bool { return true })
	key, err := postForkVerifier(pb)
	r.NoError(err)
	r.Empty(key)

	// Gossip prefix validator: accepts valid FrameTx, ignores failing VERIFY
	// prefix (both single Action and batched Actions), and enforces per-peer budget.
	okValidator := newFrameTxGossipValidator(4689, func(*action.SealedEnvelope) error { return nil })
	r.False(okValidator.shouldIgnore("peer-1", pb))

	failValidator := newFrameTxGossipValidator(4689, func(*action.SealedEnvelope) error {
		return errors.New("verify prefix failed")
	})
	r.True(failValidator.shouldIgnore("peer-1", pb))
	r.True(failValidator.shouldIgnore("peer-1", &iotextypes.Actions{Actions: []*iotextypes.Action{pb}}))

	budgetValidator := newFrameTxGossipValidator(4689, func(*action.SealedEnvelope) error { return nil })
	accepted := 0
	for i := 0; i < _frameTxGossipPeerBurst+5; i++ {
		if !budgetValidator.shouldIgnore("peer-burst", pb) {
			accepted++
		}
	}
	r.Equal(_frameTxGossipPeerBurst, accepted)
}
