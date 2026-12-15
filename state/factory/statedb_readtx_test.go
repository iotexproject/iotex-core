// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
)

// A working set backed by the history index (erigon MDBX) holds a read
// transaction until it is closed. Closing the
// history index waits for every read transaction, so stopping a stateDB
// hangs on one a working set left open.

func requireStopReturns(t *testing.T, sf Factory, ctx context.Context) {
	t.Helper()
	stopped := make(chan error, 1)
	go func() { stopped <- sf.Stop(ctx) }()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Stop hangs on a history-index read transaction left open")
	}
}

func erigonTestConfig(t *testing.T) Config {
	cfg := Config{Chain: blockchain.DefaultConfig, Genesis: genesis.TestDefault()}
	cfg.Chain.HistoryIndexPath = t.TempDir()
	return cfg
}

func erigonTestContext(cfg Config) context.Context {
	return protocol.WithFeatureWithHeightCtx(protocol.WithBlockchainCtx(
		protocol.WithBlockCtx(genesis.WithGenesisContext(context.Background(), cfg.Genesis), protocol.BlockCtx{}),
		protocol.BlockchainCtx{ChainID: 1},
	))
}

func TestStateDBMintPanicClosesWorkingSet(t *testing.T) {
	r := require.New(t)
	registry := protocol.NewRegistry()
	noDeposit := func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
		return nil, nil
	}
	r.NoError(account.NewProtocol(noDeposit).Register(registry))
	cfg := erigonTestConfig(t)
	sf, err := NewStateDB(cfg, db.NewMemKVStore(), RegistryStateDBOption(registry))
	r.NoError(err)
	ctx := erigonTestContext(cfg)
	r.NoError(sf.Start(ctx))

	// the action pool panics while the block is drafted; the block preparer
	// recovers such a panic, so Mint must not leave its working set open
	ap := mock_actpool.NewMockActPool(gomock.NewController(t))
	boom := func() { panic("action pool failure") }
	ap.EXPECT().PendingActionMap().DoAndReturn(func() map[string][]*action.SealedEnvelope { boom(); return nil }).AnyTimes()
	ap.EXPECT().BundlePool().DoAndReturn(func() *actpool.BundlePool { boom(); return nil }).AnyTimes()
	mintCtx := protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    1,
		BlockTimeStamp: time.Unix(1700000000, 0),
		Producer:       identityset.Address(27),
		GasLimit:       cfg.Genesis.BlockGasLimitByHeight(1),
	})
	mintCtx = protocol.WithFeatureCtx(protocol.WithBlockchainCtx(mintCtx, protocol.BlockchainCtx{ChainID: 1}))
	r.Panics(func() { _, _ = sf.Mint(mintCtx, ap, identityset.PrivateKey(27)) })
	requireStopReturns(t, sf, ctx)
}

func TestStateDBGenesisFailureClosesWorkingSet(t *testing.T) {
	r := require.New(t)
	registry := protocol.NewRegistry()
	failure := errors.New("genesis error")
	p := &initializationProtocol{
		start:  func(protocol.StateReader) error { return nil },
		create: func(protocol.StateManager) error { return failure },
	}
	r.NoError(registry.Register("initialization", p))
	cfg := erigonTestConfig(t)
	sf, err := NewStateDB(cfg, db.NewMemKVStore(), RegistryStateDBOption(registry))
	r.NoError(err)
	ctx := erigonTestContext(cfg)
	r.ErrorIs(sf.Start(ctx), failure)
	requireStopReturns(t, sf, ctx)
}

func TestStateDBWorkingSetCacheClosesWorkingSets(t *testing.T) {
	r := require.New(t)
	cfg := DefaultConfig
	cfg.Chain.WorkingSetCacheSize = 1
	sf, err := NewStateDB(cfg, db.NewMemKVStore())
	r.NoError(err)
	sdb := sf.(*stateDB)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	key1, key2, key3 := hash.Hash256b([]byte{1}), hash.Hash256b([]byte{2}), hash.Hash256b([]byte{3})
	newSet := func() (*workingSet, *lifecycleTestStore) {
		store := &lifecycleTestStore{}
		return newWorkingSet(1, nil, store, nil), store
	}

	// a validated but never committed set is closed when the cache evicts it
	ws1, store1 := newSet()
	r.Nil(sdb.addWorkingSetIfNotExist(key1, ws1))
	ws2, store2 := newSet()
	r.Nil(sdb.addWorkingSetIfNotExist(key2, ws2))
	r.EqualValues(1, store1.closes.Load())
	r.Zero(store2.closes.Load())

	// a set taken out of the cache is not closed under its user by eviction
	got, isExist, err := sdb.getFromWorkingSets(ctx, key2)
	r.NoError(err)
	r.True(isExist)
	r.Same(ws2, got)
	ws3, store3 := newSet()
	r.Nil(sdb.addWorkingSetIfNotExist(key3, ws3))
	r.Zero(store2.closes.Load())
	got.unpin()
	r.EqualValues(1, store2.closes.Load())

	// stopping the factory closes what is still cached
	r.NoError(sdb.Stop(ctx))
	r.EqualValues(1, store3.closes.Load())
}

func TestStateDBDisabledWorkingSetCacheClosesWorkingSets(t *testing.T) {
	r := require.New(t)
	sf, err := NewStateDB(DefaultConfig, db.NewMemKVStore(), DisableWorkingSetCacheOption())
	r.NoError(err)
	sdb := sf.(*stateDB)
	store := &lifecycleTestStore{}
	ws := newWorkingSet(1, nil, store, nil)
	r.Nil(sdb.addWorkingSetIfNotExist(hash.Hash256b([]byte{1}), ws))
	r.EqualValues(1, store.closes.Load())
	// a later Close by an owner that did not know is a no-op
	ws.Close()
	r.EqualValues(1, store.closes.Load())
}

// Working set construction closes a read transaction it opened when it fails,
// including by panic.
func TestStateDBWorkingSetPanicRollsBackReadTx(t *testing.T) {
	r := require.New(t)
	cfg := erigonTestConfig(t)
	sf, err := NewStateDB(cfg, db.NewMemKVStore())
	r.NoError(err)
	ctx := erigonTestContext(cfg)
	r.NoError(sf.Start(ctx))
	apiCtx := protocol.WithFeatureWithHeightCtx(protocol.WithBlockchainCtx(
		genesis.WithGenesisContext(context.Background(), cfg.Genesis),
		protocol.BlockchainCtx{ChainID: 1},
	))
	for range 3 {
		r.Panics(func() { _, _ = sf.WorkingSet(apiCtx) })
	}
	requireStopReturns(t, sf, ctx)
}
