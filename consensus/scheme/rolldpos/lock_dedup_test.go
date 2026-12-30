// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"testing"
	"time"

	"github.com/facebookgo/clock"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestNewLockEndorsementDeduplicatesSurplusProposalVotes(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)

	n := newRLNode(t, keys[1], delegates, keys, 1)
	prevHash := n.chain.TipHash()
	hashA, propA := mintProposal(t, n.cm, prevHash, keys[3], round0)

	n.setClock(round0)
	n.prepare(51, 0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
	r.NoError(err)

	// With 4 delegates, quorum is 3. Votes #1 and #2 stay below quorum.
	for _, idx := range []int{0, 1} {
		lockRes, err := n.ctx.NewLockEndorsement(rlEndorse(t, keys, idx, hashA[:], PROPOSAL, round0))
		r.NoError(err)
		r.Nil(lockRes)
	}

	// Vote #3 hits 2/3 quorum and emits the LOCK endorsement once.
	lockRes, err := n.ctx.NewLockEndorsement(rlEndorse(t, keys, 2, hashA[:], PROPOSAL, round0))
	r.NoError(err)
	r.NotNil(lockRes)
	vote := voteOf(t, lockRes)
	r.Equal(LOCK, vote.Topic())
	r.Equal(hashA[:], vote.BlockHash())

	// Surplus vote #4 beyond quorum must not re-sign or re-broadcast LOCK.
	surplusRes, err := n.ctx.NewLockEndorsement(rlEndorse(t, keys, 3, hashA[:], PROPOSAL, round0))
	r.NoError(err)
	r.Nil(surplusRes)

	// Advancing to a new round resets lockBroadcasted so a fresh round polka
	// emits LOCK again cleanly.
	n.setClock(round1)
	n.prepare(51, 1)
	for _, idx := range []int{0, 1} {
		res, err := n.ctx.NewLockEndorsement(rlEndorse(t, keys, idx, hashA[:], PROPOSAL, round1))
		r.NoError(err)
		r.Nil(res)
	}
	round1Lock, err := n.ctx.NewLockEndorsement(rlEndorse(t, keys, 2, hashA[:], PROPOSAL, round1))
	r.NoError(err)
	r.NotNil(round1Lock)
	r.Equal(LOCK, voteOf(t, round1Lock).Topic())

	// Surplus vote #4 in round 1 is also deduplicated.
	round1Surplus, err := n.ctx.NewLockEndorsement(rlEndorse(t, keys, 3, hashA[:], PROPOSAL, round1))
	r.NoError(err)
	r.Nil(round1Surplus)
}

func TestLimitVoteBroadcastThrottledSweepPreservesBucketBudget(t *testing.T) {
	r := require.New(t)
	clk := clock.NewMock()
	rp := &RollDPoS{ctx: &rollDPoSCtx{clock: clk}}

	// Fill delegate 0's bucket for height 51 to capacity with distinct timestamps.
	for i := 0; i < maxVotesPerDelegateTopic; i++ {
		vote := NewConsensusVote([]byte{byte(i)}, PROPOSAL)
		ts := time.Unix(rlRound0TS+int64(i), 0)
		ens, err := endorsement.Endorse(vote, ts, identityset.PrivateKey(0))
		r.NoError(err)
		msg, err := NewEndorsedConsensusMessage(51, vote, ens[0]).Proto()
		r.NoError(err)
		r.NoError(rp.limitVoteBroadcast(msg, ens[0]))
	}

	// Next distinct vote in the same bucket before window expiry is rejected.
	overflowVote := NewConsensusVote([]byte{0xfe}, PROPOSAL)
	overflowEns, err := endorsement.Endorse(overflowVote, time.Unix(rlRound0TS+99, 0), identityset.PrivateKey(0))
	r.NoError(err)
	overflowMsg, err := NewEndorsedConsensusMessage(51, overflowVote, overflowEns[0]).Proto()
	r.NoError(err)
	r.ErrorIs(rp.limitVoteBroadcast(overflowMsg, overflowEns[0]), scheme.ErrDuplicateConsensusBroadcast)

	// Advance clock to just before expiry, trigger a sweep via another delegate,
	// then step just past voteBroadcastWindow (< voteDuplicateTTL since last sweep).
	// Bucket-at-capacity must still trigger a sweep so the expired bucket admits a fresh vote.
	clk.Add(voteBroadcastWindow - time.Millisecond)
	otherVote := NewConsensusVote([]byte{0x01}, PROPOSAL)
	otherEns, err := endorsement.Endorse(otherVote, time.Unix(rlRound0TS, 0), identityset.PrivateKey(1))
	r.NoError(err)
	otherMsg, err := NewEndorsedConsensusMessage(52, otherVote, otherEns[0]).Proto()
	r.NoError(err)
	r.NoError(rp.limitVoteBroadcast(otherMsg, otherEns[0]))

	clk.Add(2 * time.Millisecond)
	freshVote := NewConsensusVote([]byte{0xff}, PROPOSAL)
	freshEns, err := endorsement.Endorse(freshVote, time.Unix(rlRound0TS+100, 0), identityset.PrivateKey(0))
	r.NoError(err)
	freshMsg, err := NewEndorsedConsensusMessage(51, freshVote, freshEns[0]).Proto()
	r.NoError(err)
	r.NoError(rp.limitVoteBroadcast(freshMsg, freshEns[0]))
}
