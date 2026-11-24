package api

import (
	"encoding/json"
	"sync"

	lru "github.com/hashicorp/golang-lru"
	"github.com/iotexproject/go-pkgs/hash"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

const _readCacheCapacity = 4096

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
	c, _ := lru.New(_readCacheCapacity)
	return &ReadCache{
		c: c,
	}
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
	rc.c.Add(key, value)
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
		rc.c.Add(key, value)
	}
}
