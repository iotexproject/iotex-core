package actpool

import (
	"context"
	"encoding/hex"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/cache/ttl"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
)

type (
	queueWorker struct {
		queue         chan workerJob
		ap            *actPool
		mu            sync.RWMutex
		accountActs   *accountPool
		emptyAccounts *ttl.Cache
		revalCursor   int
	}

	workerJob struct {
		ctx      context.Context
		act      *action.SealedEnvelope
		frameRes *frameEvalResult
		err      chan error
	}

	pendingActions struct {
		sender string
		acts   []*action.SealedEnvelope
	}
)

func newQueueWorker(ap *actPool, jobQueue chan workerJob) *queueWorker {
	acc, _ := ttl.NewCache()
	return &queueWorker{
		queue:         jobQueue,
		ap:            ap,
		accountActs:   newAccountPool(),
		emptyAccounts: acc,
	}
}

func (worker *queueWorker) Start() error {
	if worker.queue == nil || worker.ap == nil {
		return errors.New("worker is invalid")
	}
	go func() {
		for {
			job, more := <-worker.queue
			if !more { // worker chan is closed
				return
			}
			job.err <- worker.Handle(job)
		}
	}()
	return nil
}

func (worker *queueWorker) Stop() error {
	close(worker.queue)
	return nil
}

// Handle is called sequentially by worker
func (worker *queueWorker) Handle(job workerJob) error {
	ctx := job.ctx
	// ctx is canceled or timeout
	if ctx.Err() != nil {
		return ctx.Err()
	}

	var (
		span            = tracer.SpanFromContext(ctx)
		act             = job.act
		sender          = act.SenderAddress().String()
		actHash, _      = act.Hash()
		intrinsicGas, _ = act.IntrinsicGas()
	)
	defer span.End()

	nonce, balance, err := worker.getConfirmedState(ctx, act.SenderAddress())
	if err != nil {
		return err
	}

	if err := worker.checkSelpWithStateAndFrame(ctx, act, nonce, balance, job.frameRes); err != nil {
		return err
	}
	if err := worker.putActionWithFrame(ctx, sender, act, nonce, balance, job.frameRes); err != nil {
		return err
	}

	// Eviction acquires all worker locks, so no worker lock is held here.
	// Only the room taken by this action has to be made: if the pool was
	// within its limits before, evicting at least one action and at least
	// intrinsicGas gas brings it back within both. Needing more means the
	// counters disagree with the queues; stop instead of draining the pool.
	var (
		evictedCnt uint64
		evictedGas uint64
	)
	for worker.ap.GetGasSize() > worker.ap.GetGasCapacity() || worker.ap.GetSize() > worker.ap.GetCapacity() {
		if evictedCnt > 0 && evictedGas >= intrinsicGas {
			log.L().Warn("actpool still over capacity after making room for the new action",
				zap.Uint64("size", worker.ap.GetSize()), zap.Uint64("gasSize", worker.ap.GetGasSize()),
				zap.Uint64("evicted", evictedCnt), zap.Uint64("evictedGas", evictedGas))
			break
		}
		actToReplace := worker.ap.popLowestPriorityAcrossWorkers()
		if actToReplace == nil {
			log.L().Warn("actpool is over capacity but has no action to evict",
				zap.Uint64("size", worker.ap.GetSize()), zap.Uint64("gasSize", worker.ap.GetGasSize()))
			break
		}
		gas, tracked := worker.ap.removeInvalidAct(actToReplace)
		if h, _ := actToReplace.Hash(); h == actHash {
			// the new action has the lowest priority; the pool is as it was
			break
		}
		if !tracked {
			log.L().Warn("evicted an action that the pool did not count",
				zap.Uint64("size", worker.ap.GetSize()), zap.Uint64("gasSize", worker.ap.GetGasSize()))
			break
		}
		evictedCnt++
		evictedGas += gas
	}
	if _, exists := worker.ap.allActions.Get(actHash); !exists {
		err = action.ErrTxPoolOverflow
		_actpoolMtc.WithLabelValues("overMaxNumActsPerPool").Inc()
	}

	worker.mu.Lock()
	defer worker.mu.Unlock()
	worker.removeEmptyAccounts()

	return err
}

