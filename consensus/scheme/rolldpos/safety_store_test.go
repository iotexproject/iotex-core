// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"context"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/consensus/scheme/rolldpos/endorsementpb"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type batchCountingKV struct {
	db.KVStore
	puts         int
	deletes      int
	batches      int
	lastBatchOps int
	statusPuts   int
}

func (k *batchCountingKV) Put(ns string, key, val []byte) error {
	k.puts++
	if ns == _eManagerNS && string(key) == string(_statusKey) {
		k.statusPuts++
	}
	return k.KVStore.Put(ns, key, val)
}

func (k *batchCountingKV) Delete(ns string, key []byte) error {
	k.deletes++
	return k.KVStore.Delete(ns, key)
}

func (k *batchCountingKV) WriteBatch(b batch.KVStoreBatch) error {
	k.batches++
	k.lastBatchOps = b.Size()
	for i := 0; i < b.Size(); i++ {
		if e, err := b.Entry(i); err == nil &&
			e.WriteType() == batch.Put &&
			e.Namespace() == _eManagerNS &&
			string(e.Key()) == string(_statusKey) {
			k.statusPuts++
		}
	}
	return k.KVStore.WriteBatch(b)
}

func deleteConsensusDB(t *testing.T, path string, key []byte) {
	t.Helper()
	cfg := db.DefaultConfig
	cfg.DbPath = path
	kv := db.NewBoltDB(cfg)
	require.NoError(t, kv.Start(context.Background()))
	require.NoError(t, kv.Delete(_eManagerNS, key))
	require.NoError(t, kv.Stop(context.Background()))
}

func getConsensusDB(t *testing.T, path string, key []byte) ([]byte, error) {
	t.Helper()
	cfg := db.DefaultConfig
	cfg.DbPath = path
	kv := db.NewBoltDB(cfg)
	require.NoError(t, kv.Start(context.Background()))
	defer func() { require.NoError(t, kv.Stop(context.Background())) }()
	return kv.Get(_eManagerNS, key)
}

