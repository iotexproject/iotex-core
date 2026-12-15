// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// runtimeMargin is the runtime cutoff margin under the fixture's 20s interval:
// two rounds plus the assumed clock skew, so a change at a round start sits
// out that round and the next two
const runtimeMargin = 2*20*time.Second + _runtimeAbstainClockSkew

// newIntactNode starts delegate idx on a consensus DB that holds a signed
// votes record, so startup abstention does not apply, and prepares round 0
// of height 51
func newIntactNode(t *testing.T, idx int, opts ...Option) *rlNode {
	keys, delegates := roundLockKeys()
	dbPath := filepath.Join(t.TempDir(), "consensus.db")
	putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))
	n := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, idx, dbPath, opts...)
	n.setClock(time.Unix(rlRound0TS, 0))
	n.prepare(51, 0)
	require.False(t, n.ctx.abstaining(), "an intact consensus DB does not abstain at start")
	return n
}

// requireRuntimeAbstains checks that n, changed at the start of round 0 of
// height 51, signs nothing up to round 2 and signs again from round 3
func requireRuntimeAbstains(t *testing.T, n *rlNode) {
	require := require.New(t)
	keys, _ := roundLockKeys()
	_, propA := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], time.Unix(rlRound0TS, 0))
	res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
	require.Error(err)
	require.Contains(err.Error(), "runtime activation")
	require.Nil(res)
	for i, ts := range []int64{rlRound1TS, roundLockRound2TS} {
		n.setClock(time.Unix(ts, 0))
		n.prepare(51, uint32(i+1))
		require.True(n.ctx.abstaining(), "round %d", i+1)
	}
	n.setClock(time.Unix(statelostRound3TS, 0))
	n.prepare(51, 3)
	require.False(n.ctx.abstaining(), "signs again after the margin")
	res, err = n.ctx.NewProposalEndorsement(nil)
	require.NoError(err)
	require.NotNil(res)
}

// A stand-by node that is activated sits out the rounds its keys may have
// signed in on the node it replaces.
func TestRuntimeAbstentionOnActivate(t *testing.T) {
	n := newIntactNode(t, 1, WithStartupAbstention(true))
	require.NoError(t, n.ctx.Activate(true))
	require.False(t, n.ctx.abstaining(), "already active: nothing changes")
	require.NoError(t, n.ctx.Activate(false))
	require.False(t, n.ctx.abstaining(), "going stand-by does not abstain")
	require.NoError(t, n.ctx.Activate(true))
	requireRuntimeAbstains(t, n)
}

// A producer key moved in at runtime is treated the same way.
func TestRuntimeAbstentionOnKeyChange(t *testing.T) {
	require := require.New(t)
	keys, _ := roundLockKeys()

	n := newIntactNode(t, 1, WithStartupAbstention(true))
	require.NoError(n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[1]}))
	require.False(n.ctx.abstaining(), "the same key again")
	require.True(n.ctx.abstainUntil.IsZero())
	require.NoError(n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[2]}))
	requireRuntimeAbstains(t, n)

	// removing keys only does not abstain
	r := newIntactNode(t, 1, WithStartupAbstention(true))
	require.NoError(r.ctx.UpdateProducerKeys(nil))
	require.True(r.ctx.abstainUntil.IsZero())

	// a second delegate key: the others cannot form a quorum without this
	// node, so it does not sit out
	q := newIntactNode(t, 1, WithStartupAbstention(true))
	require.NoError(q.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[1], keys[2]}))
	require.False(q.ctx.abstainUntil.IsZero())
	require.False(q.ctx.abstaining())
}

// The cutoff is a time, not a height: the key's previous holder may have been
// ahead of this node's chain, so a later height whose round started before
// the cutoff is sat out as well.
func TestRuntimeAbstentionAnyHeight(t *testing.T) {
	require := require.New(t)
	n := newIntactNode(t, 1, WithStartupAbstention(true))
	require.NoError(n.ctx.Activate(false))
	require.NoError(n.ctx.Activate(true))
	until := n.ctx.abstainUntil
	require.Equal(time.Unix(rlRound0TS, 0).Add(runtimeMargin), until, "round 0 start + 2 rounds + clock skew")

	n.ctx.round.height = 52
	n.ctx.round.roundStartTime = until
	require.True(n.ctx.abstaining())
	n.ctx.round.roundStartTime = until.Add(time.Second)
	require.False(n.ctx.abstaining())
}

