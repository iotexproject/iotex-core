// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"sync"

	"github.com/iotexproject/go-pkgs/cache"
	"github.com/iotexproject/go-pkgs/hash"
)

const (
	maxControlBroadcastBytes = 64 << 10
	maxRPCCacheEntryBytes    = 64 << 10
	maxRPCCacheTotalBytes    = 16 << 20
)

type rpcCacheEntry struct {
	value *cacheValue
	size  int
}

// rpcCache bounds retained wire bytes as well as entry count. The outer mutex
// covers both LRU operations and their synchronous eviction callback.
type rpcCache struct {
	mu         sync.Mutex
	lru        cache.LRUCache
	totalBytes int
}

func newRPCCache(size int) *rpcCache {
	c := &rpcCache{}
	c.lru = cache.NewThreadSafeLruCacheWithOnEvicted(size, func(_ cache.Key, value interface{}) {
		c.totalBytes -= value.(*rpcCacheEntry).size
	})
	return c
}

func (c *rpcCache) Add(key hash.Hash256, value *cacheValue, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if size < 0 || size > maxRPCCacheEntryBytes {
		return
	}
	// Replacement does not invoke the LRU eviction callback, so remove first.
	c.lru.Remove(key)
	for c.totalBytes+size > maxRPCCacheTotalBytes {
		c.lru.RemoveOldest()
	}
	c.totalBytes += size
	c.lru.Add(key, &rpcCacheEntry{value: value, size: size})
}

func (c *rpcCache) Get(key hash.Hash256) (*cacheValue, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	value, ok := c.lru.Get(key)
	if !ok {
		return nil, false
	}
	return value.(*rpcCacheEntry).value, true
}

func (c *rpcCache) Pop(key hash.Hash256) (*cacheValue, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	value, ok := c.lru.Get(key)
	if !ok {
		return nil, false
	}
	c.lru.Remove(key)
	return value.(*rpcCacheEntry).value, true
}
