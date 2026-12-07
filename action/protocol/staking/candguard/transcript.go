// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package candguard

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"math"
	"unicode/utf8"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

const (
	AcceptContext                         = "IoTeX-PQ-Cand-Accept-v1"
	SubRootAcceptContext                  = "IoTeX-PQ-Cand-SubRoot-v1"
	CallContext                           = "IoTeX-PQ-Cand-Call-v1"
	EmergencyElectionFreezeContext        = "IoTeX-IIP66-EmergencyElectionFreeze-v1"
	MaxDeadlineWindow              uint64 = 100800
	MAX_DEADLINE_WINDOW                   = MaxDeadlineWindow

	EmergencyFreezeRoleECDSA   byte = 0
	EmergencyFreezeRoleRoot    byte = 1
	EmergencyFreezeRoleSubRoot byte = 2
	MinEmergencyFreezeQuorum        = 17
	MaxEmergencyFreezeSigners       = 24
)

type Op uint32

const (
	OpUpdateProfile           Op = 1
	OpTransferOwnership       Op = 2
	OpActivateSelfStake       Op = 3
	OpDeactivate              Op = 4
	OpSetVoterRewardOptIn     Op = 5
	OpSetConsensusSubRoot     Op = 6
	OpPublishSubtreeCert      Op = 7
	OpRotateRoot              Op = 8
	OpSetRewardRouting        Op = 9
	OpReleaseSelfStake        Op = 10
	OpEmergencyElectionFreeze Op = 11
)

type CandidateField uint32

const (
	FieldOwner CandidateField = 1 << iota
	FieldOperator
	FieldReward
	FieldName
	FieldBLSPubKey
	FieldSelfStakeBucket
	FieldDeactivatedAt
	FieldRewardAddressUpdated
	FieldVoterRewardOnchainOptIn
	FieldAccounting
)

type NewRootGuard struct {
	RootAlgID             pqcrypto.AlgID
	RootPubKey, AcceptSig []byte
}
type BindCandidateGuard struct {
	CandidateID                          [20]byte
	RootAlgID                            pqcrypto.AlgID
	RootPubKey, AcceptSig                []byte
	SubRootAlgID                         pqcrypto.AlgID
	ConsensusSubRootPK, SubRootAcceptSig []byte
	RewardRoutingLocked                  bool
}
type GuardedCandidateOp struct {
	CandidateID                                         [20]byte
	Generation, Nonce, Deadline                         uint64
	Op                                                  Op
	Name                                                string
	OperatorAddress, RewardAddress, BLSPubKey, NewOwner []byte
	NewRootGuard                                        *NewRootGuard
	SelfStakeBucketIndex                                uint64
	DeactivateOp                                        uint32
	SubRootAlgID                                        pqcrypto.AlgID
	ConsensusSubRootPK, SubRootAcceptSig                []byte
	MinSubtreeSeqFloor                                  uint64
	SubtreeCert                                         []byte
	FreezePayload                                       []byte
	RewardRouting                                       *RewardRouting
	Sig, Sponsor                                        []byte
	AnchorHeight                                        uint64
	AnchorHash                                          [32]byte
	BLSPop                                              []byte
}

// EmergencyFreezeSigner carries one committee member's vote to activate an
// emergency election freeze.
type EmergencyFreezeSigner struct {
	CandidateID [20]byte
	Role        byte
	Signature   []byte
}

// EmergencyElectionFreezePayload is the 17/24 committee quorum-signed trigger
// for emergency election freeze.
type EmergencyElectionFreezePayload struct {
	CommitteeEpoch uint64
	SetHash        [32]byte
	TriggerEpoch   uint64
	Nonce          uint64
	Signers        []EmergencyFreezeSigner
}

// EpochCommitteeSetHash returns the domain-separated commitment to an epoch committee set.
func EpochCommitteeSetHash(chainID uint32, epoch uint64, candidateIDs [][20]byte) [32]byte {
	b := append([]byte("IoTeX-IIP66-EmergencyFreezeSet-v1"), binary.BigEndian.AppendUint32(nil, chainID)...)
	b = binary.BigEndian.AppendUint64(b, epoch)
	b = binary.BigEndian.AppendUint32(b, uint32(len(candidateIDs)))
	for _, id := range candidateIDs {
		b = append(b, id[:]...)
	}
	return sha256.Sum256(b)
}

