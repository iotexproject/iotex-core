// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"sort"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
)

const maxActiveSubtreeCertsPerCandidate = 16

type releaseSelfStakePlan struct {
	index       uint64
	migrateBG   *bucketguard.Guard
	change      bucketChange
	withdrawLog *action.TransactionLog
	preBucket   *VoteBucket
}

func addProtectedBucketToRecord(g *CandidateGuardRecord, idx uint64) {
	for _, i := range g.ProtectedSelfStakeBuckets {
		if i == idx {
			return
		}
	}
	g.ProtectedSelfStakeBuckets = append(g.ProtectedSelfStakeBuckets, idx)
	sort.Slice(g.ProtectedSelfStakeBuckets, func(i, j int) bool { return g.ProtectedSelfStakeBuckets[i] < g.ProtectedSelfStakeBuckets[j] })
}

func removeProtectedBucketFromRecord(g *CandidateGuardRecord, idx uint64) bool {
	filtered := make([]uint64, 0, len(g.ProtectedSelfStakeBuckets))
	removed := false
	for _, i := range g.ProtectedSelfStakeBuckets {
		if i == idx {
			removed = true
			continue
		}
		filtered = append(filtered, i)
	}
	g.ProtectedSelfStakeBuckets = filtered
	return removed
}

func removeProtectedThirdPartyBucket(sm protocol.StateManager, cid [20]byte, bucketIndex uint64) error {
	g, err := ReadCandidateGuard(sm, cid)
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil
	}
	if err != nil {
		return err
	}
	if removeProtectedBucketFromRecord(g, bucketIndex) {
		return PutCandidateGuard(sm, cid, g)
	}
	return nil
}

func qconDomain(ctx context.Context) [32]byte {
	g := genesis.MustExtractGenesisContext(ctx)
	return candguard.QConDomain(protocol.MustGetBlockchainCtx(ctx).ChainID, g.Hash())
}
func rawAddress(a address.Address) (out [20]byte) {
	if a != nil {
		copy(out[:], a.Bytes())
	}
	return
}

// ApplyBindCandidateGuard applies IIP-66 BIND atomically. The enclosing action
// dispatcher remains responsible for gas settlement and the sender account nonce.
func (p *Protocol) ApplyBindCandidateGuard(ctx context.Context, csm CandidateStateManager, m *candguard.BindCandidateGuard) (logs []*action.Log, result error) {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		return nil, candguard.ErrGuardScope
	}
	concrete, ok := csm.(*candSM)
	if !ok || !concrete.candidateGuardEnforced {
		return nil, candguard.ErrGuardScope
	}
	snapshot := csm.SM().Snapshot()
	center := concrete.candCenter.Clone()
	defer func() {
		if result != nil {
			logs = nil
			concrete.candCenter = center
			if err := csm.SM().Revert(snapshot); err != nil {
				result = errors.Wrap(err, "candidate guard revert")
			}
		}
	}()
	id, err := address.FromBytes(m.CandidateID[:])
	if err != nil {
		return nil, err
	}
	c := csm.GetByIdentifier(id)
	if c == nil {
		return nil, errCandNotExist
	}
	if !address.Equal(c.Owner, protocol.MustGetActionCtx(ctx).Caller) {
		return nil, candguard.ErrGuardScope
	}
	if _, err = ReadCandidateGuard(csm.SR(), m.CandidateID); err == nil {
		return nil, candguard.ErrCandidateGuarded
	} else if errors.Cause(err) != state.ErrStateNotExist {
		return nil, err
	}
	if err = uniqueCandidateKeys(csm.SR(), m.CandidateID, m.RootPubKey, m.ConsensusSubRootPK); err != nil {
		return nil, err
	}
	if err = candguard.VerifyBind(qconDomain(ctx), rawAddress(c.Owner), m); err != nil {
		return nil, err
	}
	g := &CandidateGuardRecord{Guard: candguard.Guard{RootAlgID: m.RootAlgID, RootPubKey: bytes.Clone(m.RootPubKey), SubRootAlgID: m.SubRootAlgID, ConsensusSubRootPK: bytes.Clone(m.ConsensusSubRootPK), Generation: 1, BoundHeight: protocol.MustGetBlockCtx(ctx).BlockHeight, RewardRoutingLocked: m.RewardRoutingLocked}}
	if c.isSelfStakeBucketSettled() {
		entry, err := protectedCandidateBucket(csm.SR(), c.SelfStakeBucketIdx)
		if err != nil {
			return nil, err
		}
		if entry != nil {
			return nil, candguard.ErrGuardScope
		}
		selfStakeBucket, err := csm.NativeBucket(c.SelfStakeBucketIdx)
		if err != nil {
			return nil, err
		}
		isOwnerSelfStake := address.Equal(selfStakeBucket.Owner, c.Owner)
		bg, err := getBucketGuard(csm.SR(), c.SelfStakeBucketIdx)
		if err != nil {
			return nil, err
		}
		if isOwnerSelfStake && bg.IsGuarded() {
			return nil, candguard.ErrGuardScope
		}
		// Only protect a third-party endorsed self-stake bucket if the endorser
		// has explicitly bound a PQ BucketGuard; otherwise retain normal ECDSA revocation.
		if isOwnerSelfStake || bg.IsGuarded() {
			g.ProtectedSelfStakeBuckets = []uint64{c.SelfStakeBucketIdx}
		}
	}
	if m.RewardRoutingLocked {
		g.Routing, err = p.effectiveCandidateRouting(ctx, csm, c)
		if err != nil {
			return nil, err
		}
		c.Reward, _ = address.FromBytes(g.Routing.RewardAddress)
		c.RewardAddressUpdated = true
	}
	// Freeze the legacy owner-based identity before installing the guard.
	c.Identifier = c.GetIdentifier()
	if err = csm.Upsert(c); err != nil {
		return nil, err
	}
	if err = PutCandidateGuard(csm.SM(), m.CandidateID, g); err != nil {
		return nil, err
	}
	return p.candidateGuardEvent(ctx, m.CandidateID, 0, 0, 0, g, c.Owner, c.Owner), nil
}

