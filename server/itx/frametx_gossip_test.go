// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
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

	// Gossip prefix validator: accepts valid FrameTx, does NOT mark seen before
	// actpool accepts it, and ignores duplicate by inner tx hash once OnAdded runs.
	validateCalls := 0
	okValidator := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
		validateCalls++
		return nil
	})
	r.False(okValidator.shouldIgnore("peer-1", pb))
	r.False(okValidator.shouldIgnore("peer-2", pb), "not yet accepted by pool so later copy must still be delivered")
	r.Equal(2, validateCalls)
	selp, err := okValidator.deserializer.ActionToSealedEnvelope(pb)
	r.NoError(err)
	okValidator.OnAdded(context.Background(), selp)
	r.True(okValidator.shouldIgnore("peer-3", pb), "duplicate tx hash must be ignored after pool acceptance")
	r.Equal(2, validateCalls)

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

	// 1. A single spamming peer must exhaust ONLY its own per-peer gas quota and NEVER
	// drain the global gas limiter for honest peers (Must-fix #3 / Round 6 Item G).
	// Each test tx declares 50,000 prefix gas; per-peer burst is 12,000,000 gas -> 240 txs.
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	attackerAccepted := 0
	for i := 0; i < 300; i++ {
		pb := makeGossipFrameTxPB(t, 1, senderEth, uint64(i))
		if !v.shouldIgnore("attacker-peer", pb) {
			attackerAccepted++
		}
	}
	r.LessOrEqual(attackerAccepted, _frameTxGossipPeerGasBurst/50_000+5, "attacker must be capped near per-peer gas burst")
	r.GreaterOrEqual(attackerAccepted, _frameTxGossipPeerGasBurst/50_000, "attacker must reach per-peer gas burst")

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

	// 3c. Round 5 P2-5: Batch containing an already-seen FrameTx alongside a valid
	//     ordinary transfer MUST remain forwardable (shouldIgnore == false) so
	//     co-batched ordinary transfers keep propagating across hops, while
	//     filterDeliveredBatch strips the already-seen FrameTx locally!
	goodFrameSelp, err := batchValidator.deserializer.ActionToSealedEnvelope(goodFrame)
	r.NoError(err)
	batchValidator.OnAdded(context.Background(), goodFrameSelp)
	seenBatch := &iotextypes.Actions{
		Actions: []*iotextypes.Action{tsf.Proto(), goodFrame},
	}
	r.False(batchValidator.shouldIgnoreWithPublisher("pub-seen", "mixed-batch-peer-2", seenBatch),
		"P2-5: batch with already-seen FrameTx + valid Transfer must remain forwardable")
	r.Len(localDelivered, 1, "forwardable batch uses normal broadcastHandler + filterDeliveredBatch, not deliverLocal")
	filteredSeen := batchValidator.filterDeliveredBatch(seenBatch)
	r.Len(filteredSeen.GetActions(), 1, "already-seen FrameTx stripped while transfer is delivered locally")
	r.Equal(tsf.Proto().GetEncoding(), filteredSeen.GetActions()[0].GetEncoding())

	// 3d. Batch consisting ONLY of invalid/seen FrameTxs is ignored with zero local deliveries.
	pureBadBatch := &iotextypes.Actions{
		Actions: []*iotextypes.Action{badFrame, goodFrame},
	}
	r.True(batchValidator.shouldIgnoreWithPublisher("pub-bad", "pure-bad-peer", pureBadBatch))
	r.Len(localDelivered, 1)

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
	// since globalFailLimiter only has 5 tokens remaining, hard global floor caps ALL rotating Sybil peers
	// at most 5 more unpaid checks (never 30+!).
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
	r.LessOrEqual(int(unpaidChecks.Load()), _frameTxGossipGlobalFailBurst+_frameTxGossipMaxConcurrentChecks,
		"Round 6 Item F: rotating Sybil peers must be hard-capped by globalFailLimiter")
}

