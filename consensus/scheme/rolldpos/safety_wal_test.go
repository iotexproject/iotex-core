// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"bytes"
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

	// Clean reopen: safety records survive, _statusKey is absent.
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

func TestConsensusSafetyWAL_DamagedOrTruncatedWALArchivesAndMarksUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(raw []byte, rec5Start, lastRecStart int) []byte
	}{
		{
			name: "last-record-bad-crc",
			corrupt: func(raw []byte, _, lastRecStart int) []byte {
				raw[len(raw)-1] ^= 0xff
				return raw
			},
		},
		{
			name: "last-record-zeroed",
			corrupt: func(raw []byte, _, lastRecStart int) []byte {
				for i := lastRecStart; i < len(raw); i++ {
					raw[i] = 0
				}
				return raw
			},
		},
		{
			name: "truncated-eof-tail",
			corrupt: func(raw []byte, _, _ int) []byte {
				return raw[:len(raw)-5]
			},
		},
		{
			name: "mid-file-payload-bit-flip",
			corrupt: func(raw []byte, rec5Start, _ int) []byte {
				raw[rec5Start+_walHeaderSize+1] ^= 0x01
				return raw
			},
		},
		{
			name: "mid-file-length-bit-flip",
			corrupt: func(raw []byte, rec5Start, _ int) []byte {
				binary.BigEndian.PutUint32(raw[rec5Start+6:rec5Start+10], 0x00ffffff)
				return raw
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := context.Background()
			dir := t.TempDir()
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(dir, "consensus.db")

			w := newConsensusSafetyWAL(cfg)
			r.NoError(w.Start(ctx))
			var rec5Start, lastRecStart int
			for h := uint64(1); h <= 20; h++ {
				info, err := os.Stat(cfg.DbPath + ".wal")
				r.NoError(err)
				if h == 5 {
					rec5Start = int(info.Size())
				}
				if h == 20 {
					lastRecStart = int(info.Size())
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
			damaged := tc.corrupt(append([]byte(nil), raw...), rec5Start, lastRecStart)
			r.NoError(os.WriteFile(walPath, damaged, 0600))

			w2 := newConsensusSafetyWAL(cfg)
			r.NoError(w2.Start(ctx))
			em, err := newEndorsementManager(w2, block.NewDeserializer(0))
			r.NoError(err)
			r.False(em.signingStateKnown(), "any damaged/truncated WAL must make signing state unknown")
			r.True(em.RuntimeAbstainUnreadable(), "any damaged/truncated WAL must mark runtime abstention unreadable")
			r.True(em.lockUnreadable, "any damaged/truncated WAL must mark lock unreadable")

			// Damaged file must be preserved verbatim in a forensic .corrupt.*.bak archive.
			matches, err := filepath.Glob(walPath + ".corrupt.*.bak")
			r.NoError(err)
			r.Len(matches, 1)
			archivedBytes, err := os.ReadFile(matches[0])
			r.NoError(err)
			r.Equal(damaged, archivedBytes)

			// The fresh WAL accepts new writes so recovery can persist abstention and resume.
			r.NoError(em.SetRuntimeAbstainUntil(time.Unix(2_000_000_000, 0)))
			r.NoError(em.SetLock(nil))
			r.NoError(w2.Stop(ctx))
		})
	}
}

func TestConsensusSafetyWAL_CorruptionRecoveryAcrossHeights(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
	producer := identityset.PrivateKey(25)
	dbPath := filepath.Join(t.TempDir(), "consensus.db")

	// Start cleanly and record a signed vote at height 51.
	n := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath, WithFastConsensusWAL(true))
	n.setClock(round0)
	n.prepare(51, 0)
	prevHash := n.chain.TipHash()
	_, propA := mintProposal(t, n.cm, prevHash, keys[3], round0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
	r.NoError(err)
	r.NoError(n.ctx.Stop(context.Background()))

	// Corrupt the last record (flip CRC byte).
	walPath := dbPath + ".wal"
	raw, err := os.ReadFile(walPath)
	r.NoError(err)
	raw[len(raw)-1] ^= 0xff
	r.NoError(os.WriteFile(walPath, raw, 0600))

	// Restart: enters abstention, persists fresh runtime cutoff, and keeps unreadable
	// lock sentinel through height 51.
	n2 := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath,
		WithFastConsensusWAL(true), WithStartupAbstention(true))
	r.False(n2.ctx.round.eManager.signingStateKnown())
	r.True(n2.ctx.round.eManager.RuntimeAbstainUnreadable())
	n2.setClock(round1)
	n2.prepare(51, 1)
	r.True(n2.ctx.abstaining(), "node must abstain after WAL corruption")
	cutoff := n2.ctx.round.eManager.RuntimeAbstainUntil()
	r.False(cutoff.IsZero(), "fresh runtime cutoff must be persisted to the new WAL")

	// Advancing to the next height (keepUnreadableLock=false -> Cleanup -> SetLock(nil))
	// must succeed cleanly instead of bricking Prepare forever.
	n2.ctx.round.eManager.keepUnreadableLock = false
	r.NoError(n2.ctx.round.eManager.Cleanup(time.Time{}))
	_, err = n2.ctx.eManagerDB.Get(_eManagerNS, _lockStateKey)
	r.Equal(db.ErrNotExist, errors.Cause(err), "unreadable lock sentinel must clear on next height")
	r.NoError(n2.ctx.Stop(context.Background()))

	// Reopening after cleanup still respects the persisted cutoff until it passes,
	// and can record new votes once past the cutoff.
	n3 := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath,
		WithFastConsensusWAL(true), WithStartupAbstention(true))
	r.True(n3.ctx.round.eManager.RuntimeAbstainUntil().Equal(cutoff))
	r.NoError(n3.ctx.round.eManager.RecordSignedVote(PROPOSAL, &signedVote{
		height:  52,
		round:   0,
		blkHash: []byte("blk52"),
	}))
	r.NoError(n3.ctx.Stop(context.Background()))

	n4 := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath,
		WithFastConsensusWAL(true), WithStartupAbstention(true))
	r.True(n4.ctx.round.eManager.signingStateKnown())
	r.NotNil(n4.ctx.round.eManager.SignedVote(PROPOSAL))
	r.Equal(uint64(52), n4.ctx.round.eManager.SignedVote(PROPOSAL).height)
	r.NoError(n4.ctx.Stop(context.Background()))
}