// ApplyGuardedCandidateOp verifies a scoped root authorization and applies one
// candidate operation. It never changes the action caller to impersonate an owner.
func (p *Protocol) ApplyGuardedCandidateOp(ctx context.Context, csm CandidateStateManager, m *candguard.GuardedCandidateOp) ([]*action.Log, error) {
	logs, _, err := p.applyGuardedCandidateOpWithLogs(ctx, csm, m)
	return logs, err
}

func (p *Protocol) applyGuardedCandidateOpWithLogs(ctx context.Context, csm CandidateStateManager, m *candguard.GuardedCandidateOp) (logs []*action.Log, tLogs []*action.TransactionLog, result error) {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		return nil, nil, candguard.ErrGuardScope
	}
	concrete, ok := csm.(*candSM)
	if !ok || !concrete.candidateGuardEnforced {
		return nil, nil, candguard.ErrGuardScope
	}
	snapshot := csm.SM().Snapshot()
	center := concrete.candCenter.Clone()
	defer func() {
		if result != nil {
			logs = nil
			tLogs = nil
			concrete.candCenter = center
			if err := csm.SM().Revert(snapshot); err != nil {
				result = errors.Wrap(err, "candidate guard revert")
			}
		}
	}()
	if err := m.Validate(); err != nil {
		return nil, nil, err
	}
	if m.Op == candguard.OpEmergencyElectionFreeze {
		height := protocol.MustGetBlockCtx(ctx).BlockHeight
		if len(m.Sponsor) > 0 && !bytes.Equal(m.Sponsor, protocol.MustGetActionCtx(ctx).Caller.Bytes()) {
			return nil, nil, candguard.ErrGuardScope
		}
		if m.AnchorHeight > 0 {
			if m.AnchorHeight > height || height > m.Deadline || m.Deadline-m.AnchorHeight > candguard.MaxDeadlineWindow {
				return nil, nil, candguard.ErrGuardMismatch
			}
			h, herr := anchorBlockHash(ctx)(m.AnchorHeight)
			if herr != nil {
				return nil, nil, herr
			}
			if h != m.AnchorHash {
				return nil, nil, candguard.ErrGuardMismatch
			}
		}
		var payload candguard.EmergencyElectionFreezePayload
		if err := payload.UnmarshalBinary(m.FreezePayload); err != nil {
			return nil, nil, err
		}
		logs, err := p.ApplyEmergencyElectionFreeze(ctx, csm, &payload)
		return logs, nil, err
	}
	id, err := address.FromBytes(m.CandidateID[:])
	if err != nil {
		return nil, nil, err
	}
	c := csm.GetByIdentifier(id)
	if c == nil {
		return nil, nil, errCandNotExist
	}
	cur, err := ReadCandidateGuard(csm.SR(), m.CandidateID)
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil, nil, candguard.ErrCandidateNotGuarded
	}
	if err != nil {
		return nil, nil, err
	}
	height := protocol.MustGetBlockCtx(ctx).BlockHeight
	if err = candguard.CheckOp(&cur.Guard, m, height, rawAddress(protocol.MustGetActionCtx(ctx).Caller), anchorBlockHash(ctx)); err != nil {
		return nil, nil, err
	}
	// A serialization roundtrip creates a deep copy, including locked routing.
	encoded, err := cur.Serialize()
	if err != nil {
		return nil, nil, err
	}
	next := new(CandidateGuardRecord)
	if err = next.Deserialize(encoded); err != nil {
		return nil, nil, err
	}
	oldOwner := c.Owner
	preTransferClearedSelfStake := uint64(candidateNoSelfStakeBucketIndex)
	if m.Op == candguard.OpTransferOwnership && c.isSelfStakeBucketSettled() {
		preTransferClearedSelfStake = c.SelfStakeBucketIdx
	}
	releasePlan, err := p.prepareCandidateGuardEffect(ctx, csm, c, next, m)
	if err != nil {
		return nil, nil, err
	}
	if m.Op != candguard.OpTransferOwnership || c.isSelfStakeBucketSettled() {
		preTransferClearedSelfStake = candidateNoSelfStakeBucketIndex
	}
	if err = uniqueCandidateKeys(csm.SR(), m.CandidateID, next.RootPubKey, next.ConsensusSubRootPK); err != nil {
		return nil, nil, err
	}
	trial := concrete.candCenter.Clone()
	if err = trial.Upsert(c); err != nil {
		return nil, nil, err
	}
	grant, err := candguard.VerifyOp(qconDomain(ctx), rawAddress(oldOwner), &cur.Guard, m)
	if err != nil {
		return nil, nil, err
	}
	if m.Op == candguard.OpPublishSubtreeCert {
		if err = p.publishCandidateCertificate(ctx, csm, m, next); err != nil {
			return nil, nil, err
		}
	}
	if err = concrete.upsertCandidateAuthorized(c, grant, candProtocolAuth{}); err != nil {
		return nil, nil, err
	}
	next.Nonce++
	if err = PutCandidateGuard(csm.SM(), m.CandidateID, next); err != nil {
		return nil, nil, err
	}
	if err = p.updateEmergencyFreezeForCandidateOp(csm, m, c, preTransferClearedSelfStake, releasePlan); err != nil {
		return nil, nil, err
	}
	if releasePlan != nil {
		if releasePlan.migrateBG != nil {
			if err = putBucketGuard(csm.SM(), releasePlan.index, releasePlan.migrateBG); err != nil {
				return nil, nil, err
			}
		}
		if releasePlan.change != nil {
			if err = releasePlan.change.apply(ctx, csm, candReleaseAuth); err != nil {
				return nil, nil, err
			}
		}
		if releasePlan.withdrawLog != nil {
			tLogs = append(tLogs, releasePlan.withdrawLog)
		}
	}
	return p.candidateGuardEvent(ctx, m.CandidateID, m.Op, cur.Generation, cur.Nonce, next, oldOwner, c.Owner), tLogs, nil
}