func TestRuntimeAbstentionNotApplied(t *testing.T) {
	for _, c := range []struct {
		name string
		opts []Option
	}{
		{"option off", nil},
		{"enforcement off", []Option{WithStartupAbstention(true), WithRoundLockEnforcement(false)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			keys, _ := roundLockKeys()
			n := newIntactNode(t, 1, c.opts...)
			require.NoError(t, n.ctx.Activate(false))
			require.NoError(t, n.ctx.Activate(true))
			require.NoError(t, n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[2]}))
			require.True(t, n.ctx.abstainUntil.IsZero())
			require.False(t, n.ctx.abstaining())
		})
	}
}

// The runtime cutoff is persisted: a restart before it, on a consensus DB
// whose older signing record is readable, still sits out.
func TestRuntimeAbstentionSurvivesRestart(t *testing.T) {
	for _, c := range []struct {
		name    string
		idx     int // the key that changes node
		trigger func(n *rlNode, keys []crypto.PrivateKey)
	}{
		{"stand-by activated", 1, func(n *rlNode, _ []crypto.PrivateKey) {
			require.NoError(t, n.ctx.Activate(false))
			require.NoError(t, n.ctx.Activate(true))
		}},
		{"producer key added", 2, func(n *rlNode, keys []crypto.PrivateKey) {
			require.NoError(t, n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[2]}))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			require := require.New(t)
			keys, delegates := roundLockKeys()
			round0 := time.Unix(rlRound0TS, 0)

			// the key's previous holder signs A in round 0 and stops
			old := newRLNode(t, identityset.PrivateKey(25), delegates, keys, c.idx)
			old.setClock(round0)
			old.prepare(51, 0)
			hashA, propA := mintProposal(t, old.cm, old.chain.TipHash(), keys[3], round0)
			res, err := old.ctx.NewProposalEndorsement(old.deliverProposal(propA))
			require.NoError(err)
			require.Equal(hashA[:], voteOf(t, res).BlockHash())

			// the new node: its consensus DB holds an older, readable record
			dbPath := filepath.Join(t.TempDir(), "consensus.db")
			putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))
			n := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 1, dbPath, WithStartupAbstention(true))
			n.setClock(round0)
			n.prepare(51, 0)
			c.trigger(n, keys)
			require.True(n.ctx.abstaining())
			require.NoError(n.ctx.Stop(context.Background()))

			// restart before the cutoff, configured with the key
			r := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, c.idx, dbPath, WithStartupAbstention(true))
			r.setClock(round0)
			r.prepare(51, 0)
			hashB, propB := mintProposal(t, r.cm, r.chain.TipHash(), keys[3], round0.Add(time.Second))
			require.NotEqual(hashA, hashB)
			res, err = r.ctx.NewProposalEndorsement(r.deliverProposal(propB))
			require.Error(err, "a restart inside the runtime cutoff must not sign B")
			require.Contains(err.Error(), "runtime activation")
			require.Nil(res)

			r.setClock(time.Unix(statelostRound3TS, 0))
			r.prepare(51, 3)
			require.False(r.ctx.abstaining(), "signs again after the cutoff")
		})
	}
}

// An unreadable runtime cutoff leaves the signing state unknown: the start
// abstains as the startup abstention does.
func TestRuntimeAbstentionUnreadableRecord(t *testing.T) {
	keys, delegates := roundLockKeys()
	dbPath := filepath.Join(t.TempDir(), "consensus.db")
	putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))
	putConsensusDB(t, dbPath, _runtimeAbstainKey, []byte{0xff})
	n := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 1, dbPath, WithStartupAbstention(true))
	requireAbstains(t, n)
}

func TestRuntimeAbstainSerialization(t *testing.T) {
	require := require.New(t)
	until := time.Unix(rlRound0TS, 123456789)
	got, err := deserializeRuntimeAbstain(serializeRuntimeAbstain(until))
	require.NoError(err)
	require.True(until.Equal(got))
	for _, bad := range [][]byte{nil, {0x02, 0, 0, 0, 0, 0, 0, 0, 0}, serializeRuntimeAbstain(until)[:5]} {
		_, err := deserializeRuntimeAbstain(bad)
		require.Error(err)
	}
}

