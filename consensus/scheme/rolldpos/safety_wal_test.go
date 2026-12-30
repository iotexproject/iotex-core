// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestConsensusSafetyWAL_PersistenceRecoveryAndCompaction(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	basePath := filepath.Join(t.TempDir(), "consensus.db")

	// Seed a legacy BoltDB with safety records to verify one-time migration.
	legacyCfg := db.DefaultConfig
	legacyCfg.DbPath = basePath
	legacy := db.NewBoltDB(legacyCfg)
	r.NoError(legacy.Start(ctx))
	abstainVal := serializeRuntimeAbstain(time.Unix(1_900_000_000, 0))
	r.NoError(legacy.Put(_eManagerNS, _runtimeAbstainKey, abstainVal))
	lockVal, err := (&lockState{height: 10, round: 0, status: _unlocked}).serialize()
	r.NoError(err)
	r.NoError(legacy.Put(_eManagerNS, _lockStateKey, lockVal))
	r.NoError(legacy.Stop(ctx))

	w := newConsensusSafetyWAL(legacyCfg)
	r.NoError(w.Start(ctx))

	// Legacy BoltDB is archived after migration.
	_, err = os.Stat(basePath)
	r.True(os.IsNotExist(err))
	_, err = os.Stat(basePath + ".migrated.bak")
	r.NoError(err)

	gotAbstain, err := w.Get(_eManagerNS, _runtimeAbstainKey)
	r.NoError(err)
	r.Equal(abstainVal, gotAbstain)
	gotLock, err := w.Get(_eManagerNS, _lockStateKey)
	r.NoError(err)
	r.Equal(lockVal, gotLock)

	// _statusKey stays in-memory only (not persisted to WAL).
	r.NoError(w.Put(_eManagerNS, _statusKey, []byte("big-block-blob")))
	votesV1, err := serializeSignedVotes(map[ConsensusVoteTopic]*signedVote{
		PROPOSAL: {height: 11, round: 0, blkHash: []byte("blk11")},
	})
	r.NoError(err)
	r.NoError(w.Put(_eManagerNS, _signedVotesKey, votesV1))
	r.NoError(w.Stop(ctx))

	// Simulate a torn final record with a bogus giant valLen appended at EOF.
	f, err := os.OpenFile(basePath+".wal", os.O_WRONLY|os.O_APPEND, 0600)
	r.NoError(err)
	var corruptHdr [_walHeaderSize]byte
	binary.BigEndian.PutUint16(corruptHdr[0:2], _walMagic)
	corruptHdr[2] = _walOpPut
	corruptHdr[3] = 3
	binary.BigEndian.PutUint16(corruptHdr[4:6], 5)
	binary.BigEndian.PutUint32(corruptHdr[6:10], 0x7fffffff)
	_, err = f.Write(append(corruptHdr[:], 0xde, 0xad))
	r.NoError(err)
	r.NoError(f.Close())

	// Reopen: safety records survive, torn EOF tail is truncated, _statusKey is absent.
	w2 := newConsensusSafetyWAL(legacyCfg)
	r.NoError(w2.Start(ctx))
	v, err := w2.Get(_eManagerNS, _signedVotesKey)
	r.NoError(err)
	r.Equal(votesV1, v)
	_, err = w2.Get(_eManagerNS, _statusKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))

	// Delete a key that originated in legacy BoltDB, compact the WAL, and verify
	// it stays deleted across restart.
	r.NoError(w2.Delete(_eManagerNS, _lockStateKey))
	for i := 0; i < _walCompactInterval+10; i++ {
		r.NoError(w2.Put(_eManagerNS, _signedVotesKey, votesV1))
	}
	info, err := os.Stat(basePath + ".wal")
	r.NoError(err)
	r.Less(info.Size(), int64(4096), "compacted WAL must stay tiny on disk")
	r.NoError(w2.Stop(ctx))

	w3 := newConsensusSafetyWAL(legacyCfg)
	r.NoError(w3.Start(ctx))
	_, err = w3.Get(_eManagerNS, _lockStateKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	v, err = w3.Get(_eManagerNS, _signedVotesKey)
	r.NoError(err)
	r.Equal(votesV1, v)
	v, err = w3.Get(_eManagerNS, _runtimeAbstainKey)
	r.NoError(err)
	r.Equal(abstainVal, v)

	// Atomic WriteBatch persists all non-status entries in a single batch frame.
	b := batch.NewBatch()
	b.Put(_eManagerNS, _statusKey, []byte("ephemeral-status"), "")
	b.Put(_eManagerNS, _lockStateKey, lockVal, "")
	b.Delete(_eManagerNS, _runtimeAbstainKey, "")
	r.NoError(w3.WriteBatch(b))
	r.NoError(w3.Stop(ctx))

	w4 := newConsensusSafetyWAL(legacyCfg)
	r.NoError(w4.Start(ctx))
	v, err = w4.Get(_eManagerNS, _lockStateKey)
	r.NoError(err)
	r.Equal(lockVal, v)
	_, err = w4.Get(_eManagerNS, _runtimeAbstainKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	_, err = w4.Get(_eManagerNS, _statusKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	r.NoError(w4.Stop(ctx))
}

func TestConsensusSafetyWAL_RoundLockSurvivesRestartAndMigration(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
	round4 := round0.Add(4 * time.Duration(rlRound1TS-rlRound0TS) * time.Second)
	producer := identityset.PrivateKey(25)

	// 1. Native WAL mode: lock on A in round 0, restart in round 4 (past round+2),
	//    verify the lock and locked block survive and B without proof is refused.
	walDBPath := filepath.Join(t.TempDir(), "consensus.db")
	n := newRLNodeWithDB(t, producer, delegates, keys, 1, walDBPath, WithFastConsensusWAL(true))
	prevHash := n.chain.TipHash()
	hashA, propA := mintProposal(t, n.cm, prevHash, keys[3], round0)
	_, propB := mintProposal(t, n.cm, prevHash, keys[3], round4)

	n.setClock(round0)
	n.prepare(51, 0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
	r.NoError(err)
	for _, idx := range []int{0, 2, 3} {
		n.feedVote(keys, idx, hashA[:], PROPOSAL, round0)
	}
	r.True(n.ctx.round.IsLocked())
	r.NoError(n.ctx.Stop(context.Background()))

	restarted := newRLNodeWithDB(t, producer, delegates, keys, 1, walDBPath, WithFastConsensusWAL(true))
	restarted.setClock(round4)
	restarted.prepare(51, 4)
	r.True(restarted.ctx.round.IsLocked(), "round lock must survive WAL restart")
	r.Equal(hashA[:], restarted.ctx.round.HashOfBlockInLock())
	r.Equal(uint32(0), restarted.ctx.round.LockRound())
	r.NotNil(restarted.ctx.round.Block(hashA[:]))
	r.NotEmpty(restarted.ctx.round.ProofOfLock())
	_, err = restarted.ctx.NewProposalEndorsement(restarted.deliverProposal(propB))
	r.Error(err, "restarted WAL node must still refuse conflicting block B in round 4")
	r.NoError(restarted.ctx.Stop(context.Background()))

	// 2. BoltDB -> WAL migration while locked preserves the locked block from _statusKey.
	migDBPath := filepath.Join(t.TempDir(), "consensus-mig.db")
	boltNode := newRLNodeWithDB(t, producer, delegates, keys, 1, migDBPath, WithFastConsensusWAL(false))
	prevHash2 := boltNode.chain.TipHash()
	hashA2, propA2 := mintProposal(t, boltNode.cm, prevHash2, keys[3], round0)
	_, propB2 := mintProposal(t, boltNode.cm, prevHash2, keys[0], round1)

	boltNode.setClock(round0)
	boltNode.prepare(51, 0)
	_, err = boltNode.ctx.NewProposalEndorsement(boltNode.deliverProposal(propA2))
	r.NoError(err)
	for _, idx := range []int{0, 2, 3} {
		boltNode.feedVote(keys, idx, hashA2[:], PROPOSAL, round0)
	}
	r.True(boltNode.ctx.round.IsLocked())
	r.NoError(boltNode.ctx.Stop(context.Background()))

	walMigrated := newRLNodeWithDB(t, producer, delegates, keys, 1, migDBPath, WithFastConsensusWAL(true))
	walMigrated.setClock(round1)
	walMigrated.prepare(51, 1)
	r.True(walMigrated.ctx.round.IsLocked(), "lock from legacy BoltDB must survive migration to WAL")
	r.Equal(hashA2[:], walMigrated.ctx.round.HashOfBlockInLock())
	r.NotNil(walMigrated.ctx.round.Block(hashA2[:]))
	_, err = walMigrated.ctx.NewProposalEndorsement(walMigrated.deliverProposal(propB2))
	r.Error(err)
	r.NoError(walMigrated.ctx.Stop(context.Background()))
}

func TestConsensusSafetyWAL_ShortWriteTruncatesRollback(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "consensus.db")

	w := newConsensusSafetyWAL(cfg)
	r.NoError(w.Start(ctx))

	writeHeight := func(h uint64) error {
		buf, err := serializeSignedVotes(map[ConsensusVoteTopic]*signedVote{
			PROPOSAL: {height: h, round: 0, blkHash: []byte{byte(h)}},
		})
		r.NoError(err)
		return w.Put(_eManagerNS, _signedVotesKey, buf)
	}

	r.NoError(writeHeight(53))

	// Inject a short write (simulating ENOSPC leaving partial bytes) for height 54.
	w.writeFn = func(f *os.File, p []byte) (int, error) {
		n, _ := f.Write(p[:_walHeaderSize+2])
		return n, io.ErrShortWrite
	}
	r.Error(writeHeight(54))

	// Space returns: heights 55..59 write cleanly after rollback and survive restart.
	w.writeFn = nil
	for h := uint64(55); h <= 59; h++ {
		r.NoError(writeHeight(h))
	}
	r.NoError(w.Stop(ctx))

	w2 := newConsensusSafetyWAL(cfg)
	r.NoError(w2.Start(ctx))
	em, err := newEndorsementManager(w2, block.NewDeserializer(0))
	r.NoError(err)
	r.True(em.signingStateKnown())
	r.NotNil(em.SignedVote(PROPOSAL))
	r.Equal(uint64(59), em.SignedVote(PROPOSAL).height)
	r.NoError(w2.Stop(ctx))
}

func TestConsensusSafetyWAL_MidFileCorruptionPreservesFileAndMarksUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(raw []byte, rec5Start int)
	}{
		{
			name: "payload-bit-flip",
			corrupt: func(raw []byte, rec5Start int) {
				raw[rec5Start+_walHeaderSize+1] ^= 0x01
			},
		},
		{
			name: "length-bit-flip",
			corrupt: func(raw []byte, rec5Start int) {
				binary.BigEndian.PutUint32(raw[rec5Start+6:rec5Start+10], 0x00ffffff)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := context.Background()
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(t.TempDir(), "consensus.db")

			w := newConsensusSafetyWAL(cfg)
			r.NoError(w.Start(ctx))
			var rec5Start int
			for h := uint64(1); h <= 20; h++ {
				if h == 5 {
					info, err := os.Stat(cfg.DbPath + ".wal")
					r.NoError(err)
					rec5Start = int(info.Size())
				}
				buf, err := serializeSignedVotes(map[ConsensusVoteTopic]*signedVote{
					PROPOSAL: {height: h, round: 0, blkHash: []byte{byte(h)}},
				})
				r.NoError(err)
				r.NoError(w.Put(_eManagerNS, _signedVotesKey, buf))
			}
			r.NoError(w.Stop(ctx))

			walPath := cfg.DbPath + ".wal"
			raw, err := os.ReadFile(walPath)
			r.NoError(err)
			origLen := len(raw)
			tc.corrupt(raw, rec5Start)
			r.NoError(os.WriteFile(walPath, raw, 0600))

			w2 := newConsensusSafetyWAL(cfg)
			r.NoError(w2.Start(ctx))
			em, err := newEndorsementManager(w2, block.NewDeserializer(0))
			r.NoError(err)
			r.False(em.signingStateKnown(), "mid-file corruption must make signing state unknown")
			r.True(em.RuntimeAbstainUnreadable(), "mid-file corruption must mark runtime abstention unreadable")
			r.True(em.lockUnreadable, "mid-file corruption must mark lock unreadable")

			// Corrupt file must be kept intact (not truncated).
			afterRaw, err := os.ReadFile(walPath)
			r.NoError(err)
			r.Len(afterRaw, origLen)

			// Writes fail closed on a corrupt WAL.
			r.ErrorIs(w2.Put(_eManagerNS, _signedVotesKey, []byte("x")), errWALCorrupt)
			r.NoError(w2.Stop(ctx))
		})
	}
}