func (p *Protocol) updateEmergencyFreezeForCandidateOp(
	csm CandidateStateManager,
	m *candguard.GuardedCandidateOp,
	updatedCand *Candidate,
	preTransferClearedSelfStake uint64,
	releasePlan *releaseSelfStakePlan,
) error {
	freeze, err := loadActiveEmergencyFreeze(csm.SM())
	if err != nil || freeze == nil || !freeze.IsPreFreezeCandidate(m.CandidateID) {
		return err
	}
	switch m.Op {
	case candguard.OpTransferOwnership:
		// Remove only a bonus already accounted for in the frozen snapshot.
		// A bucket activated after the trigger cannot acquire one without
		// membership in the trigger-time protection set below.
		if preTransferClearedSelfStake != candidateNoSelfStakeBucketIndex &&
			freeze.HasFrozenSelfStakeBonus(m.CandidateID, preTransferClearedSelfStake) {
			_, oldBonus := freeze.TakeSelfStakeBonus(m.CandidateID)
			freeze.SubVote(m.CandidateID, oldBonus)
			return PutEmergencyElectionFreeze(csm.SM(), freeze)
		}
	case candguard.OpActivateSelfStake:
		// Replacing self-stake must remove its tracked bonus even when the
		// replacement is ineligible to contribute a new frozen bonus.
		_, oldBonus := freeze.TakeSelfStakeBonus(m.CandidateID)
		if oldBonus.Sign() > 0 {
			freeze.SubVote(m.CandidateID, oldBonus)
		}
		if updatedCand != nil && updatedCand.isSelfStakeBucketSettled() {
			newB, err := csm.NativeBucket(m.SelfStakeBucketIndex)
			if err != nil {
				return err
			}
			if freeze.IsPreFreezeProtectedBucket(newB.Index) {
				newBonus := new(big.Int).Sub(p.eligibleBucketVoteWeight(newB, true, freeze), p.eligibleBucketVoteWeight(newB, false, freeze))
				if newBonus.Sign() > 0 {
					freeze.AddVote(m.CandidateID, newBonus)
					freeze.SetSelfStakeBonus(m.CandidateID, newB.Index, newBonus)
				}
			}
		}
		return PutEmergencyElectionFreeze(csm.SM(), freeze)
	case candguard.OpDeactivate:
		if m.DeactivateOp == 1 {
			_, bonus := freeze.TakeSelfStakeBonus(m.CandidateID)
			if bonus.Sign() > 0 {
				freeze.SubVote(m.CandidateID, bonus)
				return PutEmergencyElectionFreeze(csm.SM(), freeze)
			}
		}
	case candguard.OpReleaseSelfStake:
		if releasePlan == nil || !freeze.IsPreFreezeProtectedBucket(releasePlan.index) {
			return nil
		}
		if releasePlan.migrateBG != nil && releasePlan.index < freeze.SnapshotBucketCount {
			freeze.AddPreFreezeBucket(releasePlan.index)
			return PutEmergencyElectionFreeze(csm.SM(), freeze)
		}
		if releasePlan.preBucket != nil && releasePlan.preBucket.Index < freeze.SnapshotBucketCount {
			switch ch := releasePlan.change.(type) {
			case *restakeChange:
				oldW := p.eligibleBucketVoteWeight(releasePlan.preBucket, false, freeze)
				newW := p.eligibleBucketVoteWeight(ch.bucket, false, freeze)
				return adjustFrozenCandidateWeight(csm.SM(), freeze, m.CandidateID, oldW, newW)
			case *unstakeChange:
				oldW := p.eligibleBucketVoteWeight(releasePlan.preBucket, false, freeze)
				return adjustFrozenCandidateWeight(csm.SM(), freeze, m.CandidateID, oldW, big.NewInt(0))
			}
		}
	}
	return nil
}