func TestConsensusSafetyWAL_CraftedLargeTailLinearTime(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "consensus.db")

	w := newConsensusSafetyWAL(cfg)
	r.NoError(w.Start(ctx))
	buf, err := serializeSignedVotes(map[ConsensusVoteTopic]*signedVote{
		PROPOSAL: {height: 1, round: 0, blkHash: []byte("blk1")},
	})
	r.NoError(err)
	r.NoError(w.Put(_eManagerNS, _signedVotesKey, buf))
	r.NoError(w.Stop(ctx))

	// Append 1 MiB of crafted WAL headers starting with _walMagic and bogus lengths.
	pattern := make([]byte, _walHeaderSize)
	binary.BigEndian.PutUint16(pattern[0:2], _walMagic)
	pattern[2] = _walOpPut
	pattern[3] = 3
	binary.BigEndian.PutUint16(pattern[4:6], 5)
	binary.BigEndian.PutUint32(pattern[6:10], 1024*1024)
	tail := bytes.Repeat(pattern, (1024*1024)/len(pattern))
	f, err := os.OpenFile(cfg.DbPath+".wal", os.O_WRONLY|os.O_APPEND, 0600)
	r.NoError(err)
	_, err = f.Write(tail)
	r.NoError(err)
	r.NoError(f.Close())

	start := time.Now()
	w2 := newConsensusSafetyWAL(cfg)
	r.NoError(w2.Start(ctx))
	elapsed := time.Since(start)
	r.Less(elapsed, time.Second, "replay must be O(N) linear, not quadratic")

	em, err := newEndorsementManager(w2, block.NewDeserializer(0))
	r.NoError(err)
	r.False(em.signingStateKnown())
	r.NoError(w2.Stop(ctx))
}

