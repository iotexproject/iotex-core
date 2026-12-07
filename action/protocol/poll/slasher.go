// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package poll

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"strconv"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-election/util"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote/candidatesutil"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
)

// Slasher is the module to slash candidates
type Slasher struct {
	productivity          Productivity
	getCandidates         GetCandidates
	getProbationList      GetProbationList
	getUnprodDelegate     GetUnproductiveDelegate
	indexer               *CandidateIndexer
	numCandidateDelegates uint64
	numDelegates          uint64
	prodThreshold         uint64
	probationEpochPeriod  uint64
	maxProbationPeriod    uint64
	probationIntensity    uint32
}

// NewSlasher returns a new Slasher
func NewSlasher(
	productivity Productivity,
	getCandidates GetCandidates,
	getProbationList GetProbationList,
	getUnprodDelegate GetUnproductiveDelegate,
	indexer *CandidateIndexer,
	numCandidateDelegates, numDelegates, thres, koPeriod, maxKoPeriod uint64,
	koIntensity uint32,
) (*Slasher, error) {
	return &Slasher{
		productivity:          productivity,
		getCandidates:         getCandidates,
		getProbationList:      getProbationList,
		getUnprodDelegate:     getUnprodDelegate,
		indexer:               indexer,
		numCandidateDelegates: numCandidateDelegates,
		numDelegates:          numDelegates,
		prodThreshold:         thres,
		probationEpochPeriod:  koPeriod,
		maxProbationPeriod:    maxKoPeriod,
		probationIntensity:    koIntensity,
	}, nil
}

// CreateGenesisStates creates genesis state for slasher
func (sh *Slasher) CreateGenesisStates(ctx context.Context, sm protocol.StateManager, indexer *CandidateIndexer) error {
	g := genesis.MustExtractGenesisContext(ctx)
	if g.IsEaster(uint64(1)) {
		if err := setNextEpochProbationList(sm,
			indexer,
			uint64(1),
			vote.NewProbationList(sh.probationIntensity)); err != nil {
			return err
		}
	}
	return nil
}