// ApplyEmergencyElectionFreeze verifies a 17/24 epoch committee quorum proof and
// freezes candidate election weights at the current block height.
func (p *Protocol) ApplyEmergencyElectionFreeze(
	ctx context.Context,
	csm CandidateStateManager,
	payload *candguard.EmergencyElectionFreezePayload,
) (logs []*action.Log, result error) {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if !featureCtx.EnableQConStageA {
		return nil, candguard.ErrGuardScope
	}
	concrete, ok := csm.(*candSM)
	if !ok || !concrete.candidateGuardEnforced {
		return nil, candguard.ErrGuardScope
	}
	snapshot := csm.SM().Snapshot()
	center := concrete.candCenter.Clone()
	defer func() {
		if result != nil {
			logs = nil
			concrete.candCenter = center
			if rerr := csm.SM().Revert(snapshot); rerr != nil {
				result = errors.Wrap(rerr, "emergency election freeze revert")
			}
		}
	}()
	if payload == nil {
		return nil, candguard.ErrGuardScope
	}
	if _, err := payload.MarshalBinary(); err != nil {
		return nil, err
	}
	existing, err := loadActiveEmergencyFreeze(csm.SR())
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, candguard.ErrGuardMismatch
	}
	if err := p.ensureEpochCommitteeFrozenForHandle(ctx, csm); err != nil {
		return nil, err
	}
	rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx))
	if rp == nil {
		return nil, errors.New("missing epoch protocol")
	}
	blkHeight := protocol.MustGetBlockCtx(ctx).BlockHeight
	curEpoch := rp.GetEpochNum(blkHeight)
	if curEpoch == 0 || payload.TriggerEpoch != curEpoch {
		return nil, candguard.ErrGuardMismatch
	}
	var rec *EpochCommitteeRecord
	switch payload.CommitteeEpoch {
	case curEpoch:
		rec, err = ReadEpochCommittee(csm.SR(), curEpoch)
		if errors.Cause(err) == state.ErrStateNotExist {
			return nil, candguard.ErrGuardMismatch
		}
		if err != nil {
			return nil, err
		}
	case curEpoch - 1:
		if curEpoch <= 1 {
			return nil, candguard.ErrGuardScope
		}
		if _, cerr := ReadEpochCommittee(csm.SR(), curEpoch); cerr == nil {
			// Current epoch's committee is already frozen; stale previous-epoch quorum is rejected.
			return nil, candguard.ErrGuardMismatch
		} else if errors.Cause(cerr) != state.ErrStateNotExist {
			return nil, cerr
		}
		rec, err = ReadEpochCommittee(csm.SR(), payload.CommitteeEpoch)
		if errors.Cause(err) == state.ErrStateNotExist {
			return nil, candguard.ErrGuardMismatch
		}
		if err != nil {
			return nil, err
		}
	default:
		return nil, candguard.ErrGuardScope
	}
	if len(rec.Members) < candguard.MinEmergencyFreezeQuorum {
		return nil, candguard.ErrGuardScope
	}
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	memberIDs := make([][20]byte, len(rec.Members))
	memberMap := make(map[[20]byte]*EpochCommitteeMember, len(rec.Members))
	for i := range rec.Members {
		m := &rec.Members[i]
		memberIDs[i] = m.CandidateID
		memberMap[m.CandidateID] = m
	}
	if payload.SetHash != candguard.EpochCommitteeSetHash(bcCtx.ChainID, rec.Epoch, memberIDs) {
		return nil, candguard.ErrGuardMismatch
	}
	transcript := candguard.EncodeEmergencyElectionFreezeTranscript(bcCtx.ChainID, rec.Epoch, payload.SetHash, payload.TriggerEpoch, payload.Nonce)
	ecdsaDigest := hash.Hash256b(transcript)
	for _, s := range payload.Signers {
		member := memberMap[s.CandidateID]
		if member == nil {
			return nil, candguard.ErrGuardScope
		}
		if member.HasGuard {
			switch s.Role {
			case candguard.EmergencyFreezeRoleRoot:
				if verr := candguard.VerifyEmergencyFreezeMemberSig(member.Guard.RootAlgID, member.Guard.RootPubKey, transcript, s.Signature); verr != nil {
					return nil, verr
				}
			case candguard.EmergencyFreezeRoleSubRoot:
				if len(member.Guard.ConsensusSubRootPK) == 0 {
					return nil, candguard.ErrGuardScope
				}
				if verr := candguard.VerifyEmergencyFreezeMemberSig(member.Guard.SubRootAlgID, member.Guard.ConsensusSubRootPK, transcript, s.Signature); verr != nil {
					return nil, verr
				}
			default:
				return nil, candguard.ErrGuardScope
			}
			continue
		}
		if featureCtx.EnableQConPure || s.Role != candguard.EmergencyFreezeRoleECDSA || len(s.Signature) != 65 {
			return nil, candguard.ErrGuardScope
		}
		pub, rerr := crypto.SigToPub(ecdsaDigest[:], s.Signature)
		if rerr != nil || pub == nil || crypto.PubkeyToAddress(*pub) != common.Address(member.OperatorAddr) {
			return nil, candguard.ErrGuardSignature
		}
	}

	var tc totalBucketCount
	if _, err := csm.SR().State(
		&tc,
		protocol.NamespaceOption(_stakingNameSpace),
		protocol.KeyOption(TotalBucketKey),
	); err != nil && errors.Cause(err) != state.ErrStateNotExist {
		return nil, errors.Wrap(err, "read total bucket count for emergency freeze")
	}

	allCands := concrete.candCenter.All()
	frozenWeights := make([]FrozenCandidateWeight, 0, len(allCands))
	frozenBonuses := make([]FrozenCandidateBonus, 0, len(allCands))
	for _, cand := range allCands {
		cid := candidateID(cand)
		votes := new(big.Int).Set(cand.Votes)
		if featureCtx.StoreVoteOfNFTBucketIntoView {
			csVotes, cerr := p.contractStakingVotesFromView(ctx, cand.GetIdentifier(), concrete.DirtyView())
			if cerr != nil {
				return nil, cerr
			}
			if csVotes != nil {
				votes.Add(votes, csVotes)
			}
		}
		frozenWeights = append(frozenWeights, FrozenCandidateWeight{
			CandidateID: cid,
			Votes:       votes,
		})
		if cand.isSelfStakeBucketSettled() {
			selfB, berr := csm.NativeBucket(cand.SelfStakeBucketIdx)
			if berr != nil && errors.Cause(berr) != state.ErrStateNotExist {
				return nil, berr
			}
			if berr == nil && selfB != nil && !selfB.isUnstaked() {
				bonus := new(big.Int).Sub(p.calculateVoteWeight(selfB, true), p.calculateVoteWeight(selfB, false))
				if bonus.Sign() > 0 {
					frozenBonuses = append(frozenBonuses, FrozenCandidateBonus{
						CandidateID: cid,
						BucketIndex: cand.SelfStakeBucketIdx,
						Bonus:       bonus,
					})
				}
			}
		}
	}
	sort.Slice(frozenWeights, func(i, j int) bool {
		return bytes.Compare(frozenWeights[i].CandidateID[:], frozenWeights[j].CandidateID[:]) < 0
	})
	sort.Slice(frozenBonuses, func(i, j int) bool {
		return bytes.Compare(frozenBonuses[i].CandidateID[:], frozenBonuses[j].CandidateID[:]) < 0
	})

	candGuardEntries, err := ListCandidateGuards(csm.SR())
	if err != nil {
		return nil, err
	}
	preFreezeCandidates := make([][20]byte, 0, len(candGuardEntries))
	var preFreezeProtectedBuckets []uint64
	for _, entry := range candGuardEntries {
		if entry.Record.IsGuarded() && entry.Record.BoundHeight < blkHeight {
			preFreezeCandidates = append(preFreezeCandidates, entry.CandidateID)
			preFreezeProtectedBuckets = append(preFreezeProtectedBuckets, entry.Record.ProtectedSelfStakeBuckets...)
		}
	}
	sort.Slice(preFreezeCandidates, func(i, j int) bool {
		return bytes.Compare(preFreezeCandidates[i][:], preFreezeCandidates[j][:]) < 0
	})

	sort.Slice(preFreezeProtectedBuckets, func(i, j int) bool {
		return preFreezeProtectedBuckets[i] < preFreezeProtectedBuckets[j]
	})
	// Compact the sorted slice without map iteration.
	unique := preFreezeProtectedBuckets[:0]
	for _, idx := range preFreezeProtectedBuckets {
		if len(unique) == 0 || unique[len(unique)-1] != idx {
			unique = append(unique, idx)
		}
	}
	preFreezeProtectedBuckets = unique

	snapBuckets := tc.Count()
	bgPrefix := []byte{_bucketGuard}
	bgEnd := append([]byte{_bucketGuard}, bytes.Repeat([]byte{255}, 8)...)
	_, bgIter, bgErr := csm.SR().States(
		protocol.NamespaceOption(_stakingNameSpace),
		protocol.RangeOption(bgPrefix, bgEnd),
		protocol.ObjectOption(&BucketGuardRecord{}),
	)
	if bgErr != nil && errors.Cause(bgErr) != state.ErrStateNotExist {
		return nil, errors.Wrap(bgErr, "scan bucket guards for emergency freeze")
	}
	var preFreezeBuckets []uint64
	if bgErr == nil {
		preFreezeBuckets = make([]uint64, 0, bgIter.Size())
		for i := 0; i < bgIter.Size(); i++ {
			var r BucketGuardRecord
			k, nerr := bgIter.Next(&r)
			if nerr != nil {
				return nil, nerr
			}
			if len(k) == 9 && k[0] == _bucketGuard && r.IsGuarded() && r.BoundHeight < blkHeight {
				idx := binary.BigEndian.Uint64(k[1:])
				if idx < snapBuckets {
					preFreezeBuckets = append(preFreezeBuckets, idx)
				}
			}
		}
		sort.Slice(preFreezeBuckets, func(i, j int) bool { return preFreezeBuckets[i] < preFreezeBuckets[j] })
	}

	freeze := &EmergencyElectionFreezeState{
		Active:                    true,
		TriggerHeight:             blkHeight,
		SnapshotEpoch:             curEpoch,
		SnapshotBucketCount:       snapBuckets,
		FrozenWeights:             frozenWeights,
		PreFreezeCandidates:       preFreezeCandidates,
		PreFreezeBuckets:          preFreezeBuckets,
		FrozenSelfStakeBonuses:    frozenBonuses,
		PreFreezeProtectedBuckets: preFreezeProtectedBuckets,
	}
	if err := PutEmergencyElectionFreeze(csm.SM(), freeze); err != nil {
		return nil, err
	}
	return p.emergencyElectionFreezeEvent(ctx, rec.Epoch, blkHeight, payload.SetHash, uint32(len(payload.Signers))), nil
}