func TestConsensusSafetyWAL_CompactionDirSyncFailureAfterRename(t *testing.T) {
	writeHeight := func(t *testing.T, w *consensusSafetyWAL, h uint64) error {
		t.Helper()
		buf, err := serializeSignedVotes(map[ConsensusVoteTopic]*signedVote{
			PROPOSAL: {height: h, round: 0, blkHash: []byte{byte(h)}},
		})
		require.NoError(t, err)
		return w.Put(_eManagerNS, _signedVotesKey, buf)
	}
	seedPreCompact := func(t *testing.T, dir string) (db.Config, *consensusSafetyWAL) {
		t.Helper()
		cfg := db.DefaultConfig
		cfg.DbPath = filepath.Join(dir, "consensus.db")
		w := newConsensusSafetyWAL(cfg)
		require.NoError(t, w.Start(context.Background()))
		w.nextCompactAt = 6
		for h := uint64(1); h <= 5; h++ {
			require.NoError(t, writeHeight(t, w, h))
		}
		return cfg, w
	}
	verifyRestartHeight := func(t *testing.T, cfg db.Config, wantHeight uint64) {
		t.Helper()
		w2 := newConsensusSafetyWAL(cfg)
		require.NoError(t, w2.Start(context.Background()))
		em, err := newEndorsementManager(w2, block.NewDeserializer(0))
		require.NoError(t, err)
		require.True(t, em.signingStateKnown())
		require.Equal(t, wantHeight, em.SignedVote(PROPOSAL).height)
		require.NoError(t, w2.Stop(context.Background()))
	}

	t.Run("persistent-dirsync-failure-fails-closed", func(t *testing.T) {
		r := require.New(t)
		cfg, w := seedPreCompact(t, t.TempDir())
		// Fail syncDir after compaction's os.Rename commits at height 6.
		w.syncDirFn = func(string) error { return errors.New("injected syncDir failure") }
		r.NoError(writeHeight(t, w, 6))
		r.True(w.dirSyncPending)

		// While syncDir remains broken, subsequent writes must fail closed rather than
		// acknowledging votes that lack directory durability or writing to the old fd.
		for h := uint64(7); h <= 30; h++ {
			r.Error(writeHeight(t, w, h))
		}
		r.NoError(w.Stop(context.Background()))
		verifyRestartHeight(t, cfg, 6)
	})

	t.Run("transient-dirsync-failure-writes-to-new-inode", func(t *testing.T) {
		r := require.New(t)
		cfg, w := seedPreCompact(t, t.TempDir())
		failOnce := true
		w.syncDirFn = func(dir string) error {
			if failOnce {
				failOnce = false
				return errors.New("transient syncDir failure")
			}
			return syncDir(dir)
		}
		r.NoError(writeHeight(t, w, 6))
		r.True(w.dirSyncPending)

		// Next writes retry syncDir, succeed, and land on the NEW renamed inode.
		for h := uint64(7); h <= 30; h++ {
			r.NoError(writeHeight(t, w, h))
		}
		r.False(w.dirSyncPending)
		r.NoError(w.Stop(context.Background()))
		verifyRestartHeight(t, cfg, 30)
	})

	t.Run("chmod-0300-post-rename", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0300 does not restrict root")
		}
		r := require.New(t)
		dir := t.TempDir()
		t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
		cfg, w := seedPreCompact(t, dir)

		// 0300 allows create+rename inside dir but blocks os.Open(dir) in syncDir.
		r.NoError(os.Chmod(dir, 0300))
		r.NoError(writeHeight(t, w, 6))
		r.True(w.dirSyncPending)
		r.Error(writeHeight(t, w, 7), "must fail closed while dir cannot be synced")

		// Restore permissions: writes 7..30 land on the live renamed WAL and survive restart.
		r.NoError(os.Chmod(dir, 0700))
		for h := uint64(7); h <= 30; h++ {
			r.NoError(writeHeight(t, w, h))
		}
		r.NoError(w.Stop(context.Background()))
		verifyRestartHeight(t, cfg, 30)
	})
}

