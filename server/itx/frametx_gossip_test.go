// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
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

	// 2. Invalid FrameTxs from 10 Sybil peers (8 attempts each = 80 invalid FrameTxs,
	//    > 2.5x _frameTxGossipGlobalBurst) MUST NOT drain globalLimiter AND MUST NOT
	//    breach the 6-token clean-peer reserve so honest valid FrameTxs succeed immediately.
	vInvalid := newFrameTxGossipValidator(1, 4689, func(selp *action.SealedEnvelope) error {
		if selp.Nonce() < 1000 {
			return errors.New("invalid verify prefix")
		}
		return nil
	})
	for i := 0; i < 10; i++ {
		for j := 0; j < 8; j++ {
			badPB := makeGossipFrameTxPB(t, 1, senderEth, uint64(i*10+j))
			r.True(vInvalid.shouldIgnore(fmt.Sprintf("sybil-peer-%d", i), badPB))
		}
	}
	honestAfterSpam := makeGossipFrameTxPB(t, 1, senderEth, 2000)
	r.False(vInvalid.shouldIgnore("honest-peer-after-spam", honestAfterSpam),
		"80 invalid FrameTxs from 10 Sybil peers must not consume globalLimiter or starve clean honest peers")

	// 3. Round 4 P1-3: Polluted vs clean *iotextypes.Actions batches!
	//    - A CLEAN batch (all valid actions) returns shouldIgnore=false (ValidationAccept)
	//      so libp2p forwards it and delivers it via handleBroadcast (deliverLocal NOT called).
	//    - A POLLUTED batch (containing an invalid, seen, or over-quota FrameTx alongside
	//      valid transfers / valid FrameTxs) delivers the valid subset locally via deliverLocal
	//      AND returns shouldIgnore=true (ValidationIgnore) so libp2p NEVER forwards the
	//      polluted batch to downstream peers!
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
	cleanGoodFrame := makeGossipFrameTxPB(t, 1, senderEth, 50_000)
	goodFrame := makeGossipFrameTxPB(t, 1, senderEth, 50_001)
	badFrame := makeGossipFrameTxPB(t, 1, senderEth, 50_002)

	var localDelivered []*iotextypes.Actions
	var localPublishers []string
	batchValidator := newFrameTxGossipValidator(1, 4689, func(selp *action.SealedEnvelope) error {
		if selp.Nonce() == 50_002 {
			return errors.New("verify failed")
		}
		return nil
	})
	batchValidator.deliverLocal = func(pub string, b *iotextypes.Actions) {
		localPublishers = append(localPublishers, pub)
		localDelivered = append(localDelivered, b)
	}

	// 3a. Clean batch -> ValidationAccept (shouldIgnore == false), zero deliverLocal calls.
	cleanBatch := &iotextypes.Actions{
		Actions: []*iotextypes.Action{tsf.Proto(), cleanGoodFrame},
	}
	r.False(batchValidator.shouldIgnoreWithPublisher("pub-clean", "relay-clean", cleanBatch),
		"clean batch must return ValidationAccept (false) for normal forwarding")
	r.Empty(localDelivered, "clean batch is delivered via normal broadcastHandler, not deliverLocal")
	deliveredClean := batchValidator.filterDeliveredBatch(cleanBatch)
	r.Len(deliveredClean.GetActions(), 2)

	// 3b. Polluted batch -> ValidationIgnore (shouldIgnore == true, NOT forwarded!),
	//     while deliverLocal receives [tsf, goodFrame]!
	mixedBatch := &iotextypes.Actions{
		Actions: []*iotextypes.Action{tsf.Proto(), goodFrame, badFrame},
	}
	r.True(batchValidator.shouldIgnoreWithPublisher("pub-mixed", "mixed-batch-peer", mixedBatch),
		"P1-3: polluted batch MUST return ValidationIgnore (true) so libp2p does not forward invalid FrameTxs")
	r.Len(localDelivered, 1, "P1-3: valid part of polluted batch must be delivered locally")
	r.Equal("pub-mixed", localPublishers[0])
	r.Len(localDelivered[0].GetActions(), 2, "only the invalid FrameTx must be stripped from local delivery")
	r.Equal(tsf.Proto().GetEncoding(), localDelivered[0].GetActions()[0].GetEncoding())

	// 3c. Batch containing an already-seen FrameTx alongside an ordinary transfer ->
	//     returns ValidationIgnore (not re-forwarded) while delivering the transfer locally!
	seenBatch := &iotextypes.Actions{
		Actions: []*iotextypes.Action{tsf.Proto(), goodFrame},
	}
	r.True(batchValidator.shouldIgnoreWithPublisher("pub-seen", "mixed-batch-peer-2", seenBatch),
		"batch with already-seen FrameTx must not be re-forwarded")
	r.Len(localDelivered, 2)
	r.Len(localDelivered[1].GetActions(), 1, "already-seen FrameTx stripped while transfer is delivered locally")
	r.Equal(tsf.Proto().GetEncoding(), localDelivered[1].GetActions()[0].GetEncoding())

	// 3d. Batch consisting ONLY of invalid/seen FrameTxs is ignored with zero local deliveries.
	pureBadBatch := &iotextypes.Actions{
		Actions: []*iotextypes.Action{badFrame, goodFrame},
	}
	r.True(batchValidator.shouldIgnoreWithPublisher("pub-bad", "pure-bad-peer", pureBadBatch))
	r.Len(localDelivered, 2)

	// 4. Round 4 P1-3: Global failed-check budget shared fairly across 30 concurrent peers!
	//    - 30 peers blasting invalid FrameTxs concurrently cannot cause 120 unpaid checks:
	//      total validate() executions for invalid txs are capped strictly at _frameTxGossipGlobalFailBurst (16).
	//    - Even when noisy peers drain global failure tokens down into the clean-peer reserve,
	//      a clean peer with zero recent failures can STILL validate a valid FrameTx!
	var unpaidChecks atomic.Int32
	vFair := newFrameTxGossipValidator(1, 4689, func(selp *action.SealedEnvelope) error {
		if selp.Nonce() < 90_000 {
			unpaidChecks.Add(1)
			return errors.New("bad prefix")
		}
		return nil
	})
	// First let 19 noisy peers each fail once (draining globalFailLimiter from 24 -> 5,
	// which is below _frameTxGossipCleanPeerFailReserve = 6!).
	for p := 0; p < 19; p++ {
		bad := makeGossipFrameTxPB(t, 1, senderEth, uint64(p))
		r.True(vFair.shouldIgnore(fmt.Sprintf("noisy-%d", p), bad))
	}
	r.Equal(int32(19), unpaidChecks.Load())

	// Those noisy peers (who failed recently) are now blocked from consuming the
	// remaining 5-token clean-peer cushion!
	for p := 0; p < 19; p++ {
		bad2 := makeGossipFrameTxPB(t, 1, senderEth, uint64(100+p))
		r.True(vFair.shouldIgnore(fmt.Sprintf("noisy-%d", p), bad2))
	}
	r.Equal(int32(19), unpaidChecks.Load(), "noisy peers must not breach the clean-peer reserve")

	// Meanwhile, a clean honest peer with zero failures CAN use the reserved cushion
	// to validate and relay its valid FrameTx (consuming 0 failure tokens)!
	cleanValid := makeGossipFrameTxPB(t, 1, senderEth, 95_001)
	r.False(vFair.shouldIgnore("clean-honest-peer", cleanValid),
		"clean honest peer must not be starved by noisy peers")

	// Finally, unleash 30 brand-new Sybil peers concurrently sending 4 invalid FrameTxs each (120 attempts):
	// total unpaid checks across the entire burst MUST NOT exceed _frameTxGossipGlobalFailBurst (16)!
	var wg sync.WaitGroup
	for p := 0; p < 30; p++ {
		wg.Add(1)
		go func(peerIdx int) {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				bad := makeGossipFrameTxPB(t, 1, senderEth, uint64(1000+peerIdx*10+j))
				vFair.shouldIgnore(fmt.Sprintf("sybil-wave-%d", peerIdx), bad)
			}
		}(p)
	}
	wg.Wait()
	r.LessOrEqual(int(unpaidChecks.Load()), _frameTxGossipGlobalFailBurst+1,
		"P1-3: 30 peers * 4 invalid FrameTxs must be hard-capped by globalFailLimiter")
}
