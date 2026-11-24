// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestProposalRejectsPopulatedFooter(t *testing.T) {
	for _, tc := range []struct {
		name         string
		endorsements bool
		commitTime   bool
	}{
		{name: "endorsements", endorsements: true},
		{name: "commit time", commitTime: true},
		{name: "endorsements and commit time", endorsements: true, commitTime: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			keys, delegates := roundLockKeys()
			n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
			ts := time.Unix(rlRound0TS, 0)
			n.setClock(ts)
			n.prepare(51, 0)
			blk, err := n.cm.MintNewBlock(ts, keys[3], n.chain.TipHash())
			require.NoError(err)
			blkHash := blk.HashBlock()
			var ens []*endorsement.Endorsement
			if tc.endorsements {
				ens = []*endorsement.Endorsement{rlEndorse(t, keys, 0, blkHash[:], COMMIT, ts).Endorsement()}
			}
			var commitTime time.Time
			if tc.commitTime {
				commitTime = ts
			}
			require.NoError(blk.Finalize(ens, commitTime))
			bp := newBlockProposal(blk, nil)
			proposalEns, err := endorsement.Endorse(bp, ts, keys[3])
			require.NoError(err)
			wire, err := NewEndorsedConsensusMessage(51, bp, proposalEns[0]).Proto()
			require.NoError(err)
			ecm := &EndorsedConsensusMessage{}
			require.NoError(ecm.LoadProto(wire, n.deser))
			require.True(endorsement.VerifyEndorsedDocument(ecm))
			received := ecm.Document().(*blockProposal)
			require.Equal(blkHash, received.block.HashBlock())

			require.EqualError(n.ctx.CheckBlockProposer(51, received, ecm.Endorsement()), "block proposal must have an empty footer")
			res, err := n.ctx.NewProposalEndorsement(ecm)
			require.EqualError(err, "block proposal must have an empty footer")
			require.Nil(res)
			require.EqualError(n.ctx.round.AddBlock(received.block), "block proposal must have an empty footer")
			require.Nil(n.ctx.round.Block(blkHash[:]))
			require.False(n.ctx.round.IsLocked())
			require.Empty(n.ctx.round.ProofOfLock())
			require.Empty(n.ctx.round.eManager.signedVotes)
			require.False(n.ctx.round.refusedProposal)
			require.False(n.ctx.round.abstainedProposal)
		})
	}
}

func TestProposalEmptyFooterAndProofOfLock(t *testing.T) {
	for _, topic := range []ConsensusVoteTopic{PROPOSAL, COMMIT} {
		t.Run(strconv.Itoa(int(topic)), func(t *testing.T) {
			require := require.New(t)
			keys, delegates := roundLockKeys()
			n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
			round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
			blkHash, wire := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], round0)
			n.setClock(round0)
			n.prepare(51, 0)
			ecm := n.deliverProposal(wire)
			blk := ecm.Document().(*blockProposal).block
			require.Empty(blk.Endorsements())
			require.True(blk.CommitTime().IsZero())
			require.NoError(n.ctx.round.AddBlock(blk))
			res, err := n.ctx.NewProposalEndorsement(ecm)
			require.NoError(err)
			require.Equal(blkHash[:], voteOf(t, res).BlockHash())

			pol := make([]*endorsement.Endorsement, 0, 3)
			for _, idx := range []int{0, 2, 3} {
				pol = append(pol, rlEndorse(t, keys, idx, blkHash[:], topic, round0).Endorsement())
			}
			n.setClock(round1)
			n.prepare(51, 1)
			ecm = n.deliverProposal(reProposal(t, wire, keys[0], round1, pol))
			bp := ecm.Document().(*blockProposal)
			require.Len(bp.proofOfLock, 3)
			require.Empty(bp.block.Endorsements())
			require.True(bp.block.CommitTime().IsZero())
			require.NoError(n.ctx.round.AddBlock(bp.block))
			res, err = n.ctx.NewProposalEndorsement(ecm)
			require.NoError(err)
			require.Equal(blkHash[:], voteOf(t, res).BlockHash())
		})
	}
}
