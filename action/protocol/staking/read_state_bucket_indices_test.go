// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_factory"
)

// sequentialBucketIndices returns n distinct indices 0..n-1
func sequentialBucketIndices(n int) []uint64 {
	indices := make([]uint64, n)
	for i := range indices {
		indices[i] = uint64(i)
	}
	return indices
}

// repeatedBucketIndices returns n copies of the same index
func repeatedBucketIndices(n int, index uint64) []uint64 {
	indices := make([]uint64, n)
	for i := range indices {
		indices[i] = index
	}
	return indices
}

func TestNormalizeReadStateBucketIndices(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		r := require.New(t)
		got, err := normalizeReadStateBucketIndices(nil)
		r.NoError(err)
		r.Empty(got)
		got, err = normalizeReadStateBucketIndices([]uint64{})
		r.NoError(err)
		r.Empty(got)
	})
	t.Run("unique within limit is unchanged", func(t *testing.T) {
		r := require.New(t)
		for _, indices := range [][]uint64{
			{7},
			{3, 1, 2},
			{9, 0, 5, 4},
			sequentialBucketIndices(maxReadStateBucketIndices - 1),
			sequentialBucketIndices(maxReadStateBucketIndices),
		} {
			got, err := normalizeReadStateBucketIndices(indices)
			r.NoError(err)
			r.Equal(indices, got)
		}
	})
	t.Run("duplicates are dropped in first-seen order", func(t *testing.T) {
		r := require.New(t)
		got, err := normalizeReadStateBucketIndices([]uint64{5, 3, 5, 1, 3, 3, 0, 1, 5})
		r.NoError(err)
		r.Equal([]uint64{5, 3, 1, 0}, got)

		got, err = normalizeReadStateBucketIndices([]uint64{2, 2})
		r.NoError(err)
		r.Equal([]uint64{2}, got)

		// the limit counts raw entries, so a full list of repeats is still accepted
		got, err = normalizeReadStateBucketIndices(repeatedBucketIndices(maxReadStateBucketIndices, 42))
		r.NoError(err)
		r.Equal([]uint64{42}, got)
	})
	t.Run("input is not modified", func(t *testing.T) {
		r := require.New(t)
		indices := []uint64{4, 4, 2, 4, 2}
		_, err := normalizeReadStateBucketIndices(indices)
		r.NoError(err)
		r.Equal([]uint64{4, 4, 2, 4, 2}, indices)
	})
	t.Run("over limit is rejected", func(t *testing.T) {
		r := require.New(t)
		for _, indices := range [][]uint64{
			sequentialBucketIndices(maxReadStateBucketIndices + 1),
			// repeats would collapse to a single index, but must not get that far
			repeatedBucketIndices(maxReadStateBucketIndices+1, 0),
			sequentialBucketIndices(10 * maxReadStateBucketIndices),
		} {
			got, err := normalizeReadStateBucketIndices(indices)
			r.ErrorIs(err, ErrTooManyBucketIndices)
			r.Nil(got)
		}
	})
}

