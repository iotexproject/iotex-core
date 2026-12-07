// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
)

func TestPreSignGuardO1StorageAndLegacyMigration(t *testing.T) {
	domain := [32]byte{0x11}
	id := [20]byte{0x22}
	certID := [32]byte{0x33}
	treeSigner := tree(t)

	mem := NewMemPreSignStore()
	g := NewPreSignGuard(mem, id)
	ok, err := g.IsSynchronized(id, 1)
	require.NoError(t, err)
	require.True(t, ok)

	for h := uint64(1); h <= 300; h++ {
		_, _, _, err := g.PreSignReserveAndSign(treeSigner, certID, 1, 1, h, 0, MsgKindCommitVote, h*10, [32]byte{byte(h), 1}, domain)
		require.NoError(t, err)
	}
	// Pruning caps total reservations around PreSignReservationRetention + 2 fixed keys (meta + leaf).
	require.Less(t, mem.KeyCount(), int(PreSignReservationRetention)*2+16)

	// Recent height within retention window must still retransmit idempotently.
	ok, err = g.IsSynchronized(id, 300)
	require.NoError(t, err)
	require.True(t, ok)
	_, _, retransmit, err := g.PreSignReserveAndSign(treeSigner, certID, 1, 1, 300, 0, MsgKindCommitVote, 300*10, [32]byte{byte(300 & 0xff), 1}, domain)
	require.NoError(t, err)
	require.True(t, retransmit)

	// Verify BoltDB persistence & legacy JSON v1 migration.
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "legacy_migrate.db")
	kv := db.NewBoltDB(cfg)
	require.NoError(t, kv.Start(context.Background()))
	defer func() { _ = kv.Stop(context.Background()) }()

	kvStore := NewKVStorePreSignStore(kv, "qcon")
	expectedNext := uint32(treeSigner.LastSignedIndex() + 20)
	legacyResSig := bytes.Repeat([]byte{0x99}, xmss.SigSize)
	legacy := signingJournal{
		Version:    1,
		MaxHeight:  400,
		Sequence:   1,
		Generation: 1,
		CertID:     certID,
		PublicKey:  treeSigner.PublicKeyBytes(),
		NextLeaf:   expectedNext,
		Reservations: []reservation{{
			Height:     400,
			Round:      0,
			Kind:       MsgKindProposalVote,
			DocHash:    [32]byte{0x55},
			CertID:     certID,
			Domain:     domain,
			Generation: 1,
			Sequence:   1,
			Timestamp:  1000,
			Leaf:       expectedNext - 1,
			Signature:  legacyResSig,
		}},
	}
	rawLegacy, err := json.Marshal(legacy)
	require.NoError(t, err)
	require.NoError(t, kvStore.Put(id[:], rawLegacy))

	migrated := NewPreSignGuard(kvStore, id)
	js, err := migrated.State(id)
	require.NoError(t, err)
	require.Equal(t, uint64(400), js.MaxHeight)
	require.Equal(t, expectedNext, js.NextLeaf)

	_, err = migrated.IsSynchronized(id, 400)
	require.NoError(t, err)
	gotSig, gotLeaf, re, err := migrated.PreSignReserveAndSign(treeSigner, certID, 1, 1, 400, 0, MsgKindProposalVote, 1000, [32]byte{0x55}, domain)
	require.NoError(t, err)
	require.True(t, re)
	require.Equal(t, expectedNext-1, gotLeaf)
	require.Equal(t, legacyResSig, gotSig)

	_, nextLeaf, re, err := migrated.PreSignReserveAndSign(treeSigner, certID, 1, 1, 401, 0, MsgKindProposalVote, 1001, [32]byte{0x56}, domain)
	require.NoError(t, err)
	require.False(t, re)
	require.Equal(t, expectedNext, nextLeaf)

	// Legacy monolithic key must be removed once migrated to v2 binary keys.
	legacyAfter, err := kvStore.Get(id[:])
	require.NoError(t, err)
	require.Empty(t, legacyAfter)
	metaAfter, err := kvStore.Get(v2MetaKey(id))
	require.NoError(t, err)
	require.Len(t, metaAfter, v2MetaSize)

	// Starting a fresh journal directly above PreSignReservationRetention must keep queue
	// entries intact and bound total stored keys once height advances beyond retention.
	highMem := NewMemPreSignStore()
	highGuard := NewPreSignGuard(highMem, id)
	ok, err = highGuard.IsSynchronized(id, 1000)
	require.NoError(t, err)
	require.True(t, ok)
	for h := uint64(1000); h <= 1300; h++ {
		_, _, _, err := highGuard.PreSignReserveAndSign(treeSigner, certID, 1, 1, h, 0, MsgKindCommitVote, h*10, [32]byte{byte(h), 2}, domain)
		require.NoError(t, err)
	}
	require.Less(t, highMem.KeyCount(), int(PreSignReservationRetention)*2+16)
	oldRes, err := highMem.Get(v2ResKey(id, 1000, 0, MsgKindCommitVote))
	require.NoError(t, err)
	require.Empty(t, oldRes, "entries older than PreSignReservationRetention must be pruned")
	recentRes, err := highMem.Get(v2ResKey(id, 1300, 0, MsgKindCommitVote))
	require.NoError(t, err)
	require.NotEmpty(t, recentRes)

	// Nonzero-round pending-height legacy v1 journal migration must preserve MaxRound watermark
	// so RecoverPendingHeight refuses fresh signatures at <= MaxRound while allowing retransmissions
	// and strictly higher rounds.
	pendMem := NewMemPreSignStore()
	pendResSig := bytes.Repeat([]byte{0x77}, xmss.SigSize)
	pendNext := uint32(treeSigner.LastSignedIndex() + 20)
	pendLegacy := signingJournal{
		Version:    1,
		MaxHeight:  500,
		Sequence:   1,
		Generation: 1,
		CertID:     certID,
		PublicKey:  treeSigner.PublicKeyBytes(),
		NextLeaf:   pendNext,
		Reservations: []reservation{
			{
				Height:     499,
				Round:      9, // older height must not raise height-500 MaxRound
				Kind:       MsgKindCommitVote,
				DocHash:    [32]byte{0x44},
				CertID:     certID,
				Domain:     domain,
				Generation: 1,
				Sequence:   1,
				Timestamp:  900,
				Leaf:       pendNext - 2,
				Signature:  pendResSig,
			},
			{
				Height:     500,
				Round:      3,
				Kind:       MsgKindProposalVote,
				DocHash:    [32]byte{0x61},
				CertID:     certID,
				Domain:     domain,
				Generation: 1,
				Sequence:   1,
				Timestamp:  1000,
				Leaf:       pendNext - 1,
				Signature:  pendResSig,
			},
		},
	}
	rawPend, err := json.Marshal(pendLegacy)
	require.NoError(t, err)
	require.NoError(t, pendMem.Put(id[:], rawPend))

	pendGuard := NewPreSignGuard(pendMem, id)
	jsPend, err := pendGuard.State(id)
	require.NoError(t, err)
	require.Equal(t, uint64(500), jsPend.MaxHeight)
	require.Equal(t, uint32(3), jsPend.MaxRound)

	recOK, err := pendGuard.RecoverPendingHeight(id, 499)
	require.NoError(t, err)
	require.True(t, recOK)
	// Rounds <= MaxRound (3) with no exact reservation must fail closed with ErrWatermark.
	_, _, _, err = pendGuard.PreSignReserveAndSign(treeSigner, certID, 1, 1, 500, 2, MsgKindCommitVote, 1002, [32]byte{0x62}, domain)
	require.ErrorIs(t, err, ErrWatermark)
	_, _, _, err = pendGuard.PreSignReserveAndSign(treeSigner, certID, 1, 1, 500, 3, MsgKindCommitVote, 1003, [32]byte{0x63}, domain)
	require.ErrorIs(t, err, ErrWatermark)
	// Exact reservation at (500, 3, MsgKindProposalVote) still retransmits cleanly.
	gotPendSig, _, pendRe, err := pendGuard.PreSignReserveAndSign(treeSigner, certID, 1, 1, 500, 3, MsgKindProposalVote, 1000, [32]byte{0x61}, domain)
	require.NoError(t, err)
	require.True(t, pendRe)
	require.Equal(t, pendResSig, gotPendSig)
	// Round 4 > MaxRound succeeds and advances migrated v2MaxRound to 4.
	_, pendLeaf, pendRe, err := pendGuard.PreSignReserveAndSign(treeSigner, certID, 1, 1, 500, 4, MsgKindProposalVote, 1004, [32]byte{0x64}, domain)
	require.NoError(t, err)
	require.False(t, pendRe)
	require.Equal(t, pendNext, pendLeaf)
	jsAfterPend, err := pendGuard.State(id)
	require.NoError(t, err)
	require.Equal(t, uint32(4), jsAfterPend.MaxRound)

	// Non-batch PreSignKV migration must not write v2Meta if copying legacy reservations fails.
	nbInner := NewMemPreSignStore()
	nbRawLegacy, err := json.Marshal(legacy)
	require.NoError(t, err)
	require.NoError(t, nbInner.Put(id[:], nbRawLegacy))
	failOnSecondPut := 0
	nbInner.FailPut = func(_, _ []byte) error {
		failOnSecondPut++
		if failOnSecondPut == 2 {
			return errors.New("injected mid-migration io failure")
		}
		return nil
	}
	nbStore := &nonBatchPreSignWrapper{inner: nbInner}
	nbGuard := NewPreSignGuard(nbStore, id)
	_, err = nbGuard.IsSynchronized(id, 400)
	require.NoError(t, err)
	_, _, _, err = nbGuard.PreSignReserveAndSign(treeSigner, certID, 1, 1, 401, 0, MsgKindProposalVote, 1002, [32]byte{0x57}, domain)
	require.Error(t, err)
	v2mAfterFail, err := nbInner.Get(v2MetaKey(id))
	require.NoError(t, err)
	require.Empty(t, v2mAfterFail, "v2Meta must remain unwritten after failed legacy migration")

	// Restart without fault: legacy anti-equivocation reservation at height 400 remains enforced!
	nbInner.FailPut = nil
	nbRestart := NewPreSignGuard(nbStore, id)
	_, err = nbRestart.IsSynchronized(id, 400)
	require.NoError(t, err)
	_, _, _, err = nbRestart.PreSignReserveAndSign(treeSigner, certID, 1, 1, 400, 0, MsgKindProposalVote, 1000, [32]byte{0x99}, domain)
	require.ErrorIs(t, err, ErrReservation)
	gotNBSig, _, nbRe, err := nbRestart.PreSignReserveAndSign(treeSigner, certID, 1, 1, 400, 0, MsgKindProposalVote, 1000, [32]byte{0x55}, domain)
	require.NoError(t, err)
	require.True(t, nbRe)
	require.Equal(t, legacyResSig, gotNBSig)
}