func TestFrameTxGossip_Round5_P2_5_BatchForwardingAnd_P2_6_120AttackingPeers(t *testing.T) {
	r := require.New(t)
	senderEth := common.HexToAddress("0x3333333333333333333333333333333333333333")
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

	// --- Round 6 Item E: Batch forwarding for already-seen vs over-quota vs invalid-prefix ---
	vBatch := newFrameTxGossipValidator(1, 4689, func(selp *action.SealedEnvelope) error {
		switch selp.Nonce() {
		case 1:
			return chainservice.ErrFrameTxAlreadySeen
		case 2:
			return action.ErrTxPoolOverflow
		case 3:
			return action.ErrInvalidAct
		default:
			return nil
		}
	})
	var containedLocal []*iotextypes.Actions
	vBatch.deliverLocal = func(_ string, b *iotextypes.Actions) {
		containedLocal = append(containedLocal, b)
	}

	// (a) [already-seen FrameTx, valid Transfer] -> forwardable (ignore == false)
	alreadySeenFrame := makeGossipFrameTxPB(t, 1, senderEth, 1)
	batchSeen := &iotextypes.Actions{Actions: []*iotextypes.Action{alreadySeenFrame, tsf.Proto()}}
	r.False(vBatch.shouldIgnoreWithPublisher("api-node", "relay-1", batchSeen),
		"[already-seen FrameTx, valid Transfer] must be forwardable (ignore == false)")
	r.Empty(containedLocal)
	r.Len(vBatch.filterDeliveredBatch(batchSeen).GetActions(), 1, "local delivery strips already-seen FrameTx")

	// (b) [pool-over-quota FrameTx, valid Transfer] -> contained (ValidationIgnore == true) per Round 6 Item E / IIP-64 §8.2(5)!
	poolOverflowFrame := makeGossipFrameTxPB(t, 1, senderEth, 2)
	batchPoolOverQuota := &iotextypes.Actions{Actions: []*iotextypes.Action{poolOverflowFrame, tsf.Proto()}}
	r.True(vBatch.shouldIgnoreWithPublisher("api-node", "relay-2", batchPoolOverQuota),
		"Round 6 Item E: [over-quota FrameTx, valid Transfer] MUST return ValidationIgnore (true) so unchecked FrameTx is never forwarded")
	r.Len(containedLocal, 1, "valid Transfer in over-quota batch must still be delivered locally")
	r.Len(containedLocal[0].GetActions(), 1)

	// (c) [peer-limiter-over-quota FrameTx, valid Transfer] -> contained (ValidationIgnore == true) per Round 6 Item E!
	for i := 0; i < _frameTxGossipPeerGasBurst/1_500_000; i++ {
		r.False(vBatch.shouldIgnore("relay-saturated", makeCustomGossipFrameTxPB(t, 1, senderEth, uint64(100+i), 1_500_000, 1_000_000, 1_000, nil)))
	}
	peerOverQuotaFrame := makeCustomGossipFrameTxPB(t, 1, senderEth, 1000, 1_500_000, 1_000_000, 1_000, nil)
	batchPeerOverQuota := &iotextypes.Actions{Actions: []*iotextypes.Action{peerOverQuotaFrame, tsf.Proto()}}
	r.True(vBatch.shouldIgnoreWithPublisher("api-node", "relay-saturated", batchPeerOverQuota),
		"Round 6 Item E: peer-rate over-quota FrameTx co-batched with valid Transfer MUST return ValidationIgnore (true)")
	r.Len(containedLocal, 2, "valid Transfer delivered locally")
	r.Len(containedLocal[1].GetActions(), 1)

	// (d) [invalid-prefix FrameTx, valid Transfer] -> contained (ignore == true), valid Transfer delivered locally!
	invalidPrefixFrame := makeGossipFrameTxPB(t, 1, senderEth, 3)
	batchInvalid := &iotextypes.Actions{Actions: []*iotextypes.Action{invalidPrefixFrame, tsf.Proto()}}
	r.True(vBatch.shouldIgnoreWithPublisher("api-node", "relay-3", batchInvalid),
		"[invalid-prefix FrameTx, valid Transfer] must be contained (ignore == true)")
	r.Len(containedLocal, 3)
	r.Len(containedLocal[2].GetActions(), 1)

	// --- Round 6 Item F: 120 rotating attacking peers are hard-capped, while proven good peers keep passing ---
	const (
		numAttackers = 120
		txsPerAttack = 3
		numHonest    = 20
	)
	var unpaidChecks atomic.Int32
	vFlood := newFrameTxGossipValidator(1, 4689, func(selp *action.SealedEnvelope) error {
		if selp.Nonce() >= 1_000_000 {
			return nil
		}
		unpaidChecks.Add(1)
		return action.ErrInvalidAct
	})
	// Establish honest peers with an initial valid FrameTx before the rotating-ID flood.
	for hIdx := 0; hIdx < numHonest; hIdx++ {
		initGood := makeGossipFrameTxPB(t, 1, senderEth, uint64(1_900_000+hIdx))
		r.False(vFlood.shouldIgnore(fmt.Sprintf("honest-peer-%02d", hIdx), initGood))
	}

	var (
		wg          sync.WaitGroup
		honestAdmit atomic.Int32
		attackAdmit atomic.Int32
	)
	for i := 0; i < numAttackers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			peer := fmt.Sprintf("rotating-attacker-%03d", idx)
			for j := 0; j < txsPerAttack; j++ {
				badPB := makeGossipFrameTxPB(t, 1, senderEth, uint64(idx*10+j))
				if !vFlood.shouldIgnore(peer, badPB) {
					attackAdmit.Add(1)
				}
			}
		}(i)
		if i%6 == 0 && i/6 < numHonest {
			hIdx := i / 6
			wg.Add(1)
			go func(honestIdx int) {
				defer wg.Done()
				goodPB := makeGossipFrameTxPB(t, 1, senderEth, uint64(1_000_000+honestIdx))
				if !vFlood.shouldIgnore(fmt.Sprintf("honest-peer-%02d", honestIdx), goodPB) {
					honestAdmit.Add(1)
				}
			}(hIdx)
		}
	}
	wg.Wait()

	r.Equal(int32(0), attackAdmit.Load(), "0 invalid FrameTxs may pass")
	r.LessOrEqual(int(unpaidChecks.Load()), _frameTxGossipGlobalFailBurst+_frameTxGossipMaxConcurrentChecks,
		"Round 6 Item F: 120 rotating attacker peers must NOT bypass globalFailLimiter")
	r.Equal(int32(numHonest), honestAdmit.Load(),
		"proven honest peers must pass admission even under 120 rotating-ID attacker flood")

	// Also verify a local RPC submission ("") passes even while globalFailLimiter is saturated.
	localValid := makeGossipFrameTxPB(t, 1, senderEth, 2_000_000)
	r.False(vFlood.shouldIgnore("", localValid), "local RPC submission must pass admission")
}