func TestReadStateBucketByIndicesNormalized(t *testing.T) {
	nativeBuckets := make([]*VoteBucket, 3)
	for i := range nativeBuckets {
		nativeBuckets[i] = &VoteBucket{
			Index:          uint64(i),
			Candidate:      identityset.Address(1),
			Owner:          identityset.Address(i + 1),
			StakedAmount:   big.NewInt(int64(10 * (i + 1))),
			StakedDuration: time.Hour * 24,
			CreateTime:     time.Now(),
			StakeStartTime: time.Now(),
			AutoStake:      true,
		}
	}
	contractBuckets := make([]*VoteBucket, 3)
	for i := range contractBuckets {
		contractBuckets[i] = &VoteBucket{
			Index:                   uint64(i),
			Candidate:               identityset.Address(1),
			Owner:                   identityset.Address(i + 1),
			StakedAmount:            big.NewInt(int64(100 * (i + 1))),
			StakedDuration:          time.Hour * 24,
			CreateTime:              time.Now(),
			StakeStartTime:          time.Now(),
			AutoStake:               true,
			ContractAddress:         "io10a298zmzvrt4guq79a9f4x7qedj59y7ery84he",
			UnstakeStartBlockHeight: MaxDurationNumber,
		}
	}

	// prepare builds a composite reader over a mocked state factory and two
	// mocked contract indexers. Neither the factory's State() nor the indexers'
	// BucketsByIndices() has any expectation here, so any bucket read that a
	// subtest does not explicitly allow fails the test.
	prepare := func(t *testing.T) (*mock_factory.MockFactory, []*MockContractStakingIndexerWithBucketType, *compositeStakingStateReader) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		sf := mock_factory.NewMockFactory(ctrl)
		sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
		candCenter, err := NewCandidateCenter(CandidateList{})
		r.NoError(err)
		sf.EXPECT().ReadView(gomock.Any()).Return(&viewData{
			candCenter: candCenter,
			bucketPool: &BucketPool{total: &totalAmount{amount: big.NewInt(0)}},
		}, nil).Times(1)
		indexers := []*MockContractStakingIndexerWithBucketType{
			NewMockContractStakingIndexerWithBucketType(ctrl),
			NewMockContractStakingIndexerWithBucketType(ctrl),
		}
		stakeSR, err := newCompositeStakingStateReader(nil, sf, func(v *VoteBucket, _ bool) *big.Int {
			return v.StakedAmount
		}, indexers[0], indexers[1])
		r.NoError(err)
		return sf, indexers, stakeSR
	}
	// expectNativeReads allows native bucket reads and records the order of the
	// bucket indices that are actually loaded from state
	expectNativeReads := func(sf *mock_factory.MockFactory) *[]uint64 {
		read := []uint64{}
		sf.EXPECT().State(gomock.AssignableToTypeOf(&VoteBucket{}), gomock.Any()).DoAndReturn(func(arg0 any, arg1 ...protocol.StateOption) (uint64, error) {
			cfg := &protocol.StateConfig{}
			if err := arg1[1](cfg); err != nil {
				return 0, err
			}
			idx := byteutil.BytesToUint64BigEndian(cfg.Key[1:])
			read = append(read, idx)
			if idx >= uint64(len(nativeBuckets)) {
				return 0, state.ErrStateNotExist
			}
			*arg0.(*VoteBucket) = *nativeBuckets[idx]
			return 1, nil
		}).AnyTimes()
		sf.EXPECT().State(gomock.AssignableToTypeOf(&totalBucketCount{}), gomock.Any()).DoAndReturn(func(arg0 any, _ ...protocol.StateOption) (uint64, error) {
			*arg0.(*totalBucketCount) = totalBucketCount{count: uint64(len(nativeBuckets))}
			return 1, nil
		}).AnyTimes()
		sf.EXPECT().State(gomock.AssignableToTypeOf(&Endorsement{}), gomock.Any()).Return(uint64(0), state.ErrStateNotExist).AnyTimes()
		return &read
	}
	// expectContractReads allows one BucketsByIndices call on every indexer and
	// records the indices each of them was handed
	expectContractReads := func(indexers []*MockContractStakingIndexerWithBucketType) *[][]uint64 {
		got := [][]uint64{}
		for _, indexer := range indexers {
			indexer.EXPECT().BucketsByIndices(gomock.Any(), gomock.Any()).DoAndReturn(func(indices []uint64, _ uint64) ([]*VoteBucket, error) {
				got = append(got, append([]uint64{}, indices...))
				buckets := []*VoteBucket{}
				for _, i := range indices {
					if i < uint64(len(contractBuckets)) {
						buckets = append(buckets, contractBuckets[i])
					}
				}
				return buckets, nil
			}).Times(1)
		}
		return &got
	}
	bucketIndices := func(list []*VoteBucket) []uint64 {
		indices := make([]uint64, 0, len(list))
		for _, b := range list {
			indices = append(indices, b.Index)
		}
		return indices
	}
	ctx := context.Background()
	overLimit := map[string][]uint64{
		"1001 distinct indices": sequentialBucketIndices(maxReadStateBucketIndices + 1),
		"1001 repeated indices": repeatedBucketIndices(maxReadStateBucketIndices+1, 0),
	}

	for name, indices := range overLimit {
		t.Run("native rejects "+name, func(t *testing.T) {
			r := require.New(t)
			_, _, stakeSR := prepare(t)
			// no State() expectation: a single bucket read fails the test
			resp, _, err := stakeSR.nativeSR.readStateBucketByIndices(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes{Index: indices})
			r.ErrorIs(err, ErrTooManyBucketIndices)
			r.Nil(resp)
		})
		t.Run("composite rejects "+name, func(t *testing.T) {
			r := require.New(t)
			_, _, stakeSR := prepare(t)
			// no State() or BucketsByIndices() expectation: neither the native
			// state nor any contract indexer may be touched
			resp, _, err := stakeSR.readStateBucketByIndices(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes{Index: indices})
			r.ErrorIs(err, ErrTooManyBucketIndices)
			r.Nil(resp)
		})
	}

	t.Run("native deduplicates preserving order", func(t *testing.T) {
		r := require.New(t)
		sf, _, stakeSR := prepare(t)
		read := expectNativeReads(sf)
		indices := []uint64{2, 0, 2, 2, 1, 0}
		resp, height, err := stakeSR.nativeSR.readStateBucketByIndices(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes{Index: indices})
		r.NoError(err)
		r.EqualValues(1, height)
		r.Equal([]uint64{2, 0, 1}, *read)
		r.Len(resp.Buckets, 3)
		for i, idx := range []uint64{2, 0, 1} {
			r.Equal(idx, resp.Buckets[i].Index)
		}
		// the caller's request is left untouched
		r.Equal([]uint64{2, 0, 2, 2, 1, 0}, indices)
	})
	t.Run("composite deduplicates preserving order", func(t *testing.T) {
		r := require.New(t)
		sf, indexers, stakeSR := prepare(t)
		read := expectNativeReads(sf)
		got := expectContractReads(indexers)
		indices := []uint64{2, 0, 2, 2, 1, 0}
		req := &iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes{Index: indices}
		resp, height, err := stakeSR.readStateBucketByIndices(ctx, req)
		r.NoError(err)
		r.EqualValues(1, height)
		// native state and every contract indexer see the same normalized list
		r.Equal([]uint64{2, 0, 1}, *read)
		r.Equal([][]uint64{{2, 0, 1}, {2, 0, 1}}, *got)
		// 3 native buckets followed by 3 buckets from each of the 2 indexers
		r.Len(resp.Buckets, 9)
		for i, b := range resp.Buckets {
			r.Equal([]uint64{2, 0, 1}[i%3], b.Index)
			r.Equal(i >= 3, b.ContractAddress != "")
		}
		// the caller's request is left untouched
		r.Equal([]uint64{2, 0, 2, 2, 1, 0}, req.Index)
	})
	t.Run("composite accepts 1000 repeated indices", func(t *testing.T) {
		r := require.New(t)
		sf, indexers, stakeSR := prepare(t)
		read := expectNativeReads(sf)
		got := expectContractReads(indexers)
		resp, _, err := stakeSR.readStateBucketByIndices(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes{
			Index: repeatedBucketIndices(maxReadStateBucketIndices, 1),
		})
		r.NoError(err)
		r.Equal([]uint64{1}, *read)
		r.Equal([][]uint64{{1}, {1}}, *got)
		r.Len(resp.Buckets, 3)
	})
	t.Run("empty request reads no bucket", func(t *testing.T) {
		for _, indices := range [][]uint64{nil, {}} {
			r := require.New(t)
			sf, indexers, stakeSR := prepare(t)
			read := expectNativeReads(sf)
			got := expectContractReads(indexers)
			resp, height, err := stakeSR.readStateBucketByIndices(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes{Index: indices})
			r.NoError(err)
			r.EqualValues(1, height)
			r.Empty(*read)
			r.Len(*got, 2)
			r.Empty((*got)[0])
			r.Empty((*got)[1])
			r.Empty(resp.Buckets)
		}
	})
	t.Run("unique request within limit is passed through unchanged", func(t *testing.T) {
		for _, indices := range [][]uint64{
			{1},
			{1, 2, 0},
			// indices beyond the existing buckets are skipped, as before
			sequentialBucketIndices(maxReadStateBucketIndices),
		} {
			r := require.New(t)
			sf, indexers, stakeSR := prepare(t)
			read := expectNativeReads(sf)
			got := expectContractReads(indexers)
			resp, height, err := stakeSR.readStateBucketByIndices(ctx, &iotexapi.ReadStakingDataRequest_VoteBucketsByIndexes{Index: indices})
			r.NoError(err)
			r.EqualValues(1, height)
			r.Equal(indices, *read)
			r.Equal([][]uint64{indices, indices}, *got)

			existing := []*VoteBucket{}
			for _, i := range indices {
				if i < uint64(len(nativeBuckets)) {
					existing = append(existing, nativeBuckets[i])
				}
			}
			want := bucketIndices(existing)
			r.Len(resp.Buckets, 3*len(want))
			for i, b := range resp.Buckets {
				r.Equal(want[i%len(want)], b.Index)
			}
		}
	})
}
