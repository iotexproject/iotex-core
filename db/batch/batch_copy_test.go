package batch

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBatchCopiesBuffers(t *testing.T) {
	for _, b := range []KVStoreBatch{NewBatch(), NewCachedBatch()} {
		key, value := []byte("key"), []byte("value")
		b.Put("ns", key, value, "")
		key[0], value[0] = 'x', 'x'
		entry, err := b.Entry(0)
		require.NoError(t, err)
		require.Equal(t, []byte("key"), entry.Key())
		require.Equal(t, []byte("value"), entry.Value())
		if cb, ok := b.(CachedBatch); ok {
			got, err := cb.Get("ns", []byte("key"))
			require.NoError(t, err)
			got[0] = 'x'
			got, err = cb.Get("ns", []byte("key"))
			require.NoError(t, err)
			require.Equal(t, []byte("value"), got)
		}
		key = []byte("key")
		b.Delete("ns", key, "")
		key[0] = 'x'
		entry, err = b.Entry(1)
		require.NoError(t, err)
		require.Equal(t, []byte("key"), entry.Key())
	}
}

func TestCachedBatchConcurrentQueueReads(t *testing.T) {
	b := NewCachedBatch()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			b.Put("ns", []byte("key"), []byte("value"), "")
			b.Clear()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			b.Translate(nil)
			b.SerializeQueue(nil, nil)
		}
	}()
	wg.Wait()
}