func TestConsensusSafetyWAL_ExclusiveFileLock(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "consensus.db")

	w1 := newConsensusSafetyWAL(cfg)
	r.NoError(w1.Start(ctx))

	w2 := newConsensusSafetyWAL(cfg)
	r.Error(w2.Start(ctx), "second opener must fail while first holds exclusive WAL lock")

	r.NoError(w1.Stop(ctx))
	r.NoError(w2.Start(ctx), "second opener succeeds after first releases lock")
	r.NoError(w2.Stop(ctx))
}

func TestConsensusSafetyWAL_MigrationComparesRecordsNotMtime(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	basePath := filepath.Join(t.TempDir(), "consensus.db")
	cfg := db.DefaultConfig
	cfg.DbPath = basePath

	// Create WAL at height 10.
	w := newConsensusSafetyWAL(cfg)
	r.NoError(w.Start(ctx))
	votes10, err := serializeSignedVotes(map[ConsensusVoteTopic]*signedVote{
		PROPOSAL: {height: 10, round: 0, blkHash: []byte("blk10")},
	})
	r.NoError(err)
	r.NoError(w.Put(_eManagerNS, _signedVotesKey, votes10))
	r.NoError(w.Stop(ctx))

	// Create BoltDB at height 99, then backdate BoltDB's mtime earlier than WAL's mtime.
	bolt := db.NewBoltDB(cfg)
	r.NoError(bolt.Start(ctx))
	votes99, err := serializeSignedVotes(map[ConsensusVoteTopic]*signedVote{
		PROPOSAL: {height: 99, round: 2, blkHash: []byte("blk99")},
	})
	r.NoError(err)
	r.NoError(bolt.Put(_eManagerNS, _signedVotesKey, votes99))
	r.NoError(bolt.Stop(ctx))

	now := time.Now()
	r.NoError(os.Chtimes(basePath, now.Add(-2*time.Hour), now.Add(-2*time.Hour)))
	r.NoError(os.Chtimes(basePath+".wal", now.Add(time.Hour), now.Add(time.Hour)))

	// Reopen WAL: record comparison picks height 99 regardless of mtime.
	w2 := newConsensusSafetyWAL(cfg)
	r.NoError(w2.Start(ctx))
	em, err := newEndorsementManager(w2, block.NewDeserializer(0))
	r.NoError(err)
	r.True(em.signingStateKnown())
	r.NotNil(em.SignedVote(PROPOSAL))
	r.Equal(uint64(99), em.SignedVote(PROPOSAL).height)
	r.Equal(uint32(2), em.SignedVote(PROPOSAL).round)
	r.NoError(w2.Stop(ctx))
}

