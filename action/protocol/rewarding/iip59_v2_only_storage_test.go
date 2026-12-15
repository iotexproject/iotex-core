// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rewarding

import (
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// putLegacySlotAccount stores an ordinary Account at the address a V1
// rewarding read of key would resolve to, Hash160b(keyPrefix || key).
func putLegacySlotAccount(
	t *testing.T,
	sm protocol.StateManager,
	p *Protocol,
	key []byte,
) address.Address {
	t.Helper()
	r := require.New(t)

	orgKey := append(append([]byte{}, p.keyPrefix...), key...)
	slot := hash.Hash160b(orgKey)
	addr, err := address.FromBytes(slot[:])
	r.NoError(err)

	acct, err := state.NewAccount()
	r.NoError(err)
	r.NoError(acct.AddBalance(big.NewInt(1)))
	r.NoError(accountutil.StoreAccount(sm, addr, acct))

	// Precondition: the record really does sit where the V1 rewarding path
	// looks. Without this the test could pass because the fixture missed the
	// slot rather than because the read path ignores it.
	_, err = p.stateV1(sm, key, &state.Account{})
	r.NoError(err, "fixture must land on the V1 rewarding slot for key %q", key)
	return addr
}

func requireLegacySlotAccountUntouched(
	t *testing.T,
	sm protocol.StateManager,
	addr address.Address,
) {
	t.Helper()
	r := require.New(t)
	acct, err := accountutil.Recorded(sm, addr)
	r.NoError(err, "the slot account must still exist")
	r.Zero(acct.Balance.Cmp(big.NewInt(1)), "the slot account must be unchanged")
}

// TestIIP59KeysV2Only checks that IIP-59 reads, writes and deletes use only
// the V2 rewarding namespace and ignore an Account at the V1 slot of the key.
func TestIIP59KeysV2Only(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, _, candAddr := newVoterRewardCtx(t, true)

	featureCtx := protocol.MustGetFeatureCtx(ctx)
	r.False(featureCtx.NoVoterRewardDistribution, "fixture must be post-Zanzibar")
	r.True(featureCtx.UseV2Storage, "fixture must be post-Greenland")

	voter := identityset.Address(8)
	planAddr := putLegacySlotAccount(t, sm, p, state.VoterRewardDistributionPlanKey)
	progressAddr := putLegacySlotAccount(t, sm, p, state.VoterRewardDistributionProgressKey)
	poolAddr := putLegacySlotAccount(t, sm, p, pendingBlockRewardPoolKey(candAddr.Bytes()))
	destinationAddr := putLegacySlotAccount(t, sm, p, voterRewardDestinationKey(voter))
	slotAccounts := []address.Address{planAddr, progressAddr, poolAddr, destinationAddr}

	// Plan/progress: no distribution exists, and the read says so.
	distribution, err := p.readVoterRewardDistributionState(ctx, sm)
	r.NoError(err)
	r.Nil(distribution, "an Account at the legacy slot is not a distribution plan")

	// The block-building path.
	grants, err := p.CreatePostSystemActions(ctx, sm)
	r.NoError(err)
	r.Len(grants, 1, "only the block reward grant; there is no distribution to continue")
	grant, ok := grants[0].Action().(*action.GrantReward)
	r.True(ok)
	r.Equal(action.BlockReward, grant.RewardType())

	// Pending pool: absent means zero, not "decode this Account as a pool".
	pool, err := p.readPendingBlockRewardPool(ctx, sm, candAddr.Bytes())
	r.NoError(err)
	r.Zero(pool.Sign())

	// Voter reward destination: absent means the voter is paid directly.
	destination, err := p.readVoterRewardDestination(ctx, sm, voter)
	r.NoError(err)
	r.Nil(destination)
	effective, err := p.effectiveVoterRewardDestination(ctx, sm, voter)
	r.NoError(err)
	r.True(address.Equal(voter, effective))

	// Writes land in V2 and read back from V2, alongside the colliding Accounts.
	r.NoError(p.creditPendingBlockRewardPool(ctx, sm, candAddr.Bytes(), big.NewInt(100)))
	pool, err = p.readPendingBlockRewardPool(ctx, sm, candAddr.Bytes())
	r.NoError(err)
	r.Zero(pool.Cmp(big.NewInt(100)))

	r.NoError(p.writeVoterRewardDistributionState(ctx, sm, &voterRewardDistributionState{
		voterRewardDistributionPlan: voterRewardDistributionPlan{
			TargetEra:    1,
			FreezeHeight: iip59FixtureFreezeHeight,
			DelegateAllocations: []voterRewardDelegateAllocation{{
				CandidateIdentifier: candAddr.Bytes(),
				VoterAmountFrozen:   big.NewInt(100),
				TotalWeight:         big.NewInt(1),
				SelfStakeBucketIdx:  staking.NoSelfStakeBucketIndex,
			}},
		},
	}))
	distribution, err = p.readVoterRewardDistributionState(ctx, sm)
	r.NoError(err)
	r.NotNil(distribution)
	r.Equal(uint64(1), distribution.TargetEra)
	r.Len(distribution.DelegateAllocations, 1)

	// Deletes remove the V2 records only. A delete that reached the V1 slot
	// would erase a user's account.
	r.NoError(p.deleteVoterRewardDistributionState(ctx, sm))
	distribution, err = p.readVoterRewardDistributionState(ctx, sm)
	r.NoError(err)
	r.Nil(distribution)

	r.NoError(p.deletePendingBlockRewardPool(ctx, sm, candAddr.Bytes()))
	pool, err = p.readPendingBlockRewardPool(ctx, sm, candAddr.Bytes())
	r.NoError(err)
	r.Zero(pool.Sign())

	for _, addr := range slotAccounts {
		requireLegacySlotAccountUntouched(t, sm, addr)
	}
}

// TestIIP59AccessorsNeverTouchV1Storage pins the accessors themselves, so a
// new IIP-59 key added later inherits the property by using them: a record
// present only at the V1 slot is invisible, and a write never creates one.
func TestIIP59AccessorsNeverTouchV1Storage(t *testing.T) {
	r := require.New(t)
	_, sm, p, _, _ := newVoterRewardCtx(t, true)
	key := []byte("iip59-accessor-probe")

	// A well-formed IIP-59 record at the V1 slot, so this is about where the
	// accessor looks and not about whether the bytes happen to decode.
	r.NoError(p.putStateV1(sm, key, &pendingBlockRewardPool{amount: big.NewInt(7)}))
	_, err := p.iip59State(sm, key, &pendingBlockRewardPool{})
	r.ErrorIs(err, state.ErrStateNotExist)

	// Writing through the accessor creates the V2 record and does not
	// overwrite the V1 one.
	r.NoError(p.putIIP59State(sm, key, &pendingBlockRewardPool{amount: big.NewInt(9)}))
	v2 := pendingBlockRewardPool{}
	_, err = p.iip59State(sm, key, &v2)
	r.NoError(err)
	r.Zero(v2.amount.Cmp(big.NewInt(9)))
	legacy := pendingBlockRewardPool{}
	_, err = p.stateV1(sm, key, &legacy)
	r.NoError(err)
	r.Zero(legacy.amount.Cmp(big.NewInt(7)))

	// Deleting through the accessor removes the V2 record and leaves the V1
	// record alone.
	r.NoError(p.deleteIIP59State(sm, key, &pendingBlockRewardPool{}))
	_, err = p.iip59State(sm, key, &pendingBlockRewardPool{})
	r.ErrorIs(err, state.ErrStateNotExist)
	legacy = pendingBlockRewardPool{}
	_, err = p.stateV1(sm, key, &legacy)
	r.NoError(err)
	r.Zero(legacy.amount.Cmp(big.NewInt(7)))
}
