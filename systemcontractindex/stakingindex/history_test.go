package stakingindex

import (
	"context"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestBucketsByCandidateExcludesMutedBuckets(t *testing.T) {
	ctx := context.Background()
	contract, candidate := identityset.Address(0), identityset.Address(1)
	buckets := []*Bucket{
		{Candidate: candidate, Owner: identityset.Address(3), StakedAmount: big.NewInt(100), StakedDuration: 10},
		{Candidate: candidate, Owner: identityset.Address(3), StakedAmount: big.NewInt(200), StakedDuration: 10, Muted: true},
		{Candidate: identityset.Address(2), Owner: identityset.Address(3), StakedAmount: big.NewInt(300), StakedDuration: 10},
	}
	var keys, values [][]byte
	for i, bucket := range buckets {
		data, err := bucket.Serialize()
		require.NoError(t, err)
		keys = append(keys, byteutil.Uint64ToBytes(uint64(i+1)))
		values = append(values, data)
	}
	reader := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	reader.EXPECT().States(gomock.Any(), gomock.Any()).DoAndReturn(func(...protocol.StateOption) (uint64, state.Iterator, error) {
		iter, err := state.NewIterator(keys, values)
		return 10, iter, err
	}).AnyTimes()
	duration := func(start, end, view uint64) time.Duration { return time.Duration(end-start) * time.Second }
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
	live, err := NewIndexer(db.NewBoltDB(cfg), contract, 1, duration,
		WithCalculateUnmutedVoteWeightFn(func(*VoteBucket) *big.Int { return big.NewInt(0) }))
	require.NoError(t, err)
	require.NoError(t, live.Start(ctx))
	t.Cleanup(func() { require.NoError(t, live.Stop(ctx)) })
	handler := newEventHandler(live.bucketNS, newWrappedCache(live.cache))
	for i, bucket := range buckets {
		require.NoError(t, handler.PutBucket(ctx, contract, uint64(i+1), bucket))
	}
	require.NoError(t, live.commit(ctx, handler, 10))
	history := NewHistoryIndexer(reader, contract, 1, nil, nil, live.genBlockDurationFn)
	for _, indexer := range []staking.ContractStakingIndexer{live, history} {
		for _, height := range []uint64{0, 10} {
			result, err := indexer.BucketsByCandidate(candidate, height)
			require.NoError(t, err)
			require.Len(t, result, 1)
			require.Equal(t, uint64(1), result[0].Index)
			require.Equal(t, candidate.String(), result[0].Candidate.String())
			result, err = indexer.BucketsByCandidate(identityset.Address(4), height)
			require.NoError(t, err)
			require.Empty(t, result)
		}
	}
	// Muted buckets remain available through unfiltered historical queries.
	all, err := history.Buckets(10)
	require.NoError(t, err)
	require.Len(t, all, 3)
	require.Equal(t, address.ZeroAddress, all[1].Candidate.String())
}

func TestHistoryIndexerMissingBucketsAndCount(t *testing.T) {
	r := require.New(t)
	contract, cand, owner := identityset.Address(0), identityset.Address(1), identityset.Address(2)
	bkt := &Bucket{Candidate: cand, Owner: owner, StakedAmount: big.NewInt(100), StakedDuration: 10}
	bktData, err := bkt.Serialize()
	r.NoError(err)

	reader := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	reader.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		cfg, err := protocol.CreateStateConfig(opts...)
		if err != nil {
			return 0, err
		}
		if _, ok := s.(*Bucket); ok && string(cfg.Key) == string(byteutil.Uint64ToBytes(2)) {
			return 10, state.Deserialize(s, bktData)
		}
		return 10, state.ErrStateNotExist
	}).AnyTimes()

	durationFn := func(uint64) BlocksDurationFn {
		return func(start, end uint64) time.Duration { return time.Duration(end-start) * time.Second }
	}
	history := NewHistoryIndexer(reader, contract, 1, nil, nil, durationFn)

	// BucketsByIndices skips ErrBucketNotExist and preserves matching indices.
	got, err := history.BucketsByIndices([]uint64{1, 2, 3}, 10)
	r.NoError(err)
	r.Len(got, 1)
	r.Equal(uint64(2), got[0].Index)

	// TotalBucketCount returns (0, nil) when contract meta state does not exist yet.
	cnt, err := history.TotalBucketCount(10)
	r.NoError(err)
	r.Zero(cnt)
}