func (worker *queueWorker) getConfirmedState(ctx context.Context, sender address.Address) (uint64, *big.Int, error) {
	worker.mu.RLock()
	queue := worker.accountActs.Account(sender.String())
	worker.mu.RUnlock()
	// account state isn't cached in the actpool
	if queue == nil {
		confirmedState, err := accountutil.AccountState(ctx, worker.ap.sf, sender)
		if err != nil {
			return 0, nil, err
		}
		var nonce uint64
		if protocol.MustGetFeatureCtx(ctx).UseZeroNonceForFreshAccount {
			nonce = confirmedState.PendingNonceConsideringFreshAccount()
		} else {
			nonce = confirmedState.PendingNonce()
		}
		return nonce, confirmedState.Balance, nil
	}
	nonce, balance := queue.AccountState()
	return nonce, balance, nil
}

func (worker *queueWorker) checkSelpWithState(ctx context.Context, act *action.SealedEnvelope, pendingNonce uint64, balance *big.Int) error {
	return worker.checkSelpWithStateAndFrame(ctx, act, pendingNonce, balance, nil)
}

func (worker *queueWorker) checkSelpWithStateAndFrame(ctx context.Context, act *action.SealedEnvelope, pendingNonce uint64, balance *big.Int, frameRes *frameEvalResult) error {
	if act.Nonce() < pendingNonce {
		_actpoolMtc.WithLabelValues("nonceTooSmall").Inc()
		return action.ErrNonceTooLow
	}

	// Nonce exceeds current range
	if act.Nonce()-pendingNonce >= worker.ap.cfg.MaxNumActsPerAcct {
		hash, _ := act.Hash()
		log.L().Debug("Rejecting action because nonce is too large.",
			log.Hex("hash", hash[:]),
			zap.Uint64("startNonce", pendingNonce),
			zap.Uint64("actNonce", act.Nonce()))
		_actpoolMtc.WithLabelValues("nonceTooLarge").Inc()
		return action.ErrNonceTooHigh
	}

	// Nonce must be continuous for blob tx
	if len(act.BlobHashes()) > 0 {
		pendingNonceInPool, ok := worker.PendingNonce(act.SenderAddress())
		if !ok {
			pendingNonceInPool = pendingNonce
		}
		if act.Nonce() > pendingNonceInPool {
			_actpoolMtc.WithLabelValues("nonceTooLarge").Inc()
			return errors.Wrapf(action.ErrNonceTooHigh, "nonce %d is larger than pending nonce %d", act.Nonce(), pendingNonceInPool)
		}
	}

	if act.TxType() == action.FrameTxType {
		if !protocol.MustGetFeatureCtx(ctx).EnableHegotaPQ {
			return errors.Wrap(action.ErrInvalidAct, "frame transaction is not enabled")
		}
		if frameRes == nil || frameRes.maxCost == nil {
			return errors.Wrap(action.ErrInvalidAct, "missing frame tx admission evaluation")
		}
		cost := frameRes.maxCost
		var replacedHash *hash.Hash256
		worker.mu.RLock()
		if q := worker.accountActs.Account(act.SenderAddress().String()); q != nil {
			if prev := q.ActionByNonce(act.Nonce()); prev != nil {
				if ph, herr := prev.Hash(); herr == nil {
					replacedHash = &ph
				}
			}
		}
		worker.mu.RUnlock()
		if !frameRes.external {
			senderAvail := new(big.Int).Sub(balance, worker.ap.reservedFramePayerCost(act.SenderAddress().String(), replacedHash))
			if senderAvail.Cmp(cost) < 0 {
				_actpoolMtc.WithLabelValues("insufficientBalance").Inc()
				return action.ErrInsufficientFunds
			}
			return nil
		}
		payerAddr, err := address.FromString(frameRes.payer)
		if err != nil {
			return errors.Wrap(action.ErrAddress, err.Error())
		}
		acc, err := accountutil.AccountState(ctx, worker.ap.sf, payerAddr)
		if err != nil {
			return err
		}
		avail := new(big.Int).Sub(acc.Balance, worker.ap.reservedFramePayerCost(frameRes.payer, replacedHash))
		if avail.Cmp(cost) < 0 {
			_actpoolMtc.WithLabelValues("insufficientBalance").Inc()
			return action.ErrInsufficientFunds
		}
		return nil
	}

	if cost, err := senderFundedCost(act); err != nil {
		return err
	} else if new(big.Int).Sub(balance, worker.ap.externalSponsoredCost(act.SenderAddress().String())).Cmp(cost) < 0 {
		_actpoolMtc.WithLabelValues("insufficientBalance").Inc()
		sender := act.SenderAddress().String()
		actHash, _ := act.Hash()
		log.L().Debug("insufficient balance for action",
			zap.String("actionHash", hex.EncodeToString(actHash[:])),
			zap.String("cost", cost.String()),
			zap.String("balance", balance.String()),
			zap.String("sender", sender),
		)
		return action.ErrInsufficientFunds
	}
	return nil
}

