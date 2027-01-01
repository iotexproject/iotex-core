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

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestProposalRecordsSigningAndRefusesConflictingMintAfterRestart(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	producer := identityset.PrivateKey(25)
	round0 := time.Unix(rlRound0TS, 0)

	// Delegate 3 is the proposer at height 51, round 0 (same fixture as safety_store_test.go).
	dbPath := filepath.Join(t.TempDir(), "consensus.db")
	node := newRLNodeWithDB(t, producer, delegates, keys, 3, dbPath)
	node.setClock(round0)
	node.prepare(51, 0)
	r.True(node.ctx.round.enforceLock)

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
	//    persisted but minted block cache was lost) must refuse to mint a second
	//    conflicting proposal in the same (height, round).
	r.NoError(node.ctx.round.SetMintedBlock(nil))
	msg3, err := node.ctx.Proposal()
	r.Error(err)
	r.Nil(msg3)
	r.Contains(err.Error(), "refuse to sign")

	r.NoError(node.ctx.Stop(context.Background()))
}

func TestProposalRefusesMintAfterPersistedEmptyProposalVote(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	producer := identityset.PrivateKey(25)
	round0 := time.Unix(rlRound0TS, 0)

	dbPath := filepath.Join(t.TempDir(), "consensus-empty.db")
	node := newRLNodeWithDB(t, producer, delegates, keys, 3, dbPath)
	node.setClock(round0)
	node.prepare(51, 0)
	r.True(node.ctx.round.enforceLock)

	// Persist an empty-block PROPOSAL(nil) vote for (height=51, round=0).
	r.NoError(node.ctx.round.eManager.RecordSignedVote(PROPOSAL, &signedVote{
		height:  51,
		round:   0,
		blkHash: nil,
	}))
	r.Nil(node.ctx.round.CachedMintedBlock())

	// mintNewBlock / Proposal() must refuse before minting any new block.
	msg, err := node.ctx.Proposal()
	r.Error(err)
	r.Nil(msg)
	r.Contains(err.Error(), "refuse to sign")
	r.Nil(node.ctx.round.CachedMintedBlock(), "must not mint a block after persisted PROPOSAL(nil) vote")

	// When enforceLock is disabled, checkBeforeMintProposal is a no-op.
	node.ctx.round.enforceLock = false
	r.NoError(node.ctx.round.checkBeforeMintProposal())

	r.NoError(node.ctx.Stop(context.Background()))
}
