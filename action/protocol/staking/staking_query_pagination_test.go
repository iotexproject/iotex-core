// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_factory"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestCompositePageBounds(t *testing.T) {
	tests := []struct {
		n1, n2        int
		offset, limit uint32
		fS, fE        int
		sS, sE        int
	}{
		{3, 2, 0, 2, 0, 2, 0, 0},
		{3, 2, 1, 3, 1, 3, 0, 1},
		{3, 2, 3, 2, 0, 0, 0, 2},
		{3, 2, 4, 10, 0, 0, 1, 2},
		{3, 2, 5, 10, 0, 0, 0, 0},
		{3, 2, 1, 0, 0, 0, 0, 0},
		{3, 2, 1, math.MaxUint32, 1, 3, 0, 2},
		{0, 2, 1, 1, 0, 0, 1, 2},
		{0, 0, 0, 10, 0, 0, 0, 0},
	}
	for _, tc := range tests {
		fS, fE, sS, sE := compositePageBounds(tc.n1, tc.n2, tc.offset, tc.limit)
		require.Equal(t, []int{tc.fS, tc.fE, tc.sS, tc.sE}, []int{fS, fE, sS, sE},
			"n1=%d n2=%d offset=%d limit=%d", tc.n1, tc.n2, tc.offset, tc.limit)
	}
}

