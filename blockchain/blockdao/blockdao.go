// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockdao

import (
	"context"
	"math/big"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/go-pkgs/cache"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/prometheustimer"
)

// vars
var (
	_cacheMtc = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_blockdao_cache",
			Help: "IoTeX blockdao cache counter.",
		},
		[]string{"result"},
	)
)

type (
	// BlockDAO represents the block data access object
	BlockDAO interface {
		BlockStore
		GetBlob(hash.Hash256) (*types.BlobTxSidecar, string, error)
		GetBlobsByHeight(uint64) ([]*types.BlobTxSidecar, []string, error)
	}

	BlockStore interface {
		Start(context.Context) error
		Stop(context.Context) error
		Height() (uint64, error)
		GetBlockHash(uint64) (hash.Hash256, error)
		GetBlockHeight(hash.Hash256) (uint64, error)
		GetBlock(hash.Hash256) (*block.Block, error)
		GetBlockByHeight(uint64) (*block.Block, error)
		GetReceipts(uint64) ([]*action.Receipt, error)
		ContainsTransactionLog() bool
		TransactionLogs(uint64) (*iotextypes.TransactionLogs, error)
		PutBlock(context.Context, *block.Block) error
		Header(hash.Hash256) (*block.Header, error)
		HeaderByHeight(uint64) (*block.Header, error)
		FooterByHeight(uint64) (*block.Footer, error)
	}

	blockDAO struct {
		blockStore     BlockStore
		blobStore      BlobStore
		receiptIndexer *ReceiptIndexer
		txLogIndexer   *TransactionLogIndexer
		indexers       []BlockIndexer
		timerFactory   *prometheustimer.TimerFactory
		lifecycle      lifecycle.Lifecycle
		headerCache    cache.LRUCache
		footerCache    cache.LRUCache
		receiptCache   cache.LRUCache
		blockCache     cache.LRUCache
		txLogCache     cache.LRUCache
		tipHeight      uint64
		stopAtHeight   uint64
	}
)

type Option func(*blockDAO)

func WithBlobStore(bs BlobStore) Option {
	return func(dao *blockDAO) {
		dao.blobStore = bs
	}
}

// WithReceiptIndexer adds receipt indexer to block DAO
func WithReceiptIndexer(ri *ReceiptIndexer) Option {
	return func(dao *blockDAO) {
		dao.receiptIndexer = ri
	}
}

// WithTransactionLogIndexer adds transaction log indexer to block DAO
func WithTransactionLogIndexer(ti *TransactionLogIndexer) Option {
	return func(dao *blockDAO) {
		dao.txLogIndexer = ti
	}
}

// WithStopAtHeight caps the startup indexer catch-up at the given height instead
// of running all the way to the block DAO tip. Zero keeps the default behaviour.
func WithStopAtHeight(height uint64) Option {
	return func(dao *blockDAO) {
		dao.stopAtHeight = height
	}
}

// NewBlockDAOWithIndexersAndCache returns a BlockDAO with indexers which will consume blocks appended, and
// caches which will speed up reading
func NewBlockDAOWithIndexersAndCache(blkStore BlockStore, indexers []BlockIndexer, cacheSize int, opts ...Option) BlockDAO {
	if blkStore == nil {
		return nil
	}

	blockDAO := &blockDAO{
		blockStore: blkStore,
		indexers:   indexers,
	}
	for _, opt := range opts {
		opt(blockDAO)
	}

	if blockDAO.blobStore != nil {
		blockDAO.lifecycle.Add(blockDAO.blobStore)
	}
	if blockDAO.receiptIndexer != nil {
		blockDAO.lifecycle.Add(blockDAO.receiptIndexer)
	}
	if blockDAO.txLogIndexer != nil {
		blockDAO.lifecycle.Add(blockDAO.txLogIndexer)
	}
	for _, indexer := range indexers {
		blockDAO.lifecycle.Add(indexer)
	}
	if cacheSize > 0 {
		blockDAO.headerCache = cache.NewThreadSafeLruCache(cacheSize)
		blockDAO.footerCache = cache.NewThreadSafeLruCache(cacheSize)
		blockDAO.receiptCache = cache.NewThreadSafeLruCache(cacheSize)
		blockDAO.blockCache = cache.NewThreadSafeLruCache(cacheSize)
		blockDAO.txLogCache = cache.NewThreadSafeLruCache(cacheSize)
	}
	timerFactory, err := prometheustimer.New(
		"iotex_block_dao_perf",
		"Performance of block DAO",
		[]string{"type"},
		[]string{"default"},
	)
	if err != nil {
		return nil
	}
	blockDAO.timerFactory = timerFactory
	return blockDAO
}

