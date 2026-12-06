// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rewarding

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-election/test/mock/mock_committee"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/poll"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding/rewardingpb"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestProtocol_GrantBlockReward(t *testing.T) {
	req := require.New(t)
	for _, tv := range []struct {
		blockReward *big.Int
		deposit     *big.Int
		isWakeBlock bool
	}{
		{big.NewInt(10), big.NewInt(200), false},
		{big.NewInt(40), big.NewInt(300), true},
	} {
		testProtocol(t, func(t *testing.T, ctx context.Context, sm protocol.StateManager, p *Protocol) {
			if tv.isWakeBlock {
				g := genesis.MustExtractGenesisContext(ctx)
				g.WakeBlockRewardStr = tv.blockReward.String()
				blkCtx := protocol.MustGetBlockCtx(ctx)
				blkCtx.BlockHeight = g.WakeBlockHeight
				ctx = genesis.WithGenesisContext(protocol.WithBlockCtx(ctx, blkCtx), g)
				req.NoError(p.CreatePreStates(ctx, sm))
			}
			// verify block reward
			br, err := p.BlockReward(ctx, sm)
			req.NoError(err)
			req.Equal(tv.blockReward, br)
			// Grant block reward will fail because of no available balance
			_, _, err = p.GrantBlockReward(ctx, sm)
			req.Error(err)

			_, err = p.Deposit(ctx, sm, tv.deposit, iotextypes.TransactionLogType_DEPOSIT_TO_REWARDING_FUND)
			req.NoError(err)

			// Grant block reward
			rewardLog, _, err := p.GrantBlockReward(ctx, sm)
			req.NoError(err)
			req.Equal(p.addr.String(), rewardLog.Address)
			var rl rewardingpb.RewardLog
			req.NoError(proto.Unmarshal(rewardLog.Data, &rl))
			req.Equal(rewardingpb.RewardLog_BLOCK_REWARD, rl.Type)
			req.Equal(tv.blockReward.String(), rl.Amount)

			availableBalance, _, err := p.AvailableBalance(ctx, sm)
			req.NoError(err)
			req.Equal(tv.deposit.Sub(tv.deposit, tv.blockReward), availableBalance)
			// Operator shouldn't get reward
			blkCtx := protocol.MustGetBlockCtx(ctx)
			unclaimedBalance, _, err := p.UnclaimedBalance(ctx, sm, blkCtx.Producer)
			req.NoError(err)
			req.Equal(big.NewInt(0), unclaimedBalance)
			// Beneficiary should get reward
			unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(0))
			req.NoError(err)
			req.Equal(tv.blockReward, unclaimedBalance)

			// Grant the same block reward again will fail
			_, _, err = p.GrantBlockReward(ctx, sm)
			req.Error(err)

			// Grant with priority fee after VanuatuBlockHeight
			blkCtx.AccumulatedTips = *big.NewInt(5)
			blkCtx.BlockHeight = genesis.TestDefault().VanuatuBlockHeight
			ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, blkCtx))
			tLog, err := DepositGas(ctx, sm, nil, protocol.PriorityFeeOption(&blkCtx.AccumulatedTips))
			req.NoError(err)
			req.Equal(tLog[0].Type, iotextypes.TransactionLogType_PRIORITY_FEE)
			req.Equal(&blkCtx.AccumulatedTips, tLog[0].Amount)
			rewardLog, _, err = p.GrantBlockReward(ctx, sm)
			req.NoError(err)
			rls, err := UnmarshalRewardLog(rewardLog.Data)
			req.NoError(err)
			req.Len(rls.Logs, 2)
			req.Equal(rewardingpb.RewardLog_BLOCK_REWARD, rls.Logs[0].Type)
			req.Equal(tv.blockReward.String(), rls.Logs[0].Amount)
			req.Equal(rewardingpb.RewardLog_PRIORITY_BONUS, rls.Logs[1].Type)
			req.Equal(blkCtx.AccumulatedTips.String(), rls.Logs[1].Amount)

			// check available and receiver balance
			availableBalance, _, err = p.AvailableBalance(ctx, sm)
			req.NoError(err)
			req.Equal(tv.deposit.Sub(tv.deposit, tv.blockReward), availableBalance)
			unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(0))
			req.NoError(err)
			tv.blockReward.Lsh(tv.blockReward, 1)
			req.Equal(tv.blockReward.Add(tv.blockReward, &blkCtx.AccumulatedTips), unclaimedBalance)
		}, nil, false, 0)
	}
}

