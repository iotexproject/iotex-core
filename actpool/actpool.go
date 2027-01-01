// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/iotexproject/go-pkgs/cache/ttl"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/prometheustimer"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
	"github.com/iotexproject/iotex-core/v2/state"
)

const (
	// TODO: move to config
	_numWorker = 16

	// _frameTxStrikeDecayBlocks is the number of quiet blocks after which an
	// entity's mint-time FrameTx verification failure strike counter decays by 1.
	_frameTxStrikeDecayBlocks = uint64(16)

	// _maxFrameTxStrikeEntries bounds the size of frameEntityStrikes so Sybil
	// senders cannot grow the strike table without bound.
	_maxFrameTxStrikeEntries = 1024
)

type frameEntityStrike struct {
	strikes        uint64
	lastFailHeight uint64
	cooldownUntil  uint64
}

var (
	_actpoolMtc = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "iotex_actpool_rejection_metrics",
		Help: "actpool metrics.",
	}, []string{"type"})
	// ErrGasTooHigh indicates that an action exceeds a gas limit
	ErrGasTooHigh = errors.New("action gas is too high")
)

func init() {
	prometheus.MustRegister(_actpoolMtc)
}

// ActPool is the interface of actpool
type ActPool interface {
	action.SealedEnvelopeValidator
	lifecycle.StartStopper
	// Reset resets actpool state
	Reset()
	// PendingActionMap returns an action map with all accepted actions
	PendingActionMap() map[string][]*action.SealedEnvelope
	// Add adds an action into the pool after passing validation
	Add(ctx context.Context, act *action.SealedEnvelope) error
	// GetPendingNonce returns pending nonce in pool given an account address
	GetPendingNonce(addr string) (uint64, error)
	// GetUnconfirmedActs returns unconfirmed actions in pool given an account address
	GetUnconfirmedActs(addr string) []*action.SealedEnvelope
	// GetActionByHash returns the pending action in pool given action's hash
	GetActionByHash(hash hash.Hash256) (*action.SealedEnvelope, error)
	// GetSize returns the act pool size
	GetSize() uint64
	// GetCapacity returns the act pool capacity
	GetCapacity() uint64
	// GetGasSize returns the act pool gas size
	GetGasSize() uint64
	// GetGasCapacity returns the act pool gas capacity
	GetGasCapacity() uint64
	// DeleteAction deletes an invalid action from pool
	DeleteAction(address.Address)
	// ReceiveBlock will be called when a new block is committed
	ReceiveBlock(*block.Block) error
	// BundlePool returns a BundlePool instance
	BundlePool() *BundlePool

	AddActionEnvelopeValidators(...action.SealedEnvelopeValidator)
	AddSubscriber(sub Subscriber)
}

// Subscriber is the interface for actpool subscriber
type Subscriber interface {
	OnAdded(context.Context, *action.SealedEnvelope)
	OnRemoved(*action.SealedEnvelope)
}

// SortedActions is a slice of actions that implements sort.Interface to sort by Value.
type SortedActions []*action.SealedEnvelope

func (p SortedActions) Swap(i, j int)      { p[i], p[j] = p[j], p[i] }
func (p SortedActions) Len() int           { return len(p) }
func (p SortedActions) Less(i, j int) bool { return p[i].Nonce() < p[j].Nonce() }

// Option sets action pool construction parameter
type Option func(pool *actPool) error

// frameTxAdmissionEvaluator runs prefix-only EIP-8141 PROOF+VERIFY checks and
// returns the exact authenticated gas payer and maxCost escrow.
type frameTxAdmissionEvaluator interface {
	EvaluateFrameTx(ctx context.Context, selp *action.SealedEnvelope) (payer address.Address, maxCost *big.Int, err error)
}

// frameTxReadSetEvaluator is optionally implemented by frameTxAdmissionEvaluator
// to also report every account whose state was read during the PROOF+VERIFY prefix.
type frameTxReadSetEvaluator interface {
	EvaluateFrameTxWithReads(ctx context.Context, selp *action.SealedEnvelope) (payer address.Address, maxCost *big.Int, readAccounts []address.Address, err error)
}

// frameTxSnapshotEvaluator is optionally implemented by frameTxAdmissionEvaluator
// to capture watched-account fingerprints from the exact same read-only WorkingSet
// used to execute the PROOF+VERIFY prefix, along with block-dependency metadata.
type frameTxSnapshotEvaluator interface {
	EvaluateFrameTxWithSnapshot(
		ctx context.Context,
		selp *action.SealedEnvelope,
		onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool),
	) (payer address.Address, maxCost *big.Int, err error)
}

// frameTxDetailedSnapshotEvaluator extends frameTxSnapshotEvaluator with the
// state-dependent maxGas computed by ExecuteFramePrefix for baseFee rechecks.
type frameTxDetailedSnapshotEvaluator interface {
	EvaluateFrameTxWithDetailedSnapshot(
		ctx context.Context,
		selp *action.SealedEnvelope,
		onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool, maxGas uint64),
	) (payer address.Address, maxCost *big.Int, err error)
}

// frameTxFullSnapshotEvaluator extends frameTxDetailedSnapshotEvaluator with
// the third-party ecrecover (0x01) signer addresses read during prefix execution.
type frameTxFullSnapshotEvaluator interface {
	EvaluateFrameTxWithFullSnapshot(
		ctx context.Context,
		selp *action.SealedEnvelope,
		onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, ecrecoverSigners []address.Address, blockDep bool, maxGas uint64),
	) (payer address.Address, maxCost *big.Int, err error)
}

// frameTxParentStateChecker re-evaluates a FrameTx prefix directly against the
// committed parent state (bypassing gossip cache) so mint-time payer VERIFY
// failures caused by in-block sender-associated state mutations are attributed
// to the sender rather than the paymaster.
type frameTxParentStateChecker interface {
	VerifyFrameTxPrefixFresh(ctx context.Context, selp *action.SealedEnvelope) error
}

// frameTxParentStateCheckerWithGas is an optional extension of
// frameTxParentStateChecker that also reports the actual EVM prefix gas
// consumed by the parent-state replay so block building counts replay work
// against the per-block failed-prefix gas budget.
type frameTxParentStateCheckerWithGas interface {
	VerifyFrameTxPrefixFreshWithGas(ctx context.Context, selp *action.SealedEnvelope) (uint64, error)
}

type accountStateFingerprint struct {
	nonce    uint64
	balance  *big.Int
	root     hash.Hash256
	codeHash []byte
}

func (f accountStateFingerprint) equal(other accountStateFingerprint) bool {
	if f.nonce != other.nonce || f.root != other.root || !bytes.Equal(f.codeHash, other.codeHash) {
		return false
	}
	if f.balance == nil && other.balance == nil {
		return true
	}
	if f.balance == nil || other.balance == nil {
		return false
	}
	return f.balance.Cmp(other.balance) == 0
}

func snapshotAccountFingerprint(ctx context.Context, sf protocol.StateReader, addr address.Address) (accountStateFingerprint, bool) {
	if sf == nil || addr == nil {
		return accountStateFingerprint{}, false
	}
	acc, err := accountutil.AccountState(ctx, sf, addr)
	if err != nil || acc == nil {
		return accountStateFingerprint{}, false
	}
	return fingerprintAccount(acc), true
}

func fingerprintAccount(acc *state.Account) accountStateFingerprint {
	var bal *big.Int
	if acc.Balance != nil {
		bal = new(big.Int).Set(acc.Balance)
	}
	var ch []byte
	if len(acc.CodeHash) > 0 {
		ch = bytes.Clone(acc.CodeHash)
	}
	return accountStateFingerprint{
		nonce:    acc.PendingNonce(),
		balance:  bal,
		root:     acc.Root,
		codeHash: ch,
	}
}

type frameEvalResult struct {
	payer            string
	maxCost          *big.Int
	maxGas           uint64
	external         bool
	watched          map[string]accountStateFingerprint
	ecrecoverSigners []string
	blockDep         bool
	validatedHeight  uint64
}

// actPool implements ActPool interface
type actPool struct {
	cfg            Config
	g              genesis.Genesis
	sf             protocol.StateReader
	bundlePool     *BundlePool
	accountDesActs *destinationMap
	allActions     *ttl.Cache
	// gasMu serializes trackAction/untrackAction, so allActions, gasByHash
	// and gasInPool change together. gasByHash keeps the intrinsic gas that
	// was counted when an action entered the pool: removal subtracts that
	// value instead of recomputing it from an envelope that may have changed.
	resetMu               sync.Mutex
	frameResetApply       sync.RWMutex
	resetGeneration       atomic.Uint64
	frameResetRequests    chan struct{}
	frameResetCancel      context.CancelFunc
	frameResetDone        chan struct{}
	frameTxParent         func() (protocol.TipInfo, error)
	frameTxStateHeight    func() (uint64, bool)
	gasMu                 sync.Mutex
	gasByHash             map[hash.Hash256]uint64
	gasInPool             uint64 // written under gasMu, read atomically
	framePayerByHash      map[hash.Hash256]framePayerReservation
	framePayerSpent       map[string]*big.Int
	framePayerExecCount   map[string]int
	framePayerGappedCount map[string]int
	gappedFrameCount      int
	externalSponsorSpent  map[string]*big.Int
	frameEntityStrikes    map[string]frameEntityStrike
	nextBaseFee           func() *big.Int
	lastBaseFee           *big.Int
	frameEval             frameTxAdmissionEvaluator
	frameTxAdmissionMode  evm.FrameTxAdmissionMode
	isBlackListed         func(addr string, height uint64) bool
	// actionEnvelopeValidators are the validators that are used in both actpool.Add and actpool.Validate
	// TODO: can combine with privateValidators after NOT use actpool to call generic_validator in block validate
	actionEnvelopeValidators []action.SealedEnvelopeValidator
	// privateValidators are the validators that are only used in actpool.Add
	// they are not used in actpool.Validate
	privateValidators []action.SealedEnvelopeValidator
	// bundleValidators are the admission validators that also check the
	// actions of a bundle on bundle pool ingress, ahead of actpool.Validate
	bundleValidators []action.SealedEnvelopeValidator
	timerFactory     *prometheustimer.TimerFactory
	jobQueue         []chan workerJob
	worker           []*queueWorker
	subs             []Subscriber
	store            *actionStore // store is the persistent cache for actpool
	// blobValidator serializes final admission across workers and tracks blob usage
	blobValidator *blobValidator
}

