// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package db

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/db/batch"
)

func TestBoltDBZeroRetriesExecutesMutations(t *testing.T) {
	r := require.New(t)
	dbPath := filepath.Join(t.TempDir(), "zero-retries.db")
	b := NewBoltDB(Config{
		DbPath:     dbPath,
		NumRetries: 0,
	})
	ctx := context.Background()
	r.NoError(b.Start(ctx))
	defer func() { r.NoError(b.Stop(ctx)) }()

	// Put + Delete must actually delete even when NumRetries == 0.
	r.NoError(b.Put("ns", []byte("k1"), []byte("v1")))
	got, err := b.Get("ns", []byte("k1"))
	r.NoError(err)
	r.Equal([]byte("v1"), got)

	r.NoError(b.Delete("ns", []byte("k1")))
	_, err = b.Get("ns", []byte("k1"))
	r.ErrorIs(errors.Cause(err), ErrNotExist)

	// RangeIndex Insert, Remove, and Purge must actually execute when NumRetries == 0.
	bucket := []byte("range-ns")
	ri, err := NewRangeIndex(b, bucket, []byte("init"))
	r.NoError(err)
	r.NoError(ri.Insert(10, []byte("val10")))
	r.NoError(ri.Insert(20, []byte("val20")))
	r.NoError(ri.Insert(30, []byte("val30")))

	val, err := ri.Get(10)
	r.NoError(err)
	r.Equal([]byte("val10"), val)

	r.NoError(ri.Delete(10))
	val, err = ri.Get(10)
	r.NoError(err)
	r.Equal([]byte("init"), val)

	r.NoError(ri.Purge(20))
	val, err = ri.Get(20)
	r.NoError(err)
	r.Equal(NotExist, val)
	val, err = ri.Get(30)
	r.NoError(err)
	r.Equal([]byte("val30"), val)
}

func TestBoltDBVersionedZeroRetriesCommitBatch(t *testing.T) {
	r := require.New(t)
	dbPath := filepath.Join(t.TempDir(), "versioned-zero-retries.db")
	b := NewBoltDBVersioned(Config{
		DbPath:     dbPath,
		NumRetries: 0,
	}, VnsOption(Namespace{ns: "vns", keyLen: 4}))
	ctx := context.Background()
	r.NoError(b.Start(ctx))
	defer func() { r.NoError(b.Stop(ctx)) }()

	kvsb := batch.NewBatch()
	kvsb.Put("vns", []byte("key1"), []byte("val1"), "put versioned")
	kvsb.Put("plain", []byte("pk1"), []byte("pv1"), "put non-versioned")
	r.NoError(b.CommitBatch(1, kvsb))

	gotV, err := b.Get(1, "vns", []byte("key1"))
	r.NoError(err)
	r.Equal([]byte("val1"), gotV)

	gotP, err := b.Get(1, "plain", []byte("pk1"))
	r.NoError(err)
	r.Equal([]byte("pv1"), gotP)
}

type stubRangeKV struct {
	KVStoreWithRange
	val []byte
	err error
}

func (s *stubRangeKV) Get(string, []byte) ([]byte, error) {
	return s.val, s.err
}

func TestGetCountingIndexErrorsAndCorruption(t *testing.T) {
	r := require.New(t)

	t.Run("propagates non-ErrNotExist error", func(t *testing.T) {
		kv := &stubRangeKV{err: ErrIO}
		_, err := GetCountingIndex(kv, []byte("idx"))
		r.Error(err)
		r.ErrorIs(errors.Cause(err), ErrIO)
	})

	t.Run("returns ErrNotExist when value is nil without error", func(t *testing.T) {
		kv := &stubRangeKV{val: nil, err: nil}
		_, err := GetCountingIndex(kv, []byte("idx"))
		r.Error(err)
		r.ErrorIs(errors.Cause(err), ErrNotExist)
	})

	t.Run("rejects short corrupted count bytes without panicking", func(t *testing.T) {
		kv := &stubRangeKV{val: []byte{1, 2, 3}, err: nil}
		r.NotPanics(func() {
			_, err := GetCountingIndex(kv, []byte("idx"))
			r.Error(err)
			r.ErrorIs(errors.Cause(err), ErrInvalid)
		})
	})
}
