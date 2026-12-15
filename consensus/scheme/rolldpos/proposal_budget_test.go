// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type proposalValidationCounter struct {
	ChainManager
	calls int
	err   error
}

func (c *proposalValidationCounter) ValidateBlock(blk *block.Block) error {
	c.calls++
	if c.err != nil {
		return c.err
	}
	return c.ChainManager.ValidateBlock(blk)
}

func TestProposalBudgetValidationBudget(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	counter := &proposalValidationCounter{ChainManager: n.cm, err: fmt.Errorf("bad delta state digest: %w", block.ErrDeltaStateMismatch)}
	n.ctx.chain = counter
	for i := 0; i < 5; i++ {
		_, prop := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(time.Duration(i)*time.Millisecond))
		_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(prop))
		if i == 0 {
			require.ErrorContains(t, err, "bad delta state digest")
		} else {
			require.ErrorContains(t, err, "budget exhausted")
		}
		// Prepare rebuilds the context even without changing the round.
		n.prepare(51, 0)
		require.True(t, n.ctx.round.failedProposal)
	}
	require.Equal(t, 1, counter.calls)
	n.setClock(time.Unix(rlRound1TS, 0))
	n.prepare(51, 1)
	require.False(t, n.ctx.round.failedProposal)
	_, prop := mintProposal(t, n.cm, n.chain.TipHash(), keys[0], time.Unix(rlRound1TS, 0))
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(prop))
	require.ErrorContains(t, err, "bad delta state digest")
	require.Equal(t, 2, counter.calls)

	// A genuine earlier-round polka bypasses both the spent budget and deadline.
	hash, backed := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	pol := proposalPOL(t, keys, []int{0, 1, 3}, hash[:], ts)
	n.setClock(time.Unix(rlRound1TS, 0).Add(n.ctx.BlockInterval(51)))
	counter.err = nil
	res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(reProposal(t, backed, keys[0], time.Unix(rlRound1TS, 0), pol)))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 3, counter.calls)
}

func TestProposalBudgetDeadline(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	counter := &proposalValidationCounter{ChainManager: n.cm}
	n.ctx.chain = counter
	_, prop := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	n.setClock(ts.Add(n.ctx.BlockInterval(51)))
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(prop))
	require.ErrorContains(t, err, "deadline expired")
	require.Zero(t, counter.calls)
	require.False(t, n.ctx.round.failedProposal)
}

func TestProposalBudgetBroadcast(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	for i := 0; i < 4; i++ {
		_, prop := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(time.Duration(i)*time.Millisecond))
		for j := 0; j < 2; j++ {
			err := r.ValidateProposalBroadcast(prop)
			if i < 2 {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "too many distinct proposals")
			}
		}
	}
	// Re-proposing the old header in a new round uses the endorsement round.
	_, old := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(3*time.Millisecond))
	n.setClock(time.Unix(rlRound1TS, 0))
	next := reProposal(t, old, keys[0], time.Unix(rlRound1TS, 0), nil)
	require.NoError(t, r.ValidateProposalBroadcast(next))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); require.NoError(t, r.ValidateProposalBroadcast(next)) }()
	}
	wg.Wait()
}

func TestProposalBudgetRelockAfterFailure(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	round0 := time.Unix(rlRound0TS, 0)
	round1 := time.Unix(rlRound1TS, 0)
	round2 := round1.Add(20 * time.Second)
	n.setClock(round0)
	n.prepare(51, 0)
	hashA, propA := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], round0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
	require.NoError(t, err)
	for _, idx := range []int{0, 1, 3} {
		n.feedVote(keys, idx, hashA[:], PROPOSAL, round0)
	}
	require.True(t, n.ctx.round.IsLocked())
	n.setClock(round2)
	n.prepare(51, 2)
	counter := &proposalValidationCounter{ChainManager: n.cm, err: fmt.Errorf("invalid execution: %w", block.ErrReceiptRootMismatch)}
	n.ctx.chain = counter
	_, bad := mintProposal(t, n.cm, n.chain.TipHash(), keys[1], round2)
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(bad))
	require.Error(t, err)
	require.True(t, n.ctx.round.failedProposal)
	require.Equal(t, 1, counter.calls)
	hashB, propB := mintProposal(t, n.cm, n.chain.TipHash(), keys[0], round1)
	pol := proposalPOL(t, keys, []int{0, 1, 3}, hashB[:], round1)
	counter.err = nil
	n.setClock(round2.Add(n.ctx.BlockInterval(51)))
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(reProposal(t, propB, keys[1], round2, pol)))
	require.NoError(t, err)
	require.Equal(t, 2, counter.calls)
	require.Equal(t, hashB[:], n.ctx.round.HashOfBlockInLock())
	require.Equal(t, uint32(1), n.ctx.round.LockRound())
}

