// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package filedao

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
)

func TestFileDAOLegacyConcurrentGetFileIndexAndOpenDB(t *testing.T) {
	r := require.New(t)
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "chain.db")
	cfg.SplitDBSizeMB = 1
	cfg.SplitDBHeight = 1

	fdao, err := newFileDAOLegacy(cfg, block.NewDeserializer(0))
	r.NoError(err)
	legacy := fdao.(*fileDAOLegacy)

	ctx := context.Background()
	r.NoError(legacy.Start(ctx))
	defer func() { r.NoError(legacy.Stop(ctx)) }()

	// Concurrent getFileIndex calls when fd.htf == nil must be race-free.
	var wg sync.WaitGroup
	const workers = 16
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			val, err := legacy.getFileIndex(10)
			r.NoError(err)
			r.Len(val, 8)
		}()
	}
	wg.Wait()

	// Concurrent openDB calls for the same index must double-check under lock
	// and return the exact same KVStore instance without racing or double-opening.
	stores := make([]db.KVStore, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			kv, gotIdx, err := legacy.openDB(1)
			r.NoError(err)
			r.Equal(uint64(1), gotIdx)
			stores[idx] = kv
		}(i)
	}
	wg.Wait()

	for i := 1; i < workers; i++ {
		r.Same(stores[0], stores[i])
	}

	// Stopping while concurrent readers check fd.kvStores must not race on field reassignment,
	// and restarting the same fileDAOLegacy must reopen auxiliary DBs cleanly.
	kvStoresBeforeStop := legacy.kvStores
	var stopWG sync.WaitGroup
	stopWG.Add(1)
	go func() {
		defer stopWG.Done()
		for i := 0; i < 64; i++ {
			_, _ = legacy.kvStores.Get(uint64(1))
		}
	}()
	r.NoError(legacy.Stop(ctx))
	stopWG.Wait()
	r.Same(kvStoresBeforeStop, legacy.kvStores)
	_, ok := legacy.kvStores.Get(uint64(1))
	r.False(ok)
	r.NoError(legacy.Start(ctx))
	kvReopened, gotIdx, err := legacy.openDB(1)
	r.NoError(err)
	r.Equal(uint64(1), gotIdx)
	r.NoError(kvReopened.Put("ns", []byte("k"), []byte("v")))
	gotVal, err := kvReopened.Get("ns", []byte("k"))
	r.NoError(err)
	r.Equal([]byte("v"), gotVal)
}
