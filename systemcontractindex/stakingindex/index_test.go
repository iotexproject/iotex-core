package stakingindex

import (
	"context"
	"fmt"
	"math/big"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type pausedHeightReader struct {
	protocol.StateReader
	entered chan struct{}
	resume  chan struct{}
}

func (r pausedHeightReader) Height() (uint64, error) {
	close(r.entered)
	<-r.resume
	return 0, nil
}

func TestIndexerViewWithWaitingWriter(t *testing.T) {
	ctx := protocol.WithFeatureCtx(protocol.WithBlockCtx(genesis.WithGenesisContext(context.Background(), genesis.TestDefault()), protocol.BlockCtx{BlockHeight: 1}))
	require.True(t, protocol.MustGetFeatureCtx(ctx).StoreVoteOfNFTBucketIntoView)
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
	idx, err := NewIndexer(db.NewBoltDB(cfg), identityset.Address(0), 1, nil, WithCalculateUnmutedVoteWeightFn(func(*VoteBucket) *big.Int { return big.NewInt(0) }))
	require.NoError(t, err)
	require.NoError(t, idx.Start(ctx))
	t.Cleanup(func() { require.NoError(t, idx.common.KVStore().Stop(ctx)) })
	reader := pausedHeightReader{entered: make(chan struct{}), resume: make(chan struct{})}
	done := make(chan error, 1)
	go func() { _, err := idx.LoadStakeView(ctx, reader); done <- err }()
	<-reader.entered
	writerDone := make(chan struct{})
	go func() { idx.mutex.Lock(); idx.mutex.Unlock(); close(writerDone) }()
	deadline := time.Now().Add(5 * time.Second)
	for idx.mutex.TryRLock() {
		idx.mutex.RUnlock()
		if time.Now().After(deadline) {
			close(reader.resume)
			t.Fatal("writer did not acquire lock")
		}
		runtime.Gosched()
	}
	close(reader.resume)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("view did not complete")
	}
	select {
	case <-writerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not complete")
	}
}

func TestIndexerDeductBucketWithWriter(t *testing.T) {
	idx, err := NewIndexer(db.NewMemKVStore(), identityset.Address(0), 1, nil, WithCalculateUnmutedVoteWeightFn(func(*VoteBucket) *big.Int { return big.NewInt(0) }))
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			_, _ = idx.DeductBucket(identityset.Address(0), 1)
		}
	}()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for i := 0; i < 1000; i++ {
			idx.mutex.Lock()
			idx.mutex.Unlock()
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("bucket read did not complete")
	}
	select {
	case <-writerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not complete")
	}
}

func TestIndexerTotalBucketCount(t *testing.T) {
	for _, timestamped := range []bool{false, true} {
		t.Run(fmt.Sprintf("timestamped=%t", timestamped), func(t *testing.T) {
			ctx := context.Background()
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
			contract := identityset.Address(0)
			newIndexer := func() *Indexer {
				opts := []IndexerOption{WithCalculateUnmutedVoteWeightFn(func(*VoteBucket) *big.Int { return big.NewInt(0) })}
				if timestamped {
					opts = append(opts, EnableTimestamped())
				}
				idx, err := NewIndexer(db.NewBoltDB(cfg), contract, 10, nil, opts...)
				require.NoError(t, err)
				require.NoError(t, idx.Start(ctx))
				return idx
			}
			idx := newIndexer()
			t.Cleanup(func() { require.NoError(t, idx.Stop(ctx)) })
			checkCount := func(want uint64) {
				count, err := idx.TotalBucketCount(0)
				require.NoError(t, err)
				require.Equal(t, want, count)
			}
			reload := func() {
				require.NoError(t, idx.Stop(ctx))
				idx = newIndexer()
			}
			bucket := &Bucket{
				Candidate: identityset.Address(1), Owner: identityset.Address(2),
				StakedAmount: big.NewInt(100), StakedDuration: 10, IsTimestampBased: timestamped,
			}
			checkCount(0)
			handler := newEventHandler(idx.bucketNS, newWrappedCache(idx.cache))
			// IDs are a high-water mark; updates and out-of-order puts do not add to it.
			for _, id := range []uint64{1, 5, 2, 1} {
				require.NoError(t, handler.PutBucket(ctx, contract, id, bucket.Clone()))
			}
			require.Equal(t, uint64(5), handler.dirty.TotalBucketCount())
			checkCount(0)
			require.NoError(t, idx.commit(ctx, handler, 10))
			checkCount(5)
			reload()
			checkCount(5)

			handler = newEventHandler(idx.bucketNS, newWrappedCache(idx.cache))
			require.NoError(t, handler.DeleteBucket(ctx, contract, 5))
			// A bucket minted and burned in the same block still raises the total.
			require.NoError(t, handler.PutBucket(ctx, contract, 7, bucket.Clone()))
			require.NoError(t, handler.DeleteBucket(ctx, contract, 7))
			require.NoError(t, idx.commit(ctx, handler, 11))
			checkCount(7)
			reload()
			checkCount(7)
			require.Nil(t, idx.cache.Bucket(5))
			require.Nil(t, idx.cache.Bucket(7))

			// Empty commits and updates preserve the mark after the highest IDs are gone.
			handler = newEventHandler(idx.bucketNS, newWrappedCache(idx.cache))
			require.NoError(t, handler.PutBucket(ctx, contract, 1, bucket.Clone()))
			require.NoError(t, idx.commit(ctx, handler, 12))
			handler = newEventHandler(idx.bucketNS, newWrappedCache(idx.cache))
			require.NoError(t, idx.commit(ctx, handler, 13))
			reload()
			checkCount(7)
			count, err := idx.TotalBucketCount(9)
			require.NoError(t, err)
			require.Zero(t, count)
			_, err = idx.TotalBucketCount(14)
			require.Error(t, err)
		})
	}
}