// The fallback must spend the same budget whether Fork or delegate lookup fails.
func TestProposalBudgetUnavailableParentBroadcast(t *testing.T) {
	for _, failFork := range []bool{true, false} {
		t.Run(fmt.Sprint(failFork), func(t *testing.T) {
			keys, delegates := roundLockKeys()
			n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
			ts := time.Unix(rlRound0TS, 0)
			n.setClock(ts)
			n.prepare(51, 0)
			ready := make(chan interface{})
			close(ready)
			r := &RollDPoS{ctx: n.ctx, ready: ready}
			if failFork {
				n.ctx.chain = failingForkChain{n.cm, n.cm.TipHash()}
			} else {
				fail := func(uint64, []byte) ([]string, error) { return nil, errors.New("state unavailable") }
				n.ctx.roundCalc.delegatesByEpochFunc = fail
				n.ctx.roundCalc.proposersByEpochFunc = fail
			}
			for i := 0; i < 4; i++ {
				_, prop := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(time.Duration(i)*time.Millisecond))
				require.ErrorIs(t, r.authenticateConsensusMessage(prop), errParentStateUnavailable)
				err := r.ValidateProposalBroadcast(prop)
				if i < 2 {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "too many distinct proposals")
				}
			}
		})
	}
}

func TestProposalBudgetFutureBroadcast(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	var last *iotextypes.ConsensusMessage
	for i := 0; i < 3; i++ {
		_, last = mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(time.Duration(i)*time.Millisecond))
		if i < 2 {
			require.NoError(t, r.ValidateProposalBroadcast(last))
		} else {
			require.ErrorContains(t, r.ValidateProposalBroadcast(last), "too many distinct proposals")
		}
	}
	for i := 1; i <= 257; i++ {
		// Every fourth round has the same proposer.
		future := ts.Add(time.Duration(4*i) * n.ctx.BlockInterval(51))
		msg := reProposal(t, last, keys[3], future, nil)
		require.NoError(t, r.authenticateConsensusMessage(msg))
		require.ErrorContains(t, r.ValidateProposalBroadcast(msg), "timestamp too far in the future")
	}
	require.ErrorContains(t, r.ValidateProposalBroadcast(last), "too many distinct proposals")
}

func TestProposalBudgetPOLRecoveryBroadcast(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	h, old := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	pol := proposalPOL(t, keys, []int{0, 1, 3}, h[:], ts)
	next := time.Unix(rlRound1TS, 0)
	n.setClock(next)
	n.prepare(51, 1)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	_, first := mintProposal(t, n.cm, n.chain.TipHash(), keys[0], next)
	require.NoError(t, r.ValidateProposalBroadcast(first))
	require.NoError(t, r.ValidateProposalBroadcast(reProposal(t, old, keys[0], next, pol)))
}

func TestProposalBudgetBackedValidationBudget(t *testing.T) {
	for _, locked := range []bool{false, true} {
		t.Run(fmt.Sprint(locked), func(t *testing.T) {
			keys, delegates := roundLockKeys()
			n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
			ts := time.Unix(rlRound0TS, 0)
			n.setClock(ts)
			n.prepare(51, 0)
			h, old := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
			pol := proposalPOL(t, keys, []int{0, 1, 3}, h[:], ts)
			if locked {
				_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(old))
				require.NoError(t, err)
				for _, idx := range []int{0, 1, 3} {
					n.feedVote(keys, idx, h[:], PROPOSAL, ts)
				}
				require.True(t, n.ctx.round.IsLocked())
			}
			next := time.Unix(rlRound1TS, 0)
			n.setClock(next)
			n.prepare(51, 1)
			// Force the PoL exception without spending the ordinary failure budget.
			n.setClock(next.Add(n.ctx.BlockInterval(51)))
			counter := &proposalValidationCounter{ChainManager: n.cm}
			n.ctx.chain = counter
			bad := proto.Clone(old).(*iotextypes.ConsensusMessage)
			body := bad.GetBlockProposal().Block.Body
			body.Actions = append(body.Actions, body.Actions[0])
			for i := 0; i < 5; i++ {
				msg := reProposal(t, bad, keys[0], next, pol)
				_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(msg))
				require.Error(t, err)
				if i >= 2 {
					require.ErrorContains(t, err, "budget exhausted")
				} else {
					require.ErrorIs(t, err, block.ErrTxRootMismatch)
				}
				// Rebuild without advancing the round.
				n.setClock(next)
				n.prepare(51, 1)
				n.setClock(next.Add(n.ctx.BlockInterval(51)))
			}
			require.Equal(t, 2, counter.calls)
			require.Equal(t, uint8(2), n.ctx.round.failedBackedProposals)
			n.setClock(next.Add(n.ctx.BlockInterval(51)))
			n.prepare(51, 2)
			require.Zero(t, n.ctx.round.failedBackedProposals)
			// The legitimate block can recover on the next round.
			_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(reProposal(t, old, keys[1], next.Add(n.ctx.BlockInterval(51)), pol)))
			require.NoError(t, err)
			require.Equal(t, 3, counter.calls)
		})
	}
}

func TestProposalBudgetBroadcastRoundInfoErrorFallback(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	// Endorsement timestamp predates the tip block so RoundInfo returns an error;
	// limitProposalBroadcast must still enforce the bounded fallback budget.
	beforeTip := time.Unix(1, 0)
	// Keep the fallback timestamp within the gossip age window.
	n.setClock(beforeTip)
	for i := 0; i < 4; i++ {
		_, prop := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(time.Duration(i)*time.Millisecond))
		msg := reProposal(t, prop, keys[3], beforeTip, nil)
		err := r.limitProposalBroadcast(msg, true, nil)
		if i < 2 {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "too many distinct proposals")
		}
	}
}