// Start starts block DAO and initiates the top height if it doesn't exist
func (dao *blockDAO) Start(ctx context.Context) error {
	log.L().Debug("Starting block DAO...")
	if dao.blockStore != nil {
		if err := dao.blockStore.Start(ctx); err != nil {
			return errors.Wrap(err, "failed to start block store")
		}
	}
	tipHeight, err := dao.blockStore.Height()
	if err != nil {
		return err
	}
	atomic.StoreUint64(&dao.tipHeight, tipHeight)

	checker := NewBlockIndexerChecker(dao)
	if err := dao.lifecycle.OnStartSequentially(
		WithChecker(ctx, checker),
	); err != nil {
		return err
	}

	return dao.checkIndexers(ctx, checker)
}

func (dao *blockDAO) checkIndexers(ctx context.Context, checker BlockIndexerChecker) error {
	if dao.stopAtHeight > 0 {
		log.L().Info("indexer catch-up is capped by stopAtHeight.",
			zap.Uint64("stopAtHeight", dao.stopAtHeight))
	}
	for i, indexer := range dao.indexers {
		if err := checker.CheckIndexer(ctx, indexer, dao.stopAtHeight, func(height uint64) {
			if height%5000 == 0 {
				log.L().Info(
					"indexer is catching up.",
					zap.Int("indexer", i),
					zap.Uint64("height", height),
				)
			}
		}); err != nil {
			return err
		}
		log.L().Info(
			"indexer is up to date.",
			zap.Int("indexer", i),
		)
	}
	return nil
}

func (dao *blockDAO) Stop(ctx context.Context) error {
	if err := dao.lifecycle.OnStopSequentially(ctx); err != nil {
		return err
	}
	if dao.blockStore != nil {
		return dao.blockStore.Stop(ctx)
	}
	return nil
}

func (dao *blockDAO) GetBlockHash(height uint64) (hash.Hash256, error) {
	if height == 0 {
		return block.GenesisHash(), nil
	}
	if header := dao.headerFromCache(height); header != nil {
		return header.HashBlock(), nil
	}
	timer := dao.timerFactory.NewTimer("get_block_hash")
	defer timer.End()
	return dao.blockStore.GetBlockHash(height)
}

func (dao *blockDAO) GetBlockHeight(hash hash.Hash256) (uint64, error) {
	if header := dao.headerFromCache(hash); header != nil {
		return header.Height(), nil
	}
	timer := dao.timerFactory.NewTimer("get_block_height")
	defer timer.End()
	return dao.blockStore.GetBlockHeight(hash)
}

func (dao *blockDAO) GetBlock(hash hash.Hash256) (*block.Block, error) {
	if blk, ok := lruCacheGet(dao.blockCache, hash); ok {
		_cacheMtc.WithLabelValues("hit_block").Inc()
		return blk.(*block.Block), nil
	}
	_cacheMtc.WithLabelValues("miss_block").Inc()

	timer := dao.timerFactory.NewTimer("get_block")
	defer timer.End()
	blk, err := dao.blockStore.GetBlock(hash)
	if err != nil {
		return nil, err
	}
	lruCachePut(dao.blockCache, hash, blk)
	lruCachePut(dao.blockCache, blk.Height(), blk)
	return blk, nil
}

func (dao *blockDAO) GetBlockByHeight(height uint64) (*block.Block, error) {
	if blk, ok := lruCacheGet(dao.blockCache, height); ok {
		_cacheMtc.WithLabelValues("hit_block").Inc()
		return blk.(*block.Block), nil
	}
	_cacheMtc.WithLabelValues("miss_block").Inc()
	timer := dao.timerFactory.NewTimer("get_block_byheight")
	defer timer.End()
	blk, err := dao.blockStore.GetBlockByHeight(height)
	if err != nil {
		return nil, err
	}
	lruCachePut(dao.blockCache, height, blk)
	return blk, nil
}

