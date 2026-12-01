// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"context"
	"math/big"
	"testing"

	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestCandidateTransferGuard(t *testing.T) {
	var (
		owner, newOwner, endorser = identityset.Address(1), identityset.Address(2), identityset.Address(3)
		otherOwner                = identityset.Address(5)
		height                    = genesis.TestDefault().YapBlockHeight + 10
		bucketCfgs                = []*bucketConfig{
			// 0: the candidate's own self-stake bucket
			{owner, owner, "1200000000000000000000000", 91, true, true, nil, 0},
			// 1: a third party's bucket, endorsed for the candidate
			{owner, endorser, "1200000000000000000000000", 91, true, false, nil, endorsementNotExpireHeight},
		}
		candCfgs = []*candidateConfig{
			{owner, identityset.Address(7), owner, "test1"},
			{otherOwner, identityset.Address(8), otherOwner, "test2"},
		}
	)
	ctxWith := func(g genesis.Genesis, caller address.Address, h uint64) context.Context {
		ctx := protocol.WithActionCtx(context.Background(), protocol.ActionCtx{Caller: caller, GasPrice: big.NewInt(0)})
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: h})
		ctx = genesis.WithGenesisContext(ctx, g)
		return protocol.WithFeatureCtx(protocol.WithFeatureWithHeightCtx(ctx))
	}
	ctxAt := func(caller address.Address, h uint64) context.Context {
		return ctxWith(genesis.TestDefault(), caller, h)
	}
	transferElpTo := func(t *testing.T, to address.Address) (*action.CandidateTransferOwnership, action.Envelope) {
		act, err := action.NewCandidateTransferOwnership(to.String(), nil)
		require.NoError(t, err)
		return act, (&action.EnvelopeBuilder{}).SetGasLimit(100000).SetGasPrice(big.NewInt(0)).SetAction(act).Build()
	}
	transferElp := func(t *testing.T) (*action.CandidateTransferOwnership, action.Envelope) {
		return transferElpTo(t, newOwner)
	}
	// setup builds the state, applies edit to the candidate and commits it.
	setup := func(t *testing.T, guard uint64, edit func(*Candidate)) (*Protocol, protocol.StateManager) {
		sm, p, _, _ := initTestStateWithHeight(t, gomock.NewController(t), bucketCfgs, candCfgs, height)
		WithCandidateTransferGuardHeight(guard)(p)
		ctx := ctxAt(owner, height)
		require.False(t, protocol.MustGetFeatureCtx(ctx).NoCandidateExitQueue)
		if edit != nil {
			csm, err := NewCandidateStateManagerWithContext(ctx, sm)
			require.NoError(t, err)
			cand := csm.GetByOwner(owner)
			edit(cand)
			require.NoError(t, csm.Upsert(cand))
			require.NoError(t, csm.Commit(ctx))
		}
		return p, sm
	}
	noBucket := func(c *Candidate) {
		c.SelfStakeBucketIdx, c.SelfStake = candidateNoSelfStakeBucketIndex, big.NewInt(0)
	}
	// releases reports whether the handler, run on the same state, takes a
	// live bucket off the candidate.
	releases := func(t *testing.T, p *Protocol, sm protocol.StateManager) bool {
		ctx := ctxAt(owner, height)
		csm, err := NewCandidateStateManagerWithContext(ctx, sm)
		require.NoError(t, err)
		before := csm.GetByOwner(owner)
		_, bucketErr := csm.NativeBucket(before.SelfStakeBucketIdx)
		live := before.isSelfStakeBucketSettled() && bucketErr == nil
		act, _ := transferElp(t)
		_, _, err = p.handleCandidateTransferOwnership(ctx, act, csm)
		require.NoError(t, err)
		return live && !csm.GetByOwner(newOwner).isSelfStakeBucketSettled()
	}

	for _, tc := range []struct {
		name   string
		edit   func(*Candidate)
		reject bool
	}{
		{"own self-stake bucket", nil, true},
		{"endorsed bucket", func(c *Candidate) { c.SelfStakeBucketIdx = 1 }, false},
		{"no self-stake bucket", noBucket, false},
		{"self-stake bucket already withdrawn", func(c *Candidate) { c.SelfStakeBucketIdx = 99 }, false},
	} {
		t.Run(tc.name+" matches the handler", func(t *testing.T) {
			p, sm := setup(t, height, tc.edit)
			_, elp := transferElp(t)
			err := p.Validate(ctxAt(owner, height), elp, sm)
			if tc.reject {
				require.ErrorIs(t, err, action.ErrInvalidAct)
				require.ErrorContains(t, err, ErrCandidateTransferGuarded.Error())
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.reject, releases(t, p, sm))
		})
	}

	t.Run("pending exit with a bucket", func(t *testing.T) {
		p, sm := setup(t, height, func(c *Candidate) { c.DeactivatedAt = candidateExitRequested })
		_, elp := transferElp(t)
		require.ErrorIs(t, p.Validate(ctxAt(owner, height), elp, sm), action.ErrInvalidAct)
	})

	t.Run("pending exit without a bucket", func(t *testing.T) {
		p, sm := setup(t, height, func(c *Candidate) {
			noBucket(c)
			c.DeactivatedAt = candidateExitRequested
		})
		_, elp := transferElp(t)
		require.ErrorIs(t, p.Validate(ctxAt(owner, height), elp, sm), action.ErrInvalidAct)
	})

	t.Run("caller is not a candidate", func(t *testing.T) {
		p, sm := setup(t, height, nil)
		_, elp := transferElp(t)
		require.NoError(t, p.Validate(ctxAt(identityset.Address(4), height), elp, sm))
	})

	t.Run("below the guard height", func(t *testing.T) {
		p, sm := setup(t, height+1, nil)
		_, elp := transferElp(t)
		require.NoError(t, p.Validate(ctxAt(owner, height), elp, sm))
		require.ErrorIs(t, p.Validate(ctxAt(owner, height+1), elp, sm), action.ErrInvalidAct)
	})

	// handOver gives the other candidate to movedOwner, as an ownership
	// transfer does: otherOwner stays its identifier only.
	movedOwner := identityset.Address(6)
	handOver := func(t *testing.T, sm protocol.StateManager) {
		ctx := ctxAt(otherOwner, height)
		csm, err := NewCandidateStateManagerWithContext(ctx, sm)
		require.NoError(t, err)
		c := csm.GetByOwner(otherOwner)
		c.Identifier, c.Owner = otherOwner, movedOwner
		require.NoError(t, csm.Upsert(c))
		require.NoError(t, csm.Commit(ctx))
	}

	// A transfer the handler fails keeps its failure receipt: the guard must
	// not turn it into an invalid block. The last two cases each hit only one
	// of the handler's two candidate lookups (by owner, by identifier).
	for _, to := range []struct {
		name string
		addr address.Address
		prep func(*testing.T, protocol.StateManager)
	}{
		{"to the current owner", owner, nil},
		{"to another candidate's owner", otherOwner, nil},
		{"to the owner of a candidate with another identifier", movedOwner, handOver},
		{"to another candidate's identifier (former owner)", otherOwner, handOver},
	} {
		t.Run("transfer "+to.name+" is left to the handler", func(t *testing.T) {
			p, sm := setup(t, height, func(c *Candidate) { c.DeactivatedAt = candidateExitRequested })
			if to.prep != nil {
				to.prep(t, sm)
			}
			act, elp := transferElpTo(t, to.addr)
			require.NoError(t, p.Validate(ctxAt(owner, height), elp, sm))
			csm, err := NewCandidateStateManagerWithContext(ctxAt(owner, height), sm)
			require.NoError(t, err)
			_, _, err = p.handleCandidateTransferOwnership(ctxAt(owner, height), act, csm)
			require.Error(t, err)
		})
	}

	t.Run("legacy validation order", func(t *testing.T) {
		g := genesis.TestDefault()
		g.VanuatuBlockHeight = height + 1
		ctx := ctxWith(g, owner, height)
		require.False(t, protocol.MustGetFeatureCtx(ctx).CorrectValidationOrder)
		p, sm := setup(t, height, nil)
		_, elp := transferElp(t)
		require.NoError(t, p.Validate(ctx, elp, sm))
	})

	// sameBlockHandOver has owner transfer the candidate, which has no
	// self-stake bucket, to newOwner, and newOwner bind bucket 0, without
	// committing: both stay in the block being built, as in a block that
	// carries them before the transfer under test.
	sameBlockHandOver := func(t *testing.T) (*Protocol, protocol.StateManager, CandidateStateManager) {
		p, sm := setup(t, height, noBucket)
		ctx := ctxAt(owner, height)
		csm, err := NewCandidateStateManagerWithContext(ctx, sm)
		require.NoError(t, err)
		act, _ := transferElp(t)
		_, _, err = p.handleCandidateTransferOwnership(ctx, act, csm)
		require.NoError(t, err)
		c := csm.GetByOwner(newOwner)
		require.NotNil(t, c)
		c.SelfStakeBucketIdx = 0
		c.SelfStake, _ = new(big.Int).SetString("1200000000000000000000000", 10)
		require.NoError(t, csm.Upsert(c))
		return p, sm, csm
	}
	thirdOwner := identityset.Address(4)

	// The lookup by owner still finds the candidate under its former owner,
	// as it was at the start of the block.
	t.Run("former owner replaced earlier in the block", func(t *testing.T) {
		p, sm, csm := sameBlockHandOver(t)
		ctx := ctxAt(owner, height)
		act, elp := transferElpTo(t, thirdOwner)
		err := p.Validate(ctx, elp, sm)
		require.ErrorIs(t, err, action.ErrInvalidAct)
		require.ErrorContains(t, err, ErrCandidateTransferStaleOwner.Error())

		WithCandidateTransferGuardHeight(0)(p)
		require.NoError(t, p.Validate(ctx, elp, sm))
		// the outcome the guard refuses
		_, _, err = p.handleCandidateTransferOwnership(ctx, act, csm)
		require.NoError(t, err)
		got := csm.GetByIdentifier(owner)
		require.NotNil(t, got)
		require.Equal(t, thirdOwner.String(), got.Owner.String())
		require.False(t, got.isSelfStakeBucketSettled())
	})

	t.Run("current owner after a hand-over earlier in the block", func(t *testing.T) {
		p, sm, _ := sameBlockHandOver(t)
		_, elp := transferElpTo(t, thirdOwner)
		err := p.Validate(ctxAt(newOwner, height), elp, sm)
		require.ErrorIs(t, err, action.ErrInvalidAct)
		require.ErrorContains(t, err, ErrCandidateTransferGuarded.Error())
	})

	t.Run("guard off", func(t *testing.T) {
		p, sm := setup(t, 0, nil)
		_, elp := transferElp(t)
		require.NoError(t, p.Validate(ctxAt(owner, height), elp, sm))
	})
}
