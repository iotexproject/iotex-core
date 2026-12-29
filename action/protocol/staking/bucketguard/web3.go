// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

// Web3 ABI envelope for BindBucketGuard and GuardedBucketOp on the native
// staking contract address (IIP-65 §6). Both Scenario 1 (1-of-1) and
// Scenario 2 (optional expiring 2-of-2 co-signer) methods decode into the
// canonical BindBucketGuard / GuardedBucketOp structures.
const web3ABI = `[
{"type":"function","name":"bindBucketGuard","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"algID","type":"uint32"},
 {"name":"publicKey","type":"bytes"},{"name":"acceptSig","type":"bytes"}]},
{"type":"function","name":"guardedUnstake","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"}]},
{"type":"function","name":"guardedWithdraw","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"recipient","type":"address"},{"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"}]},
{"type":"function","name":"guardedTransfer","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"newOwner","type":"address"},{"name":"clearGuard","type":"bool"},
 {"name":"newAlgID","type":"uint32"},{"name":"newPublicKey","type":"bytes"},{"name":"newAcceptSig","type":"bytes"},
 {"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"}]},
{"type":"function","name":"guardedChangeCandidate","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"candidateName","type":"string"},{"name":"expectedCandidateID","type":"address"},{"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"}]},
{"type":"function","name":"guardedRestake","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"duration","type":"uint32"},{"name":"autoStake","type":"bool"},{"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"}]},
{"type":"function","name":"guardedRotate","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"newAlgID","type":"uint32"},{"name":"newPublicKey","type":"bytes"},{"name":"newAcceptSig","type":"bytes"},
 {"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"}]},
{"type":"function","name":"bindBucketGuardWithCoSigner","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"algID","type":"uint32"},
 {"name":"publicKey","type":"bytes"},{"name":"acceptSig","type":"bytes"},
 {"name":"coSignerAlgID","type":"uint32"},{"name":"coSignerPubKey","type":"bytes"},
 {"name":"coSignerExpiryHeight","type":"uint64"},{"name":"coSignerAcceptSig","type":"bytes"}]},
{"type":"function","name":"guardedSetCoSigner","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"coSignerAlgID","type":"uint32"},{"name":"coSignerPubKey","type":"bytes"},
 {"name":"coSignerExpiryHeight","type":"uint64"},{"name":"coSignerAcceptSig","type":"bytes"},
 {"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"}]},
{"type":"function","name":"guardedRenewCoSigner","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"coSignerExpiryHeight","type":"uint64"},
 {"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"},{"name":"coSignerSig","type":"bytes"}]},
{"type":"function","name":"guardedClearCoSigner","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"},{"name":"coSignerSig","type":"bytes"}]},
{"type":"function","name":"guardedCoSignedUnstake","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"},{"name":"coSignerSig","type":"bytes"}]},
{"type":"function","name":"guardedCoSignedWithdraw","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"recipient","type":"address"},{"name":"sponsor","type":"address"},
 {"name":"sig","type":"bytes"},{"name":"coSignerSig","type":"bytes"}]},
{"type":"function","name":"guardedCoSignedTransferClear","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"newOwner","type":"address"},{"name":"sponsor","type":"address"},
 {"name":"sig","type":"bytes"},{"name":"coSignerSig","type":"bytes"}]},
{"type":"function","name":"guardedCoSignedChangeCandidate","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"candidateName","type":"string"},{"name":"expectedCandidateID","type":"address"},
 {"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"},{"name":"coSignerSig","type":"bytes"}]},
{"type":"function","name":"guardedCoSignedRestake","inputs":[
 {"name":"bucketIndex","type":"uint64"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"deadline","type":"uint64"},
 {"name":"anchorHeight","type":"uint64"},{"name":"anchorHash","type":"bytes32"},
 {"name":"duration","type":"uint32"},{"name":"autoStake","type":"bool"},
 {"name":"sponsor","type":"address"},{"name":"sig","type":"bytes"},{"name":"coSignerSig","type":"bytes"}]}
]`

const (
	bindMethod             = "bindBucketGuard"
	bindWithCoSignerMethod = "bindBucketGuardWithCoSigner"
)

