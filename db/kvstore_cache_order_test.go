package db

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/db/batch"
)

type pausedReadStore struct {
	KVStore
	once   sync.Once
	read   chan struct{}
	resume chan struct{}
}

func (s *pausedReadStore) Get(ns string, key []byte) ([]byte, error) {
	value, err := s.KVStore.Get(ns, key)
	s.once.Do(func() { close(s.read); <-s.resume })
	return value, err
}

func TestCacheReadAndWriteOrdering(t *testing.T) {
	for _, operation := range []string{"Put", "Delete", "WriteBatch"} {
		t.Run(operation, func(t *testing.T) {
			base := NewMemKVStore()
			require.NoError(t, base.Start(context.Background()))
			require.NoError(t, base.Put("ns", []byte("key"), []byte("old")))
			store := &pausedReadStore{KVStore: base, read: make(chan struct{}), resume: make(chan struct{})}
			cached := NewKvStoreWithCache(store, 10)
			readDone := make(chan error, 1)
			go func() { _, err := cached.Get("ns", []byte("key")); readDone <- err }()
			<-store.read
			writeDone := make(chan error, 1)
			go func() {
				switch operation {
				case "Put":
					writeDone <- cached.Put("ns", []byte("key"), []byte("new"))
				case "Delete":
					writeDone <- cached.Delete("ns", []byte("key"))
				case "WriteBatch":
					b := batch.NewBatch()
					b.Put("ns", []byte("key"), []byte("new"), "")
					writeDone <- cached.WriteBatch(b)
				}
			}()
			select {
			case err := <-writeDone:
				close(store.resume)
				<-readDone
				require.NoError(t, err)
				t.Fatal("write completed before the pending read")
			case <-time.After(20 * time.Millisecond):
			}
			close(store.resume)
			require.NoError(t, <-readDone)
			require.NoError(t, <-writeDone)
			value, err := cached.Get("ns", []byte("key"))
			if operation == "Delete" {
				require.Equal(t, ErrNotExist, errors.Cause(err))
			} else {
				require.NoError(t, err)
				require.Equal(t, []byte("new"), value)
			}
		})
	}
}

func TestKvStoreWithCacheClonesSlicesAndDeleteNamespace(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	cfg := DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "cached.db")
	base := NewBoltDB(cfg)
	r.NoError(base.Start(ctx))
	defer func() { r.NoError(base.Stop(ctx)) }()

	cached := NewKvStoreWithCache(base, 16)

	// Seed cache on read miss, then mutate returned slice: cached copy must remain intact.
	r.NoError(cached.Put("ns1", []byte("k1"), []byte("val1")))
	got1, err := cached.Get("ns1", []byte("k1"))
	r.NoError(err)
	r.Equal([]byte("val1"), got1)
	got1[0] = 'X'

	got2, err := cached.Get("ns1", []byte("k1"))
	r.NoError(err)
	r.Equal([]byte("val1"), got2, "mutating slice returned from cache miss must not corrupt cache")
	got2[0] = 'Y'

	got3, err := cached.Get("ns1", []byte("k1"))
	r.NoError(err)
	r.Equal([]byte("val1"), got3, "mutating slice returned from cache hit must not corrupt cache")

	// Mutating slice passed into Put must not corrupt cache.
	putVal := []byte("val2")
	r.NoError(cached.Put("ns1", []byte("k1"), putVal))
	putVal[0] = 'Z'
	got4, err := cached.Get("ns1", []byte("k1"))
	r.NoError(err)
	r.Equal([]byte("val2"), got4, "mutating slice passed to Put must not corrupt cache")

	// Mutating slice passed into WriteBatch must not corrupt cache.
	batchVal := []byte("val3")
	b := batch.NewBatch()
	b.Put("ns1", []byte("k1"), batchVal, "")
	r.NoError(cached.WriteBatch(b))
	batchVal[0] = 'W'
	got5, err := cached.Get("ns1", []byte("k1"))
	r.NoError(err)
	r.Equal([]byte("val3"), got5, "mutating slice passed to WriteBatch must not corrupt cache")

	// Delete(ns, nil) must invalidate all cached keys in that namespace without touching other namespaces.
	r.NoError(cached.Put("ns1", []byte("k2"), []byte("v2")))
	_, err = cached.Get("ns1", []byte("k2"))
	r.NoError(err)
	r.NoError(cached.Put("ns2", []byte("k1"), []byte("other")))
	_, err = cached.Get("ns2", []byte("k1"))
	r.NoError(err)

	r.NoError(cached.Delete("ns1", nil))
	_, err = cached.Get("ns1", []byte("k1"))
	r.True(errors.Is(err, ErrNotExist) || errors.Is(err, ErrBucketNotExist), "unexpected err: %v", err)
	_, err = cached.Get("ns1", []byte("k2"))
	r.True(errors.Is(err, ErrNotExist) || errors.Is(err, ErrBucketNotExist), "unexpected err: %v", err)

	other, err := cached.Get("ns2", []byte("k1"))
	r.NoError(err)
	r.Equal([]byte("other"), other)
}
