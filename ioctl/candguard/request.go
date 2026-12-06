// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package candguard

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

const (
	RequestType    = "iotex-candguard-request"
	RequestVersion = 1

	KindBind = "bind"
	KindOp   = "op"
)

// ChainState captures the on-chain candidate and network state needed to build
// a candidate guard bind or op request.
type ChainState struct {
	ChainID     uint32
	GenesisHash [32]byte
	Height      uint64
	HeightHash  [32]byte
	CandidateID [20]byte
	Owner       address.Address
	Name        string
	Guard       *candguard.Guard
}

// Domain returns the IIP-66 QConDomain for ChainState.
func (s *ChainState) Domain() [32]byte {
	return candguard.QConDomain(s.ChainID, s.GenesisHash)
}

// Request is an offline-serializable candidate guard bind or op request.
type Request struct {
	Type        string                        `json:"type"`
	Version     int                           `json:"version"`
	Kind        string                        `json:"kind"`
	ChainID     uint32                        `json:"chainId"`
	GenesisHash string                        `json:"genesisHash"`
	CandidateID string                        `json:"candidateId"`
	Owner       string                        `json:"owner"`
	Name        string                        `json:"name,omitempty"`
	ReadHeight  uint64                        `json:"readHeight"`
	CurGuard    *wireGuard                    `json:"curGuard,omitempty"`
	Bind        *wireBind                     `json:"bind,omitempty"`
	Op          *wireOp                       `json:"op,omitempty"`
	bindObj     *candguard.BindCandidateGuard `json:"-"`
	opObj       *candguard.GuardedCandidateOp `json:"-"`
}

type wireGuard struct {
	RootAlgID          uint32 `json:"rootAlgID"`
	RootPubKey         string `json:"rootPubKey"`
	SubRootAlgID       uint32 `json:"subRootAlgID,omitempty"`
	ConsensusSubRootPK string `json:"consensusSubRootPK,omitempty"`
	Generation         uint64 `json:"generation"`
	Nonce              uint64 `json:"nonce"`
	MinSubtreeSeqFloor uint64 `json:"minSubtreeSeqFloor"`
}

type wireBind struct {
	CandidateID         string `json:"candidateID"`
	RootAlgID           uint32 `json:"rootAlgID"`
	RootPubKey          string `json:"rootPubKey"`
	AcceptSig           string `json:"acceptSig,omitempty"`
	SubRootAlgID        uint32 `json:"subRootAlgID,omitempty"`
	ConsensusSubRootPK  string `json:"consensusSubRootPK,omitempty"`
	SubRootAcceptSig    string `json:"subRootAcceptSig,omitempty"`
	RewardRoutingLocked bool   `json:"rewardRoutingLocked,omitempty"`
}

type wireNewRoot struct {
	RootAlgID  uint32 `json:"rootAlgID"`
	RootPubKey string `json:"rootPubKey"`
	AcceptSig  string `json:"acceptSig,omitempty"`
}

type wireRouting struct {
	RewardAddress          string `json:"rewardAddress"`
	BlockCommissionBps     uint32 `json:"blockCommissionBps"`
	AutoDeposit            bool   `json:"autoDeposit,omitempty"`
	AutoDepositBucketIndex uint64 `json:"autoDepositBucketIndex,omitempty"`
	EpochCommissionBps     uint32 `json:"epochCommissionBps"`
}

type wireOp struct {
	CandidateID          string       `json:"candidateID"`
	Generation           uint64       `json:"generation"`
	Nonce                uint64       `json:"nonce"`
	Deadline             uint64       `json:"deadline"`
	AnchorHeight         uint64       `json:"anchorHeight"`
	AnchorHash           string       `json:"anchorHash"`
	Op                   uint32       `json:"op"`
	Name                 string       `json:"name,omitempty"`
	OperatorAddress      string       `json:"operatorAddress,omitempty"`
	RewardAddress        string       `json:"rewardAddress,omitempty"`
	BLSPubKey            string       `json:"blsPubKey,omitempty"`
	BLSPop               string       `json:"blsPop,omitempty"`
	NewOwner             string       `json:"newOwner,omitempty"`
	NewRootGuard         *wireNewRoot `json:"newRootGuard,omitempty"`
	SelfStakeBucketIndex uint64       `json:"selfStakeBucketIndex,omitempty"`
	DeactivateOp         uint32       `json:"deactivateOp,omitempty"`
	SubRootAlgID         uint32       `json:"subRootAlgID,omitempty"`
	ConsensusSubRootPK   string       `json:"consensusSubRootPK,omitempty"`
	SubRootAcceptSig     string       `json:"subRootAcceptSig,omitempty"`
	MinSubtreeSeqFloor   uint64       `json:"minSubtreeSeqFloor,omitempty"`
	SubtreeCert          string       `json:"subtreeCert,omitempty"`
	RewardRouting        *wireRouting `json:"rewardRouting,omitempty"`
	Sponsor              string       `json:"sponsor,omitempty"`
	Sig                  string       `json:"sig,omitempty"`
}