// EmergencyElectionFreezeActivated(uint64,uint64,bytes32,uint32)
func (p *Protocol) emergencyElectionFreezeEvent(ctx context.Context, committeeEpoch, triggerHeight uint64, setHash [32]byte, signerCount uint32) []*action.Log {
	sig := crypto.Keccak256([]byte("EmergencyElectionFreezeActivated(uint64,uint64,bytes32,uint32)"))
	var epochTopic hash.Hash256
	binary.BigEndian.PutUint64(epochTopic[24:], committeeEpoch)
	var data []byte
	for _, v := range []uint64{triggerHeight, uint64(signerCount)} {
		word := make([]byte, 32)
		binary.BigEndian.PutUint64(word[24:], v)
		data = append(data, word...)
	}
	r := newReceiptLog(p.addr.String())
	r.AddEvent(action.Topics{hash.BytesToHash256(sig), epochTopic, hash.BytesToHash256(setHash[:])}, data)
	return r.Build(ctx, nil)
}

func (p *Protocol) prepareCandidateGuardEffect(ctx context.Context, csm CandidateStateManager, c *Candidate, g *CandidateGuardRecord, m *candguard.GuardedCandidateOp) (*releaseSelfStakePlan, error) {
	height := protocol.MustGetBlockCtx(ctx).BlockHeight
	switch m.Op {
	case candguard.OpUpdateProfile:
		if m.Name != "" {
			if !action.IsValidCandidateName(m.Name) {
				return nil, candguard.ErrGuardScope
			}
			c.Name = m.Name
		}
		if len(m.OperatorAddress) > 0 {
			c.Operator, _ = address.FromBytes(m.OperatorAddress)
		}
		if len(m.RewardAddress) > 0 {
			c.Reward, _ = address.FromBytes(m.RewardAddress)
			c.RewardAddressUpdated = true
			if g.Routing != nil {
				g.Routing.RewardAddress = bytes.Clone(m.RewardAddress)
			}
		}
		if len(m.BLSPubKey) > 0 {
			if protocol.MustGetFeatureCtx(ctx).EnableQConPure {
				return nil, candguard.ErrGuardScope
			}
			if err := VerifyBLSPop(m.BLSPubKey, m.BLSPop, c.GetIdentifier()); err != nil {
				return nil, err
			}
			if csm.HasBLSPubKeyOtherThan(m.BLSPubKey, c.GetIdentifier()) {
				return nil, candguard.ErrGuardScope
			}
			c.BLSPubKey = bytes.Clone(m.BLSPubKey)
		}
	case candguard.OpTransferOwnership:
		owner, _ := address.FromBytes(m.NewOwner)
		if err := checkGuardedNewOwner(csm.SR(), c.Owner, owner, true); err != nil {
			return nil, err
		}
		if csm.GetByOwner(owner) != nil {
			return nil, candguard.ErrGuardScope
		}
		if other := csm.GetByIdentifier(owner); other != nil && !address.Equal(other.GetIdentifier(), c.GetIdentifier()) {
			return nil, candguard.ErrGuardScope
		}
		c.Owner = owner
		if c.isSelfStakeBucketSettled() {
			b, err := csm.NativeBucket(c.SelfStakeBucketIdx)
			if errors.Cause(err) == state.ErrStateNotExist {
				c.SelfStakeBucketIdx = candidateNoSelfStakeBucketIndex
				c.SelfStake = new(big.Int)
			} else if err != nil {
				return nil, err
			} else {
				status, err := NewEndorsementStateReader(csm.SR()).Status(protocol.MustGetFeatureCtx(ctx), b.Index, height)
				if err != nil {
					return nil, err
				}
				if status == EndorseExpired {
					if b.isUnstaked() {
						c.SelfStakeBucketIdx = candidateNoSelfStakeBucketIndex
						c.SelfStake = new(big.Int)
					} else if err = p.clearCandidateSelfStake(b, c); err != nil {
						return nil, err
					}
				}
			}
		}
	case candguard.OpActivateSelfStake:
		b, err := csm.NativeBucket(m.SelfStakeBucketIndex)
		if err != nil {
			return nil, err
		}
		bg, err := getBucketGuard(csm.SR(), b.Index)
		if err != nil {
			return nil, err
		}
		isOwnerBucket := address.Equal(b.Owner, c.Owner)
		if isOwnerBucket && bg.IsGuarded() {
			return nil, candguard.ErrGuardScope
		}
		entry, err := protectedCandidateBucket(csm.SR(), b.Index)
		if err != nil {
			return nil, err
		}
		if entry != nil && entry.CandidateID != m.CandidateID {
			return nil, candguard.ErrGuardScope
		}
		if err = p.validateBucketSelfStake(ctx, csm, NewEndorsementStateManager(csm.SM()), b, c); err != nil {
			return nil, err
		}
		if c.SelfStake.Sign() > 0 {
			old, err := csm.NativeBucket(c.SelfStakeBucketIdx)
			if err != nil {
				return nil, err
			}
			if err = p.clearCandidateSelfStake(old, c); err != nil {
				return nil, err
			}
			if !address.Equal(old.Owner, c.Owner) {
				removeProtectedBucketFromRecord(g, old.Index)
			}
		}
		if err = c.SubVote(p.calculateVoteWeight(b, false)); err != nil {
			return nil, err
		}
		if err = c.AddVote(p.calculateVoteWeight(b, true)); err != nil {
			return nil, err
		}
		c.SelfStakeBucketIdx = b.Index
		c.SelfStake = new(big.Int).Set(b.StakedAmount)
		if isOwnerBucket || bg.IsGuarded() {
			addProtectedBucketToRecord(g, b.Index)
		}
	case candguard.OpDeactivate:
		if !c.isSelfStakeBucketSettled() {
			return nil, ErrInvalidSelfStkIndex
		}
		if m.DeactivateOp == 0 {
			if c.DeactivatedAt != 0 {
				return nil, ErrExitAlreadyRequested
			}
			c.DeactivatedAt = candidateExitRequested
		} else {
			switch {
			case c.DeactivatedAt == 0:
				return nil, ErrExitNotRequested
			case c.DeactivatedAt == candidateExitRequested:
				return nil, ErrExitNotScheduled
			case c.DeactivatedAt > height:
				return nil, ErrExitNotReady
			}
			b, err := csm.NativeBucket(c.SelfStakeBucketIdx)
			if err != nil {
				return nil, err
			}
			if err = p.clearCandidateSelfStake(b, c); err != nil {
				return nil, err
			}
			if !address.Equal(b.Owner, c.Owner) {
				removeProtectedBucketFromRecord(g, b.Index)
			}
			c.DeactivatedAt = 0
		}
	case candguard.OpSetVoterRewardOptIn:
		if c.VoterRewardOnchainOptIn {
			return nil, candguard.ErrGuardScope
		}
		c.VoterRewardOnchainOptIn = true
	case candguard.OpSetConsensusSubRoot:
		if len(g.ConsensusSubRootPK) > 0 && len(m.ConsensusSubRootPK) == 0 {
			return nil, candguard.ErrGuardScope
		}
		if m.MinSubtreeSeqFloor > candguard.MaxSubtreeSeqJump {
			return nil, candguard.ErrGuardScope
		}
		g.SubRootAlgID = m.SubRootAlgID
		g.ConsensusSubRootPK = bytes.Clone(m.ConsensusSubRootPK)
		g.MinSubtreeSeqFloor = m.MinSubtreeSeqFloor
		g.Generation++
		g.HighestSubtreeSeq = 0
		g.BoundHeight = height
	case candguard.OpPublishSubtreeCert:
	case candguard.OpRotateRoot:
	case candguard.OpSetRewardRouting:
		if m.RewardRouting.AutoDeposit {
			b, err := csm.NativeBucket(m.RewardRouting.AutoDepositBucketIndex)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(b.Owner.Bytes(), m.RewardRouting.RewardAddress) || !b.AutoStake || b.isUnstaked() {
				return nil, candguard.ErrGuardScope
			}
		}
		r := *m.RewardRouting
		r.RewardAddress = bytes.Clone(r.RewardAddress)
		g.Routing = &r
		g.RewardRoutingLocked = true
		c.Reward, _ = address.FromBytes(r.RewardAddress)
		c.RewardAddressUpdated = true
	case candguard.OpReleaseSelfStake:
		found := false
		filtered := make([]uint64, 0, len(g.ProtectedSelfStakeBuckets))
		for _, idx := range g.ProtectedSelfStakeBuckets {
			if idx == m.SelfStakeBucketIndex {
				found = true
				continue
			}
			filtered = append(filtered, idx)
		}
		if !found {
			return nil, candguard.ErrGuardScope
		}
		if c.isSelfStakeBucketSettled() && c.SelfStakeBucketIdx == m.SelfStakeBucketIndex {
			return nil, candguard.ErrGuardScope
		}
		b, err := fetchNativeBucket(csm, m.SelfStakeBucketIndex, candguard.ErrGuardScope)
		if err != nil {
			return nil, err
		}
		if !address.Equal(b.Owner, c.Owner) {
			// After OpTransferOwnership, a formerly owner-funded self-stake bucket still
			// belongs to the prior owner with no Endorsement record and no BucketGuard, so
			// it must remain releasable while third-party endorsed buckets are blocked.
			if _, eerr := NewEndorsementStateReader(csm.SR()).Get(m.SelfStakeBucketIndex); eerr == nil {
				return nil, candguard.ErrGuardScope
			} else if errors.Cause(eerr) != state.ErrStateNotExist {
				return nil, eerr
			}
		}
		bg, err := getBucketGuard(csm.SR(), m.SelfStakeBucketIndex)
		if err != nil {
			return nil, err
		}
		if bg.IsGuarded() {
			return nil, candguard.ErrGuardScope
		}
		plan := &releaseSelfStakePlan{index: m.SelfStakeBucketIndex, preBucket: copyBucket(b)}
		switch m.DeactivateOp {
		case 0:
			if !protocol.MustGetFeatureCtx(ctx).EnableBucketGuard {
				return nil, candguard.ErrGuardScope
			}
			gen := uint64(1)
			nonce := uint64(0)
			if bg != nil && bg.Generation > 0 {
				gen = bg.Generation + 1
				nonce = bg.Nonce
			}
			g.ProtectedSelfStakeBuckets = filtered
			plan.migrateBG = &bucketguard.Guard{
				AlgID:       g.RootAlgID,
				PublicKey:   bytes.Clone(g.RootPubKey),
				Generation:  gen,
				Nonce:       nonce,
				BoundHeight: height,
			}
		case 1:
			if !b.AutoStake || b.isUnstaked() {
				return nil, candguard.ErrGuardScope
			}
			change, err := p.checkRestake(ctx, csm, m.SelfStakeBucketIndex, b, uint32(b.StakedDuration/(24*time.Hour)), false)
			if err != nil {
				return nil, err
			}
			plan.change = change
		case 2:
			change, err := p.checkUnstake(ctx, csm, m.SelfStakeBucketIndex, b)
			if err != nil {
				return nil, err
			}
			plan.change = change
		case 3:
			opts := []state.AccountCreationOption{}
			if protocol.MustGetFeatureCtx(ctx).CreateLegacyNonceAccount {
				opts = append(opts, state.LegacyNonceAccountTypeOption())
			}
			acct, err := accountutil.LoadAccount(csm.SM(), b.Owner, opts...)
			if err != nil {
				return nil, errors.Wrapf(err, "failed to load account %s", b.Owner.String())
			}
			change, err := p.checkWithdraw(ctx, csm, m.SelfStakeBucketIndex, b, b.Owner, acct)
			if err != nil {
				return nil, err
			}
			g.ProtectedSelfStakeBuckets = filtered
			plan.change = change
			plan.withdrawLog = &action.TransactionLog{
				Type:      iotextypes.TransactionLogType_WITHDRAW_BUCKET,
				Sender:    address.StakingBucketPoolAddr,
				Recipient: b.Owner.String(),
				Amount:    new(big.Int).Set(b.StakedAmount),
			}
		default:
			return nil, candguard.ErrGuardScope
		}
		if m.NewRootGuard != nil {
			g.RootAlgID = m.NewRootGuard.RootAlgID
			g.RootPubKey = bytes.Clone(m.NewRootGuard.RootPubKey)
			g.Generation++
			g.HighestSubtreeSeq = 0
			g.MinSubtreeSeqFloor = 0
			g.BoundHeight = height
		}
		return plan, nil
	default:
		return nil, candguard.ErrGuardScope
	}
	if m.NewRootGuard != nil {
		g.RootAlgID = m.NewRootGuard.RootAlgID
		g.RootPubKey = bytes.Clone(m.NewRootGuard.RootPubKey)
		g.Generation++
		g.HighestSubtreeSeq = 0
		g.MinSubtreeSeqFloor = 0
		g.BoundHeight = height
	}
	return nil, nil
}

