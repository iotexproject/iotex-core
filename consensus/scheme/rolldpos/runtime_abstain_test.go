// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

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
	n.ctx.Activate(true)
	require.False(t, n.ctx.abstaining(), "already active: nothing changes")
	n.ctx.Activate(false)
	require.False(t, n.ctx.abstaining(), "going stand-by does not abstain")
	n.ctx.Activate(true)
	requireRuntimeAbstains(t, n)
}

// A producer key moved in at runtime is treated the same way.
func TestRuntimeAbstentionOnKeyChange(t *testing.T) {
	require := require.New(t)
	keys, _ := roundLockKeys()

	n := newIntactNode(t, 1, WithStartupAbstention(true))
	n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[1]})
	require.False(n.ctx.abstaining(), "the same key again")
	require.True(n.ctx.abstainUntil.IsZero())
	n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[2]})
	requireRuntimeAbstains(t, n)

	// removing keys only does not abstain
	r := newIntactNode(t, 1, WithStartupAbstention(true))
	r.ctx.UpdateProducerKeys(nil)
	require.True(r.ctx.abstainUntil.IsZero())

	// a second delegate key: the others cannot form a quorum without this
	// node, so it does not sit out
	q := newIntactNode(t, 1, WithStartupAbstention(true))
	q.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[1], keys[2]})
	require.False(q.ctx.abstainUntil.IsZero())
	require.False(q.ctx.abstaining())
}

// The cutoff is a time, not a height: the key's previous holder may have been
// ahead of this node's chain, so a later height whose round started before
// the cutoff is sat out as well.
func TestRuntimeAbstentionAnyHeight(t *testing.T) {
	require := require.New(t)
	n := newIntactNode(t, 1, WithStartupAbstention(true))
	n.ctx.Activate(false)
	n.ctx.Activate(true)
	until := n.ctx.abstainUntil
	require.Equal(time.Unix(roundLockRound2TS, 0), until, "round 0 start + 2 rounds")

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
			n.ctx.Activate(false)
			n.ctx.Activate(true)
			n.ctx.UpdateProducerKeys([]crypto.PrivateKey{keys[2]})
			require.True(t, n.ctx.abstainUntil.IsZero())
			require.False(t, n.ctx.abstaining())
		})
	}
}
