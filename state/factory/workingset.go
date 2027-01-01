// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"math/big"
	mathrand "math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/actpool/actioniterator"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory/erigonstore"
)

var (
	_stateDBMtc = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_state_db",
			Help: "IoTeX State DB",
		},
		[]string{"type"},
	)
	_mintAbility = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "iotex_mint_ability",
			Help: "IoTeX Mint Ability",
		},
		[]string{"type"},
	)
	_mintSkipMtc = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_mint_skipped_actions_total",
			Help: "Number of actions left out of a draft block while minting, by reason and action type",
		},
		[]string{"reason", "action"},
	)

	errInvalidSystemActionLayout = errors.New("system action layout is invalid")
	errDeployerNotWhitelisted    = errors.New("deployer not whitelisted")
	// errMintDeadline tells the mint loop to stop picking actions and seal
	// the draft, because the deadline passed while an action was running
	errMintDeadline = errors.New("mint deadline passed while running an action")
	// errMintActionPanic marks an action that panicked while running during mint
	errMintActionPanic = errors.New("recovered from panic while running action")
	errBundleHeldBack  = errors.New("bundle has an action the mint holds back")
)

// _mintDropLogLimit caps the actions a draft logs in detail when it drops
// them for failing to run, so that a pool full of failing actions cannot
// flood the log; the rest are counted and summed up once the draft is done.
const (
	_mintDropLogLimit = 16

	// _maxBlockFirstPassFailedPrefixGas bounds actual failed-prefix EVM gas
	// (including parent-state replay gas) consumed during Pass 1 of block
	// building. Once exhausted, pending FrameTxs from senders without a failure
	// in this block can wait for the late pass, after ordinary transactions.
	_maxBlockFirstPassFailedPrefixGas = uint64(4_000_000)

	// _maxBlockDeferredFailedPrefixGas bounds the declared prefix gas of
	// failures in the producer's late pass, including a possible replay.
	_maxBlockDeferredFailedPrefixGas = uint64(4_000_000)

	// _maxDemotedFailedFramePrefixGasPerBlock caps Pass-2 (cooling-down)
	// FrameTx retries by actual EVM prefix gas consumed in this block.
	_maxDemotedFailedFramePrefixGasPerBlock = uint64(2_000_000)
)

func init() {
	prometheus.MustRegister(_stateDBMtc)
	prometheus.MustRegister(_mintAbility)
	prometheus.MustRegister(_mintSkipMtc)
}

// deductBlockGas takes the gas reported by a receipt out of the gas a block has
// left. The counter is unsigned, so before the fix height the subtraction wraps
// around when a receipt reports more gas than remains; from that height on it
// saturates at zero, which keeps the remaining budget monotonic and makes the
// next action in the block run out of gas instead of being waved through.
func deductBlockGas(fCtx protocol.FeatureCtx, remaining, consumed uint64) uint64 {
	if fCtx.CheckedBlockGasDeduction && remaining < consumed {
		log.L().Warn("receipt reports more gas than the block has left",
			zap.Uint64("remaining", remaining), zap.Uint64("consumed", consumed))
		return 0
	}
	return remaining - consumed
}

type (
	// WorkingSetStoreFactory is the factory to create working set store
	WorkingSetStoreFactory interface {
		CreateWorkingSetStore(context.Context, uint64, db.KVStore) (workingSetStore, error)
	}
	workingSet struct {
		lifecycle struct {
			sync.Mutex
			pins    uint64
			evicted bool
			closed  bool
		}
		workingSetStoreFactory WorkingSetStoreFactory
		height                 uint64
		views                  protocol.Views
		viewsSnapshots         map[int]int
		store                  workingSetStore
		finalized              bool
		txValidator            *protocol.GenericValidator
		receipts               []*action.Receipt
		mintFrameReadErr       *error          // per-action backend fault observer during FrameTx mint
		mintDrops              int             // actions dropped from the draft for failing to run
		mintOwnerOrOpChanged   bool            // a candidate's owner or operator changed in this block (mint only)
		mintDeferred           map[string]bool // senders held back to the next block (mint only)
		mintHoldBackSkips      int             // actions left out of the draft by mintHoldBackReason (mint only)
		// mint only: do not leave out the actions mintHoldBackReason finds,
		// set from DisableMintGasDebitRiskCheckOption
		noMintHoldBack bool
		// mint only: seeds the order of senders in the late FrameTx pass. It
		// is local to the producer and never reaches block validation.
		lateFramePassSeed func() [32]byte
		// mint only: the consensus block interval by height, injected so it
		// is the one FrameTx admission uses
		blockInterval func(uint64) time.Duration
		// mint only: node-local FrameTx admission policy mode applied during
		// local block production (never consensus ValidateBlock / Process).
		frameTxAdmissionMode evm.FrameTxAdmissionMode
	}
)

func newWorkingSet(height uint64, views protocol.Views, store workingSetStore, storeFactory WorkingSetStoreFactory) *workingSet {
	ws := &workingSet{
		height:                 height,
		views:                  views,
		viewsSnapshots:         make(map[int]int),
		mintDeferred:           make(map[string]bool),
		store:                  store,
		workingSetStoreFactory: storeFactory,
	}
	ws.txValidator = protocol.NewGenericValidator(ws, accountutil.AccountState)
	return ws
}

// dumpWriteQueue writes the ordered state-write queue for the given height to
// $IOTEX_DIGEST_DUMP_DIR, so the same block can be replayed under two binaries
// and the dumps diffed; the first differing line is the point of divergence.
// No-op unless the env var is set, so this costs nothing on a normal node.
func (ws *workingSet) dumpWriteQueue(height uint64) {
	dir := os.Getenv("IOTEX_DIGEST_DUMP_DIR")
	if dir == "" {
		return
	}
	path := filepath.Join(dir, fmt.Sprintf("digest-%d.txt", height))
	f, err := os.Create(path)
	if err != nil {
		log.L().Error("failed to create digest dump file", zap.String("path", path), zap.Error(err))
		return
	}
	defer f.Close()
	if err := ws.store.DumpWriteQueue(f); err != nil {
		log.L().Error("failed to dump write queue", zap.Uint64("height", height), zap.Error(err))
		return
	}
	log.L().Info("dumped state write queue for digest mismatch",
		zap.Uint64("height", height), zap.String("path", path))
}

func (ws *workingSet) digest() (hash.Hash256, error) {
	if !ws.finalized {
		return hash.ZeroHash256, errors.New("workingset has not been finalized yet")
	}
	return ws.store.Digest(), nil
}

func (ws *workingSet) Receipts() ([]*action.Receipt, error) {
	if !ws.finalized {
		return nil, errors.New("workingset has not been finalized yet")
	}
	return ws.receipts, nil
}

// Height returns the Height of the block being worked on
func (ws *workingSet) Height() (uint64, error) {
	return ws.height, nil
}

func (ws *workingSet) validate(ctx context.Context) error {
	if ws.finalized {
		return errors.Errorf("cannot run action on a finalized working set")
	}
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if blkCtx.BlockHeight != ws.height {
		return errors.Errorf(
			"invalid block height %d, %d expected",
			blkCtx.BlockHeight,
			ws.height,
		)
	}
	return nil
}

func withActionCtx(ctx context.Context, selp *action.SealedEnvelope) (context.Context, error) {
	var actionCtx protocol.ActionCtx
	var err error
	caller := selp.SenderAddress()
	if caller == nil {
		return nil, errors.New("failed to get address")
	}
	actionCtx.Caller = caller
	actionCtx.ActionHash, err = selp.Hash()
	if err != nil {
		return nil, err
	}
	actionCtx.GasPrice = selp.GasPrice()
	intrinsicGas, err := selp.IntrinsicGas()
	if err != nil {
		return nil, err
	}
	actionCtx.IntrinsicGas = intrinsicGas
	actionCtx.Nonce = selp.Nonce()

	return protocol.WithActionCtx(ctx, actionCtx), nil
}

func (ws *workingSet) runAction(
	ctx context.Context,
	selp *action.SealedEnvelope,
	revertAllSnapshots bool,
) (*action.Receipt, error) {
	return ws.runActionWithReceiptCheck(ctx, selp, revertAllSnapshots, nil)
}

func (ws *workingSet) runActionWithReceiptCheck(
	ctx context.Context,
	selp *action.SealedEnvelope,
	revertAllSnapshots bool,
	checkReceipt func(*action.Receipt) error,
) (*action.Receipt, error) {
	fCtxPre := protocol.MustGetFeatureCtx(ctx)
	if fCtxPre.DisableBlobAndKZG && selp.HasBlob() {
		return nil, errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled")
	}
	if selp.TxType() == action.FrameTxType && !fCtxPre.EnableHegotaPQ {
		return nil, errors.Wrap(action.ErrInvalidAct, "frame transaction is not enabled")
	}
	actCtx := protocol.MustGetActionCtx(ctx)
	if protocol.MustGetBlockCtx(ctx).GasLimit < actCtx.IntrinsicGas {
		return nil, action.ErrGasLimit
	}
	// Reject execution of chainID not equal the node's chainID
	if !action.IsSystemAction(selp) {
		if err := validateChainID(ctx, selp.ChainID()); err != nil {
			return nil, err
		}
		// EIP-7851: once an account carries non-7702 code (such as 0xef0101
		// permanent delegation or deployed contract code), reject all non-FrameTx
		// ECDSA transactions from that address.
		if fCtxPre.EnableHegotaPQ && selp.TxType() != action.FrameTxType {
			acc, err := accountutil.AccountState(ctx, ws, actCtx.Caller)
			if err != nil {
				return nil, errors.Wrapf(err, "failed to load caller account %s", actCtx.Caller.String())
			}
			if acc.IsContract() {
				var code protocol.SerializableBytes
				if _, err := ws.State(&code, protocol.NamespaceOption(state.CodeKVNameSpace), protocol.KeyOption(acc.CodeHash[:])); err != nil {
					if !errors.Is(err, state.ErrStateNotExist) {
						return nil, errors.Wrapf(err, "failed to read caller code for %s", actCtx.Caller.String())
					}
				} else if len(code) != 0 && !types.IsEIP7702Delegation(code) {
					return nil, errors.Wrapf(action.ErrInvalidSender, "account %s has non-7702 code; ECDSA transactions are retired", actCtx.Caller.String())
				}
			}
		}
	}
	// verify the tx is not container format (unfolded correctly), except EIP-8141
	// FrameTx which remains natively folded in Encoding_TX_CONTAINER.
	if selp.Encoding() == uint32(iotextypes.Encoding_TX_CONTAINER) &&
		!(fCtxPre.EnableHegotaPQ && selp.TxType() == action.FrameTxType) {
		return nil, errors.Wrap(action.ErrInvalidAct, "cannot run tx container without unfolding")
	}
	// for replay tx, check against deployer whitelist
	g := genesis.MustExtractGenesisContext(ctx)
	if !selp.Protected() && !g.IsDeployerWhitelisted(selp.SenderAddress()) {
		return nil, errors.Wrap(errDeployerNotWhitelisted, selp.SenderAddress().String())
	}
	// Handle action
	reg, ok := protocol.GetRegistry(ctx)
	if !ok {
		return nil, errors.New("protocol is empty")
	}
	selpHash, err := selp.Hash()
	if err != nil {
		return nil, errors.Wrapf(err, "Failed to get hash")
	}
	// Finalize the tx only once it has run through: erigon drops its revert
	// journal on FinalizeTx, so a failed action that mint is about to revert
	// must not be finalized first.
	succeeded := false
	defer func() {
		if succeeded {
			ws.finalizeTx(ctx)
		}
	}()
	if revertAllSnapshots {
		defer ws.store.ResetSnapshots()
	}
	if err := ws.freshAccountConversion(ctx, &actCtx); err != nil {
		return nil, err
	}
	fCtx := protocol.MustGetFeatureCtx(ctx)
	var receipt *action.Receipt
	// System actions (e.g. GrantReward) are implementation details and must not
	// appear in block-level traces (debug_traceBlock*). Skip TraceStart/TraceEnd
	// for them so CaptureTx is never called on their behalf.
	isSystemAct := action.IsSystemAction(selp)
	var traceErr error
	if !isSystemAct {
		traceErr = evm.TraceStart(ctx, ws, selp.Envelope)
		if traceErr != nil {
			log.L().Error("failed to start tracing EVM execution", zap.Error(traceErr))
		} else {
			ctx = evm.WithNativeActionTraceFrame(ctx, selp.Envelope)
		}
	}
	for _, actionHandler := range reg.All() {
		receipt, err = actionHandler.Handle(ctx, selp.Envelope, ws)
		if err = ws.frameMintReadError(err); err != nil {
			return nil, errors.Wrapf(
				err,
				"error when action %x mutates states",
				selpHash,
			)
		}
		if receipt != nil {
			break
		}
	}
	if receipt == nil {
		return nil, errors.New("receipt is empty")
	}
	if !isSystemAct && traceErr == nil {
		evm.TraceEnd(ctx, receipt)
	}
	if fCtx.EnableBlobTransaction && len(selp.BlobHashes()) > 0 {
		if err = ws.handleBlob(ctx, selp, receipt); err != nil {
			return nil, err
		}
	}
	for _, p := range reg.All() {
		if pp, ok := p.(protocol.PostActionHandler); ok {
			if err := pp.HandleReceipt(ctx, selp.Envelope, ws, receipt); err != nil {
				return nil, errors.Wrapf(err, "error when handle action %x receipt", selpHash)
			}
		}
	}
	if checkReceipt != nil {
		if err := checkReceipt(receipt); err != nil {
			return nil, err
		}
	}
	if err := ws.frameMintReadError(nil); err != nil {
		return nil, err
	}
	succeeded = true
	return receipt, nil
}