type nonBatchPreSignWrapper struct {
	inner *MemPreSignStore
}

func (w *nonBatchPreSignWrapper) Get(k []byte) ([]byte, error) { return w.inner.Get(k) }
func (w *nonBatchPreSignWrapper) Put(k, v []byte) error        { return w.inner.Put(k, v) }

func TestPreSignGuardUnfinishedHeightRecovery(t *testing.T) {
	domain := [32]byte{0x12}
	id := [20]byte{0x23}
	certID := [32]byte{0x34}
	doc := [32]byte{0x45}
	treeSigner := tree(t)

	store := NewMemPreSignStore()
	g := NewPreSignGuard(store, id)
	_, err := g.IsSynchronized(id, 19)
	require.NoError(t, err)

	// Validator signs proposal vote at height 20, round 0, then crashes before height 20 commits.
	propSig, propLeaf, re, err := g.PreSignReserveAndSign(treeSigner, certID, 1, 1, 20, 0, MsgKindProposalVote, 100, doc, domain)
	require.NoError(t, err)
	require.False(t, re)

	restarted := NewPreSignGuard(store, id)
	syncOK, err := restarted.IsSynchronized(id, 19)
	require.NoError(t, err)
	require.False(t, syncOK)

	// Chain rolled back more than 1 block below watermark must keep failing closed.
	ok, err := restarted.RecoverPendingHeight(id, 18)
	require.ErrorIs(t, err, ErrWatermark)
	require.False(t, ok)

	// Chain stopped immediately below unfinished height 20 recovers cleanly.
	ok, err = restarted.RecoverPendingHeight(id, 19)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, restarted.ReadyToSign())

	// Exact idempotent retransmission at (20, 0) succeeds.
	againSig, againLeaf, re, err := restarted.PreSignReserveAndSign(treeSigner, certID, 1, 1, 20, 0, MsgKindProposalVote, 100, doc, domain)
	require.NoError(t, err)
	require.True(t, re)
	require.Equal(t, propLeaf, againLeaf)
	require.Equal(t, propSig, againSig)

	// Conflicting document at (20, 0) fails closed.
	_, _, _, err = restarted.PreSignReserveAndSign(treeSigner, certID, 1, 1, 20, 0, MsgKindProposalVote, 100, [32]byte{0x99}, domain)
	require.ErrorIs(t, err, ErrReservation)

	// Brand-new message kind at round <= MaxRound (0) fails closed so recovered nodes advance round cleanly.
	_, _, _, err = restarted.PreSignReserveAndSign(treeSigner, certID, 1, 1, 20, 0, MsgKindCommitVote, 100, doc, domain)
	require.ErrorIs(t, err, ErrWatermark)

	// Advancing past unfinished height without committing height 20 fails closed.
	_, _, _, err = restarted.PreSignReserveAndSign(treeSigner, certID, 1, 1, 21, 0, MsgKindProposalVote, 200, doc, domain)
	require.ErrorIs(t, err, ErrWatermark)

	// Strictly higher round (round 1 > 0) at height 20 succeeds and reaches quorum without leaf reuse.
	_, r1Leaf, re, err := restarted.PreSignReserveAndSign(treeSigner, certID, 1, 1, 20, 1, MsgKindCommitVote, 110, doc, domain)
	require.NoError(t, err)
	require.False(t, re)
	require.Greater(t, r1Leaf, propLeaf)

	// Once block 20 commits on chain, IsSynchronized promotes to height 21+.
	syncOK, err = restarted.IsSynchronized(id, 20)
	require.NoError(t, err)
	require.True(t, syncOK)
	_, h21Leaf, _, err := restarted.PreSignReserveAndSign(treeSigner, certID, 1, 1, 21, 0, MsgKindCommitVote, 200, doc, domain)
	require.NoError(t, err)
	require.Greater(t, h21Leaf, r1Leaf)
}