// NewActPool constructs a new actpool
func NewActPool(g genesis.Genesis, sf protocol.StateReader, cfg Config, opts ...Option) (ActPool, error) {
	if sf == nil {
		return nil, errors.New("Try to attach a nil state reader")
	}
	frameTxMode, err := cfg.ParseFrameTxAdmissionMode()
	if err != nil {
		return nil, err
	}

	if cfg.MaxNumBlobsPerPool == 0 {
		cfg.MaxNumBlobsPerPool = DefaultConfig.MaxNumBlobsPerPool
	}

	actsMap, _ := ttl.NewCache()
	ap := &actPool{
		cfg:                   cfg,
		g:                     g,
		sf:                    sf,
		frameTxAdmissionMode:  frameTxMode,
		isBlackListed:         cfg.IsBlackListedFunc(g.ZanzibarBlockHeight),
		accountDesActs:        &destinationMap{acts: make(map[string]map[hash.Hash256]*action.SealedEnvelope)},
		allActions:            actsMap,
		gasByHash:             make(map[hash.Hash256]uint64),
		framePayerByHash:      make(map[hash.Hash256]framePayerReservation),
		framePayerSpent:       make(map[string]*big.Int),
		framePayerExecCount:   make(map[string]int),
		framePayerGappedCount: make(map[string]int),
		externalSponsorSpent:  make(map[string]*big.Int),
		frameEntityStrikes:    make(map[string]frameEntityStrike),
		jobQueue:              make([]chan workerJob, _numWorker),
		worker:                make([]*queueWorker, _numWorker),
	}
	if observer, ok := sf.(interface{ TryFrameTxStateHeight() (uint64, bool) }); ok {
		ap.frameTxStateHeight = observer.TryFrameTxStateHeight
	}
	for _, opt := range opts {
		if err := opt(ap); err != nil {
			return nil, err
		}
	}
	if ap.frameTxParent != nil {
		ap.frameResetRequests = make(chan struct{}, 1)
	}
	// init validators
	ap.blobValidator = newBlobValidator(cfg.MaxNumBlobsPerAcct, cfg.MaxNumBlobsPerPool)
	ap.privateValidators = append(ap.privateValidators, ap.blobValidator)
	ap.AddSubscriber(ap.blobValidator)
	if ap.bundlePool != nil {
		ap.bundlePool.SetValidator(ap.validateBundleAction)
	}

	timerFactory, err := prometheustimer.New(
		"iotex_action_pool_perf",
		"Performance of action pool",
		[]string{"type"},
		[]string{"default"},
	)
	if err != nil {
		return nil, err
	}
	ap.timerFactory = timerFactory
	// TODO: move to Start
	for i := 0; i < _numWorker; i++ {
		ap.jobQueue[i] = make(chan workerJob, ap.cfg.WorkerBufferSize)
		ap.worker[i] = newQueueWorker(ap, ap.jobQueue[i])
		if err := ap.worker[i].Start(); err != nil {
			return nil, err
		}
	}
	return ap, nil
}

func (ap *actPool) Start(ctx context.Context) (startErr error) {
	defer func() {
		if startErr == nil && ap.frameResetRequests != nil {
			revalidateCtx, cancel := context.WithCancel(context.Background())
			ap.frameResetCancel = cancel
			ap.frameResetDone = make(chan struct{})
			go ap.runFrameTxRevalidation(revalidateCtx)
		}
	}()
	if ap.store == nil {
		return nil
	}
	ctx = ap.context(ctx)
	// open action store and load all actions
	blobs := make(SortedActions, 0)
	err := ap.store.Open(func(selp *action.SealedEnvelope) error {
		if selp.HasBlob() {
			blobs = append(blobs, selp)
			return nil
		}
		return ap.add(ctx, selp)
	})
	if err != nil {
		return err
	}
	// The local rejectBlobTx policy drops cached blob txs at any height. After
	// the blob sunset they are dropped below regardless of the policy.
	if ap.cfg.RejectBlobTx {
		for _, selp := range blobs {
			h, err := selp.Hash()
			if err != nil {
				log.L().Warn("Failed to hash rejected blob action from store", zap.Error(err))
				continue
			}
			if err := ap.store.Delete(h); err != nil {
				log.L().Warn("Failed to delete rejected blob action from store", zap.Error(err), log.Hex("hash", h[:]))
			}
		}
		return nil
	}
	// add blob txs to actpool in nonce order
	sort.Sort(blobs)
	for _, selp := range blobs {
		if protocol.MustGetFeatureCtx(ctx).DisableBlobAndKZG && selp.HasBlob() {
			// Open holds the store lock during callbacks; delete only after it returns.
			h, err := selp.Hash()
			if err != nil {
				return err
			}
			if err := ap.store.Delete(h); err != nil {
				return err
			}
			continue
		}
		if err := ap.add(ctx, selp); err != nil {
			log.L().Info("Failed to load action from store", zap.Error(err))
			hash, err := selp.Hash()
			if err != nil {
				log.L().Warn("Failed to hash rejected action from store", zap.Error(err))
				continue
			}
			if err := ap.store.Delete(hash); err != nil {
				log.L().Warn("Failed to delete action from store", zap.Error(err), log.Hex("hash", hash[:]))
			}
		}
	}
	return nil
}

func (ap *actPool) Stop(ctx context.Context) error {
	if ap.frameResetCancel != nil {
		ap.frameResetCancel()
		// Join mutations that already started. Reads through the legacy
		// state/parent interfaces may still be blocked. The single retry
		// loop drains its current cohort without applying it after cancel.
		ap.frameResetApply.Lock()
		ap.frameResetApply.Unlock()
	}
	for i := 0; i < _numWorker; i++ {
		if err := ap.worker[i].Stop(); err != nil {
			return err
		}
	}
	if ap.store != nil {
		return ap.store.Close()
	}
	return nil
}

func (ap *actPool) AddActionEnvelopeValidators(fs ...action.SealedEnvelopeValidator) {
	ap.actionEnvelopeValidators = append(ap.actionEnvelopeValidators, fs...)
}

// Reset resets actpool state
// Step I: remove all the actions in actpool that have already been committed to block
// Step II: update pending balance of each account if it still exists in pool
// Step III: update queue's status in each account and remove invalid actions following queue's update
// Specifically, first reset the pending nonce based on confirmed nonce in order to prevent omitting reevaluation of
// unconfirmed but pending actions in pool after update of pending balance
// Then starting from the current confirmed nonce, iteratively update pending nonce if nonces are consecutive and pending
// balance is sufficient, and remove all the subsequent actions once the pending balance becomes insufficient
func (ap *actPool) Reset() {
	ap.reset()
}

// FrameTxRelayPoolVersion rejects checks that overlap the ordinary queue reset.
// FrameTx revalidation runs separately and relay always reads the current slot.
func (ap *actPool) FrameTxRelayPoolVersion() (uint64, bool) {
	generation := ap.resetGeneration.Load()
	return generation, generation%2 == 0 && (ap.frameTxParent == nil || ap.frameTxStateHeight != nil)
}

type frameTxGenerationKey struct{}

func (ap *actPool) tracksFrameTxParent() bool {
	return ap.frameTxParent != nil || ap.frameTxStateHeight != nil
}

func (ap *actPool) frameTxContext(ctx context.Context) (context.Context, error) {
	if err := ctx.Err(); err != nil {
		return ctx, err
	}
	generation := ap.resetGeneration.Load()
	if generation%2 != 0 || (ap.frameTxParent != nil && ap.frameTxStateHeight == nil) {
		return ctx, action.ErrFrameTxStateChanged
	}
	bc, _ := protocol.GetBlockchainCtx(ctx)
	expected := bc.Tip
	var baseFee *big.Int
	if ap.frameTxParent == nil {
		height, err := ap.sf.Height()
		if err != nil {
			return ctx, err
		}
		bc.Tip.Height = height
		if ap.nextBaseFee != nil {
			baseFee = ap.nextBaseFee()
		}
	} else {
		parent, err := ap.frameTxParent()
		if err != nil {
			return ctx, err
		}
		bc.Tip = parent
		if parent.Height+1 == ap.g.VanuatuBlockHeight {
			baseFee = new(big.Int).SetUint64(action.InitialBaseFee)
		} else if parent.Height+1 > ap.g.VanuatuBlockHeight {
			if parent.BaseFee == nil {
				return ctx, action.ErrFrameTxStateChanged
			}
			baseFee = protocol.CalcBaseFee(ap.g.Blockchain, &parent)
		}
	}
	if expected.Hash != hash.ZeroHash256 && (expected.Hash != bc.Tip.Hash || expected.Height != bc.Tip.Height) {
		return ctx, action.ErrFrameTxStateChanged
	}
	if err := ctx.Err(); err != nil {
		return ctx, err
	}
	if generation != ap.resetGeneration.Load() {
		return ctx, action.ErrFrameTxStateChanged
	}
	ctx = context.WithValue(ctx, frameTxGenerationKey{}, generation)
	ctx = protocol.WithBlockchainCtx(genesis.WithGenesisContext(ctx, ap.g), bc)
	return protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight: bc.Tip.Height + 1, BaseFee: baseFee,
	})), nil
}

func (ap *actPool) frameAccountState(ctx context.Context, addr address.Address) (*state.Account, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	account, height, err := accountutil.AccountStateWithHeight(ctx, ap.sf, addr)
	if err != nil {
		return nil, errors.Wrapf(action.ErrFrameTxStateChanged, "read account %s: %v", addr, err)
	}
	if ap.tracksFrameTxParent() && height != ap.getBlockHeight(ctx)-1 {
		return nil, action.ErrFrameTxStateChanged
	}
	return account, nil
}

// frameTxLocalCurrent is safe under pool locks. Parent and state reads must
// finish before the caller acquires them.
func (ap *actPool) frameTxLocalCurrent(ctx context.Context) bool {
	generation, ok := ctx.Value(frameTxGenerationKey{}).(uint64)
	return ok && ctx.Err() == nil && generation == ap.resetGeneration.Load()
}

// frameTxApplyCurrent combines the off-lock parent selection with a fresh,
// nonblocking observation of the state that supplies balances and nonces.
// The Reset generation describes pool work only.
func (ap *actPool) frameTxApplyCurrent(ctx context.Context) bool {
	if !ap.frameTxLocalCurrent(ctx) {
		return false
	}
	if ap.frameTxStateHeight == nil {
		// Standalone pools without a live parent retain their synchronous
		// state-reader contract. A live parent requires a local observer.
		return ap.frameTxParent == nil
	}
	height, ok := ap.frameTxStateHeight()
	return ok && height == protocol.MustGetBlockchainCtx(ctx).Tip.Height && ap.frameTxLocalCurrent(ctx)
}

