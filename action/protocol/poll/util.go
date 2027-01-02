// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package poll

import (
	"context"
	"fmt"
	"math"
	"math/big"

	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding/delegateprofile"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote/candidatesutil"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
)

func validateDelegates(cs state.CandidateList) error {
	zero := big.NewInt(0)
	addrs := map[string]bool{}
	lastVotes := zero
	for _, candidate := range cs {
		if _, exists := addrs[candidate.Address]; exists {
			return errors.Errorf("duplicate candidate %s", candidate.Address)
		}
		addrs[candidate.Address] = true
		if candidate.Votes.Cmp(zero) < 0 {
			return errors.New("votes for candidate cannot be negative")
		}
		if lastVotes.Cmp(zero) > 0 && lastVotes.Cmp(candidate.Votes) < 0 {
			return errors.New("candidate list is not sorted")
		}
	}
	return nil
}

func handle(ctx context.Context, act action.Action, sm protocol.StateManager, indexer *CandidateIndexer, protocolAddr string) (*action.Receipt, error) {
	actionCtx := protocol.MustGetActionCtx(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)

	r, ok := act.(*action.PutPollResult)
	if !ok {
		return nil, nil
	}
	zap.L().Debug("Handle PutPollResult Action", zap.Uint64("height", r.Height()))

	freezeLogs, err := setCandidates(ctx, sm, indexer, r.Candidates(), r.Height())
	if err != nil {
		return nil, errors.Wrap(err, "failed to set candidates")
	}
	receipt := &action.Receipt{
		Status:          uint64(iotextypes.ReceiptStatus_Success),
		ActionHash:      actionCtx.ActionHash,
		BlockHeight:     blkCtx.BlockHeight,
		GasConsumed:     actionCtx.IntrinsicGas,
		ContractAddress: protocolAddr,
	}
	for _, l := range freezeLogs {
		l.ActionHash = actionCtx.ActionHash
	}
	return receipt.AddLogs(freezeLogs...), nil
}

func validate(ctx context.Context, sr protocol.StateReader, p Protocol, act action.Action) error {
	ppr, ok := act.(*action.PutPollResult)
	if !ok {
		return nil
	}
	actionCtx := protocol.MustGetActionCtx(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)

	if blkCtx.Producer.String() != actionCtx.Caller.String() {
		return errors.New("Only producer could create this protocol")
	}
	proposedDelegates := ppr.Candidates()
	if err := validateDelegates(proposedDelegates); err != nil {
		return err
	}
	ds, err := p.CalculateCandidatesByHeight(ctx, sr, blkCtx.BlockHeight)
	if err != nil {
		return err
	}
	if len(ds) != len(proposedDelegates) {
		msg := fmt.Sprintf(", %d, is not as expected, %d",
			len(proposedDelegates),
			len(ds))
		return errors.Wrap(ErrProposedDelegatesLength, msg)
	}
	for i, d := range ds {
		if !proposedDelegates[i].Equal(d) {
			msg := fmt.Sprintf(", %+v vs %+v (expected)",
				proposedDelegates[i],
				d)
			return errors.Wrap(ErrDelegatesNotAsExpected, msg)
		}
	}
	return nil
}

