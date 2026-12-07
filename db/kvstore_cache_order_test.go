package db

import (
	"context"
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
