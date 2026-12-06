// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

// pollDelegatesReader reads the current epoch's active delegates directly from
// consensus state without consulting optional gateway indexers.
type pollDelegatesReader interface {
	Delegates(context.Context, protocol.StateReader) (state.CandidateList, error)
}

// EpochCommitteeMember is an immutable per-epoch snapshot of an active block
// producer and its bound post-quantum guard state at the start of the epoch.
type EpochCommitteeMember struct {
	CandidateID          [20]byte
	OperatorAddr         [20]byte
	RewardAddr           [20]byte
	RewardAddressUpdated bool
	HasGuard             bool
	Guard                candguard.Guard
}

// EpochCommitteeRecord stores the frozen active committee snapshot for an
// epoch in consensus state so epoch checkpoints verify against historical keys
// and generations regardless of subsequent guard rotations or optional indexers.
type EpochCommitteeRecord struct {
	Epoch          uint64
	StartHeight    uint64
	EndHeight      uint64
	Members        []EpochCommitteeMember
	SnapshotHeight uint64
}

func (m *EpochCommitteeMember) marshal() ([]byte, error) {
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendBytes(b, m.CandidateID[:])
	b = protowire.AppendTag(b, 2, protowire.BytesType)
	b = protowire.AppendBytes(b, m.OperatorAddr[:])
	b = protowire.AppendTag(b, 3, protowire.BytesType)
	b = protowire.AppendBytes(b, m.RewardAddr[:])
	if m.RewardAddressUpdated {
		b = protowire.AppendTag(b, 4, protowire.VarintType)
		b = protowire.AppendVarint(b, 1)
	}
	if m.HasGuard {
		gRaw, err := m.Guard.Serialize()
		if err != nil {
			return nil, err
		}
		b = protowire.AppendTag(b, 5, protowire.VarintType)
		b = protowire.AppendVarint(b, 1)
		b = protowire.AppendTag(b, 6, protowire.BytesType)
		b = protowire.AppendBytes(b, gRaw)
	}
	return b, nil
}

func (m *EpochCommitteeMember) unmarshal(b []byte) error {
	var out EpochCommitteeMember
	var guardRaw []byte
	var last protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num <= last || num > 6 {
			return fmt.Errorf("epoch committee member: invalid field")
		}
		last = num
		b = b[n:]
		switch num {
		case 1, 2, 3, 6:
			if typ != protowire.BytesType {
				return fmt.Errorf("epoch committee member: bad wire type for field %d", num)
			}
			v, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			switch num {
			case 1:
				if len(v) != 20 {
					return candguard.ErrGuardScope
				}
				copy(out.CandidateID[:], v)
			case 2:
				if len(v) != 20 {
					return candguard.ErrGuardScope
				}
				copy(out.OperatorAddr[:], v)
			case 3:
				if len(v) != 20 {
					return candguard.ErrGuardScope
				}
				copy(out.RewardAddr[:], v)
			case 6:
				guardRaw = bytes.Clone(v)
			}
		case 4, 5:
			if typ != protowire.VarintType {
				return fmt.Errorf("epoch committee member: bad wire type for field %d", num)
			}
			v, vn := protowire.ConsumeVarint(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			if v != 1 {
				return candguard.ErrGuardScope
			}
			if num == 4 {
				out.RewardAddressUpdated = true
			} else {
				out.HasGuard = true
			}
		}
	}
	if out.HasGuard != (len(guardRaw) > 0) {
		return candguard.ErrGuardScope
	}
	if out.HasGuard {
		if err := out.Guard.Deserialize(guardRaw); err != nil {
			return err
		}
	}
	*m = out
	return nil
}

