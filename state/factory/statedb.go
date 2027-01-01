// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/go-pkgs/cache"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/prometheustimer"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory/erigonstore"
)

type (
	// daoRetrofitter represents the DAO-related methods to accommodate archive-mode
	daoRetrofitter interface {
		lifecycle.StartStopper
		atHeight(uint64) db.KVStore
		getHeight() (uint64, error)
		putHeight(uint64) error
	}
	// stateDB implements StateFactory interface, tracks changes to account/contract and batch-commits to DB
	stateDB struct {
		mutex                    sync.RWMutex
		currentChainHeight       uint64
		cfg                      Config
		registry                 *protocol.Registry
		dao                      daoRetrofitter
		timerFactory             *prometheustimer.TimerFactory
		workingsets              cache.LRUCache // lru cache for workingsets
		protocolViews            protocol.Views
		skipBlockValidationOnPut bool
		ps                       *patchStore
		erigonDB                 *erigonstore.ErigonDB
		dependencies             []blockdao.BlockIndexer
		// noMintHoldBack is set once at construction, see
		// DisableMintGasDebitRiskCheckOption
		noMintHoldBack bool
		// lateFramePassSeed, when set, replaces the random seed of the late
		// FrameTx mint pass; tests use it to fix the order
		lateFramePassSeed func() [32]byte
		// blockInterval is the height-dependent consensus block interval, see
		// BlockIntervalStateDBOption
		blockInterval func(uint64) time.Duration
		// frameTxAdmissionMode configures node-local FrameTx filtering during
		// Mint (local block production only; never consensus validation).
		frameTxAdmissionMode evm.FrameTxAdmissionMode
	}
)

// StateDBOption sets stateDB construction parameter
type StateDBOption func(*stateDB, *Config) error

// DefaultPatchOption loads patchs
func DefaultPatchOption() StateDBOption {
	return func(sdb *stateDB, cfg *Config) (err error) {
		sdb.ps, err = newPatchStore(cfg.Chain.TrieDBPatchFile)
		return
	}
}

// RegistryStateDBOption sets the registry in state db
func RegistryStateDBOption(reg *protocol.Registry) StateDBOption {
	return func(sdb *stateDB, cfg *Config) error {
		sdb.registry = reg
		return nil
	}
}

// SkipBlockValidationStateDBOption skips block validation on PutBlock
func SkipBlockValidationStateDBOption() StateDBOption {
	return func(sdb *stateDB, cfg *Config) error {
		sdb.skipBlockValidationOnPut = true
		return nil
	}
}

// DisableMintGasDebitRiskCheckOption has Mint include the actions it
// otherwise holds back: SetCode txs and actions from senders with code. It is
// for tests of EIP-7702 that need such actions minted; nodes do not use it.
func DisableMintGasDebitRiskCheckOption() StateDBOption {
	return func(sdb *stateDB, cfg *Config) error {
		sdb.noMintHoldBack = true
		return nil
	}
}

// MintGasDebitRiskCheckEnabled reports whether Mint holds back SetCode txs and
// actions from senders with code, see DisableMintGasDebitRiskCheckOption. The
// action pool refuses the latter at admission only when it does.
func (sdb *stateDB) MintGasDebitRiskCheckEnabled() bool {
	return !sdb.noMintHoldBack
}

// BlockIntervalStateDBOption sets the height-dependent consensus block
// interval. Block building uses it to tell a block produced after a skipped
// slot, so FrameTx failures that only depend on the block time are not
// blamed on the sender or payer. It must be the same interval FrameTx
// admission uses.
func BlockIntervalStateDBOption(blockInterval func(uint64) time.Duration) StateDBOption {
	return func(sdb *stateDB, cfg *Config) error {
		sdb.blockInterval = blockInterval
		return nil
	}
}

// FrameTxAdmissionModeStateDBOption configures the node-local FrameTx policy
// enforced during local block production (Mint). It never affects consensus
// block validation (ValidateBlock / Process).
func FrameTxAdmissionModeStateDBOption(mode evm.FrameTxAdmissionMode) StateDBOption {
	return func(sdb *stateDB, cfg *Config) error {
		parsed, err := evm.ParseFrameTxAdmissionMode(string(mode))
		if err != nil {
			return err
		}
		sdb.frameTxAdmissionMode = parsed
		return nil
	}
}