func (worker *queueWorker) putAction(ctx context.Context, sender string, act *action.SealedEnvelope, pendingNonce uint64, confirmedBalance *big.Int) error {
	return worker.putActionWithFrame(ctx, sender, act, pendingNonce, confirmedBalance, nil)
}

const (
	// _maxFrameTxPerAccount bounds executable EIP-8141 FrameTxs per sender so one
	// account cannot accumulate thousands of unpaid FrameTxs.
	_maxFrameTxPerAccount = 16
	// _maxFrameTxPerPayer bounds executable EIP-8141 FrameTxs per authenticated
	// fee payer (IIP-64 §8.2). Gapped transactions are counted separately so
	// future-nonce txs from arbitrary senders cannot block a public paymaster.
	_maxFrameTxPerPayer = 16
	// _maxGappedFrameTxPerAccount, _maxGappedFrameTxPerPayer, and
	// _maxGappedFrameTxPerPool bound queued future-nonce (unexecutable) FrameTxs
	// separately from executable transactions.
	_maxGappedFrameTxPerAccount = 2
	_maxGappedFrameTxPerPayer   = 4
	_maxGappedFrameTxPerPool    = 64
	// _maxFrameTxRevalidatePerBlock and _maxFrameTxRevalidateBudget cap per-block
	// off-lock FrameTx revalidation work during Reset; transactions beyond the
	// budget stay in the pool marked needsReval for prioritized revalidation
	// ahead of periodic blockDep checks on the next block.
	_maxFrameTxRevalidatePerBlock  = 32
	_maxFrameTxRevalidateMinUrgent = 4
	_maxFrameTxRevalidateBudget    = 50 * time.Millisecond
)

