package api

import (
	"encoding/json"
	"sync"

	lru "github.com/hashicorp/golang-lru"
	"github.com/iotexproject/go-pkgs/hash"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

const (
	_readCacheCapacity     = 4096
	maxReadCacheEntryBytes = 64 << 10
	maxReadCacheTotalBytes = 32 << 20
)

type (
	// ReadKey represents a read key
	ReadKey struct {
		Name   string   `json:"name,omitempty"`
		Height string   `json:"height,omitempty"`
		Method []byte   `json:"method,omitempty"`
		Args   [][]byte `json:"args,omitempty"`
	}

	// ReadCache stores read results
	ReadCache struct {
		mu         sync.Mutex
		generation uint64
		totalBytes int
		total, hit int
		c          *lru.Cache
	}
)

// Hash returns the hash of key's json string
func (k *ReadKey) Hash() hash.Hash160 {
	b, _ := json.Marshal(k)
	return hash.Hash160b(b)
}

// NewReadCache returns a new read cache
func NewReadCache() *ReadCache {
	rc := &ReadCache{}
	rc.c, _ = lru.NewWithEvict(_readCacheCapacity, func(_ interface{}, value interface{}) {
		rc.totalBytes -= len(value.([]byte))
	})
	return rc
}

// Get reads according to key
func (rc *ReadCache) Get(key hash.Hash160) ([]byte, bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.total++
	d, ok := rc.c.Get(key)
	if !ok {
		return nil, false
	}
	rc.hit++
	if rc.hit%100 == 0 {
		log.Logger("api").Info("API cache hit", zap.Int("total", rc.total), zap.Int("hit", rc.hit))
	}
	return d.([]byte), true
}

// Put writes according to key
func (rc *ReadCache) Put(key hash.Hash160, value []byte) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.put(key, value)
}

// Clear clears the cache
func (rc *ReadCache) Clear() {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.generation++
	rc.c.Purge()
}

// Generation returns the current cache generation.
func (rc *ReadCache) Generation() uint64 {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.generation
}

// PutIfGeneration stores a result if the cache has not been cleared since the read began.
func (rc *ReadCache) PutIfGeneration(key hash.Hash160, value []byte, generation uint64) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.generation == generation {
		rc.put(key, value)
	}
}

// put requires rc.mu. The eviction callback also runs under that lock.
func (rc *ReadCache) put(key hash.Hash160, value []byte) {
	if len(value) > maxReadCacheEntryBytes {
		return
	}
	if previous, ok := rc.c.Peek(key); ok {
		rc.totalBytes -= len(previous.([]byte))
	}
	// Copy so a small slice cannot retain a large backing array.
	value = append([]byte(nil), value...)
	rc.totalBytes += len(value)
	rc.c.Add(key, value)
	for rc.totalBytes > maxReadCacheTotalBytes && rc.c.Len() > 0 {
		rc.c.RemoveOldest()
	}
}
