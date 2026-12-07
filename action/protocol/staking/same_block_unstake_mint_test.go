// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil/testdb"
)

func TestMintSameBlockUnstakeRisk(t *testing.T) {
	r := require.New(t)
	sm := testdb.NewMockStateManager(gomock.NewController(t))
	csm := newCandidateStateManager(sm)
	_, err := sm.PutState(&totalBucketCount{count: 0}, protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(TotalBucketKey))
	r.NoError(err)

	now := time.Unix(1_800_000_000, 0).UTC()
	owner, other := identityset.Address(1), identityset.Address(2)
	put := func(stake, unstake time.Time, duration time.Duration, autoStake bool) uint64 {
		vb := NewVoteBucket(identityset.Address(3), owner, big.NewInt(100), 0, stake, autoStake)
		vb.StakedDuration = duration
		vb.UnstakeStartTime = unstake
		idx, err := csm.putBucket(vb)
		r.NoError(err)
		return idx
	}
	epoch := time.Unix(0, 0).UTC()
	fresh := put(now, epoch, 0, false)
	// staked before Greenland, unstaked, then restaked in this block: the old
	// unstake time stays and is earlier than the stake time
	legacy := put(now, now.Add(-time.Hour), 0, false)
	damaged := put(now.Add(-time.Hour), now.Add(-time.Hour), 0, false)
	older := put(now.Add(-time.Hour), epoch, 0, false)
	immature := put(now, epoch, 24*time.Hour, false) // durations are kept in days
	auto := put(now, epoch, 0, true)
	unstaked := put(now.Add(-2*time.Hour), now.Add(-time.Hour), 0, false)

	deposit, err := action.NewDepositToStake(damaged, "1", nil)
	r.NoError(err)
	for _, tc := range []struct {
		name   string
		caller int
		act    action.Action
		want   string
	}{
		{"unstake of a bucket staked in this block", 1, action.NewUnstake(fresh, nil), SameBlockUnstake},
		{"unstake of a bucket restaked in this block over an old unstake", 1, action.NewUnstake(legacy, nil), SameBlockUnstake},
		{"unstake by someone else fails as usual", 2, action.NewUnstake(fresh, nil), ""},
		{"unstake of an older bucket", 1, action.NewUnstake(older, nil), ""},
		{"unstake of an immature bucket fails as usual", 1, action.NewUnstake(immature, nil), ""},
		{"unstake of an auto-staked bucket fails as usual", 1, action.NewUnstake(auto, nil), ""},
		{"unstake of an unstaked bucket fails as usual", 1, action.NewUnstake(unstaked, nil), ""},
		{"unstake of a damaged bucket", 1, action.NewUnstake(damaged, nil), SameBlockUnstakedBucket},
		{"deposit to a damaged bucket", 2, deposit, SameBlockUnstakedBucket},
		{"change candidate of a damaged bucket", 1, action.NewChangeCandidate("c", damaged, nil), SameBlockUnstakedBucket},
		{"restake of a damaged bucket", 1, action.NewRestake(damaged, 0, false, nil), SameBlockUnstakedBucket},
		{"missing bucket", 1, action.NewUnstake(1000, nil), ""},
		{"other actions", 1, action.NewTransfer(big.NewInt(1), other.String(), nil), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MintSameBlockUnstakeRisk(sm, identityset.Address(tc.caller), tc.act, now)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
