// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"testing"
	"time"

	"github.com/facebookgo/clock"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestQConPartialCommitLivenessRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 24-node XMSS tree generation in -short mode")
	}
	require := require.New(t)

	// Stage B starts at height 2, Stage C at height 3.
	const (
		stageAH = uint64(1)
		dualH   = uint64(2)
		pureH   = uint64(3)
	)

	baseDelegates := make([]string, 24)
	for i := 0; i < 24; i++ {
		baseDelegates[i] = identityset.Address(i).String()
	}
	g := makeQConGenesis(baseDelegates)
	g.QConStageABlockHeight = stageAH
	g.QConDualBlockHeight = dualH
	g.QConPureBlockHeight = pureH
	mat := newQConTestMaterial(t, g, blockchain.DefaultConfig.ID, true, true)

	setClock := func(clk *clock.Mock, target time.Time) {
		clk.Add(target.Sub(clk.Now()))
	}
	clk := clock.NewMock()
	setClock(clk, time.Unix(rlGenesisTS, 0))

	nodes := make([]*qconClusterNode, 24)
	for i := 0; i < 24; i++ {
		nodes[i] = buildQConNode(t, i, g, mat, clk)
	}

	wireRoundtripMsg := func(t *testing.T, src *EndorsedConsensusMessage, dst *qconClusterNode) *EndorsedConsensusMessage {
		t.Helper()
		pb, err := src.Proto()
		require.NoError(err)
		raw, err := proto.Marshal(pb)
		require.NoError(err)
		var decodedPb iotextypes.ConsensusMessage
		require.NoError(proto.Unmarshal(raw, &decodedPb))
		out := &EndorsedConsensusMessage{}
		require.NoError(out.LoadProto(&decodedPb, dst.ctx.BlockDeserializer()))
		return out
	}

	require.True(nodes[0].ctx.AllowPreCommitShortcut(stageAH))
	require.False(nodes[0].ctx.AllowPreCommitShortcut(dualH))
	require.False(nodes[0].ctx.AllowPreCommitShortcut(pureH))

	runRoundAndCommit := func(h uint64, round0TS time.Time, partialCommitSplit bool) {
		setClock(clk, round0TS)
		var prop0 *EndorsedConsensusMessage
		for _, n := range nodes {
			require.NoError(n.ctx.Prepare())
			res, err := n.ctx.Proposal()
			require.NoError(err)
			if res != nil {
				prop0 = res.(*EndorsedConsensusMessage)
			}
		}
		require.NotNil(prop0)
		bp0 := prop0.Document().(*blockProposal)
		require.NotNil(bp0)

		propVotes0 := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			delivered := wireRoundtripMsg(t, prop0, n)
			require.NoError(n.ctx.CheckBlockProposerMsg(delivered))
			res, err := n.ctx.NewProposalEndorsement(delivered)
			require.NoError(err)
			propVotes0 = append(propVotes0, res.([]*EndorsedConsensusMessage)[0])
		}
		lockVotes0 := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range propVotes0 {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewLockEndorsement(dv)
				require.NoError(err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(emitted)
			lockVotes0 = append(lockVotes0, emitted)
		}

		if !partialCommitSplit {
			commitVotes0 := make([]*EndorsedConsensusMessage, 0, 24)
			for _, n := range nodes {
				var emitted *EndorsedConsensusMessage
				for _, v := range lockVotes0 {
					dv := wireRoundtripMsg(t, v, n)
					require.NoError(n.ctx.CheckVoteEndorserMsg(dv))
					res, err := n.ctx.NewPreCommitEndorsement(dv)
					require.NoError(err)
					if res != nil && emitted == nil {
						emitted = res.([]*EndorsedConsensusMessage)[0]
					}
				}
				require.NotNil(emitted)
				commitVotes0 = append(commitVotes0, emitted)
			}
			for _, n := range nodes {
				committed := false
				for _, v := range commitVotes0 {
					dv := wireRoundtripMsg(t, v, n)
					require.NoError(n.ctx.CheckVoteEndorserMsg(dv))
					ok, err := n.ctx.Commit(dv)
					require.NoError(err)
					if ok {
						committed = true
						break
					}
				}
				require.True(committed)
			}
			return
		}

		// Simulate partial split: only first 16 validators reach COMMIT at round 0 (< 17 quorum).
		partialCommits := make([]*EndorsedConsensusMessage, 0, 16)
		for i := 0; i < 16; i++ {
			n := nodes[i]
			var emitted *EndorsedConsensusMessage
			for _, v := range lockVotes0 {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewPreCommitEndorsement(dv)
				require.NoError(err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(emitted)
			partialCommits = append(partialCommits, emitted)
		}
		for i := 0; i < 16; i++ {
			for _, cv := range partialCommits {
				dv := wireRoundtripMsg(t, cv, nodes[i])
				require.NoError(nodes[i].ctx.CheckVoteEndorserMsg(dv))
				ok, err := nodes[i].ctx.Commit(dv)
				require.NoError(err)
				require.False(ok, "16 partial commits must not commit")
			}
		}

		// Round 1: node 0 still retains PreCommitEndorsement(), while ConsensusFSM skips
		// the pre-commit shortcut under IIP-66 so all 24 sign PROPOSAL -> LOCK -> COMMIT in round 1.
		round1TS := round0TS.Add(20 * time.Second)
		setClock(clk, round1TS)

		var prop1 *EndorsedConsensusMessage
		for i := 0; i < 23; i++ {
			n := nodes[i]
			require.NoError(n.ctx.Prepare())
			if i == 0 {
				require.NotNil(n.ctx.PreCommitEndorsement())
				cfsm, err := consensusfsm.NewConsensusFSM(n.ctx, clk)
				require.NoError(err)
				require.NotNil(cfsm)
			}
			res, err := n.ctx.Proposal()
			require.NoError(err)
			if res != nil {
				prop1 = res.(*EndorsedConsensusMessage)
			}
		}
		if prop1 != nil {
			// Verify lagging node 23 can validate Stage B proof-of-lock BEFORE calling Prepare().
			require.NoError(nodes[23].ctx.CheckBlockProposerMsg(wireRoundtripMsg(t, prop1, nodes[23])))
		}
		require.NoError(nodes[23].ctx.Prepare())
		if res, err := nodes[23].ctx.Proposal(); err != nil {
			require.NoError(err)
		} else if res != nil {
			prop1 = res.(*EndorsedConsensusMessage)
		}
		require.NotNil(prop1)
		bp1 := prop1.Document().(*blockProposal)
		require.True(bp1.hasPol)
		require.Equal(bp0.round, bp1.polRound)
		require.Equal(nodes[0].ctx.round.Number(), bp1.round)
		require.Greater(bp1.round, bp0.round)

		propVotes1 := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			delivered := wireRoundtripMsg(t, prop1, n)
			require.NoError(n.ctx.CheckBlockProposerMsg(delivered))
			res, err := n.ctx.NewProposalEndorsement(delivered)
			require.NoError(err)
			propVotes1 = append(propVotes1, res.([]*EndorsedConsensusMessage)[0])
		}
		lockVotes1 := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range propVotes1 {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewLockEndorsement(dv)
				require.NoError(err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(emitted)
			lockVotes1 = append(lockVotes1, emitted)
		}
		commitVotes1 := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range lockVotes1 {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewPreCommitEndorsement(dv)
				require.NoError(err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(emitted)
			commitVotes1 = append(commitVotes1, emitted)
		}
		for _, n := range nodes {
			committed := false
			for _, v := range commitVotes1 {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(n.ctx.CheckVoteEndorserMsg(dv))
				ok, err := n.ctx.Commit(dv)
				require.NoError(err)
				if ok {
					committed = true
					break
				}
			}
			require.True(committed, "node %d failed to recover from 16/24 partial COMMIT split at height %d", n.idx, h)
			require.Equal(h, n.chain.TipHeight())
		}
	}

	runRoundAndCommit(1, time.Unix(rlGenesisTS+20, 0), false)
	runRoundAndCommit(dualH, time.Unix(rlGenesisTS+40, 0), true)
	runRoundAndCommit(pureH, time.Unix(rlGenesisTS+100, 0), true)
}
