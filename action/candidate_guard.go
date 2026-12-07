// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"math"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
)

const (
	// CandidateGuardBaseGas is the fixed base gas for IIP-66 actions.
	CandidateGuardBaseGas uint64 = 10_000
	// CandidateGuardByteGas matches staking payload pricing (100 gas/byte) for
	// candidate guard bind and operation actions.
	CandidateGuardByteGas uint64 = 100
	// EpochCheckpointByteGas prices epoch finality checkpoints at EIP-2028
	// non-zero calldata cost so a 24-signer checkpoint fits comfortably within
	// the block gas limit while remaining proportional to payload size.
	EpochCheckpointByteGas uint64 = 16
	// CandidateGuardVerifyGas prices each SLH-DSA-SHA2-192s verification,
	// matching bucketguard.ParamsV1().GasPerVerify.
	CandidateGuardVerifyGas uint64 = 150_000

	maxBindCandidateGuardSize = 34_000
	maxGuardedCandidateOpSize = 36_000
	maxEpochCheckpointBytes   = 400_000
)

func isValidSLHDSAKey(alg pqcrypto.AlgID, pk []byte) bool {
	if alg != pqcrypto.AlgSLHDSA192s || len(pk) != pqcrypto.AlgSLHDSA192s.PublicKeySize() {
		return false
	}
	return !bytes.Equal(pk, make([]byte, len(pk)))
}