type proposalPOLCounter struct {
	crypto.PublicKey
	calls *int
}

func (p proposalPOLCounter) Verify(digest, signature []byte) bool {
	*p.calls++
	return p.PublicKey.Verify(digest, signature)
}

func countedProposalPOL(pol []*endorsement.Endorsement, calls *int) []*endorsement.Endorsement {
	result := make([]*endorsement.Endorsement, len(pol))
	for i, en := range pol {
		result[i] = endorsement.NewEndorsement(en.Timestamp(), proposalPOLCounter{en.Endorser(), calls}, en.Signature())
	}
	return result
}

func TestProposalBudgetSameHeaderVariants(t *testing.T) {
	for _, bodies := range []bool{true, false} {
		t.Run(fmt.Sprint(bodies), func(t *testing.T) {
			keys, delegates := roundLockKeys()
			n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
			ts := time.Unix(rlRound0TS, 0)
			n.setClock(ts)
			n.prepare(51, 0)
			h, original := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
			ready := make(chan interface{})
			close(ready)
			r := &RollDPoS{ctx: n.ctx, ready: ready}
			var accepted []*iotextypes.ConsensusMessage
			for i := 0; i < 4; i++ {
				variant := proto.Clone(original).(*iotextypes.ConsensusMessage)
				var pol []*endorsement.Endorsement
				if bodies {
					body := variant.GetBlockProposal().Block.Body
					for j := 0; j < i; j++ {
						body.Actions = append(body.Actions, body.Actions[0])
					}
				} else {
					pol = proposalPOL(t, keys, []int{i}, h[:], ts)
				}
				msg := reProposal(t, variant, keys[3], ts, pol)
				require.True(t, proto.Equal(original.GetBlockProposal().Block.Header, msg.GetBlockProposal().Block.Header))
				err := r.ValidateProposalBroadcast(msg)
				if i < 2 {
					require.NoError(t, err)
					accepted = append(accepted, msg)
				} else {
					require.ErrorContains(t, err, "too many distinct proposals")
				}
				for _, replay := range accepted {
					require.NoError(t, r.ValidateProposalBroadcast(replay))
				}
			}
		})
	}
}

func TestProposalBudgetPOLStructureAndCache(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	h, msg := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	blk := n.deliverProposal(msg).Document().(*blockProposal).block
	calls := 0
	pol := countedProposalPOL(proposalPOL(t, keys, []int{0, 1, 3}, h[:], ts), &calls)
	for _, malformed := range [][]*endorsement.Endorsement{
		{pol[0], pol[0], pol[1]},
		{pol[0], pol[1], pol[2], pol[0], pol[1]},
		{pol[0], nil},
	} {
		_, _, err := n.ctx.verifyProofOfLock(blk, malformed)
		require.Error(t, err)
		require.Zero(t, calls)
		_, err = n.ctx.verifyProofOfUnlock(51, malformed)
		require.Error(t, err)
		require.Zero(t, calls)
	}
	// Distinct endorsements from the same endorser (different timestamps) survive
	// LoadProto exact-byte deduplication and must still be rejected before verification.
	pol0Later := rlEndorse(t, keys, 0, h[:], PROPOSAL, ts.Add(time.Millisecond)).Endorsement()
	decoded := n.deliverProposal(reProposal(t, msg, keys[3], ts, []*endorsement.Endorsement{pol[0], pol0Later, pol[1]})).Document().(*blockProposal)
	_, _, err := n.ctx.verifyProofOfLock(blk, decoded.proofOfLock)
	require.ErrorContains(t, err, "duplicate endorser")
	for i := 0; i < 3; i++ {
		_, _, err := n.ctx.verifyProofOfLock(blk, pol)
		require.NoError(t, err)
		require.Equal(t, 3, calls)
		n.prepare(51, 0)
	}
	// Failed verdicts are cached too; distinct PoLs spend separate entries.
	bad := countedProposalPOL(proposalPOL(t, keys, []int{0}, h[:], ts), &calls)
	for i := 0; i < 2; i++ {
		_, _, err := n.ctx.verifyProofOfLock(blk, bad)
		require.ErrorIs(t, err, ErrInsufficientEndorsements)
		require.Equal(t, 4, calls)
	}
	for len(n.ctx.round.proofOfLockVerdicts) < maxProofOfLockVerdicts {
		n.ctx.round.proofOfLockVerdicts[proofOfLockKey{polDigest: [32]byte{byte(len(n.ctx.round.proofOfLockVerdicts))}}] = proofOfLockVerdict{}
	}
	_, _, err = n.ctx.verifyProofOfLock(blk, pol[:2])
	require.ErrorContains(t, err, "budget exhausted")
	require.Equal(t, 4, calls)
	n.setClock(time.Unix(rlRound1TS, 0))
	n.prepare(51, 1)
	require.Empty(t, n.ctx.round.proofOfLockVerdicts)
	_, _, err = n.ctx.verifyProofOfLock(blk, pol)
	require.NoError(t, err)
	require.Equal(t, 7, calls)
	for i := 0; i < 2; i++ {
		_, err := n.ctx.verifyProofOfUnlock(51, pol)
		require.Error(t, err)
		require.Equal(t, 8, calls)
	}
}