// NewBindRequest prepares a BindCandidateGuard request.
func NewBindRequest(s *ChainState, rootPK, subRootPK *pqcrypto.PublicKey, lockRouting bool) (*Request, error) {
	if s == nil || s.Owner == nil || s.CandidateID == ([20]byte{}) {
		return nil, errors.New("incomplete candidate chain state")
	}
	if s.Guard != nil && s.Guard.IsGuarded() {
		return nil, errors.New("candidate is already guarded")
	}
	candAddr, err := address.FromBytes(s.CandidateID[:])
	if err != nil {
		return nil, err
	}
	b := &candguard.BindCandidateGuard{
		CandidateID:         s.CandidateID,
		RootAlgID:           pqcrypto.AlgSLHDSA192s,
		RewardRoutingLocked: lockRouting,
	}
	if rootPK != nil {
		b.RootAlgID = rootPK.Alg()
		b.RootPubKey = rootPK.Bytes()
	}
	if subRootPK != nil {
		b.SubRootAlgID = subRootPK.Alg()
		b.ConsensusSubRootPK = subRootPK.Bytes()
	}
	r := &Request{
		Type:        RequestType,
		Version:     RequestVersion,
		Kind:        KindBind,
		ChainID:     s.ChainID,
		GenesisHash: hex.EncodeToString(s.GenesisHash[:]),
		CandidateID: candAddr.String(),
		Owner:       s.Owner.String(),
		Name:        s.Name,
		ReadHeight:  s.Height,
		bindObj:     b,
	}
	r.syncWire()
	return r, nil
}

// NewOpRequest prepares a GuardedCandidateOp request anchored at s.Height.
func NewOpRequest(s *ChainState, op *candguard.GuardedCandidateOp) (*Request, error) {
	if s == nil || s.Owner == nil || s.CandidateID == ([20]byte{}) || op == nil {
		return nil, errors.New("incomplete candidate op parameters")
	}
	if s.Guard == nil || !s.Guard.IsGuarded() {
		return nil, errors.New("candidate is not guarded")
	}
	if op.Deadline <= s.Height {
		return nil, fmt.Errorf("deadline %d must be > anchor height %d", op.Deadline, s.Height)
	}
	if op.Deadline-s.Height > candguard.MaxDeadlineWindow {
		return nil, fmt.Errorf("deadline %d exceeds max window %d after %d", op.Deadline, candguard.MaxDeadlineWindow, s.Height)
	}
	candAddr, err := address.FromBytes(s.CandidateID[:])
	if err != nil {
		return nil, err
	}
	cp := *op
	cp.CandidateID = s.CandidateID
	cp.Generation = s.Guard.Generation
	cp.Nonce = s.Guard.Nonce
	cp.AnchorHeight = s.Height
	cp.AnchorHash = s.HeightHash

	r := &Request{
		Type:        RequestType,
		Version:     RequestVersion,
		Kind:        KindOp,
		ChainID:     s.ChainID,
		GenesisHash: hex.EncodeToString(s.GenesisHash[:]),
		CandidateID: candAddr.String(),
		Owner:       s.Owner.String(),
		Name:        s.Name,
		ReadHeight:  s.Height,
		CurGuard: &wireGuard{
			RootAlgID:          uint32(s.Guard.RootAlgID),
			RootPubKey:         hex.EncodeToString(s.Guard.RootPubKey),
			SubRootAlgID:       uint32(s.Guard.SubRootAlgID),
			ConsensusSubRootPK: hex.EncodeToString(s.Guard.ConsensusSubRootPK),
			Generation:         s.Guard.Generation,
			Nonce:              s.Guard.Nonce,
			MinSubtreeSeqFloor: s.Guard.MinSubtreeSeqFloor,
		},
		opObj: &cp,
	}
	r.syncWire()
	return r, nil
}

func (r *Request) domain() ([32]byte, error) {
	gh, err := ParseHash32(r.GenesisHash)
	if err != nil {
		return [32]byte{}, err
	}
	return candguard.QConDomain(r.ChainID, gh), nil
}