func TestPreSignGuardXMSSPubKeyCursorPreservedAcrossSubtreeSeq(t *testing.T) {
	domain := [32]byte{0x13}
	id := [20]byte{0x24}
	cert1 := [32]byte{0x35}
	cert2 := [32]byte{0x36}
	cert3 := [32]byte{0x37}
	doc := [32]byte{0x46}

	seed1 := bytes.Repeat([]byte{0x51}, 3*xmss.N)
	signer1, err := xmss.GenerateTreeParallel(seed1[:xmss.N], seed1[xmss.N:2*xmss.N], seed1[2*xmss.N:], 16, 0)
	require.NoError(t, err)
	defer signer1.Close()

	store := NewMemPreSignStore()
	g := NewPreSignGuard(store, id)
	_, err = g.IsSynchronized(id, 10)
	require.NoError(t, err)

	for r := uint32(0); r < 3; r++ {
		_, idx, _, err := g.PreSignReserveAndSign(signer1, cert1, 1, 1, 10, r, MsgKindProposalVote, uint64(r+1), doc, domain)
		require.NoError(t, err)
		require.Equal(t, r, idx)
	}

	// Simulate fresh process reload from identical XMSS seed (LastSignedIndex == -1)
	// with bumped SubtreeSeq=2 & Generation=2 reusing the same XMSSPubKey.
	reloadedSameSeed, err := xmss.GenerateTreeParallel(seed1[:xmss.N], seed1[xmss.N:2*xmss.N], seed1[2*xmss.N:], 16, 0)
	require.NoError(t, err)
	defer reloadedSameSeed.Close()

	restarted := NewPreSignGuard(store, id)
	_, err = restarted.IsSynchronized(id, 11)
	require.NoError(t, err)
	_, idxAfterBump, _, err := restarted.PreSignReserveAndSign(reloadedSameSeed, cert2, 2, 2, 11, 0, MsgKindProposalVote, 20, doc, domain)
	require.NoError(t, err)
	require.Equal(t, uint32(3), idxAfterBump, "NextLeaf must remain keyed by XMSSPubKey and never reset to 0 on seq/gen bump")

	// A genuinely distinct XMSS public key starts cleanly at leaf 0 (use a distinct guard store with shared fixture tree).
	store2 := NewMemPreSignStore()
	g2 := NewPreSignGuard(store2, id)
	_, err = g2.IsSynchronized(id, 10)
	require.NoError(t, err)
	_, _, _, err = g2.PreSignReserveAndSign(reloadedSameSeed, cert1, 1, 1, 10, 0, MsgKindProposalVote, 1, doc, domain)
	require.NoError(t, err)
	sharedOtherTree := tree(t)
	if bytes.Equal(sharedOtherTree.PublicKeyBytes(), reloadedSameSeed.PublicKeyBytes()) {
		t.Fatal("fixture key must differ from test seed1")
	}
	_, newTreeLeaf, _, err := g2.PreSignReserveAndSign(sharedOtherTree, cert3, 2, 2, 11, 0, MsgKindProposalVote, 30, doc, domain)
	require.NoError(t, err)
	require.Equal(t, uint32(sharedOtherTree.LastSignedIndex()), newTreeLeaf)
}