// Serialize encodes EpochCommitteeRecord deterministically.
func (r *EpochCommitteeRecord) Serialize() ([]byte, error) {
	if r.Epoch == 0 || r.StartHeight > r.EndHeight {
		return nil, candguard.ErrGuardScope
	}
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.VarintType)
	b = protowire.AppendVarint(b, r.Epoch)
	if r.StartHeight != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, r.StartHeight)
	}
	if r.EndHeight != 0 {
		b = protowire.AppendTag(b, 3, protowire.VarintType)
		b = protowire.AppendVarint(b, r.EndHeight)
	}
	for i := range r.Members {
		mb, err := r.Members[i].marshal()
		if err != nil {
			return nil, err
		}
		b = protowire.AppendTag(b, 4, protowire.BytesType)
		b = protowire.AppendBytes(b, mb)
	}
	if r.SnapshotHeight != 0 {
		b = protowire.AppendTag(b, 5, protowire.VarintType)
		b = protowire.AppendVarint(b, r.SnapshotHeight)
	}
	return b, nil
}

// Deserialize decodes EpochCommitteeRecord and verifies canonical form.
func (r *EpochCommitteeRecord) Deserialize(b []byte) error {
	orig := b
	var out EpochCommitteeRecord
	var last protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num > 5 || (num < last) || (num == last && num != 4) {
			return fmt.Errorf("epoch committee record: invalid field")
		}
		last = num
		b = b[n:]
		switch num {
		case 1, 2, 3, 5:
			if typ != protowire.VarintType {
				return fmt.Errorf("epoch committee record: bad wire type for field %d", num)
			}
			v, vn := protowire.ConsumeVarint(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			switch num {
			case 1:
				out.Epoch = v
			case 2:
				out.StartHeight = v
			case 3:
				out.EndHeight = v
			case 5:
				out.SnapshotHeight = v
			}
		case 4:
			if typ != protowire.BytesType {
				return fmt.Errorf("epoch committee record: bad wire type for member")
			}
			v, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			var m EpochCommitteeMember
			if err := m.unmarshal(v); err != nil {
				return err
			}
			out.Members = append(out.Members, m)
		}
	}
	enc, err := out.Serialize()
	if err != nil {
		return err
	}
	if !bytes.Equal(orig, enc) {
		return fmt.Errorf("epoch committee record: non-canonical encoding")
	}
	*r = out
	return nil
}

// Encode implements systemcontracts.GenericValueContainer.
func (r *EpochCommitteeRecord) Encode() (systemcontracts.GenericValue, error) {
	b, err := r.Serialize()
	return systemcontracts.GenericValue{PrimaryData: b}, err
}

// Decode implements systemcontracts.GenericValueContainer.
func (r *EpochCommitteeRecord) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

var (
	_ state.Serializer                      = (*EpochCommitteeRecord)(nil)
	_ state.Deserializer                    = (*EpochCommitteeRecord)(nil)
	_ systemcontracts.GenericValueContainer = (*EpochCommitteeRecord)(nil)
)

func epochCommitteeKey(epoch uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{_epochCommittee}, epoch)
}

// ReadEpochCommittee reads the frozen consensus committee snapshot for epoch.
func ReadEpochCommittee(sr protocol.StateReader, epoch uint64) (*EpochCommitteeRecord, error) {
	var out EpochCommitteeRecord
	if _, err := sr.State(&out, candGuardOptions(epochCommitteeKey(epoch))...); err != nil {
		return nil, err
	}
	return &out, nil
}

// PutEpochCommittee writes the immutable consensus committee snapshot for epoch.
func PutEpochCommittee(sm protocol.StateManager, epoch uint64, r *EpochCommitteeRecord) error {
	_, err := sm.PutState(r, candGuardOptions(epochCommitteeKey(epoch))...)
	return err
}

func (r *EpochCommitteeRecord) toCommitteeSnapshot() (*qcon.CommitteeSnapshot, error) {
	snap := &qcon.CommitteeSnapshot{
		Epoch:       r.Epoch,
		StartHeight: r.StartHeight,
		EndHeight:   r.EndHeight,
		Members:     make([]qcon.CommitteeMember, 0, len(r.Members)),
	}
	guardedCount := 0
	for i := range r.Members {
		m := &r.Members[i]
		var guardCopy *candguard.Guard
		if m.HasGuard {
			var err error
			guardCopy, err = cloneGuard(&m.Guard)
			if err != nil {
				return nil, err
			}
			guardedCount++
		}
		snap.Members = append(snap.Members, qcon.CommitteeMember{
			CandidateID:          m.CandidateID,
			OperatorAddr:         m.OperatorAddr,
			RewardAddr:           m.RewardAddr,
			RewardAddressUpdated: m.RewardAddressUpdated,
			Guard:                guardCopy,
		})
	}
	if guardedCount < 17 {
		return nil, errors.Wrapf(candguard.ErrCandidateNotGuarded, "only %d guarded delegates for epoch %d", guardedCount, r.Epoch)
	}
	if err := snap.Validate(); err != nil {
		return nil, errors.Wrap(candguard.ErrGuardScope, err.Error())
	}
	return snap, nil
}