func TestCompositeStakingStateReaderPaginationSinglePass(t *testing.T) {
	r := require.New(t)
	contractAddr := "io10a298zmzvrt4guq79a9f4x7qedj59y7ery84he"
	voter := identityset.Address(1)
	candAddr := identityset.Address(2)

	nativeBuckets := []*VoteBucket{
		{Index: 0, Candidate: candAddr, Owner: voter, StakedAmount: big.NewInt(10), StakedDuration: 24 * time.Hour, CreateTime: time.Unix(100, 0), StakeStartTime: time.Unix(100, 0), AutoStake: true},
		{Index: 1, Candidate: candAddr, Owner: voter, StakedAmount: big.NewInt(20), StakedDuration: 24 * time.Hour, CreateTime: time.Unix(101, 0), StakeStartTime: time.Unix(101, 0), AutoStake: true},
		{Index: 2, Candidate: candAddr, Owner: voter, StakedAmount: big.NewInt(30), StakedDuration: 24 * time.Hour, CreateTime: time.Unix(102, 0), StakeStartTime: time.Unix(102, 0), AutoStake: true},
	}
	contractBuckets := []*VoteBucket{
		{Index: 10, Candidate: candAddr, Owner: voter, StakedAmount: big.NewInt(100), StakedDuration: 24 * time.Hour, CreateTime: time.Unix(200, 0), StakeStartTime: time.Unix(200, 0), AutoStake: true, ContractAddress: contractAddr, UnstakeStartBlockHeight: MaxDurationNumber},
		{Index: 11, Candidate: candAddr, Owner: voter, StakedAmount: big.NewInt(200), StakedDuration: 24 * time.Hour, CreateTime: time.Unix(201, 0), StakeStartTime: time.Unix(201, 0), AutoStake: true, ContractAddress: contractAddr, UnstakeStartBlockHeight: MaxDurationNumber},
	}

	keys := make([][]byte, len(nativeBuckets))
	serialized := make([][]byte, len(nativeBuckets))
	for i, b := range nativeBuckets {
		keys[i] = byteutil.Uint64ToBytesBigEndian(uint64(i))
		var err error
		serialized[i], err = state.Serialize(b)
		r.NoError(err)
	}

	newCtx := func() context.Context {
		reg := protocol.NewRegistry()
		rp := rolldpos.NewProtocol(10, 10, 10)
		r.NoError(rp.Register(reg))
		g := genesis.TestDefault()
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = protocol.WithRegistry(ctx, reg)
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 15})
		return protocol.WithFeatureCtx(ctx)
	}

	newMockSF := func(ctrl *gomock.Controller, height uint64, hasNative bool) *mock_factory.MockFactory {
		sf := mock_factory.NewMockFactory(ctrl)
		sf.EXPECT().Height().Return(height, nil).AnyTimes()
		candCenter, err := NewCandidateCenter(CandidateList{
			{
				Owner:              candAddr,
				Operator:           candAddr,
				Reward:             candAddr,
				Name:               "candA",
				Votes:              big.NewInt(100),
				SelfStakeBucketIdx: candidateNoSelfStakeBucketIndex,
				SelfStake:          big.NewInt(100),
			},
		})
		r.NoError(err)
		sf.EXPECT().ReadView(gomock.Any()).Return(&viewData{
			candCenter: candCenter,
			bucketPool: &BucketPool{total: &totalAmount{amount: big.NewInt(60), count: uint64(len(nativeBuckets))}},
		}, nil).AnyTimes()
		sf.EXPECT().States(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(...protocol.StateOption) (uint64, state.Iterator, error) {
			if !hasNative {
				iter, err := state.NewIterator(nil, nil)
				return height, iter, err
			}
			iter, err := state.NewIterator(keys, serialized)
			return height, iter, err
		}).AnyTimes()
		sf.EXPECT().State(gomock.AssignableToTypeOf(&BucketIndices{}), gomock.Any()).DoAndReturn(func(arg0 any, _ ...protocol.StateOption) (uint64, error) {
			if !hasNative {
				return 0, state.ErrStateNotExist
			}
			*(arg0.(*BucketIndices)) = []uint64{0, 1, 2}
			return height, nil
		}).AnyTimes()
		sf.EXPECT().State(gomock.AssignableToTypeOf(&VoteBucket{}), gomock.Any()).DoAndReturn(func(arg0 any, opts ...protocol.StateOption) (uint64, error) {
			cfg := &protocol.StateConfig{}
			r.NoError(opts[1](cfg))
			idx := byteutil.BytesToUint64BigEndian(cfg.Key[1:])
			*(arg0.(*VoteBucket)) = *nativeBuckets[idx]
			return height, nil
		}).AnyTimes()
		sf.EXPECT().State(gomock.AssignableToTypeOf(&totalBucketCount{}), gomock.Any()).DoAndReturn(func(arg0 any, _ ...protocol.StateOption) (uint64, error) {
			*(arg0.(*totalBucketCount)) = totalBucketCount{count: uint64(len(nativeBuckets))}
			return height, nil
		}).AnyTimes()
		sf.EXPECT().State(gomock.AssignableToTypeOf(&Endorsement{}), gomock.Any()).Return(uint64(0), state.ErrStateNotExist).AnyTimes()
		return sf
	}

	ctx := newCtx()

	t.Run("native only no double pagination", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		sf := newMockSF(ctrl, 15, true)
		stakeSR, err := newCompositeStakingStateReader(nil, sf, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount })
		r.NoError(err)

		// readStateBuckets with offset=1, limit=2 should return indices [1, 2]
		res, h, err := stakeSR.readStateBuckets(ctx, &iotexapi.ReadStakingDataRequest_VoteBuckets{
			Pagination: &iotexapi.PaginationParam{Offset: 1, Limit: 2},
		})
		r.NoError(err)
		r.EqualValues(15, h)
		r.Len(res.Buckets, 2)
		r.EqualValues(1, res.Buckets[0].Index)
		r.EqualValues(2, res.Buckets[1].Index)

		// readStateBucketsByVoter with offset=1, limit=2
		res, h, err = stakeSR.readStateBucketsByVoter(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByVoter{
			VoterAddress: voter.String(),
			Pagination:   &iotexapi.PaginationParam{Offset: 1, Limit: 2},
		})
		r.NoError(err)
		r.EqualValues(15, h)
		r.Len(res.Buckets, 2)
		r.EqualValues(1, res.Buckets[0].Index)
		r.EqualValues(2, res.Buckets[1].Index)

		// readStateBucketsByCandidate with offset=1, limit=2
		res, h, err = stakeSR.readStateBucketsByCandidate(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByCandidate{
			CandName:   "candA",
			Pagination: &iotexapi.PaginationParam{Offset: 1, Limit: 2},
		})
		r.NoError(err)
		r.EqualValues(15, h)
		r.Len(res.Buckets, 2)
		r.EqualValues(1, res.Buckets[0].Index)
		r.EqualValues(2, res.Buckets[1].Index)
	})

	t.Run("composite pagination across native and contract boundary", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		sf := newMockSF(ctrl, 15, true)
		ci := NewMockContractStakingIndexerWithBucketType(ctrl)
		ci.EXPECT().Buckets(uint64(15)).Return(contractBuckets, nil).AnyTimes()
		ci.EXPECT().BucketsByCandidate(candAddr, uint64(15)).Return(contractBuckets, nil).AnyTimes()
		stakeSR, err := newCompositeStakingStateReader(nil, sf, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount }, ci)
		r.NoError(err)

		expectedAll := []uint64{0, 1, 2, 10, 11}
		pages := []struct {
			offset, limit uint32
			want          []uint64
		}{
			{0, 2, []uint64{0, 1}},
			{1, 3, []uint64{1, 2, 10}},
			{2, 3, []uint64{2, 10, 11}},
			{3, 2, []uint64{10, 11}},
			{4, 5, []uint64{11}},
			{5, 5, []uint64{}},
			{1, math.MaxUint32, expectedAll[1:]},
		}

		for _, tc := range pages {
			p := &iotexapi.PaginationParam{Offset: tc.offset, Limit: tc.limit}

			got1, h, err := stakeSR.readStateBuckets(ctx, &iotexapi.ReadStakingDataRequest_VoteBuckets{Pagination: p})
			r.NoError(err)
			r.EqualValues(15, h)
			r.Equal(tc.want, bucketIndices(got1.Buckets))

			got2, h, err := stakeSR.readStateBucketsByVoter(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByVoter{
				VoterAddress: voter.String(),
				Pagination:   p,
			})
			r.NoError(err)
			r.EqualValues(15, h)
			r.Equal(tc.want, bucketIndices(got2.Buckets))

			got3, h, err := stakeSR.readStateBucketsByCandidate(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByCandidate{
				CandName:   "candA",
				Pagination: p,
			})
			r.NoError(err)
			r.EqualValues(15, h)
			r.Equal(tc.want, bucketIndices(got3.Buckets))
		}
	})

	t.Run("contract-only voter and candidate preserve state height", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		sf := newMockSF(ctrl, 15, false)
		ci := NewMockContractStakingIndexerWithBucketType(ctrl)
		ci.EXPECT().Buckets(uint64(15)).Return(contractBuckets, nil).Times(1)
		ci.EXPECT().BucketsByCandidate(candAddr, uint64(15)).Return(contractBuckets, nil).Times(1)
		stakeSR, err := newCompositeStakingStateReader(nil, sf, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount }, ci)
		r.NoError(err)

		got, h, err := stakeSR.readStateBucketsByVoter(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByVoter{
			VoterAddress: voter.String(),
			Pagination:   &iotexapi.PaginationParam{Offset: 1, Limit: 1},
		})
		r.NoError(err)
		r.EqualValues(15, h)
		r.Equal([]uint64{11}, bucketIndices(got.Buckets))

		got, h, err = stakeSR.readStateBucketsByCandidate(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByCandidate{
			CandName:   "candA",
			Pagination: &iotexapi.PaginationParam{Offset: 0, Limit: 2},
		})
		r.NoError(err)
		r.EqualValues(15, h)
		r.Equal([]uint64{10, 11}, bucketIndices(got.Buckets))
	})

	t.Run("composite readStateBuckets avoids mixing stale native indexer snapshot with live contract buckets", func(t *testing.T) {
		testPath, err := testutil.PathOfTempFile("test-composite-height-mismatch")
		r.NoError(err)
		defer testutil.CleanupPath(testPath)
		cfg := db.DefaultConfig
		cfg.DbPath = testPath
		cbi, err := NewStakingCandidatesBucketsIndexer(db.NewBoltDB(cfg))
		r.NoError(err)
		r.NoError(cbi.Start(ctx))
		defer func() { r.NoError(cbi.Stop(ctx)) }()

		// Put a distinct native snapshot at epoch start height 11 (rolldpos 10,10,10 -> epoch 2 starts at 101, wait: epoch 1 is 1..100).
		// Check rolldpos(10, 10, 10): epoch 1 starts at 1, epoch 2 starts at 101.
		staleNative := &iotextypes.VoteBucketList{
			Buckets: []*iotextypes.VoteBucket{{Index: 999}},
		}
		r.NoError(cbi.PutBuckets(1, staleNative))

		// Case 1: mid-epoch height 15 (epochStartHeight = 1 != inputHeight = 15) -> must NOT mix height 1 native snapshot with height 15 contract buckets
		ctrl := gomock.NewController(t)
		sfMid := newMockSF(ctrl, 15, true)
		ciMid := NewMockContractStakingIndexerWithBucketType(ctrl)
		ciMid.EXPECT().Buckets(uint64(15)).Return(contractBuckets, nil).Times(1)
		stakeSRMid, err := newCompositeStakingStateReader(cbi, sfMid, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount }, ciMid)
		r.NoError(err)

		got, h, err := stakeSRMid.readStateBuckets(ctx, &iotexapi.ReadStakingDataRequest_VoteBuckets{
			Pagination: &iotexapi.PaginationParam{Offset: 0, Limit: 10},
		})
		r.NoError(err)
		r.EqualValues(15, h)
		r.Equal([]uint64{0, 1, 2, 10, 11}, bucketIndices(got.Buckets))

		// Case 2: epoch boundary height 101 where indexer only has height 1 -> must fall back to nativeSR at 101
		sfLag := newMockSF(ctrl, 101, true)
		ciLag := NewMockContractStakingIndexerWithBucketType(ctrl)
		ciLag.EXPECT().Buckets(uint64(101)).Return(contractBuckets, nil).Times(1)
		stakeSRLag, err := newCompositeStakingStateReader(cbi, sfLag, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount }, ciLag)
		r.NoError(err)

		got, h, err = stakeSRLag.readStateBuckets(ctx, &iotexapi.ReadStakingDataRequest_VoteBuckets{
			Pagination: &iotexapi.PaginationParam{Offset: 0, Limit: 10},
		})
		r.NoError(err)
		r.EqualValues(101, h)
		r.Equal([]uint64{0, 1, 2, 10, 11}, bucketIndices(got.Buckets))

		// Case 3: epoch boundary height 101 where indexer HAS height 101 -> uses indexer snapshot at 101 and paginates once
		exactNative := &iotextypes.VoteBucketList{
			Buckets: []*iotextypes.VoteBucket{{Index: 500}, {Index: 501}},
		}
		r.NoError(cbi.PutBuckets(101, exactNative))

		sfExact := newMockSF(ctrl, 101, true)
		ciExact := NewMockContractStakingIndexerWithBucketType(ctrl)
		ciExact.EXPECT().Buckets(uint64(101)).Return(contractBuckets, nil).Times(1)
		stakeSRExact, err := newCompositeStakingStateReader(cbi, sfExact, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount }, ciExact)
		r.NoError(err)

		got, h, err = stakeSRExact.readStateBuckets(ctx, &iotexapi.ReadStakingDataRequest_VoteBuckets{
			Pagination: &iotexapi.PaginationParam{Offset: 1, Limit: 2},
		})
		r.NoError(err)
		r.EqualValues(101, h)
		r.Equal([]uint64{501, 10}, bucketIndices(got.Buckets))

		// Case 4: native-only with nativeIndexer -> paginates once without double-slicing
		stakeSRNativeIdx, err := newCompositeStakingStateReader(cbi, sfExact, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount })
		r.NoError(err)

		got, h, err = stakeSRNativeIdx.readStateBuckets(ctx, &iotexapi.ReadStakingDataRequest_VoteBuckets{
			Pagination: &iotexapi.PaginationParam{Offset: 1, Limit: 1},
		})
		r.NoError(err)
		r.EqualValues(101, h)
		r.Equal([]uint64{501}, bucketIndices(got.Buckets))
	})

	t.Run("composite readStateBuckets falls back to nativeSR before earliest indexer snapshot", func(t *testing.T) {
		r := require.New(t)
		testPath, err := testutil.PathOfTempFile("test-composite-unindexed-earlier")
		r.NoError(err)
		defer testutil.CleanupPath(testPath)
		cfg := db.DefaultConfig
		cfg.DbPath = testPath
		cbi, err := NewStakingCandidatesBucketsIndexer(db.NewBoltDB(cfg))
		r.NoError(err)
		r.NoError(cbi.Start(ctx))
		defer func() { r.NoError(cbi.Stop(ctx)) }()

		// First indexed snapshot is at epoch 3 start height 201 (even an empty
		// snapshot writes a key because Hash160b(nil) is non-zero).
		r.NoError(cbi.PutBuckets(201, &iotextypes.VoteBucketList{}))

		// Querying epoch 2 start height 101 (< 201, before earliest snapshot)
		// must return ok=false from the indexer and fall back to nativeSR.
		bkts, ok, err := cbi.getAllBucketsAtExactHeight(101)
		r.NoError(err)
		r.False(ok)
		r.Nil(bkts)

		// Querying height 201 (an indexed empty snapshot) must return ok=true with 0 buckets.
		bkts, ok, err = cbi.getAllBucketsAtExactHeight(201)
		r.NoError(err)
		r.True(ok)
		r.Empty(bkts.Buckets)

		ctrl := gomock.NewController(t)
		sfHist := newMockSF(ctrl, 101, true)
		ciHist := NewMockContractStakingIndexerWithBucketType(ctrl)
		ciHist.EXPECT().Buckets(uint64(101)).Return(contractBuckets, nil).Times(1)
		stakeSRHist, err := newCompositeStakingStateReader(cbi, sfHist, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount }, ciHist)
		r.NoError(err)

		got, h, err := stakeSRHist.readStateBuckets(ctx, &iotexapi.ReadStakingDataRequest_VoteBuckets{
			Pagination: &iotexapi.PaginationParam{Offset: 0, Limit: 10},
		})
		r.NoError(err)
		r.EqualValues(101, h)
		r.Equal([]uint64{0, 1, 2, 10, 11}, bucketIndices(got.Buckets))
	})
}