func createPostSystemActions(ctx context.Context, sr protocol.StateReader, p Protocol) ([]action.Envelope, error) {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	featureCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	epochNum := rp.GetEpochNum(blkCtx.BlockHeight)
	lastBlkHeight := rp.GetEpochLastBlockHeight(epochNum)
	epochHeight := rp.GetEpochHeight(epochNum)
	nextEpochHeight := rp.GetEpochHeight(epochNum + 1)
	// make sure that putpollresult action is created around half of each epoch
	if blkCtx.BlockHeight < epochHeight+(nextEpochHeight-epochHeight)/2 {
		return nil, nil
	}
	loadCandidatesLegacy := featureCtx.LoadCandidatesLegacy(nextEpochHeight)
	if _, _, err := candidatesutil.CandidatesFromDB(sr, nextEpochHeight, loadCandidatesLegacy, true); errors.Cause(err) != state.ErrStateNotExist {
		return nil, err
	}
	log.L().Debug(
		"createPutPollResultAction",
		zap.Uint64("height", blkCtx.BlockHeight),
		zap.Uint64("epochNum", epochNum),
		zap.Uint64("epochHeight", epochHeight),
		zap.Uint64("nextEpochHeight", nextEpochHeight),
	)
	l, err := p.CalculateCandidatesByHeight(ctx, sr, epochHeight)
	if err == nil && len(l) == 0 {
		err = errors.Wrapf(
			ErrDelegatesNotExist,
			"failed to fetch delegates by epoch height %d, empty list",
			epochHeight,
		)
	}

	if err != nil && blkCtx.BlockHeight == lastBlkHeight {
		return nil, errors.Wrapf(
			err,
			"failed to prepare delegates for next epoch %d",
			epochNum+1,
		)
	}
	if err != nil {
		log.L().Warn("failed to prepare delegates for next epoch", zap.Error(err))
	}

	nonce := uint64(0)
	pollAction := action.NewPutPollResult(nextEpochHeight, l)
	builder := action.EnvelopeBuilder{}

	return []action.Envelope{builder.SetNonce(nonce).SetAction(pollAction).Build()}, nil
}

