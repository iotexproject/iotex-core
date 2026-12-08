// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
)

type lifecycleTestStore struct {
	workingSetStore
	closes atomic.Int32
	commit func() error
}

func (s *lifecycleTestStore) Close()                               { s.closes.Add(1) }
func (s *lifecycleTestStore) Commit(context.Context, uint64) error { return s.commit() }

func lifecycleTestDB(t *testing.T) (*stateDB, context.Context) {
	f, err := NewStateDB(DefaultConfig, db.NewMemKVStore())
	require.NoError(t, err)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	require.NoError(t, f.Start(ctx))
	t.Cleanup(func() { require.NoError(t, f.Stop(ctx)) })
	return f.(*stateDB), ctx
}

func TestWorkingSetPinLifecycle(t *testing.T) {
	t.Run("closed", func(t *testing.T) {
		store := &lifecycleTestStore{}
		ws := newWorkingSet(1, nil, store, nil)
		ws.Close()
		require.False(t, ws.pin())
		ws.Close()
		require.EqualValues(t, 1, store.closes.Load())
	})
	t.Run("evicted while pinned", func(t *testing.T) {
		store := &lifecycleTestStore{}
		ws := newWorkingSet(1, nil, store, nil)
		require.True(t, ws.pin())
		ws.evict()
		require.False(t, ws.pin())
		require.Zero(t, store.closes.Load())
		ws.unpin()
		require.EqualValues(t, 1, store.closes.Load())
	})
}

func TestPutBlockFailureRemovesWorkingSet(t *testing.T) {
	for _, finalized := range []bool{false, true} {
		name := "receipts"
		if finalized {
			name = "height"
		}
		t.Run(name, func(t *testing.T) {
			sdb, ctx := lifecycleTestDB(t)
			blk := makeBlock(t, hash.ZeroHash256, hash.ZeroHash256, hash.ZeroHash256)
			store := &lifecycleTestStore{}
			ws := newWorkingSet(2, nil, store, sdb)
			ws.finalized = finalized
			require.Nil(t, sdb.addWorkingSetIfNotExist(blk.HashBlock(), ws))
			require.Error(t, sdb.PutBlock(ctx, blk))
			_, exists := sdb.workingsets.Get(blk.HashBlock())
			require.False(t, exists)
			require.False(t, ws.pin())
			require.EqualValues(t, 1, store.closes.Load())
		})
	}
}

func TestValidateAndPutBlockRetainPinnedStore(t *testing.T) {
	sdb, ctx := lifecycleTestDB(t)
	blk := makeBlock(t, hash.ZeroHash256, hash.ZeroHash256, hash.ZeroHash256)
	validationBlock := *blk
	entered, release := make(chan struct{}), make(chan struct{})
	commitErr := errors.New("test commit result")
	store := &lifecycleTestStore{commit: func() error {
		close(entered)
		<-release
		return commitErr
	}}
	ws := newWorkingSet(1, nil, store, sdb)
	ws.finalized = true
	require.Nil(t, sdb.addWorkingSetIfNotExist(blk.HashBlock(), ws))
	reader, exists, err := sdb.getFromWorkingSets(ctx, blk.HashBlock())
	require.NoError(t, err)
	require.True(t, exists)
	t.Cleanup(func() {
		if reader != nil {
			reader.unpin()
		}
	})
	done := make(chan error, 1)
	go func() { done <- sdb.PutBlock(ctx, blk) }()
	<-entered
	// Validate reads the cached working set while PutBlock is committing it.
	validateErr := sdb.Validate(ctx, &validationBlock)
	close(release)
	putErr := <-done
	require.NoError(t, validateErr)
	require.ErrorIs(t, putErr, commitErr)
	require.Zero(t, store.closes.Load())
	require.False(t, ws.pin())
	// The retained reader can continue to use its store after cache removal.
	reader.unpin()
	require.EqualValues(t, 1, store.closes.Load())
	reader = nil
}