func (dao *blockDAO) headerFromCache(heightOrHash any) *block.Header {
	if v, ok := lruCacheGet(dao.headerCache, heightOrHash); ok {
		_cacheMtc.WithLabelValues("hit_header").Inc()
		return v.(*block.Header)
	}
	if blk, ok := lruCacheGet(dao.blockCache, heightOrHash); ok {
		_cacheMtc.WithLabelValues("hit_block").Inc()
		return &blk.(*block.Block).Header
	}
	return nil
}

func (dao *blockDAO) HeaderByHeight(height uint64) (*block.Header, error) {
	if v := dao.headerFromCache(height); v != nil {
		return v, nil
	}
	_cacheMtc.WithLabelValues("miss_header").Inc()
	header, err := dao.blockStore.HeaderByHeight(height)
	if err != nil {
		return nil, err
	}

	lruCachePut(dao.headerCache, height, header)
	return header, nil
}

func (dao *blockDAO) FooterByHeight(height uint64) (*block.Footer, error) {
	if v, ok := lruCacheGet(dao.footerCache, height); ok {
		_cacheMtc.WithLabelValues("hit_footer").Inc()
		return v.(*block.Footer), nil
	}
	if v, ok := lruCacheGet(dao.blockCache, height); ok {
		_cacheMtc.WithLabelValues("hit_block").Inc()
		return &v.(*block.Block).Footer, nil
	}
	_cacheMtc.WithLabelValues("miss_footer").Inc()
	footer, err := dao.blockStore.FooterByHeight(height)
	if err != nil {
		return nil, err
	}

	lruCachePut(dao.footerCache, height, footer)
	return footer, nil
}

func (dao *blockDAO) Height() (uint64, error) {
	return dao.blockStore.Height()
}

func (dao *blockDAO) Header(h hash.Hash256) (*block.Header, error) {
	if v := dao.headerFromCache(h); v != nil {
		return v, nil
	}
	_cacheMtc.WithLabelValues("miss_header").Inc()
	header, err := dao.blockStore.Header(h)
	if err != nil {
		// Genesis block (height 0) is never stored via PutBlock, so its header
		// is not in the hash-based index. Check if this hash matches the genesis
		// hash (from genesis config) and return the static genesis block header.
		if h == block.GenesisHash() {
			header := block.GenesisBlock().Header
			return &header, nil
		}
		return nil, err
	}

	lruCachePut(dao.headerCache, h, header)
	return header, nil
}

func (dao *blockDAO) GetReceipts(height uint64) ([]*action.Receipt, error) {
	if receipts, ok := lruCacheGet(dao.receiptCache, height); ok {
		_cacheMtc.WithLabelValues("hit_receipts").Inc()
		return receipts.([]*action.Receipt), nil
	}
	_cacheMtc.WithLabelValues("miss_receipts").Inc()
	timer := dao.timerFactory.NewTimer("get_receipt")
	defer timer.End()
	var receipts []*action.Receipt
	var err error
	if dao.receiptIndexer != nil {
		receipts, err = dao.receiptIndexer.Receipts(height)
		switch errors.Cause(err) {
		case nil:
		case ErrIndexOutOfRange, db.ErrNotExist, db.ErrBucketNotExist:
			receipts = nil
		default:
			return nil, err
		}
	}
	if receipts == nil {
		receipts, err = dao.blockStore.GetReceipts(height)
		if err != nil {
			return nil, err
		}
	}
	// use dao.TransactionLogs (not blockStore) so the transaction-log patch, if any,
	// is reflected in the logs attached to receipts served here.
	tlogs, err := dao.TransactionLogs(height)
	if err != nil {
		return nil, err
	}
	tlogMap := make(map[hash.Hash256][]*action.TransactionLog)
	for _, tlog := range tlogs.GetLogs() {
		t, err := transactionLogsConvert(tlog)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to convert transaction log %v", tlog)
		}
		tlogMap[hash.Hash256(tlog.ActionHash)] = t
	}
	// receipts may be shared pointers (staging buffer / cached block); attach the
	// transaction-log patch to clones so concurrent readers are not mutated and the
	// same receipt is not appended to twice under a cache miss.
	if len(tlogMap) > 0 {
		patched := make([]*action.Receipt, len(receipts))
		for i, r := range receipts {
			if len(r.TransactionLogs()) == 0 {
				if txLogs, ok := tlogMap[r.ActionHash]; ok {
					// shallow-copy the shared receipt and append the patch to the copy;
					// the copy's transactionLogs is empty so append allocates fresh.
					rc := *r
					r = rc.AddTransactionLogs(txLogs...)
				}
			}
			patched[i] = r
		}
		receipts = patched
	}
	lruCachePut(dao.receiptCache, height, receipts)
	return receipts, nil
}