// SetLock writes _lockStateKey and a minimal _statusKey (only the locked block,
// no endorsements) in one BoltDB transaction, deletes both in one transaction on
// clear/unlock, and RegisterBlock/SetMintedBlock/AddVoteEndorsement never touch BoltDB.
func TestBoltSafetyStore_AtomicLockAndUnlock(t *testing.T) {
	r := require.New(t)
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "consensus.db")
	bolt := db.NewBoltDB(cfg)
	r.NoError(bolt.Start(context.Background()))
	defer func() { r.NoError(bolt.Stop(context.Background())) }()

	kv := &batchCountingKV{KVStore: bolt}
	em, err := newEndorsementManager(kv, block.NewDeserializer(0))
	r.NoError(err)

	blk := getBlock(t)
	h := blk.HashBlock()
	r.NoError(em.RegisterBlock(&blk))
	r.NoError(em.SetMintedBlock(&blk))
	en := endorsement.NewEndorsement(time.Now(), blk.PublicKey(), []byte("sig"))
	r.NoError(em.AddVoteEndorsement(NewConsensusVote(h[:], PROPOSAL), en))
	r.Equal(0, kv.puts, "RegisterBlock/SetMintedBlock/AddVoteEndorsement must not write _statusKey")
	r.Equal(0, kv.batches)
	r.Equal(0, kv.statusPuts)

	// Lock: single WriteBatch containing _lockStateKey and minimal _statusKey.
	ls := &lockState{height: 51, round: 0, status: _locked, blkHash: h[:]}
	r.NoError(em.SetLock(ls))
	r.Equal(1, kv.batches, "SetLock must commit in one BoltDB transaction")
	r.Equal(2, kv.lastBatchOps, "SetLock(locked) writes _lockStateKey and minimal _statusKey together")
	r.Equal(1, kv.statusPuts)

	_, err = bolt.Get(_eManagerNS, _lockStateKey)
	r.NoError(err)
	rawStatus, err := bolt.Get(_eManagerNS, _statusKey)
	r.NoError(err)
	statusPb := &endorsementpb.EndorsementManager{}
	r.NoError(proto.Unmarshal(rawStatus, statusPb))
	r.Equal([]string{encodeToString(h[:])}, statusPb.BlkHash)
	r.Len(statusPb.BlockEndorsements, 1)
	r.NotNil(statusPb.BlockEndorsements[0].Blk)
	r.Empty(statusPb.BlockEndorsements[0].BlockMap, "minimal _statusKey must not persist endorsements")
	r.Nil(statusPb.CachedMintedBlk, "minimal _statusKey must not persist cached minted block")

	// Unlock: single WriteBatch updating _lockStateKey and deleting _statusKey.
	r.NoError(em.SetLock(&lockState{height: 51, round: 1, status: _unlocked}))
	r.Equal(2, kv.batches)
	r.Equal(2, kv.lastBatchOps)
	r.Equal(1, kv.statusPuts, "unlock deletes _statusKey without rewriting it")
	_, err = bolt.Get(_eManagerNS, _lockStateKey)
	r.NoError(err)
	_, err = bolt.Get(_eManagerNS, _statusKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))

	// Re-lock then clear via Cleanup(time.Time{}): single WriteBatch deleting both.
	r.NoError(em.SetLock(ls))
	r.Equal(3, kv.batches)
	r.NoError(em.Cleanup(time.Time{}))
	r.Equal(4, kv.batches, "Cleanup(zero) clears _lockStateKey and _statusKey in one BoltDB transaction")
	r.Equal(2, kv.lastBatchOps)

	_, err = bolt.Get(_eManagerNS, _lockStateKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	_, err = bolt.Get(_eManagerNS, _statusKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
}

func TestLoadLockedBlockVerifiesTxRootAndHeight(t *testing.T) {
	r := require.New(t)
	deser := block.NewDeserializer(0)
	act, err := action.SignedTransfer(
		identityset.Address(1).String(),
		identityset.PrivateKey(0),
		1,
		big.NewInt(1),
		nil,
		100000,
		big.NewInt(10),
	)
	r.NoError(err)
	blk, err := block.NewTestingBuilder().
		SetHeight(51).
		SetTimeStamp(time.Now()).
		AddActions(act).
		SignAndBuild(identityset.PrivateKey(0))
	r.NoError(err)
	h := blk.HashBlock()
	r.NoError(blk.VerifyTxRoot())

	persistLock := func(t *testing.T, lockHeight uint64, pbBlk *iotextypes.Block) db.KVStore {
		t.Helper()
		tr := require.New(t)
		kv := db.NewMemKVStore()
		tr.NoError(kv.Start(context.Background()))
		t.Cleanup(func() { _ = kv.Stop(context.Background()) })

		ls := &lockState{height: lockHeight, round: 0, status: _locked, blkHash: h[:]}
		lsBuf, err := ls.serialize()
		tr.NoError(err)
		tr.NoError(kv.Put(_eManagerNS, _lockStateKey, lsBuf))

		statusBuf, err := proto.Marshal(&endorsementpb.EndorsementManager{
			BlkHash: []string{encodeToString(h[:])},
			BlockEndorsements: []*endorsementpb.BlockEndorsementCollection{
				{Blk: pbBlk},
			},
		})
		tr.NoError(err)
		tr.NoError(kv.Put(_eManagerNS, _statusKey, statusBuf))
		return kv
	}

	t.Run("accepts valid locked block with matching height and txRoot", func(t *testing.T) {
		tr := require.New(t)
		kv := persistLock(t, blk.Height(), blk.ConvertToBlockPb())
		em, err := newEndorsementManager(kv, deser)
		tr.NoError(err)
		c := em.CollectionByBlockHash(h[:])
		tr.NotNil(c)
		tr.NotNil(c.Block())
		tr.Equal(h, c.Block().HashBlock())
	})

	t.Run("rejects persisted locked block with tampered body actions", func(t *testing.T) {
		tr := require.New(t)
		tampered := blk.ConvertToBlockPb()
		// Keep header identical (same HashBlock) while dropping actions so VerifyTxRoot fails.
		tampered.Body = &iotextypes.BlockBody{}
		kv := persistLock(t, blk.Height(), tampered)
		em, err := newEndorsementManager(kv, deser)
		tr.NoError(err)
		tr.Nil(em.CollectionByBlockHash(h[:]), "tampered body must be rejected by VerifyTxRoot")
	})

	t.Run("rejects persisted locked block with mismatched height", func(t *testing.T) {
		tr := require.New(t)
		kv := persistLock(t, blk.Height()+1, blk.ConvertToBlockPb())
		em, err := newEndorsementManager(kv, deser)
		tr.NoError(err)
		tr.Nil(em.CollectionByBlockHash(h[:]), "block whose height does not match lockState.height must be rejected")
	})
}

// Upgrading from v2.5.3 while locked: DB has _lockStateKey + full legacy _statusKey
// (with endorsements and cachedMintedBlk). The new binary restores the lock on A,
// refuses conflicting proposals through round 4, and deletes _statusKey on Cleanup.
func TestBoltSafetyStore_UpgradeWhileLocked(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
	round4 := round0.Add(80 * time.Second)
	producer := identityset.PrivateKey(25)
	dbPath := filepath.Join(t.TempDir(), "consensus.db")

	n := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath)
	prevHash := n.chain.TipHash()
	hashA, propA := mintProposal(t, n.cm, prevHash, keys[3], round0)
	_, propB := mintProposal(t, n.cm, prevHash, keys[0], round1)
	_, propC := mintProposal(t, n.cm, prevHash, keys[3], round4)

	n.setClock(round0)
	n.prepare(51, 0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
	r.NoError(err)
	for _, idx := range []int{0, 2, 3} {
		n.feedVote(keys, idx, hashA[:], PROPOSAL, round0)
	}
	r.True(n.ctx.round.IsLocked())

	// Overwrite _statusKey with the full legacy EndorsementManager (including
	// endorsements) as v2.5.3 would have persisted it.
	statusPb, err := n.ctx.round.eManager.toProto()
	r.NoError(err)
	r.NotEmpty(statusPb.BlockEndorsements[0].BlockMap)
	statusBytes, err := proto.Marshal(statusPb)
	r.NoError(err)
	r.NoError(n.ctx.Stop(context.Background()))

	putConsensusDB(t, dbPath, _statusKey, statusBytes)

	// Start new binary: must restore lock on A from legacy _statusKey.
	upgraded := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath, WithStartupAbstention(true))
	upgraded.setClock(round1)
	upgraded.prepare(51, 1)
	r.False(upgraded.ctx.abstaining())
	r.True(upgraded.ctx.round.IsLocked(), "lock must be restored from legacy _statusKey on upgrade")
	r.Equal(hashA[:], upgraded.ctx.round.HashOfBlockInLock())
	r.NotNil(upgraded.ctx.round.Block(hashA[:]))
	_, err = upgraded.ctx.NewProposalEndorsement(upgraded.deliverProposal(propB))
	r.Error(err, "upgraded node must refuse conflicting proposal B in round 1")

	// Past round+2 (round 4), lock still holds and refuses unbacked proposal C.
	upgraded.setClock(round4)
	upgraded.prepare(51, 4)
	_, err = upgraded.ctx.NewProposalEndorsement(upgraded.deliverProposal(propC))
	r.Error(err, "upgraded node must still refuse conflicting proposal C in round 4")

	// Moving to a new height clears both _lockStateKey and the old full _statusKey.
	r.NoError(upgraded.ctx.round.eManager.Cleanup(time.Time{}))
	r.NoError(upgraded.ctx.Stop(context.Background()))
	_, err = getConsensusDB(t, dbPath, _statusKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
	_, err = getConsensusDB(t, dbPath, _lockStateKey)
	r.Equal(db.ErrNotExist, errors.Cause(err))
}

// Downgrading to v2.5.3 while locked: this PR writes _lockStateKey and a minimal
// _statusKey (containing only the locked block). v2.5.3 decodes _statusKey via
// endorsementManager.fromProto, restores the full lock on A (NOT the lock-lost
// abstention path), and continues rejecting conflicting proposals past round 3.
func TestBoltSafetyStore_DowngradeWhileLocked(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
	round2 := time.Unix(roundLockRound2TS, 0)
	round3 := round0.Add(60 * time.Second)
	round4 := round0.Add(80 * time.Second)
	producer := identityset.PrivateKey(25)
	dbPath := filepath.Join(t.TempDir(), "consensus.db")

	n := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath)
	prevHash := n.chain.TipHash()
	hashA, propA := mintProposal(t, n.cm, prevHash, keys[3], round0)
	_, propB1 := mintProposal(t, n.cm, prevHash, keys[0], round1)
	_, propB4 := mintProposal(t, n.cm, prevHash, keys[3], round4)

	n.setClock(round0)
	n.prepare(51, 0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
	r.NoError(err)
	for _, idx := range []int{0, 2, 3} {
		n.feedVote(keys, idx, hashA[:], PROPOSAL, round0)
	}
	r.True(n.ctx.round.IsLocked())
	r.NoError(n.ctx.Stop(context.Background()))

	// Verify DB written by this PR contains _lockStateKey + minimal _statusKey
	// that decodes cleanly through the exact v2.5.3 endorsementManager.fromProto path.
	rawStatus, err := getConsensusDB(t, dbPath, _statusKey)
	r.NoError(err)
	statusPb := &endorsementpb.EndorsementManager{}
	r.NoError(proto.Unmarshal(rawStatus, statusPb))
	r.Empty(statusPb.BlockEndorsements[0].BlockMap, "minimal _statusKey holds only the locked block")

	v253EM, err := newEndorsementManager(nil, block.NewDeserializer(0))
	r.NoError(err)
	r.NoError(v253EM.fromProto(statusPb, block.NewDeserializer(0)))
	r.NotNil(v253EM.CollectionByBlockHash(hashA[:]))
	r.NotNil(v253EM.CollectionByBlockHash(hashA[:]).Block())
	r.Equal(hashA, v253EM.CollectionByBlockHash(hashA[:]).Block().HashBlock())

	// Restart node using the v2.5.3-compatible DB (exact same restored collections + lock).
	downgraded := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath, WithStartupAbstention(true))
	// Replace collections with what v2.5.3's fromProto restores from _statusKey to
	// mirror v2.5.3's exact startup state.
	downgraded.ctx.round.eManager.collections = v253EM.collections

	downgraded.setClock(round1)
	downgraded.prepare(51, 1)
	r.False(downgraded.ctx.abstaining(), "downgraded v2.5.3 must restore the lock, not fall back to lock-lost abstention")
	r.True(downgraded.ctx.round.IsLocked(), "downgraded v2.5.3 must remain locked on A")
	r.Equal(hashA[:], downgraded.ctx.round.HashOfBlockInLock())
	lostH, _ := downgraded.ctx.round.eManager.LockLost()
	r.Zero(lostH)
	_, err = downgraded.ctx.NewProposalEndorsement(downgraded.deliverProposal(propB1))
	r.Error(err, "downgraded v2.5.3 must refuse conflicting proposal B in round 1")

	// Still locked on A through rounds 2 and 3.
	downgraded.setClock(round2)
	downgraded.prepare(51, 2)
	r.True(downgraded.ctx.round.IsLocked())
	downgraded.setClock(round3)
	downgraded.prepare(51, 3)
	r.True(downgraded.ctx.round.IsLocked())

	// Past round 3 (round 4): downgraded v2.5.3 MUST STILL reject unbacked proposal B!
	downgraded.setClock(round4)
	downgraded.prepare(51, 4)
	r.False(downgraded.ctx.abstaining())
	r.True(downgraded.ctx.round.IsLocked(), "lock on A must still hold in round 4")
	_, err = downgraded.ctx.NewProposalEndorsement(downgraded.deliverProposal(propB4))
	r.Error(err, "downgraded v2.5.3 must still reject unbacked conflicting proposal B in round 4")
	r.NoError(downgraded.ctx.Stop(context.Background()))
}