func TestCandidateStateReaderDeterministicPaginationAndMissingCandidateHeight(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	sf := mock_factory.NewMockFactory(ctrl)
	sf.EXPECT().Height().Return(uint64(42), nil).AnyTimes()

	cands := make(CandidateList, 0, 10)
	expectedIDs := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		addr := identityset.Address(i)
		cands = append(cands, &Candidate{
			Owner:              addr,
			Operator:           addr,
			Reward:             addr,
			Name:               fmt.Sprintf("cand-%02d", i),
			Votes:              big.NewInt(int64(i + 1)),
			SelfStakeBucketIdx: candidateNoSelfStakeBucketIndex,
			SelfStake:          big.NewInt(int64(i + 1)),
		})
		expectedIDs = append(expectedIDs, addr.String())
	}
	sort.Strings(expectedIDs)

	candCenter, err := NewCandidateCenter(cands)
	r.NoError(err)
	sf.EXPECT().ReadView(gomock.Any()).Return(&viewData{
		candCenter: candCenter,
		bucketPool: &BucketPool{total: &totalAmount{amount: big.NewInt(0)}},
	}, nil).AnyTimes()

	csr, err := ConstructBaseView(sf)
	r.NoError(err)

	ctx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), genesis.TestDefault()),
		protocol.BlockCtx{BlockHeight: 42},
	))

	// Repeatedly read all pages and verify identical deterministic order.
	for iter := 0; iter < 20; iter++ {
		var collected []string
		for offset := uint32(0); offset < 10; offset += 3 {
			list, h, err := csr.readStateCandidates(ctx, &iotexapi.ReadStakingDataRequest_Candidates{
				Pagination: &iotexapi.PaginationParam{Offset: offset, Limit: 3},
			})
			r.NoError(err)
			r.EqualValues(42, h)
			for _, c := range list.Candidates {
				collected = append(collected, c.Id)
			}
		}
		r.Equal(expectedIDs, collected)
	}

	// Missing candidate returns current state height (42), not 0.
	bkts, h, err := csr.readStateBucketsByCandidate(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByCandidate{
		CandName:   "nonexistent",
		Pagination: &iotexapi.PaginationParam{Offset: 0, Limit: 10},
	})
	r.NoError(err)
	r.EqualValues(42, h)
	r.Empty(bkts.Buckets)
}