// failingKV fails writes of the runtime abstention record while fail is set
type failingKV struct {
	db.KVStore
	fail bool
}

func (f *failingKV) Put(ns string, key, value []byte) error {
	if f.fail && bytes.Equal(key, _runtimeAbstainKey) {
		return errors.New("injected write failure")
	}
	return f.KVStore.Put(ns, key, value)
}

// failRuntimeAbstainWrites makes n's consensus DB fail writes of the runtime
// abstention record until the returned switch is turned off
func failRuntimeAbstainWrites(n *rlNode) *failingKV {
	f := &failingKV{KVStore: n.ctx.round.eManager.eManagerDB, fail: true}
	n.ctx.round.eManager.eManagerDB = f
	return f
}

func persistedRuntimeAbstain(t *testing.T, n *rlNode) time.Time {
	t.Helper()
	buf, err := n.ctx.round.eManager.eManagerDB.Get(_eManagerNS, _runtimeAbstainKey)
	require.NoError(t, err)
	until, err := deserializeRuntimeAbstain(buf)
	require.NoError(t, err)
	return until
}

// A cutoff that cannot be persisted fails the activation or key change, which
// leaves the node as it was; a retry of the same change persists it.
func TestRuntimeAbstentionWriteFailure(t *testing.T) {
	keys, delegates := roundLockKeys()
	for _, c := range []struct {
		name    string
		prepare func(t *testing.T, n *rlNode)
		change  func(n *rlNode) error
		check   func(t *testing.T, n *rlNode, applied bool)
	}{
		{"stand-by activated",
			func(t *testing.T, n *rlNode) { require.NoError(t, n.ctx.Activate(false)) },
			func(n *rlNode) error { return n.ctx.Activate(true) },
			func(t *testing.T, n *rlNode, applied bool) { require.Equal(t, applied, n.ctx.Active()) },
		},
		{"producer key added",
			func(*testing.T, *rlNode) {},
			func(n *rlNode) error { return n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[2]}) },
			func(t *testing.T, n *rlNode, applied bool) {
				want := keys[1]
				if applied {
					want = keys[2]
				}
				require.Equal(t, []string{want.PublicKey().Address().String()}, n.ctx.encodedAddrs)
				require.Len(t, n.ctx.priKeys, 1)
				require.Equal(t, want.PublicKey().Address().String(), n.ctx.priKeys[0].PublicKey().Address().String())
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			require := require.New(t)
			dbPath := filepath.Join(t.TempDir(), "consensus.db")
			putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))
			n := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 1, dbPath, WithStartupAbstention(true))
			n.setClock(time.Unix(rlRound0TS, 0))
			n.prepare(51, 0)
			c.prepare(t, n)
			f := failRuntimeAbstainWrites(n)

			err := c.change(n)
			require.ErrorContains(err, "injected write failure")
			c.check(t, n, false)
			require.True(n.ctx.abstainUntil.IsZero(), "no in-memory cutoff without a persisted one")
			require.True(n.ctx.round.eManager.RuntimeAbstainUntil().IsZero())
			_, err = n.ctx.round.eManager.eManagerDB.Get(_eManagerNS, _runtimeAbstainKey)
			require.ErrorIs(errors.Cause(err), db.ErrNotExist)

			// the same change again, once the DB accepts writes
			f.fail = false
			require.NoError(c.change(n))
			c.check(t, n, true)
			until := time.Unix(rlRound0TS, 0).Add(runtimeMargin)
			require.Equal(until, n.ctx.abstainUntil)
			require.Equal(until, persistedRuntimeAbstain(t, n))
			require.True(n.ctx.abstaining())
		})
	}
}

// A key added before Start has no endorsement manager to persist the cutoff
// in yet: Start persists it, and fails if it cannot.
func TestRuntimeAbstentionBeforeStart(t *testing.T) {
	require := require.New(t)
	keys, delegates := roundLockKeys()
	dbPath := filepath.Join(t.TempDir(), "consensus.db")
	putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))
	n := newUnstartedRLNode(t, identityset.PrivateKey(25), delegates, keys, 1, dbPath, WithStartupAbstention(true))
	n.setClock(time.Unix(rlRound0TS, 0))
	require.NoError(n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[2]}))
	until := n.ctx.abstainUntil
	require.False(until.IsZero())
	require.NoError(n.ctx.Start(context.Background()))
	t.Cleanup(func() { n.ctx.Stop(context.Background()) })
	require.Equal(until, persistedRuntimeAbstain(t, n))
}

