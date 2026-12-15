// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"math"
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestValidateCandidateTransferByReplacedOwner has a producer without the
// mint-time hold-back put [A transfers cand1 to B, B binds its own bucket,
// A transfers cand1 to C] into one block. cand1 had no self-stake bucket at
// the start of the block. A validator with the ownership-transfer guard
// rejects the block; one without it accepts the block.
func TestValidateCandidateTransferByReplacedOwner(t *testing.T) {
	r := require.New(t)
	cfg := capConfig()
	c := &capChain{
		t:         t,
		cfg:       cfg,
		proposer:  newCapFactory(t, cfg),
		validator: newCapFactory(t, cfg),
	}
	guarded := newCapFactory(t, cfg, staking.WithCandidateTransferGuardHeight(1))
	var (
		owner     = _ccOwner
		newOwner  = _ccNewOwner
		lastOwner = identityset.Address(28)
		selfStake = unit.ConvertIotxToRau(1200000).String()
	)
	// copyOf returns blk as a peer receives it.
	copyOf := func(blk *block.Block) *block.Block {
		cp, err := (&block.Deserializer{}).SetEvmNetworkID(cfg.Chain.EVMNetworkID).FromBlockProto(blk.ConvertToBlockPb())
		r.NoError(err)
		return cp
	}
	// step mints pending, commits it on the proposer and the validator, and
	// has the guarded validator validate and commit it too.
	step := func(pending map[string][]*action.SealedEnvelope) {
		ctx := c.ctx()
		blk, receipts := c.mintAndCommit(pending)
		r.Len(blockHashes(t, blk), len(pending))
		for _, receipt := range receipts {
			r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
		}
		gblk := copyOf(blk)
		r.NoError(guarded.Validate(ctx, gblk))
		r.NoError(guarded.PutBlock(ctx, gblk))
	}

	// cand1 is registered without a self-stake bucket
	reg, err := action.NewCandidateRegister("cand1", _ccOperator.String(), owner.String(), owner.String(), "0", 0, false, nil)
	r.NoError(err)
	step(map[string][]*action.SealedEnvelope{
		owner.String(): {c.sign(owner, env(0, 1).SetAction(reg).Build())},
	})
	r.EqualValues(uint64(math.MaxUint64), c.candidates(c.validator).GetCandidateByOwner(owner).SelfStakeBucketIdx)
	// newOwner stakes its own bucket for cand1
	stake, err := action.NewCreateStake("cand1", selfStake, 0, false, nil)
	r.NoError(err)
	step(map[string][]*action.SealedEnvelope{
		newOwner.String(): {c.sign(newOwner, env(0, 1).SetAction(stake).Build())},
	})
	csr := c.candidates(c.validator)
	var bucket uint64 = math.MaxUint64
	for i := uint64(0); i < 4; i++ {
		if b, err := csr.NativeBucket(i); err == nil && b.Owner.String() == newOwner.String() {
			bucket = i
		}
	}
	r.NotEqual(uint64(math.MaxUint64), bucket)

	toNew, err := action.NewCandidateTransferOwnership(newOwner.String(), nil)
	r.NoError(err)
	toLast, err := action.NewCandidateTransferOwnership(lastOwner.String(), nil)
	r.NoError(err)
	acts := []*action.SealedEnvelope{
		c.sign(owner, env(1, 1).SetAction(toNew).Build()),
		c.sign(newOwner, env(1, 1).SetAction(action.NewCandidateActivate(bucket)).Build()),
		c.sign(owner, env(2, 1).SetAction(toLast).Build()),
	}
	ctx := c.ctx()
	blk := c.unpatchedBlock(acts...)

	err = guarded.Validate(ctx, copyOf(blk))
	r.ErrorIs(err, action.ErrInvalidAct)
	r.ErrorContains(err, staking.ErrCandidateTransferStaleOwner.Error())

	// without the guard the block is valid
	receipts := c.commit(blk)
	requireSuccess(t, receipts, acts...)
	cand := c.candidates(c.validator).GetByIdentifier(owner)
	r.NotNil(cand)
	r.Equal(lastOwner.String(), cand.Owner.String())
	r.EqualValues(uint64(math.MaxUint64), cand.SelfStakeBucketIdx)
}

// TestMintHoldsBackSecondTransferByFormerOwner has the owner of cand1, which
// has no self-stake bucket, queue two ownership transfers and a payment. Both
// transfers pass admission against the committed state. The guarded producer
// puts the first into the block and holds the rest of the owner's queue for
// the next block, where the second transfer fails with a receipt and the
// payment goes through. The guard must not refuse the second transfer during
// mint, which would evict the owner's whole queue (the mock pool fails the
// test on any eviction).
func TestMintHoldsBackSecondTransferByFormerOwner(t *testing.T) {
	r := require.New(t)
	cfg := capConfig()
	guard := staking.WithCandidateTransferGuardHeight(1)
	c := &capChain{
		t:         t,
		cfg:       cfg,
		proposer:  newCapFactory(t, cfg, guard),
		validator: newCapFactory(t, cfg, guard),
	}
	owner, newOwner, lastOwner := _ccOwner, _ccNewOwner, identityset.Address(28)
	reg, err := action.NewCandidateRegister("cand1", _ccOperator.String(), owner.String(), owner.String(), "0", 0, false, nil)
	r.NoError(err)
	register := c.sign(owner, env(0, 1).SetAction(reg).Build())
	blk, receipts := c.mintAndCommit(map[string][]*action.SealedEnvelope{
		owner.String(): {register},
	})
	r.Equal([]hash.Hash256{hashOf(t, register)}, blockHashes(t, blk))
	requireSuccess(t, receipts, register)

	toNew, err := action.NewCandidateTransferOwnership(newOwner.String(), nil)
	r.NoError(err)
	toLast, err := action.NewCandidateTransferOwnership(lastOwner.String(), nil)
	r.NoError(err)
	first := c.sign(owner, env(1, 1).SetAction(toNew).Build())
	second := c.sign(owner, env(2, 1).SetAction(toLast).Build())
	pay := c.sign(owner, env(3, 1).SetAction(action.NewTransfer(big.NewInt(1), newOwner.String(), nil)).Build())

	blk, receipts = c.mintAndCommit(map[string][]*action.SealedEnvelope{
		owner.String(): {first, second, pay},
	})
	r.Equal([]hash.Hash256{hashOf(t, first)}, blockHashes(t, blk))
	requireSuccess(t, receipts, first)

	blk, receipts = c.mintAndCommit(map[string][]*action.SealedEnvelope{
		owner.String(): {second, pay},
	})
	r.Equal([]hash.Hash256{hashOf(t, second), hashOf(t, pay)}, blockHashes(t, blk))
	r.EqualValues(iotextypes.ReceiptStatus_ErrCandidateNotExist, receipts[hashOf(t, second)].Status)
	requireSuccess(t, receipts, pay)
	r.Equal(newOwner.String(), c.candidates(c.validator).GetByIdentifier(owner).Owner.String())
}
