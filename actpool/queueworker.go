package actpool

import (
	"context"
	"encoding/hex"
	"math/big"
	"sort"
	"strings"
	"sync"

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
		if !frameRes.external {
			senderAvail := new(big.Int).Sub(balance, worker.ap.externalSponsoredCost(act.SenderAddress().String()))
			if senderAvail.Cmp(cost) < 0 {
				_actpoolMtc.WithLabelValues("insufficientBalance").Inc()
				return action.ErrInsufficientFunds
			}
			return nil
		}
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
	var replacedHash *hash.Hash256
	if q := worker.accountActs.Account(sender); q != nil {
		if prev := q.ActionByNonce(act.Nonce()); prev != nil {
			if ph, herr := prev.Hash(); herr == nil {
				replacedHash = &ph
			}
		}
	}
	if _, exists := worker.ap.allActions.Get(actHash); exists {
		err = action.ErrExistedInPool
		_actpoolMtc.WithLabelValues("existedAction").Inc()
	} else if err = worker.ap.reserveFramePayer(ctx, actHash, act, confirmedBalance, replacedHash, frameRes); err == nil {
		err = worker.accountActs.PutAction(
			sender,
			worker.ap,
			pendingNonce,
			confirmedBalance,
			worker.ap.cfg.ActionExpiry,
			act,
		)
		if err != nil {
			worker.ap.releaseFramePayer(actHash)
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
	// Range reorders the account priority queue and the callback updates
	// account queues, so this needs the write lock.
	worker.mu.Lock()
	defer worker.mu.Unlock()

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
		acts = append(acts, evictInvalidFrameActs(ctx, worker.ap, queue)...)
		acts2 := queue.UpdateQueue()
		worker.ap.removeInvalidActs(append(acts, acts2...))
		// Delete the queue entry if it becomes empty
		if queue.Empty() {
			worker.emptyAccounts.Set(from, struct{}{})
		}
	})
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

// evictInvalidFrameActs revalidates queued EIP-8141 FrameTxs against the latest
// committed state (catching key rotations, delegation locks, blacklisted payers,
// or drained sponsor balances) and evicts from the first invalid FrameTx upward.
func evictInvalidFrameActs(ctx context.Context, ap *actPool, queue ActQueue) []*action.SealedEnvelope {
	if ap == nil || ap.frameEval == nil {
		return nil
	}
	acts := queue.AllActs()
	hasFrameTx := false
	for _, act := range acts {
		if act.TxType() == action.FrameTxType {
			hasFrameTx = true
			break
		}
	}
	if !hasFrameTx {
		return nil
	}
	sort.Slice(acts, func(i, j int) bool {
		return acts[i].Nonce() < acts[j].Nonce()
	})
	height := ap.getBlockHeight(ctx)
	var (
		minNonce uint64
		found    bool
	)
	for _, act := range acts {
		if act.TxType() != action.FrameTxType {
			continue
		}
		payerAddr, maxCost, err := ap.frameEval.EvaluateFrameTx(ctx, act)
		invalid := err != nil || payerAddr == nil || maxCost == nil || ap.isBlackListed(payerAddr.String(), height)
		if !invalid {
			if h, herr := act.Hash(); herr == nil {
				if prev, ok := ap.framePayerReservationByHash(h); ok && prev.payer != payerAddr.String() {
					invalid = true
				}
			}
		}
		if !invalid && !address.Equal(payerAddr, act.SenderAddress()) {
			acc, aerr := accountutil.AccountState(ctx, ap.sf, payerAddr)
			if aerr != nil || acc.Balance.Cmp(maxCost) < 0 {
				invalid = true
			}
		}
		if invalid {
			minNonce, found = act.Nonce(), true
			break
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
