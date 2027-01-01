package db

import (
	"bytes"
	"context"
	"encoding/hex"
	"sync"

	"github.com/pkg/errors"

	"github.com/iotexproject/go-pkgs/cache"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

// kvStoreWithCache is an implementation of KVStore, wrapping kvstore with LRU caches of latest states
type kvStoreWithCache struct {
	operation   sync.Mutex
	mutex       sync.RWMutex // lock for stateCaches
	store       KVStore
	stateCaches map[string]cache.LRUCache // map having lru cache to store current states for speed up
	cacheSize   int
}

// NewKvStoreWithCache wraps kvstore with stateCaches
func NewKvStoreWithCache(kvstore KVStore, cacheSize int) KVStore {
	return &kvStoreWithCache{
		store:       kvstore,
		stateCaches: make(map[string]cache.LRUCache),
		cacheSize:   cacheSize,
	}
}

// Start starts the kvStoreWithCache
func (kvc *kvStoreWithCache) Start(ctx context.Context) error {
	return kvc.store.Start(ctx)
}

// Stop stops the kvStoreWithCache
func (kvc *kvStoreWithCache) Stop(ctx context.Context) error {
	kvc.operation.Lock()
	defer kvc.operation.Unlock()
	kvc.mutex.Lock()
	defer kvc.mutex.Unlock()
	for _, sc := range kvc.stateCaches {
		sc.Clear()
	}
	return kvc.store.Stop(ctx)
}

// Put inserts a <key, value> record into stateCaches and kvstore
func (kvc *kvStoreWithCache) Put(namespace string, key, value []byte) (err error) {
	kvc.operation.Lock()
	defer kvc.operation.Unlock()
	if err := kvc.store.Put(namespace, key, value); err != nil {
		return err
	}
	kvc.updateStateCachesIfExists(namespace, key, value)
	return nil
}

// Get retrieves a <key, value> record from stateCaches, and if not exists, retrieves from kvstore
func (kvc *kvStoreWithCache) Get(namespace string, key []byte) ([]byte, error) {
	kvc.operation.Lock()
	defer kvc.operation.Unlock()
	if cachedData, isExist := kvc.getStateCaches(namespace, key); isExist {
		return cachedData, nil
	}
	kvStoreData, err := kvc.store.Get(namespace, key)
	if err != nil {
		return nil, err
	}
	// in case of read-miss, put into statecaches
	kvc.putStateCaches(namespace, key, kvStoreData)
	return kvStoreData, nil
}

// Filter returns <k, v> pair in a bucket that meet the condition
func (kvc *kvStoreWithCache) Filter(namespace string, cond Condition, minKey, maxKey []byte) ([][]byte, [][]byte, error) {
	return kvc.store.Filter(namespace, cond, minKey, maxKey)
}

// ScanRange returns up to limit <k, v> pairs in [min, max), ascending by bytes.Compare(k).
// See KVStoreWithRangeScan for the exact semantics, which must stay identical across engines.
//
// Delegating straight to the underlying store is correct here: stateCaches is a
// read-through cache only -- Put/Delete/WriteBatch always reach the underlying
// store first -- so the cache can never hold a <k, v> the underlying store does
// not already have.
func (kvc *kvStoreWithCache) ScanRange(namespace string, min, max []byte, limit int) ([][]byte, [][]byte, error) {
	scanner, ok := kvc.store.(KVStoreWithRangeScan)
	if !ok {
		return nil, nil, errors.Wrapf(ErrNotSupported, "underlying store %T does not support ScanRange", kvc.store)
	}
	return scanner.ScanRange(namespace, min, max, limit)
}

// Delete deletes a record from statecaches if exists, and from kvstore
func (kvc *kvStoreWithCache) Delete(namespace string, key []byte) (err error) {
	kvc.operation.Lock()
	defer kvc.operation.Unlock()
	if err := kvc.store.Delete(namespace, key); err != nil {
		return err
	}
	kvc.deleteStateCaches(namespace, key)
	return nil
}

// WriteBatch commits a batch into stateCaches and kvstore
func (kvc *kvStoreWithCache) WriteBatch(kvsb batch.KVStoreBatch) (err error) {
	kvc.operation.Lock()
	defer kvc.operation.Unlock()
	writes := kvsb.Translate(nil)
	if err := kvc.store.WriteBatch(kvsb); err != nil {
		return err
	}
	kvsb.Lock()
	defer kvsb.ClearAndUnlock()
	for i := 0; i < writes.Size(); i++ {
		write, e := writes.Entry(i)
		if e != nil {
			return e
		}
		ns := write.Namespace()
		switch write.WriteType() {
		case batch.Put:
			kvc.updateStateCachesIfExists(ns, write.Key(), write.Value())
		case batch.Delete:
			kvc.deleteStateCaches(ns, write.Key())
		}
	}
	return nil
}

// ======================================
// private functions
// ======================================

// store on stateCaches
func (kvc *kvStoreWithCache) putStateCaches(namespace string, key, value []byte) {
	cloned := bytes.Clone(value)
	kvc.mutex.Lock()
	defer kvc.mutex.Unlock()
	if sc, ok := kvc.stateCaches[namespace]; ok {
		sc.Add(hex.EncodeToString(key), cloned)
	} else {
		sc := cache.NewThreadSafeLruCache(kvc.cacheSize)
		sc.Add(hex.EncodeToString(key), cloned)
		kvc.stateCaches[namespace] = sc
	}
}

// update on stateCaches if the key exists
func (kvc *kvStoreWithCache) updateStateCachesIfExists(namespace string, key, value []byte) {
	kvc.mutex.Lock()
	defer kvc.mutex.Unlock()
	if sc, ok := kvc.stateCaches[namespace]; ok {
		if _, ok := sc.Get(hex.EncodeToString(key)); ok {
			sc.Add(hex.EncodeToString(key), bytes.Clone(value))
		}
	}
}

// remove on stateCaches if the key exists, or clear the namespace cache when key == nil
func (kvc *kvStoreWithCache) deleteStateCaches(namespace string, key []byte) {
	kvc.mutex.Lock()
	defer kvc.mutex.Unlock()
	if sc, ok := kvc.stateCaches[namespace]; ok {
		if key == nil {
			sc.Clear()
			return
		}
		sc.Remove(hex.EncodeToString(key))
	}
}

// look up stateCaches
func (kvc *kvStoreWithCache) getStateCaches(namespace string, key []byte) ([]byte, bool) {
	kvc.mutex.RLock()
	defer kvc.mutex.RUnlock()
	if sc, ok := kvc.stateCaches[namespace]; ok {
		if data, ok := sc.Get(hex.EncodeToString(key)); ok {
			if byteData, ok := data.([]byte); ok {
				return bytes.Clone(byteData), true
			}
			log.L().Fatal("failed to convert interface{} to bytes from stateCaches")
			return nil, true
		}
	}
	return nil, false
}
