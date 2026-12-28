package api

import (
	"strconv"
	"sync"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"
)

func TestReadKey(t *testing.T) {
	r := require.New(t)

	var keys []hash.Hash160
	for _, v := range []ReadKey{
		{"staking", "10", []byte("activeBuckets"), [][]byte{[]byte{0, 1}, []byte{2, 3, 4, 5, 6, 7, 8}}},
		{"staking", "10", []byte("activeBuckets"), [][]byte{[]byte{0, 1, 2}, []byte{3, 4, 5, 6, 7, 8}}},
		{"staking", "10", []byte("activeBuckets"), [][]byte{[]byte{0, 1, 2, 3}, []byte{4, 5, 6, 7, 8}}},
		{"staking", "10", []byte("activeBuckets"), [][]byte{[]byte{0, 1, 2, 3, 4, 5}, []byte{6, 7, 8}}},
		{"staking", "10", []byte("activeBuckets"), [][]byte{[]byte{0, 1, 2, 3, 4, 5, 6, 7}, []byte{8}}},
	} {
		keys = append(keys, v.Hash())
	}

	// all keys are different
	for i := range keys {
		k := keys[i]
		for j := i + 1; j < len(keys); j++ {
			r.NotEqual(k, keys[j])
		}
	}
}

func TestReadCache(t *testing.T) {
	r := require.New(t)

	c := NewReadCache()
	rcTests := []struct {
		k hash.Hash160
		v []byte
	}{
		{hash.Hash160b([]byte{1}), []byte{1}},
		{hash.Hash160b([]byte{2}), []byte{2}},
		{hash.Hash160b([]byte{3}), []byte{1}},
		{hash.Hash160b([]byte{4}), []byte{2}},
	}
	for _, v := range rcTests {
		d, ok := c.Get(v.k)
		r.False(ok)
		r.Nil(d)
		c.Put(v.k, v.v)
	}

	for _, v := range rcTests {
		d, ok := c.Get(v.k)
		r.True(ok)
		r.Equal(v.v, d)
	}

	c.Clear()
	for _, v := range rcTests {
		d, ok := c.Get(v.k)
		r.False(ok)
		r.Nil(d)
	}
}

func TestReadCacheCapacity(t *testing.T) {
	c := NewReadCache()
	key := func(i int) hash.Hash160 { return hash.Hash160b([]byte(strconv.Itoa(i))) }
	for i := 0; i < _readCacheCapacity; i++ {
		c.Put(key(i), []byte{1})
	}
	_, ok := c.Get(key(0))
	require.True(t, ok)
	c.Put(key(_readCacheCapacity), []byte{2})
	require.Equal(t, _readCacheCapacity, c.c.Len())
	_, ok = c.Get(key(1))
	require.False(t, ok)
	value, ok := c.Get(key(0))
	require.True(t, ok)
	require.Equal(t, []byte{1}, value)
	c.Put(key(0), []byte{3})
	value, ok = c.Get(key(0))
	require.True(t, ok)
	require.Equal(t, []byte{3}, value)
	require.Equal(t, _readCacheCapacity, c.c.Len())
	c.Clear()
	require.Zero(t, c.c.Len())
	c.Put(key(0), []byte{4})
	value, ok = c.Get(key(0))
	require.True(t, ok)
	require.Equal(t, []byte{4}, value)
}

func TestReadCacheConcurrent(t *testing.T) {
	c := NewReadCache()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 512; j++ {
				key := hash.Hash160b([]byte(strconv.Itoa(i*512 + j)))
				c.Put(key, []byte{1})
				c.Get(key)
				if j%100 == 0 {
					c.Clear()
				}
			}
		}(i)
	}
	wg.Wait()
	require.Equal(t, 8*512, c.total)
	require.LessOrEqual(t, c.c.Len(), _readCacheCapacity)
}

func TestReadCacheGeneration(t *testing.T) {
	cache := NewReadCache()
	key := hash.Hash160b([]byte("key"))
	generation := cache.Generation()
	cache.PutIfGeneration(key, []byte("value"), generation)
	value, ok := cache.Get(key)
	require.True(t, ok)
	require.Equal(t, []byte("value"), value)
	cache.Clear()
	cache.PutIfGeneration(key, []byte("previous"), generation)
	_, ok = cache.Get(key)
	require.False(t, ok)
	cache.PutIfGeneration(key, []byte("current"), cache.Generation())
	value, ok = cache.Get(key)
	require.True(t, ok)
	require.Equal(t, []byte("current"), value)
}

func TestReadCacheConcurrentOperations(t *testing.T) {
	cache := NewReadCache()
	key := hash.Hash160b([]byte("key"))
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 100 {
				generation := cache.Generation()
				cache.Get(key)
				cache.PutIfGeneration(key, []byte("value"), generation)
				cache.Clear()
			}
		}()
	}
	workers.Wait()
	cache.Clear()
	_, ok := cache.Get(key)
	require.False(t, ok)
}

func TestReadCacheConcurrentGet(t *testing.T) {
	r := require.New(t)

	c := NewReadCache()
	key := hash.Hash160b([]byte{1})
	c.Put(key, []byte{1})
	miss := hash.Hash160b([]byte{2})

	const (
		workers = 16
		rounds  = 1000
	)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < rounds; j++ {
				c.Get(key)
				c.Get(miss)
			}
		}()
	}
	wg.Wait()
	r.EqualValues(2*workers*rounds, c.total)
	r.EqualValues(workers*rounds, c.hit)
}
