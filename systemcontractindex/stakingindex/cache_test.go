package stakingindex

import (
	"context"
	"fmt"
	"math/big"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestBase(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cache := newCache()
	t.Run("empty", func(t *testing.T) {
		require.Equal(0, len(cache.BucketIdxs()))
		require.False(cache.IsDirty())
	})
	t.Run("clone", func(t *testing.T) {
		clone := cache.Clone()
		if clone == cache {
			t.Error("Expected clone to be a different instance")
		}
		if !reflect.DeepEqual(clone, cache) {
			t.Error("Expected clone to be equal to original")
		}
	})
	t.Run("put bucket", func(t *testing.T) {
		require.Nil(cache.Bucket(1))
		bkt1 := &Bucket{
			Candidate:      identityset.Address(1),
			Owner:          identityset.Address(2),
			StakedAmount:   big.NewInt(1000),
			StakedDuration: 3600,
			CreatedAt:      123456,
		}
		bkt2 := &Bucket{
			Candidate:      identityset.Address(3),
			Owner:          identityset.Address(4),
			StakedAmount:   big.NewInt(2000),
			StakedDuration: 7200,
			CreatedAt:      654321,
		}
		cache.PutBucket(1, bkt1)
		cache.PutBucket(2, bkt2)
		require.Equal(2, len(cache.BucketIdxs()))
		require.Equal(uint64(2), cache.TotalBucketCount())
		require.Equal(bkt1, cache.Bucket(1))
		require.Equal(bkt2, cache.Bucket(2))
		bkts := cache.Buckets([]uint64{1, 2, 3})
		require.Equal(3, len(bkts))
		require.Nil(bkts[2])
		require.Equal(bkt1, bkts[0])
		require.Equal(bkt2, bkts[1])
		require.Equal([]uint64{1}, cache.BucketIdsByCandidate(identityset.Address(1)))
		require.Equal([]uint64{2}, cache.BucketIdsByCandidate(identityset.Address(3)))
		t.Run("delete bucket", func(t *testing.T) {
			cache.DeleteBucket(1)
			require.Nil(cache.Bucket(1))
			require.Equal(uint64(2), cache.TotalBucketCount())
			require.Equal(1, len(cache.BucketIdxs()))
			t.Run("commit", func(t *testing.T) {
				sm := mock_chainmanager.NewMockStateManager(ctrl)
				sm.EXPECT().DelState(gomock.Any(), gomock.Any(), gomock.Any()).Return(uint64(0), nil).Times(1)
				sm.EXPECT().PutState(gomock.Any(), gomock.Any(), gomock.Any()).Return(uint64(0), nil).Times(1)
				_, err := cache.Commit(context.Background(), identityset.Address(10), false, sm)
				require.NoError(err)
			})
		})
	})
}

func TestBucketPositions(t *testing.T) {
	b := newCache()
	bucket := &Bucket{Candidate: identityset.Address(1), Owner: identityset.Address(2), StakedAmount: big.NewInt(10)}
	b.PutBucket(2, bucket)
	wrapped := newWrappedCache(b)
	wrapped.PutBucket(3, bucket)
	wrapped.DeleteBucket(4)
	for _, cache := range []indexerCache{b, wrapped, wrapped.Clone()} {
		buckets := cache.Buckets([]uint64{1, 2, 4, 2})
		require.Len(t, buckets, 4)
		require.Nil(t, buckets[0])
		require.Equal(t, bucket, buckets[1])
		require.Nil(t, buckets[2])
		require.Equal(t, bucket, buckets[3])
		buckets[1].StakedAmount.SetInt64(20)
		require.Equal(t, big.NewInt(10), cache.Bucket(2).StakedAmount)
	}
}

func TestBucketCountPersistence(t *testing.T) {
	for _, timestamped := range []bool{false, true} {
		t.Run(fmt.Sprint(timestamped), func(t *testing.T) {
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
			store := db.NewBoltDB(cfg)
			idx, err := NewIndexer(store, identityset.Address(1), 1, nil,
				WithCalculateUnmutedVoteWeightFn(func(*VoteBucket) *big.Int { return big.NewInt(0) }))
			require.NoError(t, err)
			idx.timestamped = timestamped
			require.NoError(t, idx.Start(context.Background()))
			defer idx.Stop(context.Background())
			bucket := &Bucket{Candidate: identityset.Address(2), Owner: identityset.Address(3), StakedAmount: big.NewInt(10)}
			handler := newEventHandler(idx.bucketNS, newWrappedCache(idx.cache))
			require.NoError(t, handler.PutBucket(context.Background(), idx.ContractAddress(), 1, bucket))
			require.NoError(t, handler.PutBucket(context.Background(), idx.ContractAddress(), 1, bucket))
			require.NoError(t, handler.PutBucket(context.Background(), idx.ContractAddress(), 2, bucket))
			require.NoError(t, handler.DeleteBucket(context.Background(), idx.ContractAddress(), 2))
			require.Equal(t, uint64(2), handler.dirty.TotalBucketCount())
			require.Equal(t, uint64(2), handler.dirty.Clone().TotalBucketCount())
			require.Equal(t, uint64(0), idx.cache.TotalBucketCount())
			require.NoError(t, idx.commit(context.Background(), handler, 1))
			require.Equal(t, uint64(2), idx.cache.TotalBucketCount())
			require.NoError(t, idx.Stop(context.Background()))
			require.NoError(t, idx.Start(context.Background()))
			require.Equal(t, uint64(2), idx.cache.TotalBucketCount())
			handler = newEventHandler(idx.bucketNS, newWrappedCache(idx.cache))
			require.NoError(t, handler.PutBucket(context.Background(), idx.ContractAddress(), 1, bucket))
			require.NoError(t, handler.PutBucket(context.Background(), idx.ContractAddress(), 3, bucket))
			require.NoError(t, idx.commit(context.Background(), handler, 2))
			require.Equal(t, uint64(3), idx.cache.TotalBucketCount())
		})
	}
}