func (ap *actPool) frameTxParentCurrent(ctx context.Context) bool {
	if !ap.frameTxLocalCurrent(ctx) {
		return false
	}
	selected := protocol.MustGetBlockchainCtx(ctx).Tip
	if ap.frameTxParent != nil {
		parent, err := ap.frameTxParent()
		return err == nil && parent.Height == selected.Height && parent.Hash == selected.Hash && ap.frameTxLocalCurrent(ctx)
	}
	height, err := ap.sf.Height()
	return err == nil && height == selected.Height && ap.frameTxLocalCurrent(ctx)
}

func (ap *actPool) reset() {
	ap.resetMu.Lock()
	defer ap.resetMu.Unlock()
	ap.resetGeneration.Add(1)
	ctx := ap.context(context.Background())
	ap.pruneExpiredPayerCooldowns(ap.getBlockHeight(ctx))

	// Confirm and rebalance queues on the same per-shard path as ordinary
	// transactions. A FrameTx recheck never delays this work or notification.
	var wg sync.WaitGroup
	for _, worker := range ap.worker {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker.resetConfirmed(ctx)
		}()
	}
	wg.Wait()
	ap.resetGeneration.Add(1)

	if ap.frameResetRequests != nil {
		select {
		case ap.frameResetRequests <- struct{}{}:
		default:
		}
		return
	}

	// Directly constructed pools keep the synchronous reset API.
	selected, err := ap.frameTxContext(ctx)
	if err != nil {
		return
	}
	fee := protocol.MustGetBlockCtx(selected).BaseFee
	changed := fee != nil && (ap.lastBaseFee == nil || ap.lastBaseFee.Cmp(fee) != 0)
	if !ap.revalidateFrameTxs(selected, changed) {
		ap.lastBaseFee = fee
	}
}

func (ap *actPool) revalidateFrameTxs(ctx context.Context, baseFeeChanged bool) bool {
	var wg sync.WaitGroup
	var retry atomic.Bool
	var fingerprints sync.Map
	for _, worker := range ap.worker {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if worker.revalidateFrameTxs(ctx, baseFeeChanged, &fingerprints) {
				retry.Store(true)
			}
		}()
	}
	wg.Wait()
	return retry.Load()
}