// DisableWorkingSetCacheOption disable workingset cache
func DisableWorkingSetCacheOption() StateDBOption {
	return func(sdb *stateDB, cfg *Config) error {
		sdb.workingsets = noWorkingSetCache{cache.NewDummyLruCache()}
		return nil
	}
}

// noWorkingSetCache stands in for the working set cache when it is disabled.
// It keeps nothing, so a working set handed to it is evicted, and closed, at
// once instead of being dropped with its erigon read transaction still open.
type noWorkingSetCache struct {
	cache.LRUCache
}

func (noWorkingSetCache) Add(_ cache.Key, value interface{}) {
	value.(*workingSet).evict()
}

// NewStateDB creates a new state db
func NewStateDB(cfg Config, dao db.KVStore, opts ...StateDBOption) (Factory, error) {
	sdb := stateDB{
		cfg:                cfg,
		currentChainHeight: 0,
		registry:           protocol.NewRegistry(),
		protocolViews:      protocol.NewViews(),
		workingsets: cache.NewThreadSafeLruCacheWithOnEvicted(int(cfg.Chain.WorkingSetCacheSize), func(_ cache.Key, value interface{}) {
			value.(*workingSet).evict()
		}),
		dependencies: []blockdao.BlockIndexer{},
	}
	for _, opt := range opts {
		if err := opt(&sdb, &cfg); err != nil {
			log.S().Errorf("Failed to execute state factory creation option %p: %v", opt, err)
			return nil, err
		}
	}
	sdb.dao = newDaoRetrofitter(dao)
	timerFactory, err := prometheustimer.New(
		"iotex_statefactory_perf",
		"Performance of state factory module",
		[]string{"topic", "chainID"},
		[]string{"default", strconv.FormatUint(uint64(cfg.Chain.ID), 10)},
	)
	if err != nil {
		log.L().Error("Failed to generate prometheus timer factory.", zap.Error(err))
	}
	sdb.timerFactory = timerFactory
	if len(cfg.Chain.HistoryIndexPath) > 0 {
		sdb.erigonDB = erigonstore.NewErigonDB(cfg.Chain.HistoryIndexPath)
	}

	return &sdb, nil
}

func (sdb *stateDB) Start(ctx context.Context) error {
	log.L().Debug("Starting statedb...")
	for _, dependency := range sdb.dependencies {
		log.L().Debug("Starting dependency", zap.String("type", fmt.Sprintf("%T", dependency)))
		if err := dependency.Start(ctx); err != nil {
			return errors.Wrapf(err, "failed to start dependency %T", dependency)
		}
	}
	ctx = protocol.WithRegistry(ctx, sdb.registry)
	if err := sdb.dao.Start(ctx); err != nil {
		return err
	}
	erigonHeight := uint64(0)
	if sdb.erigonDB != nil {
		if err := sdb.erigonDB.Start(ctx); err != nil {
			return err
		}
		eh, err := sdb.erigonDB.Height()
		if err != nil {
			return errors.Wrap(err, "failed to get erigonDB height")
		}
		erigonHeight = eh
		log.L().Info("ErigonDB started", zap.Uint64("height", erigonHeight))
	}
	// check factory height
	h, err := sdb.dao.getHeight()
	switch errors.Cause(err) {
	case nil:
		sdb.currentChainHeight = h
		// start all protocols
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: h})
		ctx = protocol.WithFeatureCtx(ctx)
		if sdb.protocolViews, err = sdb.registry.StartAll(ctx, sdb); err != nil {
			return err
		}
	case db.ErrNotExist:
		sdb.currentChainHeight = 0
		ctx = protocol.WithBlockCtx(
			ctx,
			protocol.BlockCtx{
				BlockHeight:    0,
				BlockTimeStamp: time.Unix(sdb.cfg.Genesis.Timestamp, 0),
				GasLimit:       sdb.cfg.Genesis.BlockGasLimitByHeight(0),
			})
		ctx = protocol.WithFeatureCtx(ctx)
		// start all protocols
		if sdb.protocolViews, err = sdb.registry.StartAll(ctx, sdb); err != nil {
			return err
		}
		// init the state factory
		if err = sdb.createGenesisStates(ctx); err != nil {
			return errors.Wrap(err, "failed to create genesis states")
		}
	default:
		return err
	}
	if sdb.erigonDB != nil {
		// allow erigonDB to be 1 height ahead of state factory
		if erigonHeight != sdb.currentChainHeight && erigonHeight != sdb.currentChainHeight+1 {
			return errors.Errorf(
				"erigonDB height %d does not match state factory height %d",
				erigonHeight, sdb.currentChainHeight,
			)
		}
		if sdb.cfg.Chain.HistoryBlockRetention > 0 && erigonHeight > sdb.cfg.Chain.HistoryBlockRetention {
			if err := sdb.erigonDB.BatchPrune(ctx, erigonHeight-sdb.cfg.Chain.HistoryBlockRetention, erigonHeight, 1000); err != nil {
				return errors.Wrap(err, "failed to prune erigonDB")
			}
		}
	}
	log.L().Info("State factory started",
		zap.Uint64("height", sdb.currentChainHeight),
	)
	return nil
}

