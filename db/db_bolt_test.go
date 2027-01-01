// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package db

import (
	"context"
	"fmt"
	"math/rand"
	"syscall"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestBoltDB_NilDB_DoesNotPanic(t *testing.T) {
	r := require.New(t)

	cfg := DefaultConfig
	kv := NewBoltDB(cfg)

	// ensure all methods return the error instead of panicking if the db is nil.
	r.Equal(kv.BucketExists("namespace"), false)

	_, _, err := kv.Filter("namespace", func(k, v []byte) bool {
		return true
	}, []byte("minKey"), []byte("maxKey"))
	r.Errorf(err, "db hasn't started")

	_, err = kv.Get("namespace", []byte("test"))
	r.Errorf(err, "db hasn't started")

	_, err = kv.GetBucketByPrefix([]byte("namespace"))
	r.Errorf(err, "db hasn't started")
	_, err = kv.GetKeyByPrefix([]byte("namespace"), []byte("prefix"))
	r.Errorf(err, "db hasn't started")

	r.Errorf(kv.Delete("test", []byte("key")), "db hasn't started")
	r.Errorf(kv.Purge([]byte("name"), 123), "db hasn't started")
	r.Errorf(kv.Insert([]byte("name"), 123, []byte("value")), "db hasn't started")
	r.Errorf(kv.Put("test", []byte("key"), []byte("value")), "db hasn't started")
	r.Errorf(kv.Remove([]byte("name"), 123), "db hasn't started")
	r.Errorf(kv.WriteBatch(batch.NewBatch()), "db hasn't started")

	_, err = kv.Range("namespace", []byte("key"), 0)
	r.Errorf(err, "db hasn't started")

	_, err = kv.SeekNext([]byte("key"), 12)
	r.Errorf(err, "db hasn't started")

	_, err = kv.SeekPrev([]byte("key"), 12)
	r.Errorf(err, "db hasn't started")
}

func TestBucketExists(t *testing.T) {
	r := require.New(t)
	testPath, err := testutil.PathOfTempFile("test-bucket")
	r.NoError(err)
	defer func() {
		testutil.CleanupPath(testPath)
	}()

	cfg := DefaultConfig
	cfg.DbPath = testPath
	kv := NewBoltDB(cfg)
	ctx := context.Background()
	r.NoError(kv.Start(ctx))
	defer kv.Stop(ctx)
	r.False(kv.BucketExists("name"))
	r.NoError(kv.Put("name", []byte("key"), []byte{}))
	r.True(kv.BucketExists("name"))
	v, err := kv.Get("name", []byte("key"))
	r.NoError(err)
	r.Equal([]byte{}, v)
}

func TestBoltDBSeekPrevNotExist(t *testing.T) {
	r := require.New(t)
	testPath, err := testutil.PathOfTempFile("test-seekprev")
	r.NoError(err)
	defer testutil.CleanupPath(testPath)

	cfg := DefaultConfig
	cfg.DbPath = testPath
	kv := NewBoltDB(cfg)
	ctx := context.Background()
	r.NoError(kv.Start(ctx))
	defer func() { r.NoError(kv.Stop(ctx)) }()

	ns := []byte("buckets")
	// Missing bucket returns ErrBucketNotExist.
	_, err = kv.SeekPrev(ns, 100)
	r.Equal(ErrBucketNotExist, errors.Cause(err))

	// Put an empty value at key 200.
	r.NoError(kv.Put(string(ns), []byte{0, 0, 0, 0, 0, 0, 0, 200}, []byte{}))

	// Key earlier than earliest stored key returns ErrNotExist.
	_, err = kv.SeekPrev(ns, 100)
	r.Equal(ErrNotExist, errors.Cause(err))

	// Key after stored empty value returns empty slice with nil error.
	v, err := kv.SeekPrev(ns, 250)
	r.NoError(err)
	r.Empty(v)
}

func TestDiskfullErr(t *testing.T) {
	err := fmt.Errorf("write /run/data/chain.db: %w", syscall.ENOSPC)
	require.True(t, errors.Is(err, syscall.ENOSPC))
}

func BenchmarkBoltDB_Get(b *testing.B) {
	runBenchmark := func(b *testing.B, size int) {
		path, err := testutil.PathOfTempFile("boltdb")
		require.NoError(b, err)
		defer testutil.CleanupPath(path)
		db := BoltDB{
			path:   path,
			config: DefaultConfig,
		}
		db.Start(context.Background())
		defer db.Stop(context.Background())

		key := []byte("key")
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(rand.Int())
		}
		require.NoError(b, db.Put("ns", key, data))

		b.ResetTimer()
		for n := 0; n < b.N; n++ {
			b.StartTimer()
			_, err := db.Get("ns", key)
			b.StopTimer()
			require.NoError(b, err)
		}
	}

	b.Run("100", func(b *testing.B) {
		runBenchmark(b, 100)
	})
	b.Run("10000", func(b *testing.B) {
		runBenchmark(b, 100)
	})
	b.Run("1000000", func(b *testing.B) {
		runBenchmark(b, 100)
	})
}
