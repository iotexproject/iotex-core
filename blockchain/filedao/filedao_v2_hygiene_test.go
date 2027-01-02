// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package filedao

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
)

type trackingKVStore struct {
	db.KVStoreWithRange
	startErr error
	started  int
	stopped  int
}

func (s *trackingKVStore) Start(ctx context.Context) error {
	if s.startErr != nil {
		return s.startErr
	}
	if err := s.KVStoreWithRange.Start(ctx); err != nil {
		return err
	}
	s.started++
	return nil
}

func (s *trackingKVStore) Stop(ctx context.Context) error {
	s.stopped++
	return s.KVStoreWithRange.Stop(ctx)
}

func TestFileV2ManagerPropagatesDataCorruption(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	deser := block.NewDeserializer(0)

	cfg1 := db.DefaultConfig
	cfg1.DbPath = filepath.Join(t.TempDir(), "shard1.db")
	fd1, err := newFileDAOv2(1, cfg1, deser)
	r.NoError(err)

	cfg2 := db.DefaultConfig
	cfg2.DbPath = filepath.Join(t.TempDir(), "shard2.db")
	fd2, err := newFileDAOv2(101, cfg2, deser)
	r.NoError(err)

	mgr, err := newFileV2Manager([]*fileDAOv2{fd1, fd2})
	r.NoError(err)
	r.NoError(mgr.Start(ctx))
	defer func() { r.NoError(mgr.Stop(ctx)) }()

	// Inject a corrupted (non-8-byte) hash->height value in shard 1.
	badHash := hash.Hash256b([]byte("corrupt-hash-entry"))
	r.NoError(fd1.kvStore.Put(_blockHashHeightMappingNS, hashKey(badHash), []byte{1, 2, 3}))

	_, err = mgr.GetBlockHeight(badHash)
	r.ErrorIs(err, ErrDataCorruption, "GetBlockHeight must propagate ErrDataCorruption instead of masking as db.ErrNotExist")

	_, err = mgr.GetBlock(badHash)
	r.ErrorIs(err, ErrDataCorruption, "GetBlock must propagate ErrDataCorruption instead of masking as db.ErrNotExist")

	// Missing hash still returns db.ErrNotExist.
	missingHash := hash.Hash256b([]byte("missing-hash-entry"))
	_, err = mgr.GetBlockHeight(missingHash)
	r.ErrorIs(err, db.ErrNotExist)
	_, err = mgr.GetBlock(missingHash)
	r.ErrorIs(err, db.ErrNotExist)
}

func TestFileV2ManagerStartFailureClosesOpenedShards(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	deser := block.NewDeserializer(0)

	cfg1 := db.DefaultConfig
	cfg1.DbPath = filepath.Join(t.TempDir(), "shard1.db")
	kv1 := &trackingKVStore{KVStoreWithRange: db.NewBoltDB(cfg1)}
	fd1, err := newFileDAOv2(1, cfg1, deser)
	r.NoError(err)
	fd1.kvStore = kv1

	startBoom := errors.New("shard 2 start failed")
	cfg2 := db.DefaultConfig
	cfg2.DbPath = filepath.Join(t.TempDir(), "shard2.db")
	kv2 := &trackingKVStore{KVStoreWithRange: db.NewBoltDB(cfg2), startErr: startBoom}
	fd2, err := newFileDAOv2(101, cfg2, deser)
	r.NoError(err)
	fd2.kvStore = kv2

	mgr, err := newFileV2Manager([]*fileDAOv2{fd1, fd2})
	r.NoError(err)

	err = mgr.Start(ctx)
	r.ErrorIs(err, startBoom)
	r.Equal(1, kv1.started)
	r.Equal(1, kv1.stopped, "already-started shard 1 must be closed when shard 2 fails Start")
	r.Equal(0, kv2.stopped)
}

func TestFileDAOv2StartFailureClosesKVStore(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	deser := block.NewDeserializer(0)

	// Pre-populate a corrupt file header so ReadHeaderV2 fails after kvStore.Start succeeds.
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "corrupt-header.db")
	base := db.NewBoltDB(cfg)
	r.NoError(base.Start(ctx))
	r.NoError(base.Put(_headerDataNs, _fileHeaderKey, []byte("not-a-valid-header")))
	r.NoError(base.Stop(ctx))

	kv := &trackingKVStore{KVStoreWithRange: db.NewBoltDB(cfg)}
	fd := openFileDAOv2(cfg, deser)
	fd.kvStore = kv

	r.Error(fd.Start(ctx))
	r.Equal(1, kv.started)
	r.Equal(1, kv.stopped, "fileDAOv2.Start must close kvStore if initialization fails after kvStore.Start")
}