func (sdb *stateDB) Stop(ctx context.Context) error {
	sdb.mutex.Lock()
	defer sdb.mutex.Unlock()
	sdb.workingsets.Clear()
	if sdb.erigonDB != nil {
		sdb.erigonDB.Stop(ctx)
	}
	if err := sdb.dao.Stop(ctx); err != nil {
		return err
	}
	for _, dependency := range sdb.dependencies {
		if err := dependency.Stop(ctx); err != nil {
			return errors.Wrapf(err, "failed to stop dependency %T", dependency)
		}
	}
	return nil
}

// Height returns factory's height
func (sdb *stateDB) Height() (uint64, error) {
	sdb.mutex.RLock()
	defer sdb.mutex.RUnlock()
	return sdb.currentChainHeight, nil
}

// TryFrameTxStateHeight samples the local committed state for FrameTx
// application. A busy factory is retryable. This observation never waits for
// commit or holds the state lock across pool work.
func (sdb *stateDB) TryFrameTxStateHeight() (uint64, bool) {
	if !sdb.mutex.TryRLock() {
		return 0, false
	}
	height := sdb.currentChainHeight
	sdb.mutex.RUnlock()
	return height, true
}

func (sdb *stateDB) AddDependency(indexer blockdao.BlockIndexer) {
	sdb.mutex.Lock()
	defer sdb.mutex.Unlock()
	sdb.dependencies = append(sdb.dependencies, indexer)
}

// isHistoryPruned reports whether state at height is older than the retained
// history window below tip.
func isHistoryPruned(height, tip, retention uint64) bool {
	return tip > retention && height < tip-retention
}

func (sdb *stateDB) newReadOnlyWorkingSet(ctx context.Context, height uint64) (*workingSet, error) {
	ws, err := sdb.newWorkingSetWithKVStore(ctx, height, &readOnlyKV{sdb.dao.atHeight(height)}, nil)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create new read-only working set")
	}
	if sdb.erigonDB != nil {
		if sdb.cfg.Chain.HistoryBlockRetention > 0 {
			sdb.mutex.RLock()
			tip := sdb.currentChainHeight
			sdb.mutex.RUnlock()
			if isHistoryPruned(height, tip, sdb.cfg.Chain.HistoryBlockRetention) {
				return nil, errors.Wrapf(
					ErrNotSupported,
					"history is pruned, only supported for latest %d blocks, but requested height %d",
					sdb.cfg.Chain.HistoryBlockRetention, height,
				)
			}
		}
		e, err := sdb.erigonDB.NewErigonStoreDryrun(ctx, height+1)
		if err != nil {
			return nil, err
		}
		ws.store = newErigonWorkingSetStoreForSimulate(e)
	}
	ws.views = protocol.NewLazyViews(func() protocol.Views {
		views, err := sdb.registry.StartAll(ctx, ws)
		if err != nil {
			log.L().Panic("Failed to start all protocols for lazy views", zap.Error(err))
		}
		return views
	})
	return ws, nil
}