func TestProposalBudgetExhaustedSkipsPOL(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprint(deadline), func(t *testing.T) {
			keys, delegates := roundLockKeys()
			n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
			ts := time.Unix(rlRound0TS, 0)
			n.setClock(ts)
			n.prepare(51, 0)
			h, msg := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
			calls := 0
			proposal := n.deliverProposal(msg)
			bp := proposal.Document().(*blockProposal)
			bp.proofOfLock = countedProposalPOL(proposalPOL(t, keys, []int{0, 1, 3}, h[:], ts), &calls)
			bp.wireProofOfLock = nil
			n.ctx.round.failedBackedProposals = maxFailedBackedProposals
			n.ctx.round.failedProposal = !deadline
			if deadline {
				n.setClock(ts.Add(n.ctx.BlockInterval(51)))
			}
			counter := &proposalValidationCounter{ChainManager: n.cm}
			n.ctx.chain = counter
			// Also exercise the earlier bloom and conflicting-lock verification paths.
			n.ctx.checkLogsBloom = true
			n.ctx.round.bloomRefused = []byte("other")
			n.ctx.round.status = _locked
			n.ctx.round.blockInLock = []byte("other")
			for i := 0; i < 3; i++ {
				_, err := n.ctx.NewProposalEndorsement(proposal)
				require.ErrorContains(t, err, "budget exhausted")
			}
			require.Zero(t, calls)
			require.Zero(t, counter.calls)
			require.Empty(t, n.ctx.round.proofOfLockVerdicts)
		})
	}
}

func TestProposalBudgetCheckBlockProposerPOLStructure(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	h, original := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	next := time.Unix(rlRound1TS, 0)
	calls := 0
	pol := countedProposalPOL(proposalPOL(t, keys, []int{0, 1, 3}, h[:], ts), &calls)
	pol0Later := rlEndorse(t, keys, 0, h[:], PROPOSAL, ts.Add(time.Millisecond)).Endorsement()
	pol1Later := rlEndorse(t, keys, 1, h[:], PROPOSAL, ts.Add(time.Millisecond)).Endorsement()
	otherSignaturePB := pol[0].Proto()
	otherSignaturePB.Signature = append([]byte(nil), otherSignaturePB.Signature...)
	otherSignaturePB.Signature[0] ^= 1
	otherSignature := &endorsement.Endorsement{}
	require.NoError(t, otherSignature.LoadProto(otherSignaturePB))
	fiveKeys := append(append([]crypto.PrivateKey(nil), keys...), identityset.PrivateKey(10))
	fiveSigners := proposalPOL(t, fiveKeys, []int{0, 1, 2, 3, 4}, h[:], ts)
	for _, tc := range []struct {
		name string
		pol  []*endorsement.Endorsement
		want string
	}{
		{"duplicate", []*endorsement.Endorsement{pol[0], pol0Later, pol[1]}, "duplicate endorser"},
		{"different signature", []*endorsement.Endorsement{pol[0], otherSignature, pol[1]}, "duplicate endorser"},
		{"five unique signers", fiveSigners, "too many endorsements"},
		{"oversized", []*endorsement.Endorsement{pol[0], pol[1], pol[2], pol0Later, pol1Later}, "too many endorsements"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := &EndorsedConsensusMessage{}
			require.NoError(t, msg.LoadProto(reProposal(t, original, keys[0], next, tc.pol), n.deser))
			bp := msg.Document().(*blockProposal)
			bp.proofOfLock = countedProposalPOL(bp.proofOfLock, &calls)
			require.ErrorContains(t, n.ctx.CheckBlockProposer(51, bp, msg.Endorsement()), tc.want)
			require.Zero(t, calls)
		})
	}
	msg := n.deliverProposal(reProposal(t, original, keys[0], next, pol))
	bp := msg.Document().(*blockProposal)
	bp.proofOfLock = countedProposalPOL(bp.proofOfLock, &calls)
	require.NoError(t, n.ctx.CheckBlockProposer(51, bp, msg.Endorsement()))
	require.Equal(t, 3, calls)
}

func TestProposalBudgetOuterEndorsementVariants(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	_, original := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	var accepted []*iotextypes.ConsensusMessage
	for i := 0; i < 4; i++ {
		msg := reProposal(t, original, keys[3], ts.Add(time.Duration(i)*time.Millisecond), nil)
		require.True(t, proto.Equal(original.GetBlockProposal(), msg.GetBlockProposal()))
		require.NoError(t, r.authenticateConsensusMessage(msg))
		err := r.ValidateProposalBroadcast(msg)
		if i < 2 {
			require.NoError(t, err)
			accepted = append(accepted, msg)
		} else {
			require.ErrorContains(t, err, "too many distinct proposals")
		}
		for _, replay := range accepted {
			require.NoError(t, r.ValidateProposalBroadcast(replay))
		}
	}
}