// EncodeEmergencyElectionFreezeTranscript builds the exact transcript signed by
// committee members to authorize EmergencyElectionFreeze.
func EncodeEmergencyElectionFreezeTranscript(chainID uint32, epoch uint64, setHash [32]byte, triggerEpoch, nonce uint64) []byte {
	b := make([]byte, 0, len(EmergencyElectionFreezeContext)+4+8+32+8+8)
	b = append(b, EmergencyElectionFreezeContext...)
	b = binary.BigEndian.AppendUint32(b, chainID)
	b = binary.BigEndian.AppendUint64(b, epoch)
	b = append(b, setHash[:]...)
	b = binary.BigEndian.AppendUint64(b, triggerEpoch)
	b = binary.BigEndian.AppendUint64(b, nonce)
	return b
}

func validEmergencyFreezeSignerSigLen(role byte, sigLen int) bool {
	switch role {
	case EmergencyFreezeRoleECDSA:
		return sigLen == 65
	case EmergencyFreezeRoleRoot, EmergencyFreezeRoleSubRoot:
		return sigLen == 16224
	default:
		return false
	}
}

// MarshalBinary encodes EmergencyElectionFreezePayload canonically.
func (p *EmergencyElectionFreezePayload) MarshalBinary() ([]byte, error) {
	if p == nil || p.CommitteeEpoch == 0 || p.TriggerEpoch == 0 || p.SetHash == ([32]byte{}) {
		return nil, ErrGuardScope
	}
	if len(p.Signers) < MinEmergencyFreezeQuorum || len(p.Signers) > MaxEmergencyFreezeSigners {
		return nil, ErrGuardScope
	}
	b := make([]byte, 0, 8+32+8+8+4+len(p.Signers)*(20+1+4+65))
	b = binary.BigEndian.AppendUint64(b, p.CommitteeEpoch)
	b = append(b, p.SetHash[:]...)
	b = binary.BigEndian.AppendUint64(b, p.TriggerEpoch)
	b = binary.BigEndian.AppendUint64(b, p.Nonce)
	b = binary.BigEndian.AppendUint32(b, uint32(len(p.Signers)))
	for i, s := range p.Signers {
		if s.CandidateID == ([20]byte{}) || !validEmergencyFreezeSignerSigLen(s.Role, len(s.Signature)) {
			return nil, ErrGuardScope
		}
		if i > 0 && bytes.Compare(p.Signers[i-1].CandidateID[:], s.CandidateID[:]) >= 0 {
			return nil, ErrGuardScope
		}
		b = append(b, s.CandidateID[:]...)
		b = append(b, s.Role)
		b = binary.BigEndian.AppendUint32(b, uint32(len(s.Signature)))
		b = append(b, s.Signature...)
	}
	return b, nil
}

// UnmarshalBinary decodes and validates canonical EmergencyElectionFreezePayload bytes.
func (p *EmergencyElectionFreezePayload) UnmarshalBinary(b []byte) error {
	const hdrLen = 8 + 32 + 8 + 8 + 4
	if p == nil || len(b) < hdrLen {
		return ErrGuardScope
	}
	out := EmergencyElectionFreezePayload{
		CommitteeEpoch: binary.BigEndian.Uint64(b[0:8]),
		SetHash:        [32]byte(b[8:40]),
		TriggerEpoch:   binary.BigEndian.Uint64(b[40:48]),
		Nonce:          binary.BigEndian.Uint64(b[48:56]),
	}
	count := binary.BigEndian.Uint32(b[56:60])
	if count < MinEmergencyFreezeQuorum || count > MaxEmergencyFreezeSigners {
		return ErrGuardScope
	}
	off := hdrLen
	out.Signers = make([]EmergencyFreezeSigner, 0, count)
	for i := uint32(0); i < count; i++ {
		if off+25 > len(b) {
			return ErrGuardScope
		}
		var cid [20]byte
		copy(cid[:], b[off:off+20])
		off += 20
		role := b[off]
		off++
		sigLen := binary.BigEndian.Uint32(b[off : off+4])
		off += 4
		if !validEmergencyFreezeSignerSigLen(role, int(sigLen)) || uint64(sigLen) > uint64(len(b)-off) {
			return ErrGuardScope
		}
		sig := bytes.Clone(b[off : off+int(sigLen)])
		off += int(sigLen)
		out.Signers = append(out.Signers, EmergencyFreezeSigner{
			CandidateID: cid,
			Role:        role,
			Signature:   sig,
		})
	}
	if off != len(b) {
		return ErrGuardScope
	}
	enc, err := out.MarshalBinary()
	if err != nil || !bytes.Equal(enc, b) {
		return ErrGuardScope
	}
	*p = out
	return nil
}