func TestCommitteePartialReadinessAndQuorumPreserved(t *testing.T) {
	f := newCommittee(t)
	doc := [32]byte{0x66}
	for i := range f.c.Members {
		rk, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{byte(i + 0x91)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
		require.NoError(t, err)
		g := *f.c.Members[i].Guard
		g.RootPubKey = rk.PublicKey().Bytes()
		f.c.Members[i].Guard = &g
	}

	// Seat 23 is unguarded (never enrolled in Stage A), seats 0..22 are ready (23/24 >= 17).
	f.c.Members[23].Guard = nil
	f.c.Members[23].SubtreeCerts = nil
	require.NoError(t, f.c.Validate())

	raw, err := f.c.MarshalBinary()
	require.NoError(t, err)
	var decoded CommitteeSnapshot
	require.NoError(t, decoded.UnmarshalBinary(raw))
	require.Nil(t, decoded.Members[23].Guard)
	require.True(t, decoded.Members[0].HasValidConsensusKey())
	require.False(t, decoded.Members[23].HasValidConsensusKey())

	// Seat 22 registered Root guard only without ConsensusSubRootPK (22/24 ready >= 17).
	f.c.Members[22].Guard.SubRootAlgID = 0
	f.c.Members[22].Guard.ConsensusSubRootPK = nil
	f.c.Members[22].SubtreeCerts = nil
	require.NoError(t, f.c.Validate())

	root, err := NextEpochCommitteeRoot(f.c.Members)
	require.NoError(t, err)

	// 17 ready members form a valid Stage C quorum & EpochFinalityCheckpoint.
	votes := make([]Vote, 17)
	for i := 0; i < 17; i++ {
		votes[i] = f.vote(t, i, 10, 1, MsgKindCommitVote, doc)
	}
	require.NoError(t, VerifyQuorumStageC(f.domain, f.c, 10, 1, MsgKindCommitVote, doc, votes, 4))

	// Any vote from an unready seat must be rejected without crashing.
	unreadyVote := Vote{
		Height:       10,
		Round:        1,
		Kind:         MsgKindCommitVote,
		DocumentHash: doc,
		Endorsement:  votes[0].Endorsement,
	}
	unreadyVote.Endorsement.CandidateID = f.c.Members[23].CandidateID
	require.ErrorIs(t, VerifyVoteStageC(f.domain, f.c, 10, 1, MsgKindCommitVote, unreadyVote.Endorsement.TimestampNano, doc, unreadyVote.Endorsement), ErrInvalid)

	cp := &EpochFinalityCheckpoint{
		EpochNum:               1,
		TerminalHeight:         100,
		TerminalBlockHash:      doc,
		EpochStateCommitment:   [32]byte{0x77},
		NextEpochCommitteeRoot: root,
	}
	for i := 0; i < 17; i++ {
		sig, err := SignEpochFinal(f.domain, cp, f.c.Members[i].CandidateID, 1, f.keys[i])
		require.NoError(t, err)
		cp.Signers = append(cp.Signers, sig)
	}
	sort.Slice(cp.Signers, func(i, j int) bool {
		return bytes.Compare(cp.Signers[i].CandidateID[:], cp.Signers[j].CandidateID[:]) < 0
	})
	require.NoError(t, VerifyEpochFinalityCheckpoint(f.domain, f.c, cp))

	// Dropping below 17 ready members must fail Validate() and NextEpochCommitteeRoot().
	for i := 16; i <= 21; i++ {
		f.c.Members[i].Guard = nil
		f.c.Members[i].SubtreeCerts = nil
	}
	require.ErrorIs(t, f.c.Validate(), ErrInvalid)
	_, err = NextEpochCommitteeRoot(f.c.Members)
	require.ErrorIs(t, err, ErrInvalid)
}

func TestCertAndVoteVerificationCaching(t *testing.T) {
	// Use a dedicated domain so cached entries from earlier tests do not interfere.
	f := newCommittee(t)
	f.domain = [32]byte{0xA5, 0x5A}
	for i := range f.c.Members {
		c := SubtreeCert{
			Version:      1,
			SignerRole:   SignerRoleSubroot,
			SubtreeAlgID: uint32(pqcrypto.AlgXMSS16_192),
			CandidateID:  f.c.Members[i].CandidateID,
			Generation:   1,
			SubtreeSeq:   1,
			StartEpoch:   1,
			EndEpoch:     8,
		}
		copy(c.XMSSPubKey[:], f.tree.PublicKeyBytes())
		cert, err := IssueSubtreeCert(f.domain, c, f.keys[i])
		require.NoError(t, err)
		f.c.Members[i].SubtreeCerts = []*SubtreeCert{cert}
	}

	certBefore := certSLHVerifyCount.Load()
	require.NoError(t, f.c.PreVerify(f.domain))
	certAfterPreVerify := certSLHVerifyCount.Load()
	require.Equal(t, uint64(24), certAfterPreVerify-certBefore)

	doc := [32]byte{0x88}
	votes := make([]Vote, 17)
	for i := range votes {
		votes[i] = f.vote(t, i, 15, 2, MsgKindCommitVote, doc)
	}
	xmssBefore := voteXMSSVerifyCount.Load()
	require.NoError(t, VerifyQuorumStageC(f.domain, f.c, 15, 2, MsgKindCommitVote, doc, votes, 4))
	// All 24 certs were cached by PreVerify: zero extra SLH-DSA verifies.
	require.Equal(t, certAfterPreVerify, certSLHVerifyCount.Load())
	xmssAfterFirst := voteXMSSVerifyCount.Load()
	require.Equal(t, uint64(17), xmssAfterFirst-xmssBefore)

	// Re-verifying the same quorum (e.g. proposal PoL + footer check) hits vote dedup cache.
	require.NoError(t, VerifyQuorumStageC(f.domain, f.c, 15, 2, MsgKindCommitVote, doc, votes, 4))
	require.Equal(t, certAfterPreVerify, certSLHVerifyCount.Load())
	require.Equal(t, xmssAfterFirst, voteXMSSVerifyCount.Load())

	// Any single-bit mutation in XMSSSignature must miss cache and fail cleanly.
	tampered := append([]Vote(nil), votes...)
	tampered[0].Endorsement.XMSSSignature[12] ^= 0x01
	require.ErrorIs(t, VerifyQuorumStageC(f.domain, f.c, 15, 2, MsgKindCommitVote, doc, tampered, 4), ErrInvalid)
}

func TestQConRejectNilLockVotes(t *testing.T) {
	f := newCommittee(t)
	doc := [32]byte{0x77}

	// Normalization & transcript MUST reject empty/nil document hashes for LOCK votes.
	_, err := NormalizeVoteDocumentHash(MsgKindLockVote, nil)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = NormalizeVoteDocumentHash(MsgKindLockVote, NilDocumentHash[:])
	require.ErrorIs(t, err, ErrInvalid)
	_, err = VoteMsgTranscript(f.domain, f.c.Members[0].SubtreeCerts[0].CertID(), 10, 1, MsgKindLockVote, 100, NilDocumentHash)
	require.ErrorIs(t, err, ErrInvalid)

	// Forging an EndorsementV2 signed over NilDocumentHash and submitting as MsgKindLockVote fails in VerifyVoteStageC, VerifyQuorumStageC, and ConsensusEngine.AddVote.
	forgedVotes := make([]Vote, 17)
	for i := range forgedVotes {
		forgedVotes[i] = f.vote(t, i, 10, 1, MsgKindProposalVote, NilDocumentHash)
		forgedVotes[i].Kind = MsgKindLockVote
	}
	require.ErrorIs(t, VerifyVoteStageC(f.domain, f.c, 10, 1, MsgKindLockVote, forgedVotes[0].Endorsement.TimestampNano, NilDocumentHash, forgedVotes[0].Endorsement), ErrInvalid)
	require.ErrorIs(t, VerifyQuorumStageC(f.domain, f.c, 10, 1, MsgKindLockVote, NilDocumentHash, forgedVotes, 4), ErrInvalid)

	engine, err := NewConsensusEngine(f.domain, f.c, 10, 4)
	require.NoError(t, err)
	propHash, err := RoundProposalDocHash(doc, PolModeNone, [32]byte{})
	require.NoError(t, err)
	propVote := f.vote(t, 0, 10, 0, MsgKindRoundProposal, propHash)
	require.NoError(t, engine.AcceptProposal(Proposal{Height: 10, Round: 0, BlockHash: doc, Endorsement: propVote.Endorsement}))

	_, err = engine.AddVote(Vote{Height: 10, Round: 0, Kind: MsgKindLockVote, DocumentHash: NilDocumentHash, Endorsement: forgedVotes[0].Endorsement})
	require.ErrorIs(t, err, ErrInvalid)
}

func TestQConFailFastInlineCertVerificationOrder(t *testing.T) {
	// Unique domain so globalVerifiedCertCache does not hide SLH-DSA verification calls.
	f := newCommittee(t)
	f.domain = [32]byte{0xD3, 0x02}
	inlineCerts := make([]*SubtreeCert, 24)
	for i := range f.c.Members {
		c := SubtreeCert{
			Version:      1,
			SignerRole:   SignerRoleSubroot,
			SubtreeAlgID: uint32(pqcrypto.AlgXMSS16_192),
			CandidateID:  f.c.Members[i].CandidateID,
			Generation:   1,
			SubtreeSeq:   2,
			StartEpoch:   1,
			EndEpoch:     8,
		}
		copy(c.XMSSPubKey[:], f.tree.PublicKeyBytes())
		cert, err := IssueSubtreeCert(f.domain, c, f.keys[i])
		require.NoError(t, err)
		inlineCerts[i] = cert
	}

	blkHash := [32]byte{0x91}
	propHash, err := RoundProposalDocHash(blkHash, PolModeNone, [32]byte{})
	require.NoError(t, err)
	msg, err := VoteMsgTranscript(f.domain, inlineCerts[0].CertID(), 10, 0, MsgKindRoundProposal, 0, propHash)
	require.NoError(t, err)
	leaf, sig, err := f.tree.SignNext(msg)
	require.NoError(t, err)
	en := EndorsementV2{
		CandidateID: f.c.Members[0].CandidateID,
		HeaderSigV2: HeaderSigV2{
			CertID:        inlineCerts[0].CertID(),
			SubtreeSeq:    2,
			LeafIndex:     leaf,
			TimestampNano: 0,
		},
	}
	copy(en.XMSSSignature[:], sig)

	// 1) Forged outer ROUND_PROPOSAL XMSS signature carrying 24 uncached inline certs MUST do <= 1 SLH-DSA verification!
	forgedEn := en
	forgedEn.XMSSSignature[10] ^= 0xff
	beforeForged := certSLHVerifyCount.Load()
	err = VerifyProposalStageC(f.domain, f.c, Proposal{
		Height:      10,
		Round:       0,
		BlockHash:   blkHash,
		PolMode:     PolModeNone,
		InlineCerts: inlineCerts,
		Endorsement: forgedEn,
	}, 4)
	require.ErrorIs(t, err, ErrInvalid)
	afterForged := certSLHVerifyCount.Load()
	require.LessOrEqual(t, afterForged-beforeForged, uint64(1), "forged proposal must reject before verifying non-proposer inline certs")

	// 2) Valid proposer cert+XMSS signature with an invalid inline cert at index 1 MUST stop immediately without verifying #2..23!
	f2 := newCommittee(t)
	f2.domain = [32]byte{0xD3, 0x03}
	inline2 := make([]*SubtreeCert, 24)
	for i := range f2.c.Members {
		c := SubtreeCert{
			Version:      1,
			SignerRole:   SignerRoleSubroot,
			SubtreeAlgID: uint32(pqcrypto.AlgXMSS16_192),
			CandidateID:  f2.c.Members[i].CandidateID,
			Generation:   1,
			SubtreeSeq:   2,
			StartEpoch:   1,
			EndEpoch:     8,
		}
		copy(c.XMSSPubKey[:], f2.tree.PublicKeyBytes())
		cert, err := IssueSubtreeCert(f2.domain, c, f2.keys[i])
		require.NoError(t, err)
		inline2[i] = cert
	}
	// Corrupt cert #1's SLH-DSA signature (keep CertID recalculated by changing signature byte directly, header untouched).
	badCert1 := *inline2[1]
	badCert1.SLHSignature[5] ^= 0x01
	inline2[1] = &badCert1

	msg2, err := VoteMsgTranscript(f2.domain, inline2[0].CertID(), 10, 0, MsgKindRoundProposal, 0, propHash)
	require.NoError(t, err)
	leaf2, sig2, err := f2.tree.SignNext(msg2)
	require.NoError(t, err)
	validEn2 := EndorsementV2{
		CandidateID: f2.c.Members[0].CandidateID,
		HeaderSigV2: HeaderSigV2{
			CertID:        inline2[0].CertID(),
			SubtreeSeq:    2,
			LeafIndex:     leaf2,
			TimestampNano: 0,
		},
	}
	copy(validEn2.XMSSSignature[:], sig2)

	beforeFailFast := certSLHVerifyCount.Load()
	err = VerifyProposalStageC(f2.domain, f2.c, Proposal{
		Height:      10,
		Round:       0,
		BlockHash:   blkHash,
		PolMode:     PolModeNone,
		InlineCerts: inline2,
		Endorsement: validEn2,
	}, 4)
	require.ErrorIs(t, err, ErrInvalid)
	afterFailFast := certSLHVerifyCount.Load()
	require.Equal(t, uint64(2), afterFailFast-beforeFailFast, "must verify proposer (#0) and fail-fast on first bad inline cert (#1) without verifying #2..23")
}

func TestPreSignGuardGenerationAndSequenceJumpCap(t *testing.T) {
	domain := [32]byte{0xD2, 0x01}
	id := [20]byte{0x44}
	cert1 := [32]byte{0x45}
	cert2 := [32]byte{0x46}
	cert3 := [32]byte{0x47}
	doc := [32]byte{0x48}
	tr := tree(t)

	store := NewMemPreSignStore()
	g := NewPreSignGuard(store, id)
	ok, err := g.IsSynchronized(id, 10)
	require.NoError(t, err)
	require.True(t, ok)

	_, _, _, err = g.PreSignReserveAndSign(tr, cert1, 1, 5, 11, 0, MsgKindProposalVote, 100, doc, domain)
	require.NoError(t, err)

	// Extreme sequence jump within same generation (MaxUint64 or +65537) MUST fail.
	_, _, _, err = g.PreSignReserveAndSign(tr, cert2, 1, math.MaxUint64, 12, 0, MsgKindProposalVote, 200, doc, domain)
	require.ErrorIs(t, err, ErrSequence)
	_, _, _, err = g.PreSignReserveAndSign(tr, cert2, 1, 5+MaxSubtreeSeqJump+1, 12, 0, MsgKindProposalVote, 200, doc, domain)
	require.ErrorIs(t, err, ErrSequence)

	// Exact MaxSubtreeSeqJump boundary succeeds.
	_, _, _, err = g.PreSignReserveAndSign(tr, cert2, 1, 5+MaxSubtreeSeqJump, 12, 0, MsgKindProposalVote, 200, doc, domain)
	require.NoError(t, err)

	// Bumping generation resets sequence space cleanly back to 1.
	_, _, _, err = g.PreSignReserveAndSign(tr, cert3, 2, 1, 13, 0, MsgKindProposalVote, 300, doc, domain)
	require.NoError(t, err)

	// NextSafeSubtreeSeqForGeneration scopes baselines to generation.
	seqGen2, err := g.NextSafeSubtreeSeqForGeneration(id, 2, 1, 999999, 0, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(2), seqGen2)

	// Even in new generation, initial seq > MaxSubtreeSeqJump fails.
	_, err = g.NextSafeSubtreeSeqForGeneration(id, 3, 2, 1, 0, MaxSubtreeSeqJump+1)
	require.ErrorIs(t, err, ErrSequence)
}