// One cancellable worker coalesces notifications and retries temporary errors
// even when the next block is delayed. Per-pass limits still apply in each
// shard. Exhausted retry bursts resume on the next reset.
func (ap *actPool) runFrameTxRevalidation(ctx context.Context) {
	defer close(ap.frameResetDone)
	const retryDelay = 100 * time.Millisecond
	const maxAttempts = 4
	var fee *big.Int
	for {
		select {
		case <-ctx.Done():
			return
		case <-ap.frameResetRequests:
		}
		for attempt := 0; attempt < maxAttempts && ctx.Err() == nil; attempt++ {
			selected, err := ap.frameTxContext(ctx)
			if err == nil {
				nextFee := protocol.MustGetBlockCtx(selected).BaseFee
				feeChanged := nextFee != nil && (fee == nil || fee.Cmp(nextFee) != 0)
				if !ap.revalidateFrameTxs(selected, feeChanged) {
					fee = nextFee
					break
				}
			}
			if attempt+1 == maxAttempts {
				break
			}
			timer := time.NewTimer(retryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func (ap *actPool) BundlePool() *BundlePool {
	return ap.bundlePool
}

func (ap *actPool) ReceiveBlock(blk *block.Block) error {
	ap.reset()
	if ap.bundlePool != nil {
		return ap.bundlePool.ReceiveBlock(blk)
	}
	return nil
}

// PendingActionMap returns an action iterator with all accepted actions
func (ap *actPool) PendingActionMap() map[string][]*action.SealedEnvelope {
	var (
		wg             sync.WaitGroup
		actsFromWorker = make([][]*pendingActions, _numWorker)
		ctx            = ap.context(context.Background())
		totalAccounts  = uint64(0)
	)
	for i := range ap.worker {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			actsFromWorker[i] = ap.worker[i].PendingActions(ctx)
			atomic.AddUint64(&totalAccounts, uint64(len(actsFromWorker[i])))
		}(i)
	}
	wg.Wait()

	ret := make(map[string][]*action.SealedEnvelope, totalAccounts)
	for _, v := range actsFromWorker {
		for _, w := range v {
			ret[w.sender] = w.acts
		}
	}
	return ret
}

// FrameTxAdmissionMode returns the node-local FrameTx admission policy mode.
func (ap *actPool) FrameTxAdmissionMode() evm.FrameTxAdmissionMode {
	if ap == nil || ap.frameTxAdmissionMode == "" {
		return evm.FrameTxAdmissionModeAll
	}
	return ap.frameTxAdmissionMode
}

func (ap *actPool) Add(ctx context.Context, act *action.SealedEnvelope) error {
	return ap.add(ctx, act)
}

func (ap *actPool) add(ctx context.Context, act *action.SealedEnvelope) (resultErr error) {
	if act.TxType() == action.FrameTxType && ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOff {
		_actpoolMtc.WithLabelValues("frameTxDisabled").Inc()
		return action.ErrFrameTxAdmissionDisabled
	}
	pinned := act.TxType() == action.FrameTxType && ap.tracksFrameTxParent()
	if pinned {
		selected, err := ap.frameTxContext(ctx)
		if err != nil {
			return err
		}
		ctx = selected
		defer func() {
			if resultErr != nil && ctx.Err() == nil && !ap.frameTxParentCurrent(ctx) {
				resultErr = action.ErrFrameTxStateChanged
			}
		}()
	} else {
		ctx = ap.context(ctx)
	}
	ctx, span := tracer.NewSpan(ctx, "actPool.Add")
	defer span.End()
	if !pinned {
		ctx = ap.context(ctx)
	}

	// system action is only added by proposer when creating a block
	if action.IsSystemAction(act) {
		return action.ErrInvalidAct
	}

	if err := checkSelpData(act); err != nil {
		return err
	}

	if err := ap.checkSelpWithoutState(ctx, act); err != nil {
		return err
	}

	if act.Gas() > ap.g.BlockGasLimitByHeight(ap.getBlockHeight(ctx)) {
		return ErrGasTooHigh
	}

	intrinsicGas, err := act.IntrinsicGas()
	if err != nil {
		return err
	}
	if intrinsicGas > ap.cfg.MaxGasLimitPerPool {
		_actpoolMtc.WithLabelValues("overMaxGasLimitPerPool").Inc()
		return ErrGasTooHigh
	}

	frameRes, err := ap.evaluateFrameTxAdmission(ctx, act)
	if err != nil {
		return err
	}

	var admission *frameAdmission
	if frameRes != nil {
		worker := ap.worker[ap.allocatedWorker(act.SenderAddress())]
		readConfirmed := worker.getConfirmedState
		if pinned {
			readConfirmed = worker.getFrameConfirmedState
		}
		nonce, balance, err := readConfirmed(ctx, act.SenderAddress())
		if err != nil {
			return err
		}
		payerBalance := balance
		if frameRes.external {
			payer, err := address.FromString(frameRes.payer)
			if err != nil {
				return errors.Wrap(action.ErrAddress, err.Error())
			}
			account, err := ap.frameAccountState(ctx, payer)
			if err != nil {
				return err
			}
			payerBalance = account.Balance
		}
		if pinned && !ap.frameTxParentCurrent(ctx) {
			return action.ErrFrameTxStateChanged
		}
		admission = &frameAdmission{frameEvalResult: frameRes, nonce: nonce, senderBalance: balance, payerBalance: payerBalance}
	}
	return ap.enqueueWithFrameRes(ctx, act, admission)
}

func checkSelpData(act *action.SealedEnvelope) error {
	_, err := act.IntrinsicGas()
	if err != nil {
		return err
	}
	_, err = act.Hash()
	if err != nil {
		return err
	}
	_, err = act.Cost()
	if err != nil {
		return err
	}
	if act.SrcPubkey() == nil && (act.TxType() != action.FrameTxType || act.SenderAddress() == nil) {
		return action.ErrAddress
	}
	return action.CheckTransferAddress(act.Action())
}

// senderFundedCost returns the balance the sender itself must hold for act in
// the actpool queue. For EIP-8141 FrameTx with at least one external paymaster
// frame (ApprovePayment targeting a non-sender address), the sender may have
// zero balance because GenericValidator.ValidateWithState already verifies that
// a candidate payer covers MaxFee.
func senderFundedCost(act *action.SealedEnvelope) (*big.Int, error) {
	if act.TxType() == action.FrameTxType {
		ethTx, err := act.ToEthTx()
		if err != nil {
			return nil, err
		}
		sender := ethTx.FrameSender()
		for _, f := range ethTx.Frames() {
			if f.Flags&types.ApprovePayment != 0 && f.ResolvedTarget(sender) != sender {
				return big.NewInt(0), nil
			}
		}
	}
	return act.Cost()
}

func (ap *actPool) checkSelpWithoutState(ctx context.Context, selp *action.SealedEnvelope) error {
	span := tracer.SpanFromContext(ctx)
	span.AddEvent("actPool.checkSelpWithoutState")
	defer span.End()

	if ap.cfg.RejectBlobTx && selp.HasBlob() {
		_actpoolMtc.WithLabelValues("blobTxRejected").Inc()
		return errors.Wrap(action.ErrInvalidAct, "blob transaction is rejected by actpool policy")
	}
	if selp.TxType() == action.FrameTxType {
		if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOff {
			_actpoolMtc.WithLabelValues("frameTxDisabled").Inc()
			return action.ErrFrameTxAdmissionDisabled
		}
		if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOfficial {
			ethTx, err := selp.ToEthTx()
			if err != nil {
				_actpoolMtc.WithLabelValues("frameTxPolicyRejected").Inc()
				return errors.Wrap(action.ErrFrameTxPolicyRejected, err.Error())
			}
			ftx, ok := ethTx.FrameTxData()
			if !ok {
				_actpoolMtc.WithLabelValues("frameTxPolicyRejected").Inc()
				return errors.Wrap(action.ErrFrameTxPolicyRejected, "envelope does not contain a frame transaction")
			}
			if err := evm.CheckFrameTxAdmissionPolicyStatic(ap.frameTxAdmissionMode, ftx); err != nil {
				_actpoolMtc.WithLabelValues("frameTxPolicyRejected").Inc()
				return err
			}
		}
	}

	hash, _ := selp.Hash()
	// Reject action if it already exists in pool
	if _, exist := ap.allActions.Get(hash); exist {
		_actpoolMtc.WithLabelValues("existedAction").Inc()
		return action.ErrExistedInPool
	}

	if err := ap.checkLocalAdmissionPolicy(ctx, selp); err != nil {
		if errors.Is(err, action.ErrUnderpriced) {
			_actpoolMtc.WithLabelValues("gasPriceLower").Inc()
			log.L().Debug("action rejected due to low gas price",
				zap.String("actionHash", hex.EncodeToString(hash[:])),
				zap.String("GasFeeCap", selp.GasFeeCap().String()))
		} else {
			_actpoolMtc.WithLabelValues("blacklisted").Inc()
		}
		return err
	}
	// Iterate the two validator slices in place. Do NOT append them into one
	// slice: privateValidators can have spare capacity, so append() would write
	// the envelope validators into its shared backing array and data-race across
	// concurrent admissions.
	for _, ev := range ap.privateValidators {
		span.AddEvent("ev.Validate")
		if err := ev.Validate(ctx, selp); err != nil {
			return err
		}
	}
	for _, ev := range ap.actionEnvelopeValidators {
		span.AddEvent("ev.Validate")
		if err := ev.Validate(ctx, selp); err != nil {
			return err
		}
	}
	return nil
}

// checkLocalAdmissionPolicy shares the node's fee and sender restrictions
// without calling envelope validators, which may execute a FrameTx prefix.
func (ap *actPool) checkLocalAdmissionPolicy(ctx context.Context, selp *action.SealedEnvelope) error {
	if selp.Encoding() != uint32(iotextypes.Encoding_ETHEREUM_UNPROTECTED) && selp.GasFeeCap().Cmp(ap.cfg.MinGasPrice()) < 0 {
		return action.ErrUnderpriced
	}
	if ap.isBlackListed(selp.SenderAddress().String(), ap.getBlockHeight(ctx)) {
		return errors.Wrap(action.ErrAddress, "action source address is blacklisted")
	}
	return nil
}

func (ap *actPool) checkFramePayerPolicy(payer address.Address, height uint64) error {
	if ap.isBlackListed(payer.String(), height) {
		return errors.Wrap(action.ErrAddress, "frame transaction payer address is blacklisted")
	}
	return nil
}

// GetPendingNonce returns pending nonce in pool or confirmed nonce given an account address
func (ap *actPool) GetPendingNonce(addrStr string) (uint64, error) {
	addr, err := address.FromString(addrStr)
	if err != nil {
		return 0, err
	}
	if pendingNonce, ok := ap.worker[ap.allocatedWorker(addr)].PendingNonce(addr); ok {
		return pendingNonce, nil
	}
	ctx := ap.context(context.Background())
	confirmedState, err := accountutil.AccountState(ctx, ap.sf, addr)
	if err != nil {
		return 0, err
	}
	if protocol.MustGetFeatureCtx(ctx).UseZeroNonceForFreshAccount {
		return confirmedState.PendingNonceConsideringFreshAccount(), nil
	}
	return confirmedState.PendingNonce(), nil
}

// GetUnconfirmedActs returns unconfirmed actions in pool given an account address
func (ap *actPool) GetUnconfirmedActs(addrStr string) []*action.SealedEnvelope {
	addr, err := address.FromString(addrStr)
	if err != nil {
		return []*action.SealedEnvelope{}
	}

	var ret []*action.SealedEnvelope
	if actions, ok := ap.worker[ap.allocatedWorker(addr)].AllActions(addr); ok {
		ret = append(ret, actions...)
	}
	ret = append(ret, ap.accountDesActs.actionsByDestination(addrStr)...)
	return ret
}

// GetActionByHash returns the pending action in pool given action's hash
func (ap *actPool) GetActionByHash(hash hash.Hash256) (*action.SealedEnvelope, error) {
	act, ok := ap.allActions.Get(hash)
	if ok {
		return act.(*action.SealedEnvelope), nil
	}
	if ap.store != nil {
		act, err := ap.store.Get(hash)
		switch errors.Cause(err) {
		case nil:
			// a blob left in the store, e.g. by a failed delete when it was
			// evicted, is not served once policy or the sunset refuses it
			if !act.HasBlob() || (!ap.cfg.RejectBlobTx && !ap.blobDisabledForNextBlock()) {
				return act, nil
			}
		case errBlobNotFound:
		default:
			return nil, err
		}
	}
	return nil, errors.Wrapf(action.ErrNotFound, "action hash %x does not exist in pool", hash)
}

// GetSize returns the act pool size
func (ap *actPool) GetSize() uint64 {
	return uint64(ap.allActions.Count())
}

// GetCapacity returns the act pool capacity
func (ap *actPool) GetCapacity() uint64 {
	return ap.cfg.MaxNumActsPerPool
}

// GetGasSize returns the act pool gas size
func (ap *actPool) GetGasSize() uint64 {
	return atomic.LoadUint64(&ap.gasInPool)
}

// GetGasCapacity returns the act pool gas capacity
func (ap *actPool) GetGasCapacity() uint64 {
	return ap.cfg.MaxGasLimitPerPool
}

// validateBundleAction checks an action of a bundle submitted to the bundle
// pool: the admission validators registered for bundles, then Validate.
func (ap *actPool) validateBundleAction(ctx context.Context, selp *action.SealedEnvelope) error {
	for _, ev := range ap.bundleValidators {
		if err := ev.Validate(ctx, selp); err != nil {
			return err
		}
	}
	return ap.Validate(ctx, selp)
}

func (ap *actPool) Validate(ctx context.Context, selp *action.SealedEnvelope) error {
	return ap.validate(ctx, selp)
}

func (ap *actPool) DeleteAction(caller address.Address) {
	if caller == nil {
		return
	}
	worker := ap.worker[ap.allocatedWorker(caller)]
	if pendingActs := worker.ResetAccount(caller); len(pendingActs) != 0 {
		ap.removeInvalidActs(pendingActs)
	}
}

func (ap *actPool) validate(ctx context.Context, selp *action.SealedEnvelope) error {
	span := tracer.SpanFromContext(ctx)
	span.AddEvent("actPool.validate")
	defer span.End()

	caller := selp.SenderAddress()
	if caller == nil {
		return errors.New("failed to get address")
	}
	if ap.isBlackListed(caller.String(), ap.getBlockHeight(ctx)) {
		_actpoolMtc.WithLabelValues("blacklisted").Inc()
		return errors.Wrap(action.ErrAddress, "action source address is blacklisted")
	}
	disableBlobAndKZG := ap.g.IsAtlantic(ap.getBlockHeight(ctx))
	if fCtx, ok := protocol.GetFeatureCtx(ctx); ok {
		disableBlobAndKZG = fCtx.DisableBlobAndKZG
	}
	if disableBlobAndKZG && selp.HasBlob() {
		return errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled")
	}
	enableHegotaPQ := ap.g.IsAtlantic(ap.getBlockHeight(ctx))
	if fCtx, ok := protocol.GetFeatureCtx(ctx); ok {
		enableHegotaPQ = fCtx.EnableHegotaPQ
	}
	if !enableHegotaPQ && selp.TxType() == action.FrameTxType {
		return errors.Wrap(action.ErrInvalidAct, "frame transaction is not enabled")
	}
	// if already validated
	selpHash, err := selp.Hash()
	if err != nil {
		return err
	}
	if cached, ok := ap.allActions.Get(selpHash); ok {
		// A cache hit is keyed by action hash, and a folded TX_CONTAINER and
		// its unfolded native action share that hash. Only skip validation when
		// the cached envelope is the same encoding: a native action must not be
		// waved through on the strength of a cached container, or SanityCheck
		// would be skipped on the block-validation path and the block would be
		// accepted here but rejected by a node without the container cached.
		// Blob sidecars are outside the transaction hash and require validation
		// for each envelope, including cache hits.
		if prev, ok := cached.(*action.SealedEnvelope); ok &&
			address.Equal(prev.SenderAddress(), caller) &&
			prev.Encoding() == selp.Encoding() && len(selp.BlobHashes()) == 0 {
			return nil
		}
	}
	for _, ev := range ap.actionEnvelopeValidators {
		span.AddEvent("ev.Validate")
		if err := ev.Validate(ctx, selp); err != nil {
			return err
		}
	}

	return nil
}

func (ap *actPool) removeInvalidActs(acts []*action.SealedEnvelope) {
	for _, act := range acts {
		ap.removeInvalidAct(act)
	}
}

// removeInvalidAct removes act from the pool indexes and returns the gas that
// was counted for it when it was added; tracked is false if the pool held no
// gas record for its hash.
//
// Callers take act out of its queue first, and some (eviction, DeleteAction)
// release the worker lock before calling this. The hash is untracked last:
// until then putAction refuses the same hash, so a resubmitted copy cannot
// enter the queue and then lose its index entry, destination entry, store
// entry or subscriber state to this stale removal.
func (ap *actPool) removeInvalidAct(act *action.SealedEnvelope) (gas uint64, tracked bool) {
	hash, err := act.Hash()
	if err != nil {
		log.L().Debug("Skipping action due to hash error", zap.Error(err))
		return 0, false
	}
	log.L().Debug("Removed invalidated action.", log.Hex("hash", hash[:]))
	ap.accountDesActs.delete(act)
	if ap.store != nil {
		if err = ap.store.Delete(hash); err != nil {
			log.L().Warn("Failed to delete action from store", zap.Error(err), log.Hex("hash", hash[:]))
		}
	}
	ap.onRemoved(act)
	return ap.untrackAction(hash)
}

// trackAction records act in allActions and counts gas for it. Re-tracking a
// hash replaces its previous record, so gasInPool always equals the sum of
// gasByHash. It also records self-funded pending spend under gasMu so external
// sponsorship and self-paying transactions share payer balance accounting.
func (ap *actPool) trackAction(h hash.Hash256, act *action.SealedEnvelope, gas uint64) {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	total := ap.gasInPool - ap.gasByHash[h] + gas
	ap.gasByHash[h] = gas
	atomic.StoreUint64(&ap.gasInPool, total)
	ap.allActions.Set(h, act)
	if _, alreadyReserved := ap.framePayerByHash[h]; !alreadyReserved && act != nil && act.SenderAddress() != nil {
		if cost, err := senderFundedCost(act); err == nil && cost != nil && cost.Sign() > 0 {
			ap.addPayerReservationLocked(h, framePayerReservation{
				payer:    act.SenderAddress().String(),
				cost:     cost,
				external: false,
			})
		}
	}
}

// untrackAction drops h from allActions and subtracts the gas recorded for it.
func (ap *actPool) untrackAction(h hash.Hash256) (uint64, bool) {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	ap.releaseFramePayerLocked(h)
	ap.allActions.Delete(h)
	gas, ok := ap.gasByHash[h]
	if !ok {
		return 0, false
	}
	delete(ap.gasByHash, h)
	atomic.StoreUint64(&ap.gasInPool, ap.gasInPool-gas)
	return gas, true
}

type framePayerReservation struct {
	payer            string
	cost             *big.Int
	maxGas           uint64
	external         bool
	isFrameTx        bool
	gapped           bool
	needsReval       bool
	watched          map[string]accountStateFingerprint
	ecrecoverSigners []string
	blockDep         bool
	validatedHeight  uint64
}

func (ap *actPool) addPayerReservationLocked(h hash.Hash256, res framePayerReservation) {
	ap.releaseFramePayerLocked(h)
	c := new(big.Int).Set(res.cost)
	res.cost = c
	ap.framePayerByHash[h] = res
	if spent, ok := ap.framePayerSpent[res.payer]; ok {
		spent.Add(spent, c)
	} else {
		ap.framePayerSpent[res.payer] = new(big.Int).Set(c)
	}
	if res.isFrameTx {
		if res.gapped {
			ap.framePayerGappedCount[res.payer]++
			ap.gappedFrameCount++
		} else {
			ap.framePayerExecCount[res.payer]++
		}
	}
	if res.external {
		if ext, ok := ap.externalSponsorSpent[res.payer]; ok {
			ext.Add(ext, c)
		} else {
			ap.externalSponsorSpent[res.payer] = new(big.Int).Set(c)
		}
	}
}

// frameTxPaymentTargets returns the deduplicated ApprovePayment target addresses
// of a FrameTx in frame order, plus whether the sender itself is one of them.
func frameTxPaymentTargets(act *action.SealedEnvelope) (targets []common.Address, selfAllowed bool, err error) {
	ethTx, err := act.ToEthTx()
	if err != nil {
		return nil, false, err
	}
	sender := ethTx.FrameSender()
	seen := make(map[common.Address]struct{})
	for _, f := range ethTx.Frames() {
		if f.Flags&types.ApprovePayment == 0 {
			continue
		}
		target := f.ResolvedTarget(sender)
		if target == sender {
			selfAllowed = true
		}
		if _, ok := seen[target]; !ok {
			seen[target] = struct{}{}
			targets = append(targets, target)
		}
	}
	return targets, selfAllowed, nil
}

func (ap *actPool) releaseFramePayerLocked(h hash.Hash256) {
	res, ok := ap.framePayerByHash[h]
	if !ok {
		return
	}
	delete(ap.framePayerByHash, h)
	if spent, exists := ap.framePayerSpent[res.payer]; exists {
		spent.Sub(spent, res.cost)
		if spent.Sign() <= 0 {
			delete(ap.framePayerSpent, res.payer)
		}
	}
	if res.isFrameTx {
		if res.gapped {
			if cnt := ap.framePayerGappedCount[res.payer]; cnt <= 1 {
				delete(ap.framePayerGappedCount, res.payer)
			} else {
				ap.framePayerGappedCount[res.payer] = cnt - 1
			}
			if ap.gappedFrameCount > 0 {
				ap.gappedFrameCount--
			}
		} else {
			if cnt := ap.framePayerExecCount[res.payer]; cnt <= 1 {
				delete(ap.framePayerExecCount, res.payer)
			} else {
				ap.framePayerExecCount[res.payer] = cnt - 1
			}
		}
	}
	if res.external {
		if ext, exists := ap.externalSponsorSpent[res.payer]; exists {
			ext.Sub(ext, res.cost)
			if ext.Sign() <= 0 {
				delete(ap.externalSponsorSpent, res.payer)
			}
		}
	}
}

func (ap *actPool) releaseFramePayer(h hash.Hash256) {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	ap.releaseFramePayerLocked(h)
}

func (ap *actPool) reservedFramePayerCost(payer string, replacedHash *hash.Hash256) *big.Int {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	spent := big.NewInt(0)
	if s, ok := ap.framePayerSpent[payer]; ok {
		spent.Set(s)
	}
	if replacedHash != nil {
		if prev, ok := ap.framePayerByHash[*replacedHash]; ok && prev.payer == payer {
			spent.Sub(spent, prev.cost)
			if spent.Sign() < 0 {
				spent.SetInt64(0)
			}
		}
	}
	return spent
}

func (ap *actPool) externalSponsoredCost(payer string) *big.Int {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	if ext, ok := ap.externalSponsorSpent[payer]; ok {
		return new(big.Int).Set(ext)
	}
	return big.NewInt(0)
}

func (ap *actPool) updateFrameWatched(ctx context.Context, h hash.Hash256, watched map[string]accountStateFingerprint, ecrecoverSigners []string, blockDep bool, validatedHeight uint64, maxGas uint64) bool {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	if !ap.frameTxApplyCurrent(ctx) {
		return false
	}
	if _, stillTracked := ap.allActions.Get(h); !stillTracked {
		return true
	}
	if res, ok := ap.framePayerByHash[h]; ok {
		res.watched = watched
		if len(ecrecoverSigners) > 0 {
			res.ecrecoverSigners = append([]string(nil), ecrecoverSigners...)
		} else {
			res.ecrecoverSigners = nil
		}
		res.blockDep = blockDep
		res.validatedHeight = validatedHeight
		if maxGas > 0 {
			res.maxGas = maxGas
		}
		res.needsReval = false
		ap.framePayerByHash[h] = res
	}
	return true
}

func (ap *actPool) markFrameNeedsReval(h hash.Hash256) {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	if _, stillTracked := ap.allActions.Get(h); !stillTracked {
		return
	}
	if res, ok := ap.framePayerByHash[h]; ok {
		res.needsReval = true
		ap.framePayerByHash[h] = res
	}
}

func (ap *actPool) setFrameGappedStatus(h hash.Hash256, gapped bool) {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	res, ok := ap.framePayerByHash[h]
	if !ok || !res.isFrameTx || res.gapped == gapped {
		return
	}
	res.gapped = gapped
	if gapped {
		if cnt := ap.framePayerExecCount[res.payer]; cnt <= 1 {
			delete(ap.framePayerExecCount, res.payer)
		} else {
			ap.framePayerExecCount[res.payer] = cnt - 1
		}
		ap.framePayerGappedCount[res.payer]++
		ap.gappedFrameCount++
	} else {
		if cnt := ap.framePayerGappedCount[res.payer]; cnt <= 1 {
			delete(ap.framePayerGappedCount, res.payer)
		} else {
			ap.framePayerGappedCount[res.payer] = cnt - 1
		}
		if ap.gappedFrameCount > 0 {
			ap.gappedFrameCount--
		}
		ap.framePayerExecCount[res.payer]++
	}
	ap.framePayerByHash[h] = res
}

func parseFailedFrameIndex(msg, marker string) (int, bool) {
	pos := strings.Index(msg, marker)
	if pos < 0 {
		return 0, false
	}
	rest := msg[pos+len(marker):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	idx, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return idx, true
}

func attributeFrameTxFailure(ftx *types.FrameTx, knownPayer address.Address, err error) bool {
	if ftx == nil || knownPayer == nil || err == nil {
		return false
	}
	payerEth := common.BytesToAddress(knownPayer.Bytes())
	if payerEth == (common.Address{}) || payerEth == ftx.Sender {
		return false
	}
	msg := err.Error()
	// Out-of-gas in a payer VERIFY frame (including the empty-sender +25,000 gas
	// surcharge) is caused by the gas limit chosen by the sender, never the payer.
	if strings.Contains(msg, "out of gas") {
		return false
	}
	if idx, ok := parseFailedFrameIndex(msg, "proof frame "); ok {
		if idx >= 0 && idx < len(ftx.Frames) {
			return ftx.Frames[idx].Mode != types.ModeProof && ftx.Frames[idx].ResolvedTarget(ftx.Sender) == payerEth
		}
		return false
	}
	if idx, ok := parseFailedFrameIndex(msg, "VERIFY frame "); ok {
		if idx >= 0 && idx < len(ftx.Frames) {
			return ftx.Frames[idx].ResolvedTarget(ftx.Sender) == payerEth
		}
		return false
	}
	if strings.Contains(msg, "no frame approved gas payment") {
		payerHasPaymentFrame := false
		senderHasPaymentFrame := false
		for i := range ftx.Frames {
			if ftx.Frames[i].Flags&types.ApprovePayment == 0 {
				continue
			}
			t := ftx.Frames[i].ResolvedTarget(ftx.Sender)
			if t == payerEth {
				payerHasPaymentFrame = true
			}
			if t == ftx.Sender {
				senderHasPaymentFrame = true
			}
		}
		return payerHasPaymentFrame && !senderHasPaymentFrame
	}
	return false
}

// AttributeFrameTxFailure reports whether a mint-time FrameTx failure was caused
// by a third-party gas payer's own VERIFY/payment frame rather than the sender.
func AttributeFrameTxFailure(ftx *types.FrameTx, knownPayer address.Address, err error) bool {
	return attributeFrameTxFailure(ftx, knownPayer, err)
}

func (ap *actPool) effectiveEntityStrikeLocked(entity string, currentHeight uint64) (frameEntityStrike, bool) {
	st, ok := ap.frameEntityStrikes[entity]
	if !ok {
		return frameEntityStrike{}, false
	}
	if currentHeight > st.lastFailHeight && _frameTxStrikeDecayBlocks > 0 {
		decayed := (currentHeight - st.lastFailHeight) / _frameTxStrikeDecayBlocks
		if decayed > 0 {
			if decayed >= st.strikes {
				st.strikes = 0
			} else {
				st.strikes -= decayed
				st.lastFailHeight += decayed * _frameTxStrikeDecayBlocks
			}
		}
	}
	if st.strikes == 0 && currentHeight > st.cooldownUntil {
		delete(ap.frameEntityStrikes, entity)
		return frameEntityStrike{}, false
	}
	ap.frameEntityStrikes[entity] = st
	return st, true
}

func (ap *actPool) pruneExpiredPayerCooldowns(height uint64) {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	for entity := range ap.frameEntityStrikes {
		ap.effectiveEntityStrikeLocked(entity, height)
	}
}

func (ap *actPool) isEntityCoolingDownLocked(entity string, height uint64) bool {
	if entity == "" {
		return false
	}
	st, ok := ap.effectiveEntityStrikeLocked(entity, height)
	return ok && height <= st.cooldownUntil
}

func (ap *actPool) recordEntityStrikeLocked(entity string, height uint64) {
	if entity == "" {
		return
	}
	st, exists := ap.effectiveEntityStrikeLocked(entity, height)
	if !exists && len(ap.frameEntityStrikes) >= _maxFrameTxStrikeEntries {
		// Prune any decayed entries at height first, then evict the entry with
		// the smallest cooldownUntil / oldest lastFailHeight.
		for k := range ap.frameEntityStrikes {
			ap.effectiveEntityStrikeLocked(k, height)
		}
		if len(ap.frameEntityStrikes) >= _maxFrameTxStrikeEntries {
			// Evict the lowest-strike entry first (tie-breaking by smallest
			// cooldownUntil, oldest lastFailHeight, then address) so repeat
			// offenders' strike records are not cleared before 1-strike entries.
			var victim string
			var victimSt frameEntityStrike
			first := true
			for k, v := range ap.frameEntityStrikes {
				if first ||
					v.strikes < victimSt.strikes ||
					(v.strikes == victimSt.strikes && v.cooldownUntil < victimSt.cooldownUntil) ||
					(v.strikes == victimSt.strikes && v.cooldownUntil == victimSt.cooldownUntil && v.lastFailHeight < victimSt.lastFailHeight) ||
					(v.strikes == victimSt.strikes && v.cooldownUntil == victimSt.cooldownUntil && v.lastFailHeight == victimSt.lastFailHeight && k < victim) {
					victim = k
					victimSt = v
					first = false
				}
			}
			if !first {
				delete(ap.frameEntityStrikes, victim)
			}
		}
	}
	strikes := st.strikes + 1
	shift := strikes - 1
	if shift > 4 {
		shift = 4
	}
	ap.frameEntityStrikes[entity] = frameEntityStrike{
		strikes:        strikes,
		lastFailHeight: height,
		cooldownUntil:  height + (uint64(1) << shift),
	}
}

// FrameTxPayer returns the authenticated (or unambiguous single-target) gas
// payer recorded for a pooled FrameTx, or nil if unknown.
func (ap *actPool) FrameTxPayer(act *action.SealedEnvelope) address.Address {
	if act == nil || act.TxType() != action.FrameTxType {
		return nil
	}
	if h, err := act.Hash(); err == nil {
		ap.gasMu.Lock()
		res, ok := ap.framePayerByHash[h]
		ap.gasMu.Unlock()
		if ok && res.payer != "" {
			if addr, aerr := address.FromString(res.payer); aerr == nil {
				return addr
			}
		}
	}
	if targets, selfAllowed, err := frameTxPaymentTargets(act); err == nil && len(targets) == 1 && !selfAllowed {
		if addr, aerr := address.FromBytes(targets[0].Bytes()); aerr == nil {
			return addr
		}
	}
	return act.SenderAddress()
}

// FrameTxStrikes returns the current (decay-adjusted) strike count for addr at height.
func (ap *actPool) FrameTxStrikes(addr address.Address, height uint64) uint64 {
	if addr == nil {
		return 0
	}
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	st, ok := ap.effectiveEntityStrikeLocked(addr.String(), height)
	if !ok {
		return 0
	}
	return st.strikes
}

// IsFrameTxPayerCoolingDown reports whether act is a Type 0x06 FrameTx whose
// blamed entity (sender or authenticated gas payer) is currently in mint-failure
// cooldown and should be demoted behind normal priority transactions.
func (ap *actPool) IsFrameTxPayerCoolingDown(act *action.SealedEnvelope, height uint64) bool {
	if act == nil || act.TxType() != action.FrameTxType {
		return false
	}
	h, err := act.Hash()
	if err != nil {
		return false
	}
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	if sender := act.SenderAddress(); sender != nil && ap.isEntityCoolingDownLocked(sender.String(), height) {
		return true
	}
	if res, ok := ap.framePayerByHash[h]; ok && res.payer != "" {
		return ap.isEntityCoolingDownLocked(res.payer, height)
	}
	if targets, selfAllowed, terr := frameTxPaymentTargets(act); terr == nil && len(targets) == 1 && !selfAllowed {
		if pAddr, aerr := address.FromBytes(targets[0].Bytes()); aerr == nil {
			return ap.isEntityCoolingDownLocked(pAddr.String(), height)
		}
	}
	return false
}

// ReportFrameTxMintFailure evicts a FrameTx that failed verification at block
// build time without cause metadata, attributing the strike to its sender.
func (ap *actPool) ReportFrameTxMintFailure(act *action.SealedEnvelope, height uint64) {
	ap.ReportFrameTxMintFailureWithCause(act, height, nil, false)
}

// ReportFrameTxMintFailureWithCause evicts a FrameTx that failed verification at
// block build time without paying fees, attributes the failure specifically to
// the responsible entity (sender vs third-party payer), and applies exponential
// priority-demotion cooldown backoff (1, 2, 4, 8, 16 blocks). If skippedSlot is
// true and the prefix depended on block environment (e.g. TIMESTAMP expiry), a
// third-party payer is not penalized with a strike.
func (ap *actPool) ReportFrameTxMintFailureWithCause(act *action.SealedEnvelope, height uint64, cause error, skippedSlot bool) bool {
	blamePayer, _ := ap.ReportFrameTxMintFailureWithCauseAndGas(act, height, cause, skippedSlot)
	return blamePayer
}

// ReportFrameTxMintFailureWithCauseAndGas is like ReportFrameTxMintFailureWithCause
// and returns the metered gas of any parent-state replay for the producer's
// failed-prefix gas budget.
func (ap *actPool) ReportFrameTxMintFailureWithCauseAndGas(act *action.SealedEnvelope, height uint64, cause error, skippedSlot bool) (bool, uint64) {
	return ap.ReportFrameTxMintFailureWithContext(context.Background(), act, height, cause, skippedSlot)
}

// ReportFrameTxMintFailureWithContext bounds parent-state replay by the mint context.
func (ap *actPool) ReportFrameTxMintFailureWithContext(ctx context.Context, act *action.SealedEnvelope, height uint64, cause error, skippedSlot bool) (bool, uint64) {
	payer, gas, _ := ap.ReportFrameTxMintFailureAt(ctx, act, height, cause, skippedSlot)
	return payer, gas
}

// ReportFrameTxMintFailureAt applies attribution only for the selected parent and
// the same pending transaction. A retryable result leaves the queue intact.
func (ap *actPool) ReportFrameTxMintFailureAt(ctx context.Context, act *action.SealedEnvelope, height uint64, cause error, skippedSlot bool) (bool, uint64, error) {
	if act == nil || act.TxType() != action.FrameTxType || act.SenderAddress() == nil {
		return false, 0, nil
	}
	if isInterruptedFrameCheck(cause) {
		return false, 0, cause
	}
	ctx, err := ap.frameTxContext(ctx)
	if err != nil {
		return false, 0, err
	}
	if ap.frameTxParent != nil && ap.getBlockHeight(ctx) != height {
		return false, 0, action.ErrFrameTxStateChanged
	}
	txHash, err := act.Hash()
	if err != nil {
		return false, 0, err
	}
	var (
		knownPayer address.Address
		blockDep   bool
		ftx        *types.FrameTx
		replayGas  uint64
	)
	if ethTx, err := act.ToEthTx(); err == nil {
		ftx, _ = ethTx.FrameTxData()
	}
	reservation, hasReservation := ap.framePayerReservationByHash(txHash)
	if hasReservation {
		blockDep = reservation.blockDep
		if reservation.payer != "" {
			knownPayer, _ = address.FromString(reservation.payer)
		}
	}
	if knownPayer == nil {
		if targets, selfAllowed, terr := frameTxPaymentTargets(act); terr == nil && len(targets) == 1 && !selfAllowed {
			knownPayer, _ = address.FromBytes(targets[0].Bytes())
		} else {
			knownPayer = act.SenderAddress()
		}
	}
	blamePayer := attributeFrameTxFailure(ftx, knownPayer, cause)
	// Item D: if the payer's VERIFY frame failed during block building, only
	// blame the payer when the failure reproduces against the committed parent
	// state. If the prefix still passes on parent state (e.g., sender-associated
	// ERC-20 balanceOf[sender] was drained by an earlier tx in the same block),
	// attribute the failure to the sender instead.
	if blamePayer && ap.frameEval != nil {
		var (
			parentErr error
			ranReplay bool
		)
		if checkerWithGas, ok := ap.frameEval.(frameTxParentStateCheckerWithGas); ok {
			replayGas, parentErr = checkerWithGas.VerifyFrameTxPrefixFreshWithGas(ctx, act)
			ranReplay = true
		} else if checker, ok := ap.frameEval.(frameTxParentStateChecker); ok {
			parentErr = checker.VerifyFrameTxPrefixFresh(ctx, act)
			ranReplay = true
		}
		if ranReplay {
			if isInterruptedFrameCheck(parentErr) || errors.Is(parentErr, action.ErrFrameTxExpired) || errors.Is(parentErr, action.ErrNonceTooLow) {
				return false, replayGas, parentErr
			}
			blamePayer = parentErr != nil && attributeFrameTxFailure(ftx, knownPayer, parentErr)
		}
	}
	if !ap.frameTxParentCurrent(ctx) {
		if err := ctx.Err(); err != nil {
			return false, replayGas, err
		}
		return false, replayGas, action.ErrFrameTxStateChanged
	}
	sender := act.SenderAddress()
	worker := ap.worker[ap.allocatedWorker(sender)]
	worker.mu.Lock()
	defer worker.mu.Unlock()
	queue := worker.accountActs.Account(sender.String())
	if queue == nil || !queueHasActionHashAtNonce(queue, act.Nonce(), txHash) {
		return false, replayGas, action.ErrFrameTxStateChanged
	}
	ap.gasMu.Lock()
	current, reserved := ap.framePayerByHash[txHash]
	if !ap.frameTxApplyCurrent(ctx) || reserved != hasReservation ||
		(reserved && (current.payer != reservation.payer || current.blockDep != reservation.blockDep)) {
		ap.gasMu.Unlock()
		if err := ctx.Err(); err != nil {
			return false, replayGas, err
		}
		return false, replayGas, action.ErrFrameTxStateChanged
	}
	if !(skippedSlot && blockDep) {
		if blamePayer {
			ap.recordEntityStrikeLocked(knownPayer.String(), height)
		} else {
			ap.recordEntityStrikeLocked(sender.String(), height)
		}
	}
	ap.gasMu.Unlock()
	if blamePayer {
		if removed := worker.removeActionLocked(sender.String(), act.Nonce(), txHash); removed != nil {
			ap.removeInvalidActs([]*action.SealedEnvelope{removed})
		}
	} else {
		worker.accountActs.PopAccount(sender.String())
		worker.emptyAccounts.Set(sender.String(), struct{}{})
		ap.removeInvalidActs(queue.AllActs())
	}
	return blamePayer, replayGas, nil
}

func isInterruptedFrameCheck(err error) bool {
	return errors.Is(err, action.ErrFrameTxStateChanged) ||
		errors.Is(err, action.ErrFrameTxAdmissionTimeout) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (ap *actPool) deleteSingleAction(act *action.SealedEnvelope) {
	if act == nil || act.SenderAddress() == nil {
		return
	}
	actHash, err := act.Hash()
	if err != nil {
		return
	}
	worker := ap.worker[ap.allocatedWorker(act.SenderAddress())]
	if removed := worker.RemoveAction(act.SenderAddress(), act.Nonce(), actHash); removed != nil {
		ap.removeInvalidActs([]*action.SealedEnvelope{removed})
	}
}

func (ap *actPool) framePayerReservationByHash(h hash.Hash256) (framePayerReservation, bool) {
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	res, ok := ap.framePayerByHash[h]
	return res, ok
}

// senderFundedCostForAction returns the sender-side balance commitment for act,
// using the exact authenticated payer reservation when act is a FrameTx.
func (ap *actPool) senderFundedCostForAction(act *action.SealedEnvelope) (*big.Int, error) {
	if act.TxType() == action.FrameTxType {
		if h, err := act.Hash(); err == nil {
			if res, ok := ap.framePayerReservationByHash(h); ok {
				if res.external {
					return big.NewInt(0), nil
				}
				return new(big.Int).Set(res.cost), nil
			}
		}
	}
	return senderFundedCost(act)
}

// evaluateFrameTxAdmission determines the exact authenticated gas payer and
// maxCost for a Type 0x06 FrameTx. When a frameTxAdmissionEvaluator is wired
// (all production nodes), it runs prefix-only PROOF+VERIFY execution once and
// binds reservations strictly to the returned payer. Without an evaluator, only
// unambiguous single-target ApprovePayment transactions are accepted so a
// multi-target FrameTx cannot lock an arbitrary EOA's balance.
func (ap *actPool) evaluateFrameTxAdmission(ctx context.Context, act *action.SealedEnvelope) (*frameEvalResult, error) {
	if act.TxType() != action.FrameTxType {
		return nil, nil
	}
	if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOff {
		_actpoolMtc.WithLabelValues("frameTxDisabled").Inc()
		return nil, action.ErrFrameTxAdmissionDisabled
	}
	if !protocol.MustGetFeatureCtx(ctx).EnableHegotaPQ {
		return nil, errors.Wrap(action.ErrInvalidAct, "frame transaction is not enabled")
	}
	// If official mode is enabled and the attached evaluator does not itself
	// enforce official mode against the working set, enforce it directly
	// against ap.sf before running any prefix evaluation.
	if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOfficial {
		evalHandlesOfficial := false
		if modeAware, ok := ap.frameEval.(interface {
			FrameTxAdmissionMode() evm.FrameTxAdmissionMode
		}); ok && modeAware.FrameTxAdmissionMode() == evm.FrameTxAdmissionModeOfficial {
			evalHandlesOfficial = true
		}
		if !evalHandlesOfficial {
			if err := evm.CheckFrameTxAdmissionPolicy(ctx, ap.frameTxAdmissionMode, ap.sf, act); err != nil {
				_actpoolMtc.WithLabelValues("frameTxPolicyRejected").Inc()
				return nil, err
			}
		}
	}
	height := ap.getBlockHeight(ctx)
	if ap.frameEval != nil {
		var (
			payerAddr        address.Address
			maxCost          *big.Int
			maxGas           uint64
			readAccounts     []address.Address
			ecrecoverSigners []string
			watched          map[string]accountStateFingerprint
			blockDep         bool
			err              error
		)
		var snapshotFailed bool
		captureWatched := func(sr protocol.StateReader, payer address.Address, reads []address.Address) map[string]accountStateFingerprint {
			w := make(map[string]accountStateFingerprint, len(reads)+2)
			recordAddr := func(a address.Address) {
				if a == nil {
					return
				}
				s := a.String()
				if _, exists := w[s]; exists {
					return
				}
				if fp, ok := snapshotAccountFingerprint(ctx, sr, a); ok {
					w[s] = fp
				} else {
					snapshotFailed = true
				}
			}
			recordAddr(act.SenderAddress())
			recordAddr(payer)
			for _, a := range reads {
				recordAddr(a)
			}
			return w
		}
		if fse, ok := ap.frameEval.(frameTxFullSnapshotEvaluator); ok {
			payerAddr, maxCost, err = fse.EvaluateFrameTxWithFullSnapshot(ctx, act, func(sr protocol.StateReader, payer address.Address, reads []address.Address, ecSigners []address.Address, bdep bool, mg uint64) {
				blockDep = bdep
				maxGas = mg
				watched = captureWatched(sr, payer, reads)
				if len(ecSigners) > 0 {
					ecrecoverSigners = make([]string, 0, len(ecSigners))
					for _, s := range ecSigners {
						if s != nil {
							ecrecoverSigners = append(ecrecoverSigners, s.String())
						}
					}
				}
			})
		} else if dse, ok := ap.frameEval.(frameTxDetailedSnapshotEvaluator); ok {
			payerAddr, maxCost, err = dse.EvaluateFrameTxWithDetailedSnapshot(ctx, act, func(sr protocol.StateReader, payer address.Address, reads []address.Address, bdep bool, mg uint64) {
				blockDep = bdep
				maxGas = mg
				watched = captureWatched(sr, payer, reads)
			})
		} else if sse, ok := ap.frameEval.(frameTxSnapshotEvaluator); ok {
			payerAddr, maxCost, err = sse.EvaluateFrameTxWithSnapshot(ctx, act, func(sr protocol.StateReader, payer address.Address, reads []address.Address, bdep bool) {
				blockDep = bdep
				watched = captureWatched(sr, payer, reads)
			})
		} else if rse, ok := ap.frameEval.(frameTxReadSetEvaluator); ok {
			payerAddr, maxCost, readAccounts, err = rse.EvaluateFrameTxWithReads(ctx, act)
		} else {
			payerAddr, maxCost, err = ap.frameEval.EvaluateFrameTx(ctx, act)
		}
		if err != nil {
			return nil, err
		}
		if payerAddr == nil || maxCost == nil {
			return nil, errors.Wrap(action.ErrInvalidAct, "frame tx evaluator returned empty payer or cost")
		}
		if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOfficial && !address.Equal(payerAddr, act.SenderAddress()) {
			_actpoolMtc.WithLabelValues("frameTxPolicyRejected").Inc()
			return nil, errors.Wrapf(action.ErrFrameTxPolicyRejected, "official mode requires self-paid sender %s, got payer %s", act.SenderAddress(), payerAddr)
		}
		if err := ap.checkFramePayerPolicy(payerAddr, height); err != nil {
			_actpoolMtc.WithLabelValues("blacklisted").Inc()
			return nil, err
		}
		if watched == nil {
			watched = captureWatched(ap.sf, payerAddr, readAccounts)
		}
		if snapshotFailed && ap.frameTxParent != nil {
			return nil, action.ErrFrameTxStateChanged
		}
		return &frameEvalResult{
			payer:            payerAddr.String(),
			maxCost:          new(big.Int).Set(maxCost),
			maxGas:           maxGas,
			external:         !address.Equal(payerAddr, act.SenderAddress()),
			watched:          watched,
			ecrecoverSigners: ecrecoverSigners,
			blockDep:         blockDep,
			validatedHeight:  height,
		}, nil
	}
	targets, _, err := frameTxPaymentTargets(act)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, errors.Wrap(action.ErrInvalidAct, "frame tx has no ApprovePayment frame")
	}
	if len(targets) > 1 {
		return nil, errors.Wrap(action.ErrInvalidAct, "ambiguous multi-target ApprovePayment requires frame tx admission evaluator")
	}
	payerAddr, err := address.FromBytes(targets[0].Bytes())
	if err != nil {
		return nil, errors.Wrap(action.ErrAddress, err.Error())
	}
	if err := ap.checkFramePayerPolicy(payerAddr, height); err != nil {
		_actpoolMtc.WithLabelValues("blacklisted").Inc()
		return nil, err
	}
	cost, err := act.Cost()
	if err != nil {
		return nil, err
	}
	return &frameEvalResult{
		payer:    payerAddr.String(),
		maxCost:  cost,
		external: !address.Equal(payerAddr, act.SenderAddress()),
	}, nil
}

func (ap *actPool) checkFramePayerPromotionLocked(promotedHashes []hash.Hash256, extraPayer string, extraExec int) error {
	if len(promotedHashes) == 0 {
		if extraExec > 0 && extraPayer != "" && ap.framePayerExecCount[extraPayer]+extraExec > _maxFrameTxPerPayer {
			return errors.Wrapf(action.ErrTxPoolOverflow, "payer %s reached max executable frame transactions (%d)", extraPayer, _maxFrameTxPerPayer)
		}
		return nil
	}
	addedByPayer := make(map[string]int, len(promotedHashes)+1)
	if extraExec > 0 && extraPayer != "" {
		addedByPayer[extraPayer] += extraExec
	}
	for _, ph := range promotedHashes {
		if res, ok := ap.framePayerByHash[ph]; ok && res.isFrameTx && res.gapped {
			addedByPayer[res.payer]++
		}
	}
	for payer, added := range addedByPayer {
		if ap.framePayerExecCount[payer]+added > _maxFrameTxPerPayer {
			return errors.Wrapf(action.ErrTxPoolOverflow, "payer %s reached max executable frame transactions (%d)", payer, _maxFrameTxPerPayer)
		}
	}
	return nil
}

func (ap *actPool) promoteGappedFramesLocked(promotedHashes []hash.Hash256) []hash.Hash256 {
	var promoted []hash.Hash256
	for _, ph := range promotedHashes {
		res, ok := ap.framePayerByHash[ph]
		if !ok || !res.isFrameTx || !res.gapped {
			continue
		}
		res.gapped = false
		if cnt := ap.framePayerGappedCount[res.payer]; cnt <= 1 {
			delete(ap.framePayerGappedCount, res.payer)
		} else {
			ap.framePayerGappedCount[res.payer] = cnt - 1
		}
		if ap.gappedFrameCount > 0 {
			ap.gappedFrameCount--
		}
		ap.framePayerExecCount[res.payer]++
		ap.framePayerByHash[ph] = res
		promoted = append(promoted, ph)
	}
	return promoted
}

func (ap *actPool) reserveFramePromotion(promotedHashes []hash.Hash256) ([]hash.Hash256, error) {
	if len(promotedHashes) == 0 {
		return nil, nil
	}
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	if err := ap.checkFramePayerPromotionLocked(promotedHashes, "", 0); err != nil {
		return nil, err
	}
	return ap.promoteGappedFramesLocked(promotedHashes), nil
}

func (ap *actPool) rollbackFramePromotion(promotedHashes []hash.Hash256) {
	for _, ph := range promotedHashes {
		ap.setFrameGappedStatus(ph, true)
	}
}

// reserveFramePayer reserves frameRes.maxCost strictly against the exact
// authenticated payer returned by evaluateFrameTxAdmission, enforcing the
// IIP-64 §8.2 per-payer queued FrameTx limit and the global gapped FrameTx cap.
func (ap *actPool) reserveFramePayer(ctx context.Context, h hash.Hash256, act *action.SealedEnvelope, replacedHash *hash.Hash256, admission *frameAdmission, gapped bool, promotedHashes []hash.Hash256) ([]hash.Hash256, error) {
	if act.TxType() != action.FrameTxType {
		return ap.reserveFramePromotion(promotedHashes)
	}
	cost, payer, balance := admission.maxCost, admission.payer, admission.payerBalance
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ap.tracksFrameTxParent() && !ap.frameTxApplyCurrent(ctx) {
		return nil, action.ErrFrameTxStateChanged
	}
	if err := ap.checkFramePayerLocked(payer, balance, cost, replacedHash, gapped, promotedHashes); err != nil {
		return nil, err
	}
	promoted := ap.promoteGappedFramesLocked(promotedHashes)
	ap.addPayerReservationLocked(h, framePayerReservation{
		payer:            payer,
		cost:             cost,
		maxGas:           admission.maxGas,
		external:         admission.external,
		isFrameTx:        true,
		gapped:           gapped,
		watched:          admission.watched,
		ecrecoverSigners: admission.ecrecoverSigners,
		blockDep:         admission.blockDep,
		validatedHeight:  admission.validatedHeight,
	})
	return promoted, nil
}

// checkFramePayerLocked applies the payer rules of reserveFramePayer: the
// payer's executable and gapped FrameTx caps, the pool's gapped cap, and the
// payer's balance net of what pooled FrameTxs already reserve. It changes
// nothing; ap.gasMu must be held.
func (ap *actPool) checkFramePayerLocked(payer string, balance, cost *big.Int, replacedHash *hash.Hash256, gapped bool, promotedHashes []hash.Hash256) error {
	samePayerReplaced := false
	replacedWasGapped := false
	var replacedCost *big.Int
	if replacedHash != nil {
		if prev, ok := ap.framePayerByHash[*replacedHash]; ok {
			if prev.payer == payer {
				replacedCost = prev.cost
			}
			if prev.isFrameTx {
				samePayerReplaced = prev.payer == payer
				replacedWasGapped = prev.gapped
			}
		}
	}
	if gapped {
		if !(samePayerReplaced && replacedWasGapped) && ap.framePayerGappedCount[payer] >= _maxGappedFrameTxPerPayer {
			return errors.Wrapf(action.ErrTxPoolOverflow, "payer %s reached max gapped frame transactions (%d)", payer, _maxGappedFrameTxPerPayer)
		}
		if !replacedWasGapped && ap.gappedFrameCount >= _maxGappedFrameTxPerPool {
			return errors.Wrapf(action.ErrTxPoolOverflow, "pool reached max gapped frame transactions (%d)", _maxGappedFrameTxPerPool)
		}
	} else {
		extraExec := 1
		if samePayerReplaced && !replacedWasGapped {
			extraExec = 0
		}
		if err := ap.checkFramePayerPromotionLocked(promotedHashes, payer, extraExec); err != nil {
			return err
		}
	}
	avail := new(big.Int).Set(balance)
	if spent, ok := ap.framePayerSpent[payer]; ok {
		avail.Sub(avail, spent)
	}
	if replacedCost != nil {
		avail.Add(avail, replacedCost)
	}
	if avail.Cmp(cost) < 0 {
		return action.ErrInsufficientFunds
	}
	return nil
}

func (ap *actPool) context(ctx context.Context) context.Context {
	height, _ := ap.sf.Height()
	blkCtx := protocol.BlockCtx{
		BlockHeight: height + 1,
	}
	if ap.nextBaseFee != nil {
		if bf := ap.nextBaseFee(); bf != nil {
			blkCtx.BaseFee = new(big.Int).Set(bf)
		}
	}
	return protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(ctx, ap.g), blkCtx))
}

// blobDisabledForNextBlock reports whether the blob sunset is active for the
// block that follows the current tip
func (ap *actPool) blobDisabledForNextBlock() bool {
	height, _ := ap.sf.Height()
	return ap.g.IsAtlantic(height + 1)
}

func (ap *actPool) getBlockHeight(ctx context.Context) uint64 {
	if blkCtx, ok := protocol.GetBlockCtx(ctx); ok {
		return blkCtx.BlockHeight
	}
	height, _ := ap.sf.Height()
	return height + 1
}

func (ap *actPool) enqueue(ctx context.Context, act *action.SealedEnvelope) error {
	return ap.enqueueWithFrameRes(ctx, act, nil)
}

func (ap *actPool) enqueueWithFrameRes(ctx context.Context, act *action.SealedEnvelope, admission *frameAdmission) error {
	var errChan = make(chan error, 1) // unused errChan will be garbage-collected
	ap.jobQueue[ap.allocatedWorker(act.SenderAddress())] <- workerJob{
		ctx:       ctx,
		act:       act,
		admission: admission,
		err:       errChan,
	}

	for {
		select {
		case <-ctx.Done():
			log.T(ctx).Error("enqueue actpool fails", zap.Error(ctx.Err()))
			return ctx.Err()
		case ret := <-errChan:
			return ret
		}
	}
}

func (ap *actPool) allocatedWorker(senderAddr address.Address) int {
	senderBytes := senderAddr.Bytes()
	var lastByte uint8 = senderBytes[len(senderBytes)-1]
	return int(lastByte) % _numWorker
}

// popLowestPriorityAcrossWorkers pops the globally-lowest-priority head action
// across every worker shard. Evicting only from the sender's shard lets an
// attacker who fills one shard force honest users in the other ~94% of shards
// to evict each other; choosing the eviction victim from the union of all
// shards restores the single-pool fairness implied by MaxNumActsPerPool.
//
// We acquire every worker's mu in increasing index order. No other code path
// holds more than one worker mu at a time, so this cannot deadlock with a
// concurrent Handle / Reset / PendingActions.
func (ap *actPool) popLowestPriorityAcrossWorkers() *action.SealedEnvelope {
	for i := range ap.worker {
		ap.worker[i].mu.Lock()
	}
	defer func() {
		for i := range ap.worker {
			ap.worker[i].mu.Unlock()
		}
	}()
	var (
		bestIdx  = -1
		bestRank evictionRank
	)
	for i, w := range ap.worker {
		if len(w.accountActs.accounts) == 0 {
			continue
		}
		rank := newEvictionRank(w.accountActs.priorityQueue[0].actQueue)
		if bestIdx < 0 || rank.less(bestRank) {
			bestIdx, bestRank = i, rank
		}
	}
	if bestIdx < 0 {
		return nil
	}
	return ap.worker[bestIdx].accountActs.PopPeek()
}

func (ap *actPool) AddSubscriber(sub Subscriber) {
	ap.subs = append(ap.subs, sub)
}

func (ap *actPool) onAdded(ctx context.Context, act *action.SealedEnvelope) {
	for _, sub := range ap.subs {
		sub.OnAdded(ctx, act)
	}
}

func (ap *actPool) onRemoved(act *action.SealedEnvelope) {
	for _, sub := range ap.subs {
		sub.OnRemoved(act)
	}
}

type destinationMap struct {
	mu   sync.Mutex
	acts map[string]map[hash.Hash256]*action.SealedEnvelope
}

func (des *destinationMap) addAction(act *action.SealedEnvelope) error {
	des.mu.Lock()
	defer des.mu.Unlock()
	destn, ok := act.Destination()
	if !ok {
		return errors.New("the recipient is empty")
	}
	actHash, err := act.Hash()
	if err != nil {
		return err
	}
	if _, exist := des.acts[destn]; !exist {
		des.acts[destn] = make(map[hash.Hash256]*action.SealedEnvelope)
	}
	des.acts[destn][actHash] = act
	return nil
}

func (des *destinationMap) actionsByDestination(addr string) []*action.SealedEnvelope {
	des.mu.Lock()
	defer des.mu.Unlock()
	desMap, ok := des.acts[addr]
	if !ok {
		return []*action.SealedEnvelope{}
	}
	sortActions := make(SortedActions, 0)
	for _, v := range desMap {
		sortActions = append(sortActions, v)
	}
	sort.Stable(sortActions)
	return sortActions
}

func (des *destinationMap) delete(act *action.SealedEnvelope) {
	des.mu.Lock()
	defer des.mu.Unlock()
	desAddress, ok := act.Destination()
	if !ok {
		return
	}
	hash, err := act.Hash()
	if err != nil {
		log.L().Debug("Skipping action due to hash error", zap.Error(err))
		return
	}
	dst, exist := des.acts[desAddress]
	if !exist {
		return
	}
	delete(dst, hash)
	if len(dst) == 0 {
		delete(des.acts, desAddress)
	}
}
