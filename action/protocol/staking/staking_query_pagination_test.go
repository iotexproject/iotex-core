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
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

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

	newMockSF := func(ctrl *gomock.Controller, height uint64, hasNative bool) *mock_factory.MockFactory {
		var h atomic.Uint64
		h.Store(height)
		cands := CandidateList{{
			Owner:              candAddr,
			Operator:           candAddr,
			Reward:             candAddr,
			Name:               "candA",
			Votes:              big.NewInt(100),
			SelfStakeBucketIdx: candidateNoSelfStakeBucketIndex,
			SelfStake:          big.NewInt(100),
		}}
		return newDynamicMockSF(t, ctrl, &h, func() []*VoteBucket {
			if !hasNative {
				return nil
			}
			return nativeBuckets
		}, nil, cands)
	}

	ctx := newTestStakingContext(t, 15)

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

// mapContractStakingIndexer is a real Go map-backed ContractStakingIndexer
// whose Buckets and BucketsByCandidate iterate a Go map without sorting,
// exercising composite pagination against randomized map iteration order.
type mapContractStakingIndexer struct {
	ContractStakingIndexer
	heightFn func() uint64
	buckets  map[uint64]*VoteBucket
}

func (m *mapContractStakingIndexer) StartHeight() uint64     { return 1 }
func (m *mapContractStakingIndexer) Height() (uint64, error) { return m.heightFn(), nil }
func (m *mapContractStakingIndexer) Buckets(uint64) ([]*VoteBucket, error) {
	res := make([]*VoteBucket, 0, len(m.buckets))
	for _, b := range m.buckets {
		res = append(res, b)
	}
	return res, nil
}
func (m *mapContractStakingIndexer) BucketsByCandidate(cand address.Address, _ uint64) ([]*VoteBucket, error) {
	res := make([]*VoteBucket, 0, len(m.buckets))
	for _, b := range m.buckets {
		if address.Equal(b.Candidate, cand) {
			res = append(res, b)
		}
	}
	return res, nil
}

func newTestStakingContext(t *testing.T, height uint64) context.Context {
	t.Helper()
	reg := protocol.NewRegistry()
	require.NoError(t, rolldpos.NewProtocol(10, 10, 10).Register(reg))
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	ctx = protocol.WithRegistry(ctx, reg)
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
	return protocol.WithFeatureCtx(ctx)
}

func newDynamicMockSF(t *testing.T, ctrl *gomock.Controller, height *atomic.Uint64, bucketsFn func() []*VoteBucket, loadCount *atomic.Int64, cands CandidateList) *mock_factory.MockFactory {
	t.Helper()
	sf := mock_factory.NewMockFactory(ctrl)
	candCenter, err := NewCandidateCenter(cands)
	require.NoError(t, err)
	sf.EXPECT().Height().DoAndReturn(func() (uint64, error) { return height.Load(), nil }).AnyTimes()
	sf.EXPECT().ReadView(gomock.Any()).DoAndReturn(func(string) (any, error) {
		return &viewData{
			candCenter: candCenter,
			bucketPool: &BucketPool{total: &totalAmount{amount: big.NewInt(0), count: uint64(len(bucketsFn()))}},
		}, nil
	}).AnyTimes()
	sf.EXPECT().States(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(...protocol.StateOption) (uint64, state.Iterator, error) {
		if loadCount != nil {
			loadCount.Add(1)
		}
		bkts := bucketsFn()
		keys := make([][]byte, len(bkts))
		vals := make([][]byte, len(bkts))
		for i, b := range bkts {
			keys[i] = byteutil.Uint64ToBytesBigEndian(b.Index)
			var err error
			vals[i], err = state.Serialize(b)
			require.NoError(t, err)
		}
		iter, err := state.NewIterator(keys, vals)
		return height.Load(), iter, err
	}).AnyTimes()
	sf.EXPECT().State(gomock.AssignableToTypeOf(&BucketIndices{}), gomock.Any()).DoAndReturn(func(arg0 any, _ ...protocol.StateOption) (uint64, error) {
		bkts := bucketsFn()
		if len(bkts) == 0 {
			return 0, state.ErrStateNotExist
		}
		idxs := make(BucketIndices, len(bkts))
		for i, b := range bkts {
			idxs[i] = b.Index
		}
		*(arg0.(*BucketIndices)) = idxs
		return height.Load(), nil
	}).AnyTimes()
	sf.EXPECT().State(gomock.AssignableToTypeOf(&VoteBucket{}), gomock.Any()).DoAndReturn(func(arg0 any, opts ...protocol.StateOption) (uint64, error) {
		cfg := &protocol.StateConfig{}
		require.NoError(t, opts[1](cfg))
		idx := byteutil.BytesToUint64BigEndian(cfg.Key[1:])
		for _, b := range bucketsFn() {
			if b.Index == idx {
				*(arg0.(*VoteBucket)) = *b
				return height.Load(), nil
			}
		}
		return height.Load(), state.ErrStateNotExist
	}).AnyTimes()
	sf.EXPECT().State(gomock.AssignableToTypeOf(&totalBucketCount{}), gomock.Any()).DoAndReturn(func(arg0 any, _ ...protocol.StateOption) (uint64, error) {
		*(arg0.(*totalBucketCount)) = totalBucketCount{count: uint64(len(bucketsFn()))}
		return height.Load(), nil
	}).AnyTimes()
	sf.EXPECT().State(gomock.AssignableToTypeOf(&Endorsement{}), gomock.Any()).Return(uint64(0), state.ErrStateNotExist).AnyTimes()
	return sf
}