func (p *Protocol) publishCandidateCertificate(ctx context.Context, csm CandidateStateManager, m *candguard.GuardedCandidateOp, g *CandidateGuardRecord) error {
	rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx))
	if rp == nil {
		return errors.New("missing epoch protocol")
	}
	curEpoch := rp.GetEpochNum(protocol.MustGetBlockCtx(ctx).BlockHeight)
	cert, err := candguard.VerifyCertificate(qconDomain(ctx), &g.Guard, m.CandidateID, curEpoch, m.SubtreeCert)
	if err != nil {
		return err
	}
	old, err := ReadSubtreeCert(csm.SR(), m.CandidateID, cert.ID)
	if err == nil {
		if bytes.Equal(old.Certificate, m.SubtreeCert) {
			return nil
		}
		return candguard.ErrGuardMismatch
	}
	if errors.Cause(err) != state.ErrStateNotExist {
		return err
	}
	pkHash := sha256.Sum256(cert.PublicKey)
	used, err := ReadUsedXMSSKey(csm.SR(), m.CandidateID, pkHash)
	if err == nil {
		if used.CertID != cert.ID {
			return candguard.ErrDuplicateCandidatePQKey
		}
	} else if errors.Cause(err) != state.ErrStateNotExist {
		return err
	}
	highestSeq := g.HighestSubtreeSeq
	cursor, err := ReadConsensusCursor(csm.SR(), m.CandidateID)
	if err == nil {
		if cursor.Generation > g.Generation {
			return candguard.ErrGuardMismatch
		}
		cursorSameGen := cursor.Generation == g.Generation || (cursor.Generation == 0 && g.Generation == 1 && cursor.HighestSubtreeSeq > 0)
		if cursorSameGen {
			if cert.Sequence <= cursor.HighestSubtreeSeq {
				return candguard.ErrGuardMismatch
			}
			if cursor.HighestSubtreeSeq > highestSeq {
				highestSeq = cursor.HighestSubtreeSeq
			}
		}
	} else if errors.Cause(err) != state.ErrStateNotExist {
		return err
	}
	prefix := append([]byte{_subtreeCert}, m.CandidateID[:]...)
	end := append(bytes.Clone(prefix), bytes.Repeat([]byte{255}, 33)...)
	_, it, err := csm.SR().States(protocol.NamespaceOption(state.StakingNamespace), protocol.RangeOption(prefix, end), protocol.ObjectOption(&StoredSubtreeCert{}))
	if err != nil && errors.Cause(err) != state.ErrStateNotExist {
		return err
	}
	var pruneKeys [][]byte
	activeCount := 0
	if err == nil {
		for i := 0; i < it.Size(); i++ {
			var r StoredSubtreeCert
			k, err := it.Next(&r)
			if err != nil {
				return err
			}
			other, err := candguard.ParseCertificate(r.Certificate)
			if err != nil {
				return err
			}
			if other.Generation == g.Generation && other.Sequence > highestSeq {
				highestSeq = other.Sequence
			}
			if other.ID != cert.ID && (other.Generation < g.Generation || other.Sequence < g.MinSubtreeSeqFloor || other.EndEpoch < curEpoch) {
				pruneKeys = append(pruneKeys, bytes.Clone(k))
				continue
			}
			if other.Sequence == cert.Sequence && other.ID != cert.ID {
				return candguard.ErrGuardMismatch
			}
			if other.ID != cert.ID && bytes.Equal(other.PublicKey, cert.PublicKey) {
				return candguard.ErrDuplicateCandidatePQKey
			}
			activeCount++
		}
	}
	if cert.Sequence > highestSeq && cert.Sequence-highestSeq > candguard.MaxSubtreeSeqJump {
		return candguard.ErrGuardScope
	}
	for _, k := range pruneKeys {
		if _, err := csm.SM().DelState(append(candGuardOptions(k), protocol.ObjectOption(&StoredSubtreeCert{}))...); err != nil && errors.Cause(err) != state.ErrStateNotExist {
			return err
		}
	}
	if activeCount >= maxActiveSubtreeCertsPerCandidate {
		return candguard.ErrGuardScope
	}
	if cert.Sequence > g.HighestSubtreeSeq {
		g.HighestSubtreeSeq = cert.Sequence
	}
	if err := PutUsedXMSSKey(csm.SM(), m.CandidateID, pkHash, &UsedXMSSKeyRecord{CertID: cert.ID, Sequence: cert.Sequence}); err != nil {
		return err
	}
	return PutSubtreeCert(csm.SM(), m.CandidateID, cert.ID, &StoredSubtreeCert{StoredSubtreeCert: candguard.StoredSubtreeCert{Certificate: bytes.Clone(m.SubtreeCert)}})
}