func TestProposalBudgetHistoricalBroadcast(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	interval := n.ctx.BlockInterval(51)
	ts := time.Unix(rlRound0TS, 0).Add(4 * 258 * interval)
	n.setClock(ts)
	n.prepare(51, 4*258)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	var last *iotextypes.ConsensusMessage
	for i := 0; i < 3; i++ {
		_, last = mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(time.Duration(i)*time.Millisecond))
		if i < 2 {
			require.NoError(t, r.ValidateProposalBroadcast(last))
		} else {
			require.ErrorContains(t, r.ValidateProposalBroadcast(last), "too many distinct proposals")
		}
	}
	// The exact age boundary is accepted; older rounds cannot populate the LRU.
	require.NoError(t, r.ValidateProposalBroadcast(reProposal(t, last, keys[3], ts.Add(-4*interval), nil)))
	for i := 2; i <= 258; i++ {
		past := ts.Add(-time.Duration(4*i) * interval)
		msg := reProposal(t, last, keys[3], past, nil)
		require.NoError(t, r.authenticateConsensusMessage(msg))
		require.ErrorContains(t, r.ValidateProposalBroadcast(msg), "timestamp too far in the past")
	}
	require.ErrorContains(t, r.ValidateProposalBroadcast(last), "too many distinct proposals")
}

func TestProposalBudgetParentUnavailableSharedFallbackBudget(t *testing.T) {
	for _, failFork := range []bool{true, false} {
		t.Run(fmt.Sprint(failFork), func(t *testing.T) {
			keys, delegates := roundLockKeys()
			n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
			ts := time.Unix(rlRound0TS, 0)
			n.setClock(ts)
			n.prepare(51, 0)
			ready := make(chan interface{})
			close(ready)
			r := &RollDPoS{ctx: n.ctx, ready: ready}
			// Exhaust the real delegate's budget while parent state is available.
			var last *iotextypes.ConsensusMessage
			for i := 0; i < 3; i++ {
				_, last = mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(time.Duration(i)*time.Millisecond))
				if i < 2 {
					require.NoError(t, r.ValidateProposalBroadcast(last))
				} else {
					require.ErrorContains(t, r.ValidateProposalBroadcast(last), "too many distinct proposals")
				}
			}
			// Now break parent state (Fork or delegate lookup) so ValidateProposalBroadcast
			// enters the errParentStateUnavailable fallback path.
			if failFork {
				n.ctx.chain = failingForkChain{n.cm, n.cm.TipHash()}
			} else {
				fail := func(uint64, []byte) ([]string, error) { return nil, errors.New("state unavailable") }
				n.ctx.roundCalc.delegatesByEpochFunc = fail
				n.ctx.roundCalc.proposersByEpochFunc = fail
			}
			// 260 distinct throwaway non-delegate keys must share one fallback bucket
			// (bounded to 2 proposals total) and never evict the delegate's entry.
			for i := 0; i < 260; i++ {
				priv, err := crypto.GenerateKey()
				require.NoError(t, err)
				msg := reProposal(t, last, priv, ts, nil)
				require.ErrorIs(t, r.authenticateConsensusMessage(msg), errParentStateUnavailable)
				err = r.ValidateProposalBroadcast(msg)
				if i < 2 {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "too many distinct proposals")
				}
			}
			// Exhausted delegate (keys[3]) was not evicted.
			require.ErrorContains(t, r.ValidateProposalBroadcast(last), "too many distinct proposals")
			// Honest delegate (keys[0]) arriving during parent-state-unavailable still
			// gets its own bucket via knownDelegates cache and is NOT starved.
			honest := reProposal(t, last, keys[0], ts, nil)
			require.ErrorIs(t, r.authenticateConsensusMessage(honest), errParentStateUnavailable)
			require.NoError(t, r.ValidateProposalBroadcast(honest))
		})
	}
}

func TestProposalBudgetNormalizedFooter(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	_, original := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	for _, footer := range []*iotextypes.BlockFooter{nil, original.GetBlockProposal().Block.Footer} {
		variant := proto.Clone(original).(*iotextypes.ConsensusMessage)
		variant.GetBlockProposal().Block.Footer = footer
		require.NoError(t, r.ValidateProposalBroadcast(variant))
	}
	_, second := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(time.Millisecond))
	require.NoError(t, r.ValidateProposalBroadcast(second))
	_, third := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts.Add(2*time.Millisecond))
	require.ErrorContains(t, r.ValidateProposalBroadcast(third), "too many distinct proposals")
}

type proposalTransientTimeChain struct {
	ForkChain
	calls  int
	failAt int
	err    error
}

func (c *proposalTransientTimeChain) BlockProposeTime(height uint64) (time.Time, error) {
	if height == 0 {
		c.calls++
		if c.calls == c.failAt {
			return time.Time{}, c.err
		}
	}
	return c.ForkChain.BlockProposeTime(height)
}

func TestProposalBudgetTransientProofStateError(t *testing.T) {
	for _, unlock := range []bool{false, true} {
		for _, failAt := range []int{1, 2} {
			t.Run(fmt.Sprintf("unlock=%t/lookup=%d", unlock, failAt), func(t *testing.T) {
				keys, delegates := roundLockKeys()
				n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
				ts := time.Unix(rlRound0TS, 0)
				n.setClock(ts)
				n.prepare(51, 0)
				h, msg := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
				blk := n.deliverProposal(msg).Document().(*blockProposal).block
				blockHash := h[:]
				if unlock {
					blockHash = nil
				}
				pol := proposalPOL(t, keys, []int{0, 1, 3}, blockHash, ts)
				transient := errors.New("parent state temporarily unavailable")
				// The first lookup is in NewRound; the second is in the
				// endorsement RoundInfo check after NewRound succeeds.
				chain := &proposalTransientTimeChain{ForkChain: n.ctx.roundCalc.chain, failAt: failAt, err: transient}
				n.ctx.roundCalc.chain = chain
				verify := func() error {
					if unlock {
						_, err := n.ctx.verifyProofOfUnlock(51, pol)
						return err
					}
					_, _, err := n.ctx.verifyProofOfLock(blk, pol)
					return err
				}
				round := n.ctx.round
				require.ErrorIs(t, verify(), transient)
				require.Empty(t, round.proofOfLockVerdicts)
				require.NoError(t, verify())
				require.Same(t, round, n.ctx.round)
				require.Len(t, round.proofOfLockVerdicts, 1)
				calls := chain.calls
				require.NoError(t, verify())
				require.Equal(t, calls, chain.calls)
			})
		}
	}
}

