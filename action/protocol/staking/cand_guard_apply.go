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

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
)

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
		g.ProtectedSelfStakeBuckets = []uint64{c.SelfStakeBucketIdx}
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
func (p *Protocol) ApplyGuardedCandidateOp(ctx context.Context, csm CandidateStateManager, m *candguard.GuardedCandidateOp) (logs []*action.Log, result error) {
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
	if err := m.Validate(); err != nil {
		return nil, err
	}
	id, err := address.FromBytes(m.CandidateID[:])
	if err != nil {
		return nil, err
	}
	c := csm.GetByIdentifier(id)
	if c == nil {
		return nil, errCandNotExist
	}
	cur, err := ReadCandidateGuard(csm.SR(), m.CandidateID)
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil, candguard.ErrCandidateNotGuarded
	}
	if err != nil {
		return nil, err
	}
	height := protocol.MustGetBlockCtx(ctx).BlockHeight
	if err = candguard.CheckOp(&cur.Guard, m, height, rawAddress(protocol.MustGetActionCtx(ctx).Caller), anchorBlockHash(ctx)); err != nil {
		return nil, err
	}
	// A serialization roundtrip creates a deep copy, including locked routing.
	encoded, err := cur.Serialize()
	if err != nil {
		return nil, err
	}
	next := new(CandidateGuardRecord)
	if err = next.Deserialize(encoded); err != nil {
		return nil, err
	}
	oldOwner := c.Owner
	if err = p.prepareCandidateGuardEffect(ctx, csm, c, next, m); err != nil {
		return nil, err
	}
	if err = uniqueCandidateKeys(csm.SR(), m.CandidateID, next.RootPubKey, next.ConsensusSubRootPK); err != nil {
		return nil, err
	}
	trial := concrete.candCenter.Clone()
	if err = trial.Upsert(c); err != nil {
		return nil, err
	}
	grant, err := candguard.VerifyOp(qconDomain(ctx), rawAddress(oldOwner), &cur.Guard, m)
	if err != nil {
		return nil, err
	}
	if m.Op == candguard.OpPublishSubtreeCert {
		if err = p.publishCandidateCertificate(ctx, csm, m, cur); err != nil {
			return nil, err
		}
	}
	if err = concrete.upsertCandidateAuthorized(c, grant, candProtocolAuth{}); err != nil {
		return nil, err
	}
	next.Nonce++
	if err = PutCandidateGuard(csm.SM(), m.CandidateID, next); err != nil {
		return nil, err
	}
	return p.candidateGuardEvent(ctx, m.CandidateID, m.Op, cur.Generation, cur.Nonce, next, oldOwner, c.Owner), nil
}

