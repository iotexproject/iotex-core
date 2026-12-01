package api

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/cache/ttl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestFilterCache(t *testing.T) *filterCache {
	t.Helper()
	backend, err := ttl.NewCache()
	require.NoError(t, err)
	return newFilterCache(&localCache{ttlCache: backend}, time.Hour)
}

func TestFilterCacheByteLimit(t *testing.T) {
	cache := newTestFilterCache(t)
	data := make([]byte, 1<<20)
	capacity := maxFilterCacheTotalBytes / len(data)
	for i := 0; i < 3*capacity; i++ {
		key := fmt.Sprint(i)
		require.NoError(t, cache.Set(key, data))
		// Give entries distinct expiry times without depending on clock resolution.
		entry := cache.expires[key]
		entry.expires = time.Now().Add(time.Duration(i+1) * time.Minute)
		cache.expires[key] = entry
		require.LessOrEqual(t, cache.totalBytes, maxFilterCacheTotalBytes)
		require.Equal(t, len(cache.expires)*len(data), cache.totalBytes)
		if i >= capacity {
			_, found := cache.cache.Get(fmt.Sprint(i - capacity))
			require.False(t, found)
		}
	}
	// Replacing a value at capacity must not evict an unrelated key.
	require.NoError(t, cache.Set(fmt.Sprint(3*capacity-1), data))
	require.Len(t, cache.expires, capacity)
	require.Equal(t, maxFilterCacheTotalBytes, cache.totalBytes)
	// A full-budget value must evict multiple entries, and equality is allowed.
	require.NoError(t, cache.Set("full", make([]byte, maxFilterCacheTotalBytes)))
	require.Len(t, cache.expires, 1)
	require.Equal(t, maxFilterCacheTotalBytes, cache.totalBytes)
	require.Error(t, cache.Set("full", make([]byte, maxFilterCacheTotalBytes+1)))
	require.Equal(t, maxFilterCacheTotalBytes, cache.totalBytes)
	data, found := cache.Get("full")
	require.True(t, found)
	require.Len(t, data, maxFilterCacheTotalBytes)
	require.True(t, cache.Del("full"))
	require.Zero(t, cache.totalBytes)
}

func TestFilterCacheByteAccounting(t *testing.T) {
	cache := newTestFilterCache(t)
	require.NoError(t, cache.Set("a", []byte("abc")))
	require.NoError(t, cache.Set("b", []byte("de")))
	require.Equal(t, 5, cache.totalBytes)
	for _, value := range []string{"longer", "x", ""} {
		require.NoError(t, cache.Set("a", []byte(value)))
		require.Equal(t, len(value)+2, cache.totalBytes)
	}
	require.True(t, cache.Del("a"))
	require.False(t, cache.Del("a"))
	require.Equal(t, 2, cache.totalBytes)
	require.True(t, cache.Del("b"))
	require.Zero(t, cache.totalBytes)

	for _, operation := range []string{"get", "del", "set"} {
		t.Run(operation, func(t *testing.T) {
			cache := newTestFilterCache(t)
			require.NoError(t, cache.Set("expired", []byte("abc")))
			entry := cache.expires["expired"]
			entry.expires = time.Now().Add(-time.Second)
			cache.expires["expired"] = entry
			switch operation {
			case "get":
				_, found := cache.Get("expired")
				require.False(t, found)
			case "del":
				// Simulate independent backend expiry before Del.
				cache.cache.Del("expired")
				require.False(t, cache.Del("expired"))
			case "set":
				require.NoError(t, cache.Set("new", []byte("xy")))
				require.Equal(t, 2, cache.totalBytes)
				require.True(t, cache.Del("new"))
			}
			require.Zero(t, cache.totalBytes)
			require.Empty(t, cache.expires)
			_, found := cache.cache.Get("expired")
			require.False(t, found)
			require.False(t, cache.Del("expired"))
			require.Zero(t, cache.totalBytes)
		})
	}

	require.NoError(t, cache.Set("missing", []byte("abc")))
	cache.cache.Del("missing")
	_, found := cache.Get("missing")
	require.False(t, found)
	require.Zero(t, cache.totalBytes)
	cache.cache = &localCache{}
	require.Error(t, cache.Set("failed", []byte("abc")))
	require.Zero(t, cache.totalBytes)
	require.Empty(t, cache.expires)
}

func TestFilterCacheConcurrentOperations(t *testing.T) {
	cache := newTestFilterCache(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			data := make([]byte, (i+1)*1024)
			for j := 0; j < 256; j++ {
				key := fmt.Sprint(j % 16)
				assert.NoError(t, cache.Set(key, data))
				cache.Get(key)
				cache.Del(key)
			}
		}(i)
	}
	wg.Wait()
	require.Empty(t, cache.expires)
	require.Zero(t, cache.totalBytes)
}