func (sdb *stateDB) newWorkingSet(ctx context.Context, height uint64) (*workingSet, error) {
	ws, err := sdb.newWorkingSetWithKVStore(ctx, height, sdb.dao.atHeight(height), sdb.views().Fork())
	if err != nil {
		return nil, errors.Wrap(err, "failed to create new working set")
	}
	if sdb.erigonDB == nil {
		return ws, nil
	}
	e, err := sdb.erigonDB.NewErigonStore(ctx, height)
	if err != nil {
		return nil, err
	}
	ws.store = newWorkingSetStoreWithSecondary(
		ws.store.(*stateDBWorkingSetStore),
		e,
	)
	return ws, nil
}

func (sdb *stateDB) newWorkingSetWithKVStore(ctx context.Context, height uint64, kvstore db.KVStore, views protocol.Views) (*workingSet, error) {
	store, err := sdb.createWorkingSetStore(ctx, height, kvstore)
	if err != nil {
		return nil, err
	}
	if err := store.Start(ctx); err != nil {
		return nil, err
	}
	ws := newWorkingSet(height, views, store, sdb)
	ws.frameTxAdmissionMode = sdb.frameTxAdmissionMode
	return ws, nil
}

func (sdb *stateDB) CreateWorkingSetStore(ctx context.Context, height uint64, kvstore db.KVStore) (workingSetStore, error) {
	if sdb.erigonDB != nil {
		return nil, errors.Wrap(ErrNotSupported, "ErigonDB does not support creating working set store")
	}
	return sdb.createWorkingSetStore(ctx, height, kvstore)
}

func (sdb *stateDB) createWorkingSetStore(ctx context.Context, height uint64, kvstore db.KVStore) (workingSetStore, error) {
	g := genesis.MustExtractGenesisContext(ctx)
	flusher, err := db.NewKVStoreFlusher(
		kvstore,
		batch.NewCachedBatch(),
		sdb.flusherOptions(!g.IsEaster(height), g.IsXingu(height))...,
	)
	if err != nil {
		return nil, err
	}
	for _, p := range sdb.ps.Get(height) {
		if p.Type == _Delete {
			flusher.KVStoreWithBuffer().MustDelete(p.Namespace, p.Key)
		} else {
			flusher.KVStoreWithBuffer().MustPut(p.Namespace, p.Key, p.Value)
		}
	}
	return newStateDBWorkingSetStore(flusher, g.IsNewfoundland(height)), nil
}

func (sdb *stateDB) Register(p protocol.Protocol) error {
	return p.Register(sdb.registry)
}

func (sdb *stateDB) Validate(ctx context.Context, blk *block.Block) error {
	ctx = protocol.WithRegistry(ctx, sdb.registry)
	blkHash := blk.HashBlock()
	ws, isExist, err := sdb.getFromWorkingSets(ctx, blkHash)
	if err != nil {
		return err
	}
	if isExist {
		// the cache is keyed by header hash, which does not bind the body on
		// its own; never vouch for a body the cached working set did not run
		matched, err := workingSetMatchesBlock(ws, blk)
		if err != nil {
			ws.unpin()
			return err
		}
		if !matched {
			ws.unpin()
			log.L().Warn("cached WorkingSet does not match block body, validating from scratch", log.Hex("hash", blkHash[:]))
			if ws, err = sdb.newWorkingSetAtTip(ctx); err != nil {
				return err
			}
			isExist = false
		}
	}
	if isExist {
		defer ws.unpin()
	} else if err = ws.ValidateBlock(ctx, blk); err != nil {
		ws.Close()
		return errors.Wrap(err, "failed to validate block with workingset in statedb")
	}
	receipts, err := ws.Receipts()
	if err != nil {
		if !isExist {
			ws.Close()
		}
		return err
	}
	if !isExist {
		if existed := sdb.addWorkingSetIfNotExist(blkHash, ws); existed != nil {
			ws.Close()
			log.L().Debug("WorkingSet already exists, skip adding it to cache", log.Hex("hash", blkHash[:]))
		}
	}
	blk.Receipts = receipts
	return nil
}