func (ws *workingSet) handleBlob(ctx context.Context, act *action.SealedEnvelope, receipt *action.Receipt) error {
	// Deposit blob fee
	receipt.BlobGasUsed = act.BlobGas()
	receipt.BlobGasPrice = protocol.CalcBlobFee(protocol.MustGetBlockchainCtx(ctx).Tip.ExcessBlobGas)
	blobFee := new(big.Int).Mul(receipt.BlobGasPrice, new(big.Int).SetUint64(receipt.BlobGasUsed))
	logs, err := rewarding.DepositGas(ctx, ws, new(big.Int), protocol.BlobGasFeeOption(blobFee))
	if err != nil {
		return err
	}
	receipt.AddTransactionLogs(logs...)
	return nil
}

func validateChainID(ctx context.Context, chainID uint32) error {
	blkChainCtx := protocol.MustGetBlockchainCtx(ctx)
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if featureCtx.AllowCorrectChainIDOnly && chainID != blkChainCtx.ChainID {
		return errors.Wrapf(action.ErrChainID, "expecting %d, got %d", blkChainCtx.ChainID, chainID)
	}
	if featureCtx.AllowCorrectDefaultChainID && (chainID != blkChainCtx.ChainID && chainID != 0) {
		return errors.Wrapf(action.ErrChainID, "expecting %d, got %d", blkChainCtx.ChainID, chainID)
	}
	return nil
}

func (ws *workingSet) checkContract(ctx context.Context, to *common.Address) (bool, bool, bool, error) {
	if to == nil {
		return true, false, false, nil
	}
	var (
		addr, _ = address.FromBytes(to.Bytes())
		ioAddr  = addr.String()
	)
	if ioAddr == address.StakingProtocolAddr {
		return false, true, false, nil
	}
	if ioAddr == address.RewardingProtocol {
		return false, false, true, nil
	}
	sender, err := accountutil.AccountState(ctx, ws, addr)
	if err != nil {
		return false, false, false, errors.Wrapf(err, "failed to get account of %s", to.Hex())
	}
	return sender.IsContract(), false, false, nil
}

func (ws *workingSet) finalize(ctx context.Context) error {
	if ws.finalized {
		return errors.New("Cannot finalize a working set twice")
	}
	if err := ws.store.Finalize(ctx); err != nil {
		return err
	}
	ws.finalized = true

	return nil
}

func (ws *workingSet) finalizeTx(ctx context.Context) {
	if err := ws.store.FinalizeTx(ctx); err != nil {
		log.L().Panic("failed to finalize tx", zap.Error(err))
	}
}

func (ws *workingSet) Snapshot() int {
	id := ws.store.Snapshot()
	vid := ws.views.Snapshot()
	ws.viewsSnapshots[id] = vid

	return id
}

func (ws *workingSet) Revert(snapshot int) error {
	vid, ok := ws.viewsSnapshots[snapshot]
	if !ok {
		return errors.Errorf("snapshot %d not found", snapshot)
	}
	if err := ws.views.Revert(vid); err != nil {
		return errors.Wrapf(err, "failed to revert views to snapshot %d", vid)
	}
	return ws.store.RevertSnapshot(snapshot)
}

// freshAccountConversion happens between UseZeroNonceForFreshAccount height
// and RefactorFreshAccountConversion height
func (ws *workingSet) freshAccountConversion(ctx context.Context, actCtx *protocol.ActionCtx) error {
	// check legacy fresh account conversion
	fCtx := protocol.MustGetFeatureCtx(ctx)
	if fCtx.UseZeroNonceForFreshAccount && !fCtx.RefactorFreshAccountConversion {
		sender, err := accountutil.AccountState(ctx, ws, actCtx.Caller)
		if err != nil {
			return errors.Wrapf(err, "failed to get the confirmed nonce of sender %s", actCtx.Caller.String())
		}
		if sender.ConvertFreshAccountToZeroNonceType(actCtx.Nonce) {
			if err = accountutil.StoreAccount(ws, actCtx.Caller, sender); err != nil {
				return errors.Wrapf(err, "failed to store converted sender %s", actCtx.Caller.String())
			}
		}
	}
	return nil
}

// Commit persists all changes in RunActions() into the DB
func (ws *workingSet) Commit(ctx context.Context, retention uint64) error {
	if err := protocolPreCommit(ctx, ws); err != nil {
		return err
	}
	if err := ws.store.Commit(ctx, retention); err != nil {
		return err
	}
	if err := protocolCommit(ctx, ws); err != nil {
		// TODO (zhi): wrap the error and eventually panic it in caller side
		return err
	}
	return nil
}

// State pulls a state from DB
func (ws *workingSet) State(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	_stateDBMtc.WithLabelValues("get").Inc()
	cfg, err := processOptions(opts...)
	if err != nil {
		return ws.height, err
	}
	if cfg.Keys != nil {
		return 0, errors.Wrap(ErrNotSupported, "Read state with keys option has not been implemented yet")
	}
	store, err := ws.matchStore(cfg)
	if err != nil {
		return 0, err
	}
	key, err := ws.matchStoreKey(store, cfg)
	if err != nil {
		return 0, err
	}
	err = store.GetObject(cfg.Namespace, key, s)
	if ws.mintFrameReadErr != nil && *ws.mintFrameReadErr == nil && err != nil && !errors.Is(err, state.ErrStateNotExist) {
		*ws.mintFrameReadErr = errors.Wrapf(action.ErrFrameTxStateChanged, "read mint FrameTx state in %q: %v", cfg.Namespace, err)
	}
	return ws.height, err
}

// frameMintReadError retains the source of a failed read even when a
// validator or the VM reports a different rejection after the read.
func (ws *workingSet) frameMintReadError(cause error) error {
	if ws.mintFrameReadErr == nil || *ws.mintFrameReadErr == nil {
		return cause
	}
	if cause == nil {
		return *ws.mintFrameReadErr
	}
	return fmt.Errorf("%w: %w", *ws.mintFrameReadErr, cause)
}

func (ws *workingSet) States(opts ...protocol.StateOption) (uint64, state.Iterator, error) {
	cfg, err := processOptions(opts...)
	if err != nil {
		return ws.height, nil, err
	}
	if cfg.Key != nil {
		return 0, nil, errors.Wrap(ErrNotSupported, "Read states with key option has not been implemented yet")
	}
	// Keys and Range/Limit describe two different queries, so combining them has no
	// well-defined answer -- reject rather than silently pick one
	if err := validateStatesConfig(cfg); err != nil {
		return 0, nil, err
	}
	store, err := ws.matchStore(cfg)
	if err != nil {
		return 0, nil, err
	}
	// rangeScanFromConfig returns nil unless Range/Limit was explicitly requested,
	// which keeps every existing caller on the untouched legacy path
	iter, err := store.States(cfg.Namespace, cfg.Object, cfg.Keys, rangeScanFromConfig(cfg))
	if err != nil {
		return 0, nil, err
	}

	return ws.height, iter, nil
}

// PutState puts a state into DB
func (ws *workingSet) PutState(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	_stateDBMtc.WithLabelValues("put").Inc()
	cfg, err := processOptions(opts...)
	if err != nil {
		return ws.height, err
	}
	store, err := ws.matchStore(cfg)
	if err != nil {
		return ws.height, err
	}
	for _, store := range ws.matchStoreWrites(store) {
		key, err := ws.matchStoreKey(store, cfg)
		if err != nil {
			return ws.height, err
		}
		if err := store.PutObject(cfg.Namespace, key, s); err != nil {
			return ws.height, err
		}
	}
	return ws.height, nil
}

// DelState deletes a state from DB
func (ws *workingSet) DelState(opts ...protocol.StateOption) (uint64, error) {
	_stateDBMtc.WithLabelValues("delete").Inc()
	cfg, err := processOptions(opts...)
	if err != nil {
		return ws.height, err
	}
	store, err := ws.matchStore(cfg)
	if err != nil {
		return ws.height, err
	}
	for _, store := range ws.matchStoreWrites(store) {
		key, err := ws.matchStoreKey(store, cfg)
		if err != nil {
			return ws.height, err
		}
		if err := store.DeleteObject(cfg.Namespace, key, cfg.Object); err != nil {
			return ws.height, err
		}
	}
	return ws.height, nil
}

// ReadView reads the view
func (ws *workingSet) ReadView(name string) (protocol.View, error) {
	return ws.views.Read(name)
}

// WriteView writeback the view to factory
func (ws *workingSet) WriteView(name string, v protocol.View) error {
	ws.views.Write(name, v)
	return nil
}

// CreateGenesisStates initialize the genesis states
func (ws *workingSet) CreateGenesisStates(ctx context.Context) error {
	if err := ws.store.CreateGenesisStates(ctx); err != nil {
		return err
	}
	if reg, ok := protocol.GetRegistry(ctx); ok {
		for _, p := range reg.All() {
			if gsc, ok := p.(protocol.GenesisStateCreator); ok {
				if err := gsc.CreateGenesisStates(ctx, ws); err != nil {
					return errors.Wrap(err, "failed to create genesis states for protocol")
				}
			}
		}
	}

	return ws.finalize(ctx)
}

func (ws *workingSet) validateNonce(ctx context.Context, blk *block.Block) error {
	accountNonceMap := make(map[string][]uint64)
	for _, selp := range blk.Actions {
		caller := selp.SenderAddress()
		if caller == nil {
			return errors.New("failed to get address")
		}
		appendActionIndex(accountNonceMap, caller.String(), selp.Nonce())
	}
	return ws.checkNonceContinuity(ctx, accountNonceMap)
}

func (ws *workingSet) validateNonceSkipSystemAction(ctx context.Context, blk *block.Block) error {
	accountNonceMap := make(map[string][]uint64)
	for _, selp := range blk.Actions {
		if action.IsSystemAction(selp) {
			continue
		}

		caller := selp.SenderAddress()
		if caller == nil {
			return errors.New("failed to get address")
		}
		srcAddr := caller.String()
		if _, ok := accountNonceMap[srcAddr]; !ok {
			accountNonceMap[srcAddr] = make([]uint64, 0)
		}
		accountNonceMap[srcAddr] = append(accountNonceMap[srcAddr], selp.Nonce())
	}
	return ws.checkNonceContinuity(ctx, accountNonceMap)
}

func (ws *workingSet) checkNonceContinuity(ctx context.Context, accountNonceMap map[string][]uint64) error {
	// Verify each account's Nonce
	for srcAddr, receivedNonces := range accountNonceMap {
		addr, _ := address.FromString(srcAddr)
		pendingNonce, err := ws.continuityBaseNonce(ctx, addr)
		if err != nil {
			return err
		}
		if err := checkNonceSequence(srcAddr, pendingNonce, receivedNonces); err != nil {
			return err
		}
	}
	return nil
}