// When _statusKey is missing or holds a different block than _lockStateKey,
// startup keeps the lock record intact (not lockUnreadable) and takes the
// existing lock-lost path.
func TestBoltSafetyStore_StatusKeyMismatchTakesLockLostPath(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
	producer := identityset.PrivateKey(25)

	for _, tc := range []struct {
		name      string
		dropKey   bool
		corruptIt bool
	}{
		{name: "different-block-in-statusKey"},
		{name: "missing-statusKey", dropKey: true},
		{name: "corrupt-statusKey", corruptIt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "consensus.db")
			n := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath)
			prevHash := n.chain.TipHash()
			hashA, propA := mintProposal(t, n.cm, prevHash, keys[3], round0)
			hashB, _ := mintProposal(t, n.cm, prevHash, keys[0], round1)

			// Lock on A so _signedVotesKey and minimal _statusKey(A) exist.
			n.setClock(round0)
			n.prepare(51, 0)
			_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
			r.NoError(err)
			for _, idx := range []int{0, 2, 3} {
				n.feedVote(keys, idx, hashA[:], PROPOSAL, round0)
			}
			r.NoError(n.ctx.Stop(context.Background()))

			// Point _lockStateKey to B while _statusKey still holds A (or is missing/corrupt).
			polB := proposalPOL(t, keys, []int{0, 2, 3}, hashB[:], round0)
			lsB := &lockState{height: 51, round: 0, status: _locked, blkHash: hashB[:], proofOfLock: polB}
			lsBBytes, err := lsB.serialize()
			r.NoError(err)
			putConsensusDB(t, dbPath, _lockStateKey, lsBBytes)
			if tc.dropKey {
				deleteConsensusDB(t, dbPath, _statusKey)
			} else if tc.corruptIt {
				putConsensusDB(t, dbPath, _statusKey, []byte{0xff, 0x01, 0x02})
			}

			re := newRLNodeWithDB(t, producer, delegates, keys, 1, dbPath, WithStartupAbstention(true))
			r.False(re.ctx.round.eManager.lockUnreadable, "mismatch must not be treated as unreadable lock")
			r.NotNil(re.ctx.round.eManager.Lock(), "lock record must be kept")
			re.setClock(round1)
			re.prepare(51, 1)
			r.False(re.ctx.round.IsLocked())
			lostH, lostR := re.ctx.round.eManager.LockLost()
			r.Equal(uint64(51), lostH)
			r.Equal(uint32(1+_abstainRounds), lostR)
			r.True(re.ctx.abstaining())
			_, err = re.ctx.eManagerDB.Get(_eManagerNS, _lockStateKey)
			r.NoError(err, "lock record must remain in BoltDB until height moves on")
			r.NoError(re.ctx.Stop(context.Background()))
		})
	}
}