func cloneGuard(g *candguard.Guard) (*candguard.Guard, error) {
	raw, err := g.Serialize()
	if err != nil {
		return nil, err
	}
	out := new(candguard.Guard)
	if err := out.Deserialize(raw); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *Protocol) validateBindCandidateGuard(ctx context.Context, elp action.Envelope) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		return errors.Wrap(action.ErrInvalidAct, "candidate guard is disabled")
	}
	return checkGuardEnvelope(elp)
}

func (p *Protocol) validateGuardedCandidateOp(ctx context.Context, elp action.Envelope, act *action.GuardedCandidateOp) error {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if !featureCtx.EnableQConStageA {
		return errors.Wrap(action.ErrInvalidAct, "candidate guard is disabled")
	}
	if err := checkGuardEnvelope(elp); err != nil {
		return err
	}
	op := act.Guard()
	if op.Op == candguard.OpUpdateProfile {
		if op.Name != "" && !action.IsValidCandidateName(op.Name) {
			return action.ErrInvalidCanName
		}
		if len(op.BLSPubKey) > 0 && featureCtx.EnableQConPure {
			return errors.Wrap(action.ErrInvalidAct, "BLS pubkey is disabled in QConPure")
		}
	}
	return nil
}

func (p *Protocol) validateSubmitEpochCheckpoint(ctx context.Context, elp action.Envelope) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		return errors.Wrap(action.ErrInvalidAct, "epoch checkpoint is disabled")
	}
	return checkGuardEnvelope(elp)
}

func isMidEpochDualTransition(ctx context.Context, startHeight, endHeight uint64) (uint64, bool) {
	g := genesis.MustExtractGenesisContext(ctx)
	if g.QConDualBlockHeight != math.MaxUint64 && g.QConDualBlockHeight > 0 &&
		startHeight < g.QConDualBlockHeight && g.QConDualBlockHeight <= endHeight {
		return g.QConDualBlockHeight, true
	}
	return 0, false
}

// ensureEpochCommitteeFrozenInPreStates snapshots the active epoch's committee
// and guards once poll.CreatePreStates has shifted the epoch's candidate list
// (heights > epochStartHeight), and refreshes once at QConDualBlockHeight so a
// Stage B transition epoch uses the exact QConDualBlockHeight - 1 boundary state.
func (p *Protocol) ensureEpochCommitteeFrozenInPreStates(ctx context.Context, sm protocol.StateManager) error {
	reg, ok := protocol.GetRegistry(ctx)
	if !ok {
		return nil
	}
	rp := rolldpos.FindProtocol(reg)
	if rp == nil {
		return nil
	}
	blkCtx := protocol.MustGetBlockCtx(ctx)
	epochNum := rp.GetEpochNum(blkCtx.BlockHeight)
	if epochNum == 0 {
		return nil
	}
	startHeight := rp.GetEpochHeight(epochNum)
	endHeight := rp.GetEpochLastBlockHeight(epochNum)
	dualHeight, isTransition := isMidEpochDualTransition(ctx, startHeight, endHeight)
	if blkCtx.BlockHeight <= startHeight && (!isTransition || blkCtx.BlockHeight < dualHeight) {
		return nil
	}
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	if err != nil {
		return err
	}
	return p.ensureEpochCommitteeFrozen(ctx, csm, epochNum, startHeight, endHeight, dualHeight, isTransition)
}