func TestConsensusSafetyWAL_ByteLimitTriggersCompaction(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "consensus.db")

	w := newConsensusSafetyWAL(cfg)
	r.NoError(w.Start(ctx))
	r.Equal(_walCompactBytesThreshold, w.nextCompactBytes)

	// Set a small byte limit while keeping the record-count limit high.
	// 4 writes of 2048 bytes (~8304 bytes) cross the 8192-byte limit and compact
	// down to a single ~2076-byte record.
	w.nextCompactAt = 100_000
	w.nextCompactBytes = 8 * 1024
	bigVal := bytes.Repeat([]byte("A"), 2048)
	for i := 0; i < 4; i++ {
		r.NoError(w.Put(_eManagerNS, _lockedBlockKey, bigVal))
	}
	info, err := os.Stat(cfg.DbPath + ".wal")
	r.NoError(err)
	r.Less(info.Size(), int64(4096), "byte limit must compact WAL even below record-count threshold")
	r.NoError(w.Stop(ctx))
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

func TestConsensusSafetyWAL_SwitchBackToBoltDBPreservesRuntimeAbstainLockAndCleansLockedBlock(t *testing.T) {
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

	// Clearing the lock in BoltDB mode must remove BOTH _lockStateKey and _lockedBlockKey
	// so no stale _lockedBlockKey lingers in BoltDB.
	r.NoError(boltNode.ctx.round.eManager.SetLock(nil))
	_, err = boltNode.ctx.eManagerDB.Get(_eManagerNS, _lockStateKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	_, err = boltNode.ctx.eManagerDB.Get(_eManagerNS, _lockedBlockKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	r.NoError(boltNode.ctx.Stop(context.Background()))
}

func TestConsensusSafetyWAL_ReverseMigrationConflictArchivesWALAndDoesNotRepeat(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "consensus.db")

	// Seed WAL with vote for blkA at (20, 1).
	w := newConsensusSafetyWAL(cfg)
	r.NoError(w.Start(ctx))
	votesA, err := serializeSignedVotes(map[ConsensusVoteTopic]*signedVote{
		PROPOSAL: {height: 20, round: 1, blkHash: []byte("blkA")},
	})
	r.NoError(err)
	r.NoError(w.Put(_eManagerNS, _signedVotesKey, votesA))
	r.NoError(w.Stop(ctx))

	// Seed BoltDB with conflicting vote for blkB at the same (20, 1).
	bolt := db.NewBoltDB(cfg)
	r.NoError(bolt.Start(ctx))
	votesB, err := serializeSignedVotes(map[ConsensusVoteTopic]*signedVote{
		PROPOSAL: {height: 20, round: 1, blkHash: []byte("blkB")},
	})
	r.NoError(err)
	r.NoError(bolt.Put(_eManagerNS, _signedVotesKey, votesB))
	r.NoError(bolt.Stop(ctx))

	// First reverse migration detects conflict, marks BoltDB unknown, and archives WAL.
	r.NoError(migrateWALToBoltDB(ctx, cfg))
	_, err = os.Stat(cfg.DbPath + ".wal")
	r.True(os.IsNotExist(err), "conflicting WAL must be archived")
	matches, err := filepath.Glob(cfg.DbPath + ".wal.conflict.*.bak")
	r.NoError(err)
	r.Len(matches, 1)

	bolt2 := db.NewBoltDB(cfg)
	r.NoError(bolt2.Start(ctx))
	em, err := newEndorsementManager(bolt2, block.NewDeserializer(0))
	r.NoError(err)
	r.False(em.signingStateKnown())
	r.True(em.RuntimeAbstainUnreadable())
	r.True(em.lockUnreadable)

	// Record a newer vote and clear sentinels (simulating recovery on subsequent heights).
	r.NoError(em.SetRuntimeAbstainUntil(time.Unix(1_950_000_000, 0)))
	r.NoError(em.SetLock(nil))
	r.NoError(em.RecordSignedVote(PROPOSAL, &signedVote{height: 25, round: 0, blkHash: []byte("blk25")}))
	r.NoError(bolt2.Stop(ctx))

	// Second restart with fastConsensusWAL=false must NOT repeat the conflict or wipe height 25.
	r.NoError(migrateWALToBoltDB(ctx, cfg))
	bolt3 := db.NewBoltDB(cfg)
	r.NoError(bolt3.Start(ctx))
	em3, err := newEndorsementManager(bolt3, block.NewDeserializer(0))
	r.NoError(err)
	r.True(em3.signingStateKnown())
	r.NotNil(em3.SignedVote(PROPOSAL))
	r.Equal(uint64(25), em3.SignedVote(PROPOSAL).height)
	r.NoError(bolt3.Stop(ctx))
}

func TestConsensusSafetyWAL_CompactionFailureDoesNotStopSigning(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	dir := t.TempDir()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(dir, "consensus.db")

	w := newConsensusSafetyWAL(cfg)
	r.NoError(w.Start(ctx))

	// Block compaction before rename by creating a directory at "<walPath>.tmp".
	r.NoError(os.Mkdir(cfg.DbPath+".wal.tmp", 0700))

	// Push past _walCompactInterval and keep writing 100 more records:
	// none may fail despite pre-rename compaction failing.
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
	infoBefore, err := os.Stat(cfg.DbPath + ".wal")
	r.NoError(err)
	sizeBefore := infoBefore.Size()

	// Exercise WriteBatch directly (not a hand-built frame) with two non-status ops.
	b := batch.NewBatch()
	b.Put(_eManagerNS, _lockStateKey, []byte("atomic-lock-payload"), "")
	b.Put(_eManagerNS, _lockedBlockKey, []byte("atomic-block-payload"), "")
	r.NoError(w.WriteBatch(b))
	r.NoError(w.Stop(ctx))

	walPath := cfg.DbPath + ".wal"
	fullRaw, err := os.ReadFile(walPath)
	r.NoError(err)
	r.Greater(int64(len(fullRaw)), sizeBefore+_walHeaderSize)
	r.Equal(_walOpBatch, fullRaw[sizeBefore+2], "WriteBatch must emit a single atomic _walOpBatch frame")

	// Truncating mid-batch (after op 1 bytes but before op 2 / CRC) must reject both ops
	// during replay and cause Start() to archive the WAL and mark signing state unknown.
	midCut := sizeBefore + (int64(len(fullRaw))-sizeBefore)/2
	r.NoError(os.WriteFile(walPath, fullRaw[:midCut], 0600))

	f, err := os.Open(walPath)
	r.NoError(err)
	replayed := make(map[string]map[string][]byte)
	_, _, corrupt, err := replayWALFile(f, replayed)
	r.NoError(err)
	r.NoError(f.Close())
	r.True(corrupt)
	r.Nil(replayed[_eManagerNS][string(_lockStateKey)], "first op of torn batch must not apply")
	r.Nil(replayed[_eManagerNS][string(_lockedBlockKey)], "second op of torn batch must not apply")

	w2 := newConsensusSafetyWAL(cfg)
	r.NoError(w2.Start(ctx))
	em, err := newEndorsementManager(w2, block.NewDeserializer(0))
	r.NoError(err)
	r.False(em.signingStateKnown())
	r.True(em.RuntimeAbstainUnreadable())
	r.True(em.lockUnreadable)
	r.NoError(w2.Stop(ctx))
}