// premintSpy records the pre-mints a node starts, without minting
type premintSpy struct {
	ChainManager
	minted chan string
}

type premintSpyFork struct {
	ForkChain
	minted chan string
}

func (s *premintSpy) Fork(h hash.Hash256) (ForkChain, error) {
	f, err := s.ChainManager.Fork(h)
	if err != nil {
		return nil, err
	}
	return &premintSpyFork{ForkChain: f, minted: s.minted}, nil
}

func (f *premintSpyFork) MintNewBlock(ts time.Time, pk crypto.PrivateKey, _ hash.Hash256) (*block.Block, error) {
	f.minted <- fmt.Sprintf("%d by %s", ts.Unix(), pk.PublicKey().Address())
	return nil, errors.New("spy does not mint")
}

// withPremint enables pre-mint on n and returns the channel its pre-mints are
// reported on
func withPremint(n *rlNode) chan string {
	minted := make(chan string, 16)
	n.ctx.disablePremint = false
	// the fixture's chain is pre-Bering, where the next height's rounds
	// need the commit time of the proposed block; post-Bering, as on
	// mainnet, they use its propose time, so the next proposer is known
	n.ctx.roundCalc.beringHeight = 0
	n.ctx.chain = &premintSpy{ChainManager: n.ctx.chain, minted: minted}
	return minted
}

func requirePremint(t *testing.T, minted chan string, want string) {
	t.Helper()
	select {
	case got := <-minted:
		require.Equal(t, want, got)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no pre-mint started", want)
	}
}

func requireNoPremint(t *testing.T, minted chan string) {
	t.Helper()
	select {
	case got := <-minted:
		require.FailNow(t, "pre-minted inside the abstention", got)
	case <-time.After(200 * time.Millisecond):
	}
}

// Pre-mint signs a block ahead of its round, so it must not run for a round
// the node sits out. Delegate 0 proposes the next round in every case below:
// round 1 of height 51, and round 0 of height 52.
func TestRuntimeAbstentionNoPremint(t *testing.T) {
	keys, delegates := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	self := keys[0].PublicKey().Address().String()

	t.Run("control: no abstention", func(t *testing.T) {
		require := require.New(t)
		n := newIntactNode(t, 0, WithStartupAbstention(true))
		minted := withPremint(n)
		_, propA := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], round0)
		_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
		require.NoError(err)
		requirePremint(t, minted, fmt.Sprintf("%d by %s", rlRound1TS, self))
	})

	t.Run("runtime activation", func(t *testing.T) {
		require := require.New(t)
		n := newIntactNode(t, 0, WithStartupAbstention(true))
		minted := withPremint(n)
		require.NoError(n.ctx.Activate(false))
		require.NoError(n.ctx.Activate(true))
		_, propA := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], round0)
		_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
		require.ErrorContains(err, "runtime activation")
		requireNoPremint(t, minted) // height 52, round 0
		_, err = n.ctx.NewProposalEndorsement(nil)
		require.ErrorContains(err, "runtime activation")
		requireNoPremint(t, minted) // height 51, round 1

		// past the cutoff the pre-mint runs again
		round3 := time.Unix(statelostRound3TS, 0)
		n.setClock(round3)
		n.prepare(51, 3)
		_, propC := mintProposal(t, n.cm, n.chain.TipHash(), keys[2], round3)
		_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(propC))
		require.NoError(err)
		requirePremint(t, minted, fmt.Sprintf("%d by %s", statelostRound3TS+20, self))
	})

	t.Run("quorum exception", func(t *testing.T) {
		// with a second delegate key the node signs, as the others lack a
		// quorum without it, but it does not pre-mint ahead of the cutoff
		require := require.New(t)
		n := newIntactNode(t, 0, WithStartupAbstention(true))
		minted := withPremint(n)
		require.NoError(n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[0], keys[2]}))
		require.False(n.ctx.abstaining())
		_, propA := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], round0)
		res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
		require.NoError(err)
		require.NotNil(res)
		requireNoPremint(t, minted)
	})

	t.Run("startup abstention", func(t *testing.T) {
		require := require.New(t)
		n := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 0,
			filepath.Join(t.TempDir(), "consensus.db"), WithStartupAbstention(true))
		minted := withPremint(n)
		n.setClock(round0)
		n.prepare(51, 0)
		require.True(n.ctx.abstaining())
		_, err := n.ctx.NewProposalEndorsement(nil)
		require.ErrorContains(err, "before this start are unknown")
		requireNoPremint(t, minted) // round 1 is sat out too
	})
}

