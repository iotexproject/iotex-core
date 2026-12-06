// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package filedao

import (
	"context"
	"sync/atomic"
	"unsafe"

	"github.com/pkg/errors"

	"github.com/iotexproject/go-pkgs/cache"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
)

// namespace for hash, block, and header storage
const (
	_hashDataNS          = "hsh"
	_blockDataNS         = "bdn"
	_headerDataNs        = "hdr"
	_qconProducerNS      = "qcp"
	_qconEpochSnapshotNS = "qce"
	_qconCursorNS        = "qcc"
)

var (
	_fileHeaderKey = []byte("fh")
)

type (
	// fileDAOv2 handles chain db file after file split activation at v1.1.2
	fileDAOv2 struct {
		filename        string
		header          *FileHeader
		tip             *FileTip
		blkBuffer       *stagingBuffer
		blkStorePbCache cache.LRUCache
		kvStore         db.KVStore
		hashStore       db.CountingIndex // store block hash
		blkStore        db.CountingIndex // store raw blocks
		sysStore        db.CountingIndex // store transaction log
		deser           *block.Deserializer
	}
)

// newFileDAOv2 creates a new v2 file
func newFileDAOv2(bottom uint64, cfg db.Config, deser *block.Deserializer) (*fileDAOv2, error) {
	if bottom == 0 {
		return nil, ErrNotSupported
	}

	fd := fileDAOv2{
		filename: cfg.DbPath,
		header: &FileHeader{
			Version:        FileV2,
			Compressor:     cfg.Compressor,
			BlockStoreSize: uint64(cfg.BlockStoreBatchSize),
			Start:          bottom,
		},
		tip: &FileTip{
			Height: bottom - 1,
		},
		blkStorePbCache: cache.NewThreadSafeLruCache(16),
		kvStore:         db.NewBoltDB(cfg),
		deser:           deser,
	}
	return &fd, nil
}

// openFileDAOv2 opens an existing v2 file
func openFileDAOv2(cfg db.Config, deser *block.Deserializer) *fileDAOv2 {
	return &fileDAOv2{
		filename:        cfg.DbPath,
		blkStorePbCache: cache.NewThreadSafeLruCache(16),
		kvStore:         db.NewBoltDB(cfg),
		deser:           deser,
	}
}

func (fd *fileDAOv2) Start(ctx context.Context) error {
	if err := fd.kvStore.Start(ctx); err != nil {
		return err
	}

	// check file header
	header, err := ReadHeaderV2(fd.kvStore)
	if err != nil {
		if errors.Cause(err) != db.ErrBucketNotExist && errors.Cause(err) != db.ErrNotExist {
			return errors.Wrap(err, "failed to get file header")
		}
		// write file header and tip
		if err = WriteHeaderV2(fd.kvStore, fd.header); err != nil {
			return err
		}
		if err = WriteTip(fd.kvStore, _headerDataNs, _topHeightKey, fd.tip); err != nil {
			return err
		}
	} else {
		fd.header = header
		// read file tip
		if fd.tip, err = ReadTip(fd.kvStore, _headerDataNs, _topHeightKey); err != nil {
			return err
		}
	}

	// create counting index for hash, blk, and transaction log
	if fd.hashStore, err = db.NewCountingIndexNX(fd.kvStore, []byte(_hashDataNS)); err != nil {
		return err
	}
	if fd.blkStore, err = db.NewCountingIndexNX(fd.kvStore, []byte(_blockDataNS)); err != nil {
		return err
	}
	if fd.sysStore, err = db.NewCountingIndexNX(fd.kvStore, []byte(_systemLogNS)); err != nil {
		return err
	}

	// populate staging buffer
	if fd.blkBuffer, err = fd.populateStagingBuffer(); err != nil {
		return err
	}
	return nil
}

func (fd *fileDAOv2) Stop(ctx context.Context) error {
	return fd.kvStore.Stop(ctx)
}

func (fd *fileDAOv2) Height() (uint64, error) {
	tip := fd.loadTip()
	return tip.Height, nil
}

func (fd *fileDAOv2) Bottom() (uint64, error) {
	return fd.header.Start, nil
}

