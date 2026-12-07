package poll

import (
	"context"
	"math"
	"math/big"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-election/util"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/state"
)

type nativeStakingV2 struct {
	addr           address.Address
	stakingV2      *staking.Protocol
	candIndexer    *CandidateIndexer
	slasher        *Slasher
	scoreThreshold *big.Int
}

func newNativeStakingV2(
	candIndexer *CandidateIndexer,
	sh *Slasher,
	scoreThreshold *big.Int,
	stkV2 *staking.Protocol,
) (Protocol, error) {
	h := hash.Hash160b([]byte(_protocolID))
	addr, err := address.FromBytes(h[:])
	if err != nil {
		return nil, err
	}

	return &nativeStakingV2{
		addr:           addr,
		stakingV2:      stkV2,
		candIndexer:    candIndexer,
		slasher:        sh,
		scoreThreshold: scoreThreshold,
	}, nil
}

func (ns *nativeStakingV2) Start(ctx context.Context, sr protocol.StateReader) (interface{}, error) {
	return nil, nil
}

func (ns *nativeStakingV2) CreateGenesisStates(ctx context.Context, sm protocol.StateManager) error {
	if err := ns.slasher.CreateGenesisStates(ctx, sm, ns.candIndexer); err != nil {
		return err
	}
	cands, err := ns.stakingV2.ActiveCandidates(ctx, sm, 0)
	if err != nil {
		return err
	}
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	cands = ns.filterAndSortCandidatesByVoteScore(cands, bcCtx.Tip.Timestamp)
	// Genesis states carry no receipt, so freeze logs (which cannot occur at
	// height 1 anyway) are discarded.
	_, err = setCandidates(ctx, sm, ns.candIndexer, cands, uint64(1))
	if err != nil {
		return err
	}
	if g, ok := genesis.ExtractGenesisContext(ctx); ok && g.QConDualBlockHeight <= 1 {
		return ns.slasher.freezeQConReadyForEpoch(ctx, sm, ns.candIndexer, uint64(1), true)
	}
	return nil
}

func (ns *nativeStakingV2) CreatePreStates(ctx context.Context, sm protocol.StateManager) error {
	return ns.slasher.CreatePreStates(ctx, sm, ns.candIndexer)
}

func (ns *nativeStakingV2) CreatePostSystemActions(ctx context.Context, sr protocol.StateReader) ([]action.Envelope, error) {
	return createPostSystemActions(ctx, sr, ns)
}

func (ns *nativeStakingV2) Handle(ctx context.Context, elp action.Envelope, sm protocol.StateManager) (*action.Receipt, error) {
	return handle(ctx, elp.Action(), sm, ns.candIndexer, ns.addr.String())
}

func (ns *nativeStakingV2) Validate(ctx context.Context, elp action.Envelope, sr protocol.StateReader) error {
	return validate(ctx, sr, ns, elp.Action())
}

func (ns *nativeStakingV2) CalculateCandidatesByHeight(ctx context.Context, sr protocol.StateReader, height uint64) (state.CandidateList, error) {
	// transition to V2 starting Fairbank
	cands, err := ns.stakingV2.ActiveCandidates(ctx, sr, height)
	if err != nil {
		return cands, err
	}
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	// TODO: put candidates which will expired during current or next epoch behind the active candidates
	sorted := ns.filterAndSortCandidatesByVoteScore(cands, bcCtx.Tip.Timestamp)
	var numDelegates uint64
	if ns.slasher != nil {
		numDelegates = ns.slasher.numDelegates
	}
	return filterQConReadyCandidates(ctx, sr, sorted, height, numDelegates)
}

func (ns *nativeStakingV2) CalculateUnproductiveDelegates(
	ctx context.Context,
	sr protocol.StateReader,
) (map[string]uint64, error) {
	return ns.slasher.calculateUnproductiveDelegates(ctx, sr)
}

// Delegates returns exact number of delegates of current epoch
func (ns *nativeStakingV2) Delegates(ctx context.Context, sr protocol.StateReader) (state.CandidateList, error) {
	delegates, _, err := ns.slasher.GetActiveBlockProducers(ctx, sr, false)
	return delegates, err
}

