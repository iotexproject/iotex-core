// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// newAbstainBloomNode starts delegate idx, next proposer after round 0, with
// the logs bloom check set to enabled, startup abstention on an intact
// consensus DB, pre-mint reported on the returned channel, and a count of the
// blocks it validates; inWindow activates it at round 0 of height 51
func newAbstainBloomNode(t *testing.T, idx int, enabled, inWindow bool) (*rlNode, *countingChain, chan string) {
	keys, delegates := roundLockKeys()
	dbPath := filepath.Join(t.TempDir(), "consensus.db")
	putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))
	n := newRLNodeWithMods(t, identityset.PrivateKey(25), delegates, keys, idx, dbPath,
		aleutianAt(1), bloomCheck(enabled), WithStartupAbstention(true))
	n.setClock(time.Unix(rlRound0TS, 0))
	n.prepare(51, 0)
	require.False(t, n.ctx.abstaining())
	if inWindow {
		require.NoError(t, n.ctx.Activate(false))
		require.NoError(t, n.ctx.Activate(true))
		require.True(t, n.ctx.abstaining())
	}
	minted := withPremint(n)
	cc := &countingChain{ChainManager: n.ctx.chain}
	n.ctx.chain = cc
	return n, cc, minted
}

// followQuorum feeds the other delegates' PROPOSAL, LOCK and COMMIT votes on
// blkHash in round 0 and requires the node to commit the block; signs reports
// whether the node may sign its own LOCK and COMMIT on the way
func followQuorum(t *testing.T, n *rlNode, self int, blkHash []byte, signs bool) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	var others []int
	for i := 0; i < rlNumDelegates; i++ {
		if i != self {
			others = append(others, i)
		}
	}
	checkSigned := func(res interface{}, err error, topic ConsensusVoteTopic) {
		if signs {
			r.NoError(err)
			r.Equal(topic, voteOf(t, res).Topic())
			return
		}
		r.ErrorContains(err, "runtime activation")
		r.Nil(res)
	}
	var (
		res interface{}
		err error
	)
	for _, idx := range others {
		res, err = n.ctx.NewLockEndorsement(rlEndorse(t, keys, idx, blkHash, PROPOSAL, round0))
	}
	checkSigned(res, err, LOCK)
	r.True(n.ctx.round.IsLocked(), "the polka moves the lock, signed or not")
	for _, idx := range others {
		res, err = n.ctx.NewPreCommitEndorsement(rlEndorse(t, keys, idx, blkHash, LOCK, round0))
	}
	checkSigned(res, err, COMMIT)
	var committed bool
	for _, idx := range others {
		committed, err = n.ctx.Commit(rlEndorse(t, keys, idx, blkHash, COMMIT, round0))
		r.NoError(err)
		if committed {
			break
		}
	}
	r.True(committed)
	r.Equal(uint64(51), n.chain.TipHeight())
	r.Equal(blkHash, func() []byte { h := n.chain.TipHash(); return h[:] }())
}

