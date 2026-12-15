package mptrie

import (
	"context"
	"sync"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/db/trie"
)

func TestCloneFlushesIndependently(t *testing.T) {
	originalStore, cloneStore := trie.NewMemKVStore(), trie.NewMemKVStore()
	original, err := New(KVStoreOption(originalStore), KeyLengthOption(8), AsyncOption())
	require.NoError(t, err)
	require.NoError(t, original.Start(context.Background()))
	for _, key := range [][]byte{ham, car, cat, ant} {
		require.NoError(t, original.Upsert(key, key))
	}
	clone, err := original.Clone(cloneStore)
	require.NoError(t, err)
	cloneRoot, err := clone.RootHash()
	require.NoError(t, err)
	root, err := original.RootHash()
	require.NoError(t, err)
	require.Equal(t, cloneRoot, root)
	for _, store := range []trie.KVStore{originalStore, cloneStore} {
		reopened, err := New(KVStoreOption(store), KeyLengthOption(8), RootHashOption(root))
		require.NoError(t, err)
		require.NoError(t, reopened.Start(context.Background()))
		for _, key := range [][]byte{ham, car, cat, ant} {
			value, err := reopened.Get(key)
			require.NoError(t, err)
			require.Equal(t, key, value)
		}
	}
}

func TestRootHashCopiesAndSynchronizes(t *testing.T) {
	tr, err := New(KeyLengthOption(8), AsyncOption())
	require.NoError(t, err)
	require.NoError(t, tr.Start(context.Background()))
	root, err := tr.RootHash()
	require.NoError(t, err)
	expected := append([]byte(nil), root...)
	root[0] ^= 0xff
	root, err = tr.RootHash()
	require.NoError(t, err)
	require.Equal(t, expected, root)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			assert.NoError(t, tr.Upsert(ham, []byte{byte(i)}))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_, err := tr.RootHash()
			assert.NoError(t, err)
		}
	}()
	wg.Wait()
}

type rootReadErrorStore struct {
	trie.KVStore
	err error
}

func (s rootReadErrorStore) Get([]byte) ([]byte, error) { return nil, s.err }

func TestTwoLayerTrieStartReadError(t *testing.T) {
	expected := errors.New("root read failed")
	tr := NewTwoLayerTrie(rootReadErrorStore{KVStore: trie.NewMemKVStore(), err: expected}, "root")
	require.Equal(t, expected, tr.Start(context.Background()))
}