func (worker *queueWorker) putActionWithFrame(ctx context.Context, sender string, act *action.SealedEnvelope, pendingNonce uint64, confirmedBalance *big.Int, frameRes *frameEvalResult) error {
	actHash, err := act.Hash()
	if err != nil {
		return err
	}
	intrinsicGas, err := act.IntrinsicGas()
	if err != nil {
		return err
	}
	worker.mu.Lock()
	// Admission validated act against the block that followed the tip when
	// Add was called. A block committed since may have crossed the blob
	// sunset, and Reset, which evicts blobs from the fork on, may already
	// have run on this queue; it takes the same lock, so checking the gate
	// for the block that follows the tip now keeps a blob validated just
	// before the fork from slipping in behind it.
	if act.HasBlob() && worker.ap.blobDisabledForNextBlock() {
		worker.mu.Unlock()
		_actpoolMtc.WithLabelValues("blobTxDisabled").Inc()
		return errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled")
	}
	// Lock order is worker -> admission -> validator. Hold admission through
	// OnAdded so different shards cannot spend the same available blob slots.
	// Removals and non-blob additions can only release budget, so they
	// need only the validator lock and do not serialize across shards.
	if v := worker.ap.blobValidator; v != nil && len(act.BlobHashes()) > 0 {
		v.admissionMu.Lock()
		defer v.admissionMu.Unlock()
		if err := v.Validate(ctx, act); err != nil {
			worker.mu.Unlock()
			return err
		}
	}
	// Recheck under the worker lock: every action with this hash has this
	// sender, so its admission is serialized here. A hash stays indexed until
	// its removal has finished (see removeInvalidAct), even when the action
	// has already left the queue, so a resubmitted copy is refused here.
	var (
		replacedHash       *hash.Hash256
		queuedExecFrames   int
		queuedGappedFrames int
		isGappedFrame      bool
		promotedHashes     []hash.Hash256
	)
	pendingInPool := pendingNonce
	if q := worker.accountActs.Account(sender); q != nil {
		pendingInPool = q.PendingNonce()
		if prev := q.ActionByNonce(act.Nonce()); prev != nil {
			if ph, herr := prev.Hash(); herr == nil {
				replacedHash = &ph
			}
		}
		for _, existing := range q.AllActs() {
			if existing.TxType() == action.FrameTxType {
				if existing.Nonce() >= pendingInPool {
					queuedGappedFrames++
				} else {
					queuedExecFrames++
				}
			}
		}
		if act.Nonce() == pendingInPool {
			for n := pendingInPool + 1; ; n++ {
				next := q.ActionByNonce(n)
				if next == nil {
					break
				}
				if next.TxType() == action.FrameTxType {
					if nh, herr := next.Hash(); herr == nil {
						promotedHashes = append(promotedHashes, nh)
					}
				}
			}
		}
	}
	if act.TxType() == action.FrameTxType && act.Nonce() > pendingInPool {
		isGappedFrame = true
	}
	newExecFrames := queuedExecFrames + len(promotedHashes)
	if act.TxType() == action.FrameTxType && !isGappedFrame && replacedHash == nil {
		newExecFrames++
	}
	if _, exists := worker.ap.allActions.Get(actHash); exists {
		err = action.ErrExistedInPool
		_actpoolMtc.WithLabelValues("existedAction").Inc()
	} else if newExecFrames > _maxFrameTxPerAccount && (len(promotedHashes) > 0 || (act.TxType() == action.FrameTxType && !isGappedFrame && replacedHash == nil)) {
		err = errors.Wrapf(action.ErrTxPoolOverflow, "account %s reached max executable frame transactions (%d)", sender, _maxFrameTxPerAccount)
	} else if isGappedFrame && replacedHash == nil && queuedGappedFrames >= _maxGappedFrameTxPerAccount {
		err = errors.Wrapf(action.ErrTxPoolOverflow, "account %s reached max gapped frame transactions (%d)", sender, _maxGappedFrameTxPerAccount)
	} else {
		var promoted []hash.Hash256
		promoted, err = worker.ap.reserveFramePayer(ctx, actHash, act, confirmedBalance, replacedHash, frameRes, isGappedFrame, promotedHashes)
		if err == nil {
			err = worker.accountActs.PutAction(
				sender,
				worker.ap,
				pendingNonce,
				confirmedBalance,
				worker.ap.cfg.ActionExpiry,
				act,
			)
			if err != nil {
				if act.TxType() == action.FrameTxType {
					worker.ap.releaseFramePayer(actHash)
				}
				worker.ap.rollbackFramePromotion(promoted)
			} else if q := worker.accountActs.Account(sender); q != nil && (act.TxType() == action.FrameTxType || len(promoted) > 0) {
				// Reconcile gapped flags against the queue's post-Put pendingNonce.
				newPending := q.PendingNonce()
				for _, existing := range q.AllActs() {
					if existing.TxType() == action.FrameTxType {
						if eh, herr := existing.Hash(); herr == nil {
							worker.ap.setFrameGappedStatus(eh, existing.Nonce() >= newPending)
						}
					}
				}
			}
		}
	}
	if err == nil {
		// Track under the worker lock: Reset, PendingActions and eviction
		// reach this queue only under the same lock, so they cannot remove
		// the action before it is counted.
		worker.ap.trackAction(actHash, act, intrinsicGas)
		// Complete registration before eviction can acquire this worker lock.
		worker.ap.onAdded(ctx, act)
		isBlobTx := len(act.BlobHashes()) > 0 // only store blob tx
		if worker.ap.store != nil && isBlobTx {
			if err := worker.ap.store.Put(act); err != nil {
				log.L().Warn("failed to store action", zap.Error(err), log.Hex("hash", actHash[:]))
			}
		}

		if desAddress, ok := act.Destination(); ok && !strings.EqualFold(sender, desAddress) {
			if err := worker.ap.accountDesActs.addAction(act); err != nil {
				log.L().Debug("fail to add destination map", zap.Error(err))
			}
		}
	}
	worker.mu.Unlock()
	if err != nil {
		_actpoolMtc.WithLabelValues("failedPutActQueue").Inc()
		log.L().Debug("failed put action into ActQueue",
			zap.String("actionHash", hex.EncodeToString(actHash[:])),
			zap.Error(err))
		return err
	}

	return nil
}

func (worker *queueWorker) removeEmptyAccounts() {
	if worker.emptyAccounts.Count() == 0 {
		return
	}

	worker.emptyAccounts.Range(func(key, _ interface{}) error {
		worker.accountActs.DeleteIfEmpty(key.(string))
		return nil
	})

	worker.emptyAccounts.Reset()
}

func (worker *queueWorker) Reset(ctx context.Context) {
	worker.resetWithBaseFeeChange(ctx, false)
}

func (worker *queueWorker) resetWithBaseFeeChange(ctx context.Context, baseFeeChanged bool) {
	worker.resetWithSharedCache(ctx, baseFeeChanged, nil)
}

type cachedFingerprintEntry struct {
	fp accountStateFingerprint
	ok bool
}