var (
	// ErrWeb3Decode is returned for calldata that is not a well-formed call of
	// one of the guarded staking ABI methods.
	ErrWeb3Decode = errors.New("cannot decode guarded staking call")

	web3Contract abi.ABI

	opMethods1Sig = map[Op]string{
		OpUnstake:         "guardedUnstake",
		OpWithdraw:        "guardedWithdraw",
		OpTransfer:        "guardedTransfer",
		OpChangeCandidate: "guardedChangeCandidate",
		OpRestake:         "guardedRestake",
		OpRotate:          "guardedRotate",
		OpSetCoSigner:     "guardedSetCoSigner",
	}

	opMethodsCoSigned = map[Op]string{
		OpUnstake:         "guardedCoSignedUnstake",
		OpWithdraw:        "guardedCoSignedWithdraw",
		OpTransfer:        "guardedCoSignedTransferClear",
		OpChangeCandidate: "guardedCoSignedChangeCandidate",
		OpRestake:         "guardedCoSignedRestake",
		OpRenewCoSigner:   "guardedRenewCoSigner",
		OpClearCoSigner:   "guardedClearCoSigner",
	}
)

func init() {
	var err error
	if web3Contract, err = abi.JSON(strings.NewReader(web3ABI)); err != nil {
		panic(err)
	}
}

// EthData returns the ABI-encoded call of bindBucketGuard (Scenario 1) or
// bindBucketGuardWithCoSigner (Scenario 2).
func (m *BindBucketGuard) EthData() ([]byte, error) {
	if m.hasAnyCoSignerField() {
		return pack(bindWithCoSignerMethod,
			m.BucketIndex, m.AlgID, m.PublicKey, m.AcceptSig,
			m.CoSignerAlgID, m.CoSignerPubKey, m.CoSignerExpiryHeight, m.CoSignerAcceptSig,
		)
	}
	return pack(bindMethod, m.BucketIndex, m.AlgID, m.PublicKey, m.AcceptSig)
}

// BindBucketGuardFromEthData decodes a bindBucketGuard or
// bindBucketGuardWithCoSigner call.
func BindBucketGuardFromEthData(data []byte) (*BindBucketGuard, error) {
	if len(data) < 4 {
		return nil, ErrWeb3Decode
	}
	method, err := web3Contract.MethodById(data[:4])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrWeb3Decode, err)
	}
	switch method.Name {
	case bindMethod:
		v, err := unpack(bindMethod, data)
		if err != nil {
			return nil, err
		}
		return &BindBucketGuard{
			BucketIndex: v.u64("bucketIndex"),
			AlgID:       v.u32("algID"),
			PublicKey:   v.bytes("publicKey"),
			AcceptSig:   v.bytes("acceptSig"),
		}, v.err
	case bindWithCoSignerMethod:
		v, err := unpack(bindWithCoSignerMethod, data)
		if err != nil {
			return nil, err
		}
		m := &BindBucketGuard{
			BucketIndex:          v.u64("bucketIndex"),
			AlgID:                v.u32("algID"),
			PublicKey:            v.bytes("publicKey"),
			AcceptSig:            v.bytes("acceptSig"),
			CoSignerAlgID:        v.u32("coSignerAlgID"),
			CoSignerPubKey:       v.bytes("coSignerPubKey"),
			CoSignerExpiryHeight: v.u64("coSignerExpiryHeight"),
			CoSignerAcceptSig:    v.bytes("coSignerAcceptSig"),
		}
		if v.err != nil {
			return nil, v.err
		}
		if !m.hasAnyCoSignerField() {
			return nil, fmt.Errorf("%w: %s with all-empty co-signer fields", ErrWeb3Decode, bindWithCoSignerMethod)
		}
		return m, nil
	default:
		return nil, fmt.Errorf("%w: %s is not a bind method", ErrWeb3Decode, method.Name)
	}
}