func makeCustomGossipFrameTxPB(
	t *testing.T,
	chainID uint32,
	sender common.Address,
	nonce uint64,
	prefixGas uint64,
	maxFee uint64,
	maxPrio uint64,
	data []byte,
) *iotextypes.Action {
	t.Helper()
	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   nonce,
		Sender:  sender,
		Fees: types.Fees{
			MaxFee:               uint256.NewInt(maxFee),
			MaxPriorityFeePerGas: uint256.NewInt(maxPrio),
		},
		Frames: []types.Frame{
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecutionAndPayment,
				GasLimits: types.Limits{Execution: prefixGas},
				Value:     new(uint256.Int),
				Data:      data,
			},
		},
	})
	selp, err := action.NewFrameTxSealedEnvelope(chainID, 4689, ftx)
	require.NoError(t, err)
	return selp.Proto()
}

// TestFrameTxGossip_Round6_Items_F_G_H covers:
//   - Item G: (sender, nonce) dedup before prefix execution with >=10% price bump,
//     gas-metered rate limiting, and 1.5M prefix gas cap.
//   - Item H: ErrFrameTxAdmissionTimeout does NOT penalize the forwarding peer.
//   - Item F: concurrency semaphore strictly bounds concurrent validate() calls to 8.
func TestFrameTxGossip_Round6_Items_F_G_H(t *testing.T) {
	r := require.New(t)
	senderEth := common.HexToAddress("0x4444444444444444444444444444444444444444")

	// 1. Item G: (sender, nonce) dedup + >=10% fee bump + 1.5M prefix cap + gas-metered rate.
	var evalCalls atomic.Int32
	vG := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
		evalCalls.Add(1)
		return nil
	})

	// 1a. Oversized prefix (> 1.5M gas) is rejected BEFORE calling validate().
	oversizedPB := makeCustomGossipFrameTxPB(t, 1, senderEth, 0, _frameTxGossipMaxPrefixGas+1, 1_000_000, 1_000, []byte{0x01})
	r.True(vG.shouldIgnore("peer-cap", oversizedPB), "prefix gas > 1.5M must be rejected")
	r.Equal(int32(0), evalCalls.Load(), "oversized prefix must not invoke validate()")

	// 1b. Initial (sender, nonce=0) passes and records slot.
	tx1 := makeCustomGossipFrameTxPB(t, 1, senderEth, 0, 100_000, 1_000_000, 1_000, []byte{0x01})
	r.False(vG.shouldIgnore("peer-1", tx1))
	r.Equal(int32(1), evalCalls.Load())

	// 1c. Same (sender, nonce=0) with different calldata and equal/lower fee
	//     MUST be rejected BEFORE running prefix validation!
	for i := 0; i < 10; i++ {
		spam := makeCustomGossipFrameTxPB(t, 1, senderEth, 0, 100_000, 1_000_000, 1_000, []byte{0x10, byte(i)})
		r.True(vG.shouldIgnore(fmt.Sprintf("peer-spam-%d", i), spam), "same-fee same-(sender,nonce) replacement must be dropped")
	}
	r.Equal(int32(1), evalCalls.Load(), "same-(sender,nonce) calldata flood must run 0 prefix checks")

	// 1d. Replacement with strictly higher fee cap (+5%, matching actqueue.go) IS allowed!
	bumpOK := makeCustomGossipFrameTxPB(t, 1, senderEth, 0, 100_000, 1_050_000, 1_000, []byte{0x22})
	r.False(vG.shouldIgnore("peer-2", bumpOK), "+5% fee-cap replacement matching actqueue.go must be accepted")
	r.Equal(int32(2), evalCalls.Load())

	// 1e. Gas-metered per-peer limiter: eight 1.5M-gas txs consume full 12.0M peer burst, 9th is throttled!
	for i := uint64(10); i < 18; i++ {
		r.False(vG.shouldIgnore("peer-heavy", makeCustomGossipFrameTxPB(t, 1, senderEth, i, 1_500_000, 1_000_000, 1_000, nil)))
	}
	r.True(vG.shouldIgnore("peer-heavy", makeCustomGossipFrameTxPB(t, 1, senderEth, 18, 1_500_000, 1_000_000, 1_000, nil)),
		"9th 1.5M-gas tx from same peer must exceed 12.0M per-peer gas burst")

	// 2. Item H: Local admission timeout (action.ErrFrameTxAdmissionTimeout) must NOT penalize peer!
	vTimeout := newFrameTxGossipValidator(1, 4689, func(selp *action.SealedEnvelope) error {
		if selp.Nonce() < 100 {
			return action.ErrFrameTxAdmissionTimeout
		}
		return nil
	})
	for i := 0; i < 5; i++ {
		pb := makeGossipFrameTxPB(t, 1, senderEth, uint64(i))
		r.True(vTimeout.shouldIgnore("honest-slow-peer", pb))
	}
	// Peer must NOT be in recentFailPeers or have exhausted peerFailLimiter: next valid tx MUST pass!
	r.False(vTimeout.shouldIgnore("honest-slow-peer", makeGossipFrameTxPB(t, 1, senderEth, 200)),
		"Round 6 Item H: local timeouts must not penalize honest forwarding peer")

	// 3. Item F: Concurrency semaphore bounds concurrent validate() calls to _frameTxGossipMaxConcurrentChecks (8).
	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		wg          sync.WaitGroup
	)
	vSem := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		return nil
	})
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			pb := makeGossipFrameTxPB(t, 1, senderEth, uint64(500+idx))
			vSem.shouldIgnore(fmt.Sprintf("sem-peer-%d", idx), pb)
		}(i)
	}
	wg.Wait()
	r.LessOrEqual(int(maxInFlight.Load()), _frameTxGossipMaxConcurrentChecks,
		"concurrent prefix evaluations must never exceed _frameTxGossipMaxConcurrentChecks")
	r.GreaterOrEqual(int(maxInFlight.Load()), 2, "semaphore must allow concurrent execution")
}