func (fd *fileDAOv2) ContainsHeight(height uint64) bool {
	return fd.header.Start <= height && height <= fd.loadTip().Height
}

func (fd *fileDAOv2) GetBlockHash(height uint64) (hash.Hash256, error) {
	if height == 0 {
		return block.GenesisHash(), nil
	}
	if !fd.ContainsHeight(height) {
		return hash.ZeroHash256, db.ErrNotExist
	}
	h, err := fd.hashStore.Get(height - fd.header.Start)
	if err != nil {
		return hash.ZeroHash256, errors.Wrap(err, "failed to get block hash")
	}
	return hash.BytesToHash256(h), nil
}

func (fd *fileDAOv2) GetBlockHeight(h hash.Hash256) (uint64, error) {
	if h == block.GenesisHash() {
		return 0, nil
	}
	value, err := getValueMustBe8Bytes(fd.kvStore, _blockHashHeightMappingNS, hashKey(h))
	if err != nil {
		return 0, errors.Wrap(err, "failed to get block height")
	}
	return byteutil.BytesToUint64BigEndian(value), nil
}

func (fd *fileDAOv2) GetBlock(h hash.Hash256) (*block.Block, error) {
	height, err := fd.GetBlockHeight(h)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get block")
	}
	return fd.GetBlockByHeight(height)
}

func (fd *fileDAOv2) GetBlockByHeight(height uint64) (*block.Block, error) {
	if height == 0 {
		return block.GenesisBlock(), nil
	}
	blk, err := fd.getBlock(height)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get block at height %d", height)
	}
	return blk, nil
}

func (fd *fileDAOv2) GetReceipts(height uint64) ([]*action.Receipt, error) {
	receipts, err := fd.getReceipt(height)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get receipts at height %d", height)
	}
	return receipts, nil
}

func (fd *fileDAOv2) ContainsTransactionLog() bool {
	return true
}

func (fd *fileDAOv2) TransactionLogs(height uint64) (*iotextypes.TransactionLogs, error) {
	if !fd.ContainsHeight(height) {
		return nil, ErrNotSupported
	}

	value, err := fd.sysStore.Get(height - fd.header.Start)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get transaction log at height %d", height)
	}
	value, err = decompBytes(value, fd.header.Compressor)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get transaction log at height %d", height)
	}
	return block.DeserializeSystemLogPb(value)
}

// PutBlock writes the block in a single batch, and updates the in-memory state
// (index sizes, staging buffer and tip) only after the batch is committed. So a
// failed write leaves fd unchanged, and the same block can be put again.
// It assumes a single writer.
func (fd *fileDAOv2) PutBlock(_ context.Context, blk *block.Block) error {
	tip := fd.loadTip()
	if blk.Height() != tip.Height+1 {
		return ErrInvalidTipHeight
	}

	b := batch.NewBatch()
	// write tip hash and hash-height mapping
	applyHash, err := fd.putTipHashHeightMapping(b, blk)
	if err != nil {
		return errors.Wrap(err, "failed to write hash-height mapping")
	}

	// write block data
	applyBlock, err := fd.putBlock(b, blk)
	if err != nil {
		return errors.Wrap(err, "failed to write block")
	}

	if !blk.Header.HasClassicalPubKey() && blk.Header.HasProducerCandidateID() {
		if pk := blk.PublicKey(); pk != nil && pk.Address() != nil {
			b.Put(_qconProducerNS, byteutil.Uint64ToBytesBigEndian(blk.Height()), pk.Address().Bytes(), "failed to put QCon producer address")
		}
	}

	// write receipt and transaction log
	applyLog, err := fd.putTransactionLog(b, blk)
	if err != nil {
		return errors.Wrap(err, "failed to write receipt")
	}

	if err := fd.kvStore.WriteBatch(b); err != nil {
		return errors.Wrapf(err, "failed to put block at height %d", blk.Height())
	}
	// update in-memory state, data first and tip last, since reads are gated
	// by the tip
	applyHash()
	applyBlock()
	applyLog()
	fd.storeTip(&FileTip{Height: blk.Height(), Hash: blk.HashBlock()})
	return nil
}