func TestProposalBudgetCachesInvalidTimestampPOLVerdict(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	h, msg := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	blk := n.deliverProposal(msg).Document().(*blockProposal).block
	// Endorsement timestamp predates parent block so RoundInfo returns deterministic errInvalidCurrentTime.
	calls := 0
	pol := countedProposalPOL(proposalPOL(t, keys, []int{0}, h[:], time.Unix(1, 0)), &calls)
	_, _, err := n.ctx.verifyProofOfLock(blk, pol)
	require.ErrorIs(t, err, errInvalidCurrentTime)
	require.Equal(t, 1, calls)
	// Replay must hit the cached verdict without repeating signature verification.
	_, _, err = n.ctx.verifyProofOfLock(blk, pol)
	require.ErrorIs(t, err, errInvalidCurrentTime)
	require.Equal(t, 1, calls)
}

func TestProposalBudgetEquivalentPOLKeys(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 2)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	h, original := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	pol := proposalPOL(t, keys, []int{0, 1, 3}, h[:], ts)
	// Sign both copies, then change only one copy's equivalent wire key.
	pol = append(pol, pol[0])
	next := time.Unix(rlRound1TS, 0)
	msg := reProposal(t, original, keys[0], next, pol)
	ens := msg.GetBlockProposal().Endorsements
	require.Len(t, ens[0].Endorser, 65)
	ens[len(ens)-1] = proto.Clone(ens[len(ens)-1]).(*iotextypes.Endorsement)
	ens[len(ens)-1].Endorser = append([]byte(nil), ens[0].Endorser[1:]...)
	r := &RollDPoS{ctx: n.ctx}
	require.NoError(t, r.authenticateConsensusMessage(msg))
	decoded := n.deliverProposal(msg)
	bp := decoded.Document().(*blockProposal)
	require.Len(t, bp.proofOfLock, 3)
	require.NoError(t, n.ctx.CheckBlockProposer(51, bp, decoded.Endorsement()))
}

type transientHeightDAO struct {
	blockdao.BlockDAO
	err error
}

func (d *transientHeightDAO) Height() (uint64, error) {
	if d.err != nil {
		return 0, d.err
	}
	return d.BlockDAO.Height()
}

type transientValidationChain struct {
	ChainManager
	dao *transientHeightDAO
	err error
}

func (c *transientValidationChain) ValidateBlock(blk *block.Block) error {
	// Fail the DAO read inside validation, after proposer/PoL lookups.
	c.dao.err = c.err
	defer func() { c.dao.err = nil }()
	return c.ChainManager.ValidateBlock(blk)
}

func TestProposalBudgetTransientValidationRead(t *testing.T) {
	for _, backed := range []bool{false, true} {
		t.Run(fmt.Sprint(backed), func(t *testing.T) {
			keys, delegates := roundLockKeys()
			var dao *transientHeightDAO
			n := newRLNodeWithMods(t, identityset.PrivateKey(25), delegates, keys, 2, "", chain4Mods{
				dao: func(inner blockdao.BlockDAO) blockdao.BlockDAO {
					dao = &transientHeightDAO{BlockDAO: inner}
					return dao
				},
			}, nil)
			ts := time.Unix(rlRound0TS, 0)
			n.setClock(ts)
			n.prepare(51, 0)
			h, msg := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
			if backed {
				pol := proposalPOL(t, keys, []int{0, 1, 3}, h[:], ts)
				next := time.Unix(rlRound1TS, 0)
				n.setClock(next)
				n.prepare(51, 1)
				n.ctx.round.failedProposal = true
				msg = reProposal(t, msg, keys[0], next, pol)
			}
			decoded := n.deliverProposal(msg)
			failing := &transientValidationChain{ChainManager: n.cm, dao: dao, err: fmt.Errorf("temporary DAO height read failure: %w", db.ErrIO)}
			n.ctx.chain = failing
			_, err := n.ctx.NewProposalEndorsement(decoded)
			require.ErrorIs(t, err, db.ErrIO)
			require.Equal(t, backed, n.ctx.round.failedProposal)
			require.Zero(t, n.ctx.round.failedBackedProposals)
			failing.err = nil
			votes, err := n.ctx.NewProposalEndorsement(decoded)
			require.NoError(t, err)
			require.NotEmpty(t, votes)
			// Unclassified errors must fail closed and consume the round budget.
			require.False(t, transientProposalFailure(errors.New("unclassified validation error")))
		})
	}
}

type epochTimingChain struct {
	ForkChain
	timestamp time.Time
}