// Mint mints a block
func (sdb *stateDB) Mint(
	ctx context.Context,
	ap actpool.ActPool,
	pk crypto.PrivateKey,
) (*block.Block, error) {
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	expectedBlockHeight := bcCtx.Tip.Height + 1
	ctx = protocol.WithRegistry(ctx, sdb.registry)
	var (
		ws  *workingSet
		err error
	)
	sdb.mutex.RLock()
	currHeight := sdb.currentChainHeight
	sdb.mutex.RUnlock()
	switch {
	case currHeight+1 < expectedBlockHeight:
		parent, ok := sdb.workingsets.Get(bcCtx.Tip.Hash)
		if !ok || !parent.(*workingSet).pin() {
			return nil, errors.Wrapf(ErrNotSupported, "failed to create block at height %d, current height is %d", expectedBlockHeight, sdb.currentChainHeight)
		}
		ws, err = parent.(*workingSet).NewWorkingSet(ctx)
		parent.(*workingSet).unpin()
	case currHeight+1 > expectedBlockHeight:
		return nil, errors.Wrapf(ErrNotSupported, "cannot create block at height %d, current height is %d", expectedBlockHeight, sdb.currentChainHeight)
	default:
		ws, err = sdb.newWorkingSet(ctx, currHeight+1)
	}
	if err != nil {
		return nil, err
	}
	// a working set that is not handed on to the cache holds an open read
	// transaction on the erigon history store; close it on every other exit,
	// including a panic while drafting, which the block preparer recovers from
	handedToCache := false
	defer func() {
		if !handedToCache {
			ws.Close()
		}
	}()
	ws.noMintHoldBack = sdb.noMintHoldBack
	ws.lateFramePassSeed = sdb.lateFramePassSeed
	ws.blockInterval = sdb.blockInterval
	ws.frameTxAdmissionMode = sdb.frameTxAdmissionMode
	sign := func(elp action.Envelope) (*action.SealedEnvelope, error) {
		return action.Sign(elp, pk)
	}
	blkBuilder, err := ws.CreateBuilder(ctx, ap, sign, sdb.cfg.Chain.AllowedBlockGasResidue)
	if err != nil {
		return nil, err
	}

	blk, err := blkBuilder.SignAndBuild(pk)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create block builder at new block height %d", expectedBlockHeight)
	}
	blkHash := blk.HashBlock()
	// from here ws is either cached, and closed by the cache on eviction, or
	// closed below as a duplicate
	handedToCache = true
	if existed := sdb.addWorkingSetIfNotExist(blkHash, ws); existed != nil {
		ws.Close()
		log.L().Debug("WorkingSet already exists, skip adding it to cache", log.Hex("hash", blkHash[:]))
	}
	return &blk, nil
}

func (sdb *stateDB) WorkingSet(ctx context.Context) (protocol.StateManagerWithCloser, error) {
	sdb.mutex.RLock()
	height := sdb.currentChainHeight
	sdb.mutex.RUnlock()
	return sdb.newReadOnlyWorkingSet(ctx, height+1)
}

func (sdb *stateDB) WorkingSetAtTransaction(ctx context.Context, height uint64, acts ...*action.SealedEnvelope) (_ protocol.StateManagerWithCloser, err error) {
	if height == 0 {
		return nil, errors.Wrap(ErrNotSupported, "transaction state at height 0 is not available")
	}
	sm, err := sdb.WorkingSetAtHeight(ctx, height-1)
	if err != nil {
		return nil, err
	}
	ws := sm.(*workingSet)
	// handle panic to ensure workingset is closed, and an error is returned
	defer func() {
		if r := recover(); r != nil {
			ws.Close()
			err = errors.Errorf("panic occurred while processing actions: %v", r)
			log.L().Error("Recovered from panic in WorkingSetAtTransaction", zap.Error(err))
		}
	}()
	ws.height++
	if err := ws.Process(ctx, acts); err != nil {
		ws.Close()
		return nil, err
	}
	return ws, nil
}