func TestGrantBlockReward_UsesEffectiveCandidateRewardAddress(t *testing.T) {
	for _, test := range []struct {
		name        string
		explicitSet bool
	}{
		{name: "migrated candidate pays owner"},
		{name: "updated legacy reward address still pays owner", explicitSet: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			testProtocol(t, func(t *testing.T, ctx context.Context, sm protocol.StateManager, p *Protocol) {
				r := require.New(t)
				ctx = enableIIP59(t, ctx)

				pp := poll.FindProtocol(protocol.MustGetRegistry(ctx))
				candidates, err := pp.Candidates(ctx, sm)
				r.NoError(err)
				r.NotEmpty(candidates)
				operator, err := address.FromString(candidates[0].Address)
				r.NoError(err)
				configuredReward, err := address.FromString(candidates[0].RewardAddress)
				r.NoError(err)
				stableID := identityset.Address(10)
				owner := identityset.Address(12)
				candidates[0].Identity = stableID.String()
				r.NoError(staking.TestOnlyPutCandidateRewardAddress(
					ctx, sm, stableID, owner, configuredReward, test.explicitSet, true,
				))

				r.NoError(staking.TestOnlyPutCandidateRewardSnapshotFor(sm, stableID, &staking.CandidateRewardSnapshot{
					BlockCommissionBasisPoints: 2000,
					EpochCommissionBasisPoints: 2000,
					CommissionConfigured:       true,
					TotalWeight:                big.NewInt(1),
				}))
				_, err = p.Deposit(ctx, sm, big.NewInt(1_000), iotextypes.TransactionLogType_DEPOSIT_TO_REWARDING_FUND)
				r.NoError(err)

				_, transactionLogs, err := p.GrantBlockReward(ctx, sm)
				r.NoError(err)
				r.Len(transactionLogs, 1)
				r.Equal(owner.String(), transactionLogs[0].Recipient)
				identityPool, err := p.readPendingBlockRewardPool(ctx, sm, stableID.Bytes())
				r.NoError(err)
				r.Positive(identityPool.Sign())
				operatorPool, err := p.readPendingBlockRewardPool(ctx, sm, operator.Bytes())
				r.NoError(err)
				r.Zero(operatorPool.Sign())

				ownerUnclaimed, _, err := p.UnclaimedBalance(ctx, sm, owner)
				r.NoError(err)
				r.Zero(ownerUnclaimed.Sign())
				legacyUnclaimed, _, err := p.UnclaimedBalance(ctx, sm, configuredReward)
				r.NoError(err)
				r.Zero(legacyUnclaimed.Sign())
				ownerAccount, err := accountutil.LoadAccount(sm, owner)
				r.NoError(err)
				r.Positive(ownerAccount.Balance.Sign())
			}, nil, false, 0)
		})
	}
}

func TestGrantBlockReward_LegacyDelegateRemainsClaimBased(t *testing.T) {
	testProtocol(t, func(t *testing.T, ctx context.Context, sm protocol.StateManager, p *Protocol) {
		r := require.New(t)
		ctx = enableIIP59(t, ctx)
		g := genesis.MustExtractGenesisContext(ctx)
		g.Rewarding.HermesRewardVaultAddresses = []string{
			"io19604a05s2p3mecam2zz7d27hcr6ndyw80wvkmh",
			"io12mgttmfa2ffn9uqvn0yn37f4nz43d248l2ga85",
		}
		ctx = genesis.WithGenesisContext(ctx, g)

		pp := poll.FindProtocol(protocol.MustGetRegistry(ctx))
		candidates, err := pp.Candidates(ctx, sm)
		r.NoError(err)
		operator, err := address.FromString(candidates[0].Address)
		r.NoError(err)
		legacyReward, err := address.FromString(candidates[0].RewardAddress)
		r.NoError(err)
		stableID := identityset.Address(10)
		owner := identityset.Address(12)
		candidates[0].Identity = stableID.String()
		r.NoError(staking.TestOnlyPutCandidateRewardAddress(ctx, sm, stableID, owner, legacyReward, false, false))
		_, err = p.Deposit(ctx, sm, big.NewInt(1_000), iotextypes.TransactionLogType_DEPOSIT_TO_REWARDING_FUND)
		r.NoError(err)

		_, transactionLogs, err := p.GrantBlockReward(ctx, sm)
		r.NoError(err)
		r.Empty(transactionLogs)
		balance, _, err := p.UnclaimedBalance(ctx, sm, legacyReward)
		r.NoError(err)
		r.Positive(balance.Sign())
		pool, err := p.readPendingBlockRewardPool(ctx, sm, stableID.Bytes())
		r.NoError(err)
		r.Zero(pool.Sign())
		operatorPool, err := p.readPendingBlockRewardPool(ctx, sm, operator.Bytes())
		r.NoError(err)
		r.Zero(operatorPool.Sign())
	}, nil, false, 0)
}