// NextDelegates returns exact number of delegates of next epoch
func (ns *nativeStakingV2) NextDelegates(ctx context.Context, sr protocol.StateReader) (state.CandidateList, error) {
	nextDelegates, _, err := ns.slasher.GetActiveBlockProducers(ctx, sr, true)
	return nextDelegates, err
}

// Candidates returns candidate list from state factory of current epoch
func (ns *nativeStakingV2) Candidates(ctx context.Context, sr protocol.StateReader) (state.CandidateList, error) {
	candidates, _, err := ns.slasher.GetCandidates(ctx, sr, false)
	return candidates, err
}

// NextCandidates returns candidate list from state factory of next epoch
func (ns *nativeStakingV2) NextCandidates(ctx context.Context, sr protocol.StateReader) (state.CandidateList, error) {
	candidates, _, err := ns.slasher.GetCandidates(ctx, sr, true)
	return candidates, err
}

func (ns *nativeStakingV2) ReadState(ctx context.Context, sr protocol.StateReader, method []byte, args ...[]byte) ([]byte, uint64, error) {
	return ns.slasher.ReadState(ctx, sr, ns.candIndexer, method, args...)
}

func (ns *nativeStakingV2) Register(r *protocol.Registry) error {
	return r.Register(_protocolID, ns)
}

// ForceRegister registers the protocol with a unique ID and force replacing the previous protocol if it exists
func (ns *nativeStakingV2) ForceRegister(r *protocol.Registry) error {
	return r.ForceRegister(_protocolID, ns)
}

func (ns *nativeStakingV2) Name() string {
	return _protocolID
}

func (ns *nativeStakingV2) filterAndSortCandidatesByVoteScore(list state.CandidateList, ts time.Time) state.CandidateList {
	candidates := make(map[string]*state.Candidate)
	candidateScores := make(map[string]*big.Int)
	for _, cand := range list {
		if cand.Votes.Cmp(ns.scoreThreshold) >= 0 {
			clone := cand.Clone()
			candidates[string(clone.CanName)] = clone
			candidateScores[string(clone.CanName)] = clone.Votes
		}
	}
	sorted := util.Sort(candidateScores, uint64(ts.Unix()))
	res := make(state.CandidateList, 0, len(sorted))
	for _, name := range sorted {
		res = append(res, candidates[name])
	}
	return res
}

func isCandidateQConReady(ctx context.Context, sr protocol.StateReader, cand *state.Candidate, checkHeight uint64) (bool, error) {
	if sr == nil || cand == nil {
		return false, nil
	}
	idStr := cand.Identity
	if idStr == "" {
		idStr = cand.Address
	}
	if idStr == "" {
		return false, nil
	}
	addr, err := address.FromString(idStr)
	if err != nil {
		return false, nil
	}
	var cid [20]byte
	copy(cid[:], addr.Bytes())
	rec, err := staking.ReadCandidateGuard(sr, cid)
	if err != nil {
		if errors.Cause(err) == state.ErrStateNotExist || errors.Is(err, state.ErrStateNotExist) {
			return false, nil
		}
		return false, err
	}
	ready := rec != nil && rec.IsGuarded() && rec.Generation > 0 &&
		rec.SubRootAlgID == pqcrypto.AlgSLHDSA192s && len(rec.ConsensusSubRootPK) == pqcrypto.AlgSLHDSA192s.PublicKeySize()
	if !ready {
		return false, nil
	}
	freeze, frozen, err := staking.ActiveEmergencyFreeze(ctx, sr, checkHeight)
	if err != nil {
		return false, err
	}
	if frozen && freeze != nil && !freeze.IsPreFreezeCandidate(cid) {
		return false, nil
	}
	return true, nil
}

func candidateReadinessKey(cand *state.Candidate) string {
	if cand == nil {
		return ""
	}
	if cand.Identity != "" {
		return cand.Identity
	}
	return cand.Address
}