// CandidateGuardChanged(address,bytes32,uint32,uint64,uint64,uint64,uint64,address,address,address)
// indexes candidate ID and root key ID. The remaining fields are ABI words,
// in order: op, consumed generation/nonce, resulting generation/nonce,
// execution owner, resulting owner, sponsor.
func (p *Protocol) candidateGuardEvent(ctx context.Context, id [20]byte, op candguard.Op, generation, nonce uint64, next *CandidateGuardRecord, oldOwner, newOwner address.Address) []*action.Log {
	sig := crypto.Keccak256([]byte("CandidateGuardChanged(address,bytes32,uint32,uint64,uint64,uint64,uint64,address,address,address)"))
	keyID := sha256.Sum256(append(binary.BigEndian.AppendUint32(nil, uint32(next.RootAlgID)), next.RootPubKey...))
	var data []byte
	for _, n := range []uint64{uint64(op), generation, nonce, next.Generation, next.Nonce} {
		word := make([]byte, 32)
		binary.BigEndian.PutUint64(word[24:], n)
		data = append(data, word...)
	}
	for _, a := range []address.Address{oldOwner, newOwner, protocol.MustGetActionCtx(ctx).Caller} {
		word := make([]byte, 32)
		copy(word[12:], a.Bytes())
		data = append(data, word...)
	}
	r := newReceiptLog(p.addr.String())
	r.AddEvent(action.Topics{hash.BytesToHash256(sig), hash.BytesToHash256(id[:]), keyID}, data)
	return r.Build(ctx, nil)
}