// TestFrameTxGossip_NotMarkedSeenBeforePoolAccept verifies that a FrameTx is
// NOT inserted into the gossip seen cache before actpool accepts it, so later
// copies are still delivered if an earlier delivery was not accepted.
func TestFrameTxGossip_NotMarkedSeenBeforePoolAccept(t *testing.T) {
	r := require.New(t)
	senderEth := common.HexToAddress("0x5555555555555555555555555555555555555555")
	pb := makeGossipFrameTxPB(t, 1, senderEth, 7)

	calls := 0
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
		calls++
		return nil
	})

	// First gossip copy passes validation, but actpool has NOT accepted it yet.
	r.False(v.shouldIgnore("peer-a", pb))
	r.Equal(1, calls)

	// Second copy from another peer MUST still be accepted/delivered (not marked seen).
	r.False(v.shouldIgnore("peer-b", pb))
	r.Equal(2, calls)

	// Once actpool accepts it (OnAdded), subsequent copies ARE deduplicated as seen.
	selp, err := v.deserializer.ActionToSealedEnvelope(pb)
	r.NoError(err)
	v.OnAdded(context.Background(), selp)
	r.True(v.shouldIgnore("peer-c", pb))
	r.Equal(2, calls)
}

// TestFrameTxGossip_RelayValidSubsetOnOverQuotaBatch verifies that a batch
// containing 5 valid transfers + 2 over-quota FrameTxs returns ValidationIgnore
// for the original batch while relaying a new *iotextypes.Actions containing
// exactly the 5 valid transfers (and delivering them locally).
func TestFrameTxGossip_RelayValidSubsetOnOverQuotaBatch(t *testing.T) {
	r := require.New(t)
	senderEth := common.HexToAddress("0x6666666666666666666666666666666666666666")

	v := newFrameTxGossipValidator(1, 4689, func(selp *action.SealedEnvelope) error {
		if selp.TxType() == action.FrameTxType {
			return action.ErrTxPoolOverflow
		}
		return nil
	})

	var localDelivered []*iotextypes.Actions
	var relayed []*iotextypes.Actions
	v.deliverLocal = func(_ string, b *iotextypes.Actions) {
		localDelivered = append(localDelivered, b)
	}
	v.relaySubset = func(b *iotextypes.Actions) {
		relayed = append(relayed, b)
	}

	batch := &iotextypes.Actions{}
	for i := uint64(1); i <= 5; i++ {
		tsf, err := action.SignedTransfer(
			identityset.Address(2).String(),
			identityset.PrivateKey(1),
			i,
			big.NewInt(100),
			nil,
			10_000,
			big.NewInt(1),
		)
		r.NoError(err)
		batch.Actions = append(batch.Actions, tsf.Proto())
	}
	batch.Actions = append(batch.Actions,
		makeGossipFrameTxPB(t, 1, senderEth, 1),
		makeGossipFrameTxPB(t, 1, senderEth, 2),
	)
	r.Len(batch.Actions, 7)

	// Original batch must return ValidationIgnore (true) so the 2 over-quota FrameTxs are not forwarded.
	r.True(v.shouldIgnoreWithPublisher("pub-batch", "relay-peer", batch))

	// All 5 valid transfers must be delivered locally AND relayed as a new *iotextypes.Actions subset.
	r.Len(localDelivered, 1)
	r.Len(localDelivered[0].GetActions(), 5)
	r.Len(relayed, 1)
	r.Len(relayed[0].GetActions(), 5)
	for _, a := range relayed[0].GetActions() {
		r.NotEqual(iotextypes.Encoding_TX_CONTAINER, a.GetEncoding(), "relayed subset must not include over-quota FrameTxs")
	}
}

