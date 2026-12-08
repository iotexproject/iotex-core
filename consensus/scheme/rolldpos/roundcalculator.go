// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"slices"
	"sync"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

var errInvalidCurrentTime = errors.New("invalid current time")

// _abstainRounds is how many rounds past the current one a producer that lost
// track of its votes at a height sits out before it signs again
const _abstainRounds = 2

// knownDelegateCache caches the latest two epochs' delegate sets in memory so
// gossip broadcast admission can recognize delegates without querying tip state.
type knownDelegateCache struct {
	prefetchMu      sync.Mutex
	prefetchedEpoch uint64
	mu              sync.RWMutex
	epoch           uint64
	cur             map[string]struct{}
	prev            map[string]struct{}
}

func (k *knownDelegateCache) record(epoch uint64, delegates []string) {
	if k == nil || len(delegates) == 0 {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cur != nil && epoch < k.epoch {
		return
	}
	set := make(map[string]struct{}, len(delegates))
	for _, d := range delegates {
		set[d] = struct{}{}
	}
	if k.cur != nil && epoch > k.epoch {
		k.prev = k.cur
	}
	k.cur = set
	k.epoch = epoch
}

func (k *knownDelegateCache) contains(addr string) bool {
	if k == nil {
		return false
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	if _, ok := k.cur[addr]; ok {
		return true
	}
	_, ok := k.prev[addr]
	return ok
}

type roundCalculator struct {
	chain                ForkChain
	timeBasedRotation    bool
	rp                   *rolldpos.Protocol
	delegatesByEpochFunc NodesSelectionByEpochFunc
	proposersByEpochFunc NodesSelectionByEpochFunc
	beringHeight         uint64
	enforceRoundLock     bool
	knownDelegates       *knownDelegateCache
}

// UpdateRound updates previous roundCtx
func (c *roundCalculator) UpdateRound(round *roundCtx, height uint64, blockInterval time.Duration, now time.Time, toleratedOvertime time.Duration) (*roundCtx, error) {
	epochNum := round.EpochNum()
	epochStartHeight := round.EpochStartHeight()
	delegates := round.Delegates()
	proposers := round.Proposers()
	switch {
	case height < round.Height():
		return nil, errors.New("cannot update to a lower height")
	case height == round.Height():
		if now.Before(round.StartTime()) {
			return round, nil
		}
	default:
		if height >= round.NextEpochStartHeight() {
			// update the epoch
			epochNum = c.rp.GetEpochNum(height)
			epochStartHeight = c.rp.GetEpochHeight(epochNum)
			var err error
			if delegates, err = c.Delegates(height); err != nil {
				return nil, err
			}
			if proposers, err = c.Proposers(height); err != nil {
				return nil, err
			}
		}
	}
	roundNum, roundStartTime, err := c.roundInfo(height, blockInterval, now, toleratedOvertime)
	if err != nil {
		return nil, err
	}
	proposer, err := c.calculateProposer(height, roundNum, proposers)
	if err != nil {
		return nil, err
	}
	var status status
	var blockInLock []byte
	var proofOfLock []*endorsement.Endorsement
	var lockRound uint32
	var persisted *lockState
	if height == round.Height() {
		err = round.eManager.Cleanup(roundStartTime)
		if err != nil {
			return nil, err
		}
		status = round.status
		blockInLock = round.blockInLock
		proofOfLock = round.proofOfLock
		lockRound = round.lockRound
	} else {
		if c.enforceRoundLock && round.Height() == 0 {
			// first round after Start: a lock persisted for this height must
			// survive the restart, together with the locked block
			if ls := round.eManager.Lock(); ls != nil && ls.height == height {
				persisted = ls
			}
		}
		if persisted != nil {
			err = round.eManager.Cleanup(roundStartTime)
		} else {
			// the first height after the start (also when Prepare is retried
			// there) keeps an unreadable lock record; later heights clear it
			round.eManager.keepUnreadableLock = round.Height() == 0
			err = round.eManager.Cleanup(time.Time{})
		}
		if err != nil {
			return nil, err
		}
	}
	prevHash := c.chain.TipHash()
	newRound := &roundCtx{
		epochNum:             epochNum,
		epochStartHeight:     epochStartHeight,
		nextEpochStartHeight: c.rp.GetEpochHeight(epochNum + 1),
		delegates:            delegates,
		numOfDelegates:       round.numOfDelegates,
		proposers:            proposers,

		height:             height,
		roundNum:           roundNum,
		prevHash:           prevHash,
		proposer:           proposer,
		roundStartTime:     roundStartTime,
		nextRoundStartTime: roundStartTime.Add(blockInterval),
		eManager:           round.eManager,
		status:             status,
		blockInLock:        blockInLock,
		proofOfLock:        proofOfLock,
		lockRound:          lockRound,
		enforceLock:        c.enforceRoundLock,
	}
	if height == round.Height() {
		// blocks refused for their logs bloom stay registered through the
		// height, so their bound does too
		newRound.bloomRefusedKept = round.bloomRefusedKept
		newRound.bloomRefusedBlocks = round.bloomRefusedBlocks
	}
	if height == round.Height() && roundNum == round.roundNum {
		// the same round rebuilt: its proposal bounds still hold
		newRound.refusedProposal = round.refusedProposal
		newRound.failedProposal = round.failedProposal
		newRound.failedBackedProposals = round.failedBackedProposals
		newRound.proofOfLockVerdicts = round.proofOfLockVerdicts
		newRound.abstainedProposal = round.abstainedProposal
		newRound.bloomRefused = round.bloomRefused
	}
	if persisted != nil {
		if newRound.restoreLock(persisted) {
			log.L().Info("restored persisted round lock",
				zap.Uint64("height", height),
				zap.Uint32("lockRound", persisted.round),
				log.Hex("block", persisted.blkHash),
			)
		} else {
			// the lock this node held at the height is gone; it sits out the
			// rounds it may have voted in rather than vote there as if it
			// never had one. The record stays until the height moves on, so
			// that another restart at this height sits out again.
			log.L().Warn("failed to restore persisted round lock",
				zap.Uint64("height", height),
				zap.Uint32("lockRound", persisted.round),
				zap.Uint8("status", uint8(persisted.status)),
				log.Hex("block", persisted.blkHash),
			)
			round.eManager.markLockLost(height, roundNum+_abstainRounds)
		}
	}
	return newRound, nil
}

// Proposer returns the block producer of the round
func (c *roundCalculator) Proposer(height uint64, blockInterval time.Duration, roundStartTime time.Time) string {
	proposer, err := c.proposer(height, blockInterval, roundStartTime)
	if err != nil {
		log.L().Warn("Failed to get proposer", zap.Error(err))
		return ""
	}
	return proposer
}

// proposer is Proposer with the round calculation error preserved.
func (c *roundCalculator) proposer(height uint64, blockInterval time.Duration, roundStartTime time.Time) (string, error) {
	round, err := c.newRound(height, blockInterval, roundStartTime, nil, 0)
	if err != nil {
		return "", err
	}
	return round.Proposer(), nil
}

func (c *roundCalculator) IsDelegate(addr string, height uint64) bool {
	delegates, err := c.Delegates(height)
	if err != nil {
		log.L().Warn("Failed to get delegates", zap.Error(err))
		return false
	}
	return slices.Contains(delegates, addr)
}

// RoundInfo returns information of round by the given height and current time
func (c *roundCalculator) RoundInfo(
	height uint64,
	blockInterval time.Duration,
	now time.Time,
) (roundNum uint32, roundStartTime time.Time, err error) {
	return c.roundInfo(height, blockInterval, now, 0)
}

func (c *roundCalculator) roundInfo(
	height uint64,
	blockInterval time.Duration,
	now time.Time,
	toleratedOvertime time.Duration,
) (roundNum uint32, roundStartTime time.Time, err error) {
	var lastBlockTime time.Time
	if lastBlockTime, err = c.chain.BlockProposeTime(0); err != nil {
		return
	}
	if height > 1 {
		if height >= c.beringHeight {
			var lastBlkProposeTime time.Time
			if lastBlkProposeTime, err = c.chain.BlockProposeTime(height - 1); err != nil {
				return
			}
			lastBlockTime = lastBlockTime.Add(lastBlkProposeTime.Sub(lastBlockTime) / blockInterval * blockInterval)
		} else {
			var lastBlkCommitTime time.Time
			if lastBlkCommitTime, err = c.chain.BlockCommitTime(height - 1); err != nil {
				return
			}
			lastBlockTime = lastBlockTime.Add(lastBlkCommitTime.Sub(lastBlockTime) / blockInterval * blockInterval)
		}
	}
	if !lastBlockTime.Before(now) {
		// TODO: if this is the case, it is possible that the system time is far behind the time of other nodes.
		// better error handling may be needed on the caller side
		err = errors.Wrapf(
			errInvalidCurrentTime,
			"last block time %s is after than current time %s",
			lastBlockTime,
			now,
		)
		return
	}
	duration := now.Sub(lastBlockTime)
	if duration > blockInterval {
		roundNum = uint32(duration / blockInterval)
		if toleratedOvertime == 0 || duration%blockInterval < toleratedOvertime {
			roundNum--
		}
	}
	roundStartTime = lastBlockTime.Add(time.Duration(roundNum+1) * blockInterval)

	return roundNum, roundStartTime, nil
}

// Delegates returns list of delegates at given height
func (c *roundCalculator) Delegates(height uint64) ([]string, error) {
	epochNum := c.rp.GetEpochNum(height)
	prevHash := c.chain.TipHash()
	delegates, err := c.delegatesByEpochFunc(epochNum, prevHash[:])
	if err == nil {
		c.knownDelegates.record(epochNum, delegates)
	}
	return delegates, err
}

// warmNextEpochOnCommit warms gossip admission from the last block's committed
// state, where native staking makes the next epoch's delegates available. Fork
// calculators share the cached sets and prefetch bookkeeping.
func (c *roundCalculator) warmNextEpochOnCommit(committedHeight uint64) {
	if c == nil || c.rp == nil || c.chain == nil || committedHeight == 0 || c.knownDelegates == nil {
		return
	}
	k := c.knownDelegates
	epoch := c.rp.GetEpochNum(committedHeight)
	if committedHeight != c.rp.GetEpochLastBlockHeight(epoch) {
		return
	}
	nextEpoch := epoch + 1
	k.prefetchMu.Lock()
	defer k.prefetchMu.Unlock()
	if nextEpoch <= k.prefetchedEpoch {
		return
	}
	prevHash := c.chain.TipHash()
	delegates, err := c.delegatesByEpochFunc(nextEpoch, prevHash[:])
	if err == nil && len(delegates) > 0 {
		k.record(nextEpoch, delegates)
		k.prefetchedEpoch = nextEpoch
	}
}

// IsKnownDelegate reports whether addr is in the last cached epoch delegate sets
// without touching chain or state storage.
func (c *roundCalculator) IsKnownDelegate(addr string) bool {
	return c.knownDelegates.contains(addr)
}

// Proposers returns list of candidate proposers at given height
func (c *roundCalculator) Proposers(height uint64) ([]string, error) {
	epochNum := c.rp.GetEpochNum(height)
	prevHash := c.chain.TipHash()
	return c.proposersByEpochFunc(epochNum, prevHash[:])
}

// NewRoundWithToleration starts new round with tolerated over time
func (c *roundCalculator) NewRoundWithToleration(
	height uint64,
	blockInterval time.Duration,
	now time.Time,
	eManager *endorsementManager,
	toleratedOvertime time.Duration,
) (round *roundCtx, err error) {
	return c.newRound(height, blockInterval, now, eManager, toleratedOvertime)
}

// NewRound starts new round and returns roundCtx
func (c *roundCalculator) NewRound(
	height uint64,
	blockInterval time.Duration,
	now time.Time,
	eManager *endorsementManager,
) (round *roundCtx, err error) {
	return c.newRound(height, blockInterval, now, eManager, 0)
}

func (c *roundCalculator) newRound(
	height uint64,
	blockInterval time.Duration,
	now time.Time,
	eManager *endorsementManager,
	toleratedOvertime time.Duration,
) (round *roundCtx, err error) {
	epochNum := uint64(0)
	epochStartHeight := uint64(0)
	var delegates, proposers []string
	var roundNum uint32
	var proposer string
	var roundStartTime time.Time
	if height != 0 {
		epochNum = c.rp.GetEpochNum(height)
		epochStartHeight = c.rp.GetEpochHeight(epochNum)
		if delegates, err = c.Delegates(height); err != nil {
			return
		}
		if proposers, err = c.Proposers(height); err != nil {
			return
		}
		if roundNum, roundStartTime, err = c.roundInfo(height, blockInterval, now, toleratedOvertime); err != nil {
			return
		}
		if proposer, err = c.calculateProposer(height, roundNum, proposers); err != nil {
			return
		}
	}
	if eManager == nil {
		if eManager, err = newEndorsementManager(nil, nil); err != nil {
			return nil, err
		}
	}
	prevHash := c.chain.TipHash()
	round = &roundCtx{
		epochNum:             epochNum,
		epochStartHeight:     epochStartHeight,
		nextEpochStartHeight: c.rp.GetEpochHeight(epochNum + 1),
		numOfDelegates:       c.rp.NumDelegates(),
		delegates:            delegates,
		proposers:            proposers,

		height:             height,
		roundNum:           roundNum,
		prevHash:           prevHash,
		proposer:           proposer,
		eManager:           eManager,
		roundStartTime:     roundStartTime,
		nextRoundStartTime: roundStartTime.Add(blockInterval),
		status:             _open,
		enforceLock:        c.enforceRoundLock,
	}
	eManager.SetIsMarjorityFunc(round.EndorsedByMajority)

	return round, nil
}

// calculateProposer calulates proposer according to height and round number
func (c *roundCalculator) calculateProposer(
	height uint64,
	round uint32,
	proposers []string,
) (proposer string, err error) {
	// TODO use number of proposers
	numProposers := c.rp.NumDelegates()
	if numProposers != uint64(len(proposers)) {
		err = errors.New("invalid proposer list")
		return
	}
	idx := height
	if c.timeBasedRotation {
		idx += uint64(round)
	}
	proposer = proposers[idx%numProposers]
	return
}

func (c *roundCalculator) Fork(fork ForkChain) *roundCalculator {
	return &roundCalculator{
		chain:                fork,
		timeBasedRotation:    c.timeBasedRotation,
		rp:                   c.rp,
		delegatesByEpochFunc: c.delegatesByEpochFunc,
		proposersByEpochFunc: c.proposersByEpochFunc,
		beringHeight:         c.beringHeight,
		enforceRoundLock:     c.enforceRoundLock,
		knownDelegates:       c.knownDelegates,
	}
}
