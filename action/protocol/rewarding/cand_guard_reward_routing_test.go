// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rewarding

import (
	"bytes"
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding/rewardingpb"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil/testdb"
	"go.uber.org/mock/gomock"
)

type stubPollProtocol struct {
	cands state.CandidateList
}

func (s *stubPollProtocol) CreateGenesisStates(context.Context, protocol.StateManager) error {
	return nil
}
func (s *stubPollProtocol) CreatePreStates(context.Context, protocol.StateManager) error {
	return nil
}
func (s *stubPollProtocol) CreatePostSystemActions(context.Context, protocol.StateReader) ([]action.Envelope, error) {
	return nil, nil
}
func (s *stubPollProtocol) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (s *stubPollProtocol) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (s *stubPollProtocol) CalculateCandidatesByHeight(context.Context, protocol.StateReader, uint64) (state.CandidateList, error) {
	return s.cands, nil
}
func (s *stubPollProtocol) Delegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return s.cands, nil
}
func (s *stubPollProtocol) NextDelegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return s.cands, nil
}
func (s *stubPollProtocol) Candidates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return s.cands, nil
}
func (s *stubPollProtocol) NextCandidates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return s.cands, nil
}
func (s *stubPollProtocol) CalculateUnproductiveDelegates(context.Context, protocol.StateReader) (map[string]uint64, error) {
	return map[string]uint64{}, nil
}
func (s *stubPollProtocol) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (s *stubPollProtocol) Register(r *protocol.Registry) error {
	return r.Register("poll", s)
}
func (s *stubPollProtocol) ForceRegister(r *protocol.Registry) error {
	return r.ForceRegister("poll", s)
}
func (s *stubPollProtocol) Name() string { return "poll" }

func setupCandidateGuardRoutingCtx(
	t *testing.T,
	iip59On bool,
	qconStageAOn bool,
) (context.Context, protocol.StateManager, *Protocol, *state.Candidate, address.Address) {
	t.Helper()
	r := require.New(t)
	ctrl := gomock.NewController(t)
	sm := testdb.NewMockStateManager(ctrl)
	testdb.AllowRevert(sm)

	g := genesis.TestDefault()
	g.GreenlandBlockHeight = 1
	g.VanuatuBlockHeight = 1
	if iip59On {
		g.ZanzibarBlockHeight = 1
		g.ZanzibarBetaBlockHeight = 1
		g.Rewarding.HermesRewardVaultAddresses = []string{identityset.Address(2).String()}
	} else {
		g.ZanzibarBlockHeight = 1_000_000_000
		g.ZanzibarBetaBlockHeight = 1_000_000_000
	}
	if qconStageAOn {
		g.QConStageABlockHeight = 1
	} else {
		g.QConStageABlockHeight = 1_000_000_000
	}
	g.Rewarding.InitBalanceStr = "10000"
	g.Rewarding.BlockRewardStr = "100"
	g.Rewarding.EpochRewardStr = "200"
	g.Rewarding.FoundationBonusStr = "300"
	g.Rewarding.NumDelegatesForEpochReward = 1
	g.Rewarding.NumDelegatesForFoundationBonus = 1
	g.Rewarding.FoundationBonusLastEpoch = 10

	registry := protocol.NewRegistry()
	rp := rolldpos.NewProtocol(g.NumCandidateDelegates, g.NumDelegates, g.NumSubEpochs)
	r.NoError(rp.Register(registry))

	stakingCfg := &staking.BuilderConfig{
		Staking: g.Staking,
		Revise: staking.ReviseConfig{
			VoteWeight: g.VoteWeightCalConsts,
		},
	}
	stakingProtocol, err := staking.NewProtocol(
		staking.HelperCtx{}, stakingCfg, testBlocksToDuration, nil, nil, nil,
	)
	r.NoError(err)
	r.NoError(stakingProtocol.Register(registry))

	p := NewProtocol(g.Rewarding)
	r.NoError(p.Register(registry))

	candAddr := identityset.Address(1)
	cand := &state.Candidate{
		Identity:      candAddr.String(),
		Address:       identityset.Address(9).String(),
		RewardAddress: identityset.Address(2).String(),
		Votes:         big.NewInt(1_000_000),
	}
	r.NoError((&stubPollProtocol{cands: state.CandidateList{cand}}).Register(registry))

	genesisCtx := genesis.WithGenesisContext(context.Background(), g)
	genesisCtx = protocol.WithRegistry(genesisCtx, registry)
	genesisCtx = protocol.WithBlockCtx(genesisCtx, protocol.BlockCtx{BlockHeight: 0})
	genesisCtx = protocol.WithActionCtx(genesisCtx, protocol.ActionCtx{Caller: identityset.Address(0)})
	genesisCtx = protocol.WithFeatureWithHeightCtx(genesisCtx)
	genesisCtx = protocol.WithFeatureCtx(genesisCtx)
	r.NoError(p.CreateGenesisStates(genesisCtx, sm))

	ctx := protocol.WithBlockCtx(genesisCtx, protocol.BlockCtx{
		BlockHeight:     100,
		BlockTimeStamp:  time.Unix(100, 0).UTC(),
		Producer:        identityset.Address(9),
		AccumulatedTips: *big.NewInt(50),
	})
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{Tip: protocol.TipInfo{Height: 99}})
	ctx = protocol.WithFeatureWithHeightCtx(ctx)
	ctx = protocol.WithFeatureCtx(ctx)

	r.NoError(staking.TestOnlyPutCandidateRewardAddress(
		ctx, sm, candAddr, candAddr, identityset.Address(2), false, iip59On,
	))
	view, err := stakingProtocol.Start(ctx, sm)
	r.NoError(err)
	r.NoError(sm.WriteView("staking", view))

	return ctx, sm, p, cand, candAddr
}