func (p *Protocol) ensureEpochCommitteeFrozenForHandle(ctx context.Context, csm CandidateStateManager) error {
	reg, ok := protocol.GetRegistry(ctx)
	if !ok {
		return nil
	}
	rp := rolldpos.FindProtocol(reg)
	if rp == nil {
		return nil
	}
	blkCtx := protocol.MustGetBlockCtx(ctx)
	epochNum := rp.GetEpochNum(blkCtx.BlockHeight)
	if epochNum == 0 {
		return nil
	}
	startHeight := rp.GetEpochHeight(epochNum)
	endHeight := rp.GetEpochLastBlockHeight(epochNum)
	dualHeight, isTransition := isMidEpochDualTransition(ctx, startHeight, endHeight)
	return p.ensureEpochCommitteeFrozen(ctx, csm, epochNum, startHeight, endHeight, dualHeight, isTransition)
}

func (p *Protocol) ensureEpochCommitteeFrozen(ctx context.Context, csm CandidateStateManager, epochNum, startHeight, endHeight, dualHeight uint64, isTransition bool) error {
	blkHeight := protocol.MustGetBlockCtx(ctx).BlockHeight
	existing, err := ReadEpochCommittee(csm.SR(), epochNum)
	switch {
	case err == nil:
		if !isTransition || blkHeight < dualHeight || existing.SnapshotHeight >= dualHeight {
			return nil
		}
	case errors.Cause(err) != state.ErrStateNotExist:
		return err
	}
	reg, ok := protocol.GetRegistry(ctx)
	if !ok {
		return nil
	}
	pollProto, ok := reg.Find("poll")
	if !ok {
		return nil
	}
	dr, ok := pollProto.(pollDelegatesReader)
	if !ok {
		return nil
	}
	cands, err := dr.Delegates(ctx, csm.SR())
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil
	}
	if err != nil {
		return err
	}
	if len(cands) == 0 {
		return nil
	}
	rec := &EpochCommitteeRecord{
		Epoch:          epochNum,
		StartHeight:    startHeight,
		EndHeight:      endHeight,
		Members:        make([]EpochCommitteeMember, 0, len(cands)),
		SnapshotHeight: blkHeight,
	}
	for _, cand := range cands {
		var sc *Candidate
		var idAddr, opAddr address.Address
		if cand.Identity != "" {
			var err error
			idAddr, err = address.FromString(cand.Identity)
			if err != nil {
				return err
			}
			sc = csm.GetByIdentifier(idAddr)
		}
		if cand.Address != "" {
			var err error
			opAddr, err = address.FromString(cand.Address)
			if err != nil {
				return err
			}
			if sc == nil {
				if sc = csm.GetByIdentifier(opAddr); sc == nil {
					sc = csm.GetByOperator(opAddr)
				}
			}
		}
		var member EpochCommitteeMember
		if sc == nil {
			// Chains using non-native poll modes (e.g. lifeLongDelegatesProtocol) may
			// have delegates in poll state with no native staking Candidate record.
			if idAddr != nil {
				member.CandidateID = rawAddress(idAddr)
			} else {
				member.CandidateID = rawAddress(opAddr)
			}
			member.OperatorAddr = rawAddress(opAddr)
			if cand.RewardAddress != "" {
				rewAddr, err := address.FromString(cand.RewardAddress)
				if err != nil {
					return err
				}
				member.RewardAddr = rawAddress(rewAddr)
			} else {
				member.RewardAddr = member.OperatorAddr
			}
			rec.Members = append(rec.Members, member)
			continue
		}
		cid := candidateID(sc)
		member = EpochCommitteeMember{
			CandidateID:          cid,
			OperatorAddr:         rawAddress(sc.Operator),
			RewardAddr:           rawAddress(sc.Reward),
			RewardAddressUpdated: sc.RewardAddressUpdated,
		}
		g, err := ReadCandidateGuard(csm.SR(), cid)
		if err == nil {
			cloned, err := cloneGuard(&g.Guard)
			if err != nil {
				return err
			}
			member.HasGuard = true
			member.Guard = *cloned
		} else if errors.Cause(err) != state.ErrStateNotExist {
			return err
		}
		rec.Members = append(rec.Members, member)
	}
	return PutEpochCommittee(csm.SM(), epochNum, rec)
}

