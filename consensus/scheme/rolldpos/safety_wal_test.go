// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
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
	r.NoError(legacy.Put(_eManagerNS, _lockStateKey, []byte("legacy-lock")))
	r.NoError(legacy.Stop(ctx))

	w := newConsensusSafetyWAL(legacyCfg)
	r.NoError(w.Start(ctx))

	// Legacy BoltDB is archived so downgrades trigger startupAbstention safely
	// and deleted keys cannot be resurrected on later restarts.
	_, err := os.Stat(basePath)
	r.True(os.IsNotExist(err))
	_, err = os.Stat(basePath + ".migrated.bak")
	r.NoError(err)

	// Migrated keys are readable immediately and durable in the WAL.
	gotAbstain, err := w.Get(_eManagerNS, _runtimeAbstainKey)
	r.NoError(err)
	r.Equal(abstainVal, gotAbstain)
	gotLock, err := w.Get(_eManagerNS, _lockStateKey)
	r.NoError(err)
	r.Equal([]byte("legacy-lock"), gotLock)

	// _statusKey stays in-memory only (not persisted to WAL).
	r.NoError(w.Put(_eManagerNS, _statusKey, []byte("big-block-blob")))
	r.NoError(w.Put(_eManagerNS, _signedVotesKey, []byte("votes-v1")))
	r.NoError(w.Put(_eManagerNS, _lockStateKey, []byte("lock-v1")))
	r.NoError(w.Stop(ctx))

	// Simulate a torn crash record with a bogus giant valLen appended to the tail.
	// Replay must truncate cleanly without allocating gigabytes.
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

	// Reopen: safety records survive, torn tail is truncated, _statusKey is absent.
	w2 := newConsensusSafetyWAL(legacyCfg)
	r.NoError(w2.Start(ctx))
	v, err := w2.Get(_eManagerNS, _signedVotesKey)
	r.NoError(err)
	r.Equal([]byte("votes-v1"), v)
	v, err = w2.Get(_eManagerNS, _lockStateKey)
	r.NoError(err)
	r.Equal([]byte("lock-v1"), v)
	_, err = w2.Get(_eManagerNS, _statusKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))

	// Delete a key that originated in legacy BoltDB, compact the WAL, and verify
	// it stays deleted across restart (no resurrection from legacy BoltDB).
	r.NoError(w2.Delete(_eManagerNS, _lockStateKey))
	for i := 0; i < _walCompactInterval+10; i++ {
		r.NoError(w2.Put(_eManagerNS, _signedVotesKey, []byte("votes-latest")))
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
	r.Equal([]byte("votes-latest"), v)
	v, err = w3.Get(_eManagerNS, _runtimeAbstainKey)
	r.NoError(err)
	r.Equal(abstainVal, v)

	// WriteBatch persists safety keys atomically while keeping _statusKey memory-only.
	b := batch.NewBatch()
	b.Put(_eManagerNS, _statusKey, []byte("ephemeral-status"), "")
	b.Put(_eManagerNS, _lockStateKey, []byte("batch-lock"), "")
	b.Delete(_eManagerNS, _runtimeAbstainKey, "")
	r.NoError(w3.WriteBatch(b))
	r.NoError(w3.Stop(ctx))

	w4 := newConsensusSafetyWAL(legacyCfg)
	r.NoError(w4.Start(ctx))
	v, err = w4.Get(_eManagerNS, _lockStateKey)
	r.NoError(err)
	r.Equal([]byte("batch-lock"), v)
	_, err = w4.Get(_eManagerNS, _runtimeAbstainKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	_, err = w4.Get(_eManagerNS, _statusKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	r.NoError(w4.Stop(ctx))
}

func TestConsensusSafetyWAL_EndorsementManagerSurvivesRestart(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "consensus.db")

	// Start with a WAL-backed endorsementManager and record safety state.
	w := newConsensusSafetyWAL(cfg)
	r.NoError(w.Start(ctx))
	em, err := newEndorsementManager(w, block.NewDeserializer(0))
	r.NoError(err)

	blkHash := make([]byte, 32)
	blkHash[0] = 0xab
	r.NoError(em.RecordSignedVote(PROPOSAL, &signedVote{height: 42, round: 1, blkHash: blkHash}))
	r.NoError(em.SetLock(&lockState{height: 42, round: 1, status: _locked, blkHash: blkHash}))
	abstainUntil := time.Unix(1_950_000_000, 0)
	r.NoError(em.SetRuntimeAbstainUntil(abstainUntil))
	// PutEndorsementManagerToDB skips disk write for _statusKey.
	r.NoError(em.PutEndorsementManagerToDB())
	r.NoError(w.Stop(ctx))

	// Restart WAL: signed votes, round lock, and runtime abstention all survive.
	w2 := newConsensusSafetyWAL(cfg)
	r.NoError(w2.Start(ctx))
	em2, err := newEndorsementManager(w2, block.NewDeserializer(0))
	r.NoError(err)
	r.True(em2.signingStateKnown())
	r.NotNil(em2.SignedVote(PROPOSAL))
	r.Equal(uint64(42), em2.SignedVote(PROPOSAL).height)
	r.Equal(uint32(1), em2.SignedVote(PROPOSAL).round)
	r.Equal(blkHash, em2.SignedVote(PROPOSAL).blkHash)
	r.NotNil(em2.Lock())
	r.Equal(uint64(42), em2.Lock().height)
	r.Equal(blkHash, em2.Lock().blkHash)
	r.True(em2.RuntimeAbstainUntil().Equal(abstainUntil))
	r.NoError(w2.Stop(ctx))

	// If an operator downgrades back to legacy BoltDB, consensus.db is absent so
	// signingStateKnown() returns false and startupAbstention safely protects tip+1.
	bolt := db.NewBoltDB(cfg)
	r.NoError(bolt.Start(ctx))
	emBolt, err := newEndorsementManager(bolt, block.NewDeserializer(0))
	r.NoError(err)
	r.False(emBolt.signingStateKnown())
	r.NoError(bolt.Stop(ctx))
}