func (r *Request) ownerBytes() ([20]byte, error) {
	var out [20]byte
	a, err := address.FromString(r.Owner)
	if err != nil {
		return out, err
	}
	copy(out[:], a.Bytes())
	return out, nil
}

// SignRequest signs the applicable ACCEPT/SubRootAccept/CALL signatures on r
// using any provided private keys and immediately verifies them.
func SignRequest(r *Request, rootSK, newRootSK, subRootSK *signer.PrivateKey) error {
	if r == nil {
		return errors.New("nil request")
	}
	domain, err := r.domain()
	if err != nil {
		return err
	}
	owner, err := r.ownerBytes()
	if err != nil {
		return err
	}
	if r.Kind == KindBind {
		b := r.bindObj
		if b == nil {
			return errors.New("missing bind payload")
		}
		if rootSK != nil {
			if len(b.RootPubKey) > 0 && !bytes.Equal(b.RootPubKey, rootSK.PublicKey().Bytes()) {
				return errors.New("root key does not match request rootPubKey")
			}
			b.RootAlgID = rootSK.PublicKey().Alg()
			b.RootPubKey = rootSK.PublicKey().Bytes()
			msg := candguard.EncodeAccept(domain, b.CandidateID, 1, owner, b.RootAlgID, b.RootPubKey, [64]byte{})
			sig, err := rootSK.Sign([]byte(candguard.AcceptContext), msg)
			if err != nil {
				return err
			}
			if !rootSK.PublicKey().Verify([]byte(candguard.AcceptContext), msg, sig) {
				return errors.New("root accept signature self-verify failed")
			}
			b.AcceptSig = sig
		}
		if subRootSK != nil {
			if len(b.ConsensusSubRootPK) > 0 && !bytes.Equal(b.ConsensusSubRootPK, subRootSK.PublicKey().Bytes()) {
				return errors.New("subroot key does not match request consensusSubRootPK")
			}
			b.SubRootAlgID = subRootSK.PublicKey().Alg()
			b.ConsensusSubRootPK = subRootSK.PublicKey().Bytes()
			msg := candguard.EncodeSubRootAccept(domain, b.CandidateID, 1, b.SubRootAlgID, b.ConsensusSubRootPK, [64]byte{})
			sig, err := subRootSK.Sign([]byte(candguard.SubRootAcceptContext), msg)
			if err != nil {
				return err
			}
			if !subRootSK.PublicKey().Verify([]byte(candguard.SubRootAcceptContext), msg, sig) {
				return errors.New("subroot accept signature self-verify failed")
			}
			b.SubRootAcceptSig = sig
		}
		r.syncWire()
		return nil
	}

	if r.Kind != KindOp || r.opObj == nil || r.CurGuard == nil {
		return errors.New("invalid op request")
	}
	m := r.opObj
	if m.Op == candguard.OpRotateRoot || (m.Op == candguard.OpTransferOwnership && m.NewRootGuard != nil) {
		if newRootSK != nil {
			if m.NewRootGuard == nil {
				m.NewRootGuard = &candguard.NewRootGuard{}
			}
			if len(m.NewRootGuard.RootPubKey) > 0 && !bytes.Equal(m.NewRootGuard.RootPubKey, newRootSK.PublicKey().Bytes()) {
				return errors.New("new root key does not match request")
			}
			m.NewRootGuard.RootAlgID = newRootSK.PublicKey().Alg()
			m.NewRootGuard.RootPubKey = newRootSK.PublicKey().Bytes()
		}
	}
	if m.Op == candguard.OpSetConsensusSubRoot && subRootSK != nil {
		if len(m.ConsensusSubRootPK) > 0 && !bytes.Equal(m.ConsensusSubRootPK, subRootSK.PublicKey().Bytes()) {
			return errors.New("subroot key does not match request")
		}
		m.SubRootAlgID = subRootSK.PublicKey().Alg()
		m.ConsensusSubRootPK = subRootSK.PublicKey().Bytes()
	}

	call, err := candguard.EncodeCall(domain, owner, m)
	if err != nil {
		return err
	}
	callHash := sha512.Sum512(call)

	if newRootSK != nil && m.NewRootGuard != nil {
		resultingOwner := owner
		if m.Op == candguard.OpTransferOwnership {
			copy(resultingOwner[:], m.NewOwner)
		}
		msg := candguard.EncodeAccept(domain, m.CandidateID, m.Generation+1, resultingOwner, m.NewRootGuard.RootAlgID, m.NewRootGuard.RootPubKey, callHash)
		sig, err := newRootSK.Sign([]byte(candguard.AcceptContext), msg)
		if err != nil {
			return err
		}
		if !newRootSK.PublicKey().Verify([]byte(candguard.AcceptContext), msg, sig) {
			return errors.New("new root accept signature self-verify failed")
		}
		m.NewRootGuard.AcceptSig = sig
	}
	if subRootSK != nil && m.Op == candguard.OpSetConsensusSubRoot && len(m.ConsensusSubRootPK) > 0 {
		msg := candguard.EncodeSubRootAccept(domain, m.CandidateID, m.Generation+1, m.SubRootAlgID, m.ConsensusSubRootPK, callHash)
		sig, err := subRootSK.Sign([]byte(candguard.SubRootAcceptContext), msg)
		if err != nil {
			return err
		}
		if !subRootSK.PublicKey().Verify([]byte(candguard.SubRootAcceptContext), msg, sig) {
			return errors.New("subroot accept signature self-verify failed")
		}
		m.SubRootAcceptSig = sig
	}
	if rootSK != nil {
		curPK, err := LoadPublicKey(r.CurGuard.RootPubKey)
		if err != nil {
			return err
		}
		if !curPK.Equal(rootSK.PublicKey()) {
			return errors.New("root key does not match candidate's current root guard")
		}
		sig, err := rootSK.Sign([]byte(candguard.CallContext), call)
		if err != nil {
			return err
		}
		if !curPK.Verify([]byte(candguard.CallContext), call, sig) {
			return errors.New("CALL signature self-verify failed")
		}
		m.Sig = sig
	}
	r.syncWire()
	return nil
}