func (p *Protocol) handleSubmitEpochCheckpoint(ctx context.Context, act *action.SubmitEpochCheckpoint, csm CandidateStateManager) ([]*action.Log, error) {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		return nil, errors.Wrap(action.ErrInvalidAct, "epoch checkpoint is disabled")
	}
	cp := act.Checkpoint()
	raw, err := cp.MarshalBinary()
	if err != nil || cp.EpochNum == 0 || cp.TerminalHeight == 0 {
		return nil, &handleError{
			err:           errors.Wrap(candguard.ErrGuardScope, "invalid epoch finality checkpoint"),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardScope,
		}
	}
	existing, err := ReadEpochCheckpoint(csm.SR(), cp.EpochNum)
	switch {
	case err == nil:
		if bytes.Equal(existing.Checkpoint, raw) {
			return nil, nil
		}
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "conflicting checkpoint for epoch %d", cp.EpochNum),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	case errors.Cause(err) != state.ErrStateNotExist:
		return nil, err
	}
	rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx))
	if rp == nil {
		return nil, errors.New("missing epoch protocol")
	}
	endHeight := rp.GetEpochLastBlockHeight(cp.EpochNum)
	if cp.TerminalHeight != endHeight {
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "terminal height %d != epoch %d end height %d", cp.TerminalHeight, cp.EpochNum, endHeight),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	}
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if cp.TerminalHeight >= blkCtx.BlockHeight {
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "epoch %d terminal height %d is not finalized at height %d", cp.EpochNum, cp.TerminalHeight, blkCtx.BlockHeight),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	}
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	if bcCtx.GetBlockHash == nil {
		return nil, errors.New("block hash lookup is unavailable")
	}
	termHash, err := bcCtx.GetBlockHash(cp.TerminalHeight)
	if err != nil {
		return nil, err
	}
	if [32]byte(termHash) != cp.TerminalBlockHash {
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "terminal block hash mismatch for height %d", cp.TerminalHeight),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	}
	rec, err := ReadEpochCommittee(csm.SR(), cp.EpochNum)
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "missing committee snapshot for epoch %d", cp.EpochNum),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	}
	if err != nil {
		return nil, err
	}
	committee, err := rec.toCommitteeSnapshot()
	if err != nil {
		return nil, err
	}
	if err := qcon.VerifyEpochFinalityCheckpoint(qconDomain(ctx), committee, cp); err != nil {
		return nil, &handleError{
			err:           errors.Wrap(candguard.ErrGuardSignature, err.Error()),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardSignature,
		}
	}
	if err := PutEpochCheckpoint(csm.SM(), cp.EpochNum, &StoredEpochCheckpoint{StoredEpochCheckpoint: candguard.StoredEpochCheckpoint{Checkpoint: raw}}); err != nil {
		return nil, err
	}
	return p.epochCheckpointEvent(ctx, cp), nil
}

// EpochCheckpointSubmitted(uint64,uint64,bytes32,bytes32,bytes32,uint32)
func (p *Protocol) epochCheckpointEvent(ctx context.Context, cp *qcon.EpochFinalityCheckpoint) []*action.Log {
	sig := crypto.Keccak256([]byte("EpochCheckpointSubmitted(uint64,uint64,bytes32,bytes32,bytes32,uint32)"))
	var epochTopic hash.Hash256
	binary.BigEndian.PutUint64(epochTopic[24:], cp.EpochNum)

	var data []byte
	termWord := make([]byte, 32)
	binary.BigEndian.PutUint64(termWord[24:], cp.TerminalHeight)
	data = append(data, termWord...)
	data = append(data, cp.EpochStateCommitment[:]...)
	data = append(data, cp.NextEpochCommitteeRoot[:]...)
	signerWord := make([]byte, 32)
	binary.BigEndian.PutUint32(signerWord[28:], uint32(len(cp.Signers)))
	data = append(data, signerWord...)

	r := newReceiptLog(p.addr.String())
	r.AddEvent(action.Topics{hash.BytesToHash256(sig), epochTopic, hash.BytesToHash256(cp.TerminalBlockHash[:])}, data)
	return r.Build(ctx, nil)
}