// continuityBaseNonce returns the nonce that checkNonceContinuity expects the
// first action of addr in a block to carry, read from the current state
func (ws *workingSet) continuityBaseNonce(ctx context.Context, addr address.Address) (uint64, error) {
	confirmedState, err := accountutil.AccountState(ctx, ws, addr)
	if err != nil {
		return 0, errors.Wrapf(err, "failed to get the confirmed nonce of address %s", addr)
	}
	if protocol.MustGetFeatureCtx(ctx).UseZeroNonceForFreshAccount {
		return confirmedState.PendingNonceConsideringFreshAccount(), nil
	}
	return confirmedState.PendingNonce(), nil
}

// checkNonceSequence sorts nonces in place and checks that they run
// continuously from pendingNonce
func checkNonceSequence(srcAddr string, pendingNonce uint64, nonces []uint64) error {
	slices.Sort(nonces)
	for i, nonce := range nonces {
		if nonce != pendingNonce+uint64(i) {
			return errors.Wrapf(
				action.ErrNonceTooHigh,
				"the %d-th nonce %d of address %s (init pending nonce %d) is not continuously increasing",
				i,
				nonce,
				srcAddr,
				pendingNonce,
			)
		}
	}
	return nil
}

// mintNonceGate keeps the nonces in a draft block passing
// checkNonceContinuity, which checks each sender's nonces in the block against
// the state at the start of the block. The live working set is not a valid
// baseline: an action may move the nonce of an account other than its sender
// (an EIP-7702 authorization does, and so does a CREATE run by an account's
// delegated code), so a nonce that passes the live check at mint can still
// fail continuity at validation.
type mintNonceGate struct {
	base     map[string]uint64
	included map[string][]uint64
}