func TestProtocol_GrantEpochReward(t *testing.T) {
	testProtocol(t, func(t *testing.T, ctx context.Context, sm protocol.StateManager, p *Protocol) {
		blkCtx, ok := protocol.GetBlockCtx(ctx)
		require.True(t, ok)

		_, err := p.Deposit(ctx, sm, big.NewInt(200), iotextypes.TransactionLogType_DEPOSIT_TO_REWARDING_FUND)
		require.NoError(t, err)

		registry := protocol.MustGetRegistry(ctx)
		sp := &staking.Protocol{}
		require.NoError(t, sp.Register(registry))
		patches := gomonkey.NewPatches()
		patches = patches.ApplyMethodReturn(sp, "SlashCandidateByOperator", nil)
		patches = patches.ApplyMethodReturn(sp, "SlashCandidateByID", nil)
		defer patches.Reset()
		ctx = protocol.WithFeatureCtx(ctx)
		ctx = protocol.WithFeatureWithHeightCtx(ctx)
		a := admin{}
		_, err = p.state(ctx, sm, _adminKey, &a)
		require.NoError(t, err)
		// Grant epoch reward
		transactionLogs, rewardLogs, err := p.GrantEpochReward(ctx, sm)
		require.NoError(t, err)
		require.Equal(t, 1, len(transactionLogs))
		require.Equal(t, iotextypes.TransactionLogType_DEPOSIT_TO_REWARDING_FUND, transactionLogs[0].Type)
		require.Equal(t, big.NewInt(0).Mul(a.blockReward, big.NewInt(6+1)), transactionLogs[0].Amount) // 100 - block - priority - foundation*4
		require.Equal(t, address.StakingBucketPoolAddr, transactionLogs[0].Sender)
		require.Equal(t, address.RewardingPoolAddr, transactionLogs[0].Recipient)
		require.Equal(t, 10, len(rewardLogs))

		availableBalance, _, err := p.AvailableBalance(ctx, sm)
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(90+5+70), availableBalance)
		// Operator shouldn't get reward
		unclaimedBalance, _, err := p.UnclaimedBalance(ctx, sm, identityset.Address(27))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(0), unclaimedBalance)
		// Beneficiary should get reward
		unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(0))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(40+5), unclaimedBalance)
		unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(28))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(30+5), unclaimedBalance)
		// The 3-th candidate can't get the reward because it doesn't meet the productivity requirement
		unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(29))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(5), unclaimedBalance)
		unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(30))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(10+5), unclaimedBalance)
		// The 5-th candidate can't get the reward because of being out of the range
		unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(31))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(5), unclaimedBalance)
		// The 6-th candidate can't get the foundation bonus because of being out of the range
		unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(32))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(0), unclaimedBalance)

		// Assert logs
		expectedResults := []struct {
			t      rewardingpb.RewardLog_RewardType
			addr   string
			amount string
		}{
			{
				rewardingpb.RewardLog_UNPRODUCTIVE_SLASH,
				identityset.Address(29).String(),
				"10",
			},
			{
				rewardingpb.RewardLog_UNPRODUCTIVE_SLASH,
				identityset.Address(31).String(),
				"60",
			},
			{
				rewardingpb.RewardLog_EPOCH_REWARD,
				identityset.Address(0).String(),
				"40",
			},
			{
				rewardingpb.RewardLog_EPOCH_REWARD,
				identityset.Address(28).String(),
				"30",
			},
			{
				rewardingpb.RewardLog_EPOCH_REWARD,
				identityset.Address(30).String(),
				"10",
			},
			{
				rewardingpb.RewardLog_FOUNDATION_BONUS,
				identityset.Address(0).String(),
				"5",
			},
			{
				rewardingpb.RewardLog_FOUNDATION_BONUS,
				identityset.Address(28).String(),
				"5",
			},
			{
				rewardingpb.RewardLog_FOUNDATION_BONUS,
				identityset.Address(29).String(),
				"5",
			},
			{
				rewardingpb.RewardLog_FOUNDATION_BONUS,
				identityset.Address(30).String(),
				"5",
			},
			{
				rewardingpb.RewardLog_FOUNDATION_BONUS,
				identityset.Address(31).String(),
				"5",
			},
		}
		for i := 0; i < 10; i++ {
			require.Equal(t, p.addr.String(), rewardLogs[i].Address)
			var rl rewardingpb.RewardLog
			require.NoError(t, proto.Unmarshal(rewardLogs[i].Data, &rl))
			assert.Equal(t, expectedResults[i].t, rl.Type)
			assert.Equal(t, expectedResults[i].addr, rl.Addr)
			assert.Equal(t, expectedResults[i].amount, rl.Amount)
		}

		// Grant the same epoch reward again will fail
		_, _, err = p.GrantEpochReward(ctx, sm)
		require.Error(t, err)

		// Grant the epoch reward on a block that is not the last one in an epoch will fail
		blkCtx.BlockHeight++
		ctx = protocol.WithBlockCtx(ctx, blkCtx)
		_, _, err = p.GrantEpochReward(ctx, sm)
		require.Error(t, err)
	}, map[string]uint64{
		identityset.Address(29).String(): 1,
		identityset.Address(31).String(): 6,
	}, false, 1)

	testProtocol(t, func(t *testing.T, ctx context.Context, sm protocol.StateManager, p *Protocol) {
		_, err := p.Deposit(ctx, sm, big.NewInt(200), iotextypes.TransactionLogType_DEPOSIT_TO_REWARDING_FUND)
		require.NoError(t, err)

		ctx = protocol.WithFeatureWithHeightCtx(ctx)
		// Grant epoch reward
		_, _, err = p.GrantEpochReward(ctx, sm)
		require.NoError(t, err)

		// The 5-th candidate can't get the reward because exempting from the epoch reward
		unclaimedBalance, _, err := p.UnclaimedBalance(ctx, sm, identityset.Address(31))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(0), unclaimedBalance)
		// The 6-th candidate can get the foundation bonus because it's still within the range after excluding 5-th one
		unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(32))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(4+5), unclaimedBalance)
	}, nil, true, 1)
}