func (dao *blockDAO) ContainsTransactionLog() bool {
	return dao.blockStore.ContainsTransactionLog()
}

func (dao *blockDAO) TransactionLogs(height uint64) (*iotextypes.TransactionLogs, error) {
	if logs, ok := lruCacheGet(dao.txLogCache, height); ok {
		_cacheMtc.WithLabelValues("hit_txlog").Inc()
		return logs.(*iotextypes.TransactionLogs), nil
	}
	_cacheMtc.WithLabelValues("miss_txlog").Inc()
	timer := dao.timerFactory.NewTimer("get_transactionlog")
	defer timer.End()
	var txLogs *iotextypes.TransactionLogs
	var err error
	if dao.txLogIndexer != nil {
		txLogs, err = dao.txLogIndexer.TransactionLogs(height)
		switch errors.Cause(err) {
		case nil:
		case db.ErrNotExist, db.ErrBucketNotExist:
			txLogs = nil
		default:
			return nil, err
		}
	}
	if txLogs == nil {
		txLogs, err = dao.blockStore.TransactionLogs(height)
		if err != nil {
			return nil, err
		}
	}
	lruCachePut(dao.txLogCache, height, txLogs)
	return txLogs, nil
}

func (dao *blockDAO) PutBlock(ctx context.Context, blk *block.Block) error {
	timer := dao.timerFactory.NewTimer("put_block")
	if err := dao.blockStore.PutBlock(ctx, blk); err != nil {
		timer.End()
		return err
	}
	if dao.blobStore != nil {
		if err := dao.blobStore.PutBlock(blk); err != nil {
			timer.End()
			return err
		}
	}
	atomic.StoreUint64(&dao.tipHeight, blk.Height())
	timer.End()
	defer func() {
		header := blk.Header
		hash := blk.HashBlock()
		lruCachePut(dao.headerCache, blk.Height(), &header)
		lruCachePut(dao.headerCache, header.HashHeader(), &header)
		lruCachePut(dao.blockCache, hash, blk)
		lruCachePut(dao.blockCache, blk.Height(), blk)
	}()

	// index the block if there's indexer
	timer = dao.timerFactory.NewTimer("index_block")
	defer timer.End()
	for _, indexer := range dao.indexers {
		if err := indexer.PutBlock(ctx, blk); err != nil {
			return err
		}
	}
	return nil
}

func (dao *blockDAO) GetBlob(h hash.Hash256) (*types.BlobTxSidecar, string, error) {
	if dao.blobStore == nil {
		return nil, "", errors.Wrap(db.ErrNotExist, "blob store is not available")
	}
	return dao.blobStore.GetBlob(h)
}

func (dao *blockDAO) GetBlobsByHeight(height uint64) ([]*types.BlobTxSidecar, []string, error) {
	if dao.blobStore == nil {
		return nil, nil, errors.Wrap(db.ErrNotExist, "blob store is not available")
	}
	tip := atomic.LoadUint64(&dao.tipHeight)
	if height > tip {
		return nil, nil, errors.Wrapf(db.ErrNotExist, "requested height %d higher than current tip %d", height, tip)
	}
	return dao.blobStore.GetBlobsByHeight(height)
}