func seedCandidateAutoDepositBucket(
	t *testing.T,
	ctx context.Context,
	sm protocol.StateManager,
	candAddr address.Address,
	owner address.Address,
	autoStake bool,
) uint64 {
	t.Helper()
	r := require.New(t)
	bucketID, err := staking.TestOnlySeedNativeVoterBucket(
		sm, candAddr, owner, big.NewInt(1_000), 30, time.Unix(0, 0).UTC(), autoStake,
	)
	r.NoError(err)

	reg := protocol.MustGetRegistry(ctx)
	stk := staking.FindProtocol(reg)
	r.NotNil(stk)
	csm, err := staking.NewCandidateStateManagerWithContext(context.Background(), sm)
	r.NoError(err)
	cand := csm.GetByIdentifier(candAddr)
	r.NotNil(cand)
	cand = cand.Clone()
	b, err := csm.NativeBucket(bucketID)
	r.NoError(err)
	g := genesis.MustExtractGenesisContext(ctx)
	cand.Votes = staking.CalculateVoteWeight(g.VoteWeightCalConsts, b, false)
	r.NoError(csm.Upsert(cand))
	r.NoError(csm.DebitBucketPool(b.StakedAmount, true))
	r.NoError(csm.Commit(ctx))
	return bucketID
}

