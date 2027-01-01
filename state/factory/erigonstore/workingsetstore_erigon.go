package erigonstore

import (
	"context"
	"fmt"
	"io"
	"math/big"

	erigonchain "github.com/erigontech/erigon-lib/chain"
	libcommon "github.com/erigontech/erigon-lib/common"
	"github.com/erigontech/erigon-lib/common/datadir"
	"github.com/erigontech/erigon-lib/kv"
	"github.com/erigontech/erigon-lib/kv/mdbx"
	"github.com/erigontech/erigon-lib/kv/temporal/historyv2"
	erigonlog "github.com/erigontech/erigon-lib/log/v3"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/eth/ethconfig"
	"github.com/erigontech/erigon/eth/stagedsync"
	"github.com/erigontech/erigon/eth/stagedsync/stages"
	"github.com/erigontech/erigon/ethdb/prune"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/go-pkgs/hash"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
)

const (
	systemNS = "erigonsystem"
)

var (
	heightKey = []byte("height")
)

var (
	// ErrErigonStoreClosed is returned when the erigon working set store is closed
	ErrErigonStoreClosed = errors.New("erigon working set store is closed")
)

// ErigonDB implements the Erigon database
type ErigonDB struct {
	path string
	rw   kv.RwDB
}

// ErigonWorkingSetStore implements the Erigon working set store
type ErigonWorkingSetStore struct {
	db               *ErigonDB
	backend          *contractBackend
	tx               kv.Tx
	clean            *contractBackend
	statesReadBuffer bool
}

// NewErigonDB creates a new ErigonDB
func NewErigonDB(path string) *ErigonDB {
	return &ErigonDB{path: path}
}

// Start starts the ErigonDB
func (db *ErigonDB) Start(ctx context.Context) error {
	log.L().Info("starting history state index")
	lg := erigonlog.New()
	lg.SetHandler(erigonlog.StdoutHandler)
	rw, err := mdbx.NewMDBX(lg).Path(db.path).WithTableCfg(func(defaultBuckets kv.TableCfg) kv.TableCfg {
		defaultBuckets[systemNS] = kv.TableCfgItem{}
		return defaultBuckets
	}).Open(ctx)
	if err != nil {
		return errors.Wrap(err, "failed to open history state index")
	}
	db.rw = rw
	return nil
}

// Stop stops the ErigonDB
func (db *ErigonDB) Stop(ctx context.Context) {
	if db.rw != nil {
		db.rw.Close()
	}
}

// NewErigonStore creates a new ErigonWorkingSetStore
func (db *ErigonDB) NewErigonStore(ctx context.Context, height uint64) (store *ErigonWorkingSetStore, err error) {
	// Use context.Background() for MDBX BeginRo (matching Commit and newDryrun):
	// Minter.mint passes a short AcceptBlockTTL-bounded context whose cancel()
	// fires on return while the cached workingSet stays open until PutBlock, and
	// live minting starting past the deadline must still be able to build an
	// empty fallback block. store.Close() rolls back tx deterministically.
	tx, err := db.rw.BeginRo(context.Background())
	if err != nil {
		return nil, err
	}
	defer rollbackIfNotBuilt(tx, &store)
	r := erigonstate.NewPlainStateReader(tx)
	intraBlockState := erigonstate.New(r)
	g := genesis.MustExtractGenesisContext(ctx)
	return &ErigonWorkingSetStore{
		db:               db,
		tx:               tx,
		backend:          newContractBackend(ctx, intraBlockState, r),
		clean:            newContractBackend(ctx, erigonstate.New(r), r),
		statesReadBuffer: g.IsNewfoundland(height),
	}, nil
}

// NewErigonStoreDryrun creates a new ErigonWorkingSetStore for dryrun
func (db *ErigonDB) NewErigonStoreDryrun(ctx context.Context, height uint64) (store *ErigonWorkingSetStore, err error) {
	tx, err := db.rw.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	defer rollbackIfNotBuilt(tx, &store)
	tsw := erigonstate.NewPlainState(tx, height, nil)
	intraBlockState := erigonstate.New(tsw)
	g := genesis.MustExtractGenesisContext(ctx)
	return &ErigonWorkingSetStore{
		db:               db,
		tx:               tx,
		backend:          newContractBackend(ctx, intraBlockState, tsw),
		clean:            newContractBackend(ctx, erigonstate.New(tsw), tsw),
		statesReadBuffer: g.IsNewfoundland(height),
	}, nil
}

