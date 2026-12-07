// Copyright (c) 2023 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contractstaking

import (
	"context"
	"errors"
	"math/big"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type batchErrorStore struct {
	db.KVStore
	writeErr  error
	reloadErr error
}

func (s *batchErrorStore) WriteBatch(batch.KVStoreBatch) error { return s.writeErr }
func (s *batchErrorStore) Get(ns string, key []byte) ([]byte, error) {
	if s.reloadErr != nil {
		return nil, s.reloadErr
	}
	return s.KVStore.Get(ns, key)
}

func TestIndexerCommitWriteError(t *testing.T) {
	for _, failReload := range []bool{false, true} {
		t.Run(map[bool]string{false: "reload succeeds", true: "reload returns error"}[failReload], func(t *testing.T) {
			writeErr := errors.New("batch write failed")
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
			store := &batchErrorStore{KVStore: db.NewBoltDB(cfg), writeErr: writeErr}
			require.NoError(t, store.Start(context.Background()))
			t.Cleanup(func() { require.NoError(t, store.Stop(context.Background())) })
			idx := &Indexer{kvstore: store, cache: newContractStakingCache(), contractAddr: identityset.Address(0)}
			dirty := newContractStakingDirty(newWrappedCache(idx.cache))
			require.NoError(t, dirty.PutBucketType(idx.contractAddr, &BucketType{Amount: big.NewInt(100), Duration: 10}))
			if failReload {
				store.reloadErr = errors.New("cache reload failed")
			}
			err := idx.commit(context.Background(), dirty, 1)
			require.ErrorIs(t, err, writeErr)
			if failReload {
				require.ErrorIs(t, err, store.reloadErr)
			} else {
				require.Zero(t, idx.height)
				require.Zero(t, idx.cache.BucketTypeCount())
			}
		})
	}
}

type fixedHeightReader struct {
	protocol.StateReader
	height uint64
}

func (s fixedHeightReader) Height() (uint64, error) { return s.height, nil }

func TestIndexerConcurrentBlockAndView(t *testing.T) {
	ctx := context.Background()
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "index.db")
	idx, err := NewContractStakingIndexer(db.NewBoltDB(cfg), Config{
		ContractAddress: identityset.Address(0).String(), ContractDeployHeight: 1,
		CalculateVoteWeight: calculateVoteWeightGen(genesis.TestDefault().VoteWeightCalConsts), BlocksToDuration: _blockDurationFn,
	})
	require.NoError(t, err)
	require.NoError(t, idx.Start(ctx))
	t.Cleanup(func() { require.NoError(t, idx.Stop(ctx)) })
	blk, err := block.NewBuilder(block.NewRunnableActionsBuilder().Build()).SetHeight(1).SignAndBuild(identityset.PrivateKey(1))
	require.NoError(t, err)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- idx.PutBlock(ctx, &blk) }()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_, _ = idx.LoadStakeView(ctx, fixedHeightReader{height: 1})
		}
	}()
	wg.Wait()
	close(results)
	succeeded := 0
	for err := range results {
		if err == nil {
			succeeded++
		} else {
			require.ErrorContains(t, err, "has been indexed")
		}
	}
	require.Equal(t, 1, succeeded)
	height, err := idx.Height()
	require.NoError(t, err)
	require.Equal(t, uint64(1), height)
}

type pausedViewReader struct {
	protocol.StateReader
	entered chan struct{}
	resume  chan struct{}
}

func (s pausedViewReader) Height() (uint64, error) {
	close(s.entered)
	<-s.resume
	return 0, nil
}

func TestIndexerViewSnapshotLock(t *testing.T) {
	idx := &Indexer{cache: newContractStakingCache(), contractAddr: identityset.Address(0)}
	idx.TurnOn()
	reader := pausedViewReader{entered: make(chan struct{}), resume: make(chan struct{})}
	done := make(chan error, 1)
	go func() { _, err := idx.LoadStakeView(context.Background(), reader); done <- err }()
	<-reader.entered
	locked := !idx.mu.TryLock()
	if !locked {
		idx.mu.Unlock()
	}
	close(reader.resume)
	require.NoError(t, <-done)
	require.True(t, locked)
}