func appendCandVarint(b []byte, num protowire.Number, v uint64) []byte {
	if v == 0 {
		return b
	}
	b = protowire.AppendTag(b, num, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}

func appendCandBool(b []byte, num protowire.Number, v bool) []byte {
	if !v {
		return b
	}
	return appendCandVarint(b, num, 1)
}

func appendCandBytes(b []byte, num protowire.Number, v []byte) []byte {
	if len(v) == 0 {
		return b
	}
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}

func safeGuardGas(base, perByte, size, verifies, perVerify uint64) (uint64, error) {
	if size > (math.MaxUint64-base)/perByte {
		return 0, ErrGasUintOverflow
	}
	byteCost := size * perByte
	if verifies > (math.MaxUint64-base-byteCost)/perVerify {
		return 0, ErrGasUintOverflow
	}
	return base + byteCost + verifies*perVerify, nil
}

// BindCandidateGuard binds post-quantum Root and optional ConsensusSubRoot
// keys to a registered candidate (IIP-66).
type BindCandidateGuard struct {
	stake_common
	act candguard.BindCandidateGuard
}

// NewBindCandidateGuard wraps a deep copy of m.
func NewBindCandidateGuard(m *candguard.BindCandidateGuard) *BindCandidateGuard {
	if m == nil {
		return &BindCandidateGuard{}
	}
	cp := *m
	cp.RootPubKey = bytes.Clone(m.RootPubKey)
	cp.AcceptSig = bytes.Clone(m.AcceptSig)
	cp.ConsensusSubRootPK = bytes.Clone(m.ConsensusSubRootPK)
	cp.SubRootAcceptSig = bytes.Clone(m.SubRootAcceptSig)
	return &BindCandidateGuard{act: cp}
}

// Guard returns the candguard representation of the action.
func (a *BindCandidateGuard) Guard() *candguard.BindCandidateGuard { return &a.act }

// CandidateID returns the target 20-byte candidate identifier.
func (a *BindCandidateGuard) CandidateID() [20]byte { return a.act.CandidateID }

func (a *BindCandidateGuard) canonicalSize() int {
	m := &a.act
	var b []byte
	b = appendCandBytes(b, 1, m.CandidateID[:])
	b = appendCandVarint(b, 2, uint64(m.RootAlgID))
	b = appendCandBytes(b, 3, m.RootPubKey)
	b = appendCandBytes(b, 4, m.AcceptSig)
	b = appendCandVarint(b, 5, uint64(m.SubRootAlgID))
	b = appendCandBytes(b, 6, m.ConsensusSubRootPK)
	b = appendCandBytes(b, 7, m.SubRootAcceptSig)
	b = appendCandBool(b, 8, m.RewardRoutingLocked)
	return len(b)
}

// Size returns the canonical byte size of the payload.
func (a *BindCandidateGuard) Size() uint32 {
	sz := a.canonicalSize()
	if sz > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(sz)
}

// IntrinsicGas returns the deterministic gas for BindCandidateGuard.
func (a *BindCandidateGuard) IntrinsicGas() (uint64, error) {
	verifies := uint64(1)
	if len(a.act.ConsensusSubRootPK) > 0 || a.act.SubRootAlgID != 0 || len(a.act.SubRootAcceptSig) > 0 {
		verifies = 2
	}
	return safeGuardGas(CandidateGuardBaseGas, CandidateGuardByteGas, uint64(a.canonicalSize()), verifies, CandidateGuardVerifyGas)
}

// SanityCheck runs stateless format and bound checks.
func (a *BindCandidateGuard) SanityCheck() error {
	m := &a.act
	if m.CandidateID == ([20]byte{}) {
		return errors.Wrap(ErrInvalidAct, "missing candidate ID")
	}
	if !isValidSLHDSAKey(m.RootAlgID, m.RootPubKey) {
		return errors.Wrap(ErrInvalidAct, "invalid root guard key")
	}
	if len(m.AcceptSig) != pqcrypto.AlgSLHDSA192s.SignatureSize() {
		return errors.Wrap(ErrInvalidAct, "invalid root accept signature length")
	}
	if len(m.ConsensusSubRootPK) == 0 {
		if m.SubRootAlgID != 0 || len(m.SubRootAcceptSig) != 0 {
			return errors.Wrap(ErrInvalidAct, "unexpected subroot alg or signature without subroot key")
		}
	} else {
		if !isValidSLHDSAKey(m.SubRootAlgID, m.ConsensusSubRootPK) {
			return errors.Wrap(ErrInvalidAct, "invalid consensus subroot key")
		}
		if bytes.Equal(m.RootPubKey, m.ConsensusSubRootPK) {
			return errors.Wrap(ErrInvalidAct, "root and subroot public keys must differ")
		}
		if len(m.SubRootAcceptSig) != pqcrypto.AlgSLHDSA192s.SignatureSize() {
			return errors.Wrap(ErrInvalidAct, "invalid subroot accept signature length")
		}
	}
	if sz := a.canonicalSize(); sz > maxBindCandidateGuardSize {
		return errors.Wrapf(ErrInvalidAct, "canonical size %d exceeds %d", sz, maxBindCandidateGuardSize)
	}
	return nil
}

// FillAction sets the oneof field on ActionCore.
func (a *BindCandidateGuard) FillAction(core *iotextypes.ActionCore) {
	core.Action = &iotextypes.ActionCore_BindCandidateGuard{BindCandidateGuard: a.Proto()}
}

// Proto converts BindCandidateGuard to protobuf.
func (a *BindCandidateGuard) Proto() *iotextypes.BindCandidateGuard {
	return &iotextypes.BindCandidateGuard{
		CandidateID:         bytes.Clone(a.act.CandidateID[:]),
		RootAlgID:           uint32(a.act.RootAlgID),
		RootPubKey:          bytes.Clone(a.act.RootPubKey),
		AcceptSig:           bytes.Clone(a.act.AcceptSig),
		SubRootAlgID:        uint32(a.act.SubRootAlgID),
		ConsensusSubRootPK:  bytes.Clone(a.act.ConsensusSubRootPK),
		SubRootAcceptSig:    bytes.Clone(a.act.SubRootAcceptSig),
		RewardRoutingLocked: a.act.RewardRoutingLocked,
	}
}

// LoadProto populates BindCandidateGuard from protobuf.
func (a *BindCandidateGuard) LoadProto(pb *iotextypes.BindCandidateGuard) error {
	if pb == nil {
		return ErrNilProto
	}
	var id [20]byte
	if raw := pb.GetCandidateID(); len(raw) > 0 {
		if len(raw) != len(id) {
			return errors.Wrapf(ErrInvalidAct, "candidateID must be %d bytes, got %d", len(id), len(raw))
		}
		copy(id[:], raw)
	}
	a.act = candguard.BindCandidateGuard{
		CandidateID:         id,
		RootAlgID:           pqcrypto.AlgID(pb.GetRootAlgID()),
		RootPubKey:          bytes.Clone(pb.GetRootPubKey()),
		AcceptSig:           bytes.Clone(pb.GetAcceptSig()),
		SubRootAlgID:        pqcrypto.AlgID(pb.GetSubRootAlgID()),
		ConsensusSubRootPK:  bytes.Clone(pb.GetConsensusSubRootPK()),
		SubRootAcceptSig:    bytes.Clone(pb.GetSubRootAcceptSig()),
		RewardRoutingLocked: pb.GetRewardRoutingLocked(),
	}
	return nil
}

// GuardedCandidateOp performs one root-authorized candidate lifecycle operation (IIP-66).
type GuardedCandidateOp struct {
	stake_common
	act candguard.GuardedCandidateOp
}

// NewGuardedCandidateOp wraps a deep copy of m.
func NewGuardedCandidateOp(m *candguard.GuardedCandidateOp) *GuardedCandidateOp {
	if m == nil {
		return &GuardedCandidateOp{}
	}
	cp := *m
	cp.OperatorAddress = bytes.Clone(m.OperatorAddress)
	cp.RewardAddress = bytes.Clone(m.RewardAddress)
	cp.BLSPubKey = bytes.Clone(m.BLSPubKey)
	cp.NewOwner = bytes.Clone(m.NewOwner)
	cp.ConsensusSubRootPK = bytes.Clone(m.ConsensusSubRootPK)
	cp.SubRootAcceptSig = bytes.Clone(m.SubRootAcceptSig)
	cp.SubtreeCert = bytes.Clone(m.SubtreeCert)
	cp.FreezePayload = bytes.Clone(m.FreezePayload)
	cp.Sig = bytes.Clone(m.Sig)
	cp.Sponsor = bytes.Clone(m.Sponsor)
	cp.BLSPop = bytes.Clone(m.BLSPop)
	if m.NewRootGuard != nil {
		cp.NewRootGuard = &candguard.NewRootGuard{
			RootAlgID:  m.NewRootGuard.RootAlgID,
			RootPubKey: bytes.Clone(m.NewRootGuard.RootPubKey),
			AcceptSig:  bytes.Clone(m.NewRootGuard.AcceptSig),
		}
	}
	if m.RewardRouting != nil {
		cp.RewardRouting = &candguard.RewardRouting{
			RewardAddress:          bytes.Clone(m.RewardRouting.RewardAddress),
			BlockCommissionBps:     m.RewardRouting.BlockCommissionBps,
			AutoDeposit:            m.RewardRouting.AutoDeposit,
			AutoDepositBucketIndex: m.RewardRouting.AutoDepositBucketIndex,
			EpochCommissionBps:     m.RewardRouting.EpochCommissionBps,
		}
	}
	return &GuardedCandidateOp{act: cp}
}

// Guard returns the candguard representation of the action.
func (a *GuardedCandidateOp) Guard() *candguard.GuardedCandidateOp { return &a.act }

// CandidateID returns the target 20-byte candidate identifier.
func (a *GuardedCandidateOp) CandidateID() [20]byte { return a.act.CandidateID }

func canonicalNewRootGuardBytes(n *candguard.NewRootGuard) []byte {
	var b []byte
	b = appendCandVarint(b, 1, uint64(n.RootAlgID))
	b = appendCandBytes(b, 2, n.RootPubKey)
	b = appendCandBytes(b, 3, n.AcceptSig)
	return b
}

func canonicalRewardRoutingBytes(r *candguard.RewardRouting) []byte {
	var b []byte
	b = appendCandBytes(b, 1, r.RewardAddress)
	b = appendCandVarint(b, 2, uint64(r.BlockCommissionBps))
	b = appendCandBool(b, 3, r.AutoDeposit)
	b = appendCandVarint(b, 4, r.AutoDepositBucketIndex)
	b = appendCandVarint(b, 5, uint64(r.EpochCommissionBps))
	return b
}

func (a *GuardedCandidateOp) canonicalSize() int {
	m := &a.act
	var b []byte
	b = appendCandBytes(b, 1, m.CandidateID[:])
	b = appendCandVarint(b, 2, m.Generation)
	b = appendCandVarint(b, 3, m.Nonce)
	b = appendCandVarint(b, 4, m.Deadline)
	b = appendCandVarint(b, 5, uint64(m.Op))
	b = appendCandBytes(b, 6, []byte(m.Name))
	b = appendCandBytes(b, 7, m.OperatorAddress)
	b = appendCandBytes(b, 8, m.RewardAddress)
	b = appendCandBytes(b, 9, m.BLSPubKey)
	b = appendCandBytes(b, 10, m.NewOwner)
	if m.NewRootGuard != nil {
		b = protowire.AppendTag(b, 11, protowire.BytesType)
		b = protowire.AppendBytes(b, canonicalNewRootGuardBytes(m.NewRootGuard))
	}
	b = appendCandVarint(b, 12, m.SelfStakeBucketIndex)
	b = appendCandVarint(b, 13, uint64(m.DeactivateOp))
	b = appendCandVarint(b, 14, uint64(m.SubRootAlgID))
	b = appendCandBytes(b, 15, m.ConsensusSubRootPK)
	b = appendCandBytes(b, 16, m.SubRootAcceptSig)
	b = appendCandVarint(b, 17, m.MinSubtreeSeqFloor)
	certOrFreeze := m.SubtreeCert
	if m.Op == candguard.OpEmergencyElectionFreeze {
		certOrFreeze = m.FreezePayload
	}
	b = appendCandBytes(b, 18, certOrFreeze)
	if m.RewardRouting != nil {
		b = protowire.AppendTag(b, 19, protowire.BytesType)
		b = protowire.AppendBytes(b, canonicalRewardRoutingBytes(m.RewardRouting))
	}
	b = appendCandBytes(b, 20, m.Sig)
	b = appendCandBytes(b, 21, m.Sponsor)
	b = appendCandVarint(b, 22, m.AnchorHeight)
	b = appendCandBytes(b, 23, m.AnchorHash[:])
	b = appendCandBytes(b, 24, m.BLSPop)
	return len(b)
}

// Size returns the canonical byte size of the payload.
func (a *GuardedCandidateOp) Size() uint32 {
	sz := a.canonicalSize()
	if sz > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(sz)
}

// IntrinsicGas returns the deterministic gas for GuardedCandidateOp.
func (a *GuardedCandidateOp) IntrinsicGas() (uint64, error) {
	if a.act.Op == candguard.OpEmergencyElectionFreeze {
		var p candguard.EmergencyElectionFreezePayload
		if err := p.UnmarshalBinary(a.act.FreezePayload); err != nil {
			return safeGuardGas(CandidateGuardBaseGas, EpochCheckpointByteGas, uint64(a.canonicalSize()), candguard.MinEmergencyFreezeQuorum, CandidateGuardVerifyGas)
		}
		pqVerifies := uint64(0)
		for _, s := range p.Signers {
			if s.Role != candguard.EmergencyFreezeRoleECDSA {
				pqVerifies++
			}
		}
		if pqVerifies == 0 {
			pqVerifies = 1
		}
		return safeGuardGas(CandidateGuardBaseGas, EpochCheckpointByteGas, uint64(a.canonicalSize()), pqVerifies, CandidateGuardVerifyGas)
	}
	verifies := uint64(1) // CALL signature
	if a.act.NewRootGuard != nil {
		verifies++
	}
	if a.act.Op == candguard.OpSetConsensusSubRoot &&
		(len(a.act.ConsensusSubRootPK) > 0 || a.act.SubRootAlgID != 0 || len(a.act.SubRootAcceptSig) > 0) {
		verifies++
	}
	if a.act.Op == candguard.OpPublishSubtreeCert && len(a.act.SubtreeCert) > 0 {
		verifies++
	}
	return safeGuardGas(CandidateGuardBaseGas, CandidateGuardByteGas, uint64(a.canonicalSize()), verifies, CandidateGuardVerifyGas)
}

// SanityCheck runs stateless checks on GuardedCandidateOp.
func (a *GuardedCandidateOp) SanityCheck() error {
	if err := a.act.Validate(); err != nil {
		return errors.Wrap(ErrInvalidAct, err.Error())
	}
	if a.act.Op == candguard.OpPublishSubtreeCert {
		if _, err := candguard.ParseCertificate(a.act.SubtreeCert); err != nil {
			return errors.Wrap(ErrInvalidAct, err.Error())
		}
	}
	limit := maxGuardedCandidateOpSize
	if a.act.Op == candguard.OpEmergencyElectionFreeze {
		limit = maxEpochCheckpointBytes
	}
	if sz := a.canonicalSize(); sz > limit {
		return errors.Wrapf(ErrInvalidAct, "canonical size %d exceeds %d", sz, limit)
	}
	return nil
}

// FillAction sets the oneof field on ActionCore.
func (a *GuardedCandidateOp) FillAction(core *iotextypes.ActionCore) {
	core.Action = &iotextypes.ActionCore_GuardedCandidateOp{GuardedCandidateOp: a.Proto()}
}

// Proto converts GuardedCandidateOp to protobuf.
func (a *GuardedCandidateOp) Proto() *iotextypes.GuardedCandidateOp {
	m := &a.act
	pb := &iotextypes.GuardedCandidateOp{
		CandidateID:          bytes.Clone(m.CandidateID[:]),
		Generation:           m.Generation,
		Nonce:                m.Nonce,
		Deadline:             m.Deadline,
		Op:                   uint32(m.Op),
		Name:                 m.Name,
		OperatorAddress:      bytes.Clone(m.OperatorAddress),
		RewardAddress:        bytes.Clone(m.RewardAddress),
		BlsPubKey:            bytes.Clone(m.BLSPubKey),
		NewOwner:             bytes.Clone(m.NewOwner),
		SelfStakeBucketIndex: m.SelfStakeBucketIndex,
		DeactivateOp:         m.DeactivateOp,
		SubRootAlgID:         uint32(m.SubRootAlgID),
		ConsensusSubRootPK:   bytes.Clone(m.ConsensusSubRootPK),
		SubRootAcceptSig:     bytes.Clone(m.SubRootAcceptSig),
		MinSubtreeSeqFloor:   m.MinSubtreeSeqFloor,
		SubtreeCert: func() []byte {
			if m.Op == candguard.OpEmergencyElectionFreeze {
				return bytes.Clone(m.FreezePayload)
			}
			return bytes.Clone(m.SubtreeCert)
		}(),
		Sig:          bytes.Clone(m.Sig),
		Sponsor:      bytes.Clone(m.Sponsor),
		AnchorHeight: m.AnchorHeight,
		AnchorHash:   bytes.Clone(m.AnchorHash[:]),
		BlsPop:       bytes.Clone(m.BLSPop),
	}
	if m.NewRootGuard != nil {
		pb.NewRootGuard = &iotextypes.NewRootGuard{
			RootAlgID:  uint32(m.NewRootGuard.RootAlgID),
			RootPubKey: bytes.Clone(m.NewRootGuard.RootPubKey),
			AcceptSig:  bytes.Clone(m.NewRootGuard.AcceptSig),
		}
	}
	if m.RewardRouting != nil {
		pb.RewardRouting = &iotextypes.CandidateRewardRouting{
			RewardAddress:          bytes.Clone(m.RewardRouting.RewardAddress),
			BlockCommissionBps:     m.RewardRouting.BlockCommissionBps,
			AutoDeposit:            m.RewardRouting.AutoDeposit,
			AutoDepositBucketIndex: m.RewardRouting.AutoDepositBucketIndex,
			EpochCommissionBps:     m.RewardRouting.EpochCommissionBps,
		}
	}
	return pb
}

// LoadProto populates GuardedCandidateOp from protobuf.
func (a *GuardedCandidateOp) LoadProto(pb *iotextypes.GuardedCandidateOp) error {
	if pb == nil {
		return ErrNilProto
	}
	var id [20]byte
	if raw := pb.GetCandidateID(); len(raw) > 0 {
		if len(raw) != len(id) {
			return errors.Wrapf(ErrInvalidAct, "candidateID must be %d bytes, got %d", len(id), len(raw))
		}
		copy(id[:], raw)
	}
	var ah [32]byte
	if raw := pb.GetAnchorHash(); len(raw) > 0 {
		if len(raw) != len(ah) {
			return errors.Wrapf(ErrInvalidAct, "anchorHash must be %d bytes, got %d", len(ah), len(raw))
		}
		copy(ah[:], raw)
	}
	a.act = candguard.GuardedCandidateOp{
		CandidateID:          id,
		Generation:           pb.GetGeneration(),
		Nonce:                pb.GetNonce(),
		Deadline:             pb.GetDeadline(),
		Op:                   candguard.Op(pb.GetOp()),
		Name:                 pb.GetName(),
		OperatorAddress:      bytes.Clone(pb.GetOperatorAddress()),
		RewardAddress:        bytes.Clone(pb.GetRewardAddress()),
		BLSPubKey:            bytes.Clone(pb.GetBlsPubKey()),
		NewOwner:             bytes.Clone(pb.GetNewOwner()),
		SelfStakeBucketIndex: pb.GetSelfStakeBucketIndex(),
		DeactivateOp:         pb.GetDeactivateOp(),
		SubRootAlgID:         pqcrypto.AlgID(pb.GetSubRootAlgID()),
		ConsensusSubRootPK:   bytes.Clone(pb.GetConsensusSubRootPK()),
		SubRootAcceptSig:     bytes.Clone(pb.GetSubRootAcceptSig()),
		MinSubtreeSeqFloor:   pb.GetMinSubtreeSeqFloor(),
		SubtreeCert: func() []byte {
			if candguard.Op(pb.GetOp()) == candguard.OpEmergencyElectionFreeze {
				return nil
			}
			return bytes.Clone(pb.GetSubtreeCert())
		}(),
		FreezePayload: func() []byte {
			if candguard.Op(pb.GetOp()) == candguard.OpEmergencyElectionFreeze {
				return bytes.Clone(pb.GetSubtreeCert())
			}
			return nil
		}(),
		Sig:          bytes.Clone(pb.GetSig()),
		Sponsor:      bytes.Clone(pb.GetSponsor()),
		AnchorHeight: pb.GetAnchorHeight(),
		AnchorHash:   ah,
		BLSPop:       bytes.Clone(pb.GetBlsPop()),
	}
	if ng := pb.GetNewRootGuard(); ng != nil {
		a.act.NewRootGuard = &candguard.NewRootGuard{
			RootAlgID:  pqcrypto.AlgID(ng.GetRootAlgID()),
			RootPubKey: bytes.Clone(ng.GetRootPubKey()),
			AcceptSig:  bytes.Clone(ng.GetAcceptSig()),
		}
	}
	if rr := pb.GetRewardRouting(); rr != nil {
		a.act.RewardRouting = &candguard.RewardRouting{
			RewardAddress:          bytes.Clone(rr.GetRewardAddress()),
			BlockCommissionBps:     rr.GetBlockCommissionBps(),
			AutoDeposit:            rr.GetAutoDeposit(),
			AutoDepositBucketIndex: rr.GetAutoDepositBucketIndex(),
			EpochCommissionBps:     rr.GetEpochCommissionBps(),
		}
	}
	return nil
}

// SubmitEpochCheckpoint submits an SLH-DSA epoch finality checkpoint on chain (IIP-66).
type SubmitEpochCheckpoint struct {
	stake_common
	cp        qcon.EpochFinalityCheckpoint
	raw       []byte
	decodeErr error
}

func cloneCheckpoint(cp *qcon.EpochFinalityCheckpoint) qcon.EpochFinalityCheckpoint {
	if cp == nil {
		return qcon.EpochFinalityCheckpoint{}
	}
	out := *cp
	out.Signers = append([]qcon.EpochFinalSigner(nil), cp.Signers...)
	return out
}

// NewSubmitEpochCheckpoint wraps a copy of cp.
func NewSubmitEpochCheckpoint(cp *qcon.EpochFinalityCheckpoint) *SubmitEpochCheckpoint {
	cloned := cloneCheckpoint(cp)
	raw, err := cloned.MarshalBinary()
	return &SubmitEpochCheckpoint{
		cp:        cloned,
		raw:       raw,
		decodeErr: err,
	}
}

// Checkpoint returns a copy of the wrapped EpochFinalityCheckpoint.
func (a *SubmitEpochCheckpoint) Checkpoint() *qcon.EpochFinalityCheckpoint {
	cp := cloneCheckpoint(&a.cp)
	return &cp
}

// EpochNum returns the checkpoint's epoch number.
func (a *SubmitEpochCheckpoint) EpochNum() uint64 { return a.cp.EpochNum }

// Size returns the binary checkpoint size in bytes.
func (a *SubmitEpochCheckpoint) Size() uint32 {
	if len(a.raw) > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(len(a.raw))
}

// IntrinsicGas returns the deterministic gas for SubmitEpochCheckpoint.
func (a *SubmitEpochCheckpoint) IntrinsicGas() (uint64, error) {
	sz := uint64(len(a.raw))
	verifies := uint64(len(a.cp.Signers))
	if raw, err := a.cp.MarshalBinary(); err == nil {
		sz = uint64(len(raw))
	}
	return safeGuardGas(CandidateGuardBaseGas, EpochCheckpointByteGas, sz, verifies, CandidateGuardVerifyGas)
}

// SanityCheck runs stateless checks on the checkpoint binary and bounds.
func (a *SubmitEpochCheckpoint) SanityCheck() error {
	if a.decodeErr != nil {
		return errors.Wrap(ErrInvalidAct, a.decodeErr.Error())
	}
	if a.cp.EpochNum == 0 || a.cp.TerminalHeight == 0 {
		return errors.Wrap(ErrInvalidAct, "epoch checkpoint requires non-zero epoch and terminal height")
	}
	raw, err := a.cp.MarshalBinary()
	if err != nil {
		return errors.Wrap(ErrInvalidAct, err.Error())
	}
	if len(raw) > maxEpochCheckpointBytes {
		return errors.Wrapf(ErrInvalidAct, "checkpoint size %d exceeds %d", len(raw), maxEpochCheckpointBytes)
	}
	return nil
}

// FillAction sets the oneof field on ActionCore.
func (a *SubmitEpochCheckpoint) FillAction(core *iotextypes.ActionCore) {
	core.Action = &iotextypes.ActionCore_SubmitEpochCheckpoint{SubmitEpochCheckpoint: a.Proto()}
}

// Proto converts SubmitEpochCheckpoint to protobuf.
func (a *SubmitEpochCheckpoint) Proto() *iotextypes.SubmitEpochCheckpoint {
	if raw, err := a.cp.MarshalBinary(); err == nil {
		return &iotextypes.SubmitEpochCheckpoint{Checkpoint: raw}
	}
	return &iotextypes.SubmitEpochCheckpoint{Checkpoint: bytes.Clone(a.raw)}
}

// LoadProto populates SubmitEpochCheckpoint from protobuf.
func (a *SubmitEpochCheckpoint) LoadProto(pb *iotextypes.SubmitEpochCheckpoint) error {
	if pb == nil {
		return ErrNilProto
	}
	raw := pb.GetCheckpoint()
	if len(raw) > maxEpochCheckpointBytes {
		a.cp = qcon.EpochFinalityCheckpoint{}
		a.raw = bytes.Clone(raw[:maxEpochCheckpointBytes])
		a.decodeErr = errors.Errorf("checkpoint size %d exceeds %d", len(raw), maxEpochCheckpointBytes)
		return nil
	}
	var cp qcon.EpochFinalityCheckpoint
	if err := cp.UnmarshalBinary(raw); err != nil {
		a.cp = qcon.EpochFinalityCheckpoint{}
		a.raw = bytes.Clone(raw)
		a.decodeErr = err
		return nil
	}
	a.cp = cp
	a.raw = bytes.Clone(raw)
	a.decodeErr = nil
	return nil
}