// Complete reports whether all required signatures are populated.
func (r *Request) Complete() bool {
	if r == nil {
		return false
	}
	switch r.Kind {
	case KindBind:
		if r.bindObj == nil || len(r.bindObj.AcceptSig) == 0 {
			return false
		}
		if len(r.bindObj.ConsensusSubRootPK) > 0 && len(r.bindObj.SubRootAcceptSig) == 0 {
			return false
		}
		return true
	case KindOp:
		if r.opObj == nil || len(r.opObj.Sig) == 0 {
			return false
		}
		if r.opObj.NewRootGuard != nil && len(r.opObj.NewRootGuard.AcceptSig) == 0 {
			return false
		}
		if r.opObj.Op == candguard.OpSetConsensusSubRoot && len(r.opObj.ConsensusSubRootPK) > 0 && len(r.opObj.SubRootAcceptSig) == 0 {
			return false
		}
		return true
	}
	return false
}

// VerifyRequest verifies the complete request's cryptographic signatures and action sanity.
func VerifyRequest(r *Request) error {
	if r == nil {
		return errors.New("nil request")
	}
	if !r.Complete() {
		return errors.New("request is missing required signatures")
	}
	domain, err := r.domain()
	if err != nil {
		return err
	}
	owner, err := r.ownerBytes()
	if err != nil {
		return err
	}
	switch r.Kind {
	case KindBind:
		if err := candguard.VerifyBind(domain, owner, r.bindObj); err != nil {
			return err
		}
		return action.NewBindCandidateGuard(r.bindObj).SanityCheck()
	case KindOp:
		curPK, err := LoadPublicKey(r.CurGuard.RootPubKey)
		if err != nil {
			return err
		}
		cur := &candguard.Guard{
			RootAlgID:          pqcrypto.AlgID(r.CurGuard.RootAlgID),
			RootPubKey:         curPK.Bytes(),
			Generation:         r.CurGuard.Generation,
			Nonce:              r.CurGuard.Nonce,
			MinSubtreeSeqFloor: r.CurGuard.MinSubtreeSeqFloor,
		}
		if r.CurGuard.ConsensusSubRootPK != "" {
			subPK, err := LoadPublicKey(r.CurGuard.ConsensusSubRootPK)
			if err != nil {
				return err
			}
			cur.SubRootAlgID = pqcrypto.AlgID(r.CurGuard.SubRootAlgID)
			cur.ConsensusSubRootPK = subPK.Bytes()
		}
		if _, err := candguard.VerifyOp(domain, owner, cur, r.opObj); err != nil {
			return err
		}
		return action.NewGuardedCandidateOp(r.opObj).SanityCheck()
	default:
		return fmt.Errorf("unknown request kind %q", r.Kind)
	}
}