// BatchPrune prunes the ErigonWorkingSetStore in batches
func (db *ErigonDB) BatchPrune(ctx context.Context, from, to, batch uint64) error {
	if batch == 0 {
		return errors.New("prune batch must be greater than zero")
	}
	if from >= to {
		return errors.Errorf("invalid prune range: from %d >= to %d", from, to)
	}
	tx, err := db.rw.BeginRo(ctx)
	if err != nil {
		return errors.Wrap(err, "failed to begin erigon working set store transaction")
	}
	base, err := historyv2.AvailableFrom(tx)
	if err != nil {
		tx.Rollback()
		return errors.Wrap(err, "failed to get available from erigon working set store")
	}
	tx.Rollback()

	if base >= from {
		log.L().Debug("batch prune nothing", zap.Uint64("from", from), zap.Uint64("to", to), zap.Uint64("base", base))
		// nothing to prune
		return nil
	}

	for batchFrom := base; batchFrom < from; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		log.L().Info("batch prune", zap.Uint64("from", batchFrom), zap.Uint64("to", to))
		if err = db.Prune(ctx, nil, batchFrom, to); err != nil {
			return err
		}
		if batch >= from-batchFrom {
			break
		}
		batchFrom += batch
	}
	log.L().Info("batch prune", zap.Uint64("from", from), zap.Uint64("to", to))
	return db.Prune(ctx, nil, from, to)
}

// Prune prunes the ErigonWorkingSetStore from 'from' to 'to'
func (db *ErigonDB) Prune(ctx context.Context, tx kv.RwTx, from, to uint64) error {
	if from >= to {
		return errors.Errorf("invalid prune range: from %d >= to %d", from, to)
	}
	log.L().Debug("erigon working set store prune execution stage",
		zap.Uint64("from", from),
		zap.Uint64("to", to),
	)
	s := stagedsync.PruneState{ID: stages.Execution, ForwardProgress: to}
	num := to - from
	cfg := stagedsync.StageExecuteBlocksCfg(db.rw,
		prune.Mode{
			History:    prune.Distance(num),
			Receipts:   prune.Distance(num),
			CallTraces: prune.Distance(num),
		},
		0, nil, nil, nil, nil, nil, false, false, false, datadir.Dirs{}, nil, nil, nil, ethconfig.Sync{}, nil, nil)
	err := stagedsync.PruneExecutionStage(&s, tx, cfg, ctx, false)
	if err != nil {
		return errors.Wrapf(err, "failed to prune execution stage from %d to %d", from, to)
	}
	log.L().Debug("erigon working set store prune execution stage done",
		zap.Uint64("from", from),
		zap.Uint64("to", to),
		zap.Uint64("progress", s.PruneProgress),
	)
	if to%5000 == 0 {
		log.L().Info("prune execution stage", zap.Uint64("from", from), zap.Uint64("to", to), zap.Uint64("progress", s.PruneProgress))
	}
	return nil
}

// Start starts the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) Start(ctx context.Context) error {
	return nil
}

// Stop stops the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) Stop(ctx context.Context) error {
	return nil
}

// FinalizeTx finalizes the transaction
func (store *ErigonWorkingSetStore) FinalizeTx(ctx context.Context) error {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	g := genesis.MustExtractGenesisContext(ctx)
	chainCfg, err := evm.NewChainConfig(ctx)
	if err != nil {
		return err
	}
	chainRules := chainCfg.Rules(new(big.Int).SetUint64(blkCtx.BlockHeight), g.IsSumatra(blkCtx.BlockHeight), uint64(blkCtx.BlockTimeStamp.Unix()))
	rules := evm.NewErigonRules(&chainRules)
	intra := store.backend.intraBlockState
	if err := intra.FinalizeTx(rules, erigonstate.NewNoopWriter()); err != nil {
		return err
	}
	// Erigon FinalizeTx clears the journal, but leaves accessList and transient
	// storage intact. Reset both here at the safe transaction boundary (journal
	// is empty) rather than inside a rollback scope.
	intra.Prepare(&erigonchain.Rules{IsBerlin: true}, libcommon.Address{}, libcommon.Address{}, nil, nil, nil, nil)
	return nil
}