func isQConDualPollActive(ctx context.Context, sr protocol.StateReader, targetEpochEnd uint64) bool {
	g, ok := genesis.ExtractGenesisContext(ctx)
	if !ok || g.QConDualBlockHeight == math.MaxUint64 || targetEpochEnd < g.QConDualBlockHeight {
		return false
	}
	if fCtx, ok := protocol.GetFeatureCtx(ctx); ok {
		return fCtx.EnableQConStageA
	}
	if fwCtx, ok := protocol.GetFeatureWithHeightCtx(ctx); ok && fwCtx.EnableQConStageA != nil {
		if sr != nil {
			if h, err := sr.Height(); err == nil {
				return fwCtx.EnableQConStageA(h) || fwCtx.EnableQConStageA(targetEpochEnd)
			}
		}
		return fwCtx.EnableQConStageA(targetEpochEnd)
	}
	return g.IsQConStageA(targetEpochEnd)
}

func candidateReadyMap(readyList state.CandidateList) map[string]bool {
	m := make(map[string]bool, len(readyList))
	for _, c := range readyList {
		if key := candidateReadinessKey(c); key != "" {
			m[key] = true
		}
	}
	return m
}

func buildQConReadyList(ctx context.Context, sr protocol.StateReader, candidates state.CandidateList, checkHeight uint64) (state.CandidateList, error) {
	if sr == nil || len(candidates) == 0 {
		return nil, nil
	}
	ready := make(state.CandidateList, 0, len(candidates))
	for _, c := range candidates {
		ok, err := isCandidateQConReady(ctx, sr, c, checkHeight)
		if err != nil {
			return nil, err
		}
		if ok {
			ready = append(ready, c.Clone())
		}
	}
	return ready, nil
}

func prioritizeQConReadyCandidatesWithMap(sorted state.CandidateList, readySet map[string]bool) state.CandidateList {
	if len(sorted) == 0 || len(readySet) == 0 {
		return sorted
	}
	var readyActive, unreadyActive, zeroVotes state.CandidateList
	for _, c := range sorted {
		if c == nil || c.Votes == nil || c.Votes.Sign() <= 0 {
			zeroVotes = append(zeroVotes, c)
			continue
		}
		if readySet[candidateReadinessKey(c)] {
			readyActive = append(readyActive, c)
		} else {
			unreadyActive = append(unreadyActive, c)
		}
	}
	if len(readyActive) == 0 {
		return sorted
	}
	// Preserve vote-score order within each tier without truncating candidates so
	// downstream probation filtering retains enough replacements to fill all seats.
	out := make(state.CandidateList, 0, len(sorted))
	out = append(out, readyActive...)
	out = append(out, unreadyActive...)
	out = append(out, zeroVotes...)
	return out
}

func prioritizeQConReadyCandidates(ctx context.Context, sr protocol.StateReader, sorted state.CandidateList, targetEpochEnd uint64) (state.CandidateList, error) {
	return prioritizeQConReadyCandidatesAtHeight(ctx, sr, sorted, targetEpochEnd, 0)
}

func prioritizeQConReadyCandidatesAtHeight(ctx context.Context, sr protocol.StateReader, sorted state.CandidateList, targetEpochEnd, checkHeight uint64) (state.CandidateList, error) {
	if sr == nil || len(sorted) == 0 || !isQConDualPollActive(ctx, sr, targetEpochEnd) {
		return sorted, nil
	}
	readyList, err := buildQConReadyList(ctx, sr, sorted, checkHeight)
	if err != nil {
		return nil, err
	}
	return prioritizeQConReadyCandidatesWithMap(sorted, candidateReadyMap(readyList)), nil
}

func filterQConReadyCandidates(ctx context.Context, sr protocol.StateReader, sorted state.CandidateList, height, _ uint64) (state.CandidateList, error) {
	if sr == nil || len(sorted) == 0 {
		return sorted, nil
	}
	reg, hasReg := protocol.GetRegistry(ctx)
	if !hasReg {
		return sorted, nil
	}
	rp := rolldpos.FindProtocol(reg)
	if rp == nil {
		return sorted, nil
	}
	nextEpochEnd := rp.GetEpochLastBlockHeight(rp.GetEpochNum(height) + 1)
	return prioritizeQConReadyCandidatesAtHeight(ctx, sr, sorted, nextEpochEnd, height)
}