// Multi-node restart mid-height: endorsements collected in memory are not
// restored after a restart, while round locks survive in BoltDB. Restarting
// both a locked node and an unlocked node mid-height still converges and
// commits the block in the next round.
func TestBoltSafetyStore_MultiNodeRestartMidHeight(t *testing.T) {
	r := require.New(t)
	keys, delegates := roundLockKeys()
	producer := identityset.PrivateKey(25)
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)

	dbPaths := make([]string, 4)
	nodes := make([]*rlNode, 4)
	for i := 0; i < 4; i++ {
		dbPaths[i] = filepath.Join(t.TempDir(), "consensus.db")
		nodes[i] = newRLNodeWithDB(t, producer, delegates, keys, i, dbPaths[i], WithStartupAbstention(true))
		// Seed _signedVotesKey at height 50 so startup abstention knows prior state.
		r.NoError(nodes[i].ctx.round.eManager.RecordSignedVote(PROPOSAL, &signedVote{height: 50, round: 0, blkHash: []byte("prev")}))
		r.NoError(nodes[i].ctx.Stop(context.Background()))
		nodes[i] = newRLNodeWithDB(t, producer, delegates, keys, i, dbPaths[i], WithStartupAbstention(true))
		nodes[i].setClock(round0)
		nodes[i].prepare(51, 0)
	}

	// Round 0 (proposer = delegate 3): mint A and distribute proposal.
	prevHash := nodes[3].chain.TipHash()
	hashA, propA := mintProposal(t, nodes[3].cm, prevHash, keys[3], round0)
	for i := 0; i < 4; i++ {
		_, err := nodes[i].ctx.NewProposalEndorsement(nodes[i].deliverProposal(propA))
		r.NoError(err)
	}
	// Nodes 0 and 1 receive 3 PROPOSAL endorsements -> lock on A.
	for _, i := range []int{0, 1} {
		for _, voter := range []int{0, 1, 3} {
			nodes[i].feedVote(keys, voter, hashA[:], PROPOSAL, round0)
		}
		r.True(nodes[i].ctx.round.IsLocked())
	}
	// Node 2 receives only 2 PROPOSAL endorsements (mid-round, not yet locked).
	for _, voter := range []int{0, 1} {
		nodes[2].feedVote(keys, voter, hashA[:], PROPOSAL, round0)
	}
	r.False(nodes[2].ctx.round.IsLocked())

	// Mid-height restart of node 1 (locked) and node 2 (unlocked with in-memory endorsements).
	r.NoError(nodes[1].ctx.Stop(context.Background()))
	r.NoError(nodes[2].ctx.Stop(context.Background()))

	nodes[1] = newRLNodeWithDB(t, producer, delegates, keys, 1, dbPaths[1], WithStartupAbstention(true))
	nodes[2] = newRLNodeWithDB(t, producer, delegates, keys, 2, dbPaths[2], WithStartupAbstention(true))

	// Advance all 4 nodes to round 1 (proposer = delegate 0, which is locked on A).
	for i := 0; i < 4; i++ {
		nodes[i].setClock(round1)
		nodes[i].prepare(51, 1)
	}
	r.True(nodes[1].ctx.round.IsLocked(), "restarted locked node must keep lock on A")
	r.Equal(hashA[:], nodes[1].ctx.round.HashOfBlockInLock())
	r.False(nodes[2].ctx.round.IsLocked())
	r.Nil(nodes[2].ctx.round.Block(hashA[:]), "restarted unlocked node does not restore in-memory endorsements")

	// Delegate 0 (round-1 proposer, locked on A) re-proposes A with its ProofOfLock.
	rePropA := reProposal(t, propA, keys[0], round1, nodes[0].ctx.round.ProofOfLock())
	for i := 0; i < 4; i++ {
		res, err := nodes[i].ctx.NewProposalEndorsement(nodes[i].deliverProposal(rePropA))
		r.NoError(err)
		r.NotNil(res)
	}
	// All 4 nodes exchange PROPOSAL, LOCK, COMMIT votes for A and commit height 51.
	for i := 0; i < 4; i++ {
		for voter := 0; voter < 4; voter++ {
			nodes[i].feedVote(keys, voter, hashA[:], PROPOSAL, round1)
		}
		var commitMsg *EndorsedConsensusMessage
		for voter := 0; voter < 4; voter++ {
			res, err := nodes[i].ctx.NewPreCommitEndorsement(rlEndorse(t, keys, voter, hashA[:], LOCK, round1))
			r.NoError(err)
			if res != nil {
				commitMsg = res.([]*EndorsedConsensusMessage)[0]
			}
		}
		r.NotNil(commitMsg)
		var committed bool
		for voter := 0; voter < 4; voter++ {
			if committed {
				break
			}
			var err error
			committed, err = nodes[i].ctx.Commit(rlEndorse(t, keys, voter, hashA[:], COMMIT, round1))
			r.NoError(err)
		}
		r.True(committed, "node %d must commit height 51 after mid-height restarts", i)
		r.Equal(uint64(51), nodes[i].chain.TipHeight())
		r.Equal(hashA, nodes[i].chain.TipHash())
		r.NoError(nodes[i].ctx.Stop(context.Background()))
	}
}