func (sdb *stateDB) WorkingSetAtHeight(ctx context.Context, height uint64) (protocol.StateManagerWithCloser, error) {
	// A non-archive node (no erigonDB) keeps no historical state: daoRetrofitter
	// .atHeight ignores the height and always returns the latest KV store. A read
	// at a past height would therefore silently return latest-tip state instead of
	// the true historical value (e.g. eth_getBalance at an old block returning the
	// current balance). Reject it so callers get a clear error and know to use an
	// archive node, rather than a wrong-but-plausible answer. height >= tip (latest,
	// or the next-block working set) is served normally.
	// The "latest" sentinel (block number 0) is normalized to the tip by callers
	// (e.g. BalanceAt/PendingNonceAt map 0 -> TipHeight before calling), so any
	// height that reaches here is an explicit block height. On a non-archive node
	// every height strictly below the tip — including an explicit genesis (0) —
	// cannot be served from historical state and would otherwise fall through to
	// latest; reject it so callers get a clear error instead of a wrong value.
	if sdb.erigonDB == nil {
		sdb.mutex.RLock()
		tip := sdb.currentChainHeight
		sdb.mutex.RUnlock()
		if height < tip {
			return nil, errors.Wrapf(
				ErrNotSupported,
				"historical state at height %d is not available on a non-archive node (current tip %d); use an archive node",
				height, tip,
			)
		}
	}
	ws, err := sdb.newReadOnlyWorkingSet(ctx, height)
	if err != nil {
		return nil, err
	}
	return ws, nil
}

// PutBlock persists all changes in RunActions() into the DB
func (sdb *stateDB) PutBlock(ctx context.Context, blk *block.Block) error {
	sdb.mutex.Lock()
	timer := sdb.timerFactory.NewTimer("Commit")
	sdb.mutex.Unlock()
	defer timer.End()
	producer := blk.PublicKey().Address()
	if producer == nil {
		return errors.New("failed to get address")
	}
	ctx = protocol.WithRegistry(ctx, sdb.registry)
	ws, isExist, err := sdb.getFromWorkingSets(ctx, blk.HashBlock())
	if err != nil {
		return err
	}
	// forceValidation is set when the cached working set was built from a
	// different body than blk's; such a block is always fully validated, and
	// the cached working set is left alone for the block it belongs to
	forceValidation := false
	if isExist {
		if _, err := ws.Receipts(); err != nil {
			// the cached working set itself is unusable (e.g., not finalized);
			// evict it so subsequent PutBlock calls do not keep hitting it
			ws.unpin()
			sdb.workingsets.Remove(blk.HashBlock())
			return err
		}
		matched, err := workingSetMatchesBlock(ws, blk)
		if err != nil {
			// keep the cache entry: a body that cannot be hashed says
			// nothing about the block the cached working set belongs to
			ws.unpin()
			return err
		}
		if !matched {
			ws.unpin()
			blkHash := blk.HashBlock()
			log.L().Warn("cached WorkingSet does not match block body, validating from scratch", log.Hex("hash", blkHash[:]))
			if ws, err = sdb.newWorkingSetAtTip(ctx); err != nil {
				return err
			}
			isExist = false
			forceValidation = true
		}
	}
	if isExist {
		defer ws.unpin()
		defer sdb.workingsets.Remove(blk.HashBlock())
	} else {
		defer ws.Close()
	}
	if !isExist {
		if forceValidation || !sdb.skipBlockValidationOnPut {
			err = ws.ValidateBlock(ctx, blk)
		} else {
			err = ws.Process(ctx, blk.RunnableActions().Actions())
		}
		if err != nil {
			log.L().Error("Failed to update state.", zap.Error(err))
			return err
		}
	}
	sdb.mutex.Lock()
	receipts, err := ws.Receipts()
	if err != nil {
		sdb.mutex.Unlock()
		return err
	}
	blk.Receipts = receipts
	h, _ := ws.Height()
	if sdb.currentChainHeight+1 != h {
		sdb.mutex.Unlock()
		// another working set with correct version already committed, do nothing
		return fmt.Errorf(
			"current state height %d + 1 doesn't match working set height %d",
			sdb.currentChainHeight, h,
		)
	}
	if err := ws.Commit(ctx, sdb.cfg.Chain.HistoryBlockRetention); err != nil {
		sdb.mutex.Unlock()
		return err
	}
	sdb.protocolViews = ws.views
	sdb.currentChainHeight = h
	sdb.mutex.Unlock()
	for _, indexer := range sdb.dependencies {
		if err := indexer.PutBlock(ctx, blk); err != nil {
			return errors.Wrapf(err, "failed to update indexer %T", indexer)
		}
	}
	return nil
}