func TestProtocol_ClaimReward(t *testing.T) {
	testProtocol(t, func(t *testing.T, ctx context.Context, sm protocol.StateManager, p *Protocol) {
		// Deposit 20 token into the rewarding fund
		_, err := p.Deposit(ctx, sm, big.NewInt(20), iotextypes.TransactionLogType_DEPOSIT_TO_REWARDING_FUND)
		require.NoError(t, err)

		// Grant block reward
		rewardLog, _, err := p.GrantBlockReward(ctx, sm)
		require.NoError(t, err)
		require.Equal(t, p.addr.String(), rewardLog.Address)
		var rl rewardingpb.RewardLog
		require.NoError(t, proto.Unmarshal(rewardLog.Data, &rl))
		require.Equal(t, rewardingpb.RewardLog_BLOCK_REWARD, rl.Type)
		require.Equal(t, "10", rl.Amount)

		// Claim 5 token
		actionCtx, ok := protocol.GetActionCtx(ctx)
		require.True(t, ok)
		claimActionCtx := actionCtx
		claimActionCtx.Caller = identityset.Address(0)
		claimCtx := protocol.WithActionCtx(ctx, claimActionCtx)

		// Record the init balance of account
		primAcc, err := accountutil.LoadAccount(sm, claimActionCtx.Caller)
		require.NoError(t, err)
		initBalance := primAcc.Balance

		_, err = p.Claim(claimCtx, sm, big.NewInt(5), claimActionCtx.Caller)
		require.NoError(t, err)

		totalBalance, _, err := p.TotalBalance(ctx, sm)
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(15), totalBalance)
		unclaimedBalance, _, err := p.UnclaimedBalance(ctx, sm, claimActionCtx.Caller)
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(5), unclaimedBalance)
		primAcc, err = accountutil.LoadAccount(sm, claimActionCtx.Caller)
		require.NoError(t, err)
		initBalance = new(big.Int).Add(initBalance, big.NewInt(5))
		assert.Equal(t, initBalance, primAcc.Balance)

		// Claim negative amount of token will fail
		_, err = p.Claim(claimCtx, sm, big.NewInt(-5), claimActionCtx.Caller)
		require.Error(t, err)

		// Claim 0 amount won't fail, but also will not get the token
		_, err = p.Claim(claimCtx, sm, big.NewInt(0), claimActionCtx.Caller)
		require.NoError(t, err)

		totalBalance, _, err = p.TotalBalance(ctx, sm)
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(15), totalBalance)
		unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, claimActionCtx.Caller)
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(5), unclaimedBalance)
		primAcc, err = accountutil.LoadAccount(sm, claimActionCtx.Caller)
		require.NoError(t, err)
		assert.Equal(t, initBalance, primAcc.Balance)

		// Claim another 5 token
		rlog, err := p.Claim(claimCtx, sm, big.NewInt(5), claimActionCtx.Caller)
		require.NoError(t, err)
		require.NoError(t, err)
		require.NotNil(t, rlog)
		require.Equal(t, big.NewInt(5).String(), rlog.Amount.String())
		require.Equal(t, address.RewardingPoolAddr, rlog.Sender)
		require.Equal(t, claimActionCtx.Caller.String(), rlog.Recipient)

		totalBalance, _, err = p.TotalBalance(ctx, sm)
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(10), totalBalance)
		unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, claimActionCtx.Caller)
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(0), unclaimedBalance)
		primAcc, err = accountutil.LoadAccount(sm, claimActionCtx.Caller)
		require.NoError(t, err)
		initBalance = new(big.Int).Add(initBalance, big.NewInt(5))
		assert.Equal(t, initBalance, primAcc.Balance)

		// Claim the 3-rd 5 token will fail be cause no balance for the address
		_, err = p.Claim(claimCtx, sm, big.NewInt(5), claimActionCtx.Caller)
		require.Error(t, err)

		// Operator should have nothing to claim
		blkCtx, ok := protocol.GetBlockCtx(ctx)
		require.True(t, ok)
		claimActionCtx.Caller = blkCtx.Producer
		claimCtx = protocol.WithActionCtx(ctx, claimActionCtx)
		_, err = p.Claim(claimCtx, sm, big.NewInt(1), claimActionCtx.Caller)
		require.Error(t, err)
	}, nil, false, 0)
}

