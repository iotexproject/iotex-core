package erigonstore

import (
	"context"
	"math"
	"testing"
	"time"

	erigonComm "github.com/erigontech/erigon-lib/common"
	"github.com/erigontech/erigon-lib/kv"
	"github.com/erigontech/erigon-lib/kv/temporal/historyv2"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
)

func TestErigonStatesKeys(t *testing.T) {
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 0})
	ctx = protocol.WithFeatureCtx(ctx)
	db := NewErigonDB(t.TempDir())
	require.NoError(t, db.Start(ctx))
	defer db.Stop(ctx)
	store, err := db.NewErigonStore(ctx, 0)
	require.NoError(t, err)
	defer store.Close()
	require.NoError(t, store.CreateGenesisStates(ctx))
	store.statesReadBuffer = true
	value := &testValue{data: []byte("value")}
	require.NoError(t, store.PutObject(state.CandidateNamespace, []byte("b"), value))
	require.NoError(t, store.PutObject(state.CandidateNamespace, []byte("a"), value))
	for _, tt := range []struct {
		name string
		keys [][]byte
		want [][]byte
	}{
		{name: "list", want: [][]byte{[]byte("a"), []byte("b")}},
		{name: "empty", keys: [][]byte{}, want: [][]byte{}},
		{name: "batch", keys: [][]byte{[]byte("b"), []byte("a")}, want: [][]byte{[]byte("b"), []byte("a")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			iter, err := store.States(state.CandidateNamespace, value, tt.keys, nil)
			require.NoError(t, err)
			require.Equal(t, len(tt.want), iter.Size())
			for _, want := range tt.want {
				key, err := iter.Next(&testValue{})
				require.NoError(t, err)
				require.Equal(t, want, key)
			}
			_, err = iter.Next(&testValue{})
			require.ErrorIs(t, err, state.ErrOutOfBoundary)
		})
	}
}

func TestBatchPruneZeroBatch(t *testing.T) {
	var db ErigonDB
	require.Error(t, db.BatchPrune(context.Background(), 1, 2, 0))
}

type pruneCountingDB struct {
	kv.RwDB
	transactions int
}

func (db *pruneCountingDB) BeginRw(ctx context.Context) (kv.RwTx, error) {
	db.transactions++
	return db.RwDB.BeginRw(ctx)
}

func TestBatchPruneUint64Bounds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = genesis.WithGenesisContext(ctx, genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 1})
	ctx = protocol.WithFeatureCtx(ctx)
	db := NewErigonDB(t.TempDir())
	require.NoError(t, db.Start(ctx))
	defer db.Stop(ctx)
	store, err := db.NewErigonStore(ctx, 1)
	require.NoError(t, err)
	defer store.Close()
	addr := erigonComm.Address{19: 1}
	store.IntraBlockState().CreateAccount(addr, false)
	store.IntraBlockState().SetBalance(addr, uint256.NewInt(1))
	require.NoError(t, store.Commit(ctx, 0))
	require.NoError(t, db.rw.View(ctx, func(tx kv.Tx) error {
		base, err := historyv2.AvailableFrom(tx)
		require.NoError(t, err)
		require.Equal(t, uint64(1), base)
		return nil
	}))
	counted := &pruneCountingDB{RwDB: db.rw}
	db.rw = counted
	require.NoError(t, db.BatchPrune(ctx, math.MaxUint64-1, math.MaxUint64, math.MaxUint64))
	require.Equal(t, 2, counted.transactions)
}