// Finalize finalizes the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) Finalize(ctx context.Context) error {
	return nil
}

func (store *ErigonWorkingSetStore) prepareCommit(ctx context.Context, tx kv.RwTx, retention uint64) error {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	height := blkCtx.BlockHeight
	ts := blkCtx.BlockTimeStamp.Unix()
	g := genesis.MustExtractGenesisContext(ctx)
	chainCfg, err := evm.NewChainConfig(ctx)
	if err != nil {
		return err
	}

	chainRules := chainCfg.Rules(big.NewInt(int64(height)), g.IsSumatra(height), uint64(ts))
	rules := evm.NewErigonRules(&chainRules)
	tsw := erigonstate.NewPlainStateWriter(tx, tx, height)
	log.L().Debug("intraBlockState Commit block", zap.Uint64("height", height))
	err = store.backend.intraBlockState.CommitBlock(rules, tsw)
	if err != nil {
		return err
	}
	log.L().Debug("erigon store finalize", zap.Uint64("height", height), zap.String("tsw", fmt.Sprintf("%T", tsw)))
	// store.intraBlockState.Print(*rules)

	log.L().Debug("erigon store write changesets", zap.Uint64("height", height))
	err = tsw.WriteChangeSets()
	if err != nil {
		return err
	}
	err = tsw.WriteHistory()
	if err != nil {
		return err
	}
	log.L().Debug("erigon store commit tx", zap.Uint64("height", height))
	err = tx.Put(systemNS, heightKey, uint256.NewInt(height).Bytes())
	if err != nil {
		return err
	}
	// Prune store if retention is set
	if retention == 0 || retention >= blkCtx.BlockHeight {
		return nil
	}
	from, to := blkCtx.BlockHeight-retention, blkCtx.BlockHeight
	return store.db.Prune(ctx, tx, from, to)
}

// Commit commits the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) Commit(ctx context.Context, retention uint64) error {
	defer store.close()
	// BeginRw accounting for the context Done signal
	// statedb has been committed, so we should not use the context
	tx, err := store.db.rw.BeginRw(context.Background())
	if err != nil {
		return errors.Wrap(err, "failed to begin erigon working set store transaction")
	}
	defer tx.Rollback()

	if err = store.prepareCommit(ctx, tx, retention); err != nil {
		return errors.Wrap(err, "failed to prepare erigon working set store commit")
	}
	if err = tx.Commit(); err != nil {
		return errors.Wrap(err, "failed to commit erigon working set store transaction")
	}
	return nil
}

// Close closes the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) Close() {
	store.close()
}

func (store *ErigonWorkingSetStore) close() {
	if store.tx != nil {
		store.tx.Rollback()
		store.tx = nil
	}
}

// rollbackIfNotBuilt rolls back a read transaction opened for a new store when
// the store was not built, i.e. its constructor returned an error or panicked
// (e.g. on a context without a block context). An open read transaction pins
// an MDBX snapshot and takes a reader slot until it is rolled back, and nothing
// rolls it back at garbage collection.
func rollbackIfNotBuilt(tx kv.Tx, store **ErigonWorkingSetStore) {
	if *store == nil {
		tx.Rollback()
	}
}

func (store *ErigonWorkingSetStore) closed() bool {
	return store.tx == nil
}

// Snapshot creates a snapshot of the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) Snapshot() int {
	// Erigon appends only a revision ID and journal offset; state is not copied.
	return store.backend.intraBlockState.Snapshot()
}

// RevertSnapshot reverts the ErigonWorkingSetStore to a snapshot
func (store *ErigonWorkingSetStore) RevertSnapshot(sn int) error {
	store.backend.intraBlockState.RevertToSnapshot(sn)
	return nil
}

// ResetSnapshots resets the snapshots of the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) ResetSnapshots() {}