func TestProtocol_NoRewardAddr(t *testing.T) {
	ctrl := gomock.NewController(t)

	registry := protocol.NewRegistry()
	sm := mock_chainmanager.NewMockStateManager(ctrl)
	cb := batch.NewCachedBatch()
	sm.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(
		func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
			cfg, err := protocol.CreateStateConfig(opts...)
			if err != nil {
				return 0, err
			}
			val, err := cb.Get("state", cfg.Key)
			if err != nil {
				return 0, state.ErrStateNotExist
			}
			return 0, state.Deserialize(account, val)
		}).AnyTimes()
	sm.EXPECT().PutState(gomock.Any(), gomock.Any()).DoAndReturn(
		func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
			cfg, err := protocol.CreateStateConfig(opts...)
			if err != nil {
				return 0, err
			}
			ss, err := state.Serialize(account)
			if err != nil {
				return 0, err
			}
			cb.Put("state", cfg.Key, ss, "failed to put state")
			return 0, nil
		}).AnyTimes()
	sm.EXPECT().Height().Return(uint64(1), nil).AnyTimes()

	ge := genesis.TestDefault()
	ge.Rewarding.InitBalanceStr = "0"
	ge.Rewarding.BlockRewardStr = "10"
	ge.Rewarding.EpochRewardStr = "100"
	ge.Rewarding.NumDelegatesForEpochReward = 10
	ge.Rewarding.ExemptAddrStrsFromEpochReward = []string{}
	ge.Rewarding.FoundationBonusStr = "5"
	ge.Rewarding.NumDelegatesForFoundationBonus = 5
	ge.Rewarding.FoundationBonusLastEpoch = 365
	ge.Rewarding.ProductivityThreshold = 50
	ge.Rewarding.FoundationBonusP2StartEpoch = 365
	ge.Rewarding.FoundationBonusP2EndEpoch = 365

	// Create a test account with 1000 token
	ge.InitBalanceMap[identityset.Address(0).String()] = "1000"

	p := NewProtocol(ge.Rewarding)
	rp := rolldpos.NewProtocol(
		ge.NumCandidateDelegates,
		ge.NumDelegates,
		ge.NumSubEpochs,
	)
	abps := []*state.Candidate{
		{
			Address:       identityset.Address(0).String(),
			Votes:         unit.ConvertIotxToRau(1000000),
			RewardAddress: identityset.Address(0).String(),
		},
		{
			Address:       identityset.Address(1).String(),
			Votes:         unit.ConvertIotxToRau(1000000),
			RewardAddress: identityset.Address(1).String(),
		},
	}
	g := genesis.TestDefault()
	committee := mock_committee.NewMockCommittee(ctrl)
	slasher, err := poll.NewSlasher(
		func(uint64, uint64) (map[string]uint64, error) {
			return map[string]uint64{
				identityset.Address(0).String(): 9,
				identityset.Address(1).String(): 10,
			}, nil
		},
		func(protocol.StateReader, uint64, bool, bool) ([]*state.Candidate, uint64, error) {
			return abps, 0, nil
		},
		nil,
		nil,
		nil,
		2,
		2,
		g.ProductivityThreshold,
		g.ProbationEpochPeriod,
		g.UnproductiveDelegateMaxCacheSize,
		g.ProbationIntensityRate)
	require.NoError(t, err)
	pp, err := poll.NewGovernanceChainCommitteeProtocol(
		nil,
		committee,
		uint64(123456),
		func(uint64) (time.Time, error) { return time.Now(), nil },
		blockchain.DefaultConfig.PollInitialCandidatesInterval,
		slasher,
	)
	require.NoError(t, err)
	require.NoError(t, rp.Register(registry))
	require.NoError(t, pp.Register(registry))
	require.NoError(t, p.Register(registry))

	// Initialize the protocol
	ctx := protocol.WithBlockCtx(
		genesis.WithGenesisContext(
			protocol.WithRegistry(context.Background(), registry),
			ge,
		),
		protocol.BlockCtx{
			BlockHeight: 0,
		},
	)
	ctx = protocol.WithFeatureCtx(ctx)
	ap := account.NewProtocol(DepositGas)
	require.NoError(t, ap.CreateGenesisStates(ctx, sm))
	require.NoError(t, p.CreateGenesisStates(ctx, sm))
	ctx = protocol.WithBlockchainCtx(
		protocol.WithRegistry(ctx, registry),
		protocol.BlockchainCtx{
			Tip: protocol.TipInfo{
				Height: 1,
			},
		},
	)

	require.NoError(t, p.CreateGenesisStates(ctx, sm))

	ctx = protocol.WithBlockCtx(
		ctx,
		protocol.BlockCtx{
			Producer:    identityset.Address(0),
			BlockHeight: g.NumDelegates * g.NumSubEpochs,
		},
	)
	ctx = protocol.WithActionCtx(
		ctx,
		protocol.ActionCtx{
			Caller: identityset.Address(0),
		},
	)
	_, err = p.Deposit(ctx, sm, big.NewInt(200), iotextypes.TransactionLogType_DEPOSIT_TO_REWARDING_FUND)
	require.NoError(t, err)

	ctx = protocol.WithFeatureWithHeightCtx(ctx)
	// Grant block reward
	_, _, err = p.GrantBlockReward(ctx, sm)
	require.NoError(t, err)

	availableBalance, _, err := p.AvailableBalance(ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(190), availableBalance)
	unclaimedBalance, _, err := p.UnclaimedBalance(ctx, sm, identityset.Address(0))
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(10), unclaimedBalance)

	// Grant epoch reward
	ctx = protocol.WithFeatureCtx(ctx)
	_, rewardLogs, err := p.GrantEpochReward(ctx, sm)
	require.NoError(t, err)
	require.Equal(t, 4, len(rewardLogs))

	availableBalance, _, err = p.AvailableBalance(ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(80), availableBalance)
	unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(0))
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(65), unclaimedBalance)
	// It doesn't affect others to get reward
	unclaimedBalance, _, err = p.UnclaimedBalance(ctx, sm, identityset.Address(1))
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(55), unclaimedBalance)
	require.Equal(t, p.addr.String(), rewardLogs[0].Address)
	var rl rewardingpb.RewardLog
	require.NoError(t, proto.Unmarshal(rewardLogs[0].Data, &rl))
	assert.Equal(t, rewardingpb.RewardLog_EPOCH_REWARD, rl.Type)
	assert.Equal(t, identityset.Address(0).String(), rl.Addr)
	assert.Equal(t, "50", rl.Amount)
	require.Equal(t, p.addr.String(), rewardLogs[1].Address)
	require.NoError(t, proto.Unmarshal(rewardLogs[1].Data, &rl))
	assert.Equal(t, rewardingpb.RewardLog_EPOCH_REWARD, rl.Type)
	assert.Equal(t, identityset.Address(1).String(), rl.Addr)
	assert.Equal(t, "50", rl.Amount)
}