// newMintNonceGate reads the base nonce of every sender in pending; it must
// run before any action does
func (ws *workingSet) newMintNonceGate(ctx context.Context, pending map[string][]*action.SealedEnvelope) (*mintNonceGate, error) {
	g := &mintNonceGate{
		base:     make(map[string]uint64),
		included: make(map[string][]uint64),
	}
	for _, acts := range pending {
		if len(acts) == 0 {
			continue
		}
		if err := g.addBase(ctx, ws, acts[0]); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// addBundles reads the base nonce of every sender in bundles; it must run
// before any action does
func (g *mintNonceGate) addBundles(ctx context.Context, ws *workingSet, bundles []*action.Bundle) error {
	for _, bundle := range bundles {
		if err := bundle.ForEach(func(selp *action.SealedEnvelope) error {
			return g.addBase(ctx, ws, selp)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (g *mintNonceGate) addBase(ctx context.Context, ws *workingSet, selp *action.SealedEnvelope) error {
	sender := selp.SenderAddress()
	if sender == nil {
		// admit rejects such a bundle, and validateAndRun such an action
		return nil
	}
	if _, ok := g.base[sender.String()]; ok {
		return nil
	}
	var readErr error
	if selp.TxType() == action.FrameTxType {
		ws.mintFrameReadErr = &readErr
		defer func() { ws.mintFrameReadErr = nil }()
	}
	n, err := ws.continuityBaseNonce(ctx, sender)
	if readErr != nil {
		// An absent base nonce holds this sender back for this draft.
		countMintSkip("frametx_state_read", selp)
		return nil
	}
	if err != nil {
		return err
	}
	g.base[sender.String()] = n
	return nil
}

// admit checks bundle and returns its nonces by sender, to be passed to
// include if the bundle makes it into the block
func (g *mintNonceGate) admit(bundle *action.Bundle) (map[string][]uint64, error) {
	nonces := make(map[string][]uint64)
	if err := bundle.ForEach(func(selp *action.SealedEnvelope) error {
		sender := selp.SenderAddress()
		if sender == nil {
			return errors.New("failed to get address")
		}
		nonces[sender.String()] = append(nonces[sender.String()], selp.Nonce())
		return nil
	}); err != nil {
		return nil, err
	}
	for sender, own := range nonces {
		base, ok := g.base[sender]
		if !ok {
			return nil, errors.Errorf("no base nonce for address %s", sender)
		}
		seq := append(slices.Clone(g.included[sender]), own...)
		if err := checkNonceSequence(sender, base, seq); err != nil {
			return nil, err
		}
	}
	return nonces, nil
}

func (g *mintNonceGate) include(nonces map[string][]uint64) {
	for sender, own := range nonces {
		g.included[sender] = append(g.included[sender], own...)
	}
}

// pastNext reports whether selp's nonce is beyond the next nonce its sender
// can use in the block. Such an action cannot pass checkNonceContinuity, and
// neither can its sender's later actions, which have higher nonces. A nonce
// below the next one is left to the live check, which rejects it as too low.
func (g *mintNonceGate) pastNext(selp *action.SealedEnvelope) bool {
	sender := selp.SenderAddress()
	if sender == nil {
		return false
	}
	base, ok := g.base[sender.String()]
	if !ok {
		return true
	}
	return selp.Nonce() > base+uint64(len(g.included[sender.String()]))
}

// includeAction records the nonce of selp, which made it into the block
func (g *mintNonceGate) includeAction(selp *action.SealedEnvelope) {
	if sender := selp.SenderAddress(); sender != nil {
		g.included[sender.String()] = append(g.included[sender.String()], selp.Nonce())
	}
}

func (ws *workingSet) Process(ctx context.Context, actions []*action.SealedEnvelope) error {
	if protocol.MustGetFeatureCtx(ctx).CorrectValidationOrder {
		return ws.process(ctx, actions)
	}
	return ws.processLegacy(ctx, actions)
}

func (ws *workingSet) process(ctx context.Context, actions []*action.SealedEnvelope) error {
	if err := ws.validate(ctx); err != nil {
		return err
	}
	userActions, systemActions := ws.splitActions(actions)
	// due to archive states only support for account and contract, this may cause
	// validation failure for PutPollResult system action
	// TODO: remove this when archive states support state for all protocols
	ignoreSystemValidation := protocol.MustGetBlockCtx(ctx).Simulate
	if protocol.MustGetFeatureCtx(ctx).PreStateSystemAction && !ignoreSystemValidation {
		if err := ws.validatePostSystemActions(ctx, systemActions); err != nil {
			return err
		}
	}
	reg := protocol.MustGetRegistry(ctx)
	for _, p := range reg.All() {
		if pp, ok := p.(protocol.PreStatesCreator); ok {
			if err := pp.CreatePreStates(ctx, ws); err != nil {
				return err
			}
		}
	}
	var (
		receipts            = make([]*action.Receipt, 0)
		ctxWithBlockContext = ctx
		blkCtx              = protocol.MustGetBlockCtx(ctx)
		fCtx                = protocol.MustGetFeatureCtx(ctx)
	)
	for _, act := range userActions {
		if err := ws.txValidator.ValidateWithState(ctxWithBlockContext, act); err != nil {
			return err
		}
		actionCtx, err := withActionCtx(ctxWithBlockContext, act)
		if err != nil {
			return err
		}
		for _, p := range reg.All() {
			if validator, ok := p.(protocol.ActionValidator); ok {
				if err := validator.Validate(actionCtx, act.Envelope, ws); err != nil {
					return err
				}
			}
		}
		receipt, err := ws.runAction(actionCtx, act, true)
		if err != nil {
			return errors.Wrap(err, "error when run action")
		}
		receipts = append(receipts, receipt)
		if !action.IsSystemAction(act) {
			blkCtx.GasLimit = deductBlockGas(fCtx, blkCtx.GasLimit, receipt.GasConsumed)
			if fCtx.EnableDynamicFeeTx && receipt.PriorityFee() != nil {
				(&blkCtx.AccumulatedTips).Add(&blkCtx.AccumulatedTips, receipt.PriorityFee())
			}
			ctxWithBlockContext = protocol.WithBlockCtx(ctx, blkCtx)
		}
	}
	// Handle post system actions
	if !protocol.MustGetFeatureCtx(ctx).PreStateSystemAction && !ignoreSystemValidation {
		if err := ws.validatePostSystemActions(ctxWithBlockContext, systemActions); err != nil {
			return err
		}
	}
	for _, act := range systemActions {
		actionCtx, err := withActionCtx(ctxWithBlockContext, act)
		if err != nil {
			return err
		}
		receipt, err := ws.runAction(actionCtx, act, true)
		if err != nil {
			return errors.Wrap(err, "error when run action")
		}
		receipts = append(receipts, receipt)
	}
	if fCtx.CorrectTxLogIndex {
		updateReceiptIndex(receipts)
	}
	ws.receipts = receipts
	return ws.finalize(ctx)
}

func (ws *workingSet) processLegacy(ctx context.Context, actions []*action.SealedEnvelope) error {
	if err := ws.validate(ctx); err != nil {
		return err
	}

	reg := protocol.MustGetRegistry(ctx)
	for _, act := range actions {
		ctxWithActionContext, err := withActionCtx(ctx, act)
		if err != nil {
			return err
		}
		for _, p := range reg.All() {
			if validator, ok := p.(protocol.ActionValidator); ok {
				if err := validator.Validate(ctxWithActionContext, act.Envelope, ws); err != nil {
					return err
				}
			}
		}
	}
	for _, p := range reg.All() {
		if pp, ok := p.(protocol.PreStatesCreator); ok {
			if err := pp.CreatePreStates(ctx, ws); err != nil {
				return err
			}
		}
	}

	receipts, err := ws.runActionsLegacy(ctx, actions)
	if err != nil {
		return err
	}
	ws.receipts = receipts
	return ws.finalize(ctx)
}

func (ws *workingSet) runActionsLegacy(
	ctx context.Context,
	elps []*action.SealedEnvelope,
) ([]*action.Receipt, error) {
	// Handle actions
	receipts := make([]*action.Receipt, 0)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	fCtx := protocol.MustGetFeatureCtx(ctx)
	for _, elp := range elps {
		ctxWithActionContext, err := withActionCtx(ctx, elp)
		if err != nil {
			return nil, err
		}
		receipt, err := ws.runAction(protocol.WithBlockCtx(ctxWithActionContext, blkCtx), elp, true)
		if err != nil {
			return nil, errors.Wrap(err, "error when run action")
		}
		receipts = append(receipts, receipt)
		if fCtx.EnableDynamicFeeTx && receipt.PriorityFee() != nil {
			(&blkCtx.AccumulatedTips).Add(&blkCtx.AccumulatedTips, receipt.PriorityFee())
		}
	}
	if fCtx.CorrectTxLogIndex {
		updateReceiptIndex(receipts)
	}
	return receipts, nil
}

func (ws *workingSet) generateSystemActions(ctx context.Context) ([]action.Envelope, error) {
	reg := protocol.MustGetRegistry(ctx)
	postSystemActions := []action.Envelope{}
	for _, p := range reg.All() {
		if psc, ok := p.(protocol.PostSystemActionsCreator); ok {
			elps, err := psc.CreatePostSystemActions(ctx, ws)
			if err != nil {
				return nil, err
			}
			postSystemActions = append(postSystemActions, elps...)
		}
	}
	return postSystemActions, nil
}

// validateSystemActionLayout verify whether the post system actions are appended tail
func (ws *workingSet) validateSystemActionLayout(ctx context.Context, actions []*action.SealedEnvelope) error {
	// system actions should be at the end of the action list, and they should be continuous
	hitSystemAction := false
	for i := range actions {
		if hitSystemAction {
			if !action.IsSystemAction(actions[i]) {
				return errors.Wrapf(errInvalidSystemActionLayout, "the %d-th action should be a system action", i)
			}
			continue
		} else if action.IsSystemAction(actions[i]) {
			hitSystemAction = true
		}
	}
	return nil
}

func (ws *workingSet) validatePostSystemActions(ctx context.Context, systemActions []*action.SealedEnvelope) error {
	postSystemActions, err := ws.generateSystemActions(ctx)
	if err != nil {
		return err
	}
	if len(postSystemActions) != len(systemActions) {
		log.L().Error("the number of system actions is incorrect",
			zap.Int("expected", len(postSystemActions)),
			zap.Int("got", len(systemActions)),
			zap.Uint64("height", protocol.MustGetBlockCtx(ctx).BlockHeight),
		)
		for i, act := range postSystemActions {
			log.L().Error("expected system action",
				zap.Int("index", i),
				zap.String("action", fmt.Sprintf("%+T", act.Action())),
			)
		}
		return errors.Wrapf(errInvalidSystemActionLayout, "the number of system actions is incorrect, expected %d, got %d", len(postSystemActions), len(systemActions))
	}
	reg := protocol.MustGetRegistry(ctx)
	for i, act := range systemActions {
		actionCtx, err := withActionCtx(ctx, act)
		if err != nil {
			return err
		}
		for _, p := range reg.All() {
			if validator, ok := p.(protocol.ActionValidator); ok {
				if err := validator.Validate(actionCtx, act.Envelope, ws); err != nil {
					return err
				}
			}
		}
		if actual, expect := act.Envelope.Proto().String(), postSystemActions[i].Proto().String(); actual != expect {
			return errors.Wrapf(errInvalidSystemActionLayout, "the %d-th action is not the expected system action: %v, got %v", i, expect, actual)
		}
	}
	return nil
}

func (ws *workingSet) splitActions(acts []*action.SealedEnvelope) (userActions []*action.SealedEnvelope, systemActions []*action.SealedEnvelope) {
	for _, act := range acts {
		if action.IsSystemAction(act) {
			systemActions = append(systemActions, act)
		} else {
			userActions = append(userActions, act)
		}
	}
	return userActions, systemActions
}

func (ws *workingSet) pickAndRunActions(
	ctx context.Context,
	ap actpool.ActPool,
	sign func(elp action.Envelope) (*action.SealedEnvelope, error),
	allowedBlockGasResidue uint64,
) ([]*action.SealedEnvelope, error) {
	err := ws.validate(ctx)
	if err != nil {
		return nil, err
	}
	receipts := make([]*action.Receipt, 0)
	executedActions := make([]*action.SealedEnvelope, 0)
	reg := protocol.MustGetRegistry(ctx)

	var (
		systemActions []*action.SealedEnvelope
	)
	if protocol.MustGetFeatureCtx(ctx).PreStateSystemAction {
		systemActions, err = ws.generateSignedSystemActions(ctx, sign)
		if err != nil {
			return nil, err
		}
	}

	for _, p := range reg.All() {
		if pp, ok := p.(protocol.PreStatesCreator); ok {
			if err := pp.CreatePreStates(ctx, ws); err != nil {
				return nil, err
			}
		}
	}

	// initial action iterator
	var (
		ctxWithBlockContext = ctx
		blkCtx              = protocol.MustGetBlockCtx(ctx)
		fCtx                = protocol.MustGetFeatureCtx(ctx)
		blobCnt             = uint64(0)
		blobLimit           = action.MaxBlobGasPerBlock / params.BlobTxBlobGasPerBlob
		deadline            *time.Time
		fullGas             = blkCtx.GasLimit
	)
	if ap != nil {
		if dl, ok := ctx.Deadline(); ok {
			deadline = &dl
		}
		pending := ap.PendingActionMap()
		nonceGate, err := ws.newMintNonceGate(ctx, pending)
		if err != nil {
			return nil, err
		}
		bp := ap.BundlePool()
		if bp != nil {
			bids, _, bundles, err := bp.BundlesAtHeight(ws.height)
			switch errors.Cause(err) {
			case nil:
				if err := nonceGate.addBundles(ctx, ws, bundles); err != nil {
					return nil, err
				}
				// This deadline only governs proposer selection, never validation.
				var bundleDeadline *time.Time
				bCtx := ctx
				if deadline != nil {
					now := time.Now()
					dl := now.Add(deadline.Sub(now) / 2)
					bundleDeadline = &dl
					var bCancel context.CancelFunc
					bCtx, bCancel = context.WithDeadline(ctx, dl)
					defer bCancel()
				}
				rollbackGasBudget := fullGas / 10
				failedBundles := 0
				var revertedBundleGas uint64
				_, erigonErr := ws.store.ErigonStore()
				for i, bundle := range bundles {
					// Erigon FinalizeTx discards the journal after each action, so a
					// multi-action bundle cannot be rolled back atomically without
					// failing the entire Mint draft.
					if erigonErr == nil && bundle.Len() > 1 {
						log.L().Debug("Skip multi-action bundle on erigon store", zap.String("uuid", bids[i]), zap.Uint64("height", ws.height))
						continue
					}
					// Bound work discarded by rollback while leaving time for pending actions.
					if failedBundles >= 3 || revertedBundleGas >= rollbackGasBudget {
						break
					}

					// Reserve the full declared gas before executing even one action.
					// Oversized bundles consume neither rollback gas nor the failure allowance.
					if bundle.Gas() > rollbackGasBudget-revertedBundleGas {
						log.L().Debug("Skip bundle exceeding remaining rollback gas budget", zap.String("uuid", bids[i]), zap.Uint64("height", ws.height), zap.Uint64("gas", bundle.Gas()), zap.Uint64("remainingRollbackGas", rollbackGasBudget-revertedBundleGas))
						continue
					}

					bh := bundle.Hash()
					log.L().Info("processing bundle", zap.String("uuid", bids[i]), zap.Uint64("height", ws.height), zap.String("hash", hex.EncodeToString(bh[:])), zap.Int("size", bundle.Len()), zap.Uint64("gas", bundle.Gas()))
					bBlkCtx := blkCtx
					// A struct copy shares the big.Int's words, and adding the
					// bundle's tips to them in place would also change blkCtx.
					bBlkCtx.AccumulatedTips = *new(big.Int).Set(&blkCtx.AccumulatedTips)
					bGasLimit := bBlkCtx.GasLimit
					if bundleDeadline != nil && !time.Now().Before(*bundleDeadline) {
						duration := time.Since(bBlkCtx.BlockTimeStamp)
						log.L().Warn("Stop processing actions due to deadline, please consider increasing hardware", zap.Time("deadline", *bundleDeadline), zap.Duration("duration", duration), zap.Int("actions", len(executedActions)), zap.Uint64("gas", fullGas-bGasLimit))
						_mintAbility.WithLabelValues("saturation").Set(1)
						break
					}
					if bundle.Gas() > bGasLimit {
						log.L().Info("Skip bundle exceeds gas limit", zap.String("hash", hex.EncodeToString(bh[:])), zap.Uint64("height", ws.height), zap.Uint64("gas", bundle.Gas()), zap.Uint64("blkGasLimit", bGasLimit))
						continue
					}
					// see mintHoldBackReason; the bundle goes in whole or
					// not at all
					if reason := ws.bundleMintHoldBackReason(ctxWithBlockContext, bundle); reason != "" {
						log.L().Info("Skip bundle held back by the mint policy", zap.String("uuid", bids[i]), zap.Uint64("height", ws.height), zap.String("reason", reason))
						_mintSkipMtc.WithLabelValues(reason, "Bundle").Inc()
						continue
					}
					if ws.bundleFrameTxPolicyRejected(ctxWithBlockContext, bundle) {
						log.L().Info("Skip bundle held back by FrameTx admission mode policy", zap.String("uuid", bids[i]), zap.Uint64("height", ws.height))
						_mintSkipMtc.WithLabelValues("frametx_policy", "Bundle").Inc()
						continue
					}
					// Block validation runs checkNonceContinuity over the whole
					// block, while the per-action mint check only rejects a nonce
					// that is too low. Check the bundle's nonces the way block
					// validation will before any of its actions runs.
					bundleNonces, err := nonceGate.admit(bundle)
					if err != nil {
						log.L().Info("Skip bundle with non-continuous nonces", zap.String("uuid", bids[i]), zap.Uint64("height", ws.height), zap.Error(err))
						continue
					}
					bBlobCnt := blobCnt
					bReceipts := make([]*action.Receipt, 0, bundle.Len())
					// ws.Snapshot() rather than ws.store.Snapshot(): a bundle
					// that gives up part way through has to put the protocol
					// views back as well as the store, and only the working
					// set snapshot records both. Mint is the only caller of
					// this path, so a proposer that skips a bundle carries on
					// from the state it held before the bundle ran.
					si, ownerOrOpChanged, deferred := ws.Snapshot(), ws.mintOwnerOrOpChanged, maps.Clone(ws.mintDeferred)
					bActions := make([]*action.SealedEnvelope, 0, bundle.Len())
					var bundleGas uint64
					executionStarted := false
					if err := bundle.ForEach(func(selp *action.SealedEnvelope) error {
						if bundleDeadline != nil && !time.Now().Before(*bundleDeadline) {
							return errMintDeadline
						}
						// Unfold replaces fields on the envelope during validation.
						cloned := *selp
						selp = &cloned
						executionStarted = true
						_, _, receipt, err := ws.validateAndRun(protocol.WithBlockCtx(bCtx, bBlkCtx), reg, selp, bGasLimit, bBlobCnt, uint64(blobLimit), false)
						if err != nil {
							return errors.Wrapf(err, "failed to run action in bundle %s at height %d", bids[i], ws.height)
						}
						if receipt == nil {
							h, err := selp.Hash()
							if err != nil {
								log.L().Error("failed to get hash for action in bundle", zap.String("uuid", bids[i]), zap.Uint64("height", ws.height), zap.Error(err))
							}
							return errors.Errorf("receipt is nil for transaction %x", h)
						}
						bundleGas += receipt.GasConsumed
						bGasLimit = deductBlockGas(fCtx, bGasLimit, receipt.GasConsumed)
						if fCtx.EnableDynamicFeeTx && receipt.PriorityFee() != nil {
							(&bBlkCtx.AccumulatedTips).Add(&bBlkCtx.AccumulatedTips, receipt.PriorityFee())
						}
						ctxWithBlockContext = protocol.WithBlockCtx(ctx, bBlkCtx)
						bReceipts = append(bReceipts, receipt)
						bActions = append(bActions, selp)
						bBlobCnt += uint64(len(selp.BlobHashes()))

						return nil
					}); err != nil {
						failedBundles++
						if executionStarted {
							// A failed action may have consumed gas without returning a receipt.
							charge := max(bundleGas, bundle.Gas())
							if charge > math.MaxUint64-revertedBundleGas {
								revertedBundleGas = math.MaxUint64
							} else {
								revertedBundleGas += charge
							}
						}
						log.L().Warn("failed to process bundle", zap.String("uuid", bids[i]), zap.Uint64("height", ws.height), zap.Error(err))
						// A rollback failure means the draft cannot safely be kept.
						// Convert a store panic into an error as for individual actions.
						if err := ws.revertDuringMint(si); err != nil {
							return nil, errors.Wrapf(err, "failed to revert snapshot %d for bundle %s at height %d", si, bids[i], ws.height)
						}
						// drop the bundle's block context too, or what runs
						// next sees the tips of actions that are not in the block
						ctxWithBlockContext = protocol.WithBlockCtx(ctx, blkCtx)
						ws.mintOwnerOrOpChanged, ws.mintDeferred = ownerOrOpChanged, deferred
						continue
					}
					nonceGate.include(bundleNonces)
					for _, receipt := range bReceipts {
						blkCtx.GasLimit = deductBlockGas(fCtx, blkCtx.GasLimit, receipt.GasConsumed)
						if fCtx.EnableDynamicFeeTx && receipt.PriorityFee() != nil {
							(&blkCtx.AccumulatedTips).Add(&blkCtx.AccumulatedTips, receipt.PriorityFee())
						}
						receipts = append(receipts, receipt)
					}
					ctxWithBlockContext = protocol.WithBlockCtx(ctx, blkCtx)
					for _, selp := range bActions {
						executedActions = append(executedActions, selp)
						blobCnt += uint64(len(selp.BlobHashes()))
					}
					log.L().Info("processed bundle", zap.String("hash", hex.EncodeToString(bh[:])), zap.Uint64("height", ws.height))
				}
			case actpool.ErrNoBundlesForHeight:
				log.L().Debug("no bundles for height", zap.Uint64("height", ws.height))
			default:
				return nil, errors.Wrapf(err, "failed to get bundles at height %d", ws.height)
			}
		}
		var (
			failedSenders             = make(map[string]bool)
			skippedFramePayers        = make(map[string]bool)
			totalFailedFramePrefixGas uint64
			demotedPending            = make(map[string][]*action.SealedEnvelope)
			hitDeadline               bool
			payerThrottler, _         = ap.(interface {
				IsFrameTxPayerCoolingDown(*action.SealedEnvelope, uint64) bool
				ReportFrameTxMintFailure(*action.SealedEnvelope, uint64)
			})
			detailedThrottler, _ = ap.(interface {
				FrameTxPayer(*action.SealedEnvelope) address.Address
				ReportFrameTxMintFailureWithCause(*action.SealedEnvelope, uint64, error, bool) bool
			})
			detailedThrottlerWithGas, _ = ap.(interface {
				FrameTxPayer(*action.SealedEnvelope) address.Address
				ReportFrameTxMintFailureWithCauseAndGas(*action.SealedEnvelope, uint64, error, bool) (bool, uint64)
			})
			parentThrottler, _ = ap.(interface {
				ReportFrameTxMintFailureAt(context.Context, *action.SealedEnvelope, uint64, error, bool) (bool, uint64, error)
			})
			contextThrottler, _ = ap.(interface {
				ReportFrameTxMintFailureWithContext(context.Context, *action.SealedEnvelope, uint64, error, bool) (bool, uint64)
			})
			skippedSlot bool
		)
		var (
			// senders deferred to the late pass, with their remaining actions
			latePending         = make(map[string][]*action.SealedEnvelope)
			lateFailedPrefixGas uint64
			inLatePass          bool
		)
		addFailedPrefixGas := func(gas uint64) {
			if gas == 0 {
				return
			}
			if gas > math.MaxUint64-totalFailedFramePrefixGas {
				totalFailedFramePrefixGas = math.MaxUint64
			} else {
				totalFailedFramePrefixGas += gas
			}
		}
		if bcCtx, ok := protocol.GetBlockchainCtx(ctx); ok && !bcCtx.Tip.Timestamp.IsZero() {
			interval := evm.DefaultFrameTxAdmissionBlockInterval(genesis.MustExtractGenesisContext(ctx), blkCtx.BlockHeight)
			if ws.blockInterval != nil {
				if configured := ws.blockInterval(blkCtx.BlockHeight); configured > 0 {
					interval = configured
				}
			}
			skippedSlot = interval > 0 && blkCtx.BlockTimeStamp.After(bcCtx.Tip.Timestamp.Add(2*interval))
		}
		origPending := make(map[string][]*action.SealedEnvelope, len(pending))
		for k, v := range pending {
			origPending[k] = slices.Clone(v)
		}
		var lookupPayerFn func(*action.SealedEnvelope) address.Address
		if detailedThrottlerWithGas != nil {
			lookupPayerFn = detailedThrottlerWithGas.FrameTxPayer
		} else if detailedThrottler != nil {
			lookupPayerFn = detailedThrottler.FrameTxPayer
		}
		remainingFrom := func(senderStr string, nonce uint64) []*action.SealedEnvelope {
			var rem []*action.SealedEnvelope
			for _, a := range origPending[senderStr] {
				if a.Nonce() >= nonce {
					rem = append(rem, a)
				}
			}
			return rem
		}
		runMintPass := func(actionIterator actioniterator.ActionIterator, inCooldownPass bool) error {
			for {
				if deadline != nil && time.Now().After(*deadline) {
					duration := time.Since(blkCtx.BlockTimeStamp)
					log.L().Warn("Stop processing actions due to deadline, please consider increasing hardware", zap.Time("deadline", *deadline), zap.Duration("duration", duration), zap.Int("actions", len(executedActions)), zap.Uint64("gas", fullGas-blkCtx.GasLimit))
					_mintAbility.WithLabelValues("saturation").Set(1)
					hitDeadline = true
					break
				}
				nextAction, ok := actionIterator.Next()
				if !ok {
					_mintAbility.WithLabelValues("saturation").Set(0)
					break
				}
				// the live check below only rejects a nonce that is too low
				if nonceGate.pastNext(nextAction) {
					countMintSkip("nonce_gap", nextAction)
					actionIterator.SkipAccount(nextAction.SenderAddress())
					continue
				}
				var lateFailureCost uint64
				if nextAction.TxType() == action.FrameTxType {
					sender := nextAction.SenderAddress()
					if ws.frameTxAdmissionMode == evm.FrameTxAdmissionModeOff {
						countMintSkip("frametx_policy", nextAction)
						actionIterator.SkipAccount(sender)
						continue
					}
					var senderStr, payerStr string
					if sender != nil {
						senderStr = sender.String()
					}
					thirdPartyPayer := resolveMintFrameTxThirdPartyPayer(nextAction, lookupPayerFn)
					if thirdPartyPayer != nil {
						payerStr = thirdPartyPayer.String()
					}
					if failedSenders[senderStr] || (payerStr != "" && skippedFramePayers[payerStr]) {
						countMintSkip("frametx_fail_budget", nextAction)
						actionIterator.SkipAccount(sender)
						continue
					}
					if inCooldownPass && totalFailedFramePrefixGas >= _maxDemotedFailedFramePrefixGasPerBlock {
						countMintSkip("frametx_fail_budget", nextAction)
						actionIterator.SkipAccount(sender)
						continue
					}
					if !inCooldownPass && !inLatePass && totalFailedFramePrefixGas >= _maxBlockFirstPassFailedPrefixGas {
						countMintSkip("frametx_deferred", nextAction)
						if senderStr != "" {
							latePending[senderStr] = remainingFrom(senderStr, nextAction.Nonce())
						}
						actionIterator.SkipAccount(sender)
						continue
					}
					if inLatePass {
						// Bound failed prefix work even if parent-state replay is needed.
						declared := frameTxPrefixGas(nextAction)
						if declared > (_maxBlockDeferredFailedPrefixGas-lateFailedPrefixGas)/2 {
							countMintSkip("frametx_fail_budget", nextAction)
							actionIterator.SkipAccount(sender)
							continue
						}
						lateFailureCost = 2 * declared
					}
					if !inCooldownPass && payerThrottler != nil && payerThrottler.IsFrameTxPayerCoolingDown(nextAction, blkCtx.BlockHeight) {
						countMintSkip("frametx_payer_cooldown", nextAction)
						if senderStr != "" {
							if rem := remainingFrom(senderStr, nextAction.Nonce()); len(rem) > 0 {
								demotedPending[senderStr] = rem
							}
						}
						actionIterator.SkipAccount(sender)
						continue
					}
				}
				// see mintHoldBackReason; the action stays in the pool
				if reason := ws.mintHoldBackReason(ctxWithBlockContext, nextAction); reason != "" {
					countMintSkip(reason, nextAction)
					if ws.mintHoldBackSkips < _mintDropLogLimit {
						h, _ := nextAction.Hash()
						log.L().Info("leaving out an action held back by the mint policy", zap.Uint64("height", ws.height), log.Hex("action", h[:]), zap.Stringer("sender", nextAction.SenderAddress()), zap.String("reason", reason))
					}
					ws.mintHoldBackSkips++
					actionIterator.SkipAccount(nextAction.SenderAddress())
					continue
				}
				// Unfold replaces fields on the envelope during validation; the
				// iterator hands out the actpool's own objects, so work on a copy.
				cloned := *nextAction
				nextAction = &cloned
				isFrameTx := nextAction.TxType() == action.FrameTxType
				popAccount, deleteAction, receipt, dropErr, err := ws.validateAndRunWithDropErr(ctxWithBlockContext, reg, nextAction, blkCtx.GasLimit, blobCnt, uint64(blobLimit), true)
				if popAccount {
					actionIterator.SkipAccount(nextAction.SenderAddress())
				}
				failedGas, meteredFailure := evm.FrameTxFailedPrefixGas(dropErr)
				if !meteredFailure {
					failedGas, meteredFailure = evm.FrameTxFailedPrefixGas(err)
				}
				if isFrameTx && receipt == nil && meteredFailure && !inLatePass {
					addFailedPrefixGas(failedGas)
				}
				var replayGas uint64
				if deleteAction {
					if isFrameTx && receipt == nil {
						if sender := nextAction.SenderAddress(); sender != nil {
							failedSenders[sender.String()] = true
						}
						thirdPartyPayer := resolveMintFrameTxThirdPartyPayer(nextAction, lookupPayerFn)
						payerFrameFailed := false
						if thirdPartyPayer != nil {
							if ethTx, txErr := nextAction.ToEthTx(); txErr == nil {
								if ftx, ok := ethTx.FrameTxData(); ok {
									payerFrameFailed = actpool.AttributeFrameTxFailure(ftx, thirdPartyPayer, dropErr)
								}
							}
						}
						var attributionErr error
						var blamePayer bool
						if parentThrottler != nil {
							blamePayer, replayGas, attributionErr = parentThrottler.ReportFrameTxMintFailureAt(ctx, nextAction, blkCtx.BlockHeight, dropErr, skippedSlot)
						} else if contextThrottler != nil {
							blamePayer, replayGas = contextThrottler.ReportFrameTxMintFailureWithContext(ctx, nextAction, blkCtx.BlockHeight, dropErr, skippedSlot)
						} else if detailedThrottlerWithGas != nil {
							blamePayer, replayGas = detailedThrottlerWithGas.ReportFrameTxMintFailureWithCauseAndGas(nextAction, blkCtx.BlockHeight, dropErr, skippedSlot)
						} else if detailedThrottler != nil {
							blamePayer = detailedThrottler.ReportFrameTxMintFailureWithCause(nextAction, blkCtx.BlockHeight, dropErr, skippedSlot)
						} else {
							blamePayer = payerFrameFailed
							if payerThrottler != nil {
								payerThrottler.ReportFrameTxMintFailure(nextAction, blkCtx.BlockHeight)
							} else {
								ap.DeleteAction(nextAction.SenderAddress())
							}
						}
						if !inLatePass {
							addFailedPrefixGas(replayGas)
						}
						if cancelErr := ctx.Err(); cancelErr != nil {
							if !errors.Is(cancelErr, context.DeadlineExceeded) {
								return errors.Wrap(cancelErr, "mint cancelled during FrameTx replay")
							}
							err = errMintDeadline
						}
						// Always skip a failing payer for the remainder of the current
						// block, even when parent-state replay attributes cross-block
						// strikes/cooldown to the sender. Once the Pass-1 failed-prefix
						// gas budget is exhausted, any failing sponsored tx also skips
						// its payer for the remainder of the block.
						if attributionErr == nil && ctx.Err() == nil && thirdPartyPayer != nil && (blamePayer || payerFrameFailed || totalFailedFramePrefixGas >= _maxBlockFirstPassFailedPrefixGas) {
							skippedFramePayers[thirdPartyPayer.String()] = true
						}
					} else {
						ap.DeleteAction(nextAction.SenderAddress())
					}
				} else if isFrameTx && receipt == nil && err == nil && popAccount {
					// Non-evicting skip (e.g. gas limit) does not penalize payer.
				}
				if isFrameTx && inLatePass && receipt == nil && (meteredFailure || replayGas != 0) {
					remaining := _maxBlockDeferredFailedPrefixGas - lateFailedPrefixGas
					measured := min(remaining, failedGas)
					measured += min(remaining-measured, replayGas)
					lateFailedPrefixGas += min(remaining, max(lateFailureCost, measured))
				}
				if errors.Is(err, errMintDeadline) {
					log.L().Warn("Stop processing actions due to deadline, please consider increasing hardware", zap.Timep("deadline", deadline), zap.Duration("duration", time.Since(blkCtx.BlockTimeStamp)), zap.Int("actions", len(executedActions)), zap.Uint64("gas", fullGas-blkCtx.GasLimit))
					_mintAbility.WithLabelValues("saturation").Set(1)
					hitDeadline = true
					break
				}
				if err != nil {
					return err
				}
				if receipt == nil {
					continue
				}
				blkCtx.GasLimit = deductBlockGas(fCtx, blkCtx.GasLimit, receipt.GasConsumed)
				if fCtx.EnableDynamicFeeTx && receipt.PriorityFee() != nil {
					(&blkCtx.AccumulatedTips).Add(&blkCtx.AccumulatedTips, receipt.PriorityFee())
				}
				ctxWithBlockContext = protocol.WithBlockCtx(ctx, blkCtx)
				nonceGate.includeAction(nextAction)
				receipts = append(receipts, receipt)
				executedActions = append(executedActions, nextAction)
				blobCnt += uint64(len(nextAction.BlobHashes()))

				// To prevent loop all actions in act_pool, we stop processing action when remaining gas is below
				// than certain threshold
				if blkCtx.GasLimit < allowedBlockGasResidue {
					_mintAbility.WithLabelValues("saturation").Set(0)
					break
				}
			}
			return nil
		}
		if err := runMintPass(actioniterator.NewActionIterator(pending), false); err != nil {
			return nil, err
		}
		if !hitDeadline && len(demotedPending) > 0 && blkCtx.GasLimit >= allowedBlockGasResidue && totalFailedFramePrefixGas < _maxDemotedFailedFramePrefixGasPerBlock {
			if err := runMintPass(actioniterator.NewActionIterator(demotedPending), true); err != nil {
				return nil, err
			}
		}
		// Late pass: senders deferred once the Pass-1 failure budget ran out.
		// Senders run in an order drawn from a producer-local random seed, so
		// neither fees nor anything known in advance decides who goes first;
		// each sender's actions still run in nonce order. A sender that fails
		// here is skipped for the rest of the block (failedSenders).
		if !hitDeadline && len(latePending) > 0 && blkCtx.GasLimit >= allowedBlockGasResidue {
			inLatePass = true
			for _, senderStr := range ws.lateFramePassOrder(latePending) {
				if hitDeadline || lateFailedPrefixGas >= _maxBlockDeferredFailedPrefixGas || blkCtx.GasLimit < allowedBlockGasResidue {
					break
				}
				if err := runMintPass(actioniterator.NewActionIterator(map[string][]*action.SealedEnvelope{senderStr: latePending[senderStr]}), false); err != nil {
					return nil, err
				}
			}
			inLatePass = false
		}
	}

	if ws.mintDrops > _mintDropLogLimit {
		log.L().Warn("dropped more actions that failed during mint than were logged", zap.Uint64("height", ws.height), zap.Int("dropped", ws.mintDrops), zap.Int("logged", _mintDropLogLimit))
	}

	if !fCtx.PreStateSystemAction {
		systemActions, err = ws.generateSignedSystemActions(ctx, sign)
		if err != nil {
			return nil, err
		}
	}

	for _, selp := range systemActions {
		actionCtx, err := withActionCtx(ctxWithBlockContext, selp)
		if err != nil {
			return nil, err
		}
		receipt, err := ws.runAction(actionCtx, selp, true)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
		executedActions = append(executedActions, selp)
	}
	if fCtx.CorrectTxLogIndex {
		updateReceiptIndex(receipts)
	}
	ws.receipts = receipts

	return executedActions, ws.finalize(ctx)
}

// lateFramePassOrder returns the senders of the late FrameTx pass shuffled
// with a seed drawn for this block only. The seed is local to the producer:
// the order decides which deferred senders fit in this draft, never whether a
// block is valid.
func (ws *workingSet) lateFramePassOrder(pending map[string][]*action.SealedEnvelope) []string {
	senders := slices.Sorted(maps.Keys(pending))
	var seed [32]byte
	if ws.lateFramePassSeed != nil {
		seed = ws.lateFramePassSeed()
	} else if _, err := cryptorand.Read(seed[:]); err != nil {
		log.L().Warn("failed to draw a seed for the late frame tx pass", zap.Error(err))
	}
	rng := mathrand.New(mathrand.NewChaCha8(seed))
	rng.Shuffle(len(senders), func(i, j int) { senders[i], senders[j] = senders[j], senders[i] })
	return senders
}

func frameTxPrefixGas(selp *action.SealedEnvelope) uint64 {
	if selp == nil || selp.TxType() != action.FrameTxType {
		return 0
	}
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return selp.Gas()
	}
	ftx, ok := ethTx.FrameTxData()
	if !ok {
		return selp.Gas()
	}
	var prefixGas uint64
	for i := range ftx.Frames {
		mode := ftx.Frames[i].Mode
		if mode != types.ModeProof && mode != types.ModeVerify {
			break
		}
		execGas := ftx.Frames[i].GasLimits.Execution
		if execGas > math.MaxUint64-prefixGas {
			return math.MaxUint64
		}
		prefixGas += execGas
	}
	if prefixGas == 0 {
		return selp.Gas()
	}
	return prefixGas
}

func resolveMintFrameTxThirdPartyPayer(selp *action.SealedEnvelope, lookup func(*action.SealedEnvelope) address.Address) address.Address {
	if selp == nil || selp.TxType() != action.FrameTxType {
		return nil
	}
	sender := selp.SenderAddress()
	if lookup != nil {
		if p := lookup(selp); p != nil {
			if sender != nil && address.Equal(p, sender) {
				return nil
			}
			return p
		}
	}
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return nil
	}
	ftx, ok := ethTx.FrameTxData()
	if !ok {
		return nil
	}
	var extTarget common.Address
	hasExt := false
	for i := range ftx.Frames {
		if ftx.Frames[i].Flags&types.ApprovePayment == 0 {
			continue
		}
		target := ftx.Frames[i].ResolvedTarget(ftx.Sender)
		if target == ftx.Sender {
			return nil
		}
		if hasExt && target != extTarget {
			return nil
		}
		extTarget = target
		hasExt = true
	}
	if !hasExt {
		return nil
	}
	pAddr, err := address.FromBytes(extTarget.Bytes())
	if err != nil {
		return nil
	}
	return pAddr
}

func (ws *workingSet) validateAndRun(
	ctx context.Context,
	reg *protocol.Registry,
	nextAction *action.SealedEnvelope,
	gasLimit uint64,
	blobCnt uint64,
	blobLimit uint64,
	revertAllSnapshots bool,
) (bool, bool, *action.Receipt, error) {
	popAccount, deleteAction, receipt, _, err := ws.validateAndRunWithDropErr(
		ctx, reg, nextAction, gasLimit, blobCnt, blobLimit, revertAllSnapshots,
	)
	return popAccount, deleteAction, receipt, err
}

func (ws *workingSet) validateAndRunWithDropErr(
	ctx context.Context,
	reg *protocol.Registry,
	nextAction *action.SealedEnvelope,
	gasLimit uint64,
	blobCnt uint64,
	blobLimit uint64,
	revertAllSnapshots bool,
) (bool, bool, *action.Receipt, error, error) {
	if protocol.MustGetFeatureCtx(ctx).DisableBlobAndKZG && nextAction.HasBlob() {
		return ws.skipSunsetBlob(ctx, nextAction), false, nil, nil, nil
	}
	if nextAction.TxType() == action.FrameTxType && !protocol.MustGetFeatureCtx(ctx).EnableHegotaPQ {
		countMintSkip("frametx_disabled", nextAction)
		return true, true, nil, action.ErrInvalidAct, nil
	}
	if nextAction.TxType() == action.FrameTxType && ws.frameTxAdmissionMode == evm.FrameTxAdmissionModeOff {
		countMintSkip("frametx_policy", nextAction)
		return true, false, nil, nil, nil
	}
	if nextAction.Gas() > gasLimit {
		log.L().Info("action gas exceeds limit", zap.Uint64("height", ws.height), zap.Uint64("gasLimit", gasLimit), zap.Uint64("actionGas", nextAction.Gas()))
		countMintSkip("gas_limit", nextAction)
		return true, false, nil, nil, nil
	}
	if blobCnt+uint64(len(nextAction.BlobHashes())) > uint64(blobLimit) {
		log.L().Info("blob count exceeds limit", zap.Uint64("height", ws.height), zap.Uint64("blobCnt", blobCnt), zap.Uint64("blobLimit", blobLimit))
		countMintSkip("blob_limit", nextAction)
		return true, false, nil, nil, nil
	}
	if container, ok := nextAction.Envelope.(action.TxContainer); ok && nextAction.TxType() != action.FrameTxType {
		if err := container.Unfold(nextAction, ctx, ws.checkContract); err != nil {
			log.L().Info("failed to unfold tx container", zap.Uint64("height", ws.height), zap.Error(err))
			countMintSkip("unfold", nextAction)
			return true, true, nil, err, nil
		}
		// Unfold replaces the folded container with the native action, but
		// admission only ran SanityCheck on the container, whose check does not
		// decode the staking calldata. Re-run the stateless checks on the
		// unfolded action here, so that an action that is invalid only after
		// unfolding (e.g. depositToStake with amount 0) is left out of the block
		// instead of being minted into it.
		fCtx := protocol.MustGetFeatureCtx(ctx)
		if err := nextAction.Envelope.SanityCheck(); err != nil && !fCtx.Tolerate(err) {
			log.L().Info("unfolded action failed sanity check", zap.Uint64("height", ws.height), zap.Error(err))
			countMintSkip("sanity", nextAction)
			return true, true, nil, err, nil
		}
		if intrinsicGas, err := nextAction.IntrinsicGas(); err != nil {
			log.L().Info("failed to get unfolded action intrinsic gas", zap.Uint64("height", ws.height), zap.Error(err))
			countMintSkip("intrinsic_gas", nextAction)
			return true, true, nil, err, nil
		} else if intrinsicGas > nextAction.Gas() {
			log.L().Info("unfolded action intrinsic gas exceeds gas limit", zap.Uint64("height", ws.height), zap.Uint64("intrinsicGas", intrinsicGas), zap.Uint64("gas", nextAction.Gas()))
			countMintSkip("intrinsic_gas", nextAction)
			return true, true, nil, action.ErrIntrinsicGas, nil
		}
	}
	// checked again on the unfolded action, as the sanity checks above are
	if protocol.MustGetFeatureCtx(ctx).DisableBlobAndKZG && nextAction.HasBlob() {
		return ws.skipSunsetBlob(ctx, nextAction), false, nil, nil, nil
	}
	// a sender held back by the candidate cap below waits for the next block
	if sender := nextAction.SenderAddress(); sender != nil && ws.mintDeferred[sender.String()] {
		return false, false, nil, nil, nil
	}
	isFrameTx := nextAction.TxType() == action.FrameTxType
	var readErr error
	if isFrameTx {
		ws.mintFrameReadErr = &readErr
		defer func() { ws.mintFrameReadErr = nil }()
	}
	validationErr := ws.txValidator.ValidateWithState(ctx, nextAction)
	if readErr != nil {
		countMintSkip("frametx_state_read", nextAction)
		return true, false, nil, readErr, nil
	}

	if err := validationErr; err != nil {
		log.L().Debug("failed to ValidateWithState", zap.Uint64("height", ws.height), zap.Error(err))
		if !errors.Is(err, action.ErrNonceTooLow) {
			countMintSkip("validate", nextAction)
			return true, true, nil, err, nil
		}
		countMintSkip("nonce_too_low", nextAction)
		return false, false, nil, nil, nil
	}
	// after a candidate's owner or operator changed in this block, later
	// candidate actions, and the rest of their senders' actions, wait. This
	// comes before the protocol checks: a check that reads candidates can
	// refuse such an action only because of the change earlier in the block
	// (a former owner's second transfer), and a refusal there would evict
	// the sender's whole queue instead of holding it for the next block.
	if ws.mintOwnerOrOpChanged && isCandidateAction(nextAction.Action()) {
		if sender := nextAction.SenderAddress(); sender != nil {
			ws.mintDeferred[sender.String()] = true
		}
		return false, false, nil, nil, nil
	}
	actionCtx, err := withActionCtx(ctx, nextAction)
	if err == nil {
		for _, p := range reg.All() {
			if validator, ok := p.(protocol.ActionValidator); ok {
				if err = validator.Validate(actionCtx, nextAction.Envelope, ws); err != nil {
					break
				}
			}
		}
	}
	if readErr != nil {
		countMintSkip("frametx_state_read", nextAction)
		return true, false, nil, readErr, nil
	}

	if err != nil {
		log.L().Info("failed to validate tx", zap.Uint64("height", ws.height), zap.Error(err))
		countMintSkip("validate", nextAction)
		// without a sender there is nobody to evict
		return true, nextAction.SenderAddress() != nil, nil, err, nil
	}
	// a blob tx whose fee cap does not cover the parent block's blob price,
	// and the rest of its sender's actions, wait for a later block
	if len(nextAction.BlobHashes()) > 0 && protocol.MustGetFeatureCtx(ctx).EnableBlobTransaction {
		if price := protocol.CalcBlobFee(protocol.MustGetBlockchainCtx(ctx).Tip.ExcessBlobGas); nextAction.BlobGasFeeCap().Cmp(price) < 0 {
			countMintSkip("blob_fee_cap", nextAction)
			return true, false, nil, nil, nil
		}
	}
	// a same-block stake and unstake of a native bucket, and the rest of its
	// sender's actions, wait for a later block
	if reason, err := staking.MintSameBlockUnstakeRisk(ws, nextAction.SenderAddress(), nextAction.Action(), protocol.MustGetBlockCtx(ctx).BlockTimeStamp); err != nil {
		return true, false, nil, nil, errors.Wrap(err, "failed to check a staking action during mint")
	} else if reason != "" {
		countMintSkip(reason, nextAction)
		if sender := nextAction.SenderAddress(); sender != nil {
			ws.mintDeferred[sender.String()] = true
		}
		return false, false, nil, nil, nil
	}
	// Both the pool and the bundle mint path enforce the local policy and caps.
	// Block validation runs through process and is never affected by local policy.
	if nextAction.TxType() == action.FrameTxType {
		if err := evm.CheckFrameTxAdmissionPolicy(ctx, ws.frameTxAdmissionMode, ws, nextAction); err != nil {
			if errors.Is(err, action.ErrFrameTxStateChanged) {
				countMintSkip("frametx_state_read", nextAction)
				return true, false, nil, ws.frameMintReadError(err), nil
			}
			countMintSkip("frametx_policy", nextAction)
			return true, false, nil, nil, nil
		}
		ethTx, err := nextAction.ToEthTx()
		if err != nil {
			return true, true, nil, err, nil
		}
		ftx, ok := ethTx.FrameTxData()
		if !ok {
			return true, true, nil, action.ErrInvalidAct, nil
		}
		if err := evm.CheckFrameTxPrefixGasCaps(ftx); err != nil {
			countMintSkip("frametx_prefix_gas_cap", nextAction)
			return true, false, nil, nil, nil
		}
	}
	// An action that fails says nothing about the rest of the block, so it is
	// reverted to this snapshot and dropped on its own; runAction must not
	// reset the store snapshots before that, so the reset is deferred here.
	si := ws.Snapshot()
	if revertAllSnapshots {
		defer ws.store.ResetSnapshots()
	}
	// the evm mark only labels what the evm reports (see
	// evm.WithBlockProductionCtx); the staking mark leaves out contract
	// bucket events that delegate to an unregistered candidate
	mintCtx := staking.WithMintUnregisteredDelegateCheck(evm.WithBlockProductionCtx(actionCtx))
	var executionGas uint64
	var frameStarted bool
	if isFrameTx {
		mintCtx = evm.WithFrameTxMintGasObserver(mintCtx, func(gas uint64) {
			executionGas, frameStarted = gas, true
		})
	}
	receipt, err := ws.runActionDuringMint(mintCtx, nextAction, false)
	if readErr != nil && !errors.Is(err, action.ErrFrameTxStateChanged) {
		err = ws.frameMintReadError(err)
	}
	if err != nil && frameStarted {
		if _, metered := evm.FrameTxFailedPrefixGas(err); !metered {
			err = &evm.FrameTxPrefixFailureError{Err: err, GasUsed: executionGas}
		}
	}
	switch {
	case err == nil:
		if receipt.Status == uint64(iotextypes.ReceiptStatus_Success) && changesOwnerOrOperator(nextAction.Action()) {
			ws.mintOwnerOrOpChanged = true
		}
		return false, false, receipt, nil, nil
	case ctx.Err() != nil:
		// neither is the sender's fault, so it is not evicted
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return true, false, nil, nil, errors.Wrap(err, "mint cancelled while running an action")
		}
		// out of time: drop this action and seal what the draft holds, as
		// the mint loop does when the deadline passes between actions
		if rerr := ws.revertDuringMint(si); rerr != nil {
			return true, false, nil, nil, errors.Wrap(rerr, "failed to revert action at mint deadline")
		}
		countMintSkip("deadline", nextAction)
		return true, false, nil, err, errMintDeadline
	case isFrameTx && errors.Is(err, action.ErrFrameTxStateChanged):
		if rerr := ws.revertDuringMint(si); rerr != nil {
			return true, false, nil, err, errors.Wrap(rerr, "failed to revert FrameTx after local state read")
		}
		countMintSkip("frametx_state_read", nextAction)
		return true, false, nil, err, nil
	case errors.Cause(err) == action.ErrGasLimit:
		log.L().Info("runAction() failed due to gas limit", zap.Uint64("height", ws.height), zap.Error(err))
		countMintSkip("gas_limit", nextAction)
		return true, false, nil, nil, nil
	}
	nextActionHash, _ := nextAction.Hash()
	if ws.mintDrops < _mintDropLogLimit {
		log.L().Warn("dropping action that failed during mint", zap.Uint64("height", ws.height), log.Hex("action", nextActionHash[:]), zap.Error(err))
	}
	ws.mintDrops++
	if rerr := ws.revertDuringMint(si); rerr != nil {
		return true, true, nil, err, errors.Wrapf(rerr, "failed to revert action %x", nextActionHash)
	}
	reason := "run_failed"
	switch {
	case errors.Is(err, errMintActionPanic):
		reason = "panic"
	case errors.Is(err, staking.ErrMintUnregisteredDelegate):
		reason = "unregistered_delegate"
	}
	countMintSkip(reason, nextAction)
	return true, true, nil, err, nil
}

// skipSunsetBlob leaves selp, a blob-carrying action, out of a draft block
// once DisableBlobAndKZG is active, and returns whether the rest of its
// sender's actions have to be left out too. It never asks the caller to
// evict anything from the actpool: the pool's Reset evicts blobs against
// committed state, while evicting here would also drop the sender's valid
// later actions.
//
// At the fork boundary a proposer can mint H before H-1 is committed, so the
// pool can still hold a blob whose nonce H-1 already consumed. Such a blob is
// skipped on its own, as an action whose nonce is too low is, so that the
// sender's next action can still go into H. Any other blob holds back the
// rest of its sender's actions for this block, since none of them can run
// before it.
func (ws *workingSet) skipSunsetBlob(ctx context.Context, selp *action.SealedEnvelope) bool {
	sender := selp.SenderAddress()
	if sender == nil {
		countMintSkip("blob_disabled", selp)
		return true
	}
	acc, err := accountutil.AccountState(ctx, ws, sender)
	if err != nil {
		// cannot tell whether the nonce is consumed: hold the sender back
		log.L().Warn("failed to read the sender of a blob action during mint", zap.Uint64("height", ws.height), zap.Stringer("sender", sender), zap.Error(err))
		countMintSkip("blob_disabled", selp)
		return true
	}
	pendingNonce := acc.PendingNonce()
	if protocol.MustGetFeatureCtx(ctx).UseZeroNonceForFreshAccount {
		pendingNonce = acc.PendingNonceConsideringFreshAccount()
	}
	if selp.Nonce() < pendingNonce {
		countMintSkip("blob_disabled_consumed", selp)
		return false
	}
	countMintSkip("blob_disabled", selp)
	return true
}

// _emptyCodeHash is the code hash an account keeps once its code is removed
var _emptyCodeHash = hash.Hash256b(nil)

// mintHoldBackReason returns why the mint holds selp back from the draft
// without running it, or "" if it can run it. The mint holds back
//   - SetCode (type 4) txs, and
//   - actions whose sender already has code, i.e. an EIP-7702 delegation, in
//     the draft's state.
//
// Both are known before the action runs, so nothing needs to be run and
// reverted. Since SetCode txs are held back, the draft's state never gains a
// delegation the chain did not already have. Block validation is unchanged:
// blocks that include such actions stay valid.
func (ws *workingSet) mintHoldBackReason(ctx context.Context, selp *action.SealedEnvelope) string {
	if ws.noMintHoldBack {
		return ""
	}
	if selp.TxType() == action.FrameTxType {
		if fCtx, ok := protocol.GetFeatureCtx(ctx); ok && fCtx.EnableHegotaPQ {
			return ""
		}
	}
	if selp.TxType() == action.SetCodeTxType || len(selp.Envelope.SetCodeAuthorizations()) > 0 {
		return "setcode_tx"
	}
	sender := selp.SenderAddress()
	if sender == nil {
		return ""
	}
	acc, err := accountutil.AccountState(ctx, ws, sender)
	if err != nil {
		// cannot tell: hold it back
		log.L().Warn("failed to read the sender of an action during mint", zap.Uint64("height", ws.height), zap.Stringer("sender", sender), zap.Error(err))
		return "delegated_sender"
	}
	// an account whose delegation was cleared keeps the empty code hash,
	// and has no code to run
	if len(acc.CodeHash) > 0 && !bytes.Equal(acc.CodeHash, _emptyCodeHash[:]) {
		return "delegated_sender"
	}
	return ""
}

// bundleMintHoldBackReason is mintHoldBackReason for a bundle: it returns the
// reason for the first action the mint holds back, or "". It checks every
// action against the draft's state before the bundle: an earlier action of
// the bundle could only give a later sender code by being a SetCode tx,
// which is held back itself.
func (ws *workingSet) bundleMintHoldBackReason(ctx context.Context, bundle *action.Bundle) string {
	reason := ""
	_ = bundle.ForEach(func(selp *action.SealedEnvelope) error {
		reason = ws.mintHoldBackReason(ctx, selp)
		if reason != "" {
			return errBundleHeldBack
		}
		return nil
	})
	return reason
}

func (ws *workingSet) bundleFrameTxPolicyRejected(ctx context.Context, bundle *action.Bundle) bool {
	if ws.frameTxAdmissionMode == "" || ws.frameTxAdmissionMode == evm.FrameTxAdmissionModeAll {
		return false
	}
	rejected := false
	_ = bundle.ForEach(func(selp *action.SealedEnvelope) error {
		if selp.TxType() != action.FrameTxType {
			return nil
		}
		if err := evm.CheckFrameTxAdmissionPolicy(ctx, ws.frameTxAdmissionMode, ws, selp); err != nil {
			rejected = true
			return errBundleHeldBack
		}
		return nil
	})
	return rejected
}

// countMintSkip counts an action left out of a draft block.
func countMintSkip(reason string, selp *action.SealedEnvelope) {
	actType := "unknown"
	if act := selp.Envelope.Action(); act != nil {
		t := reflect.TypeOf(act)
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		actType = t.Name()
	}
	_mintSkipMtc.WithLabelValues(reason, actType).Inc()
}

// revertDuringMint reverts the working set to snapshot si after an action
// failed. The draft can only be kept if the revert succeeds, so a panic in
// the revert is returned as an error and the caller abandons the draft.
func (ws *workingSet) revertDuringMint(si int) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Errorf("recovered from panic while reverting snapshot %d: %v", si, r)
		}
	}()
	if err := ws.Revert(si); err != nil {
		return errors.Wrapf(err, "failed to revert snapshot %d", si)
	}
	return nil
}