// State returns a confirmed state in the state factory
func (sdb *stateDB) State(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	cfg, err := processOptions(opts...)
	if err != nil {
		return 0, err
	}
	sdb.mutex.RLock()
	defer sdb.mutex.RUnlock()
	if cfg.Keys != nil {
		return 0, errors.Wrap(ErrNotSupported, "Read state with keys option has not been implemented yet")
	}
	return sdb.currentChainHeight, sdb.state(sdb.currentChainHeight, cfg.Namespace, cfg.Key, s)
}

// States returns a set of states in the state factory
func (sdb *stateDB) States(opts ...protocol.StateOption) (uint64, state.Iterator, error) {
	cfg, err := processOptions(opts...)
	if err != nil {
		return 0, nil, err
	}
	sdb.mutex.RLock()
	defer sdb.mutex.RUnlock()
	if cfg.Key != nil {
		return sdb.currentChainHeight, nil, errors.Wrap(ErrNotSupported, "Read states with key option has not been implemented yet")
	}
	if err := validateStatesConfig(cfg); err != nil {
		return 0, nil, err
	}
	keys, values, err := readStates(sdb.dao.atHeight(sdb.currentChainHeight), cfg.Namespace, cfg.Keys, rangeScanFromConfig(cfg))
	if err != nil {
		return 0, nil, err
	}
	iter, err := state.NewIterator(keys, values)
	if err != nil {
		return 0, nil, err
	}

	return sdb.currentChainHeight, iter, nil
}

// ReadView reads the view
func (sdb *stateDB) ReadView(name string) (protocol.View, error) {
	return sdb.views().Read(name)
}

func (sdb *stateDB) views() protocol.Views {
	sdb.mutex.RLock()
	defer sdb.mutex.RUnlock()
	return sdb.protocolViews
}

// StateReaderAt returns a state reader at a specific height
func (sdb *stateDB) StateReaderAt(blkHeight uint64, blkHash hash.Hash256) (protocol.StateReader, error) {
	sdb.mutex.RLock()
	curHeight := sdb.currentChainHeight
	sdb.mutex.RUnlock()
	if blkHeight == curHeight {
		return sdb, nil
	} else if blkHeight < curHeight {
		return nil, errors.Wrapf(ErrNotSupported, "cannot read state at height %d, current height is %d", blkHeight, curHeight)
	}
	if data, ok := sdb.workingsets.Get(blkHash); ok {
		if ws, ok := data.(*workingSet); ok {
			return ws, nil
		}
		return nil, errors.New("type assertion failed to be WorkingSet")
	}
	return nil, errors.Errorf("failed to get workingset at %x", blkHash)
}

//======================================
// private trie constructor functions
//======================================

func (sdb *stateDB) flusherOptions(preEaster, storeContractStaking bool) []db.KVStoreFlusherOption {
	opts := []db.KVStoreFlusherOption{
		db.SerializeOption(func(wi *batch.WriteInfo) []byte {
			if preEaster {
				return wi.SerializeWithoutWriteType()
			}
			return wi.Serialize()
		}),
	}
	var (
		serializeFilterNs         = []string{state.StakingViewNamespace}
		serializeFilterNsPrefixes = []string{}
		flushFilterNs             = []string{state.StakingViewNamespace}
		flushFilterNsPrefixes     = []string{}
	)
	if preEaster {
		serializeFilterNs = append(serializeFilterNs, evm.CodeKVNameSpace, staking.CandsMapNS)
	}
	if !storeContractStaking {
		serializeFilterNs = append(serializeFilterNs, state.StakingContractMetaNamespace)
		serializeFilterNsPrefixes = append(serializeFilterNsPrefixes,
			state.ContractStakingBucketNamespacePrefix,
			state.ContractStakingBucketTypeNamespacePrefix,
		)
		flushFilterNs = append(flushFilterNs, state.StakingContractMetaNamespace)
		flushFilterNsPrefixes = append(flushFilterNsPrefixes,
			state.ContractStakingBucketNamespacePrefix,
			state.ContractStakingBucketTypeNamespacePrefix,
		)
	}
	opts = append(opts,
		db.FlushTranslateOption(func(wi *batch.WriteInfo) *batch.WriteInfo {
			if slices.Contains(flushFilterNs, wi.Namespace()) ||
				slices.ContainsFunc(flushFilterNsPrefixes, func(prefix string) bool {
					return strings.HasPrefix(wi.Namespace(), prefix)
				}) {
				// skip flushing the write
				return nil
			}
			return wi
		}),
		db.SerializeFilterOption(func(wi *batch.WriteInfo) bool {
			return slices.Contains(serializeFilterNs, wi.Namespace()) ||
				slices.ContainsFunc(serializeFilterNsPrefixes, func(prefix string) bool {
					return strings.HasPrefix(wi.Namespace(), prefix)
				})
		}),
	)
	return opts
}