// Inside the window nothing is signed, whatever peers send: a proposal with a
// polka, votes replayed from this node's own key, LOCK and COMMIT quorums. The
// quorum exception counts this node's configured keys among the round's
// delegates, never received votes.
func TestRuntimeAbstentionIgnoresPeerMessages(t *testing.T) {
	require := require.New(t)
	keys, _ := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	n := newIntactNode(t, 1, WithStartupAbstention(true))
	require.NoError(n.ctx.Activate(false))
	require.NoError(n.ctx.Activate(true))

	hashA, propA := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], round0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
	require.ErrorContains(err, "runtime activation")
	_, propB := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], round0.Add(time.Second))
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(propB))
	require.ErrorContains(err, "another proposal", "one proposal per round while sitting out")

	// a polka on A, including a vote of this node's key from its previous node
	for _, idx := range []int{0, 1, 2, 3} {
		res, err := n.ctx.NewLockEndorsement(rlEndorse(t, keys, idx, hashA[:], PROPOSAL, round0))
		if err == nil {
			require.Nil(res, "no LOCK signed")
			continue
		}
		require.ErrorContains(err, "runtime activation")
	}
	for _, idx := range []int{0, 1, 2, 3} {
		res, err := n.ctx.NewPreCommitEndorsement(rlEndorse(t, keys, idx, hashA[:], LOCK, round0))
		if err == nil {
			require.Nil(res, "no COMMIT signed")
			continue
		}
		require.ErrorContains(err, "runtime activation")
	}
	require.Nil(n.ctx.PreCommitEndorsement(), "the replayed vote of its own key is not counted as signed here")
	for _, topic := range []ConsensusVoteTopic{PROPOSAL, LOCK, COMMIT} {
		if v := n.ctx.round.eManager.SignedVote(topic); v != nil {
			require.NotEqual(uint64(51), v.height, "nothing signed at height 51 (%d)", topic)
		}
	}
}

// An unreadable cutoff sets a fresh cutoff across heights: block sync may move
// the tip before the first round, which clears the one-height startup
// abstention, but the rounds starting before the fresh cutoff are still sat
// out.
func TestRuntimeAbstentionUnreadableRecordAnyHeight(t *testing.T) {
	keys, delegates := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	// height 52 starts at rlRound1TS; the fresh cutoff is the margin later,
	// between the starts of its rounds 2 and 3
	h52Round := func(r int64) time.Time { return time.Unix(rlRound1TS+20*r, 0) }

	newUnreadable := func(t *testing.T, dbPath string, opts ...Option) *rlNode {
		putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))
		putConsensusDB(t, dbPath, _runtimeAbstainKey, []byte{0xff})
		n := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 1, dbPath, opts...)
		// block sync commits height 51 before the first round
		blk, err := n.cm.MintNewBlock(round0, keys[3], n.chain.TipHash())
		require.NoError(t, err)
		require.NoError(t, blk.Finalize(nil, round0))
		require.NoError(t, n.chain.CommitBlock(blk))
		n.setClock(h52Round(0))
		return n
	}

	t.Run("sits out across heights", func(t *testing.T) {
		require := require.New(t)
		dbPath := filepath.Join(t.TempDir(), "consensus.db")
		n := newUnreadable(t, dbPath, WithStartupAbstention(true))
		n.prepare(52, 0)
		require.Zero(n.ctx.abstainHeight, "the one-height startup abstention is gone")
		cutoff := h52Round(0).Add(runtimeMargin)
		require.Equal(cutoff, n.ctx.abstainUntil)
		require.Equal(cutoff, persistedRuntimeAbstain(t, n), "the fresh cutoff replaces the unreadable record")
		for r := int64(0); r <= 2; r++ {
			n.setClock(h52Round(r))
			n.prepare(52, uint32(r))
			require.True(n.ctx.abstaining(), "round %d", r)
			_, err := n.ctx.NewProposalEndorsement(nil)
			require.ErrorContains(err, "runtime activation")
		}
		n.setClock(h52Round(3))
		n.prepare(52, 3)
		require.False(n.ctx.abstaining())
		res, err := n.ctx.NewProposalEndorsement(nil)
		require.NoError(err)
		require.NotNil(res)
	})

	t.Run("fresh cutoff write fails", func(t *testing.T) {
		require := require.New(t)
		dbPath := filepath.Join(t.TempDir(), "consensus.db")
		n := newUnreadable(t, dbPath, WithStartupAbstention(true))
		failRuntimeAbstainWrites(n)
		n.prepare(52, 0)
		require.True(n.ctx.abstaining(), "the cutoff holds in memory")
		require.NoError(n.ctx.Stop(context.Background()))

		// the record is still unreadable, so the next start sets one again
		r := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 1, dbPath, WithStartupAbstention(true))
		require.True(r.ctx.round.eManager.RuntimeAbstainUnreadable())
		r.setClock(time.Unix(rlRound1TS, 0))
		r.prepare(51, 1)
		require.Equal(time.Unix(rlRound1TS, 0).Add(runtimeMargin), r.ctx.abstainUntil)
		require.True(r.ctx.abstaining())
	})

	t.Run("quorum exception kept", func(t *testing.T) {
		require := require.New(t)
		n := newUnreadable(t, filepath.Join(t.TempDir(), "consensus.db"), WithStartupAbstention(true))
		n.ctx.priKeys = []crypto.PrivateKey{keys[1], keys[2]}
		n.ctx.encodedAddrs = []string{delegates[1], delegates[2]}
		n.prepare(52, 0)
		require.False(n.ctx.abstainUntil.IsZero())
		require.False(n.ctx.abstaining(), "the others lack a quorum without this node")
	})

	t.Run("option off", func(t *testing.T) {
		require := require.New(t)
		n := newUnreadable(t, filepath.Join(t.TempDir(), "consensus.db"))
		n.prepare(52, 0)
		require.True(n.ctx.abstainUntil.IsZero())
		require.False(n.ctx.abstaining())
	})
}