func QConDomain(chainID uint32, genesisHash [32]byte) [32]byte {
	b := append([]byte("IoTeX-PQ-Consensus-Domain-v1"), binary.BigEndian.AppendUint32(nil, chainID)...)
	return sha256.Sum256(append(b, genesisHash[:]...))
}
func blob(b, v []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
	return append(b, v...)
}
func EncodeAccept(domain [32]byte, id [20]byte, generation uint64, owner [20]byte, alg pqcrypto.AlgID, pk []byte, callHash [64]byte) []byte {
	b := append([]byte(nil), domain[:]...)
	b = append(b, id[:]...)
	b = binary.BigEndian.AppendUint64(b, generation)
	b = append(b, owner[:]...)
	b = binary.BigEndian.AppendUint32(b, uint32(alg))
	b = blob(b, pk)
	return append(b, callHash[:]...)
}
func EncodeSubRootAccept(domain [32]byte, id [20]byte, generation uint64, alg pqcrypto.AlgID, pk []byte, callHash [64]byte) []byte {
	b := append([]byte(nil), domain[:]...)
	b = append(b, id[:]...)
	b = binary.BigEndian.AppendUint64(b, generation)
	b = binary.BigEndian.AppendUint32(b, uint32(alg))
	b = blob(b, pk)
	return append(b, callHash[:]...)
}
func (m *GuardedCandidateOp) payload() ([]byte, error) {
	var b []byte
	root := func(r *NewRootGuard) {
		b = binary.BigEndian.AppendUint32(b, uint32(r.RootAlgID))
		b = blob(b, r.RootPubKey)
	}
	switch m.Op {
	case OpUpdateProfile:
		for _, v := range [][]byte{[]byte(m.Name), m.OperatorAddress, m.RewardAddress, m.BLSPubKey, m.BLSPop} {
			b = blob(b, v)
		}
	case OpTransferOwnership:
		b = append(b, m.NewOwner...)
		b = append(b, byte(boolean(m.NewRootGuard != nil)))
		if m.NewRootGuard != nil {
			root(m.NewRootGuard)
		}
	case OpActivateSelfStake:
		b = binary.BigEndian.AppendUint64(b, m.SelfStakeBucketIndex)
	case OpDeactivate:
		b = binary.BigEndian.AppendUint32(b, m.DeactivateOp)
	case OpSetVoterRewardOptIn:
	case OpSetConsensusSubRoot:
		b = binary.BigEndian.AppendUint32(b, uint32(m.SubRootAlgID))
		b = blob(b, m.ConsensusSubRootPK)
		b = binary.BigEndian.AppendUint64(b, m.MinSubtreeSeqFloor)
	case OpPublishSubtreeCert:
		b = blob(b, m.SubtreeCert)
	case OpRotateRoot:
		if m.NewRootGuard == nil {
			return nil, ErrGuardScope
		}
		root(m.NewRootGuard)
	case OpSetRewardRouting:
		if m.RewardRouting == nil {
			return nil, ErrGuardScope
		}
		r := m.RewardRouting
		b = append(b, r.RewardAddress...)
		b = binary.BigEndian.AppendUint32(b, r.BlockCommissionBps)
		b = binary.BigEndian.AppendUint32(b, r.EpochCommissionBps)
		b = append(b, byte(boolean(r.AutoDeposit)))
		b = binary.BigEndian.AppendUint64(b, r.AutoDepositBucketIndex)
	case OpReleaseSelfStake:
		b = binary.BigEndian.AppendUint64(b, m.SelfStakeBucketIndex)
		b = binary.BigEndian.AppendUint32(b, m.DeactivateOp)
	case OpEmergencyElectionFreeze:
		b = blob(b, m.FreezePayload)
	default:
		return nil, ErrGuardScope
	}
	return b, nil
}
func EncodeCall(domain [32]byte, owner [20]byte, m *GuardedCandidateOp) ([]byte, error) {
	payload, err := m.payload()
	if err != nil {
		return nil, err
	}
	b := append([]byte(nil), domain[:]...)
	b = append(b, m.CandidateID[:]...)
	b = append(b, owner[:]...)
	for _, v := range []uint64{m.Generation, m.Nonce, m.Deadline, m.AnchorHeight} {
		b = binary.BigEndian.AppendUint64(b, v)
	}
	b = append(b, m.AnchorHash[:]...)
	b = binary.BigEndian.AppendUint32(b, uint32(m.Op))
	b = blob(b, payload)
	return blob(b, m.Sponsor), nil
}
func verify(alg pqcrypto.AlgID, pk []byte, ctx string, msg, sig []byte) error {
	if !validKey(alg, pk) {
		return ErrGuardSignature
	}
	key, err := pqcrypto.ParsePublicKey(alg, pk)
	if err != nil || !key.Verify([]byte(ctx), msg, sig) {
		return ErrGuardSignature
	}
	return nil
}