// setCandidates sets the candidates for the given state manager
func setCandidates(
	ctx context.Context,
	sm protocol.StateManager,
	indexer *CandidateIndexer,
	candidates state.CandidateList,
	height uint64, // epoch start height
) ([]*action.Log, error) {
	featureCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	epochNum := rp.GetEpochNum(height)
	if height != rp.GetEpochHeight(epochNum) {
		return nil, errors.New("put poll result height should be epoch start height")
	}
	loadCandidatesLegacy := featureCtx.LoadCandidatesLegacy(height)
	accountCreationOpts := []state.AccountCreationOption{}
	if protocol.MustGetFeatureCtx(ctx).CreateLegacyNonceAccount {
		accountCreationOpts = append(accountCreationOpts, state.LegacyNonceAccountTypeOption())
	} else {
		accountCreationOpts = append(accountCreationOpts, state.DelegateCandidateOption())
	}
	for _, candidate := range candidates {
		addr, err := address.FromString(candidate.Address)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to decode delegate address %s", candidate.Address)
		}
		delegate, err := accountutil.LoadOrCreateAccount(sm, addr, accountCreationOpts...)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to load or create the account for delegate %s", candidate.Address)
		}
		if protocol.MustGetFeatureCtx(ctx).CreateLegacyNonceAccount {
			delegate.MarkAsCandidate()
		}
		if loadCandidatesLegacy {
			if err := candidatesutil.LoadAndAddCandidates(sm, height, candidate.Address); err != nil {
				return nil, err
			}
		}
		candAddr, err := address.FromString(candidate.Address)
		if err != nil && protocol.MustGetFeatureCtx(ctx).FixUnproductiveDelegates {
			return nil, errors.Wrap(err, "failed to convert candidate address")
		}
		if err := accountutil.StoreAccount(sm, candAddr, delegate); err != nil {
			return nil, errors.Wrap(err, "failed to update pending account changes to trie")
		}
		log.L().Debug(
			"add candidate",
			zap.String("address", candidate.Address),
			zap.String("rewardAddress", candidate.RewardAddress),
			zap.String("score", candidate.Votes.String()),
		)
	}
	if indexer != nil {
		candsCopy := make(state.CandidateList, len(candidates))
		for i, c := range candidates {
			candsCopy[i] = c.Clone()
		}
		if err := bufferIndexerWrite(sm, func() error {
			if err := indexer.PutCandidateList(height, &candsCopy); err != nil {
				return errors.Wrapf(err, "failed to put candidatelist into indexer at height %d", height)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	freezeLogs, err := freezeIIP59RewardState(ctx, sm, epochNum)
	if err != nil {
		return nil, errors.Wrap(err, "failed to freeze IIP-59 reward state")
	}
	if loadCandidatesLegacy {
		key, org := candidatesutil.ConstructLegacyKeyWithOrg(height)
		if _, err := sm.PutState(&candidates, protocol.LegacyKeyOption(key), protocol.ErigonStoreKeyOption(org)); err != nil {
			return nil, err
		}
		return freezeLogs, nil
	}
	nextKey := candidatesutil.ConstructKey(candidatesutil.NxtCandidateKey)
	if _, err := sm.PutState(&candidates, protocol.KeyOption(nextKey[:]), protocol.NamespaceOption(protocol.SystemNamespace)); err != nil {
		return nil, err
	}
	return freezeLogs, nil
}

// freezeIIP59RewardState freezes the per-candidate reward inputs and then
// opens the bucket copy-on-write window at the same explicit height.
//
// It deliberately does not hand the poll list down. What gets frozen is the
// opted-in candidate set, which FreezeCandidateRewardSnapshots enumerates from the
// candidate center; the poll list is a vote-score-ranked subset on a different
// cadence and the two drift within an era. This function is here for its
// TIMING, not for its argument — PutPollResult is simply the last thing that
// runs at a known point relative to the era boundary.
//
// WHEN THIS RUNS, precisely, because "era boundary freeze" is a half-truth:
// epochNum here is the number of the epoch this PutPollResult is FOR, derived
// by setCandidates from the action's nextEpochHeight. The gate below is
// therefore on the right epoch — but the action itself is created around the
// MIDPOINT OF THE PRECEDING EPOCH (see createPostSystemActions above, which
// returns nil until blockHeight >= epochHeight + epochLen/2). So the freeze
// height H passed to FreezeCandidateRewardSnapshots and BeginEraCOWWindow is
// half an epoch BEFORE the era boundary epoch starts — and the drain's cursor
// is not created until the last
// block of that boundary epoch, ~1.5 epochs after H (~2,160 blocks, ~90 minutes
// on mainnet).
//
// That is an accepted position, not a bug, and it is not a divergence risk: H
// travels with the snapshot as FreezeHeight and every weight recompute
// evaluates at it, so all nodes compute identical numbers. The consequence to
// know is that stake activity in the last half of the preceding epoch, and in
// the whole boundary epoch, does not affect the weights that settle that era.
// See docs/iip-59-distribution-architecture.md §2.1.
//
// Pre-fork (NoVoterRewardDistribution=true): no-op.
// Target epoch is not an era boundary (post-fork): no-op. Reward distribution
// runs on a per-era cadence (IIP-59 §8), so freezing at every PutPollResult
// would waste state writes and would shorten the span of stake activity that
// participates in the era's reward math.
// Post-fork, era boundary, no contract configured: bridge nil, snapshot uses
// the full-owner commission fallback.
// Post-fork, era boundary, contract configured: bridge called; snapshot
// carries frozen rates + commission-configuration bit.
func freezeIIP59RewardState(ctx context.Context, sm protocol.StateManager, epochNum uint64) ([]*action.Log, error) {
	fCtx := protocol.MustGetFeatureCtx(ctx)
	if fCtx.NoVoterRewardDistribution {
		return nil, nil
	}
	g := genesis.MustExtractGenesisContext(ctx)
	if !protocol.IsEraBoundary(epochNum, g.EpochsPerRewardEra) {
		return nil, nil
	}
	contract := g.DelegateProfileContractAddress
	var (
		bridge *delegateprofile.Bridge
		reader delegateprofile.ContractReader
	)
	if contract != "" {
		b, err := delegateprofile.New(contract)
		if err != nil {
			return nil, errors.Wrap(err, "invalid DelegateProfile contract address")
		}
		bridge = b
		reader = delegateProfileContractReader(sm)
	}
	freezeHeight := protocol.MustGetBlockCtx(ctx).BlockHeight
	// The era is named by the boundary epoch itself, matching the cursor the
	// settlement later writes (TargetEra: epochNum).
	logs, err := staking.FreezeCandidateRewardSnapshots(ctx, sm, bridge, reader, freezeHeight, epochNum)
	if err != nil {
		return nil, err
	}
	if err := staking.BeginEraCOWWindow(ctx, sm, freezeHeight); err != nil {
		return nil, err
	}
	return logs, nil
}

// _delegateProfileViewCallGasLimit bounds the simulated DelegateProfile view
// call. Nothing is billed — the ceiling only exists so a malformed contract
// cannot spin the interpreter during block production.
const _delegateProfileViewCallGasLimit uint64 = 10_000_000

// delegateProfileContractReader mirrors consortium.go's
// getContractReaderForGenesisStates: build an unsigned Execution against the
// target contract, wrap it in an envelope, and call evm.SimulateExecution
// with the zero-address caller. The pattern is deterministic (fixed caller,
// no gas billing to a real account) and reuses the existing view-call plumb.
// NewDelegateProfileContractReader exposes the view-call reader so callers
// outside this package can read the DelegateProfile contract with the same
// deterministic plumbing the era freeze uses.
//
// It exists because the Hermes opt-in migration in the staking protocol needs
// the same reader, and staking cannot import poll (poll imports staking) nor
// evm without taking on a new dependency edge. chainservice imports both and
// injects it.
func NewDelegateProfileContractReader(sm protocol.StateManager) delegateprofile.ContractReader {
	return delegateProfileContractReader(sm)
}

func delegateProfileContractReader(sm protocol.StateManager) delegateprofile.ContractReader {
	return delegateprofile.ContractReaderFunc(func(ctx context.Context, contract string, callData []byte) (ret []byte, err error) {
		gasLimit := _delegateProfileViewCallGasLimit
		ex := action.NewExecution(contract, big.NewInt(0), callData)
		caller, err := address.FromString(address.ZeroAddress)
		if err != nil {
			return nil, err
		}
		callerState, err := accountutil.AccountState(ctx, sm, caller)
		if err != nil {
			return nil, errors.Wrap(err, "failed to load DelegateProfile simulation caller")
		}
		elp := (&action.EnvelopeBuilder{}).
			SetNonce(callerState.PendingNonceConsideringFreshAccount()).
			SetGasLimit(gasLimit).
			SetAction(ex).
			Build()
		bcCtx := protocol.MustGetBlockchainCtx(ctx)
		ctx = evm.WithHelperCtx(ctx, evm.HelperContext{
			GetBlockHash: bcCtx.GetBlockHash,
			GetBlockTime: bcCtx.GetBlockTime,
			DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) (
				[]*action.TransactionLog, error,
			) {
				return nil, nil
			},
		})
		snapshot := sm.Snapshot()
		defer func() {
			if revertErr := sm.Revert(snapshot); revertErr != nil {
				if err != nil {
					err = errors.Wrapf(revertErr, "failed to revert DelegateProfile simulation after execution failed: %v", err)
				} else {
					err = errors.Wrap(revertErr, "failed to revert DelegateProfile simulation")
				}
			}
		}()
		// Strip any EVM tracer attached to ctx (e.g. during debug_traceBlock)
		// so internal DelegateProfile view calls never pollute user traces.
		if vmCfg, ok := protocol.GetVMConfigCtx(ctx); ok && vmCfg.Tracer != nil {
			vmCfg.Tracer = nil
			ctx = protocol.WithVMConfigCtx(ctx, vmCfg)
		}
		if _, ok := evm.GetTracerCtx(ctx); ok {
			ctx = evm.WithTracerCtx(ctx, evm.TracerContext{})
		}
		ret, _, err = evm.SimulateExecution(ctx, sm, caller, elp)
		return ret, err
	})
}

// bufferIndexerWrite defers persistent CandidateIndexer mutations until sm is
// committed when sm supports commit hooks (workingSet), preventing speculative
// validation, mint drafts, and read-only replays from mutating the indexer DB.
func bufferIndexerWrite(sm protocol.StateManager, write func() error) error {
	if oc, ok := sm.(interface{ OnCommit(func() error) }); ok {
		oc.OnCommit(write)
		return nil
	}
	return write()
}

// setNextEpochProbationList sets the probation list with next key
func setNextEpochProbationList(
	sm protocol.StateManager,
	indexer *CandidateIndexer,
	height uint64,
	probationlist *vote.ProbationList,
) error {
	if indexer != nil && probationlist != nil {
		plCopy := &vote.ProbationList{
			IntensityRate: probationlist.IntensityRate,
		}
		if probationlist.ProbationInfo != nil {
			plCopy.ProbationInfo = make(map[string]uint32, len(probationlist.ProbationInfo))
			for k, v := range probationlist.ProbationInfo {
				plCopy.ProbationInfo[k] = v
			}
		}
		if err := bufferIndexerWrite(sm, func() error {
			if err := indexer.PutProbationList(height, plCopy); err != nil {
				return errors.Wrapf(err, "failed to put probationlist into indexer at height %d", height)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	probationListKey := candidatesutil.ConstructKey(candidatesutil.NxtProbationKey)
	_, err := sm.PutState(probationlist, protocol.KeyOption(probationListKey[:]), protocol.NamespaceOption(protocol.SystemNamespace))
	return err
}

// setUnproductiveDelegates sets the upd struct with updkey
func setUnproductiveDelegates(
	sm protocol.StateManager,
	upd *vote.UnproductiveDelegate,
) error {
	updKey := candidatesutil.ConstructKey(candidatesutil.UnproductiveDelegateKey)
	_, err := sm.PutState(upd, protocol.KeyOption(updKey[:]), protocol.NamespaceOption(protocol.SystemNamespace))
	return err
}

// shiftCandidates updates current data with next data of candidate list
func shiftCandidates(sm protocol.StateManager) (uint64, error) {
	zap.L().Debug("Shift candidatelist from next key to current key")
	var next state.CandidateList
	var err error
	var stateHeight, putStateHeight, delStateHeight uint64
	nextKey := candidatesutil.ConstructKey(candidatesutil.NxtCandidateKey)
	if stateHeight, err = sm.State(&next, protocol.KeyOption(nextKey[:]), protocol.NamespaceOption(protocol.SystemNamespace)); err != nil {
		return 0, errors.Wrap(
			err,
			"failed to read next candidateList when shifting to current candidateList",
		)
	}
	curKey := candidatesutil.ConstructKey(candidatesutil.CurCandidateKey)
	if putStateHeight, err = sm.PutState(&next, protocol.KeyOption(curKey[:]), protocol.NamespaceOption(protocol.SystemNamespace)); err != nil {
		return 0, errors.Wrap(
			err,
			"failed to write current candidateList when shifting from next candidateList to current candidateList",
		)
	}
	if stateHeight != putStateHeight {
		return 0, errors.Wrap(ErrInconsistentHeight, "failed to shift candidates")
	}
	if delStateHeight, err = sm.DelState(protocol.KeyOption(nextKey[:]), protocol.NamespaceOption(protocol.SystemNamespace), protocol.ObjectOption(&state.CandidateList{})); err != nil {
		return 0, errors.Wrap(
			err,
			"failed to delete next candidatelist after shifting",
		)
	}
	if stateHeight != delStateHeight {
		return 0, errors.Wrap(ErrInconsistentHeight, "failed to shift candidates")
	}
	return stateHeight, nil
}

// shiftProbationList updates current data with next data of probation list
func shiftProbationList(sm protocol.StateManager) (uint64, error) {
	zap.L().Debug("Shift probationList from next key to current key")
	var err error
	var stateHeight, putStateHeight, delStateHeight uint64
	next := &vote.ProbationList{}
	nextKey := candidatesutil.ConstructKey(candidatesutil.NxtProbationKey)
	if stateHeight, err = sm.State(next, protocol.KeyOption(nextKey[:]), protocol.NamespaceOption(protocol.SystemNamespace)); err != nil {
		return 0, errors.Wrap(
			err,
			"failed to read next probationlist when shifting to current probationlist",
		)
	}
	curKey := candidatesutil.ConstructKey(candidatesutil.CurProbationKey)
	if putStateHeight, err = sm.PutState(next, protocol.KeyOption(curKey[:]), protocol.NamespaceOption(protocol.SystemNamespace)); err != nil {
		return 0, errors.Wrap(
			err,
			"failed to write current probationlist when shifting from next probationlist to current probationlist",
		)
	}
	if stateHeight != putStateHeight {
		return 0, errors.Wrap(ErrInconsistentHeight, "failed to shift candidates")
	}
	if delStateHeight, err = sm.DelState(protocol.KeyOption(nextKey[:]), protocol.NamespaceOption(protocol.SystemNamespace), protocol.ObjectOption(&vote.ProbationList{})); err != nil {
		return 0, errors.Wrap(
			err,
			"failed to delete next probationlist after shifting",
		)
	}
	if stateHeight != delStateHeight {
		return 0, errors.Wrap(ErrInconsistentHeight, "failed to shift probationlist")
	}
	return stateHeight, nil
}

// setCurrentBlockMeta sets the block meta struct with block meta key
func setCurrentBlockMeta(
	sm protocol.StateManager,
	blockmeta *BlockMeta,
	height uint64,
	blocksInEpoch uint64,
) error {
	key := blockMetaKey(height, blocksInEpoch)
	_, err := sm.PutState(blockmeta, protocol.KeyOption(key), protocol.NamespaceOption(protocol.SystemNamespace))
	return err
}

// allBlockMetasFromDB returns all latest block meta structs
func allBlockMetasFromDB(sr protocol.StateReader, blocksInEpoch uint64) ([]*BlockMeta, error) {
	keys := make([][]byte, blocksInEpoch)
	for i := uint64(0); i < blocksInEpoch; i++ {
		keys[i] = blockMetaKey(i, blocksInEpoch)
	}
	stateHeight, iter, err := sr.States(
		protocol.NamespaceOption(protocol.SystemNamespace),
		protocol.KeysOption(func() ([][]byte, error) {
			return keys, nil
		}),
		protocol.ObjectOption(&BlockMeta{}),
	)
	if err != nil {
		return nil, err
	}
	log.L().Debug(
		"allBockMetasFromDB",
		zap.Uint64("state height", stateHeight),
		zap.Error(err),
	)
	blockmetas := make([]*BlockMeta, 0, iter.Size())
	for i := 0; i < iter.Size(); i++ {
		bm := &BlockMeta{}
		switch _, err := iter.Next(bm); errors.Cause(err) {
		case nil:
			blockmetas = append(blockmetas, bm)
		case state.ErrNilValue:
		default:
			return nil, errors.Wrapf(err, "failed to deserialize block meta")
		}
	}
	return blockmetas, nil
}

// blockMetaKey returns key for storing block meta with prefix
func blockMetaKey(blkHeight uint64, blocksInEpoch uint64) []byte {
	prefixKey := candidatesutil.ConstructKey(_blockMetaPrefix)
	if blkHeight == math.MaxUint64 {
		return append(prefixKey[:], byteutil.Uint64ToBytesBigEndian(blocksInEpoch)...)
	}
	return append(prefixKey[:], byteutil.Uint64ToBytesBigEndian(blkHeight%blocksInEpoch)...)
}