// PutQConEpochSnapshot persists an authenticated epoch-boundary committee snapshot.
func (dao *blockDAO) PutQConEpochSnapshot(epoch uint64, data []byte) error {
	if store, ok := dao.blockStore.(interface {
		PutQConEpochSnapshot(uint64, []byte) error
	}); ok {
		return store.PutQConEpochSnapshot(epoch, data)
	}
	return nil
}

// QConEpochSnapshot loads a persisted epoch-boundary committee snapshot.
func (dao *blockDAO) QConEpochSnapshot(epoch uint64) ([]byte, error) {
	if store, ok := dao.blockStore.(interface {
		QConEpochSnapshot(uint64) ([]byte, error)
	}); ok {
		return store.QConEpochSnapshot(epoch)
	}
	return nil, db.ErrNotExist
}

// PutQConConsensusCursor persists a finalized IIP-66 consensus cursor.
func (dao *blockDAO) PutQConConsensusCursor(candID [20]byte, data []byte) error {
	if store, ok := dao.blockStore.(interface {
		PutQConConsensusCursor([20]byte, []byte) error
	}); ok {
		return store.PutQConConsensusCursor(candID, data)
	}
	return errors.New("IIP-66 consensus cursor persistence not supported")
}

// QConConsensusCursor loads a persisted finalized IIP-66 consensus cursor.
func (dao *blockDAO) QConConsensusCursor(candID [20]byte) ([]byte, error) {
	if store, ok := dao.blockStore.(interface {
		QConConsensusCursor([20]byte) ([]byte, error)
	}); ok {
		return store.QConConsensusCursor(candID)
	}
	return nil, db.ErrNotExist
}

// PutQConCanonicalState persists the atomic agreed canonical header IIP-66 cursor state.
func (dao *blockDAO) PutQConCanonicalState(data []byte) error {
	if store, ok := dao.blockStore.(interface {
		PutQConCanonicalState([]byte) error
	}); ok {
		return store.PutQConCanonicalState(data)
	}
	return errors.New("IIP-66 canonical state persistence not supported")
}

// QConCanonicalState loads the atomic agreed canonical header IIP-66 cursor state.
func (dao *blockDAO) QConCanonicalState() ([]byte, error) {
	if store, ok := dao.blockStore.(interface {
		QConCanonicalState() ([]byte, error)
	}); ok {
		return store.QConCanonicalState()
	}
	return nil, db.ErrNotExist
}

// PutQConCursorHeight persists the highest block height reflected in persisted QCon cursors.
func (dao *blockDAO) PutQConCursorHeight(canonical bool, height uint64) error {
	if store, ok := dao.blockStore.(interface {
		PutQConCursorHeight(bool, uint64) error
	}); ok {
		return store.PutQConCursorHeight(canonical, height)
	}
	return errors.New("IIP-66 cursor height persistence not supported")
}

// QConCursorHeight loads the highest block height reflected in persisted QCon cursors.
func (dao *blockDAO) QConCursorHeight(canonical bool) (uint64, error) {
	if store, ok := dao.blockStore.(interface {
		QConCursorHeight(bool) (uint64, error)
	}); ok {
		return store.QConCursorHeight(canonical)
	}
	return 0, db.ErrNotExist
}

func lruCacheGet(c cache.LRUCache, key interface{}) (interface{}, bool) {
	if c != nil {
		return c.Get(key)
	}
	return nil, false
}

func lruCachePut(c cache.LRUCache, k, v interface{}) {
	if c != nil {
		c.Add(k, v)
	}
}

func transactionLogsConvert(logs *iotextypes.TransactionLog) ([]*action.TransactionLog, error) {
	tlogs := make([]*action.TransactionLog, 0, len(logs.Transactions))
	for _, log := range logs.Transactions {
		amount, ok := big.NewInt(0).SetString(log.Amount, 10)
		if !ok {
			return nil, errors.Errorf("failed to convert amount %s to big.Int", log.Amount)
		}
		tlogs = append(tlogs, &action.TransactionLog{
			Sender:    log.Sender,
			Recipient: log.Recipient,
			Amount:    amount,
			Type:      log.Type,
		})
	}
	return tlogs, nil
}