// Concurrent activations of the same stand-by node take effect once, with one
// cutoff, and race with nothing that signs (run with -race). The FSM signs from
// a single goroutine; the activations come from the HA endpoint.
func TestRuntimeAbstentionConcurrentActivation(t *testing.T) {
	require := require.New(t)
	n := newIntactNode(t, 1, WithStartupAbstention(true))
	require.NoError(n.ctx.Activate(false))
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- n.ctx.Activate(true)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 8; i++ {
			if _, err := n.ctx.NewProposalEndorsement(nil); err != nil {
				errs <- err
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			require.ErrorContains(err, "runtime activation")
		}
	}
	require.True(n.ctx.Active())
	require.Equal(time.Unix(rlRound0TS, 0).Add(runtimeMargin), n.ctx.abstainUntil)
	require.Equal(time.Unix(rlRound0TS, 0).Add(runtimeMargin), persistedRuntimeAbstain(t, n))
	_, err := n.ctx.NewProposalEndorsement(nil)
	require.ErrorContains(err, "runtime activation")
}

// blockingPremint holds a pre-mint inside MintNewBlock, before anything is
// signed, until released, and then mints for real with the key it was given
type blockingPremint struct {
	ChainManager
	started chan struct{}
	release chan struct{}
	done    chan premintResult
}

type premintResult struct {
	blk *block.Block
	err error
}

type blockingPremintFork struct {
	ForkChain
	b *blockingPremint
}

func (b *blockingPremint) Fork(h hash.Hash256) (ForkChain, error) {
	f, err := b.ChainManager.Fork(h)
	if err != nil {
		return nil, err
	}
	return &blockingPremintFork{ForkChain: f, b: b}, nil
}

func (f *blockingPremintFork) MintNewBlock(ts time.Time, pk crypto.PrivateKey, prevHash hash.Hash256) (*block.Block, error) {
	f.b.started <- struct{}{}
	<-f.b.release
	blk, err := f.ForkChain.MintNewBlock(ts, pk, prevHash)
	f.b.done <- premintResult{blk, err}
	return blk, err
}