func (c epochTimingChain) BlockProposeTime(uint64) (time.Time, error) { return c.timestamp, nil }
func (c epochTimingChain) BlockCommitTime(uint64) (time.Time, error)  { return c.timestamp, nil }

func TestProposalBudgetDelegateCacheLifecycle(t *testing.T) {
	for _, epochSwitch := range []bool{false, true} {
		t.Run(fmt.Sprint(epochSwitch), func(t *testing.T) {
			keys, delegates := roundLockKeys()
			n := newUnstartedRLNode(t, identityset.PrivateKey(25), delegates, keys, 2, "")
			require.False(t, n.ctx.roundCalc.IsKnownDelegate(delegates[0]))
			require.NoError(t, n.ctx.Start(context.Background()))
			t.Cleanup(func() { require.NoError(t, n.ctx.Stop(context.Background())) })
			// No Prepare or successful inbound authentication has warmed the cache.
			require.True(t, n.ctx.roundCalc.IsKnownDelegate(delegates[0]))
			ts := time.Unix(rlRound0TS, 0)
			n.setClock(ts)
			honestKey := keys[0]
			if epochSwitch {
				n.prepare(51, 0)
				honestKey = identityset.PrivateKey(10)
				nextDelegates := append([]string(nil), delegates...)
				nextDelegates[0] = honestKey.PublicKey().Address().String()
				nextEpoch := n.ctx.round.EpochNum() + 1
				n.ctx.roundCalc.delegatesByEpochFunc = func(epoch uint64, _ []byte) ([]string, error) {
					if epoch > nextEpoch {
						return nil, db.ErrNotExist
					}
					return nextDelegates, nil
				}
				calc := n.ctx.roundCalc.Fork(epochTimingChain{n.cm, ts})
				height := n.ctx.round.NextEpochStartHeight()
				_, err := calc.UpdateRound(n.ctx.round, height, n.ctx.BlockInterval(height), ts.Add(n.ctx.BlockInterval(height)), 0)
				require.NoError(t, err)
				require.True(t, n.ctx.roundCalc.IsKnownDelegate(nextDelegates[0]))
				require.True(t, n.ctx.roundCalc.IsKnownDelegate(delegates[0]))
			}
			_, original := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
			n.ctx.chain = failingForkChain{n.cm, n.cm.TipHash()}
			ready := make(chan interface{})
			close(ready)
			r := &RollDPoS{ctx: n.ctx, ready: ready}
			for i := 0; i < 3; i++ {
				msg := reProposal(t, original, identityset.PrivateKey(15+i), ts, nil)
				err := r.ValidateProposalBroadcast(msg)
				if i < 2 {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "too many distinct proposals")
				}
			}
			require.NoError(t, r.ValidateProposalBroadcast(reProposal(t, original, honestKey, ts, nil)))
		})
	}
}

func TestProposalBudgetStartDelegateReadFailure(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newUnstartedRLNode(t, identityset.PrivateKey(25), delegates, keys, 2, "")
	original := n.ctx.roundCalc.delegatesByEpochFunc
	unavailable := db.ErrNotExist
	attempts := 0
	n.ctx.roundCalc.delegatesByEpochFunc = func(uint64, []byte) ([]string, error) {
		attempts++
		return nil, unavailable
	}
	// Best-effort warming must not block startup on minimal/genesis bootstrap chains.
	require.NoError(t, n.ctx.Start(context.Background()))
	require.False(t, n.ctx.roundCalc.IsKnownDelegate(delegates[0]))
	require.Equal(t, 3, attempts)
	require.NoError(t, n.ctx.Stop(context.Background()))

	n2 := newUnstartedRLNode(t, identityset.PrivateKey(25), delegates, keys, 2, "")
	n2.ctx.roundCalc.delegatesByEpochFunc = original
	require.NoError(t, n2.ctx.Start(context.Background()))
	require.True(t, n2.ctx.roundCalc.IsKnownDelegate(delegates[0]))
	require.NoError(t, n2.ctx.Stop(context.Background()))
}

// The startup cache must be ready before gossip admission opens, even when the
// first state read fails and Prepare has not run yet.
func TestProposalBudgetStartTransientDelegateRead(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newUnstartedRLNode(t, identityset.PrivateKey(25), delegates, keys, 2, "")
	ready := make(chan interface{})
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	epoch := n.ctx.roundCalc.rp.GetEpochNum(51)
	calls := 0
	n.ctx.roundCalc.delegatesByEpochFunc = func(e uint64, _ []byte) ([]string, error) {
		select {
		case <-ready:
			t.Fatal("delegate warmup ran after ready opened")
		default:
		}
		if e != epoch {
			return nil, db.ErrNotExist
		}
		calls++
		if calls == 1 {
			return nil, db.ErrIO
		}
		return delegates, nil
	}
	require.NoError(t, n.ctx.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, n.ctx.Stop(context.Background())) })
	require.Equal(t, 2, calls)
	require.True(t, n.ctx.roundCalc.IsKnownDelegate(delegates[3]))
	require.Zero(t, n.ctx.round.Height())
	close(ready)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	_, honest := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	n.ctx.chain = failingForkChain{n.cm, n.cm.TipHash()}
	assertProposalBudgetCachedRelay(t, r, honest, ts)
}