// EthData returns the ABI-encoded call for m.Op (selecting the Scenario 2
// co-signed method when CoSignerSig is present or for RENEW/CLEAR_COSIGNER).
func (m *GuardedBucketOp) EthData() ([]byte, error) {
	if len(m.AnchorHash) != AnchorHashLen {
		return nil, malformed("anchorHash must be %d bytes, got %d", AnchorHashLen, len(m.AnchorHash))
	}
	var sponsor common.Address
	if len(m.Sponsor) > 0 {
		var err error
		if sponsor, err = toAddr(m.Op, "sponsor", m.Sponsor); err != nil {
			return nil, err
		}
	}
	head := []any{m.BucketIndex, m.Generation, m.Nonce, m.Deadline, m.AnchorHeight, [AnchorHashLen]byte(m.AnchorHash)}

	coSigned := len(m.CoSignerSig) > 0 || m.Op == OpRenewCoSigner || m.Op == OpClearCoSigner
	if coSigned {
		method, ok := opMethodsCoSigned[m.Op]
		if !ok {
			return nil, malformed("op %s has no co-signed web3 method", m.Op)
		}
		if len(m.CoSignerSig) == 0 {
			return nil, malformed("%s requires non-empty coSignerSig", m.Op)
		}
		var args []any
		switch m.Op {
		case OpUnstake, OpClearCoSigner:
		case OpWithdraw:
			recipient, err := toAddr(m.Op, "recipient", m.Recipient)
			if err != nil {
				return nil, err
			}
			args = []any{recipient}
		case OpTransfer:
			if !m.ClearGuard || m.NewGuard != nil {
				return nil, malformed("co-signed TRANSFER only supports clearGuard")
			}
			newOwner, err := toAddr(m.Op, "newOwner", m.NewOwner)
			if err != nil {
				return nil, err
			}
			args = []any{newOwner}
		case OpChangeCandidate:
			cand, err := toAddr(m.Op, "expectedCandidateID", m.ExpectedCandidateID)
			if err != nil {
				return nil, err
			}
			args = []any{m.CandidateName, cand}
		case OpRestake:
			args = []any{m.Duration, m.AutoStake}
		case OpRenewCoSigner:
			args = []any{m.CoSignerExpiryHeight}
		}
		return pack(method, append(append(head, args...), sponsor, m.Sig, m.CoSignerSig)...)
	}

	method, ok := opMethods1Sig[m.Op]
	if !ok {
		return nil, malformed("unknown or unsupported web3 op %d", uint32(m.Op))
	}
	var ng NewGuard
	if m.NewGuard != nil {
		ng = *m.NewGuard
	}
	var args []any
	switch m.Op {
	case OpUnstake:
	case OpWithdraw:
		recipient, err := toAddr(m.Op, "recipient", m.Recipient)
		if err != nil {
			return nil, err
		}
		args = []any{recipient}
	case OpTransfer:
		newOwner, err := toAddr(m.Op, "newOwner", m.NewOwner)
		if err != nil {
			return nil, err
		}
		args = []any{newOwner, m.ClearGuard, ng.AlgID, ng.PublicKey, ng.AcceptSig}
	case OpChangeCandidate:
		cand, err := toAddr(m.Op, "expectedCandidateID", m.ExpectedCandidateID)
		if err != nil {
			return nil, err
		}
		args = []any{m.CandidateName, cand}
	case OpRestake:
		args = []any{m.Duration, m.AutoStake}
	case OpRotate:
		args = []any{ng.AlgID, ng.PublicKey, ng.AcceptSig}
	case OpSetCoSigner:
		args = []any{m.CoSignerAlgID, m.CoSignerPubKey, m.CoSignerExpiryHeight, m.CoSignerAcceptSig}
	}
	return pack(method, append(append(head, args...), sponsor, m.Sig)...)
}