// isCandidateAction reports whether act manages a candidate (not a bucket)
func isCandidateAction(act action.Action) bool {
	switch act.(type) {
	case *action.CandidateRegister, *action.CandidateUpdate, *action.CandidateTransferOwnership,
		*action.CandidateActivate, *action.CandidateDeactivate,
		*action.SetVoterRewardOptIn:
		return true
	}
	return false
}

// changesOwnerOrOperator reports whether act, if successful, may change a
// candidate's owner or operator (an unchanged operator also counts)
func changesOwnerOrOperator(act action.Action) bool {
	switch act := act.(type) {
	case *action.CandidateTransferOwnership:
		return true
	case *action.CandidateUpdate:
		return act.OperatorAddress() != nil
	}
	return false
}

// runActionDuringMint runs a single action while assembling a draft block, recovering from
// any panic raised in the process. A panic here otherwise unwinds past this whole draft (caught
// only by the mint goroutine's recover in blockpreparer.go) and, unlike a normal error return,
// skips the caller's sender-eviction logic — so the same poison action would be picked again on
// every subsequent mint attempt, stalling block production. Converting the panic into an
// ordinary error lets validateAndRun revert and drop the action and evict its sender, and the
// draft carries on without it.
func (ws *workingSet) runActionDuringMint(ctx context.Context, selp *action.SealedEnvelope, revertAllSnapshots bool) (receipt *action.Receipt, err error) {
	defer func() {
		if r := recover(); r != nil {
			if readErr := ws.frameMintReadError(nil); readErr != nil {
				receipt, err = nil, readErr
				return
			}
			_mintActionPanicMtc.Inc()
			actHash, hashErr := selp.Hash()
			if hashErr != nil {
				log.L().Error("failed to get action hash after recovering from mint-time panic", zap.Error(hashErr))
			}
			if ws.mintDrops < _mintDropLogLimit {
				log.L().Error("recovered from panic while running action during mint; sender will be evicted from the pool",
					log.Hex("action", actHash[:]),
					zap.Any("panic", r),
					zap.String("stack", string(debug.Stack())))
			}
			receipt = nil
			err = errors.Wrapf(errMintActionPanic, "%x: %v", actHash, r)
		}
	}()
	return ws.runActionWithReceiptCheck(ctx, selp, revertAllSnapshots, func(receipt *action.Receipt) error {
		// Check before FinalizeTx clears the revert journal so validateAndRun
		// can roll back an unserializable receipt with revertDuringMint.
		if _, err := receipt.Serialize(); err != nil {
			return errors.Wrap(err, "failed to serialize receipt during mint")
		}
		return nil
	})
}

