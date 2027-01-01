// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package erigonstore

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/erigontech/erigon-lib/kv"
	"github.com/erigontech/erigon-lib/kv/mdbx"
	erigonlog "github.com/erigontech/erigon-lib/log/v3"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
)

// newSingleReaderErigonDB opens an ErigonDB that allows one read transaction
// at a time, so a leaked read transaction makes the next BeginRo block.
func newSingleReaderErigonDB(t *testing.T) *ErigonDB {
	edb := NewErigonDB(filepath.Join(t.TempDir(), "historyindex"))
	rw, err := mdbx.NewMDBX(erigonlog.New()).
		Path(edb.path).
		RoTxsLimiter(semaphore.NewWeighted(1)).
		WithTableCfg(func(defaultBuckets kv.TableCfg) kv.TableCfg {
			defaultBuckets[systemNS] = kv.TableCfgItem{}
			return defaultBuckets
		}).
		Open(context.Background())
	require.NoError(t, err)
	edb.rw = rw
	t.Cleanup(func() {
		// closing the DB waits for every read transaction, so it would hang
		// on the leaked one a failed test leaves behind
		if !t.Failed() {
			edb.Stop(context.Background())
		}
	})
	return edb
}

func requireNoOpenReadTx(t *testing.T, edb *ErigonDB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	tx, err := edb.rw.BeginRo(ctx)
	require.NoError(t, err, "a read transaction was left open")
	tx.Rollback()
}

func TestErigonStoreRollsBackReadTxOnPanic(t *testing.T) {
	// a genesis context without a block context: building the contract
	// backend panics after the read transaction is opened
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())

	for name, newStore := range map[string]func(*ErigonDB) (*ErigonWorkingSetStore, error){
		"NewErigonStore":       func(edb *ErigonDB) (*ErigonWorkingSetStore, error) { return edb.NewErigonStore(ctx, 1) },
		"NewErigonStoreDryrun": func(edb *ErigonDB) (*ErigonWorkingSetStore, error) { return edb.NewErigonStoreDryrun(ctx, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			edb := newSingleReaderErigonDB(t)
			require.Panics(t, func() { _, _ = newStore(edb) })
			requireNoOpenReadTx(t, edb)
		})
	}
}

func TestErigonStoreCloseReleasesReadTx(t *testing.T) {
	r := require.New(t)
	edb := newSingleReaderErigonDB(t)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 1})
	ctx = protocol.WithFeatureCtx(ctx)

	store, err := edb.NewErigonStoreDryrun(ctx, 1)
	r.NoError(err)
	store.Close()
	requireNoOpenReadTx(t, edb)
	// a second Close is a no-op
	store.Close()
	requireNoOpenReadTx(t, edb)
}

func TestErigonStoreIgnoresExpiredMintContext(t *testing.T) {
	r := require.New(t)
	edb := newSingleReaderErigonDB(t)
	base := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	base = protocol.WithBlockchainCtx(base, protocol.BlockchainCtx{})
	base = protocol.WithBlockCtx(base, protocol.BlockCtx{BlockHeight: 1})
	base = protocol.WithFeatureCtx(base)

	expiredCtx, cancel := context.WithDeadline(base, time.Now().Add(-time.Second))
	defer cancel()
	r.ErrorIs(expiredCtx.Err(), context.DeadlineExceeded)

	store, err := edb.NewErigonStore(expiredCtx, 1)
	r.NoError(err)
	store.Close()
	requireNoOpenReadTx(t, edb)
}

// TestErigonDryrunStoreRangeScanIsErrNotSupported pins the error a trace replay
// sees from the era copy-on-write collection (rewarding.collectEraCOWGarbage
// treats exactly this sentinel as "skip" for simulations).
func TestErigonDryrunStoreRangeScanIsErrNotSupported(t *testing.T) {
	r := require.New(t)
	edb := newSingleReaderErigonDB(t)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 1})
	ctx = protocol.WithFeatureCtx(ctx)
	store, err := edb.NewErigonStoreDryrun(ctx, 1)
	r.NoError(err)
	defer store.Close()
	_, err = store.States("Staking", nil, nil, &db.RangeScan{Min: []byte{8}, Max: []byte{9}, Limit: 1})
	r.ErrorIs(err, db.ErrNotSupported)
}
