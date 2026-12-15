package filedao

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
)

type initialBatchStore struct {
	db.KVStore
	err       error
	puts      int
	batchSize int
}

func (s *initialBatchStore) Put(ns string, key, value []byte) error {
	s.puts++
	return s.KVStore.Put(ns, key, value)
}

func (s *initialBatchStore) WriteBatch(b batch.KVStoreBatch) error {
	s.batchSize = b.Size()
	if s.err != nil {
		return s.err
	}
	return s.KVStore.WriteBatch(b)
}

func TestV2InitialMetadataBatch(t *testing.T) {
	fd, err := newFileDAOv2InMem(5)
	require.NoError(t, err)
	expected := errors.New("batch write failed")
	store := &initialBatchStore{KVStore: fd.kvStore, err: expected}
	fd.kvStore = store
	require.ErrorIs(t, fd.Start(context.Background()), expected)
	require.Equal(t, 2, store.batchSize)
	require.Zero(t, store.puts)
	_, err = ReadHeaderV2(store)
	require.Error(t, err)
	store.err = nil
	require.NoError(t, fd.initializeHeaderAndTip())
	header, err := ReadHeaderV2(store)
	require.NoError(t, err)
	require.EqualValues(t, 5, header.Start)
	tip, err := ReadTip(store, _headerDataNs, _topHeightKey)
	require.NoError(t, err)
	require.EqualValues(t, 4, tip.Height)
	require.NoError(t, fd.Stop(context.Background()))
}

func TestV2HeaderOnlyRecovery(t *testing.T) {
	for _, populated := range []bool{false, true} {
		t.Run(map[bool]string{false: "Empty", true: "WithHashes"}[populated], func(t *testing.T) {
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(t.TempDir(), "blocks.db")
			fd, err := newFileDAOv2(5, cfg, block.NewDeserializer(_defaultEVMNetworkID))
			require.NoError(t, err)
			ctx := context.Background()
			require.NoError(t, fd.kvStore.Start(ctx))
			require.NoError(t, WriteHeaderV2(fd.kvStore, fd.header))
			if populated {
				require.NoError(t, fd.kvStore.Put(_hashDataNS, []byte("key"), []byte("value")))
			}
			require.NoError(t, fd.Stop(ctx))
			reopened := openFileDAOv2(cfg, block.NewDeserializer(_defaultEVMNetworkID))
			t.Cleanup(func() { require.NoError(t, reopened.Stop(ctx)) })
			err = reopened.Start(ctx)
			if populated {
				require.ErrorIs(t, err, ErrFileInvalid)
				return
			}
			require.NoError(t, err)
			height, err := reopened.Height()
			require.NoError(t, err)
			require.EqualValues(t, 4, height)
			require.NoError(t, testCommitBlocks(t, reopened, 5, 5, hash.ZeroHash256))
		})
	}
}

func TestV2RotationFailureKeepsRouting(t *testing.T) {
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "blocks.db")
	fd, err := NewFileDAO(cfg, block.NewDeserializer(_defaultEVMNetworkID))
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, fd.Start(ctx))
	t.Cleanup(func() { require.NoError(t, fd.Stop(ctx)) })
	manager := fd.(*fileDAO)
	current := manager.currFd
	routes := len(manager.v2Fd.Indices)
	index, split := manager.topIndex, manager.splitHeight
	path := kthAuxFileName(cfg.DbPath, index+1)
	require.NoError(t, os.Mkdir(path, 0700))
	manager.lock.Lock()
	err = manager.addNewV2File(1)
	manager.lock.Unlock()
	require.Error(t, err)
	require.Same(t, current, manager.currFd)
	require.Len(t, manager.v2Fd.Indices, routes)
	require.Equal(t, index, manager.topIndex)
	require.Equal(t, split, manager.splitHeight)
	require.NoError(t, os.Remove(path))
	manager.lock.Lock()
	err = manager.addNewV2File(2)
	manager.lock.Unlock()
	require.ErrorIs(t, err, ErrInvalidTipHeight)
	require.Same(t, current, manager.currFd)
	require.Len(t, manager.v2Fd.Indices, routes)
	cfg.DbPath = path
	reopened := db.NewBoltDB(cfg)
	require.NoError(t, reopened.Start(ctx))
	require.NoError(t, reopened.Stop(ctx))
}

func TestV2ConcurrentRoutingAndRotation(t *testing.T) {
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "blocks.db")
	cfg.V2BlocksToSplitDB = 2
	fd, err := NewFileDAO(cfg, block.NewDeserializer(_defaultEVMNetworkID))
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, fd.Start(ctx))
	t.Cleanup(func() { require.NoError(t, fd.Stop(ctx)) })
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			_, _ = fd.Height()
			_, _ = fd.GetBlockHeight(hash.ZeroHash256)
			_, _ = fd.GetBlock(hash.ZeroHash256)
			_, _ = fd.GetBlockHash(1)
			_ = fd.ContainsTransactionLog()
			manager := fd.(*fileDAO).v2Manager()
			_, _ = manager.TopFd()
		}
	}()
	err = testCommitBlocks(t, fd, 1, 12, hash.ZeroHash256)
	close(done)
	wg.Wait()
	require.NoError(t, err)
}

type indexWriteError struct {
	db.RangeIndex
	err error
}

func (i indexWriteError) Insert(uint64, []byte) error { return i.err }

func TestLegacyRotationErrors(t *testing.T) {
	for _, stage := range []string{"Open", "Index"} {
		t.Run(stage, func(t *testing.T) {
			cfg := db.DefaultConfig
			cfg.DbPath = filepath.Join(t.TempDir(), "blocks.db")
			cfg.SplitDBSizeMB = 1
			cfg.SplitDBHeight = 0
			dao, err := newFileDAOLegacy(cfg, block.NewDeserializer(_defaultEVMNetworkID))
			require.NoError(t, err)
			fd := dao.(*fileDAOLegacy)
			ctx := context.Background()
			require.NoError(t, fd.Start(ctx))
			t.Cleanup(func() { require.NoError(t, fd.Stop(ctx)) })
			path := kthAuxFileName(cfg.DbPath, 1)
			require.NoError(t, os.WriteFile(path, make([]byte, cfg.SplitDBSize()+1), 0600))
			fd.topIndex.Store(uint64(1))
			expected := errors.New("index write failed")
			if stage == "Open" {
				require.NoError(t, os.Mkdir(kthAuxFileName(cfg.DbPath, 2), 0700))
			} else {
				fd.htf = indexWriteError{err: expected}
			}
			_, _, err = fd.getTopDB(1)
			require.Error(t, err)
			if stage == "Index" {
				require.ErrorIs(t, err, expected)
			}
			require.EqualValues(t, 1, fd.topIndex.Load())
			_, ok := fd.kvStores.Get(uint64(2))
			require.False(t, ok)
			if stage == "Index" {
				cfg.DbPath = kthAuxFileName(cfg.DbPath, 2)
				reopened := db.NewBoltDB(cfg)
				require.NoError(t, reopened.Start(ctx))
				require.NoError(t, reopened.Stop(ctx))
			}
		})
	}
}