func (ws *workingSet) generateSignedSystemActions(ctx context.Context, sign func(elp action.Envelope) (*action.SealedEnvelope, error)) ([]*action.SealedEnvelope, error) {
	unsignedSystemActions, err := ws.generateSystemActions(ctx)
	if err != nil {
		return nil, err
	}
	postSystemActions := make([]*action.SealedEnvelope, len(unsignedSystemActions))
	for i, elp := range unsignedSystemActions {
		selp, err := sign(elp)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to sign %+v", elp.Action())
		}
		postSystemActions[i] = selp
	}
	return postSystemActions, nil
}

func updateReceiptIndex(receipts []*action.Receipt) {
	var txIndex, logIndex uint32
	for _, r := range receipts {
		logIndex = r.UpdateIndex(txIndex, logIndex)
		txIndex++
	}
}

func (ws *workingSet) ValidateBlock(ctx context.Context, blk *block.Block) (err error) {
	// A proposed block is untrusted input. Recover any panic raised while
	// processing its actions and reject the block instead of letting the panic
	// kill the process — a single malformed action must not take a validating
	// node down. The working set is discarded by the caller on error, so no
	// partial state leaks, and no committed state changes (such a block could
	// never validate successfully either way), so this needs no fork gate. The
	// commit/PutBlock path (trusted data) intentionally stays fatal elsewhere.
	defer func() {
		if r := recover(); r != nil {
			_validateBlockPanicMtc.Inc()
			err = errors.Errorf("recovered from panic while validating block at height %d: %v", blk.Height(), r)
			log.L().Error("recovered from panic while validating block; block rejected, process kept alive",
				zap.Uint64("height", blk.Height()),
				zap.Any("panic", r),
				zap.String("stack", string(debug.Stack())))
		}
	}()
	fCtx := protocol.MustGetFeatureCtx(ctx)
	if fCtx.DisableBlobAndKZG {
		if blk.HasBlob() {
			return errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled")
		}
		for _, selp := range blk.Actions {
			if selp.HasBlob() {
				return errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled")
			}
		}
		if blk.BlobGasUsed() != 0 || blk.ExcessBlobGas() != 0 {
			return errors.Errorf("blob gas fields must be zero after blob sunset: blobGasUsed %d, excessBlobGas %d", blk.BlobGasUsed(), blk.ExcessBlobGas())
		}
	}
	if fCtx.SkipSystemActionNonce {
		if err := ws.validateNonceSkipSystemAction(ctx, blk); err != nil {
			return errors.Wrap(err, "failed to validate nonce")
		}
	} else {
		if err := ws.validateNonce(ctx, blk); err != nil {
			return errors.Wrap(err, "failed to validate nonce")
		}
	}
	if fCtx.ValidateSystemAction {
		if err := ws.validateSystemActionLayout(ctx, blk.RunnableActions().Actions()); err != nil {
			return err
		}
	}

	if fCtx.EnableDynamicFeeTx {
		bcCtx := protocol.MustGetBlockchainCtx(ctx)
		if err := protocol.VerifyEIP1559Header(
			genesis.MustExtractGenesisContext(ctx).Blockchain, &bcCtx.Tip, &blk.Header); err != nil {
			return err
		}
	}
	if fCtx.EnableBlobTransaction {
		blobCnt := uint64(0)
		blobLimit := uint64(action.MaxBlobGasPerBlock / params.BlobTxBlobGasPerBlob)
		for _, selp := range blk.Actions {
			blobCnt += uint64(len(selp.BlobHashes()))
			if blobCnt > blobLimit {
				return errors.New("too many blob transactions in a block")
			}
		}
		bcCtx := protocol.MustGetBlockchainCtx(ctx)
		if err := protocol.VerifyEIP4844Header(&bcCtx.Tip, &blk.Header); err != nil {
			return err
		}
	}
	if err := ws.Process(ctx, blk.RunnableActions().Actions()); err != nil {
		log.L().Error("Failed to update state.", zap.Uint64("height", ws.height), zap.Error(err))
		return err
	}
	fwCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	if !fwCtx.CandCenterHasAlias(blk.Height()) {
		if err := ws.views.Commit(ctx, ws); err != nil {
			return err
		}
	}

	digest, err := ws.digest()
	if err != nil {
		return err
	}
	if !blk.VerifyDeltaStateDigest(digest) {
		ws.dumpWriteQueue(blk.Height())
		return errors.Wrapf(block.ErrDeltaStateMismatch, "digest in block '%x' vs digest in workingset '%x' at height %d", blk.DeltaStateDigest(), digest, blk.Height())
	}
	receiptRoot := calculateReceiptRoot(ws.receipts)
	if !blk.VerifyReceiptRoot(receiptRoot) {
		return errors.Wrapf(block.ErrReceiptRootMismatch, "receipt root in block '%x' vs receipt root in workingset '%x'", blk.ReceiptRoot(), receiptRoot)
	}
	// The proposer derives the header's gasUsed/blobGasUsed from its own
	// receipts in CreateBuilder; re-derive them here from the receipts this
	// node produced and reject a header that disagrees. Each field is checked
	// only when the feature that makes the proposer set it is active, so the
	// validator never demands a value the proposer never wrote.
	if fCtx.ValidateHeaderGasUsed {
		if fCtx.EnableDynamicFeeTx {
			gasUsed := calculateGasUsed(ws.receipts)
			if !blk.VerifyGasUsed(gasUsed) {
				return errors.Wrapf(block.ErrGasUsedMismatch, "gas used in block %d vs gas used in workingset %d at height %d", blk.GasUsed(), gasUsed, blk.Height())
			}
		}
		if fCtx.EnableBlobTransaction {
			blobGasUsed := calculateBlobGasUsed(ws.receipts)
			if !blk.VerifyBlobGasUsed(blobGasUsed) {
				return errors.Wrapf(block.ErrBlobGasUsedMismatch, "blob gas used in block %d vs blob gas used in workingset %d at height %d", blk.BlobGasUsed(), blobGasUsed, blk.Height())
			}
		}
	}

	return nil
}