func TestLockedCandidateGuardRewardAddressOverridesOwner(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, cand, candAddr := setupCandidateGuardRoutingCtx(t, true, true)
	lockedDest := identityset.Address(5)

	var cid [20]byte
	copy(cid[:], candAddr.Bytes())
	r.NoError(staking.PutCandidateGuard(sm, cid, &staking.CandidateGuardRecord{
		Guard: candguard.Guard{
			RootAlgID:           pqcrypto.AlgSLHDSA192s,
			RootPubKey:          bytes.Repeat([]byte{1}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			SubRootAlgID:        pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK:  bytes.Repeat([]byte{2}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			Generation:          1,
			RewardRoutingLocked: true,
			Routing: &candguard.RewardRouting{
				RewardAddress:      append([]byte(nil), lockedDest.Bytes()...),
				BlockCommissionBps: 5000,
				EpochCommissionBps: 5000,
			},
		},
	}))
	r.NoError(staking.TestOnlyPutCandidateRewardSnapshotFor(sm, candAddr, &staking.CandidateRewardSnapshot{
		CommissionConfigured:       true,
		BlockCommissionBasisPoints: 5000,
		EpochCommissionBasisPoints: 5000,
		TotalWeight:                big.NewInt(1_000),
		FreezeHeight:               90,
	}))

	// ReadState("DelegatePayoutAddress") must report the locked reward address, not Owner.
	raw, _, err := p.ReadState(ctx, sm, []byte("DelegatePayoutAddress"), []byte(candAddr.String()))
	r.NoError(err)
	var dpa rewardingpb.DelegatePayoutAddress
	r.NoError(proto.Unmarshal(raw, &dpa))
	r.True(dpa.OnchainRewardEnabled)
	r.Equal(lockedDest.Bytes(), dpa.Address)

	// Block reward commission + tip must credit lockedDest rather than candAddr (Owner).
	_, tLogs, err := p.GrantBlockReward(ctx, sm)
	r.NoError(err)
	r.Len(tLogs, 2)
	r.Equal(lockedDest.String(), tLogs[0].Recipient)
	r.Equal(lockedDest.String(), tLogs[1].Recipient)

	lockedAcc, err := accountutil.LoadAccount(sm, lockedDest)
	r.NoError(err)
	r.Equal("100", lockedAcc.Balance.String()) // 50% of 100 blockReward + 50 tip

	ownerAcc, err := accountutil.LoadAccount(sm, candAddr)
	r.NoError(err)
	r.Zero(ownerAcc.Balance.Sign())

	// Epoch commission + foundation bonus must also route to lockedDest.
	out := &epochGrantResult{
		transactionLogs: make([]*action.TransactionLog, 0),
		rewardLogs:      make([]*action.Log, 0),
		debit:           big.NewInt(0),
	}
	r.NoError(p.distributeEpochCommissions(ctx, sm, epochCommissionInputs{
		rewardedCandidates: []*state.Candidate{cand},
		addrs:              []address.Address{identityset.Address(2)},
		amounts:            []*big.Int{big.NewInt(200)},
	}, out))
	r.NoError(p.distributeFoundationBonus(ctx, sm, &admin{
		foundationBonus:                big.NewInt(300),
		numDelegatesForFoundationBonus: 1,
		foundationBonusLastEpoch:       10,
	}, []*state.Candidate{cand}, map[string]interface{}{}, 1, out))

	r.Len(out.transactionLogs, 2)
	r.Equal(lockedDest.String(), out.transactionLogs[0].Recipient)
	r.Equal("100", out.transactionLogs[0].Amount.String()) // 50% of 200 epochReward
	r.Equal(lockedDest.String(), out.transactionLogs[1].Recipient)
	r.Equal("300", out.transactionLogs[1].Amount.String()) // foundation bonus
}

func TestLockedCandidateGuardAutoDepositCompoundsAcrossRewardsAndFallsBack(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, cand, candAddr := setupCandidateGuardRoutingCtx(t, true, true)
	lockedDest := identityset.Address(6)
	// Seed an initial placeholder bucket at index 0 because candguard routing requires non-zero AutoDepositBucketIndex.
	_ = seedCandidateAutoDepositBucket(t, ctx, sm, candAddr, identityset.Address(7), true)
	bucketID := seedCandidateAutoDepositBucket(t, ctx, sm, candAddr, lockedDest, true)
	r.NotZero(bucketID)

	var cid [20]byte
	copy(cid[:], candAddr.Bytes())
	r.NoError(staking.PutCandidateGuard(sm, cid, &staking.CandidateGuardRecord{
		Guard: candguard.Guard{
			RootAlgID:           pqcrypto.AlgSLHDSA192s,
			RootPubKey:          bytes.Repeat([]byte{3}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			SubRootAlgID:        pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK:  bytes.Repeat([]byte{4}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			Generation:          1,
			RewardRoutingLocked: true,
			Routing: &candguard.RewardRouting{
				RewardAddress:          append([]byte(nil), lockedDest.Bytes()...),
				BlockCommissionBps:     10000,
				EpochCommissionBps:     10000,
				AutoDeposit:            true,
				AutoDepositBucketIndex: bucketID,
			},
		},
	}))
	r.NoError(staking.TestOnlyPutCandidateRewardSnapshotFor(sm, candAddr, &staking.CandidateRewardSnapshot{
		CommissionConfigured:       true,
		BlockCommissionBasisPoints: 10000,
		EpochCommissionBasisPoints: 10000,
		TotalWeight:                big.NewInt(1_000),
		FreezeHeight:               90,
	}))

	// 1. GrantBlockReward compounds blockReward (100) + tip (50) into bucketID.
	_, tLogs, err := p.GrantBlockReward(ctx, sm)
	r.NoError(err)
	r.Len(tLogs, 2)
	r.Equal(iotextypes.TransactionLogType_DEPOSIT_TO_BUCKET, tLogs[0].Type)
	r.Equal(address.StakingBucketPoolAddr, tLogs[0].Recipient)
	r.Equal(iotextypes.TransactionLogType_DEPOSIT_TO_BUCKET, tLogs[1].Type)

	// 2. GrantEpochReward (commission 200 + foundation bonus 300) also compounds into bucketID.
	out := &epochGrantResult{
		transactionLogs: make([]*action.TransactionLog, 0),
		rewardLogs:      make([]*action.Log, 0),
		debit:           big.NewInt(0),
	}
	r.NoError(p.distributeEpochCommissions(ctx, sm, epochCommissionInputs{
		rewardedCandidates: []*state.Candidate{cand},
		addrs:              []address.Address{identityset.Address(2)},
		amounts:            []*big.Int{big.NewInt(200)},
	}, out))
	r.NoError(p.distributeFoundationBonus(ctx, sm, &admin{
		foundationBonus:                big.NewInt(300),
		numDelegatesForFoundationBonus: 1,
		foundationBonusLastEpoch:       10,
	}, []*state.Candidate{cand}, map[string]interface{}{}, 1, out))
	r.Len(out.transactionLogs, 2)
	r.Equal(iotextypes.TransactionLogType_DEPOSIT_TO_BUCKET, out.transactionLogs[0].Type)
	r.Equal(iotextypes.TransactionLogType_DEPOSIT_TO_BUCKET, out.transactionLogs[1].Type)

	csr, err := staking.ConstructBaseView(sm)
	r.NoError(err)
	bkt, err := csr.NativeBucket(bucketID)
	r.NoError(err)
	// 1000 + 100 + 50 + 200 + 300 = 1650
	r.Equal("1650", bkt.StakedAmount.String())

	// Primary account balance of lockedDest remains zero while compounded.
	destAcc, err := accountutil.LoadAccount(sm, lockedDest)
	r.NoError(err)
	r.Zero(destAcc.Balance.Sign())

	// 3. Point AutoDepositBucketIndex to an ineligible bucket (AutoStake=false) -> deterministic fallback to lockedDest direct credit!
	ineligibleBucketID := seedCandidateAutoDepositBucket(t, ctx, sm, candAddr, lockedDest, false)
	r.NoError(staking.PutCandidateGuard(sm, cid, &staking.CandidateGuardRecord{
		Guard: candguard.Guard{
			RootAlgID:           pqcrypto.AlgSLHDSA192s,
			RootPubKey:          bytes.Repeat([]byte{3}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			SubRootAlgID:        pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK:  bytes.Repeat([]byte{4}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			Generation:          1,
			RewardRoutingLocked: true,
			Routing: &candguard.RewardRouting{
				RewardAddress:          append([]byte(nil), lockedDest.Bytes()...),
				BlockCommissionBps:     10000,
				EpochCommissionBps:     10000,
				AutoDeposit:            true,
				AutoDepositBucketIndex: ineligibleBucketID,
			},
		},
	}))

	out2 := &epochGrantResult{
		transactionLogs: make([]*action.TransactionLog, 0),
		rewardLogs:      make([]*action.Log, 0),
		debit:           big.NewInt(0),
	}
	r.NoError(p.distributeEpochCommissions(ctx, sm, epochCommissionInputs{
		rewardedCandidates: []*state.Candidate{cand},
		addrs:              []address.Address{identityset.Address(2)},
		amounts:            []*big.Int{big.NewInt(400)},
	}, out2))
	r.Len(out2.transactionLogs, 1)
	r.Equal(iotextypes.TransactionLogType_CLAIM_FROM_REWARDING_FUND, out2.transactionLogs[0].Type)
	r.Equal(lockedDest.String(), out2.transactionLogs[0].Recipient)

	destAccAfter, err := accountutil.LoadAccount(sm, lockedDest)
	r.NoError(err)
	r.Equal("400", destAccAfter.Balance.String())
}

func TestLockedCandidateGuardIgnoredBeforeQConStageA(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, _, candAddr := setupCandidateGuardRoutingCtx(t, true, false /* qconStageAOn */)
	lockedDest := identityset.Address(5)

	var cid [20]byte
	copy(cid[:], candAddr.Bytes())
	r.NoError(staking.PutCandidateGuard(sm, cid, &staking.CandidateGuardRecord{
		Guard: candguard.Guard{
			RootAlgID:           pqcrypto.AlgSLHDSA192s,
			RootPubKey:          bytes.Repeat([]byte{7}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			SubRootAlgID:        pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK:  bytes.Repeat([]byte{8}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			Generation:          1,
			RewardRoutingLocked: true,
			Routing: &candguard.RewardRouting{
				RewardAddress:      append([]byte(nil), lockedDest.Bytes()...),
				BlockCommissionBps: 10000,
				EpochCommissionBps: 10000,
			},
		},
	}))
	r.NoError(staking.TestOnlyPutCandidateRewardSnapshotFor(sm, candAddr, &staking.CandidateRewardSnapshot{
		CommissionConfigured:       true,
		BlockCommissionBasisPoints: 10000,
		EpochCommissionBasisPoints: 10000,
		TotalWeight:                big.NewInt(1_000),
		FreezeHeight:               90,
	}))

	_, tLogs, err := p.GrantBlockReward(ctx, sm)
	r.NoError(err)
	r.Len(tLogs, 2)
	// Pre-Stage-A ignores CandidateGuard and pays candidate Owner.
	r.Equal(candAddr.String(), tLogs[0].Recipient)
	r.Equal(candAddr.String(), tLogs[1].Recipient)
}

func TestLockedCandidateGuardHonoredWithoutIIP59(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, cand, candAddr := setupCandidateGuardRoutingCtx(t, false /* iip59On */, true /* qconStageAOn */)
	lockedDest := identityset.Address(5)
	_ = seedCandidateAutoDepositBucket(t, ctx, sm, candAddr, identityset.Address(7), true)
	bucketID := seedCandidateAutoDepositBucket(t, ctx, sm, candAddr, lockedDest, true)
	r.NotZero(bucketID)

	var cid [20]byte
	copy(cid[:], candAddr.Bytes())
	r.NoError(staking.PutCandidateGuard(sm, cid, &staking.CandidateGuardRecord{
		Guard: candguard.Guard{
			RootAlgID:           pqcrypto.AlgSLHDSA192s,
			RootPubKey:          bytes.Repeat([]byte{9}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			SubRootAlgID:        pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK:  bytes.Repeat([]byte{10}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			Generation:          1,
			RewardRoutingLocked: true,
			Routing: &candguard.RewardRouting{
				RewardAddress:          append([]byte(nil), lockedDest.Bytes()...),
				BlockCommissionBps:     10000,
				EpochCommissionBps:     10000,
				AutoDeposit:            true,
				AutoDepositBucketIndex: bucketID,
			},
		},
	}))

	// Pre-IIP-59 with QConStageA active still honors locked reward routing & AutoDeposit for block rewards.
	_, tLogs, err := p.GrantBlockReward(ctx, sm)
	r.NoError(err)
	r.Len(tLogs, 1)
	r.Equal(iotextypes.TransactionLogType_DEPOSIT_TO_BUCKET, tLogs[0].Type)
	r.Equal("150", tLogs[0].Amount.String()) // 100 blockReward + 50 tip

	// Epoch commission + foundation bonus also honor locked routing & AutoDeposit.
	out := &epochGrantResult{
		transactionLogs: make([]*action.TransactionLog, 0),
		rewardLogs:      make([]*action.Log, 0),
		debit:           big.NewInt(0),
	}
	r.NoError(p.distributeEpochCommissions(ctx, sm, epochCommissionInputs{
		rewardedCandidates: []*state.Candidate{cand},
		addrs:              []address.Address{identityset.Address(2)},
		amounts:            []*big.Int{big.NewInt(200)},
	}, out))
	r.NoError(p.distributeFoundationBonus(ctx, sm, &admin{
		foundationBonus:                big.NewInt(300),
		numDelegatesForFoundationBonus: 1,
		foundationBonusLastEpoch:       10,
	}, []*state.Candidate{cand}, map[string]interface{}{}, 1, out))
	r.Len(out.transactionLogs, 2)
	r.Equal(iotextypes.TransactionLogType_DEPOSIT_TO_BUCKET, out.transactionLogs[0].Type)
	r.Equal("200", out.transactionLogs[0].Amount.String())
	r.Equal(iotextypes.TransactionLogType_DEPOSIT_TO_BUCKET, out.transactionLogs[1].Type)
	r.Equal("300", out.transactionLogs[1].Amount.String())
}