// A pre-mint already running when the node's signing state changes signs
// nothing after the change: it is checked again at each signature, under the
// same lock the change takes.
func TestRuntimeAbstentionPremintInFlight(t *testing.T) {
	keys, _ := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	for _, c := range []struct {
		name    string
		change  func(t *testing.T, n *rlNode)
		revoked bool
	}{
		{"no change", func(*testing.T, *rlNode) {}, false},
		{"same keys again", func(t *testing.T, n *rlNode) {
			require.NoError(t, n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[0]}))
		}, false},
		{"stand-by and activated again", func(t *testing.T, n *rlNode) {
			require.NoError(t, n.ctx.Activate(false))
			require.NoError(t, n.ctx.Activate(true))
		}, true},
		{"going stand-by", func(t *testing.T, n *rlNode) {
			require.NoError(t, n.ctx.Activate(false))
		}, true},
		{"key added", func(t *testing.T, n *rlNode) {
			require.NoError(t, n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[0], identityset.PrivateKey(20)}))
		}, true},
		{"key removed", func(t *testing.T, n *rlNode) {
			require.NoError(t, n.ctx.UpdateProducerKeys(nil))
		}, true},
		{"stop", func(t *testing.T, n *rlNode) {
			require.NoError(t, n.ctx.Stop(context.Background()))
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			require := require.New(t)
			n := newIntactNode(t, 0, WithStartupAbstention(true))
			withPremint(n) // pre-mint on, post-Bering round timing
			b := &blockingPremint{
				ChainManager: n.cm, // the real chain manager under the spy
				started:      make(chan struct{}, 1),
				release:      make(chan struct{}),
				done:         make(chan premintResult, 1),
			}
			n.ctx.chain = b
			_, propA := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], round0)
			_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propA))
			require.NoError(err)
			select {
			case <-b.started: // the pre-mint of height 52 passed its checks
			case <-time.After(5 * time.Second):
				require.FailNow("no pre-mint started")
			}

			c.change(t, n)
			close(b.release)
			var res premintResult
			select {
			case res = <-b.done:
			case <-time.After(30 * time.Second):
				require.FailNow("pre-mint did not finish")
			}
			if c.revoked {
				require.Error(res.err, "nothing signed after the change")
				require.Nil(res.blk)
				return
			}
			require.NoError(res.err)
			require.Equal(uint64(52), res.blk.Height())
			require.True(res.blk.VerifySignature())
		})
	}
}

// The cutoff covers every round the key's previous holder can have signed:
// with its clock up to _runtimeAbstainClockSkew ahead, its current round may
// start up to an interval after its clock, and it pre-mints the round after,
// so the furthest starts less than two intervals plus the skew after this
// node's now. That holds for the block intervals in use.
func TestRuntimeAbstentionMarginCoversPremintAndSkew(t *testing.T) {
	require := require.New(t)
	n := newIntactNode(t, 1, WithStartupAbstention(true))
	for _, interval := range []time.Duration{20 * time.Second, 10 * time.Second, 5 * time.Second, 2500 * time.Millisecond} {
		margin := _abstainRounds*interval + _runtimeAbstainClockSkew
		require.GreaterOrEqual(margin, 2*interval+_runtimeAbstainClockSkew, interval)
	}
	require.Equal(runtimeMargin, n.ctx.runtimeAbstainMargin(51))
}

// Two nodes, the previous holder's clock the assumed skew ahead and at the
// worst point: just past round 0's start plus the tolerated overtime, where
// its current round is round 1, starting an interval later, and it pre-mints
// round 2. It stops, its key moves to the other node, which sits out round 2
// and signs again from round 3. A margin of two intervals without the skew
// would let the other node sign round 2.
func TestRuntimeAbstentionPreviousHolderPremintedAhead(t *testing.T) {
	require := require.New(t)
	keys, delegates := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	oldNow := round0.Add(time.Second) // the fixture tolerates 1s overtime
	newNow := oldNow.Add(-_runtimeAbstainClockSkew)

	// the previous holder of key 1, round 2's proposer
	old := newIntactNode(t, 1, WithStartupAbstention(true))
	minted := withPremint(old)
	old.setClock(oldNow)
	old.prepare(51, 1)
	_, err := old.ctx.NewProposalEndorsement(nil)
	require.NoError(err)
	var target int64
	select {
	case got := <-minted:
		_, err := fmt.Sscanf(got, "%d by", &target)
		require.NoError(err)
	case <-time.After(5 * time.Second):
		require.FailNow("the previous holder did not pre-mint")
	}
	require.Equal(int64(roundLockRound2TS), target, "round 2, almost two intervals ahead of its clock")
	require.NoError(old.ctx.Stop(context.Background()))

	// the node key 1 moves to
	dbPath := filepath.Join(t.TempDir(), "consensus.db")
	putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))
	n := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 2, dbPath, WithStartupAbstention(true))
	n.setClock(newNow)
	n.prepare(51, 0)
	require.NoError(n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[1]}))
	require.False(time.Unix(target, 0).After(n.ctx.abstainUntil), "the pre-minted round is sat out")
	n.setClock(time.Unix(roundLockRound2TS, 0))
	n.prepare(51, 2)
	require.True(n.ctx.abstaining())
	res, err := n.ctx.Proposal()
	require.NoError(err)
	require.Nil(res, "no proposal of round 2 with the moved key")
	n.setClock(time.Unix(statelostRound3TS, 0))
	n.prepare(51, 3)
	require.False(n.ctx.abstaining(), "signs again after the cutoff")
}