func makeBenchBlock(b *testing.B, payloadSize int) *block.Block {
	b.Helper()
	tx := action.NewExecution(
		"io1qyqsyqcyq5narhppdgcpjcqplr4apkgevq068c",
		nil,
		make([]byte, payloadSize),
	)
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).SetAction(tx).Build()
	selp, err := action.Sign(elp, identityset.PrivateKey(0))
	require.NoError(b, err)
	blk, err := block.NewTestingBuilder().
		SetHeight(51).
		SetTimeStamp(time.Unix(rlRound0TS, 0)).
		AddActions(selp).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(b, err)
	return &blk
}

// BenchmarkBoltSafetyStorePerHeight compares the BoltDB consensus safety store
// cost per height (register block, 3 signed votes, lock with locked block,
// 3 majority changes, cleanup) with vs. without _statusKey persistence.
func BenchmarkBoltSafetyStorePerHeight(b *testing.B) {
	for _, tc := range []struct {
		name        string
		payloadSize int
	}{
		{"5KB", 5 * 1024},
		{"200KB", 200 * 1024},
	} {
		blk := makeBenchBlock(b, tc.payloadSize)
		h := blk.HashBlock()
		en := endorsement.NewEndorsement(time.Unix(rlRound0TS, 0), blk.PublicKey(), make([]byte, 65))
		pol := []*endorsement.Endorsement{en, en, en}
		ls := &lockState{height: 51, round: 0, status: _locked, blkHash: h[:], proofOfLock: pol}

		b.Run("LegacyWithStatusKey/"+tc.name, func(b *testing.B) {
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(b.TempDir(), "consensus.db")
			bolt := db.NewBoltDB(cfg)
			require.NoError(b, bolt.Start(context.Background()))
			defer func() { require.NoError(b, bolt.Stop(context.Background())) }()

			em, err := newEndorsementManager(bolt, block.NewDeserializer(0))
			require.NoError(b, err)
			putStatus := func() error {
				pb, err := em.toProto()
				if err != nil {
					return err
				}
				raw, err := proto.Marshal(pb)
				if err != nil {
					return err
				}
				return bolt.Put(_eManagerNS, _statusKey, raw)
			}

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				require.NoError(b, em.RegisterBlock(blk))
				require.NoError(b, putStatus())
				require.NoError(b, em.RecordSignedVote(PROPOSAL, &signedVote{height: uint64(i + 1), round: 0, blkHash: h[:]}))
				require.NoError(b, em.AddVoteEndorsement(NewConsensusVote(h[:], PROPOSAL), en))
				require.NoError(b, putStatus())
				lsBuf, err := ls.serialize()
				require.NoError(b, err)
				require.NoError(b, bolt.Put(_eManagerNS, _lockStateKey, lsBuf))
				require.NoError(b, em.RecordSignedVote(LOCK, &signedVote{height: uint64(i + 1), round: 0, blkHash: h[:]}))
				require.NoError(b, em.AddVoteEndorsement(NewConsensusVote(h[:], LOCK), en))
				require.NoError(b, putStatus())
				require.NoError(b, em.RecordSignedVote(COMMIT, &signedVote{height: uint64(i + 1), round: 0, blkHash: h[:]}))
				require.NoError(b, em.AddVoteEndorsement(NewConsensusVote(h[:], COMMIT), en))
				require.NoError(b, putStatus())
				require.NoError(b, bolt.Delete(_eManagerNS, _lockStateKey))
				em.collections = map[string]*blockEndorsementCollection{}
				require.NoError(b, putStatus())
			}
		})

		b.Run("BoltWithoutStatusKey/"+tc.name, func(b *testing.B) {
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(b.TempDir(), "consensus.db")
			bolt := db.NewBoltDB(cfg)
			require.NoError(b, bolt.Start(context.Background()))
			defer func() { require.NoError(b, bolt.Stop(context.Background())) }()

			em, err := newEndorsementManager(bolt, block.NewDeserializer(0))
			require.NoError(b, err)

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				require.NoError(b, em.RegisterBlock(blk))
				require.NoError(b, em.RecordSignedVote(PROPOSAL, &signedVote{height: uint64(i + 1), round: 0, blkHash: h[:]}))
				require.NoError(b, em.AddVoteEndorsement(NewConsensusVote(h[:], PROPOSAL), en))
				require.NoError(b, em.SetLock(ls))
				require.NoError(b, em.RecordSignedVote(LOCK, &signedVote{height: uint64(i + 1), round: 0, blkHash: h[:]}))
				require.NoError(b, em.AddVoteEndorsement(NewConsensusVote(h[:], LOCK), en))
				require.NoError(b, em.RecordSignedVote(COMMIT, &signedVote{height: uint64(i + 1), round: 0, blkHash: h[:]}))
				require.NoError(b, em.AddVoteEndorsement(NewConsensusVote(h[:], COMMIT), en))
				require.NoError(b, em.Cleanup(time.Time{}))
			}
		})
	}
}