// TestFrameTxGossip_Round7_NonceWindowActualGasAndReplacement verifies:
//   - P1-3a: Far-future nonces (nonce + 1_000_000) are rejected BEFORE charging
//     the peer/global gossip gas limiters or running prefix execution.
//   - P1-3b: Actual consumed prefix gas (when validateWithGas runs) is charged
//     instead of declared gas limits, allowing hybrid PQ txs (~500k actual gas,
//     1.5M declared) to flow smoothly within the 12M peer / 32M global bursts.
//   - P2-6:  Gossip (sender, nonce) replacement accepts a +5% fee-cap bump
//     (matching actqueue.go) while rejecting equal/lower fee-cap floods.
func TestFrameTxGossip_Round7_NonceWindowActualGasAndReplacement(t *testing.T) {
	r := require.New(t)
	senderEth := common.HexToAddress("0x7777777777777777777777777777777777777777")

	var evalCalls atomic.Int32
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
		evalCalls.Add(1)
		return nil
	})
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		evalCalls.Add(1)
		return 500_000, nil
	}
	const pendingNonce = uint64(5)
	const nonceWindow = uint64(2000)
	v.checkNonceWindow = func(_ address.Address, nonce uint64) error {
		if nonce >= pendingNonce && nonce-pendingNonce >= nonceWindow {
			return action.ErrNonceTooHigh
		}
		return nil
	}

	// 1. Flood 100 far-future nonces (nonce + 1_000_000) with 1.5M declared gas each
	//    from the same peer: ALL must be rejected with 0 evalCalls AND 0 gas drained!
	for i := uint64(0); i < 100; i++ {
		farFuture := makeCustomGossipFrameTxPB(t, 1, senderEth, pendingNonce+1_000_000+i, 1_500_000, 1_000_000, 1_000, nil)
		r.True(v.shouldIgnore("peer-flood", farFuture), "far-future nonce must be rejected before metering")
	}
	r.Equal(int32(0), evalCalls.Load(), "far-future nonces must not invoke prefix validation")

	// 2. The same peer's gas limiter must be completely untouched: 20 valid hybrid
	//    PQ txs declaring 1.5M gas (500k actual each -> 10M total < 12M peer burst)
	//    must ALL pass!
	for i := uint64(0); i < 20; i++ {
		validPB := makeCustomGossipFrameTxPB(t, 1, senderEth, pendingNonce+i, 1_500_000, 1_000_000, 1_000, nil)
		r.False(v.shouldIgnore("peer-flood", validPB), "valid hybrid PQ tx %d must pass with untouched 12M peer burst (500k actual gas)", i)
	}
	r.Equal(int32(20), evalCalls.Load())

	// 3. P2-6: +5% replacement on same (sender, nonce=5) with same priority fee MUST
	//    be accepted, while equal fee MUST be rejected before validation.
	sameFee := makeCustomGossipFrameTxPB(t, 1, senderEth, pendingNonce, 1_500_000, 1_000_000, 1_000, []byte{0x01})
	r.True(v.shouldIgnore("peer-replace", sameFee), "equal-fee replacement must be rejected")
	r.Equal(int32(20), evalCalls.Load())

	plus5Pct := makeCustomGossipFrameTxPB(t, 1, senderEth, pendingNonce, 1_500_000, 1_050_000, 1_000, []byte{0x02})
	r.False(v.shouldIgnore("peer-replace", plus5Pct), "+5% fee-cap replacement must be accepted in gossip")
	r.Equal(int32(21), evalCalls.Load())
}