// VerifyEmergencyFreezeMemberSig verifies one committee member's PQ SLH-DSA
// signature over an emergency election freeze transcript.
func VerifyEmergencyFreezeMemberSig(alg pqcrypto.AlgID, pk, transcript, sig []byte) error {
	return verify(alg, pk, EmergencyElectionFreezeContext, transcript, sig)
}

func VerifyBind(domain [32]byte, owner [20]byte, m *BindCandidateGuard) error {
	if m.CandidateID == ([20]byte{}) {
		return ErrGuardScope
	}
	if err := verify(m.RootAlgID, m.RootPubKey, AcceptContext, EncodeAccept(domain, m.CandidateID, 1, owner, m.RootAlgID, m.RootPubKey, [64]byte{}), m.AcceptSig); err != nil {
		return err
	}
	if len(m.ConsensusSubRootPK) == 0 {
		if m.SubRootAlgID != 0 || len(m.SubRootAcceptSig) != 0 {
			return ErrGuardScope
		}
		return nil
	}
	if bytes.Equal(m.RootPubKey, m.ConsensusSubRootPK) {
		return ErrDuplicateCandidatePQKey
	}
	return verify(m.SubRootAlgID, m.ConsensusSubRootPK, SubRootAcceptContext, EncodeSubRootAccept(domain, m.CandidateID, 1, m.SubRootAlgID, m.ConsensusSubRootPK, [64]byte{}), m.SubRootAcceptSig)
}

// Grant cannot be constructed by action data; only verified signatures issue authority.
type Grant struct {
	candidateID        [20]byte
	generation, nonce  uint64
	op                 Op
	permittedFieldMask CandidateField
	bucketIndices      []uint64
}