// Deprecated: DeleteTipBlock is only used in tests, and its reverts are not
// atomic
func (fd *fileDAOv2) DeleteTipBlock() error {
	tip := fd.loadTip()
	height := tip.Height

	if !fd.ContainsHeight(height) {
		// cannot delete block that does not exist
		return ErrNotSupported
	}

	// delete hash
	if err := fd.hashStore.Revert(1); err != nil {
		return err
	}
	// delete tip of block storage, if new tip height < lowest block stored in it
	if height-1 < fd.lowestBlockOfStoreTip() {
		if err := fd.blkStore.Revert(1); err != nil {
			return err
		}
	}
	// delete transaction log
	if err := fd.sysStore.Revert(1); err != nil {
		return err
	}

	// delete hash -> height mapping
	b := batch.NewBatch()
	b.Delete(_blockHashHeightMappingNS, hashKey(tip.Hash), "failed to delete hash -> height mapping")
	b.Delete(_qconProducerNS, byteutil.Uint64ToBytesBigEndian(height), "failed to delete QCon producer address")

	// update file tip
	var (
		h   = hash.ZeroHash256
		err error
	)
	if height > fd.header.Start {
		h, err = fd.GetBlockHash(height - 1)
		if err != nil {
			return err
		}
	}
	tip = &FileTip{Height: height - 1, Hash: h}
	ser, err := tip.Serialize()
	if err != nil {
		return err
	}
	b.Put(_headerDataNs, _topHeightKey, ser, "failed to put file tip")

	if err := fd.kvStore.WriteBatch(b); err != nil {
		return err
	}
	fd.storeTip(tip)
	return nil
}

func (fd *fileDAOv2) PutQConEpochSnapshot(epoch uint64, data []byte) error {
	return fd.kvStore.Put(_qconEpochSnapshotNS, byteutil.Uint64ToBytesBigEndian(epoch), data)
}

func (fd *fileDAOv2) QConEpochSnapshot(epoch uint64) ([]byte, error) {
	return fd.kvStore.Get(_qconEpochSnapshotNS, byteutil.Uint64ToBytesBigEndian(epoch))
}

func (fd *fileDAOv2) PutQConConsensusCursor(candID [20]byte, data []byte) error {
	return fd.kvStore.Put(_qconCursorNS, candID[:], data)
}

func (fd *fileDAOv2) QConConsensusCursor(candID [20]byte) ([]byte, error) {
	return fd.kvStore.Get(_qconCursorNS, candID[:])
}

func (fd *fileDAOv2) PutQConCanonicalState(data []byte) error {
	return fd.kvStore.Put(_qconCursorNS, []byte("c:state"), data)
}

func (fd *fileDAOv2) QConCanonicalState() ([]byte, error) {
	return fd.kvStore.Get(_qconCursorNS, []byte("c:state"))
}

func qconCursorHeightKey(canonical bool) []byte {
	if canonical {
		return []byte("h:canon")
	}
	return []byte("h:local")
}

func (fd *fileDAOv2) PutQConCursorHeight(canonical bool, height uint64) error {
	return fd.kvStore.Put(_qconCursorNS, qconCursorHeightKey(canonical), byteutil.Uint64ToBytesBigEndian(height))
}

func (fd *fileDAOv2) QConCursorHeight(canonical bool) (uint64, error) {
	raw, err := fd.kvStore.Get(_qconCursorNS, qconCursorHeightKey(canonical))
	if err != nil {
		return 0, err
	}
	if len(raw) != 8 {
		return 0, ErrDataCorruption
	}
	return byteutil.BytesToUint64BigEndian(raw), nil
}

func (fd *fileDAOv2) loadTip() *FileTip {
	p := (*unsafe.Pointer)(unsafe.Pointer(&fd.tip))
	return (*FileTip)(atomic.LoadPointer(p))
}

func (fd *fileDAOv2) storeTip(tip *FileTip) {
	p := (*unsafe.Pointer)(unsafe.Pointer(&fd.tip))
	atomic.StorePointer(p, unsafe.Pointer(tip))
}
