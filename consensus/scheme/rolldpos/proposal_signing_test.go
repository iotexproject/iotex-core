// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func newProposalSigningTestNode(t *testing.T, dbName string) (*rlNode, []crypto.PrivateKey, time.Time) {
	t.Helper()
	r := require.New(t)
	keys, delegates := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	// Delegate 3 is the proposer at height 51, round 0 (same fixture as safety_store_test.go).
	node := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 3, filepath.Join(t.TempDir(), dbName))
	t.Cleanup(func() { r.NoError(node.ctx.Stop(context.Background())) })
	node.setClock(round0)
	node.prepare(51, 0)
	r.True(node.ctx.round.enforceLock)
	return node, keys, round0
}

func assertProposalSkipped(t *testing.T, node *rlNode, msg string) {
	t.Helper()
	r := require.New(t)
	got, err := node.ctx.Proposal()
	r.NoError(err)
	r.True(got == nil, msg)
}

func TestProposalRecordsSigningAndRefusesConflictingMintAfterRestart(t *testing.T) {
	r := require.New(t)
	node, _, _ := newProposalSigningTestNode(t, "consensus.db")

	// 1. First Proposal() mints a block and records PROPOSAL signing in eManager.
	msg, err := node.ctx.Proposal()
	r.NoError(err)
	r.NotNil(msg)
	ecm, ok := msg.(*EndorsedConsensusMessage)
	r.True(ok)
	bp, ok := ecm.Document().(*blockProposal)
	r.True(ok)
	blkHash := bp.block.HashBlock()

	sv := node.ctx.round.eManager.SignedVote(PROPOSAL)
	r.NotNil(sv, "Proposal() must persist signed PROPOSAL record")
	r.Equal(uint64(51), sv.height)
	r.Equal(uint32(0), sv.round)
	r.Equal(blkHash[:], sv.blkHash)

	// 2. Re-proposing with the same cached block in the same round is allowed.
	msg2, err := node.ctx.Proposal()
	r.NoError(err)
	r.NotNil(msg2)

	// 3. Clearing the cached minted block (simulating restart where signedVotes
	//    persisted but minted block cache was lost) must skip minting a second
	//    conflicting proposal in the same (height, round) and return untyped
	//    (nil, nil) so ConsensusFSM proceeds to vote without busy-looping.
	r.NoError(node.ctx.round.SetMintedBlock(nil))
	assertProposalSkipped(t, node, "Proposal() must return untyped nil interface when skipping proposal")
	r.Nil(node.ctx.round.CachedMintedBlock(), "must not mint a second block after persisted PROPOSAL")
}

func TestProposalRefusesMintAfterPersistedEmptyProposalVote(t *testing.T) {
	r := require.New(t)
	node, _, _ := newProposalSigningTestNode(t, "consensus-empty.db")

	// Persist an empty-block PROPOSAL(nil) vote for (height=51, round=0).
	r.NoError(node.ctx.round.eManager.RecordSignedVote(PROPOSAL, &signedVote{height: 51, round: 0}))
	r.Nil(node.ctx.round.CachedMintedBlock())

	// Proposal() must skip proposing cleanly (untyped nil, nil) without minting.
	assertProposalSkipped(t, node, "Proposal() must return untyped nil interface when skipping proposal")
	r.Nil(node.ctx.round.CachedMintedBlock(), "must not mint a block after persisted PROPOSAL(nil) vote")

	// checkBeforeMintProposal itself returns an error when enforceLock is true,
	// and is a no-op when enforceLock is disabled.
	r.Error(node.ctx.round.checkBeforeMintProposal())
	node.ctx.round.enforceLock = false
	r.NoError(node.ctx.round.checkBeforeMintProposal())
}

func TestProposalSkipsCleanlyOnConflictingPersistedVoteForLockedOrCachedBlock(t *testing.T) {
	r := require.New(t)
	node, keys, round0 := newProposalSigningTestNode(t, "consensus-locked-conflict.db")

	// Mint and cache a block in round 0, then register it in the endorsement manager.
	msg, err := node.ctx.Proposal()
	r.NoError(err)
	r.NotNil(msg)
	bp := msg.(*EndorsedConsensusMessage).Document().(*blockProposal)
	blkHash := bp.block.HashBlock()
	r.NoError(node.ctx.round.eManager.RegisterBlock(bp.block))

	// Case 1: Unlocked round with CachedMintedBlock() != nil and a conflicting
	// persisted PROPOSAL(nil) vote must return untyped (nil, nil) without error.
	r.NoError(node.ctx.round.eManager.RecordSignedVote(PROPOSAL, &signedVote{height: 51, round: 0}))
	r.NotNil(node.ctx.round.CachedMintedBlock())
	assertProposalSkipped(t, node, "Proposal() must return untyped nil interface on conflicting cached block")

	// Case 2: Locked round with a valid ProofOfLock and a conflicting persisted
	// PROPOSAL(nil) vote must return untyped (nil, nil) without error.
	pol := make([]*endorsement.Endorsement, 0, 3)
	for i := 0; i < 3; i++ {
		pol = append(pol, rlEndorse(t, keys, i, blkHash[:], PROPOSAL, round0).Endorsement())
	}
	r.NoError(node.ctx.round.lockOn(blkHash[:], 0, pol))
	r.True(node.ctx.round.IsLocked())
	r.True(node.ctx.round.hasValidProofOfLock())
	assertProposalSkipped(t, node, "Proposal() must return untyped nil interface on conflicting locked block")
}