// PutObject puts an object into the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) PutObject(ns string, key []byte, obj any) (err error) {
	if store.closed() {
		return errors.Wrapf(ErrErigonStoreClosed, "cannot put object into closed erigon working set store")
	}
	storage, err := store.NewObjectStorage(ns, obj)
	if err != nil {
		return err
	}
	if storage == nil {
		// TODO: return error after all types are supported
		return nil
	}
	log.L().Debug("put object", zap.String("namespace", ns), log.Hex("key", key), zap.String("type", fmt.Sprintf("%T", obj)), zap.Any("content", obj))
	return storage.Store(key, obj)
}

// GetObject gets an object from the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) GetObject(ns string, key []byte, obj any) error {
	st := store
	if st.closed() {
		sr, err := st.newDryrun()
		if err != nil {
			return err
		}
		st = sr
		defer st.Close()
	}
	storage, err := st.NewObjectStorage(ns, obj)
	if err != nil {
		return err
	}
	if storage == nil {
		// TODO: return error after all types are supported
		return nil
	}
	defer func() {
		log.L().Debug("get object", zap.String("namespace", ns), log.Hex("key", key), zap.String("type", fmt.Sprintf("%T", obj)))
	}()
	// return storage.LoadFromContract(ns, key, store.newContractBackend(store.ctx, store.intraBlockState, store.sr))
	return storage.Load(key, obj)
}

// DeleteObject deletes an object from the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) DeleteObject(ns string, key []byte, obj any) error {
	if store.closed() {
		return errors.Wrapf(ErrErigonStoreClosed, "cannot delete object from closed erigon working set store")
	}
	storage, err := store.NewObjectStorage(ns, obj)
	if err != nil {
		return err
	}
	if storage == nil {
		// TODO: return error after all types are supported
		return nil
	}
	log.L().Debug("delete object", zap.String("namespace", ns), log.Hex("key", key), zap.String("type", fmt.Sprintf("%T", obj)))
	return storage.Delete(key)
}

// States gets multiple objects from the ErigonWorkingSetStore
//
// Ordered range scans are not supported here: erigon's object storage is addressed
// by contract slot, not by a lexicographically ordered iotex key space, so there is
// no way to honour [min, max) ordering. Callers get an explicit error instead of a
// differently-ordered answer.
func (store *ErigonWorkingSetStore) States(ns string, obj any, keys [][]byte, scan *db.RangeScan) (state.Iterator, error) {
	if scan != nil {
		return nil, errors.Wrap(db.ErrNotSupported, "erigon store does not support ordered range scan")
	}
	if keys != nil && len(keys) == 0 {
		return NewGenericValueObjectIterator(nil, nil, nil)
	}
	st := store
	if store.closed() {
		sr, err := store.newDryrun()
		if err != nil {
			return nil, err
		}
		st = sr
		defer st.Close()
	}
	var storage ObjectStorage
	var err error
	if st.statesReadBuffer {
		storage, err = st.NewObjectStorage(ns, obj)
	} else {
		storage, err = st.NewObjectStorageClean(ns, obj)
	}
	if err != nil {
		return nil, err
	}
	if storage == nil {
		return nil, errors.Errorf("unsupported object type %T in ns %s", obj, ns)
	}
	if keys == nil {
		return storage.List()
	}
	return storage.Batch(keys)
}

// Digest returns the digest of the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) Digest() hash.Hash256 {
	return hash.ZeroHash256
}

// DumpWriteQueue is not supported: this store does not keep a serialized write
// queue (Digest above is a fixed zero hash).
func (store *ErigonWorkingSetStore) DumpWriteQueue(io.Writer) error {
	return errors.New("write queue dump is not supported by the erigon working set store")
}

// CreateGenesisStates creates the genesis states in the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) CreateGenesisStates(_ context.Context) error {
	deployer := store.backend
	for idx, contract := range systemContracts {
		exists := deployer.Exists(contract.Address)
		if !exists {
			log.S().Infof("Deploying system contract [%d] %s", idx, contract.Address.String())
			msg := &ethereum.CallMsg{
				From:  common.BytesToAddress(systemContractCreatorAddr[:]),
				Data:  contract.Code,
				Value: big.NewInt(0),
				Gas:   10000000,
			}
			if addr, err := deployer.Deploy(msg); err != nil {
				return fmt.Errorf("failed to deploy system contract %s: %w", contract.Address.String(), err)
			} else if addr.String() != contract.Address.String() {
				return fmt.Errorf("deployed contract address %s does not match expected address %s", addr.String(), contract.Address.String())
			}
			log.S().Infof("System contract [%d] %s deployed successfully", idx, contract.Address.String())
		} else {
			log.S().Infof("System contract [%d] %s already exists", idx, contract.Address.String())
		}
	}
	return nil
}