func (g *Grant) Op() Op {
	if g == nil {
		return 0
	}
	return g.op
}
func (g *Grant) Covers(id [20]byte, cur *Guard, fields CandidateField, buckets ...uint64) bool {
	if g == nil || cur == nil || id != g.candidateID || cur.Generation != g.generation || cur.Nonce != g.nonce || fields & ^g.permittedFieldMask != 0 {
		return false
	}
	for _, index := range buckets {
		found := false
		for _, allowed := range g.bucketIndices {
			if allowed == index {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
func (m *GuardedCandidateOp) Validate() error {
	if !utf8.ValidString(m.Name) {
		return ErrGuardScope
	}
	for _, a := range [][]byte{m.OperatorAddress, m.RewardAddress, m.NewOwner, m.Sponsor} {
		if len(a) > 0 && (len(a) != 20 || bytes.Equal(a, make([]byte, 20))) {
			return ErrGuardScope
		}
	}
	if m.Op == OpEmergencyElectionFreeze {
		if m.CandidateID != ([20]byte{}) || m.Generation != 0 || m.Nonce != 0 || len(m.Sig) != 0 || len(m.SubtreeCert) != 0 ||
			m.Name != "" || len(m.OperatorAddress)+len(m.RewardAddress)+len(m.BLSPubKey)+len(m.BLSPop)+len(m.NewOwner) > 0 ||
			m.NewRootGuard != nil || m.SelfStakeBucketIndex != 0 || m.DeactivateOp != 0 ||
			m.SubRootAlgID != 0 || len(m.ConsensusSubRootPK)+len(m.SubRootAcceptSig) > 0 ||
			m.MinSubtreeSeqFloor != 0 || m.RewardRouting != nil {
			return ErrGuardScope
		}
		if m.AnchorHeight == 0 {
			if m.Deadline != 0 || m.AnchorHash != ([32]byte{}) {
				return ErrGuardScope
			}
		} else if m.Deadline < m.AnchorHeight || m.Deadline-m.AnchorHeight > MaxDeadlineWindow {
			return ErrGuardScope
		}
		var payload EmergencyElectionFreezePayload
		return payload.UnmarshalBinary(m.FreezePayload)
	}
	if m.CandidateID == ([20]byte{}) || m.Op < 1 || m.Op > OpReleaseSelfStake || m.AnchorHeight == 0 || m.Deadline < m.AnchorHeight || m.Deadline-m.AnchorHeight > MaxDeadlineWindow || len(m.Sig) != 16224 || len(m.FreezePayload) != 0 {
		return ErrGuardScope
	}
	if m.Op != OpUpdateProfile && (m.Name != "" || len(m.OperatorAddress)+len(m.RewardAddress)+len(m.BLSPubKey)+len(m.BLSPop) > 0) {
		return ErrGuardScope
	}
	if m.Op == OpUpdateProfile && (m.Name == "" && len(m.OperatorAddress)+len(m.RewardAddress)+len(m.BLSPubKey) == 0 || len(m.BLSPop) > 0 && len(m.BLSPubKey) == 0) {
		return ErrGuardScope
	}
	if m.Op != OpTransferOwnership && len(m.NewOwner) > 0 || m.Op == OpTransferOwnership && len(m.NewOwner) != 20 {
		return ErrGuardScope
	}
	if m.NewRootGuard != nil {
		if m.Op != OpTransferOwnership && m.Op != OpRotateRoot || !validKey(m.NewRootGuard.RootAlgID, m.NewRootGuard.RootPubKey) || len(m.NewRootGuard.AcceptSig) != 16224 {
			return ErrGuardScope
		}
	} else if m.Op == OpRotateRoot {
		return ErrGuardScope
	}
	if m.Op != OpActivateSelfStake && m.Op != OpReleaseSelfStake && m.SelfStakeBucketIndex != 0 {
		return ErrGuardScope
	}
	switch m.Op {
	case OpDeactivate:
		if m.DeactivateOp > 1 {
			return ErrGuardScope
		}
	case OpReleaseSelfStake:
		if m.DeactivateOp > 3 {
			return ErrGuardScope
		}
	default:
		if m.DeactivateOp != 0 {
			return ErrGuardScope
		}
	}
	if m.Op != OpSetConsensusSubRoot && (m.SubRootAlgID != 0 || len(m.ConsensusSubRootPK)+len(m.SubRootAcceptSig) > 0 || m.MinSubtreeSeqFloor != 0) {
		return ErrGuardScope
	}
	if m.Op == OpSetConsensusSubRoot {
		if len(m.ConsensusSubRootPK) == 0 {
			if m.SubRootAlgID != 0 || len(m.SubRootAcceptSig) != 0 {
				return ErrGuardScope
			}
		} else if !validKey(m.SubRootAlgID, m.ConsensusSubRootPK) || len(m.SubRootAcceptSig) != 16224 {
			return ErrGuardScope
		}
	}
	if (m.Op == OpPublishSubtreeCert) != (len(m.SubtreeCert) > 0) {
		return ErrGuardScope
	}
	if (m.Op == OpSetRewardRouting) != (m.RewardRouting != nil) {
		return ErrGuardScope
	}
	if m.RewardRouting != nil {
		return m.RewardRouting.check()
	}
	return nil
}
func CheckOp(cur *Guard, m *GuardedCandidateOp, height uint64, sender [20]byte, blockHash func(uint64) ([32]byte, error)) error {
	if m != nil && m.Op == OpEmergencyElectionFreeze {
		return ErrGuardScope
	}
	if !cur.IsGuarded() {
		return ErrCandidateNotGuarded
	}
	if m.Generation != cur.Generation || m.Nonce != cur.Nonce || cur.Nonce == math.MaxUint64 || ((m.NewRootGuard != nil || m.Op == OpSetConsensusSubRoot) && cur.Generation == math.MaxUint64) {
		return ErrGuardMismatch
	}
	if len(m.Sponsor) > 0 && !bytes.Equal(m.Sponsor, sender[:]) {
		return ErrGuardScope
	}
	if m.AnchorHeight == 0 || m.AnchorHeight > height || height > m.Deadline || m.Deadline-m.AnchorHeight > MaxDeadlineWindow {
		return ErrGuardMismatch
	}
	if blockHash == nil {
		return errorsMissingAnchor
	}
	h, err := blockHash(m.AnchorHeight)
	if err != nil {
		return err
	}
	if h != m.AnchorHash {
		return ErrGuardMismatch
	}
	return nil
}

var errorsMissingAnchor = errors.New("candidate guard: missing anchor lookup")

// VerifyOp authenticates the root and all incoming authorities before issuing a grant.
func VerifyOp(domain [32]byte, owner [20]byte, cur *Guard, m *GuardedCandidateOp) (*Grant, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if m.Op == OpEmergencyElectionFreeze {
		return nil, ErrGuardScope
	}
	if !cur.IsGuarded() {
		return nil, ErrCandidateNotGuarded
	}
	if cur.Generation != m.Generation || cur.Nonce != m.Nonce {
		return nil, ErrGuardMismatch
	}
	call, err := EncodeCall(domain, owner, m)
	if err != nil {
		return nil, err
	}
	if err = verify(cur.RootAlgID, cur.RootPubKey, CallContext, call, m.Sig); err != nil {
		return nil, err
	}
	digest := sha512.Sum512(call)
	if ng := m.NewRootGuard; ng != nil {
		resultingOwner := owner
		if m.Op == OpTransferOwnership {
			copy(resultingOwner[:], m.NewOwner)
		}
		if cur.Generation == math.MaxUint64 {
			return nil, ErrGuardMismatch
		}
		if err = verify(ng.RootAlgID, ng.RootPubKey, AcceptContext, EncodeAccept(domain, m.CandidateID, cur.Generation+1, resultingOwner, ng.RootAlgID, ng.RootPubKey, digest), ng.AcceptSig); err != nil {
			return nil, err
		}
	}
	if m.Op == OpSetConsensusSubRoot && len(m.ConsensusSubRootPK) > 0 {
		if cur.Generation == math.MaxUint64 {
			return nil, ErrGuardMismatch
		}
		if err = verify(m.SubRootAlgID, m.ConsensusSubRootPK, SubRootAcceptContext, EncodeSubRootAccept(domain, m.CandidateID, cur.Generation+1, m.SubRootAlgID, m.ConsensusSubRootPK, digest), m.SubRootAcceptSig); err != nil {
			return nil, err
		}
	}
	g := &Grant{candidateID: m.CandidateID, generation: cur.Generation, nonce: cur.Nonce, op: m.Op}
	switch m.Op {
	case OpUpdateProfile:
		if m.Name != "" {
			g.permittedFieldMask |= FieldName
		}
		if len(m.OperatorAddress) > 0 {
			g.permittedFieldMask |= FieldOperator
		}
		if len(m.RewardAddress) > 0 {
			g.permittedFieldMask |= FieldReward | FieldRewardAddressUpdated
		}
		if len(m.BLSPubKey) > 0 {
			g.permittedFieldMask |= FieldBLSPubKey
		}
	case OpTransferOwnership:
		g.permittedFieldMask = FieldOwner | FieldSelfStakeBucket | FieldAccounting
	case OpActivateSelfStake:
		g.permittedFieldMask = FieldSelfStakeBucket | FieldAccounting
		g.bucketIndices = []uint64{m.SelfStakeBucketIndex}
	case OpDeactivate:
		g.permittedFieldMask = FieldDeactivatedAt | FieldSelfStakeBucket | FieldAccounting
	case OpSetVoterRewardOptIn:
		g.permittedFieldMask = FieldVoterRewardOnchainOptIn
	case OpSetRewardRouting:
		g.permittedFieldMask = FieldReward | FieldRewardAddressUpdated
	case OpReleaseSelfStake:
		g.bucketIndices = []uint64{m.SelfStakeBucketIndex}
	}
	return g, nil
}