// GuardedBucketOpFromEthData decodes a call of one of the guarded* methods.
// The result still has to pass Validate / ValidateForFork.
func GuardedBucketOpFromEthData(data []byte) (*GuardedBucketOp, error) {
	if len(data) < 4 {
		return nil, ErrWeb3Decode
	}
	method, err := web3Contract.MethodById(data[:4])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrWeb3Decode, err)
	}
	op, coSigned, ok := opOfMethod(method.Name)
	if !ok {
		return nil, fmt.Errorf("%w: %s is not a guarded op", ErrWeb3Decode, method.Name)
	}
	v, err := unpack(method.Name, data)
	if err != nil {
		return nil, err
	}
	m := &GuardedBucketOp{
		BucketIndex:  v.u64("bucketIndex"),
		Generation:   v.u64("generation"),
		Nonce:        v.u64("nonce"),
		Deadline:     v.u64("deadline"),
		AnchorHeight: v.u64("anchorHeight"),
		AnchorHash:   v.bytes32("anchorHash"),
		Op:           op,
		Sig:          v.bytes("sig"),
	}
	if sponsor := v.addr("sponsor"); !bytes.Equal(sponsor, zeroAddress[:]) {
		m.Sponsor = sponsor
	}
	if coSigned {
		m.CoSignerSig = v.bytes("coSignerSig")
		if len(m.CoSignerSig) == 0 {
			return nil, fmt.Errorf("%w: %s requires non-empty coSignerSig", ErrWeb3Decode, method.Name)
		}
	}
	newGuard := func() *NewGuard {
		g := &NewGuard{AlgID: v.u32("newAlgID"), PublicKey: v.bytes("newPublicKey"), AcceptSig: v.bytes("newAcceptSig")}
		if g.AlgID == 0 && len(g.PublicKey) == 0 && len(g.AcceptSig) == 0 {
			return nil
		}
		return g
	}
	switch op {
	case OpWithdraw:
		m.Recipient = v.addr("recipient")
	case OpTransfer:
		m.NewOwner = v.addr("newOwner")
		if coSigned {
			m.ClearGuard = true
		} else {
			m.ClearGuard = v.bool("clearGuard")
			m.NewGuard = newGuard()
		}
	case OpChangeCandidate:
		m.CandidateName = v.string("candidateName")
		m.ExpectedCandidateID = v.addr("expectedCandidateID")
	case OpRestake:
		m.Duration = v.u32("duration")
		m.AutoStake = v.bool("autoStake")
	case OpRotate:
		m.NewGuard = newGuard()
	case OpSetCoSigner:
		m.CoSignerAlgID = v.u32("coSignerAlgID")
		m.CoSignerPubKey = v.bytes("coSignerPubKey")
		m.CoSignerExpiryHeight = v.u64("coSignerExpiryHeight")
		m.CoSignerAcceptSig = v.bytes("coSignerAcceptSig")
	case OpRenewCoSigner:
		m.CoSignerExpiryHeight = v.u64("coSignerExpiryHeight")
	}
	return m, v.err
}

func toAddr(op Op, name string, b []byte) (common.Address, error) {
	if len(b) != addressLen {
		return common.Address{}, malformed("%s %s must be %d bytes, got %d", op, name, addressLen, len(b))
	}
	return common.BytesToAddress(b), nil
}

func opOfMethod(method string) (op Op, coSigned bool, ok bool) {
	for o, name := range opMethods1Sig {
		if name == method {
			return o, false, true
		}
	}
	for o, name := range opMethodsCoSigned {
		if name == method {
			return o, true, true
		}
	}
	return 0, false, false
}

func pack(method string, args ...any) ([]byte, error) {
	m := web3Contract.Methods[method]
	data, err := m.Inputs.Pack(args...)
	if err != nil {
		return nil, err
	}
	return append(bytes.Clone(m.ID), data...), nil
}

type abiValues struct {
	m   map[string]any
	err error
}

func unpack(method string, data []byte) (*abiValues, error) {
	m := web3Contract.Methods[method]
	if len(data) < 4 || !bytes.Equal(m.ID, data[:4]) {
		return nil, fmt.Errorf("%w: not a %s call", ErrWeb3Decode, method)
	}
	v := &abiValues{m: map[string]any{}}
	if err := m.Inputs.UnpackIntoMap(v.m, data[4:]); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrWeb3Decode, err)
	}
	return v, nil
}

func get[T any](v *abiValues, name string) T {
	x, ok := v.m[name].(T)
	if !ok && v.err == nil {
		v.err = fmt.Errorf("%w: field %s", ErrWeb3Decode, name)
	}
	return x
}

func (v *abiValues) u64(name string) uint64    { return get[uint64](v, name) }
func (v *abiValues) u32(name string) uint32    { return get[uint32](v, name) }
func (v *abiValues) bool(name string) bool     { return get[bool](v, name) }
func (v *abiValues) string(name string) string { return get[string](v, name) }
func (v *abiValues) bytes(name string) []byte  { return bytes.Clone(get[[]byte](v, name)) }
func (v *abiValues) bytes32(name string) []byte {
	b := get[[32]byte](v, name)
	return b[:]
}
func (v *abiValues) addr(name string) []byte {
	a := get[common.Address](v, name)
	return a.Bytes()
}