// The logs bloom check (on or off) and a runtime abstention (inside or outside
// the window) combine: an abstaining node still runs the bloom entry check, so
// a refused proposal is registered and the node follows a quorum on it; only a
// proposal taken in and not refused reaches the pre-mint, which the window
// then holds back; each block is validated once.
func TestRuntimeAbstentionWithLogsBloomCheck(t *testing.T) {
	const self, proposer = 0, 3 // node 0 proposes height 52, round 0
	keys, _ := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	for _, c := range []struct {
		name       string
		check      bool
		inWindow   bool
		mismatched bool
		// what NewProposalEndorsement returns: "" endorses, else an error
		wantErr string
		premint bool
	}{
		{"check on, in window, mismatched bloom", true, true, true, errLogsBloomMismatch.Error(), false},
		{"check on, in window, honest", true, true, false, "runtime activation", false},
		{"check on, out of window, mismatched bloom", true, false, true, errLogsBloomMismatch.Error(), false},
		{"check on, out of window, honest", true, false, false, "", true},
		{"check off, in window, mismatched bloom", false, true, true, "runtime activation", false},
		{"check off, in window, honest", false, true, false, "runtime activation", false},
		{"check off, out of window, mismatched bloom", false, false, true, "", true},
		{"check off, out of window, honest", false, false, false, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := require.New(t)
			n, cc, minted := newAbstainBloomNode(t, self, c.check, c.inWindow)
			blk := mintBlock(t, n, proposer, round0, true)
			if c.mismatched {
				blk = withLogsBloom(t, blk, keys[proposer], filledBloom(t, 0x00))
			}
			blkHash := blk.HashBlock()
			before := refusedCount(t)

			res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, blk, keys[proposer], round0)))
			if c.wantErr == "" {
				r.NoError(err)
				r.Equal(blkHash[:], endorsedHash(t, res))
			} else {
				r.ErrorContains(err, c.wantErr)
				r.Nil(res)
			}
			r.Equal(1, cc.validated, "validated once")
			r.NotNil(n.ctx.round.Block(blkHash[:]), "registered, so a quorum on it can be followed")
			wantRefused := before
			if c.check && c.mismatched {
				wantRefused++ // the bloom entry check ran, abstaining or not
			}
			r.Equal(wantRefused, refusedCount(t))
			if c.premint {
				requirePremint(t, minted, fmt.Sprintf("%d by %s", rlRound1TS, identityset.Address(self).String()))
			} else {
				requireNoPremint(t, minted)
			}

			// the same proposal again. An abstaining node, or one that refused
			// the block for its bloom, validates nothing more; a node that
			// endorsed it re-endorses it as before this change, validating it
			// again, which is not the window's concern
			_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, blk, keys[proposer], round0)))
			if c.wantErr != "" {
				r.Error(err)
				r.Equal(1, cc.validated, "not validated twice")
				requireNoPremint(t, minted)
			}

			followQuorum(t, n, self, blkHash[:], !c.inWindow)
		})
	}
}

// Across rounds of the window, an abstaining node validates a block once: a
// block refused for its bloom is known at the height (bloomKnown) when it is
// re-proposed with a proof of lock, and a proposal refused for the round lock
// is registered once per round (refusedProposal), its repeats dropped.
func TestRuntimeAbstentionBloomKnownAndRefusedProposal(t *testing.T) {
	keys, _ := roundLockKeys()
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)

	t.Run("bloom refused, then re-proposed with a proof of lock", func(t *testing.T) {
		r := require.New(t)
		const self = 1
		n, cc, _ := newAbstainBloomNode(t, self, true, true)
		mismatched := withLogsBloom(t, mintBlock(t, n, 3, round0, true), keys[3], filledBloom(t, 0x00))
		h := mismatched.HashBlock()
		prop := proposalOf(t, mismatched, keys[3], round0)
		_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(prop))
		r.ErrorIs(err, errLogsBloomMismatch)
		r.Equal(1, cc.validated)

		// round 1, still inside the window: its proposer re-proposes the
		// block with the polka of round 0
		n.setClock(round1)
		n.prepare(51, 1)
		r.True(n.ctx.abstaining())
		pol := proposalPOL(t, keys, []int{0, 2, 3}, h[:], round0)
		_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(reProposal(t, prop, keys[0], round1, pol)))
		r.ErrorIs(err, errLogsBloomMismatch, "its verdict stands; nothing is endorsed inside the window")
		r.Equal(1, cc.validated, "a block known refused for its bloom is not validated again")
		r.NotNil(n.ctx.round.Block(h[:]), "still registered")
	})

	t.Run("refused for the round lock", func(t *testing.T) {
		r := require.New(t)
		const self = 1
		n, cc, _ := newAbstainBloomNode(t, self, true, true)
		lockBlk := mintBlock(t, n, 3, round0, false)
		lh := lockBlk.HashBlock()
		_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, lockBlk, keys[3], round0)))
		r.ErrorContains(err, "runtime activation")
		for _, idx := range []int{0, 2, 3} {
			n.feedVote(keys, idx, lh[:], PROPOSAL, round0)
		}
		r.True(n.ctx.round.IsLocked(), "locked on the polka without signing")
		r.Equal(1, cc.validated)

		// round 1, still inside the window: its proposer proposes a block
		// conflicting with the lock, without a proof of lock
		n.setClock(round1)
		n.prepare(51, 1)
		r.True(n.ctx.abstaining())
		other := mintBlock(t, n, 0, round1, true)
		otherProp := proposalOf(t, other, keys[0], round1)
		for i := 0; i < 3; i++ {
			_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(otherProp))
			r.Error(err)
		}
		r.Equal(2, cc.validated, "the conflicting block is validated once in the round, not per repeat")
		oh := other.HashBlock()
		r.NotNil(n.ctx.round.Block(oh[:]), "and kept, so a later polka on it can be observed")
	})
}
