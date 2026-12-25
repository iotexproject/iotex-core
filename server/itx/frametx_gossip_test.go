// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func makeGossipFrameTxPB(t *testing.T, chainID uint32, sender common.Address, nonce uint64) *iotextypes.Action {
	t.Helper()
	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   nonce,
		Sender:  sender,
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
	selp, err := action.NewFrameTxSealedEnvelope(chainID, 4689, ftx)
	require.NoError(t, err)
	return selp.Proto()
}

func TestActionBroadcastVerifier_FrameTxForkGating(t *testing.T) {
	r := require.New(t)
	senderEth := common.HexToAddress("0x1111111111111111111111111111111111111111")
	pb := makeGossipFrameTxPB(t, 1, senderEth, 0)

	// Pre-fork: FrameTx gossip must be rejected.
	preForkVerifier := newActionBroadcastVerifier(4689, func() bool { return false })
	_, err := preForkVerifier(pb)
	r.ErrorIs(err, action.ErrInvalidAct)

	// Post-fork: FrameTx gossip is accepted and returns empty key so dispatcher
	// budgets against the authenticated publisher peer instead of claimed sender.
	postForkVerifier := newActionBroadcastVerifier(4689, func() bool { return true })
	key, err := postForkVerifier(pb)
	r.NoError(err)
	r.Empty(key)

	// Gossip prefix validator: accepts valid FrameTx once, then ignores duplicate
	// by inner tx hash without re-calling validate.
	validateCalls := 0
	okValidator := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
		validateCalls++
		return nil
	})
	r.False(okValidator.shouldIgnore("peer-1", pb))
	r.True(okValidator.shouldIgnore("peer-2", pb), "duplicate tx hash must be ignored")
	r.Equal(1, validateCalls)

	// Already-in-pool sentinel causes ignore (no re-relay).
	alreadySeenV := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
		return chainservice.ErrFrameTxAlreadySeen
	})
	r.True(alreadySeenV.shouldIgnore("peer-1", pb))

	// Wrong outer chainID is ignored.
	wrongChainPB := makeGossipFrameTxPB(t, 2, senderEth, 99)
	r.True(okValidator.shouldIgnore("peer-1", wrongChainPB))

	// Failing VERIFY prefix is ignored for both single Action and FrameTx-only batch.
	failValidator := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
		return errors.New("verify prefix failed")
	})
	r.True(failValidator.shouldIgnore("peer-1", pb))
	r.True(failValidator.shouldIgnore("peer-1", &iotextypes.Actions{Actions: []*iotextypes.Action{pb}}))
}

func TestFrameTxGossip_PeerIsolationAndPartialBatchPreservation(t *testing.T) {
	r := require.New(t)
	senderEth := common.HexToAddress("0x2222222222222222222222222222222222222222")

	// 1. A single spamming peer must exhaust ONLY its own per-peer quota and NEVER
	// drain the global limiter for honest peers (Must-fix #3).
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	attackerAccepted := 0
	for i := 0; i < _frameTxGossipGlobalBurst*3; i++ {
		pb := makeGossipFrameTxPB(t, 1, senderEth, uint64(i))
		if !v.shouldIgnore("attacker-peer", pb) {
			attackerAccepted++
		}
	}
	r.Equal(_frameTxGossipPeerBurst, attackerAccepted, "attacker must be capped at peer burst")

	// 20 honest peers each send a distinct valid FrameTx — all 20 must succeed!
	honestAccepted := 0
	for i := 0; i < 20; i++ {
		pb := makeGossipFrameTxPB(t, 1, senderEth, uint64(10_000+i))
		if !v.shouldIgnore(fmt.Sprintf("honest-peer-%d", i), pb) {
			honestAccepted++
		}
	}
	r.Equal(20, honestAccepted, "honest peers must not be starved by one spamming peer")

	// 2. Invalid FrameTxs from 40 distinct peers MUST NOT drain globalLimiter
	// so honest valid FrameTxs are never starved (Must-Fix 5).
	vInvalid := newFrameTxGossipValidator(1, 4689, func(selp *action.SealedEnvelope) error {
		if selp.Nonce() < 1000 {
			return errors.New("invalid verify prefix")
		}
		return nil
	})
	for i := 0; i < 40; i++ {
		badPB := makeGossipFrameTxPB(t, 1, senderEth, uint64(i))
		r.True(vInvalid.shouldIgnore(fmt.Sprintf("sybil-peer-%d", i), badPB))
	}
	honestAfterSpam := makeGossipFrameTxPB(t, 1, senderEth, 2000)
	r.False(vInvalid.shouldIgnore("honest-peer-after-spam", honestAfterSpam),
		"40 invalid FrameTxs from different peers must not consume globalLimiter")

	// 3. Partial batch preservation (IIP-64 §8.2.5): in a mixed *iotextypes.Actions
	// batch carrying an ordinary transfer, a valid FrameTx, and an invalid/seen/over-quota
	// FrameTx, ONLY the affected FrameTx is skipped; the batch is accepted and
	// filterDeliveredBatch delivers the ordinary transfer and valid FrameTx.
	tsf, err := action.SignedTransfer(
		identityset.Address(2).String(),
		identityset.PrivateKey(1),
		1,
		big.NewInt(100),
		nil,
		10_000,
		big.NewInt(1),
	)
	r.NoError(err)
	goodFrame := makeGossipFrameTxPB(t, 1, senderEth, 50_001)
	badFrame := makeGossipFrameTxPB(t, 1, senderEth, 50_002)
	batchValidator := newFrameTxGossipValidator(1, 4689, func(selp *action.SealedEnvelope) error {
		if selp.Nonce() == 50_002 {
			return errors.New("verify failed")
		}
		return nil
	})
	mixedBatch := &iotextypes.Actions{
		Actions: []*iotextypes.Action{tsf.Proto(), goodFrame, badFrame},
	}
	r.False(batchValidator.shouldIgnore("mixed-batch-peer", mixedBatch),
		"mixed batch with valid transfer and valid FrameTx must not be dropped wholesale")
	delivered := batchValidator.filterDeliveredBatch(mixedBatch)
	r.Len(delivered.GetActions(), 2, "only the invalid FrameTx must be skipped")
	r.Equal(tsf.Proto().GetEncoding(), delivered.GetActions()[0].GetEncoding())

	// A second batch containing the already-seen goodFrame alongside an ordinary
	// transfer must still deliver the ordinary transfer and skip ONLY goodFrame.
	seenBatch := &iotextypes.Actions{
		Actions: []*iotextypes.Action{tsf.Proto(), goodFrame},
	}
	r.False(batchValidator.shouldIgnore("mixed-batch-peer-2", seenBatch),
		"batch with already-seen FrameTx + ordinary transfer must still accept the transfer")
	delivered2 := batchValidator.filterDeliveredBatch(seenBatch)
	r.Len(delivered2.GetActions(), 1, "already-seen FrameTx must be skipped while transfer survives")
	r.Equal(tsf.Proto().GetEncoding(), delivered2.GetActions()[0].GetEncoding())

	// A batch consisting ONLY of invalid/seen FrameTxs is ignored completely.
	pureBadBatch := &iotextypes.Actions{
		Actions: []*iotextypes.Action{badFrame, goodFrame},
	}
	r.True(batchValidator.shouldIgnore("pure-bad-peer", pureBadBatch),
		"batch with zero surviving valid actions must be ignored")
}