func assertProposalBudgetCachedRelay(t *testing.T, r *RollDPoS, honest *iotextypes.ConsensusMessage, ts time.Time) {
	t.Helper()
	for i := 0; i < 3; i++ {
		msg := reProposal(t, honest, identityset.PrivateKey(15+i), ts, nil)
		msg.Height = honest.Height // reProposal defaults to the harness starting height, 51.
		require.ErrorIs(t, r.authenticateConsensusMessage(msg), errParentStateUnavailable)
		err := r.ValidateProposalBroadcast(msg)
		if i < 2 {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "too many distinct proposals")
		}
	}
	require.ErrorIs(t, r.authenticateConsensusMessage(honest), errParentStateUnavailable)
	// ValidateProposalBroadcast is the relay admission gate.
	require.NoError(t, r.ValidateProposalBroadcast(honest))
}

func TestProposalBudgetPrefetchAcrossEpochBoundary(t *testing.T) {
	for _, path := range []string{"consensus", "block sync"} {
		t.Run(path, func(t *testing.T) {
			keys, delegates := roundLockKeys()
			n := newUnstartedRLNode(t, identityset.PrivateKey(25), delegates, keys, 2, "")
			calc := n.ctx.roundCalc
			epoch := calc.rp.GetEpochNum(51)
			nextHeight := calc.rp.GetEpochHeight(epoch + 1)
			epochLastHeight := calc.rp.GetEpochLastBlockHeight(epoch)
			cfsm, err := consensusfsm.NewConsensusFSM(n.ctx, n.clk)
			require.NoError(t, err)
			r := &RollDPoS{ctx: n.ctx, cfsm: cfsm}
			honestKey := identityset.PrivateKey(10)
			nextDelegates := append([]string(nil), delegates...)
			nextDelegates[nextHeight%uint64(len(delegates))] = honestKey.PublicKey().Address().String()
			prefetchCalls := 0
			selection := func(e uint64, parent []byte) ([]string, error) {
				if e == epoch {
					return delegates, nil
				}
				if e == epoch+1 {
					prefetchCalls++
					// NxtProbationKey is unavailable until the epoch's last block commits.
					if n.chain.TipHeight() < epochLastHeight {
						return nil, db.ErrNotExist
					}
					tipHash := n.chain.TipHash()
					require.Equal(t, tipHash[:], parent)
					return nextDelegates, nil
				}
				return nil, db.ErrNotExist
			}
			calc.delegatesByEpochFunc, calc.proposersByEpochFunc = selection, selection
			require.NoError(t, n.ctx.Start(context.Background()))
			t.Cleanup(func() { require.NoError(t, n.ctx.Stop(context.Background())) })
			require.False(t, calc.IsKnownDelegate(honestKey.PublicKey().Address().String()))
			ts := time.Unix(rlRound0TS, 0)
			for height := uint64(51); height < nextHeight; height++ {
				n.setClock(ts)
				n.prepare(height, 0)
				blk, err := n.cm.MintNewBlock(ts, keys[height%uint64(len(keys))], n.chain.TipHash())
				require.NoError(t, err)
				require.Zero(t, prefetchCalls, "no next-epoch reads before H commits")
				require.False(t, calc.IsKnownDelegate(honestKey.PublicKey().Address().String()))
				if path == "consensus" {
					require.NoError(t, n.ctx.round.AddBlock(blk))
					blkHash := blk.HashBlock()
					vote := NewConsensusVote(blkHash[:], COMMIT)
					done := false
					for _, key := range keys {
						ens, err := endorsement.Endorse(vote, ts, key)
						require.NoError(t, err)
						done, err = n.ctx.Commit(NewEndorsedConsensusMessage(height, vote, ens[0]))
						require.NoError(t, err)
						if done {
							break
						}
					}
					require.True(t, done)
				} else {
					require.NoError(t, blk.Finalize(nil, ts))
					require.NoError(t, n.chain.CommitBlock(blk))
					r.Calibrate(height)
				}
				ts = ts.Add(n.ctx.BlockInterval(height + 1))
			}
			require.Equal(t, 1, prefetchCalls, "warm only after H commits")
			r.Calibrate(epochLastHeight)
			require.Equal(t, 1, prefetchCalls, "repeated commit notifications reuse the cache")
			require.Equal(t, nextHeight-1, n.ctx.round.Height())
			require.True(t, calc.IsKnownDelegate(honestKey.PublicKey().Address().String()))
			require.True(t, calc.IsKnownDelegate(delegates[0]))
			// Mint the new epoch's actual proposer without invoking its UpdateRound.
			n.setClock(ts)
			blk, err := n.cm.MintNewBlock(ts, honestKey, n.chain.TipHash())
			require.NoError(t, err)
			require.Equal(t, nextHeight, blk.Height())
			bp := newBlockProposal(blk, nil)
			ens, err := endorsement.Endorse(bp, ts, honestKey)
			require.NoError(t, err)
			honest, err := NewEndorsedConsensusMessage(nextHeight, bp, ens[0]).Proto()
			require.NoError(t, err)
			n.ctx.chain = failingForkChain{n.cm, n.cm.TipHash()}
			ready := make(chan interface{})
			close(ready)
			assertProposalBudgetCachedRelay(t, &RollDPoS{ctx: n.ctx, ready: ready}, honest, ts)
		})
	}
}