func (worker *queueWorker) resetWithSharedCache(ctx context.Context, baseFeeChanged bool, sharedFPCache *sync.Map) {
	// Range reorders the account priority queue and the callback updates
	// account queues, so this needs the write lock.
	height := worker.ap.getBlockHeight(ctx)
	var nextBaseFee *big.Int
	if blkCtx, ok := protocol.GetBlockCtx(ctx); ok && blkCtx.BaseFee != nil {
		nextBaseFee = blkCtx.BaseFee
	}
	type frameCandidate struct {
		sender string
		payer  string
		act    *action.SealedEnvelope
		hash   hash.Hash256
		urgent bool
		tier   int // 0=watched state changed, 1=postponed needsReval, 2=blockDep-only
	}
	var allFrames []frameCandidate

	worker.mu.Lock()
	worker.accountActs.Range(func(from string, queue ActQueue) {
		addr, _ := address.FromString(from)
		confirmedState, err := accountutil.AccountState(ctx, worker.ap.sf, addr)
		if err != nil {
			log.L().Error("Error when removing confirmed actions", zap.Error(err))
			acts := queue.AllActs()
			queue.Reset()
			worker.ap.removeInvalidActs(acts)
			worker.emptyAccounts.Set(from, struct{}{})
			return
		}
		var pendingNonce uint64
		if protocol.MustGetFeatureCtx(ctx).UseZeroNonceForFreshAccount {
			pendingNonce = confirmedState.PendingNonceConsideringFreshAccount()
		} else {
			pendingNonce = confirmedState.PendingNonce()
		}
		// Remove all actions that are committed to new block
		acts := queue.UpdateAccountState(pendingNonce, confirmedState.Balance)
		if protocol.MustGetFeatureCtx(ctx).DisableBlobAndKZG {
			// Only after confirmed actions are gone: a blob action confirmed in
			// the last pre-sunset block must not evict the actions after it.
			acts = append(acts, evictBlobActs(queue)...)
		}
		acts2 := queue.UpdateQueue()
		worker.ap.removeInvalidActs(append(acts, acts2...))
		// Delete the queue entry if it becomes empty
		if queue.Empty() {
			worker.emptyAccounts.Set(from, struct{}{})
			return
		}
		// Collect lightweight FrameTx descriptors under lock; do ALL watched-account
		// state reads and EVM prefix revalidation OUTSIDE worker.mu so PendingActionMap
		// is never blocked.
		if worker.ap.frameEval != nil || nextBaseFee != nil {
			qPending := queue.PendingNonce()
			qActs := queue.AllActs()
			sort.Slice(qActs, func(i, j int) bool {
				return qActs[i].Nonce() < qActs[j].Nonce()
			})
			for _, act := range qActs {
				if act.TxType() != action.FrameTxType {
					continue
				}
				h, herr := act.Hash()
				if herr != nil {
					continue
				}
				worker.ap.setFrameGappedStatus(h, act.Nonce() >= qPending)
				payer := from
				if res, ok := worker.ap.framePayerReservationByHash(h); ok && res.payer != "" {
					payer = res.payer
				}
				allFrames = append(allFrames, frameCandidate{
					sender: from,
					payer:  payer,
					act:    act,
					hash:   h,
				})
			}
		}
	})
	worker.mu.Unlock()

	if len(allFrames) == 0 {
		return
	}

	type evictTarget struct {
		nonce uint64
		hash  hash.Hash256
	}
	type refreshedState struct {
		watched          map[string]accountStateFingerprint
		ecrecoverSigners []string
		blockDep         bool
		height           uint64
		maxGas           uint64
	}
	evictTargets := make(map[string]evictTarget)
	refreshedWatched := make(map[hash.Hash256]refreshedState)
	var deferredHashes []hash.Hash256

	// Off-lock fingerprint cache deduplicates repeated watched accounts (such as
	// shared paymasters or canonical verifiers) across all workers in the pool.
	localFPCache := make(map[string]cachedFingerprintEntry)
	currentFP := func(addrStr string) (accountStateFingerprint, bool) {
		if entry, ok := localFPCache[addrStr]; ok {
			return entry.fp, entry.ok
		}
		if sharedFPCache != nil {
			if raw, ok := sharedFPCache.Load(addrStr); ok {
				entry := raw.(cachedFingerprintEntry)
				localFPCache[addrStr] = entry
				return entry.fp, entry.ok
			}
		}
		addr, err := address.FromString(addrStr)
		if err != nil {
			entry := cachedFingerprintEntry{}
			localFPCache[addrStr] = entry
			return accountStateFingerprint{}, false
		}
		fp, ok := snapshotAccountFingerprint(ctx, worker.ap.sf, addr)
		entry := cachedFingerprintEntry{fp: fp, ok: ok}
		localFPCache[addrStr] = entry
		if sharedFPCache != nil {
			sharedFPCache.Store(addrStr, entry)
		}
		return fp, ok
	}

	var dirtyFrames []frameCandidate
	for _, cand := range allFrames {
		if prev, alreadyEvicting := evictTargets[cand.sender]; alreadyEvicting && cand.act.Nonce() >= prev.nonce {
			continue
		}
		res, hasRes := worker.ap.framePayerReservationByHash(cand.hash)
		// Cheap O(1) fee-budget recheck whenever next-block baseFee is known/changed:
		// evicts transactions whose MaxFee can no longer cover maxGas*nextBaseFee
		// or whose payer balance dropped below the required fee budget.
		if nextBaseFee != nil && (baseFeeChanged || !hasRes) {
			if !frameTxCoversBaseFee(cand.act, res.maxGas, nextBaseFee, res.payer, currentFP) {
				evictTargets[cand.sender] = evictTarget{
					nonce: cand.act.Nonce(),
					hash:  cand.hash,
				}
				continue
			}
		}
		if worker.ap.frameEval != nil {
			if dirty, tier := frameRevalTier(worker.ap, cand.hash, height, currentFP); dirty {
				cand.tier = tier
				cand.urgent = tier == 0
				dirtyFrames = append(dirtyFrames, cand)
			}
		}
	}

	// Priority + fair round-robin scheduling across payers and senders:
	//   Tier 0 (watched readAccounts state actually changed)
	//   -> Tier 1 (postponed needsReval from an earlier budget cutoff)
	//   -> Tier 2 (periodic blockDep-only rechecks).
	// Putting concrete watched-state changes in Tier 0 ahead of postponed slow
	// transactions ensures invalidated transactions are evicted immediately.
	if len(dirtyFrames) > 0 && worker.ap.frameEval != nil {
		var ordered []frameCandidate
		var startIdx int
		worker.mu.Lock()
		startIdx = worker.revalCursor
		worker.revalCursor++
		worker.mu.Unlock()

		for tier := 0; tier <= 2; tier++ {
			type group struct {
				key   string
				items []frameCandidate
			}
			groupMap := make(map[string]*group)
			var groupKeys []string
			for _, cand := range dirtyFrames {
				if cand.tier != tier {
					continue
				}
				k := cand.payer + "|" + cand.sender
				g, ok := groupMap[k]
				if !ok {
					g = &group{key: k}
					groupMap[k] = g
					groupKeys = append(groupKeys, k)
				}
				g.items = append(g.items, cand)
			}
			if len(groupKeys) == 0 {
				continue
			}
			sort.Strings(groupKeys)
			tierStart := startIdx % len(groupKeys)
			for round := 0; ; round++ {
				added := false
				for offset := 0; offset < len(groupKeys); offset++ {
					g := groupMap[groupKeys[(tierStart+offset)%len(groupKeys)]]
					if round < len(g.items) {
						ordered = append(ordered, g.items[round])
						added = true
					}
				}
				if !added {
					break
				}
			}
		}

		start := time.Now()
		revalidated := 0
		urgentDone := 0
		for _, cand := range ordered {
			if prev, alreadyEvicting := evictTargets[cand.sender]; alreadyEvicting && cand.act.Nonce() >= prev.nonce {
				continue
			}
			overCount := revalidated >= _maxFrameTxRevalidatePerBlock
			overTime := time.Since(start) >= _maxFrameTxRevalidateBudget && (!cand.urgent || urgentDone >= _maxFrameTxRevalidateMinUrgent)
			if overCount || overTime {
				// Keep over-budget FrameTxs in the pool and mark them pending
				// revalidation for Tier-0 priority on the next block.
				deferredHashes = append(deferredHashes, cand.hash)
				continue
			}
			revalidated++
			if cand.urgent {
				urgentDone++
			}
			frameRes, err := worker.ap.evaluateFrameTxAdmission(ctx, cand.act)
			if errors.Is(err, action.ErrFrameTxAdmissionTimeout) ||
				errors.Is(err, context.DeadlineExceeded) ||
				errors.Is(err, context.Canceled) {
				// Transient revalidation timeout/cancellation must not evict a
				// pooled FrameTx; keep it and schedule it for retry on the next block.
				deferredHashes = append(deferredHashes, cand.hash)
				continue
			}
			invalid := err != nil || frameRes == nil || frameRes.maxCost == nil || worker.ap.isBlackListed(frameRes.payer, height)
			if !invalid {
				if prev, ok := worker.ap.framePayerReservationByHash(cand.hash); ok && prev.payer != frameRes.payer {
					invalid = true
				}
			}
			if !invalid && frameRes.external {
				payerAddr, perr := address.FromString(frameRes.payer)
				if perr != nil {
					invalid = true
				} else if acc, aerr := accountutil.AccountState(ctx, worker.ap.sf, payerAddr); aerr != nil || acc.Balance.Cmp(frameRes.maxCost) < 0 {
					invalid = true
				}
			}
			if !invalid {
				refreshedWatched[cand.hash] = refreshedState{
					watched:          frameRes.watched,
					ecrecoverSigners: frameRes.ecrecoverSigners,
					blockDep:         frameRes.blockDep,
					height:           frameRes.validatedHeight,
					maxGas:           frameRes.maxGas,
				}
			} else {
				if prev, exists := evictTargets[cand.sender]; !exists || cand.act.Nonce() < prev.nonce {
					evictTargets[cand.sender] = evictTarget{
						nonce: cand.act.Nonce(),
						hash:  cand.hash,
					}
				}
			}
		}
	}

	if len(refreshedWatched) == 0 && len(deferredHashes) == 0 && len(evictTargets) == 0 {
		return
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	for h, rs := range refreshedWatched {
		worker.ap.updateFrameWatched(h, rs.watched, rs.ecrecoverSigners, rs.blockDep, rs.height, rs.maxGas)
	}
	for _, h := range deferredHashes {
		worker.ap.markFrameNeedsReval(h)
	}
	for sender, target := range evictTargets {
		queue := worker.accountActs.Account(sender)
		if queue == nil || queue.Empty() {
			continue
		}
		// Only evict if the failed candidate's exact hash still occupies target.nonce;
		// a concurrent valid replacement at the same nonce must not be evicted.
		if !queueHasActionHashAtNonce(queue, target.nonce, target.hash) {
			continue
		}
		evicted := evictFromNonceUp(queue, target.nonce)
		acts2 := queue.UpdateQueue()
		worker.ap.removeInvalidActs(append(evicted, acts2...))
		if queue.Empty() {
			worker.emptyAccounts.Set(sender, struct{}{})
		}
	}
}

func frameTxCoversBaseFee(act *action.SealedEnvelope, maxGas uint64, nextBaseFee *big.Int, payer string, currentFP func(string) (accountStateFingerprint, bool)) bool {
	if nextBaseFee == nil || nextBaseFee.Sign() <= 0 {
		return true
	}
	ethTx, err := act.ToEthTx()
	if err != nil {
		return false
	}
	ftx, ok := ethTx.FrameTxData()
	if !ok {
		return false
	}
	if maxGas == 0 {
		maxGas = ethTx.Gas()
	}
	bf256, overflow := uint256.FromBig(nextBaseFee)
	if overflow {
		return false
	}
	maxFee := ftx.Fees.MaxFee
	if maxFee == nil {
		maxFee = new(uint256.Int)
	}
	tip := ftx.Fees.MaxPriorityFeePerGas
	if tip == nil {
		tip = new(uint256.Int)
	}
	maxCost, _, ok := types.FrameTxFeeBudget(maxFee, tip, maxGas, 0, bf256, new(uint256.Int))
	if !ok {
		return false
	}
	if payer != "" {
		if fp, found := currentFP(payer); found && fp.balance != nil {
			if fp.balance.Cmp(maxCost.ToBig()) < 0 {
				return false
			}
		}
	}
	return true
}

// evictBlobActs removes the account's unconfirmed blob-carrying actions, which are invalid
// after the blob sunset, together with every action of a higher nonce, which
// can no longer execute behind the resulting nonce gap. Actions below the
// lowest blob nonce stay queued. The removed actions are returned so the caller
// can drop them from the pool indexes and store.
func evictBlobActs(queue ActQueue) []*action.SealedEnvelope {
	var (
		acts     = queue.AllActs()
		minNonce uint64
		found    bool
	)
	for _, act := range acts {
		if act.HasBlob() && (!found || act.Nonce() < minNonce) {
			minNonce, found = act.Nonce(), true
		}
	}
	if !found {
		return nil
	}
	n := 0
	for _, act := range acts {
		if act.Nonce() >= minNonce {
			n++
		}
	}
	// PopActionWithLargestNonce keeps both nonce heaps and the pending nonce
	// consistent; popping n times removes exactly the actions from minNonce up.
	evicted := make([]*action.SealedEnvelope, 0, n)
	for i := 0; i < n; i++ {
		evicted = append(evicted, queue.PopActionWithLargestNonce())
	}
	return evicted
}

func frameRevalTier(ap *actPool, h hash.Hash256, height uint64, currentFP func(string) (accountStateFingerprint, bool)) (bool, int) {
	res, ok := ap.framePayerReservationByHash(h)
	if !ok || len(res.watched) == 0 {
		return true, 0
	}
	for addrStr, prev := range res.watched {
		cur, ok := currentFP(addrStr)
		if !ok || !prev.equal(cur) {
			return true, 0
		}
	}
	if res.needsReval {
		return true, 1
	}
	if res.blockDep && height > res.validatedHeight {
		return true, 2
	}
	return false, 0
}

func frameWatchedStateChanged(ap *actPool, h hash.Hash256, height uint64, currentFP func(string) (accountStateFingerprint, bool)) bool {
	dirty, _ := frameRevalTier(ap, h, height, currentFP)
	return dirty
}

func queueHasActionHashAtNonce(queue ActQueue, nonce uint64, targetHash hash.Hash256) bool {
	for _, act := range queue.AllActs() {
		if act.Nonce() != nonce {
			continue
		}
		h, err := act.Hash()
		return err == nil && h == targetHash
	}
	return false
}

func evictFromNonceUp(queue ActQueue, minNonce uint64) []*action.SealedEnvelope {
	acts := queue.AllActs()
	n := 0
	for _, act := range acts {
		if act.Nonce() >= minNonce {
			n++
		}
	}
	if n == 0 {
		return nil
	}
	evicted := make([]*action.SealedEnvelope, 0, n)
	for i := 0; i < n; i++ {
		evicted = append(evicted, queue.PopActionWithLargestNonce())
	}
	return evicted
}

// PendingActions returns all accepted actions
func (worker *queueWorker) PendingActions(ctx context.Context) []*pendingActions {
	actionArr := make([]*pendingActions, 0)

	// Range reorders the account priority queue and the callback updates
	// account queues, so this needs the write lock.
	worker.mu.Lock()
	defer worker.mu.Unlock()
	worker.accountActs.Range(func(from string, queue ActQueue) {
		if queue.Empty() {
			return
		}
		// Remove the actions that are already timeout
		acts := queue.UpdateQueue()
		worker.ap.removeInvalidActs(acts)
		pd := queue.PendingActs(ctx)
		if len(pd) == 0 {
			return
		}
		actionArr = append(actionArr, &pendingActions{
			sender: from,
			acts:   pd,
		})
	})
	return actionArr
}

// AllActions returns the all actions of sender
func (worker *queueWorker) AllActions(sender address.Address) ([]*action.SealedEnvelope, bool) {
	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if actQueue := worker.accountActs.Account(sender.String()); actQueue != nil {
		acts := actQueue.AllActs()
		sort.Slice(acts, func(i, j int) bool {
			return acts[i].Nonce() < acts[j].Nonce()
		})
		return acts, true
	}
	return nil, false
}

// PendingNonce returns the pending nonce of sender
func (worker *queueWorker) PendingNonce(sender address.Address) (uint64, bool) {
	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if actQueue := worker.accountActs.Account(sender.String()); actQueue != nil {
		return actQueue.PendingNonce(), true
	}
	return 0, false
}

// ResetAccount resets account in the accountActs of worker
func (worker *queueWorker) ResetAccount(sender address.Address) []*action.SealedEnvelope {
	senderStr := sender.String()
	// PopAccount removes the account from the map and the priority queue, so
	// this is a writer and must not share the lock with the readers.
	worker.mu.Lock()
	actQueue := worker.accountActs.PopAccount(senderStr)
	worker.mu.Unlock()
	if actQueue != nil {
		pendingActs := actQueue.AllActs()
		actQueue.Reset()
		// emptyAccounts is thread safe on its own
		worker.emptyAccounts.Set(senderStr, struct{}{})
		return pendingActs
	}
	return nil
}

// RemoveAction removes only the action at nonce for sender if its hash matches
// targetHash, leaving any newer replacement at the same nonce and the sender's
// remaining queued actions intact.
func (worker *queueWorker) RemoveAction(sender address.Address, nonce uint64, targetHash hash.Hash256) *action.SealedEnvelope {
	senderStr := sender.String()
	worker.mu.Lock()
	defer worker.mu.Unlock()
	actQueue := worker.accountActs.Account(senderStr)
	if actQueue == nil {
		return nil
	}
	existing := actQueue.ActionByNonce(nonce)
	if existing == nil {
		return nil
	}
	existingHash, err := existing.Hash()
	if err != nil || existingHash != targetHash {
		return nil
	}
	remover, ok := actQueue.(interface {
		RemoveNonce(uint64) *action.SealedEnvelope
	})
	if !ok {
		return nil
	}
	removed := remover.RemoveNonce(nonce)
	if removed == nil {
		return nil
	}
	if actQueue.Empty() {
		worker.accountActs.PopAccount(senderStr)
		worker.emptyAccounts.Set(senderStr, struct{}{})
	} else {
		worker.accountActs.FixAccount(senderStr)
	}
	return removed
}