func TestCompositeContractBucketsMapOrderPagination(t *testing.T) {
	r := require.New(t)
	voter := identityset.Address(1)
	candAddr := identityset.Address(2)
	contractAddr := "io10a298zmzvrt4guq79a9f4x7qedj59y7ery84he"

	const (
		nativeCount   = 10
		contractCount = 220
		pageSize      = 25
	)
	nativeBkts := make([]*VoteBucket, nativeCount)
	want := make([]uint64, 0, nativeCount+contractCount)
	for i := 0; i < nativeCount; i++ {
		nativeBkts[i] = &VoteBucket{
			Index: uint64(i), Candidate: candAddr, Owner: voter,
			StakedAmount: big.NewInt(10), StakedDuration: 24 * time.Hour,
			CreateTime: time.Unix(100, 0), StakeStartTime: time.Unix(100, 0), AutoStake: true,
		}
		want = append(want, uint64(i))
	}
	contractMap := make(map[uint64]*VoteBucket, contractCount)
	for i := 1; i <= contractCount; i++ {
		id := uint64(i)
		contractMap[id] = &VoteBucket{
			Index: id, Candidate: candAddr, Owner: voter,
			StakedAmount: big.NewInt(100), StakedDuration: 24 * time.Hour,
			CreateTime: time.Unix(200, 0), StakeStartTime: time.Unix(200, 0), AutoStake: true,
			ContractAddress: contractAddr, UnstakeStartBlockHeight: MaxDurationNumber,
		}
		want = append(want, id)
	}

	var h atomic.Uint64
	h.Store(15)
	cands := CandidateList{{
		Owner: candAddr, Operator: candAddr, Reward: candAddr, Name: "candA",
		Votes: big.NewInt(100), SelfStakeBucketIdx: candidateNoSelfStakeBucketIndex, SelfStake: big.NewInt(100),
	}}
	sf := newDynamicMockSF(t, gomock.NewController(t), &h, func() []*VoteBucket { return nativeBkts }, nil, cands)
	ci := &mapContractStakingIndexer{heightFn: h.Load, buckets: contractMap}
	stakeSR, err := newCompositeStakingStateReader(nil, sf, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount }, ci)
	r.NoError(err)
	ctx := newTestStakingContext(t, 15)

	collectAll := func(fetch func(offset, limit uint32) (*iotextypes.VoteBucketList, uint64, error)) []uint64 {
		var got []uint64
		for offset := uint32(0); ; offset += pageSize {
			page, gotH, err := fetch(offset, pageSize)
			r.NoError(err)
			r.EqualValues(15, gotH)
			if len(page.Buckets) == 0 {
				break
			}
			got = append(got, bucketIndices(page.Buckets)...)
		}
		return got
	}

	for run := 0; run < 5; run++ {
		r.Equal(want, collectAll(func(offset, limit uint32) (*iotextypes.VoteBucketList, uint64, error) {
			return stakeSR.readStateBuckets(ctx, &iotexapi.ReadStakingDataRequest_VoteBuckets{
				Pagination: &iotexapi.PaginationParam{Offset: offset, Limit: limit},
			})
		}))
		r.Equal(want, collectAll(func(offset, limit uint32) (*iotextypes.VoteBucketList, uint64, error) {
			return stakeSR.readStateBucketsByVoter(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByVoter{
				VoterAddress: voter.String(),
				Pagination:   &iotexapi.PaginationParam{Offset: offset, Limit: limit},
			})
		}))
		r.Equal(want, collectAll(func(offset, limit uint32) (*iotextypes.VoteBucketList, uint64, error) {
			return stakeSR.readStateBucketsByCandidate(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByCandidate{
				CandName:   "candA",
				Pagination: &iotexapi.PaginationParam{Offset: offset, Limit: limit},
			})
		}))
	}
}

