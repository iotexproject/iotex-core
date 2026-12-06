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
	AcceptContext               = "IoTeX-PQ-Cand-Accept-v1"
	SubRootAcceptContext        = "IoTeX-PQ-Cand-SubRoot-v1"
	CallContext                 = "IoTeX-PQ-Cand-Call-v1"
	MaxDeadlineWindow    uint64 = 100800
	MAX_DEADLINE_WINDOW         = MaxDeadlineWindow
)

type Op uint32

const (
	OpUpdateProfile       Op = 1
	OpTransferOwnership   Op = 2
	OpActivateSelfStake   Op = 3
	OpDeactivate          Op = 4
	OpSetVoterRewardOptIn Op = 5
	OpSetConsensusSubRoot Op = 6
	OpPublishSubtreeCert  Op = 7
	OpRotateRoot          Op = 8
	OpSetRewardRouting    Op = 9
	OpReleaseSelfStake    Op = 10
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
	RewardRouting                                       *RewardRouting
	Sig, Sponsor                                        []byte
	AnchorHeight                                        uint64
	AnchorHash                                          [32]byte
	BLSPop                                              []byte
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
	if m.CandidateID == ([20]byte{}) || m.Op < 1 || m.Op > OpReleaseSelfStake || !utf8.ValidString(m.Name) || m.AnchorHeight == 0 || m.Deadline < m.AnchorHeight || m.Deadline-m.AnchorHeight > MaxDeadlineWindow || len(m.Sig) != 16224 {
		return ErrGuardScope
	}
	for _, a := range [][]byte{m.OperatorAddress, m.RewardAddress, m.NewOwner, m.Sponsor} {
		if len(a) > 0 && (len(a) != 20 || bytes.Equal(a, make([]byte, 20))) {
			return ErrGuardScope
		}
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