func TestCandidatesBucketsIndexerConcurrentReadWriteRace(t *testing.T) {
	r := require.New(t)
	testPath, err := testutil.PathOfTempFile("test-cbi-race")
	r.NoError(err)
	defer testutil.CleanupPath(testPath)

	cfg := db.DefaultConfig
	cfg.DbPath = testPath
	cbi, err := NewStakingCandidatesBucketsIndexer(db.NewBoltDB(cfg))
	r.NoError(err)
	ctx := context.Background()
	r.NoError(cbi.Start(ctx))
	defer func() { r.NoError(cbi.Stop(ctx)) }()

	const iterations = 40
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for h := uint64(1); h <= iterations; h++ {
			cands := &iotextypes.CandidateListV2{
				Candidates: []*iotextypes.CandidateV2{
					{OwnerAddress: fmt.Sprintf("owner-%d", h), Id: fmt.Sprintf("owner-%d", h)},
				},
			}
			bkts := &iotextypes.VoteBucketList{
				Buckets: []*iotextypes.VoteBucket{{Index: h}},
			}
			r.NoError(cbi.PutCandidates(h, cands))
			r.NoError(cbi.PutBuckets(h, bkts))
		}
	}()

	for reader := 0; reader < 4; reader++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				h := uint64(i%iterations + 1)
				_, _, err := cbi.GetCandidates(h, 0, 10)
				r.NoError(err)
				_, _, err = cbi.GetBuckets(h, 0, 10)
				r.NoError(err)
				_, _, err = cbi.getAllBucketsAtExactHeight(h)
				r.NoError(err)
			}
		}()
	}
	wg.Wait()
}

func bucketIndices(bkts []*iotextypes.VoteBucket) []uint64 {
	res := make([]uint64, len(bkts))
	for i, b := range bkts {
		res[i] = b.Index
	}
	return res
}

var _ address.Address = identityset.Address(0)