func TestCandidatesBucketsIndexerSortedPagination(t *testing.T) {
	r := require.New(t)
	testPath, err := testutil.PathOfTempFile("test-cbi-sorted-candidates")
	r.NoError(err)
	defer testutil.CleanupPath(testPath)
	cfg := db.DefaultConfig
	cfg.DbPath = testPath
	cbi, err := NewStakingCandidatesBucketsIndexer(db.NewBoltDB(cfg))
	r.NoError(err)
	ctx := newTestStakingContext(t, 15)
	r.NoError(cbi.Start(ctx))
	defer func() { r.NoError(cbi.Stop(ctx)) }()

	// Store intentionally unsorted candidates, including one legacy entry with
	// empty Id (must backfill from OwnerAddress before sorting) and duplicate Id
	// entries that tie-break by Name.
	unsorted := []*iotextypes.CandidateV2{
		{OwnerAddress: "io1zzz", Id: "io1zzz", Name: "z-cand", TotalWeightedVotes: "10"},
		{OwnerAddress: "io1mmm", Id: "", Name: "m-legacy", TotalWeightedVotes: "20"},
		{OwnerAddress: "io1bbb", Id: "io1bbb", Name: "b-second", TotalWeightedVotes: "30"},
		{OwnerAddress: "io1aaa", Id: "io1aaa", Name: "a-cand", TotalWeightedVotes: "40"},
		{OwnerAddress: "io1bbb", Id: "io1bbb", Name: "b-first", TotalWeightedVotes: "50"},
		{OwnerAddress: "io1ccc", Id: "io1ccc", Name: "c-cand", TotalWeightedVotes: "60"},
	}
	r.NoError(cbi.PutCandidates(1, &iotextypes.CandidateListV2{Candidates: unsorted}))

	var h atomic.Uint64
	h.Store(15)
	sf := newDynamicMockSF(t, gomock.NewController(t), &h, func() []*VoteBucket { return nil }, nil, nil)
	stakeSR, err := newCompositeStakingStateReader(cbi, sf, func(v *VoteBucket, _ bool) *big.Int { return v.StakedAmount })
	r.NoError(err)

	want := []string{
		"io1aaa/a-cand",
		"io1bbb/b-first",
		"io1bbb/b-second",
		"io1ccc/c-cand",
		"io1mmm/m-legacy",
		"io1zzz/z-cand",
	}
	var got []string
	for offset := uint32(0); offset < uint32(len(want)); offset += 2 {
		page, gotH, err := stakeSR.readStateCandidates(ctx, &iotexapi.ReadStakingDataRequest_Candidates{
			Pagination: &iotexapi.PaginationParam{Offset: offset, Limit: 2},
		})
		r.NoError(err)
		r.EqualValues(1, gotH)
		for _, c := range page.Candidates {
			got = append(got, c.Id+"/"+c.Name)
		}
	}
	r.Equal(want, got)
}