func TestConsensusSafetyWAL_SwitchBackToBoltDBPreservesRuntimeAbstainAndLock(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
	producer := identityset.PrivateKey(25)
	dbPath := filepath.Join(t.TempDir(), "consensus.db")

	// Start in WAL mode, lock on A, and persist a multi-height runtime abstention.
	walNode := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath, WithFastConsensusWAL(true))
	prevHash := walNode.chain.TipHash()
	hashA, propA := mintProposal(t, walNode.cm, prevHash, keys[3], round0)
	_, propB := mintProposal(t, walNode.cm, prevHash, keys[0], round1)

	walNode.setClock(round0)
	walNode.prepare(51, 0)
	_, err := walNode.ctx.NewProposalEndorsement(walNode.deliverProposal(propA))
	r.NoError(err)
	for _, idx := range []int{0, 2, 3} {
		walNode.feedVote(keys, idx, hashA[:], PROPOSAL, round0)
	}
	abstainUntil := round0.Add(10 * time.Minute)
	r.NoError(walNode.ctx.round.eManager.SetRuntimeAbstainUntil(abstainUntil))
	r.NoError(walNode.ctx.Stop(context.Background()))

	// Switch back to BoltDB (fastConsensusWAL=false): runtime abstention, signed votes,
	// and round lock + locked block must all survive.
	boltNode := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath, WithFastConsensusWAL(false))
	boltNode.setClock(round1)
	boltNode.prepare(51, 1)
	r.True(boltNode.ctx.round.eManager.signingStateKnown())
	r.True(boltNode.ctx.round.eManager.RuntimeAbstainUntil().Equal(abstainUntil),
		"switching back to BoltDB must preserve runtime abstention cutoff")
	r.True(boltNode.ctx.round.IsLocked(), "switching back to BoltDB must preserve round lock")
	r.Equal(hashA[:], boltNode.ctx.round.HashOfBlockInLock())
	r.NotNil(boltNode.ctx.round.Block(hashA[:]))
	_, err = boltNode.ctx.NewProposalEndorsement(boltNode.deliverProposal(propB))
	r.Error(err)
	r.NoError(boltNode.ctx.Stop(context.Background()))
}