// TestFrameTxGossip_TimeoutChargesGasWithoutFailurePenalty verifies that
// repeated admission timeouts from a single peer deduct declared prefix gas
// from both the per-peer and global gas limiters so the peer is cleanly
// throttled instead of running unboundedly, while its failure budget remains
// completely untouched.
func TestFrameTxGossip_TimeoutChargesGasWithoutFailurePenalty(t *testing.T) {
	r := require.New(t)
	senderEth := common.HexToAddress("0x8888888888888888888888888888888888888888")

	var evalCalls atomic.Int32
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
		evalCalls.Add(1)
		return action.ErrFrameTxAdmissionTimeout
	})
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		evalCalls.Add(1)
		return 0, action.ErrFrameTxAdmissionTimeout
	}

	const peer = "timeout-peer"
	const declaredGas = uint64(1_500_000)
	// Peer gas burst is 12,000,000 (8 * 1,500,000). Sending 20 timing-out txs
	// back-to-back must throttle once the 12M burst is drained rather than
	// executing all 20!
	for i := uint64(0); i < 20; i++ {
		pb := makeCustomGossipFrameTxPB(t, 1, senderEth, i, declaredGas, 1_000_000, 1_000, nil)
		r.True(v.shouldIgnore(peer, pb))
	}
	// With 12M burst and 1.5M declared gas each, at most 8-9 calls can run before
	// peer gas limiter throttles the rest.
	r.LessOrEqual(int(evalCalls.Load()), 10, "repeated timeouts must be throttled by peer gas limiter")
	r.GreaterOrEqual(int(evalCalls.Load()), 8, "sanity check: initial 12M peer burst allows 8 x 1.5M prefix checks")

	// Peer failure budget must remain completely untouched!
	r.Equal(_frameTxGossipPeerFailBurst, v.peerFailLimiter.Remainings(peer),
		"timeouts must not debit per-peer failure budget")
	r.True(v.canRunPrefixCheck(peer), "peer failure gate must remain open after timeouts")
	r.Less(v.globalGasLimiter.Tokens(), float64(_frameTxGossipGlobalGasBurst-8*declaredGas)+float64(_frameTxGossipGlobalGasRate),
		"timeouts must also charge global gas limiter")
}