// ActionPayload builds the concrete action payload (*action.BindCandidateGuard or *action.GuardedCandidateOp).
func (r *Request) ActionPayload() (interface {
	IntrinsicGas() (uint64, error)
	SanityCheck() error
}, error) {
	switch r.Kind {
	case KindBind:
		return action.NewBindCandidateGuard(r.bindObj), nil
	case KindOp:
		return action.NewGuardedCandidateOp(r.opObj), nil
	default:
		return nil, fmt.Errorf("unknown request kind %q", r.Kind)
	}
}

// BindAction returns *action.BindCandidateGuard if Kind == KindBind.
func (r *Request) BindAction() *action.BindCandidateGuard {
	if r == nil || r.Kind != KindBind || r.bindObj == nil {
		return nil
	}
	return action.NewBindCandidateGuard(r.bindObj)
}

// OpAction returns *action.GuardedCandidateOp if Kind == KindOp.
func (r *Request) OpAction() *action.GuardedCandidateOp {
	if r == nil || r.Kind != KindOp || r.opObj == nil {
		return nil
	}
	return action.NewGuardedCandidateOp(r.opObj)
}

// BuildEnvelope constructs a validated Envelope for r.
func (r *Request) BuildEnvelope(nonce, gasLimit uint64, gasPrice *big.Int) (action.Envelope, error) {
	if r == nil {
		return nil, errors.New("nil request")
	}
	eb := (&action.EnvelopeBuilder{}).
		SetNonce(nonce).
		SetGasLimit(gasLimit).
		SetGasPrice(gasPrice).
		SetChainID(r.ChainID)
	switch r.Kind {
	case KindBind:
		return eb.BuildBindCandidateGuard(r.bindObj)
	case KindOp:
		return eb.BuildGuardedCandidateOp(r.opObj)
	default:
		return nil, fmt.Errorf("unknown request kind %q", r.Kind)
	}
}

func opLabel(op candguard.Op) string {
	switch op {
	case candguard.OpUpdateProfile:
		return "OpUpdateProfile"
	case candguard.OpTransferOwnership:
		return "OpTransferOwnership"
	case candguard.OpActivateSelfStake:
		return "OpActivateSelfStake"
	case candguard.OpDeactivate:
		return "OpDeactivate"
	case candguard.OpSetVoterRewardOptIn:
		return "OpSetVoterRewardOptIn"
	case candguard.OpSetConsensusSubRoot:
		return "OpSetConsensusSubRoot"
	case candguard.OpPublishSubtreeCert:
		return "OpPublishSubtreeCert"
	case candguard.OpRotateRoot:
		return "OpRotateRoot"
	case candguard.OpSetRewardRouting:
		return "OpSetRewardRouting"
	default:
		return fmt.Sprintf("UnknownOp(%d)", op)
	}
}

func formatAddrOrHex(raw []byte) string {
	if len(raw) == 0 {
		return "<empty>"
	}
	if a, err := address.FromBytes(raw); err == nil {
		return fmt.Sprintf("%s (0x%x)", a.String(), raw)
	}
	return fmt.Sprintf("0x%x", raw)
}

