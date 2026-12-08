// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

// _sbBucket is the bucket the voter creates in these tests (0..2 exist)
const _sbBucket = uint64(3)

type stakingPayload interface {
	action.Action
	IntrinsicGas() (uint64, error)
	SanityCheck() error
	FillAction(*iotextypes.ActionCore)
}

func (c *capChain) voterAct(nonce uint64, act stakingPayload) *action.SealedEnvelope {
	return c.sign(_ccVoter, env(nonce, 1).SetAction(act).Build())
}

func sameBlockStakeAndUnstakes(t *testing.T, c *capChain, unstakes int) []*action.SealedEnvelope {
	stake, err := action.NewCreateStake("cand1", unit.ConvertIotxToRau(10000).String(), 0, false, nil)
	require.NoError(t, err)
	nonce := c.pendingNonce(25)
	acts := []*action.SealedEnvelope{c.voterAct(nonce, stake)}
	for i := 0; i < unstakes; i++ {
		acts = append(acts, c.voterAct(nonce+1+uint64(i), action.NewUnstake(_sbBucket, nil)))
	}
	return acts
}

// TestMint_SameBlockUnstake checks that a producer does not put a same-block
// stake and unstake of a native bucket in its blocks, and holds later
// actions on such a bucket back.
func TestMint_SameBlockUnstake(t *testing.T) {
	t.Run("a block from a producer without the check", func(t *testing.T) {
		r := require.New(t)
		c := newCapChain(t)
		before, _, _ := c.votes()
		acts := sameBlockStakeAndUnstakes(t, c, 2)
		receipts := c.commit(c.unpatchedBlock(acts...))
		for _, selp := range acts {
			r.EqualValues(iotextypes.ReceiptStatus_Success, receipts[hashOf(t, selp)].Status)
		}
		after, _, _ := c.votes()
		r.Equal(-1, after.Cmp(before), "the candidate's votes after the block")

		// later actions on that bucket are left out
		deposit, err := action.NewDepositToStake(_sbBucket, unit.ConvertIotxToRau(1).String(), nil)
		r.NoError(err)
		change := action.NewChangeCandidate("cand2", _sbBucket, nil)
		nonce := c.pendingNonce(25)
		for _, act := range []stakingPayload{action.NewUnstake(_sbBucket, nil), deposit, change} {
			skipped := skipCount(t, staking.SameBlockUnstakedBucket, typeName(act))
			blk, _ := c.mintAndCommit(map[string][]*action.SealedEnvelope{_ccVoter.String(): {c.voterAct(nonce, act)}})
			r.Empty(blockHashes(t, blk))
			r.Equal(skipped+1, skipCount(t, staking.SameBlockUnstakedBucket, typeName(act)))
		}
	})

	t.Run("the unstake waits for the next block and counts once", func(t *testing.T) {
		r := require.New(t)
		c := newCapChain(t)
		before, _, _ := c.votes()
		acts := sameBlockStakeAndUnstakes(t, c, 2)
		pending := map[string][]*action.SealedEnvelope{_ccVoter.String(): acts}

		skipped := skipCount(t, staking.SameBlockUnstake, "Unstake")
		blk, receipts := c.mintAndCommit(pending)
		r.Equal([]hash.Hash256{hashOf(t, acts[0])}, blockHashes(t, blk))
		r.EqualValues(iotextypes.ReceiptStatus_Success, receipts[hashOf(t, acts[0])].Status)
		r.Equal(skipped+1, skipCount(t, staking.SameBlockUnstake, "Unstake"))
		staked, _, _ := c.votes()
		r.Equal(1, staked.Cmp(before))

		pending[_ccVoter.String()] = acts[1:]
		blk, receipts = c.mintAndCommit(pending)
		r.Equal([]hash.Hash256{hashOf(t, acts[1]), hashOf(t, acts[2])}, blockHashes(t, blk))
		r.EqualValues(iotextypes.ReceiptStatus_Success, receipts[hashOf(t, acts[1])].Status)
		r.NotEqualValues(iotextypes.ReceiptStatus_Success, receipts[hashOf(t, acts[2])].Status, "a second unstake is refused")
		after, _, _ := c.votes()
		r.Zero(after.Cmp(before), "the votes go back to where they were")
	})
}

func typeName(act action.Action) string {
	switch act.(type) {
	case *action.Unstake:
		return "Unstake"
	case *action.DepositToStake:
		return "DepositToStake"
	case *action.ChangeCandidate:
		return "ChangeCandidate"
	}
	return "unknown"
}