func (sdb *stateDB) state(h uint64, ns string, addr []byte, s interface{}) error {
	data, err := sdb.dao.atHeight(h).Get(ns, addr)
	if err != nil {
		if errors.Cause(err) == db.ErrNotExist {
			return errors.Wrapf(state.ErrStateNotExist, "state of %x doesn't exist", addr)
		}
		return errors.Wrapf(err, "error when getting the state of %x", addr)
	}
	if err := state.Deserialize(s, data); err != nil {
		return errors.Wrapf(err, "error when deserializing state data into %T", s)
	}
	return nil
}

func (sdb *stateDB) createGenesisStates(ctx context.Context) error {
	var (
		ws  *workingSet
		err error
	)
	ws, err = sdb.newWorkingSet(ctx, 0)
	if err != nil {
		return err
	}
	// the genesis working set is never cached; close it on every exit, as
	// PutBlock does, so its erigon read transaction is not left open
	defer ws.Close()
	if err := ws.CreateGenesisStates(ctx); err != nil {
		return err
	}

	if err := ws.Commit(ctx, 0); err != nil {
		return err
	}
	sdb.protocolViews = ws.views
	return nil
}

// getFromWorkingSets returns a pinned cached working set, or a new caller-owned working set.
// The caller must unpin a cached result or close a new result.
func (sdb *stateDB) getFromWorkingSets(ctx context.Context, key hash.Hash256) (*workingSet, bool, error) {
	if data, ok := sdb.workingsets.Get(key); ok {
		ws, ok := data.(*workingSet)
		if !ok {
			return nil, false, errors.New("type assertion failed to be WorkingSet")
		}
		if ws.pin() {
			return ws, true, nil
		}
	}
	tx, err := sdb.newWorkingSetAtTip(ctx)
	return tx, false, err
}

// newWorkingSetAtTip returns a new caller-owned working set for the next block.
func (sdb *stateDB) newWorkingSetAtTip(ctx context.Context) (*workingSet, error) {
	sdb.mutex.RLock()
	currHeight := sdb.currentChainHeight
	sdb.mutex.RUnlock()
	return sdb.newWorkingSet(ctx, currHeight+1)
}

// workingSetMatchesBlock reports whether a cached working set was produced by
// running exactly blk's actions, in order. The working set cache is keyed by
// the block's header hash; a cached result may be reused only for the body it
// was computed from.
func workingSetMatchesBlock(ws *workingSet, blk *block.Block) (bool, error) {
	receipts, err := ws.Receipts()
	if err != nil {
		return false, err
	}
	if len(receipts) != len(blk.Actions) {
		return false, nil
	}
	for i, act := range blk.Actions {
		h, err := act.Hash()
		if err != nil {
			return false, errors.Wrap(err, "failed to hash block action")
		}
		if receipts[i] == nil || receipts[i].ActionHash != h {
			return false, nil
		}
	}
	return true, nil
}

func (sdb *stateDB) addWorkingSetIfNotExist(key hash.Hash256, ws *workingSet) (existed *workingSet) {
	sdb.mutex.Lock()
	defer sdb.mutex.Unlock()
	if existed, ok := sdb.workingsets.Get(key); ok {
		return existed.(*workingSet)
	}
	sdb.workingsets.Add(key, ws)
	return nil
}