// CreatePreStates is to setup probation list
func (sh *Slasher) CreatePreStates(ctx context.Context, sm protocol.StateManager, indexer *CandidateIndexer) error {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	featureWithHeightCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	epochNum := rp.GetEpochNum(blkCtx.BlockHeight)
	epochStartHeight := rp.GetEpochHeight(epochNum)
	epochLastHeight := rp.GetEpochLastBlockHeight(epochNum)
	nextEpochStartHeight := rp.GetEpochHeight(epochNum + 1)
	if featureCtx.UpdateBlockMeta {
		if err := sh.updateCurrentBlockMeta(ctx, sm); err != nil {
			return errors.Wrap(err, "failed to update current epoch meta")
		}
	}
	if blkCtx.BlockHeight == epochLastHeight && featureWithHeightCtx.CalculateProbationList(nextEpochStartHeight) {
		// if the block height is the end of epoch and next epoch is after the Easter height, calculate probation list for probation and write into state DB
		unqualifiedList, err := sh.CalculateProbationList(ctx, sm, epochNum+1)
		if err != nil {
			return err
		}
		if err := setNextEpochProbationList(sm, indexer, nextEpochStartHeight, unqualifiedList); err != nil {
			return err
		}
	}
	if blkCtx.BlockHeight == epochStartHeight && featureWithHeightCtx.CalculateProbationList(epochStartHeight) {
		prevHeight, err := shiftCandidates(sm)
		if err != nil {
			return err
		}
		afterHeight, err := shiftProbationList(sm)
		if err != nil {
			return err
		}
		if prevHeight != afterHeight {
			return errors.Wrap(ErrInconsistentHeight, "shifting candidate height is not same as shifting probation height")
		}
	}
	if g, hasGen := genesis.ExtractGenesisContext(ctx); hasGen && g.QConDualBlockHeight != math.MaxUint64 {
		atEpochBoundary := blkCtx.BlockHeight == epochStartHeight && epochStartHeight >= g.QConDualBlockHeight
		atMidEpochDual := epochStartHeight < g.QConDualBlockHeight && g.QConDualBlockHeight <= epochLastHeight && blkCtx.BlockHeight == g.QConDualBlockHeight
		if atEpochBoundary || atMidEpochDual {
			if err := sh.freezeQConReadyForEpoch(ctx, sm, indexer, epochStartHeight, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func qconReadyStateKey(epochStartHeight uint64) hash.Hash256 {
	return candidatesutil.ConstructKey(fmt.Sprintf("QConReady.%d", epochStartHeight))
}

func readQConReadyListFromSR(sr protocol.StateReader, epochStartHeight uint64) (state.CandidateList, bool, error) {
	if sr == nil {
		return nil, false, nil
	}
	var readyList state.CandidateList
	key := qconReadyStateKey(epochStartHeight)
	if _, err := sr.State(&readyList, protocol.KeyOption(key[:]), protocol.NamespaceOption(protocol.SystemNamespace)); err != nil {
		if errors.Cause(err) == state.ErrStateNotExist || errors.Is(err, state.ErrStateNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return readyList, true, nil
}

func (sh *Slasher) freezeQConReadyForEpoch(ctx context.Context, sm protocol.StateManager, indexer *CandidateIndexer, epochStartHeight uint64, readFromNext bool) error {
	if sh == nil || sh.getCandidates == nil || sm == nil {
		return nil
	}
	reg, ok := protocol.GetRegistry(ctx)
	if !ok {
		return nil
	}
	rp := rolldpos.FindProtocol(reg)
	if rp == nil {
		return nil
	}
	epochLastHeight := rp.GetEpochLastBlockHeight(rp.GetEpochNum(epochStartHeight))
	if !isQConDualPollActive(ctx, sm, epochLastHeight) {
		return nil
	}
	loadCandidatesLegacy := false
	if fwCtx, ok := protocol.GetFeatureWithHeightCtx(ctx); ok {
		if fwCtx.LoadCandidatesLegacy != nil {
			loadCandidatesLegacy = fwCtx.LoadCandidatesLegacy(epochStartHeight)
		} else if fwCtx.CalculateProbationList != nil {
			loadCandidatesLegacy = !fwCtx.CalculateProbationList(epochStartHeight)
		}
	} else if g, ok := genesis.ExtractGenesisContext(ctx); ok {
		loadCandidatesLegacy = !g.IsEaster(epochStartHeight)
	}
	cands, _, err := sh.getCandidates(sm, epochStartHeight, loadCandidatesLegacy, readFromNext && !loadCandidatesLegacy)
	if err != nil {
		if errors.Cause(err) == state.ErrStateNotExist || errors.Is(err, state.ErrStateNotExist) {
			return nil
		}
		return err
	}
	readyList, err := buildQConReadyList(ctx, sm, cands, epochStartHeight)
	if err != nil {
		return err
	}
	key := qconReadyStateKey(epochStartHeight)
	if _, err := sm.PutState(&readyList, protocol.KeyOption(key[:]), protocol.NamespaceOption(protocol.SystemNamespace)); err != nil {
		return err
	}
	if indexer != nil {
		if err := indexer.PutQConReadyList(epochStartHeight, &readyList); err != nil {
			return err
		}
	}
	return nil
}

func (sh *Slasher) resolveFrozenOrBoundaryQConReadySet(
	ctx context.Context,
	sr protocol.StateReader,
	cands state.CandidateList,
	targetEpochStartHeight, targetEpochEnd, srHeight uint64,
	readFromNext bool,
) (map[string]bool, error) {
	if len(cands) == 0 || !isQConDualPollActive(ctx, sr, targetEpochEnd) {
		return nil, nil
	}
	readyList, found, err := readQConReadyListFromSR(sr, targetEpochStartHeight)
	if err != nil {
		return nil, err
	}
	if found {
		return candidateReadyMap(readyList), nil
	}
	if readFromNext {
		liveReady, err := buildQConReadyList(ctx, sr, cands, srHeight)
		if err != nil {
			return nil, err
		}
		return candidateReadyMap(liveReady), nil
	}
	// Transition epoch only: before blk == QConDualBlockHeight executes, consensus/committee
	// freeze reads at QConDualBlockHeight - 1 (or pre-tx QConDualBlockHeight) before the
	// transition freeze record has been written. Never consult live mid-epoch guards before
	// QConDualBlockHeight - 1 or after the transition block freezes state.
	if g, ok := genesis.ExtractGenesisContext(ctx); ok &&
		g.QConDualBlockHeight != math.MaxUint64 &&
		targetEpochStartHeight < g.QConDualBlockHeight &&
		g.QConDualBlockHeight <= targetEpochEnd {
		dualBoundary := uint64(0)
		if g.QConDualBlockHeight > 0 {
			dualBoundary = g.QConDualBlockHeight - 1
		}
		if srHeight >= dualBoundary && srHeight <= g.QConDualBlockHeight {
			liveReady, err := buildQConReadyList(ctx, sr, cands, srHeight)
			if err != nil {
				return nil, err
			}
			return candidateReadyMap(liveReady), nil
		}
	}
	return nil, nil
}

// ReadState defines slasher's read methods.
func (sh *Slasher) ReadState(
	ctx context.Context,
	sr protocol.StateReader,
	indexer *CandidateIndexer,
	method []byte,
	args ...[]byte,
) ([]byte, uint64, error) {
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	targetHeight, err := sr.Height()
	if err != nil {
		return nil, uint64(0), err
	}
	epochNum := rp.GetEpochNum(targetHeight)
	epochStartHeight := rp.GetEpochHeight(epochNum)
	if len(args) != 0 {
		epochNumArg, err := strconv.ParseUint(string(args[0]), 10, 64)
		if err != nil {
			return nil, uint64(0), err
		}
		if indexer == nil {
			// consistency check between sr.height and epochNumArg in case of using state reader(not indexer)
			if epochNum != epochNumArg {
				return nil, uint64(0), errors.New("Slasher ReadState arg epochNumber should be same as state reader height, need to set argument/height consistently")
			}
		}
		epochStartHeight = rp.GetEpochHeight(epochNumArg)
	}
	switch string(method) {
	case "CandidatesByEpoch":
		if indexer != nil {
			candidates, err := sh.GetCandidatesFromIndexer(ctx, epochStartHeight)
			if err == nil {
				data, err := candidates.Serialize()
				if err != nil {
					return nil, uint64(0), err
				}
				return data, epochStartHeight, nil
			}
			if err != nil && errors.Cause(err) != ErrIndexerNotExist {
				return nil, uint64(0), err
			}
		}
		candidates, height, err := sh.GetCandidates(ctx, sr, false)
		if err != nil {
			return nil, uint64(0), err
		}
		data, err := candidates.Serialize()
		if err != nil {
			return nil, uint64(0), err
		}
		return data, height, nil
	case "BlockProducersByEpoch":
		if indexer != nil {
			blockProducers, err := sh.GetBPFromIndexer(ctx, epochStartHeight)
			if err == nil {
				data, err := blockProducers.Serialize()
				if err != nil {
					return nil, uint64(0), err
				}
				return data, epochStartHeight, nil
			}
			if err != nil && errors.Cause(err) != ErrIndexerNotExist {
				return nil, uint64(0), err
			}
		}
		bp, height, err := sh.GetBlockProducers(ctx, sr, false)
		if err != nil {
			return nil, uint64(0), err
		}
		data, err := bp.Serialize()
		if err != nil {
			return nil, uint64(0), err
		}
		return data, height, nil
	case "ActiveBlockProducersByEpoch":
		if indexer != nil {
			activeBlockProducers, err := sh.GetABPFromIndexer(ctx, epochStartHeight)
			if err == nil {
				data, err := activeBlockProducers.Serialize()
				if err != nil {
					return nil, uint64(0), err
				}
				return data, epochStartHeight, nil
			}
			if err != nil && errors.Cause(err) != ErrIndexerNotExist {
				return nil, uint64(0), err
			}
		}
		abp, height, err := sh.GetActiveBlockProducers(ctx, sr, false)
		if err != nil {
			return nil, uint64(0), err
		}
		data, err := abp.Serialize()
		if err != nil {
			return nil, uint64(0), err
		}
		return data, height, nil
	case "ProbationListByEpoch":
		if indexer != nil {
			probationList, err := indexer.ProbationList(epochStartHeight)
			if err == nil {
				data, err := probationList.Serialize()
				if err != nil {
					return nil, uint64(0), err
				}
				return data, epochStartHeight, nil
			}
			if err != nil && errors.Cause(err) != ErrIndexerNotExist {
				return nil, uint64(0), err
			}
		}
		probationList, height, err := sh.GetProbationList(ctx, sr, false)
		if err != nil {
			return nil, uint64(0), err
		}
		data, err := probationList.Serialize()
		if err != nil {
			return nil, uint64(0), err
		}
		return data, height, nil
	default:
		return nil, uint64(0), errors.New("corresponding method isn't found")
	}
}

func (sh *Slasher) getCandidatesWithReadySet(ctx context.Context, sr protocol.StateReader, readFromNext bool) (state.CandidateList, uint64, map[string]bool, error) {
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	featureWithHeightCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	targetHeight, err := sr.Height()
	if err != nil {
		return nil, uint64(0), nil, err
	}
	// make sure it's epochStartHeight
	targetEpochStartHeight := rp.GetEpochHeight(rp.GetEpochNum(targetHeight))
	if readFromNext {
		targetEpochNum := rp.GetEpochNum(targetEpochStartHeight) + 1
		targetEpochStartHeight = rp.GetEpochHeight(targetEpochNum) // next epoch start height
	}
	calculate := !featureWithHeightCtx.CalculateProbationList(targetEpochStartHeight)
	candidates, stateHeight, err := sh.getCandidates(sr, targetEpochStartHeight, calculate, readFromNext)
	if err != nil {
		return nil, uint64(0), nil, errors.Wrapf(err, "failed to get candidates at height %d", targetEpochStartHeight)
	}
	// to catch the corner case that since the new block is committed, shift occurs in the middle of processing the request
	if rp.GetEpochNum(targetEpochStartHeight) < rp.GetEpochNum(stateHeight) {
		return nil, uint64(0), nil, errors.Wrap(ErrInconsistentHeight, "state factory epoch number became larger than target epoch number")
	}
	targetEpochEnd := rp.GetEpochLastBlockHeight(rp.GetEpochNum(targetEpochStartHeight))
	if calculate {
		readySet, err := sh.resolveFrozenOrBoundaryQConReadySet(ctx, sr, candidates, targetEpochStartHeight, targetEpochEnd, targetHeight, readFromNext)
		if err != nil {
			return nil, uint64(0), nil, err
		}
		return prioritizeQConReadyCandidatesWithMap(candidates, readySet), stateHeight, readySet, nil
	}
	// After Easter height, probation unqualified delegates based on productivity
	unqualifiedList, _, err := sh.GetProbationList(ctx, sr, readFromNext)
	if err != nil {
		return nil, uint64(0), nil, errors.Wrapf(err, "failed to get probation list at height %d", targetEpochStartHeight)
	}
	// recalculate the voting power for probationlist delegates
	fallbackEmptyIdentity := featureWithHeightCtx.EnableQConStageA != nil && featureWithHeightCtx.EnableQConStageA(targetEpochStartHeight)
	filteredCandidate, err := filterCandidates(candidates, unqualifiedList, targetEpochStartHeight, featureWithHeightCtx.CandidateWithoutIdentity(targetEpochStartHeight), fallbackEmptyIdentity)
	if err != nil {
		return nil, uint64(0), nil, err
	}
	readySet, err := sh.resolveFrozenOrBoundaryQConReadySet(ctx, sr, filteredCandidate, targetEpochStartHeight, targetEpochEnd, targetHeight, readFromNext)
	if err != nil {
		return nil, uint64(0), nil, err
	}
	return prioritizeQConReadyCandidatesWithMap(filteredCandidate, readySet), stateHeight, readySet, nil
}

// GetCandidates returns filtered candidate list
func (sh *Slasher) GetCandidates(ctx context.Context, sr protocol.StateReader, readFromNext bool) (state.CandidateList, uint64, error) {
	cands, height, _, err := sh.getCandidatesWithReadySet(ctx, sr, readFromNext)
	return cands, height, err
}

// GetBlockProducers returns BP list
func (sh *Slasher) GetBlockProducers(ctx context.Context, sr protocol.StateReader, readFromNext bool) (state.CandidateList, uint64, error) {
	candidates, height, err := sh.GetCandidates(ctx, sr, readFromNext)
	if err != nil {
		return nil, uint64(0), err
	}
	bp, err := sh.calculateBlockProducer(candidates)
	if err != nil {
		return nil, uint64(0), err
	}
	return bp, height, nil
}

// GetActiveBlockProducers returns active BP list
func (sh *Slasher) GetActiveBlockProducers(ctx context.Context, sr protocol.StateReader, readFromNext bool) (state.CandidateList, uint64, error) {
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	targetHeight, err := sr.Height()
	if err != nil {
		return nil, uint64(0), err
	}
	// make sure it's epochStartHeight
	targetEpochStartHeight := rp.GetEpochHeight(rp.GetEpochNum(targetHeight))
	if readFromNext {
		targetEpochNum := rp.GetEpochNum(targetEpochStartHeight) + 1
		targetEpochStartHeight = rp.GetEpochHeight(targetEpochNum) // next epoch start height
	}
	candidates, height, readySet, err := sh.getCandidatesWithReadySet(ctx, sr, readFromNext)
	if err != nil {
		return nil, uint64(0), errors.Wrapf(err, "failed to read block producers at height %d", targetEpochStartHeight)
	}
	blockProducers, err := sh.calculateBlockProducer(candidates)
	if err != nil {
		return nil, uint64(0), err
	}
	abp, err := sh.calculateActiveBlockProducerWithReady(ctx, blockProducers, targetEpochStartHeight, readySet)
	if err != nil {
		return nil, uint64(0), err
	}
	return abp, height, nil
}

func (sh *Slasher) resolveIndexerFrozenQConReadySet(ctx context.Context, epochStartHeight uint64) (map[string]bool, error) {
	if sh == nil || sh.indexer == nil {
		return nil, nil
	}
	reg, ok := protocol.GetRegistry(ctx)
	if !ok {
		return nil, nil
	}
	rp := rolldpos.FindProtocol(reg)
	if rp == nil {
		return nil, nil
	}
	targetEpochEnd := rp.GetEpochLastBlockHeight(rp.GetEpochNum(epochStartHeight))
	if !isQConDualPollActive(ctx, nil, targetEpochEnd) {
		return nil, nil
	}
	readyList, err := sh.indexer.QConReadyList(epochStartHeight)
	if err != nil {
		if errors.Cause(err) == ErrIndexerNotExist || errors.Is(err, ErrIndexerNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return candidateReadyMap(readyList), nil
}

func (sh *Slasher) getCandidatesFromIndexerWithReadySet(ctx context.Context, epochStartHeight uint64) (state.CandidateList, map[string]bool, error) {
	featureWithHeightCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	candidates, err := sh.indexer.CandidateList(epochStartHeight)
	if err != nil {
		return nil, nil, err
	}
	readySet, err := sh.resolveIndexerFrozenQConReadySet(ctx, epochStartHeight)
	if err != nil {
		return nil, nil, err
	}
	if !featureWithHeightCtx.CalculateProbationList(epochStartHeight) {
		return prioritizeQConReadyCandidatesWithMap(candidates, readySet), readySet, nil
	}
	// After Easter height, probation unqualified delegates based on productivity
	probationList, err := sh.indexer.ProbationList(epochStartHeight)
	if err != nil {
		return nil, nil, err
	}
	// recalculate the voting power for probationlist delegates
	fallbackEmptyIdentity := featureWithHeightCtx.EnableQConStageA != nil && featureWithHeightCtx.EnableQConStageA(epochStartHeight)
	filtered, err := filterCandidates(candidates, probationList, epochStartHeight, featureWithHeightCtx.CandidateWithoutIdentity(epochStartHeight), fallbackEmptyIdentity)
	if err != nil {
		return nil, nil, err
	}
	return prioritizeQConReadyCandidatesWithMap(filtered, readySet), readySet, nil
}

// GetCandidatesFromIndexer returns candidate list from indexer
func (sh *Slasher) GetCandidatesFromIndexer(ctx context.Context, epochStartHeight uint64) (state.CandidateList, error) {
	cands, _, err := sh.getCandidatesFromIndexerWithReadySet(ctx, epochStartHeight)
	return cands, err
}

// GetBPFromIndexer returns BP list from indexer
func (sh *Slasher) GetBPFromIndexer(ctx context.Context, epochStartHeight uint64) (state.CandidateList, error) {
	candidates, err := sh.GetCandidatesFromIndexer(ctx, epochStartHeight)
	if err != nil {
		return nil, err
	}
	return sh.calculateBlockProducer(candidates)
}

// GetABPFromIndexer returns active BP list from indexer
func (sh *Slasher) GetABPFromIndexer(ctx context.Context, epochStartHeight uint64) (state.CandidateList, error) {
	candidates, readySet, err := sh.getCandidatesFromIndexerWithReadySet(ctx, epochStartHeight)
	if err != nil {
		return nil, err
	}
	blockProducers, err := sh.calculateBlockProducer(candidates)
	if err != nil {
		return nil, err
	}
	return sh.calculateActiveBlockProducerWithReady(ctx, blockProducers, epochStartHeight, readySet)
}

// GetProbationList returns the probation list at given epoch
func (sh *Slasher) GetProbationList(ctx context.Context, sr protocol.StateReader, readFromNext bool) (*vote.ProbationList, uint64, error) {
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	featureWithHeightCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	targetHeight, err := sr.Height()
	if err != nil {
		return nil, uint64(0), err
	}
	// NOTE: GetEpochHeight(GetEpochHeight(targetHeight)) is a historical bug that should have been
	// GetEpochHeight(GetEpochNum(targetHeight)). It is kept as-is to ensure historical blocks can
	// pass validation. This does not affect current blocks since the input is already epochStartHeight.
	targetEpochStartHeight := rp.GetEpochHeight(rp.GetEpochHeight(targetHeight))
	if readFromNext {
		targetEpochNum := rp.GetEpochNum(targetEpochStartHeight) + 1
		targetEpochStartHeight = rp.GetEpochHeight(targetEpochNum) // next epoch start height
	}
	if !featureWithHeightCtx.CalculateProbationList(targetEpochStartHeight) {
		return nil, uint64(0), errors.New("Before Easter, there is no probation list in stateDB")
	}
	unqualifiedList, stateHeight, err := sh.getProbationList(sr, readFromNext)
	if err != nil {
		return nil, uint64(0), err
	}
	// to catch the corner case that since the new block is committed, shift occurs in the middle of processing the request
	if rp.GetEpochNum(targetEpochStartHeight) < rp.GetEpochNum(stateHeight) {
		return nil, uint64(0), errors.Wrap(ErrInconsistentHeight, "state factory tip epoch number became larger than target epoch number")
	}
	return unqualifiedList, stateHeight, nil
}

// CalculateProbationList calculates probation list according to productivity
func (sh *Slasher) CalculateProbationList(
	ctx context.Context,
	sm protocol.StateManager,
	epochNum uint64,
) (*vote.ProbationList, error) {
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	g := genesis.MustExtractGenesisContext(ctx)
	easterEpochNum := rp.GetEpochNum(g.EasterBlockHeight)

	nextProbationlist := &vote.ProbationList{
		IntensityRate: sh.probationIntensity,
	}
	upd, err := sh.getUnprodDelegate(sm)
	if err != nil {
		if errors.Cause(err) == state.ErrStateNotExist {
			if upd, err = vote.NewUnproductiveDelegate(sh.probationEpochPeriod, sh.maxProbationPeriod); err != nil {
				return nil, errors.Wrap(err, "failed to make new upd")
			}
		} else {
			return nil, errors.Wrapf(err, "failed to read upd struct from state DB at epoch number %d", epochNum)
		}
	}
	unqualifiedDelegates := make(map[string]uint32)
	if epochNum <= easterEpochNum+sh.probationEpochPeriod {
		// if epoch number is smaller than easterEpochNum+K(probation period), calculate it one-by-one (initialize).
		log.L().Debug("Before using probation list",
			zap.Uint64("epochNum", epochNum),
			zap.Uint64("easterEpochNum", easterEpochNum),
			zap.Uint64("probationEpochPeriod", sh.probationEpochPeriod),
		)
		existinglist := upd.DelegateList()
		for _, listByEpoch := range existinglist {
			for _, addr := range listByEpoch {
				if _, ok := unqualifiedDelegates[addr]; !ok {
					unqualifiedDelegates[addr] = 1
				} else {
					unqualifiedDelegates[addr]++
				}
			}
		}
		// calculate upd of epochNum-1 (latest)
		uq, err := sh.calculateUnproductiveDelegates(ctx, sm)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to calculate current epoch upd %d", epochNum-1)
		}
		for addr, _ := range uq {
			if _, ok := unqualifiedDelegates[addr]; !ok {
				unqualifiedDelegates[addr] = 1
			} else {
				unqualifiedDelegates[addr]++
			}
		}
		if err := upd.AddRecentUPD(uq); err != nil {
			return nil, errors.Wrap(err, "failed to add recent upd")
		}
		nextProbationlist.ProbationInfo = unqualifiedDelegates
		return nextProbationlist, setUnproductiveDelegates(sm, upd)
	}
	// ProbationList[N] = ProbationList[N-1] - Low-productivity-list[N-K-1] + Low-productivity-list[N-1]
	log.L().Debug("Using probationList",
		zap.Uint64("epochNum", epochNum),
		zap.Uint64("easterEpochNum", easterEpochNum),
		zap.Uint64("probationEpochPeriod", sh.probationEpochPeriod),
	)
	prevProbationlist, _, err := sh.getProbationList(sm, false)
	if err != nil {
		return nil, errors.Wrap(err, "failed to read latest probation list")
	}
	probationMap := prevProbationlist.ProbationInfo
	if probationMap == nil {
		probationMap = make(map[string]uint32)
	}
	skipList := upd.ReadOldestUPD()
	for _, addr := range skipList {
		if _, ok := probationMap[addr]; !ok {
			log.L().Fatal("skipping list element doesn't exist among one of existing map")
			continue
		}
		probationMap[addr]--
	}
	addList, err := sh.calculateUnproductiveDelegates(ctx, sm)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to calculate current epoch upd %d", epochNum-1)
	}
	if err := upd.AddRecentUPD(addList); err != nil {
		return nil, errors.Wrap(err, "failed to add recent upd")
	}
	for addr := range addList {
		if _, ok := probationMap[addr]; ok {
			probationMap[addr]++
			continue
		}
		probationMap[addr] = 1
	}

	for addr, count := range probationMap {
		if count == 0 {
			delete(probationMap, addr)
		}
	}
	nextProbationlist.ProbationInfo = probationMap
	return nextProbationlist, setUnproductiveDelegates(sm, upd)
}

func (sh *Slasher) calculateUnproductiveDelegates(ctx context.Context, sr protocol.StateReader) (map[string]uint64, error) {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	epochNum := rp.GetEpochNum(blkCtx.BlockHeight)
	numOfBlocksByEpoch := rp.NumBlocksByEpoch(epochNum)
	delegates, _, err := sh.GetActiveBlockProducers(ctx, sr, false)
	if err != nil {
		return nil, err
	}
	productivityFunc := sh.productivity
	if featureCtx.CurrentEpochProductivity {
		productivityFunc = func(start, end uint64) (map[string]uint64, error) {
			return currentEpochProductivity(sr, start, end, numOfBlocksByEpoch)
		}
	}
	numBlks, produce, err := rp.ProductivityByEpoch(
		epochNum,
		bcCtx.Tip.Height,
		productivityFunc,
	)
	if err != nil {
		return nil, err
	}
	// The current block is not included, so add it
	numBlks++
	if _, ok := produce[blkCtx.Producer.String()]; ok {
		produce[blkCtx.Producer.String()]++
	} else {
		produce[blkCtx.Producer.String()] = 1
	}
	fHeightCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	fallbackEmptyIdentity := fHeightCtx.EnableQConStageA != nil && fHeightCtx.EnableQConStageA(blkCtx.BlockHeight)
	producerToOwner := make(map[string]string)
	for _, abp := range delegates {
		if _, ok := produce[abp.Address]; !ok {
			produce[abp.Address] = 0
		}
		if !fallbackEmptyIdentity || abp.Identity != "" {
			producerToOwner[abp.Address] = abp.Identity
		}
	}
	unqualified := make(map[string]uint64, 0)
	expectedNumBlks := numBlks / uint64(len(produce))
	for addr, actualNumBlks := range produce {
		if actualNumBlks*100/expectedNumBlks < sh.prodThreshold {
			unqualified[addr] = expectedNumBlks - actualNumBlks
		}
	}
	if fHeightCtx.CandidateWithoutIdentity(blkCtx.BlockHeight) {
		return unqualified, nil
	}
	retval := make(map[string]uint64, len(unqualified))
	for addr, count := range unqualified {
		if owner, ok := producerToOwner[addr]; ok && (!fallbackEmptyIdentity || owner != "") {
			retval[owner] = count
		} else {
			retval[addr] = count
		}
	}
	return retval, nil
}

func (sh *Slasher) updateCurrentBlockMeta(ctx context.Context, sm protocol.StateManager) error {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	currentBlockMeta := NewBlockMeta(blkCtx.BlockHeight, blkCtx.Producer.String(), blkCtx.BlockTimeStamp)
	return setCurrentBlockMeta(sm, currentBlockMeta, blkCtx.BlockHeight, rp.NumBlocksByEpoch(rp.GetEpochNum(blkCtx.BlockHeight)))
}

// calculateBlockProducer calculates block producer by given candidate list
func (sh *Slasher) calculateBlockProducer(candidates state.CandidateList) (state.CandidateList, error) {
	var blockProducers state.CandidateList
	for i, candidate := range candidates {
		if uint64(i) >= sh.numCandidateDelegates {
			break
		}
		if candidate.Votes.Cmp(big.NewInt(0)) == 0 {
			// if the voting power is 0, exclude from being a block producer(hard probation)
			continue
		}
		blockProducers = append(blockProducers, candidate)
	}
	return blockProducers, nil
}

// calculateActiveBlockProducer calculates active block producer by given block producer list
func (sh *Slasher) calculateActiveBlockProducer(
	ctx context.Context,
	blockProducers state.CandidateList,
	epochStartHeight uint64,
) (state.CandidateList, error) {
	return sh.calculateActiveBlockProducerWithReady(ctx, blockProducers, epochStartHeight, nil)
}

func (sh *Slasher) calculateActiveBlockProducerWithReady(
	ctx context.Context,
	blockProducers state.CandidateList,
	epochStartHeight uint64,
	readySet map[string]bool,
) (state.CandidateList, error) {
	blockProducerMap := make(map[string]*state.Candidate, len(blockProducers))
	var ordered []string
	if len(readySet) == 0 {
		ordered = make([]string, 0, len(blockProducers))
		for _, bp := range blockProducers {
			ordered = append(ordered, bp.Address)
			blockProducerMap[bp.Address] = bp
		}
		crypto.SortCandidates(ordered, epochStartHeight, crypto.CryptoSeed)
	} else {
		var unreadyList []string
		for _, bp := range blockProducers {
			blockProducerMap[bp.Address] = bp
			if readySet[candidateReadinessKey(bp)] {
				ordered = append(ordered, bp.Address)
			} else {
				unreadyList = append(unreadyList, bp.Address)
			}
		}
		if len(ordered) > 0 {
			crypto.SortCandidates(ordered, epochStartHeight, crypto.CryptoSeed)
		}
		if len(unreadyList) > 0 && len(ordered) < int(sh.numDelegates) {
			crypto.SortCandidates(unreadyList, epochStartHeight, crypto.CryptoSeed)
			ordered = append(ordered, unreadyList...)
		}
	}

	length := int(sh.numDelegates)
	if len(ordered) < length {
		// TODO: if the number of delegates is smaller than expected, should it return error or not?
		length = len(ordered)
		log.L().Warn(
			"the number of block producer is less than expected",
			zap.Int("actual block producer", len(ordered)),
			zap.Uint64("expected", sh.numDelegates),
		)
	}
	activeBlockProducers := make(state.CandidateList, 0, length)
	for i := 0; i < length; i++ {
		activeBlockProducers = append(activeBlockProducers, blockProducerMap[ordered[i]])
	}
	return activeBlockProducers, nil
}

// filterCandidates returns filtered candidate list by given raw candidate/ probation list
func filterCandidates(
	candidates state.CandidateList,
	unqualifiedList *vote.ProbationList,
	epochStartHeight uint64,
	usingOperatorAddr bool,
	fallbackEmptyIdentity bool,
) (state.CandidateList, error) {
	if unqualifiedList == nil || unqualifiedList.ProbationInfo == nil {
		return candidates, nil
	}
	candidatesMap := make(map[string]*state.Candidate)
	updatedVotingPower := make(map[string]*big.Int)
	intensityRate := float64(uint32(100)-unqualifiedList.IntensityRate) / float64(100)
	for _, cand := range candidates {
		filterCand := cand.Clone()
		id := cand.Address
		if !usingOperatorAddr && (!fallbackEmptyIdentity || cand.Identity != "") {
			id = cand.Identity
		}
		if _, ok := unqualifiedList.ProbationInfo[id]; ok {
			// if it is an unqualified delegate, multiply the voting power with probation intensity rate
			votingPower := new(big.Float).SetInt(filterCand.Votes)
			filterCand.Votes, _ = votingPower.Mul(votingPower, big.NewFloat(intensityRate)).Int(nil)
		}
		updatedVotingPower[filterCand.Address] = filterCand.Votes
		candidatesMap[filterCand.Address] = filterCand
	}
	// sort again with updated voting power
	sorted := util.Sort(updatedVotingPower, epochStartHeight)
	var verifiedCandidates state.CandidateList
	for _, name := range sorted {
		verifiedCandidates = append(verifiedCandidates, candidatesMap[name])
	}
	return verifiedCandidates, nil
}

// currentEpochProductivity returns the map of the number of blocks produced per delegate of current epoch
func currentEpochProductivity(sr protocol.StateReader, start uint64, end uint64, numOfBlocksByEpoch uint64) (map[string]uint64, error) {
	log.L().Debug("Read current epoch productivity",
		zap.Uint64("start height", start),
		zap.Uint64("end height", end),
	)
	stats := make(map[string]uint64)
	blockmetas, err := allBlockMetasFromDB(sr, numOfBlocksByEpoch)
	if err != nil {
		return nil, err
	}
	expectedCount := end - start + 1
	count := uint64(0)
	for _, blockmeta := range blockmetas {
		if blockmeta.Height < start || blockmeta.Height > end {
			continue
		}
		stats[blockmeta.Producer]++
		count++
	}
	if expectedCount != count {
		log.L().Debug(
			"block metas from stateDB count is not same as expected",
			zap.Uint64("expected", expectedCount),
			zap.Uint64("actual", count),
		)
		return nil, errors.New("block metas from stateDB doesn't have enough data for given start, end height")
	}
	return stats, nil
}