func (p *Protocol) effectiveCandidateRouting(ctx context.Context, csm CandidateStateManager, c *Candidate) (*candguard.RewardRouting, error) {
	g := genesis.MustExtractGenesisContext(ctx)
	reward := c.Reward
	if !c.RewardAddressUpdated {
		reward = c.Owner
	}
	r := &candguard.RewardRouting{RewardAddress: bytes.Clone(reward.Bytes()), BlockCommissionBps: 10000, EpochCommissionBps: 10000}
	bridge, reader, err := p.delegateProfileFor(csm.SM(), g.DelegateProfileContractAddress)
	if err != nil {
		return nil, err
	}
	if g.DelegateProfileContractAddress != "" && bridge == nil {
		return nil, errors.New("missing candidate routing reader")
	}
	if bridge != nil {
		rates, err := bridge.Snapshot(ctx, reader, []address.Address{c.GetIdentifier()})
		if err != nil {
			return nil, err
		}
		if rate := rates[c.GetIdentifier().String()]; rate != nil && rate.Configured {
			r.BlockCommissionBps = uint32(rate.BlockCommissionBasisPoints)
			r.EpochCommissionBps = uint32(rate.EpochCommissionBasisPoints)
		}
	}
	if g.AutoDepositContractAddress != "" {
		contract, err := address.FromString(g.AutoDepositContractAddress)
		if err != nil {
			return nil, err
		}
		reader, err := evm.NewSlotReader(ctx, csm.SM())
		if err != nil {
			return nil, err
		}
		key := make([]byte, 64)
		copy(key[12:32], reward.Bytes())
		key[63] = 2
		reg := reader.GetSlot(contract, crypto.Keccak256(key))
		if len(reg) > 0 && reg[len(reg)-1] != 0 {
			key[63] = 1
			v := new(big.Int).SetBytes(reader.GetSlot(contract, crypto.Keccak256(key)))
			if v.Sign() > 0 && v.IsUint64() {
				r.AutoDeposit = true
				r.AutoDepositBucketIndex = v.Uint64()
			}
		}
	}
	return r, nil
}
