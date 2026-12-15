package db

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/db/batch"
)

func TestBoltZeroRetriesAndEmptyPrefix(t *testing.T) {
	cfg := DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "test.db")
	cfg.NumRetries = 0
	store := NewBoltDB(cfg)
	require.NoError(t, store.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, store.Stop(context.Background())) })
	require.NoError(t, store.Put("ns", []byte("a"), []byte("first")))
	b := batch.NewBatch()
	b.Put("ns", []byte("b"), []byte("second"), "")
	require.NoError(t, store.WriteBatch(b))
	got, err := store.Get("ns", []byte("a"))
	require.NoError(t, err)
	require.Equal(t, []byte("first"), got)
	got, err = store.Get("ns", []byte("b"))
	require.NoError(t, err)
	require.Equal(t, []byte("second"), got)
	for _, prefix := range [][]byte{nil, {}} {
		keys, err := store.GetKeyByPrefix([]byte("ns"), prefix)
		require.NoError(t, err)
		require.Equal(t, [][]byte{[]byte("a"), []byte("b")}, keys)
	}
}