func TestNativeBucketsCacheAcrossPaginatedReadState(t *testing.T) {
	r := require.New(t)
	voter := identityset.Address(1)
	candAddr := identityset.Address(2)
	contractAddr := "io10a298zmzvrt4guq79a9f4x7qedj59y7ery84he"

	makeBucket := func(idx uint64, contract string) *VoteBucket {
		return &VoteBucket{
			Index: idx, Candidate: candAddr, Owner: voter,
			StakedAmount: big.NewInt(10), StakedDuration: 24 * time.Hour,
			CreateTime: time.Unix(100, 0), StakeStartTime: time.Unix(100, 0),
			AutoStake: true, ContractAddress: contract, UnstakeStartBlockHeight: MaxDurationNumber,
		}
	}

	var (
		mu         sync.RWMutex
		nativeBkts = []*VoteBucket{makeBucket(0, ""), makeBucket(1, ""), makeBucket(2, ""), makeBucket(3, "")}
		height     atomic.Uint64
		loadCount  atomic.Int64
	)
	height.Store(15)
	getNative := func() []*VoteBucket {
		mu.RLock()
		defer mu.RUnlock()
		return append([]*VoteBucket(nil), nativeBkts...)
	}

	contractMap := map[uint64]*VoteBucket{10: makeBucket(10, contractAddr), 11: makeBucket(11, contractAddr)}
	sf := newDynamicMockSF(t, gomock.NewController(t), &height, getNative, &loadCount, nil)
	ci := &mapContractStakingIndexer{heightFn: height.Load, buckets: contractMap}
	p := &Protocol{contractStakingIndexerV2: ci}
	ctx := newTestStakingContext(t, 15)

	readPage := func(offset, limit uint32) (*iotextypes.VoteBucketList, uint64) {
		mBytes, err := proto.Marshal(&iotexapi.ReadStakingDataMethod{Method: iotexapi.ReadStakingDataMethod_COMPOSITE_BUCKETS})
		r.NoError(err)
		aBytes, err := proto.Marshal(&iotexapi.ReadStakingDataRequest{
			Request: &iotexapi.ReadStakingDataRequest_Buckets{
				Buckets: &iotexapi.ReadStakingDataRequest_VoteBuckets{
					Pagination: &iotexapi.PaginationParam{Offset: offset, Limit: limit},
				},
			},
		})
		r.NoError(err)
		raw, gotH, err := p.ReadState(ctx, sf, mBytes, aBytes)
		r.NoError(err)
		var out iotextypes.VoteBucketList
		r.NoError(proto.Unmarshal(raw, &out))
		return &out, gotH
	}

	// 5 consecutive paginated ReadState calls at height 15 (native-only, boundary,
	// and pure contract-bucket pages) must load native buckets from DB only ONCE.
	pages := []struct {
		offset, limit uint32
		want          []uint64
	}{
		{0, 2, []uint64{0, 1}},
		{2, 2, []uint64{2, 3}},
		{3, 2, []uint64{3, 10}},
		{4, 2, []uint64{10, 11}},
		{5, 2, []uint64{11}},
	}
	for _, tc := range pages {
		out, gotH := readPage(tc.offset, tc.limit)
		r.EqualValues(15, gotH)
		r.Equal(tc.want, bucketIndices(out.Buckets))
	}
	r.EqualValues(1, loadCount.Load())

	// Concurrent readers at the same height stay race-free and hit the cache.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, gotH := readPage(0, 6)
			r.EqualValues(15, gotH)
			r.Equal([]uint64{0, 1, 2, 3, 10, 11}, bucketIndices(out.Buckets))
		}()
	}
	wg.Wait()
	r.EqualValues(1, loadCount.Load())

	// Advancing height invalidates the cache and refreshes native buckets once.
	mu.Lock()
	nativeBkts = append(nativeBkts, makeBucket(4, ""))
	mu.Unlock()
	height.Store(16)
	ctx = newTestStakingContext(t, 16)

	out, gotH := readPage(3, 3)
	r.EqualValues(16, gotH)
	r.Equal([]uint64{3, 4, 10}, bucketIndices(out.Buckets))
	out, gotH = readPage(4, 3)
	r.EqualValues(16, gotH)
	r.Equal([]uint64{4, 10, 11}, bucketIndices(out.Buckets))
	r.EqualValues(2, loadCount.Load())
}