func (ws *workingSet) CreateBuilder(
	ctx context.Context,
	ap actpool.ActPool,
	sign func(elp action.Envelope) (*action.SealedEnvelope, error),
	allowedBlockGasResidue uint64,
) (*block.Builder, error) {
	actions, err := ws.pickAndRunActions(ctx, ap, sign, allowedBlockGasResidue)
	if err != nil {
		return nil, err
	}
	if err := ws.views.Commit(ctx, ws); err != nil {
		return nil, err
	}

	var (
		blkCtx = protocol.MustGetBlockCtx(ctx)
		bcCtx  = protocol.MustGetBlockchainCtx(ctx)
		fCtx   = protocol.MustGetFeatureCtx(ctx)
	)
	digest, err := ws.digest()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get digest")
	}

	ra := block.NewRunnableActionsBuilder().
		AddActions(actions...).
		Build()
	blkBuilder := block.NewBuilder(ra).
		SetHeight(blkCtx.BlockHeight).
		SetTimestamp(blkCtx.BlockTimeStamp).
		SetPrevBlockHash(bcCtx.Tip.Hash).
		SetDeltaStateDigest(digest).
		SetReceipts(ws.receipts).
		SetReceiptRoot(calculateReceiptRoot(ws.receipts)).
		SetLogsBloom(calculateLogsBloom(ctx, ws.receipts))
	if fCtx.EnableDynamicFeeTx {
		blkBuilder.SetGasUsed(calculateGasUsed(ws.receipts))
		blkBuilder.SetBaseFee(blkCtx.BaseFee)
	}
	if fCtx.EnableBlobTransaction {
		blkBuilder.SetBlobGasUsed(calculateBlobGasUsed(ws.receipts))
		blkBuilder.SetExcessBlobGas(blkCtx.ExcessBlobGas)
	}
	return blkBuilder, nil
}

