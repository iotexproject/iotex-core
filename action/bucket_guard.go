// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
)

// BindBucketGuard and GuardedBucketOp are the two native staking actions of
// IIP-65 ("Asset Shelter: Quantum-Safe Staking Buckets"). Rules, QSBSizeV1
// canonical sizing, gas pricing and Web3 ABI encoding live in bucketguard.

var (
	_ EthCompatibleAction = (*BindBucketGuard)(nil)
	_ EthCompatibleAction = (*GuardedBucketOp)(nil)
)

// BindBucketGuard attaches a post-quantum SLH-DSA guard key (and optionally an
// expiring Scenario 2 co-signer key) to an eligible native staking bucket.
type BindBucketGuard struct {
	stake_common
	act bucketguard.BindBucketGuard
}

// NewBindBucketGuard wraps m.
func NewBindBucketGuard(m *bucketguard.BindBucketGuard) *BindBucketGuard {
	return &BindBucketGuard{act: *m}
}

// Guard returns the bucketguard representation of the action.
func (a *BindBucketGuard) Guard() *bucketguard.BindBucketGuard { return &a.act }

// BucketIndex returns the target bucket index.
func (a *BindBucketGuard) BucketIndex() uint64 { return a.act.BucketIndex }

// IntrinsicGas prices the action over its canonical size QSBSizeV1 (IIP-65 §8).
func (a *BindBucketGuard) IntrinsicGas() (uint64, error) {
	return a.act.IntrinsicGas(bucketguard.ParamsV1()), nil
}

// SanityCheck runs the stateless checks (IIP-65 §5).
func (a *BindBucketGuard) SanityCheck() error {
	if err := a.act.Validate(bucketguard.ParamsV1()); err != nil {
		return errors.Wrap(ErrInvalidAct, err.Error())
	}
	return nil
}

// FillAction fills the protobuf ActionCore oneof (field 59).
func (a *BindBucketGuard) FillAction(core *iotextypes.ActionCore) {
	core.Action = &iotextypes.ActionCore_BindBucketGuard{BindBucketGuard: a.Proto()}
}

// Proto converts the action to protobuf.
func (a *BindBucketGuard) Proto() *iotextypes.BindBucketGuard {
	return &iotextypes.BindBucketGuard{
		BucketIndex:          a.act.BucketIndex,
		AlgID:                a.act.AlgID,
		PublicKey:            bytes.Clone(a.act.PublicKey),
		AcceptSig:            bytes.Clone(a.act.AcceptSig),
		CoSignerAlgID:        a.act.CoSignerAlgID,
		CoSignerPubKey:       bytes.Clone(a.act.CoSignerPubKey),
		CoSignerExpiryHeight: a.act.CoSignerExpiryHeight,
		CoSignerAcceptSig:    bytes.Clone(a.act.CoSignerAcceptSig),
	}
}

// LoadProto populates the action from protobuf.
func (a *BindBucketGuard) LoadProto(pb *iotextypes.BindBucketGuard) error {
	if pb == nil {
		return ErrNilProto
	}
	a.act = bucketguard.BindBucketGuard{
		BucketIndex:          pb.GetBucketIndex(),
		AlgID:                pb.GetAlgID(),
		PublicKey:            bytes.Clone(pb.GetPublicKey()),
		AcceptSig:            bytes.Clone(pb.GetAcceptSig()),
		CoSignerAlgID:        pb.GetCoSignerAlgID(),
		CoSignerPubKey:       bytes.Clone(pb.GetCoSignerPubKey()),
		CoSignerExpiryHeight: pb.GetCoSignerExpiryHeight(),
		CoSignerAcceptSig:    bytes.Clone(pb.GetCoSignerAcceptSig()),
	}
	return nil
}

// EthData returns the ABI-encoded calldata for the Web3 entry.
func (a *BindBucketGuard) EthData() ([]byte, error) { return a.act.EthData() }

// NewBindBucketGuardFromABIBinary decodes a Web3 bindBucketGuard or
// bindBucketGuardWithCoSigner call.
func NewBindBucketGuardFromABIBinary(data []byte) (*BindBucketGuard, error) {
	m, err := bucketguard.BindBucketGuardFromEthData(data)
	if err != nil {
		return nil, err
	}
	return NewBindBucketGuard(m), nil
}

// GuardedBucketOp performs one guard-authorized operation on a sheltered bucket.
type GuardedBucketOp struct {
	stake_common
	act bucketguard.GuardedBucketOp
}

// NewGuardedBucketOp wraps m.
func NewGuardedBucketOp(m *bucketguard.GuardedBucketOp) *GuardedBucketOp {
	return &GuardedBucketOp{act: *m}
}

// Guard returns the bucketguard representation of the action.
func (a *GuardedBucketOp) Guard() *bucketguard.GuardedBucketOp { return &a.act }

// BucketIndex returns the target bucket index.
func (a *GuardedBucketOp) BucketIndex() uint64 { return a.act.BucketIndex }

// IntrinsicGas prices the action over its canonical size QSBSizeV1 (IIP-65 §8).
func (a *GuardedBucketOp) IntrinsicGas() (uint64, error) {
	return a.act.IntrinsicGas(bucketguard.ParamsV1()), nil
}

