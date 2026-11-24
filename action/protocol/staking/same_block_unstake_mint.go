// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"time"

	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/state"
)

// Reasons MintSameBlockUnstakeRisk returns.
const (
	// SameBlockUnstake is an Unstake that would go through on a native bucket
	// staked or restaked at the time of the block being built: it runs
	// correctly in a later block.
	SameBlockUnstake = "same_block_unstake"
	// SameBlockUnstakedBucket is an action on a native bucket an earlier
	// same-block Unstake left with equal stake and unstake times.
	SameBlockUnstakedBucket = "same_block_unstaked_bucket"
)

// MintSameBlockUnstakeRisk reports why a block producer leaves act out of the
// block it builds at blockTime, or "" when it does not.
//
// A native bucket staked or restaked and then unstaked in the same block is
// held back to a later block by producers, together with later actions on
// that bucket; validation is unchanged, so blocks from other producers are
// still accepted.
func MintSameBlockUnstakeRisk(sr protocol.StateReader, caller address.Address, act action.Action, blockTime time.Time) (string, error) {
	var (
		index     uint64
		isUnstake bool
	)
	switch act := act.(type) {
	case *action.Unstake:
		index, isUnstake = act.BucketIndex(), true
	case *action.ChangeCandidate:
		index = act.BucketIndex()
	case *action.DepositToStake:
		index = act.BucketIndex()
	case *action.Restake:
		index = act.BucketIndex()
	case *action.MigrateStake:
		index = act.BucketIndex()
	default:
		return "", nil
	}
	bucket, err := newCandidateStateReader(sr).NativeBucket(index)
	switch {
	case errors.Cause(err) == state.ErrStateNotExist:
		// the handler fails it as usual
		return "", nil
	case err != nil:
		return "", err
	}
	if !bucket.isNative() {
		return "", nil
	}
	// an earlier same-block unstake set the unstake time equal to the stake
	// time (a bucket restaked after an old unstake keeps an earlier one)
	unstakeSet := !bucket.UnstakeStartTime.IsZero() && !bucket.UnstakeStartTime.Equal(time.Unix(0, 0))
	if unstakeSet && bucket.UnstakeStartTime.Equal(bucket.StakeStartTime) {
		return SameBlockUnstakedBucket, nil
	}
	// only an unstake that would go through leaves the bucket that way: one
	// by someone other than the owner, on an auto-staked, unstaked or not yet
	// mature bucket fails as usual
	if isUnstake && caller != nil && address.Equal(bucket.Owner, caller) && !bucket.isUnstaked() &&
		bucket.StakeStartTime.Equal(blockTime.UTC()) && !bucket.AutoStake &&
		!blockTime.Before(bucket.StakeStartTime.Add(bucket.StakedDuration)) {
		return SameBlockUnstake, nil
	}
	return "", nil
}