// A well-formed cutoff further ahead than any this node can have set (a
// damaged record, or a clock far off) is replaced by a fresh one when the
// first round starts, instead of stopping the node for as long. One within
// the margin plus the skew, as after a clock set back, is kept.
func TestRuntimeAbstentionImplausibleRecord(t *testing.T) {
	keys, delegates := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	fresh := round0.Add(runtimeMargin)
	bound := fresh.Add(_runtimeAbstainClockSkew)
	for _, c := range []struct {
		name   string
		record []byte
		want   time.Time
	}{
		{"year 2262", []byte{0x01, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, fresh},
		{"just past the bound", serializeRuntimeAbstain(bound.Add(time.Nanosecond)), fresh},
		{"at the bound", serializeRuntimeAbstain(bound), bound},
		{"within the margin", serializeRuntimeAbstain(round0.Add(30 * time.Second)), round0.Add(30 * time.Second)},
		{"in the past", serializeRuntimeAbstain(round0.Add(-time.Hour)), round0.Add(-time.Hour)},
	} {
		t.Run(c.name, func(t *testing.T) {
			require := require.New(t)
			dbPath := filepath.Join(t.TempDir(), "consensus.db")
			putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))
			putConsensusDB(t, dbPath, _runtimeAbstainKey, c.record)
			n := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 1, dbPath, WithStartupAbstention(true))
			n.setClock(round0)
			n.prepare(51, 0)
			require.True(c.want.Equal(n.ctx.abstainUntil), "got %s", n.ctx.abstainUntil)
			if c.want.Equal(fresh) {
				require.Equal(fresh, persistedRuntimeAbstain(t, n), "the record is replaced")
				n.setClock(time.Unix(statelostRound3TS, 0))
				n.prepare(51, 3)
				require.False(n.ctx.abstaining(), "signs again after the fresh cutoff")
				// and a later change sets a cutoff from now, not from the record
				require.NoError(n.ctx.Activate(false))
				require.NoError(n.ctx.Activate(true))
				require.Equal(time.Unix(statelostRound3TS, 0).Add(runtimeMargin), n.ctx.abstainUntil)
			}
		})
	}
}

// A cutoff set before a restart whose clock was set back by up to the assumed
// skew is kept whole: the protection is not cut short.
func TestRuntimeAbstentionClockSetBack(t *testing.T) {
	require := require.New(t)
	keys, delegates := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	dbPath := filepath.Join(t.TempDir(), "consensus.db")
	putConsensusDB(t, dbPath, _signedVotesKey, signedVotesRecord(t))

	n := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 1, dbPath, WithStartupAbstention(true))
	n.setClock(round0)
	n.prepare(51, 0)
	require.NoError(n.ctx.Activate(false))
	require.NoError(n.ctx.Activate(true))
	until := n.ctx.abstainUntil
	require.NoError(n.ctx.Stop(context.Background()))

	r := newRLNodeWithDB(t, identityset.PrivateKey(25), delegates, keys, 1, dbPath, WithStartupAbstention(true))
	r.setClock(round0.Add(-_runtimeAbstainClockSkew))
	r.prepare(51, 0)
	require.Equal(until, r.ctx.abstainUntil)
	r.setClock(time.Unix(roundLockRound2TS, 0))
	r.prepare(51, 2)
	require.True(r.ctx.abstaining())
}