func TestRewardLogCompatibility(t *testing.T) {
	r := require.New(t)
	rl := &rewardingpb.RewardLog{
		Type:   rewardingpb.RewardLog_BLOCK_REWARD,
		Addr:   "io1",
		Amount: "100",
	}
	data, err := proto.Marshal(rl)
	r.NoError(err)
	rls := &rewardingpb.RewardLogs{
		Logs: []*rewardingpb.RewardLog{rl},
	}
	datas, err := proto.Marshal(rls)
	r.NoError(err)
	t.Logf("rls = %+v", rls)

	rls2, err := UnmarshalRewardLog(data)
	r.NoError(err)
	t.Logf("decoded from rl = %+v", rls2)
	datao, err := proto.Marshal(rls2)
	r.NoError(err)
	r.Equal(datas, datao)

	rls2, err = UnmarshalRewardLog(datas)
	r.NoError(err)
	t.Logf("decoded from rls = %+v", rls2)
	datao, err = proto.Marshal(rls2)
	r.NoError(err)
	r.Equal(datas, datao)
}

func TestProtocol_CalculateReward(t *testing.T) {
	req := require.New(t)
	var (
		dardanellesBlockReward = unit.ConvertIotxToRau(8)
		wakeBlockReward, _     = big.NewInt(0).SetString("4000000000000000000", 10)
	)
	for _, tv := range []struct {
		accumuTips                    *big.Int
		isWakeBlock                   bool
		blockReward, totalReward, tip *big.Int
	}{
		{unit.ConvertIotxToRau(3), false, dardanellesBlockReward, unit.ConvertIotxToRau(11), unit.ConvertIotxToRau(3)},
		{unit.ConvertIotxToRau(12), false, dardanellesBlockReward, unit.ConvertIotxToRau(20), unit.ConvertIotxToRau(12)},
		{unit.ConvertIotxToRau(3), true, wakeBlockReward, big.NewInt(0).Add(unit.ConvertIotxToRau(3), wakeBlockReward), unit.ConvertIotxToRau(3)},
		{unit.ConvertIotxToRau(6), true, wakeBlockReward, big.NewInt(0).Add(unit.ConvertIotxToRau(6), wakeBlockReward), unit.ConvertIotxToRau(6)},
		// {unit.ConvertIotxToRau(3), true, (&big.Int{}).Sub(wakeBlockReward, unit.ConvertIotxToRau(3)), wakeBlockReward, unit.ConvertIotxToRau(3)},
		// {unit.ConvertIotxToRau(6), true, (&big.Int{}).SetInt64(0), unit.ConvertIotxToRau(6), unit.ConvertIotxToRau(6)},
	} {
		testProtocol(t, func(t *testing.T, ctx context.Context, sm protocol.StateManager, p *Protocol) {
			// update block reward
			g := genesis.MustExtractGenesisContext(ctx)
			blkCtx := protocol.MustGetBlockCtx(ctx)
			blkCtx.AccumulatedTips.Set(tv.accumuTips)
			_, err := sm.PutState(&rewardHistory{}, protocol.NamespaceOption(_v2RewardingNamespace), protocol.KeyOption([]byte("test")))
			req.NoError(err)
			if tv.isWakeBlock {
				g.WakeBlockRewardStr = wakeBlockReward.String()
				blkCtx.BlockHeight = g.WakeBlockHeight
				ctx = protocol.WithFeatureCtx(genesis.WithGenesisContext(protocol.WithBlockCtx(ctx, blkCtx), g))
				req.NoError(p.CreatePreStates(ctx, sm))
			} else {
				g.DardanellesBlockRewardStr = dardanellesBlockReward.String()
				blkCtx.BlockHeight = g.DardanellesBlockHeight
				ctx = genesis.WithGenesisContext(protocol.WithBlockCtx(ctx, blkCtx), g)
				req.NoError(p.CreatePreStates(ctx, sm))
				blkCtx.BlockHeight = g.VanuatuBlockHeight
				ctx = protocol.WithFeatureCtx(genesis.WithGenesisContext(protocol.WithBlockCtx(ctx, blkCtx), g))
			}
			// verify block reward, total reward, and tip
			total, br, tip, err := p.calculateTotalRewardAndTip(ctx, sm)
			req.NoError(err)
			req.Zero(tv.blockReward.Cmp(br))
			req.Zero(tv.totalReward.Cmp(total))
			req.Zero(tv.tip.Cmp(tip))
			req.Zero(total.Cmp(br.Add(br, tip)))
		}, nil, false, 0)
	}
}