// Height returns the current height of the ErigonDB
func (db *ErigonDB) Height() (uint64, error) {
	var height uint64
	err := db.rw.View(context.Background(), func(tx kv.Tx) error {
		heightBytes, err := tx.GetOne(systemNS, heightKey)
		if err != nil {
			return errors.Wrap(err, "failed to get height from erigon working set store")
		}
		if len(heightBytes) == 0 {
			return nil // height not set yet
		}
		height256 := new(uint256.Int)
		height256.SetBytes(heightBytes)
		height = height256.Uint64()
		return nil
	})
	if err != nil {
		return 0, errors.Wrap(err, "failed to get height from erigon working set store")
	}
	return height, nil
}

func newContractBackend(ctx context.Context, intraBlockState *erigonstate.IntraBlockState, sr erigonstate.StateReader) *contractBackend {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	g, ok := genesis.ExtractGenesisContext(ctx)
	if !ok {
		log.S().Panic("failed to extract genesis context from block context")
	}
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	return NewContractBackend(intraBlockState, sr, blkCtx.BlockHeight, blkCtx.BlockTimeStamp, blkCtx.Producer, &g, bcCtx.EvmNetworkID, protocol.MustGetFeatureCtx(ctx).UseZeroNonceForFreshAccount)
}

// KVStore returns nil as ErigonWorkingSetStore does not implement KVStore
func (store *ErigonWorkingSetStore) KVStore() db.KVStore {
	return nil
}

// IntraBlockState returns the intraBlockState of the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) IntraBlockState() *erigonstate.IntraBlockState {
	return store.backend.intraBlockState
}

// StateReader returns the state reader of the ErigonWorkingSetStore
func (store *ErigonWorkingSetStore) StateReader() erigonstate.StateReader {
	return store.backend.org
}

func (store *ErigonWorkingSetStore) NewObjectStorage(ns string, obj any) (ObjectStorage, error) {
	cs, err := storageRegistry.ObjectStorage(ns, obj, store.backend)
	switch errors.Cause(err) {
	case nil:
		return cs, nil
	case ErrObjectStorageNotRegistered:
		// TODO: fail unknown namespace
		return nil, nil
	default:
		return nil, err
	}
}

func (store *ErigonWorkingSetStore) NewObjectStorageClean(ns string, obj any) (ObjectStorage, error) {
	cs, err := storageRegistry.ObjectStorage(ns, obj, store.clean)
	switch errors.Cause(err) {
	case nil:
		return cs, nil
	case ErrObjectStorageNotRegistered:
		// TODO: fail unknown namespace
		return nil, nil
	default:
		return nil, err
	}
}

func (store *ErigonWorkingSetStore) ErigonStore() (any, error) {
	return store, nil
}

func (store *ErigonWorkingSetStore) newDryrun() (dryrun *ErigonWorkingSetStore, err error) {
	tx, err := store.db.rw.BeginRo(context.Background())
	if err != nil {
		return nil, errors.Wrapf(err, "failed to begin erigon working set store dryrun transaction")
	}
	defer rollbackIfNotBuilt(tx, &dryrun)
	height := store.backend.height + 1
	tsw := erigonstate.NewPlainState(tx, height, nil)
	intraBlockState := erigonstate.New(tsw)
	backend := store.backend
	return &ErigonWorkingSetStore{
		db:               store.db,
		tx:               tx,
		backend:          NewContractBackend(intraBlockState, tsw, backend.height, backend.timestamp, backend.producer, backend.g, backend.evmNetworkID, backend.useZeroNonceForFreshAccount),
		clean:            NewContractBackend(erigonstate.New(tsw), tsw, backend.height, backend.timestamp, backend.producer, backend.g, backend.evmNetworkID, backend.useZeroNonceForFreshAccount),
		statesReadBuffer: backend.g.IsNewfoundland(height),
	}, nil
}