// SanityCheck runs the context-free stateless checks. Fork-dependent gating of
// IIP-66 coordinated endorsement ops (7–9) is enforced by Protocol.Validate
// against FeatureCtx.EnablePQConsensusGuard.
func (a *GuardedBucketOp) SanityCheck() error {
	if err := a.act.ValidateForFork(bucketguard.ParamsV1(), true); err != nil {
		return errors.Wrap(ErrInvalidAct, err.Error())
	}
	return nil
}

// FillAction fills the protobuf ActionCore oneof (field 60).
func (a *GuardedBucketOp) FillAction(core *iotextypes.ActionCore) {
	core.Action = &iotextypes.ActionCore_GuardedBucketOp{GuardedBucketOp: a.Proto()}
}

// Proto converts the action to protobuf.
func (a *GuardedBucketOp) Proto() *iotextypes.GuardedBucketOp {
	m := &a.act
	pb := &iotextypes.GuardedBucketOp{
		BucketIndex:          m.BucketIndex,
		Generation:           m.Generation,
		Nonce:                m.Nonce,
		Deadline:             m.Deadline,
		Op:                   uint32(m.Op),
		Recipient:            bytes.Clone(m.Recipient),
		NewOwner:             bytes.Clone(m.NewOwner),
		CandidateName:        m.CandidateName,
		ExpectedCandidateID:  bytes.Clone(m.ExpectedCandidateID),
		Duration:             m.Duration,
		AutoStake:            m.AutoStake,
		ClearGuard:           m.ClearGuard,
		Sig:                  bytes.Clone(m.Sig),
		Sponsor:              bytes.Clone(m.Sponsor),
		AnchorHeight:         m.AnchorHeight,
		AnchorHash:           bytes.Clone(m.AnchorHash),
		CoSignerSig:          bytes.Clone(m.CoSignerSig),
		CoSignerAlgID:        m.CoSignerAlgID,
		CoSignerPubKey:       bytes.Clone(m.CoSignerPubKey),
		CoSignerExpiryHeight: m.CoSignerExpiryHeight,
		CoSignerAcceptSig:    bytes.Clone(m.CoSignerAcceptSig),
	}
	if m.NewGuard != nil {
		pb.NewGuard = &iotextypes.NewGuard{
			AlgID:     m.NewGuard.AlgID,
			PublicKey: bytes.Clone(m.NewGuard.PublicKey),
			AcceptSig: bytes.Clone(m.NewGuard.AcceptSig),
		}
	}
	return pb
}

// LoadProto populates the action from protobuf.
func (a *GuardedBucketOp) LoadProto(pb *iotextypes.GuardedBucketOp) error {
	if pb == nil {
		return ErrNilProto
	}
	a.act = bucketguard.GuardedBucketOp{
		BucketIndex:          pb.GetBucketIndex(),
		Generation:           pb.GetGeneration(),
		Nonce:                pb.GetNonce(),
		Deadline:             pb.GetDeadline(),
		Op:                   bucketguard.Op(pb.GetOp()),
		Recipient:            bytes.Clone(pb.GetRecipient()),
		NewOwner:             bytes.Clone(pb.GetNewOwner()),
		CandidateName:        pb.GetCandidateName(),
		ExpectedCandidateID:  bytes.Clone(pb.GetExpectedCandidateID()),
		Duration:             pb.GetDuration(),
		AutoStake:            pb.GetAutoStake(),
		ClearGuard:           pb.GetClearGuard(),
		Sig:                  bytes.Clone(pb.GetSig()),
		Sponsor:              bytes.Clone(pb.GetSponsor()),
		AnchorHeight:         pb.GetAnchorHeight(),
		AnchorHash:           bytes.Clone(pb.GetAnchorHash()),
		CoSignerSig:          bytes.Clone(pb.GetCoSignerSig()),
		CoSignerAlgID:        pb.GetCoSignerAlgID(),
		CoSignerPubKey:       bytes.Clone(pb.GetCoSignerPubKey()),
		CoSignerExpiryHeight: pb.GetCoSignerExpiryHeight(),
		CoSignerAcceptSig:    bytes.Clone(pb.GetCoSignerAcceptSig()),
	}
	if ng := pb.GetNewGuard(); ng != nil {
		a.act.NewGuard = &bucketguard.NewGuard{
			AlgID:     ng.GetAlgID(),
			PublicKey: bytes.Clone(ng.GetPublicKey()),
			AcceptSig: bytes.Clone(ng.GetAcceptSig()),
		}
	}
	return nil
}

// EthData returns the ABI-encoded calldata for the Web3 entry.
func (a *GuardedBucketOp) EthData() ([]byte, error) { return a.act.EthData() }

// NewGuardedBucketOpFromABIBinary decodes a Web3 guarded* call.
func NewGuardedBucketOpFromABIBinary(data []byte) (*GuardedBucketOp, error) {
	m, err := bucketguard.GuardedBucketOpFromEthData(data)
	if err != nil {
		return nil, err
	}
	return NewGuardedBucketOp(m), nil
}