func TestSlashUqdEmptyIdentityFallsBackToAddress(t *testing.T) {
	req := require.New(t)
	testProtocol(t, func(t *testing.T, ctx context.Context, sm protocol.StateManager, p *Protocol) {
		registry := protocol.MustGetRegistry(ctx)
		sp := &staking.Protocol{}
		req.NoError(sp.Register(registry))
		patches := gomonkey.NewPatches()
		defer patches.Reset()

		var slashedByID, slashedByOp []string
		patches.ApplyMethodFunc(sp, "SlashCandidateByID", func(_ context.Context, _ protocol.StateManager, id address.Address, amount *big.Int) error {
			slashedByID = append(slashedByID, id.String()+":"+amount.String())
			return nil
		})
		patches.ApplyMethodFunc(sp, "SlashCandidateByOperator", func(_ context.Context, _ protocol.StateManager, op address.Address, amount *big.Int) error {
			slashedByOp = append(slashedByOp, op.String()+":"+amount.String())
			return nil
		})

		g := genesis.MustExtractGenesisContext(ctx)
		g.YapBlockHeight = 1
		g.YapBetaBlockHeight = 1
		g.QConStageABlockHeight = 49
		blkCtx := protocol.MustGetBlockCtx(ctx)
		blkCtx.BlockHeight = 48
		ctxPre := protocol.WithFeatureWithHeightCtx(protocol.WithFeatureCtx(genesis.WithGenesisContext(protocol.WithBlockCtx(ctx, blkCtx), g)))

		cands := []*state.Candidate{
			{Address: identityset.Address(27).String(), RewardAddress: identityset.Address(27).String()},
			{Address: identityset.Address(29).String(), RewardAddress: identityset.Address(29).String()},
		}
		uqdMap := map[string]uint64{
			identityset.Address(29).String(): 2,
		}
		// Pre-QConStageA retains legacy empty-identity matching (does not match operator address).
		totalSlashPre, logsPre, err := p.slashUqd(ctxPre, sm, blkCtx.BlockHeight, protocol.MustGetActionCtx(ctx).ActionHash, cands, big.NewInt(10), uqdMap)
		req.NoError(err)
		req.Equal(big.NewInt(0), totalSlashPre)
		req.Empty(logsPre)
		req.Empty(slashedByID)
		req.Empty(slashedByOp)

		// Post-QConStageA falls back to operator address and dispatches via SlashCandidateByOperator.
		g.QConStageABlockHeight = 48
		ctxPost := protocol.WithFeatureWithHeightCtx(protocol.WithFeatureCtx(genesis.WithGenesisContext(protocol.WithBlockCtx(ctx, blkCtx), g)))
		totalSlash, logs, err := p.slashUqd(ctxPost, sm, blkCtx.BlockHeight, protocol.MustGetActionCtx(ctx).ActionHash, cands, big.NewInt(10), uqdMap)
		req.NoError(err)
		req.Equal(big.NewInt(20), totalSlash)
		req.Len(logs, 1)
		req.Empty(slashedByID)
		req.Equal([]string{identityset.Address(29).String() + ":20"}, slashedByOp)
	}, nil, false, 0)
}