func (p *Protocol) prepareCandidateGuardEffect(ctx context.Context, csm CandidateStateManager, c *Candidate, g *CandidateGuardRecord, m *candguard.GuardedCandidateOp) error {
	height := protocol.MustGetBlockCtx(ctx).BlockHeight
	switch m.Op {
	case candguard.OpUpdateProfile:
		if m.Name != "" {
			if !action.IsValidCandidateName(m.Name) {
				return candguard.ErrGuardScope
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
				return candguard.ErrGuardScope
			}
			if err := VerifyBLSPop(m.BLSPubKey, m.BLSPop, c.GetIdentifier()); err != nil {
				return err
			}
			if csm.HasBLSPubKeyOtherThan(m.BLSPubKey, c.GetIdentifier()) {
				return candguard.ErrGuardScope
			}
			c.BLSPubKey = bytes.Clone(m.BLSPubKey)
		}
	case candguard.OpTransferOwnership:
		owner, _ := address.FromBytes(m.NewOwner)
		if err := checkGuardedNewOwner(csm.SR(), c.Owner, owner, true); err != nil {
			return err
		}
		if csm.GetByOwner(owner) != nil {
			return candguard.ErrGuardScope
		}
		if other := csm.GetByIdentifier(owner); other != nil && !address.Equal(other.GetIdentifier(), c.GetIdentifier()) {
			return candguard.ErrGuardScope
		}
		c.Owner = owner
		if c.isSelfStakeBucketSettled() {
			b, err := csm.NativeBucket(c.SelfStakeBucketIdx)
			if errors.Cause(err) == state.ErrStateNotExist {
				c.SelfStakeBucketIdx = candidateNoSelfStakeBucketIndex
				c.SelfStake = new(big.Int)
			} else if err != nil {
				return err
			} else {
				status, err := NewEndorsementStateReader(csm.SR()).Status(protocol.MustGetFeatureCtx(ctx), b.Index, height)
				if err != nil {
					return err
				}
				if status == EndorseExpired {
					if b.isUnstaked() {
						c.SelfStakeBucketIdx = candidateNoSelfStakeBucketIndex
						c.SelfStake = new(big.Int)
					} else if err = p.clearCandidateSelfStake(b, c); err != nil {
						return err
					}
				}
			}
		}
	case candguard.OpActivateSelfStake:
		b, err := csm.NativeBucket(m.SelfStakeBucketIndex)
		if err != nil {
			return err
		}
		bg, err := getBucketGuard(csm.SR(), b.Index)
		if err != nil {
			return err
		}
		if bg.IsGuarded() {
			return candguard.ErrGuardScope
		}
		entry, err := protectedCandidateBucket(csm.SR(), b.Index)
		if err != nil {
			return err
		}
		if entry != nil && entry.CandidateID != m.CandidateID {
			return candguard.ErrGuardScope
		}
		if err = p.validateBucketSelfStake(ctx, csm, NewEndorsementStateManager(csm.SM()), b, c); err != nil {
			return err
		}
		if c.SelfStake.Sign() > 0 {
			old, err := csm.NativeBucket(c.SelfStakeBucketIdx)
			if err != nil {
				return err
			}
			if err = p.clearCandidateSelfStake(old, c); err != nil {
				return err
			}
		}
		if err = c.SubVote(p.calculateVoteWeight(b, false)); err != nil {
			return err
		}
		if err = c.AddVote(p.calculateVoteWeight(b, true)); err != nil {
			return err
		}
		c.SelfStakeBucketIdx = b.Index
		c.SelfStake = new(big.Int).Set(b.StakedAmount)
		found := false
		for _, i := range g.ProtectedSelfStakeBuckets {
			if i == b.Index {
				found = true
			}
		}
		if !found {
			g.ProtectedSelfStakeBuckets = append(g.ProtectedSelfStakeBuckets, b.Index)
			sort.Slice(g.ProtectedSelfStakeBuckets, func(i, j int) bool { return g.ProtectedSelfStakeBuckets[i] < g.ProtectedSelfStakeBuckets[j] })
		}
	case candguard.OpDeactivate:
		if !c.isSelfStakeBucketSettled() {
			return ErrInvalidSelfStkIndex
		}
		if m.DeactivateOp == 0 {
			if c.DeactivatedAt != 0 {
				return ErrExitAlreadyRequested
			}
			c.DeactivatedAt = candidateExitRequested
		} else {
			switch {
			case c.DeactivatedAt == 0:
				return ErrExitNotRequested
			case c.DeactivatedAt == candidateExitRequested:
				return ErrExitNotScheduled
			case c.DeactivatedAt > height:
				return ErrExitNotReady
			}
			b, err := csm.NativeBucket(c.SelfStakeBucketIdx)
			if err != nil {
				return err
			}
			if err = p.clearCandidateSelfStake(b, c); err != nil {
				return err
			}
			c.DeactivatedAt = 0
		}
	case candguard.OpSetVoterRewardOptIn:
		if c.VoterRewardOnchainOptIn {
			return candguard.ErrGuardScope
		}
		c.VoterRewardOnchainOptIn = true
	case candguard.OpSetConsensusSubRoot:
		if m.MinSubtreeSeqFloor < g.MinSubtreeSeqFloor {
			return candguard.ErrGuardMismatch
		}
		g.SubRootAlgID = m.SubRootAlgID
		g.ConsensusSubRootPK = bytes.Clone(m.ConsensusSubRootPK)
		g.MinSubtreeSeqFloor = m.MinSubtreeSeqFloor
		g.Generation++
		g.BoundHeight = height
	case candguard.OpPublishSubtreeCert:
	case candguard.OpRotateRoot:
	case candguard.OpSetRewardRouting:
		if m.RewardRouting.AutoDeposit {
			b, err := csm.NativeBucket(m.RewardRouting.AutoDepositBucketIndex)
			if err != nil {
				return err
			}
			if !bytes.Equal(b.Owner.Bytes(), m.RewardRouting.RewardAddress) || !b.AutoStake || b.isUnstaked() {
				return candguard.ErrGuardScope
			}
		}
		r := *m.RewardRouting
		r.RewardAddress = bytes.Clone(r.RewardAddress)
		g.Routing = &r
		g.RewardRoutingLocked = true
		c.Reward, _ = address.FromBytes(r.RewardAddress)
		c.RewardAddressUpdated = true
	default:
		return candguard.ErrGuardScope
	}
	if m.NewRootGuard != nil {
		g.RootAlgID = m.NewRootGuard.RootAlgID
		g.RootPubKey = bytes.Clone(m.NewRootGuard.RootPubKey)
		g.Generation++
		g.SubRootAlgID = 0
		g.ConsensusSubRootPK = nil
		g.BoundHeight = height
	}
	return nil
}

func (p *Protocol) publishCandidateCertificate(ctx context.Context, csm CandidateStateManager, m *candguard.GuardedCandidateOp, g *CandidateGuardRecord) error {
	rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx))
	if rp == nil {
		return errors.New("missing epoch protocol")
	}
	cert, err := candguard.VerifyCertificate(qconDomain(ctx), &g.Guard, m.CandidateID, rp.GetEpochNum(protocol.MustGetBlockCtx(ctx).BlockHeight), m.SubtreeCert)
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
	cursor, err := ReadConsensusCursor(csm.SR(), m.CandidateID)
	if err == nil {
		if cert.Sequence <= cursor.HighestSubtreeSeq {
			return candguard.ErrGuardMismatch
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
	if err == nil {
		for i := 0; i < it.Size(); i++ {
			var r StoredSubtreeCert
			if _, err = it.Next(&r); err != nil {
				return err
			}
			other, err := candguard.ParseCertificate(r.Certificate)
			if err != nil {
				return err
			}
			if other.Sequence == cert.Sequence && other.ID != cert.ID {
				return candguard.ErrGuardMismatch
			}
		}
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
