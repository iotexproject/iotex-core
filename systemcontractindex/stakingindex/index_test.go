package stakingindex

import (
	"context"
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