func (ws *workingSet) NewWorkingSet(ctx context.Context) (*workingSet, error) {
	if !ws.finalized {
		return nil, errors.New("workingset has not been finalized yet")
	}
	kvStore := ws.store.KVStore()
	if kvStore == nil {
		return nil, errors.Errorf("KVStore() not supported in %T", ws.store)
	}
	store, err := ws.workingSetStoreFactory.CreateWorkingSetStore(ctx, ws.height+1, kvStore)
	if err != nil {
		return nil, err
	}
	views := ws.views.Fork()
	next := newWorkingSet(ws.height+1, views, store, ws.workingSetStoreFactory)
	next.frameTxAdmissionMode = ws.frameTxAdmissionMode
	return next, nil
}

// Close releases a working set owned by its caller.
func (ws *workingSet) Close() {
	ws.lifecycle.Lock()
	defer ws.lifecycle.Unlock()
	if !ws.lifecycle.closed {
		ws.lifecycle.closed = true
		ws.store.Close()
	}
}

// pin retains a cached working set while it is in use.
func (ws *workingSet) pin() bool {
	ws.lifecycle.Lock()
	defer ws.lifecycle.Unlock()
	if ws.lifecycle.evicted || ws.lifecycle.closed {
		return false
	}
	ws.lifecycle.pins++
	return true
}

func (ws *workingSet) unpin() {
	ws.lifecycle.Lock()
	defer ws.lifecycle.Unlock()
	ws.lifecycle.pins--
	ws.closeIfEvicted()
}

func (ws *workingSet) evict() {
	ws.lifecycle.Lock()
	defer ws.lifecycle.Unlock()
	ws.lifecycle.evicted = true
	ws.closeIfEvicted()
}

// closeIfEvicted requires the lifecycle lock.
func (ws *workingSet) closeIfEvicted() {
	if ws.lifecycle.evicted && ws.lifecycle.pins == 0 && !ws.lifecycle.closed {
		ws.lifecycle.closed = true
		ws.store.Close()
	}
}

func (ws *workingSet) Erigon() (*erigonstate.IntraBlockState, bool) {
	switch st := ws.store.(type) {
	case *workingSetStoreWithSecondary:
		if wss, ok := st.writerSecondary.(*erigonstore.ErigonWorkingSetStore); ok {
			return wss.IntraBlockState(), false
		}
		return nil, false
	case *erigonWorkingSetStoreForSimulate:
		return st.IntraBlockState(), true
	default:
		return nil, false
	}
}

func (ws *workingSet) matchStore(cfg *protocol.StateConfig) (workingSetStore, error) {
	store := ws.store
	if cfg.ErigonStoreOnly {
		erigonStore, err := store.ErigonStore()
		if err != nil {
			return nil, err
		}
		store = erigonStore.(workingSetStore)
	}
	return store, nil
}

func (ws *workingSet) matchStoreWrites(store workingSetStore) []workingSetStore {
	if ss, ok := store.(*workingSetStoreWithSecondary); ok {
		return []workingSetStore{ss.writer, ss.writerSecondary}
	}
	return []workingSetStore{store}
}

func (ws *workingSet) matchStoreKey(store workingSetStore, cfg *protocol.StateConfig) ([]byte, error) {
	if len(cfg.ErigonStoreKey) == 0 {
		return cfg.Key, nil
	}
	switch store.(type) {
	case *erigonWorkingSetStoreForSimulate, *erigonstore.ErigonWorkingSetStore:
		return cfg.ErigonStoreKey, nil
	case *stateDBWorkingSetStore, *workingSetStoreWithSecondary:
		return cfg.Key, nil
	default:
		return nil, errors.Errorf("unsupported store type %T", store)
	}
}