func TestConsensusSafetyWAL_CompactionFailureDoesNotStopSigning(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	dir := t.TempDir()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(dir, "consensus.db")

	w := newConsensusSafetyWAL(cfg)
	r.NoError(w.Start(ctx))

	// Block compaction by creating a directory at "<walPath>.tmp".
	r.NoError(os.Mkdir(cfg.DbPath+".wal.tmp", 0700))

	// Push past _walCompactInterval and keep writing 100 more records:
	// none may fail despite compaction failing.
	w.recordsSince = _walCompactInterval - 1
	w.nextCompactAt = _walCompactInterval
	for i := 0; i < 105; i++ {
		r.NoError(w.Put(_eManagerNS, _signedVotesKey, []byte{byte(i)}))
	}
	r.Greater(w.nextCompactAt, w.recordsSince, "failed compaction must back off instead of retrying every Put")
	r.NoError(w.Stop(ctx))
}

func TestConsensusSafetyWAL_AtomicBatchTornTail(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "consensus.db")

	w := newConsensusSafetyWAL(cfg)
	r.NoError(w.Start(ctx))
	r.NoError(w.Put(_eManagerNS, _signedVotesKey, []byte("base")))
	r.NoError(w.Stop(ctx))

	// Append a truncated 2-op batch frame at EOF: neither op may be applied.
	batchFrame, err := encodeWALBatchFrame([]walBatchOp{
		{op: _walOpPut, ns: _eManagerNS, key: _lockStateKey, val: []byte("partial-lock")},
		{op: _walOpPut, ns: _eManagerNS, key: _lockedBlockKey, val: []byte("partial-block")},
	})
	r.NoError(err)
	f, err := os.OpenFile(cfg.DbPath+".wal", os.O_WRONLY|os.O_APPEND, 0600)
	r.NoError(err)
	_, err = f.Write(batchFrame[:len(batchFrame)-8])
	r.NoError(err)
	r.NoError(f.Close())

	w2 := newConsensusSafetyWAL(cfg)
	r.NoError(w2.Start(ctx))
	v, err := w2.Get(_eManagerNS, _signedVotesKey)
	r.NoError(err)
	r.Equal([]byte("base"), v)
	_, err = w2.Get(_eManagerNS, _lockStateKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	_, err = w2.Get(_eManagerNS, _lockedBlockKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	r.NoError(w2.Stop(ctx))
}