// Summary returns a complete operator summary of the request and every signed
// parameter inside its payload for offline air-gapped inspection.
func (r *Request) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "candidateGuard %s (chain %d, genesis %s, candidate %s, owner %s, readHeight %d)\n",
		r.Kind, r.ChainID, r.GenesisHash, r.CandidateID, r.Owner, r.ReadHeight)
	switch r.Kind {
	case KindBind:
		if r.bindObj != nil {
			fmt.Fprintf(&b, "  payloadCand:  %s\n", formatAddrOrHex(r.bindObj.CandidateID[:]))
			fmt.Fprintf(&b, "  rootAlgID:    %d\n", r.bindObj.RootAlgID)
			fmt.Fprintf(&b, "  rootPK:       %x\n", r.bindObj.RootPubKey)
			fmt.Fprintf(&b, "  acceptSig:    %d bytes\n", len(r.bindObj.AcceptSig))
			if len(r.bindObj.ConsensusSubRootPK) > 0 || r.bindObj.SubRootAlgID != 0 {
				fmt.Fprintf(&b, "  subRootAlgID: %d\n", r.bindObj.SubRootAlgID)
				fmt.Fprintf(&b, "  subRootPK:    %x\n", r.bindObj.ConsensusSubRootPK)
				fmt.Fprintf(&b, "  subAcceptSig: %d bytes\n", len(r.bindObj.SubRootAcceptSig))
			}
			fmt.Fprintf(&b, "  lockRouting:  %v\n", r.bindObj.RewardRoutingLocked)
		}
	case KindOp:
		if r.opObj != nil {
			m := r.opObj
			fmt.Fprintf(&b, "  payloadCand:  %s\n", formatAddrOrHex(m.CandidateID[:]))
			fmt.Fprintf(&b, "  op:           %s (%d)\n", opLabel(m.Op), m.Op)
			fmt.Fprintf(&b, "  gen/nonce:    %d/%d\n", m.Generation, m.Nonce)
			fmt.Fprintf(&b, "  anchor:       height=%d hash=%x\n", m.AnchorHeight, m.AnchorHash)
			fmt.Fprintf(&b, "  deadline:     %d\n", m.Deadline)
			if len(m.Sponsor) > 0 {
				fmt.Fprintf(&b, "  sponsor:      %s\n", formatAddrOrHex(m.Sponsor))
			}
			if m.Name != "" {
				fmt.Fprintf(&b, "  name:         %q\n", m.Name)
			}
			if len(m.OperatorAddress) > 0 {
				fmt.Fprintf(&b, "  operator:     %s\n", formatAddrOrHex(m.OperatorAddress))
			}
			if len(m.RewardAddress) > 0 {
				fmt.Fprintf(&b, "  reward:       %s\n", formatAddrOrHex(m.RewardAddress))
			}
			if len(m.BLSPubKey) > 0 || len(m.BLSPop) > 0 {
				fmt.Fprintf(&b, "  blsPubKey:    %x\n", m.BLSPubKey)
				fmt.Fprintf(&b, "  blsPop:       %d bytes\n", len(m.BLSPop))
			}
			if len(m.NewOwner) > 0 {
				fmt.Fprintf(&b, "  newOwner:     %s\n", formatAddrOrHex(m.NewOwner))
			}
			if m.NewRootGuard != nil {
				fmt.Fprintf(&b, "  newRootAlgID: %d\n", m.NewRootGuard.RootAlgID)
				fmt.Fprintf(&b, "  newRootPK:    %x\n", m.NewRootGuard.RootPubKey)
				fmt.Fprintf(&b, "  newAcceptSig: %d bytes\n", len(m.NewRootGuard.AcceptSig))
			}
			if m.Op == candguard.OpActivateSelfStake || m.SelfStakeBucketIndex != 0 {
				fmt.Fprintf(&b, "  selfStakeIdx: %d\n", m.SelfStakeBucketIndex)
			}
			if m.Op == candguard.OpDeactivate || m.DeactivateOp != 0 {
				fmt.Fprintf(&b, "  deactivateOp: %d\n", m.DeactivateOp)
			}
			if m.Op == candguard.OpSetConsensusSubRoot || len(m.ConsensusSubRootPK) > 0 || m.SubRootAlgID != 0 || m.MinSubtreeSeqFloor != 0 {
				fmt.Fprintf(&b, "  subRootAlgID: %d\n", m.SubRootAlgID)
				fmt.Fprintf(&b, "  subRootPK:    %x\n", m.ConsensusSubRootPK)
				fmt.Fprintf(&b, "  minSeqFloor:  %d\n", m.MinSubtreeSeqFloor)
				fmt.Fprintf(&b, "  subAcceptSig: %d bytes\n", len(m.SubRootAcceptSig))
			}
			if len(m.SubtreeCert) > 0 {
				if parsed, err := candguard.ParseCertificate(m.SubtreeCert); err == nil {
					fmt.Fprintf(&b, "  subtreeCert:  id=%x role=%d gen=%d seq=%d epochs=%d..%d xmssPK=%x\n",
						parsed.ID, parsed.Role, parsed.Generation, parsed.Sequence, parsed.StartEpoch, parsed.EndEpoch, parsed.PublicKey)
				} else {
					fmt.Fprintf(&b, "  subtreeCert:  %d bytes (unparsed: %v)\n", len(m.SubtreeCert), err)
				}
			}
			if m.RewardRouting != nil {
				fmt.Fprintf(&b, "  routingAddr:  %s\n", formatAddrOrHex(m.RewardRouting.RewardAddress))
				fmt.Fprintf(&b, "  commissions:  blockBps=%d epochBps=%d\n", m.RewardRouting.BlockCommissionBps, m.RewardRouting.EpochCommissionBps)
				fmt.Fprintf(&b, "  autoDeposit:  %v (bucket=%d)\n", m.RewardRouting.AutoDeposit, m.RewardRouting.AutoDepositBucketIndex)
			}
			fmt.Fprintf(&b, "  callSig:      %d bytes\n", len(m.Sig))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// WriteRequestFile writes r as JSON with 0600 permissions.
func WriteRequestFile(path string, r *Request) error {
	r.syncWire()
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, append(data, '\n'), 0o600)
}

// ReadRequestFile reads and parses a candidate guard Request JSON file.
func ReadRequestFile(path string) (*Request, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var r Request
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	if r.Type != RequestType || r.Version != RequestVersion {
		return nil, fmt.Errorf("unsupported request type/version %q/%d", r.Type, r.Version)
	}
	if err := r.hydrateFromWire(); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *Request) syncWire() {
	if r.bindObj != nil {
		r.Bind = &wireBind{
			CandidateID:         hex.EncodeToString(r.bindObj.CandidateID[:]),
			RootAlgID:           uint32(r.bindObj.RootAlgID),
			RootPubKey:          hex.EncodeToString(r.bindObj.RootPubKey),
			AcceptSig:           hex.EncodeToString(r.bindObj.AcceptSig),
			SubRootAlgID:        uint32(r.bindObj.SubRootAlgID),
			ConsensusSubRootPK:  hex.EncodeToString(r.bindObj.ConsensusSubRootPK),
			SubRootAcceptSig:    hex.EncodeToString(r.bindObj.SubRootAcceptSig),
			RewardRoutingLocked: r.bindObj.RewardRoutingLocked,
		}
	}
	if r.opObj != nil {
		m := r.opObj
		w := &wireOp{
			CandidateID:          hex.EncodeToString(m.CandidateID[:]),
			Generation:           m.Generation,
			Nonce:                m.Nonce,
			Deadline:             m.Deadline,
			AnchorHeight:         m.AnchorHeight,
			AnchorHash:           hex.EncodeToString(m.AnchorHash[:]),
			Op:                   uint32(m.Op),
			Name:                 m.Name,
			OperatorAddress:      hex.EncodeToString(m.OperatorAddress),
			RewardAddress:        hex.EncodeToString(m.RewardAddress),
			BLSPubKey:            hex.EncodeToString(m.BLSPubKey),
			BLSPop:               hex.EncodeToString(m.BLSPop),
			NewOwner:             hex.EncodeToString(m.NewOwner),
			SelfStakeBucketIndex: m.SelfStakeBucketIndex,
			DeactivateOp:         m.DeactivateOp,
			SubRootAlgID:         uint32(m.SubRootAlgID),
			ConsensusSubRootPK:   hex.EncodeToString(m.ConsensusSubRootPK),
			SubRootAcceptSig:     hex.EncodeToString(m.SubRootAcceptSig),
			MinSubtreeSeqFloor:   m.MinSubtreeSeqFloor,
			SubtreeCert:          hex.EncodeToString(m.SubtreeCert),
			Sponsor:              hex.EncodeToString(m.Sponsor),
			Sig:                  hex.EncodeToString(m.Sig),
		}
		if m.NewRootGuard != nil {
			w.NewRootGuard = &wireNewRoot{
				RootAlgID:  uint32(m.NewRootGuard.RootAlgID),
				RootPubKey: hex.EncodeToString(m.NewRootGuard.RootPubKey),
				AcceptSig:  hex.EncodeToString(m.NewRootGuard.AcceptSig),
			}
		}
		if m.RewardRouting != nil {
			w.RewardRouting = &wireRouting{
				RewardAddress:          hex.EncodeToString(m.RewardRouting.RewardAddress),
				BlockCommissionBps:     m.RewardRouting.BlockCommissionBps,
				AutoDeposit:            m.RewardRouting.AutoDeposit,
				AutoDepositBucketIndex: m.RewardRouting.AutoDepositBucketIndex,
				EpochCommissionBps:     m.RewardRouting.EpochCommissionBps,
			}
		}
		r.Op = w
	}
}

func decodeOptHex(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	return hex.DecodeString(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0x"), "0X"))
}

func (r *Request) hydrateFromWire() error {
	topCID, _, err := ParseCandidateID(r.CandidateID)
	if err != nil {
		return fmt.Errorf("invalid request candidateId %q: %w", r.CandidateID, err)
	}
	if _, _, err := ParseCandidateID(r.Owner); err != nil {
		return fmt.Errorf("invalid request owner %q: %w", r.Owner, err)
	}
	switch r.Kind {
	case KindBind:
		if r.Bind == nil || r.Op != nil {
			return errors.New("bind request requires bind payload without op")
		}
		cid, _, err := ParseCandidateID(r.Bind.CandidateID)
		if err != nil {
			return err
		}
		if cid != topCID {
			return fmt.Errorf("candidateId mismatch: metadata %s != payload %x", r.CandidateID, cid)
		}
		b := &candguard.BindCandidateGuard{
			CandidateID:         cid,
			RootAlgID:           pqcrypto.AlgID(r.Bind.RootAlgID),
			SubRootAlgID:        pqcrypto.AlgID(r.Bind.SubRootAlgID),
			RewardRoutingLocked: r.Bind.RewardRoutingLocked,
		}
		if b.RootPubKey, err = decodeOptHex(r.Bind.RootPubKey); err != nil {
			return err
		}
		if b.AcceptSig, err = decodeOptHex(r.Bind.AcceptSig); err != nil {
			return err
		}
		if b.ConsensusSubRootPK, err = decodeOptHex(r.Bind.ConsensusSubRootPK); err != nil {
			return err
		}
		if b.SubRootAcceptSig, err = decodeOptHex(r.Bind.SubRootAcceptSig); err != nil {
			return err
		}
		r.bindObj = b
		return nil
	case KindOp:
		if r.Op == nil || r.Bind != nil || r.CurGuard == nil {
			return errors.New("op request requires op and curGuard without bind")
		}
		cid, _, err := ParseCandidateID(r.Op.CandidateID)
		if err != nil {
			return err
		}
		if cid != topCID {
			return fmt.Errorf("candidateId mismatch: metadata %s != payload %x", r.CandidateID, cid)
		}
		ah, err := ParseHash32(r.Op.AnchorHash)
		if err != nil {
			return err
		}
		m := &candguard.GuardedCandidateOp{
			CandidateID:          cid,
			Generation:           r.Op.Generation,
			Nonce:                r.Op.Nonce,
			Deadline:             r.Op.Deadline,
			AnchorHeight:         r.Op.AnchorHeight,
			AnchorHash:           ah,
			Op:                   candguard.Op(r.Op.Op),
			Name:                 r.Op.Name,
			SelfStakeBucketIndex: r.Op.SelfStakeBucketIndex,
			DeactivateOp:         r.Op.DeactivateOp,
			SubRootAlgID:         pqcrypto.AlgID(r.Op.SubRootAlgID),
			MinSubtreeSeqFloor:   r.Op.MinSubtreeSeqFloor,
		}
		if m.OperatorAddress, err = decodeOptHex(r.Op.OperatorAddress); err != nil {
			return err
		}
		if m.RewardAddress, err = decodeOptHex(r.Op.RewardAddress); err != nil {
			return err
		}
		if m.BLSPubKey, err = decodeOptHex(r.Op.BLSPubKey); err != nil {
			return err
		}
		if m.BLSPop, err = decodeOptHex(r.Op.BLSPop); err != nil {
			return err
		}
		if m.NewOwner, err = decodeOptHex(r.Op.NewOwner); err != nil {
			return err
		}
		if m.ConsensusSubRootPK, err = decodeOptHex(r.Op.ConsensusSubRootPK); err != nil {
			return err
		}
		if m.SubRootAcceptSig, err = decodeOptHex(r.Op.SubRootAcceptSig); err != nil {
			return err
		}
		if m.SubtreeCert, err = decodeOptHex(r.Op.SubtreeCert); err != nil {
			return err
		}
		if m.Sponsor, err = decodeOptHex(r.Op.Sponsor); err != nil {
			return err
		}
		if m.Sig, err = decodeOptHex(r.Op.Sig); err != nil {
			return err
		}
		if ng := r.Op.NewRootGuard; ng != nil {
			rpk, err := decodeOptHex(ng.RootPubKey)
			if err != nil {
				return err
			}
			asig, err := decodeOptHex(ng.AcceptSig)
			if err != nil {
				return err
			}
			m.NewRootGuard = &candguard.NewRootGuard{
				RootAlgID:  pqcrypto.AlgID(ng.RootAlgID),
				RootPubKey: rpk,
				AcceptSig:  asig,
			}
		}
		if rr := r.Op.RewardRouting; rr != nil {
			raddr, err := decodeOptHex(rr.RewardAddress)
			if err != nil {
				return err
			}
			m.RewardRouting = &candguard.RewardRouting{
				RewardAddress:          raddr,
				BlockCommissionBps:     rr.BlockCommissionBps,
				AutoDeposit:            rr.AutoDeposit,
				AutoDepositBucketIndex: rr.AutoDepositBucketIndex,
				EpochCommissionBps:     rr.EpochCommissionBps,
			}
		}
		r.opObj = m
		return nil
	default:
		return fmt.Errorf("unknown request kind %q", r.Kind)
	}
}