func TestNativeBucketsCacheIsolationAndCommitBoundarySafety(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	voter := identityset.Address(1)
	candAddr := identityset.Address(2)
	makeBucket := func(idx uint64) *VoteBucket {
		return &VoteBucket{
			Index: idx, Candidate: candAddr, Owner: voter,
			StakedAmount: big.NewInt(10), StakedDuration: 24 * time.Hour,
			CreateTime: time.Unix(100, 0), StakeStartTime: time.Unix(100, 0), AutoStake: true,
		}
	}

	readAll := func(p *Protocol, sr protocol.StateReader, h uint64) ([]uint64, uint64) {
		mBytes, err := proto.Marshal(&iotexapi.ReadStakingDataMethod{Method: iotexapi.ReadStakingDataMethod_BUCKETS})
		r.NoError(err)
		aBytes, err := proto.Marshal(&iotexapi.ReadStakingDataRequest{
			Request: &iotexapi.ReadStakingDataRequest_Buckets{
				Buckets: &iotexapi.ReadStakingDataRequest_VoteBuckets{
					Pagination: &iotexapi.PaginationParam{Offset: 0, Limit: 10},
				},
			},
		})
		r.NoError(err)
		raw, gotH, err := p.ReadState(newTestStakingContext(t, h), sr, mBytes, aBytes)
		r.NoError(err)
		var out iotextypes.VoteBucketList
		r.NoError(proto.Unmarshal(raw, &out))
		return bucketIndices(out.Buckets), gotH
	}

	p := &Protocol{}

	// 1. Height 0 is never cached across calls.
	var h0 atomic.Uint64
	var loads0 atomic.Int64
	bkts0 := []*VoteBucket{makeBucket(0)}
	sf0 := newDynamicMockSF(t, ctrl, &h0, func() []*VoteBucket { return bkts0 }, &loads0, nil)
	got, _ := readAll(p, sf0, 0)
	r.Equal([]uint64{0}, got)
	bkts0 = append(bkts0, makeBucket(1))
	got, _ = readAll(p, sf0, 0)
	r.Equal([]uint64{0, 1}, got)
	r.EqualValues(2, loads0.Load())

	// 2. Two distinct StateReader instances at the same height do not cross-contaminate.
	var h15 atomic.Uint64
	h15.Store(15)
	sfA := newDynamicMockSF(t, ctrl, &h15, func() []*VoteBucket { return []*VoteBucket{makeBucket(1)} }, nil, nil)
	sfB := newDynamicMockSF(t, ctrl, &h15, func() []*VoteBucket { return []*VoteBucket{makeBucket(2), makeBucket(3)} }, nil, nil)
	gotA, _ := readAll(p, sfA, 15)
	gotB, _ := readAll(p, sfB, 15)
	r.Equal([]uint64{1}, gotA)
	r.Equal([]uint64{2, 3}, gotB)

	// 3. Commit-boundary race (Height() == 20 before States() commits at 21)
	// must NOT poison the cache for height 21.
	var hRace atomic.Uint64
	hRace.Store(20)
	var raceLoads atomic.Int64
	sfRace := newDynamicMockSF(t, ctrl, &hRace, func() []*VoteBucket {
		if raceLoads.Load() == 1 && hRace.Load() == 20 {
			hRace.Store(21)
			return []*VoteBucket{makeBucket(0)}
		}
		if hRace.Load() == 20 {
			return []*VoteBucket{makeBucket(0)}
		}
		return []*VoteBucket{makeBucket(0), makeBucket(1)}
	}, &raceLoads, nil)
	gotRace, gotH := readAll(p, sfRace, 20)
	r.EqualValues(21, gotH)
	r.Equal([]uint64{0}, gotRace)
	gotNext, gotH := readAll(p, sfRace, 21)
	r.EqualValues(21, gotH)
	r.Equal([]uint64{0, 1}, gotNext)
	r.EqualValues(2, raceLoads.Load())

	// 4. Mutable StateManager bypasses nativeBucketsCache even when height > 0.
	var hSM atomic.Uint64
	hSM.Store(30)
	var loadsSM atomic.Int64
	bktsSM := []*VoteBucket{makeBucket(7)}
	sfSM := newDynamicMockSF(t, ctrl, &hSM, func() []*VoteBucket { return bktsSM }, &loadsSM, nil)
	mgr := &stateManagerReader{StateReader: sfSM}
	gotSM, _ := readAll(p, mgr, 30)
	r.Equal([]uint64{7}, gotSM)
	bktsSM = append(bktsSM, makeBucket(8))
	gotSM, _ = readAll(p, mgr, 30)
	r.Equal([]uint64{7, 8}, gotSM)
	r.EqualValues(2, loadsSM.Load())
}

type stateManagerReader struct {
	protocol.StateReader
	protocol.StateManager
}

func (s *stateManagerReader) Height() (uint64, error) { return s.StateReader.Height() }
func (s *stateManagerReader) State(v any, opts ...protocol.StateOption) (uint64, error) {
	return s.StateReader.State(v, opts...)
}
func (s *stateManagerReader) States(opts ...protocol.StateOption) (uint64, state.Iterator, error) {
	return s.StateReader.States(opts...)
}
func (s *stateManagerReader) ReadView(name string) (protocol.View, error) {
	return s.StateReader.ReadView(name)
}

var _ address.Address = identityset.Address(0)
