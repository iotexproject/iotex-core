// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"context"
	"strings"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

// FrameTxAdmissionMode selects the node-local admission, relay, and local
// block-building policy for EIP-8141 Type 0x06 FrameTxs. It is purely
// node-local policy and never affects consensus block validation.
type FrameTxAdmissionMode string

const (
	// FrameTxAdmissionModeAll accepts any FrameTx satisfying standard
	// admission rules (default).
	FrameTxAdmissionModeAll FrameTxAdmissionMode = "all"
	// FrameTxAdmissionModeOfficial accepts only self-paid FrameTxs whose
	// executed VERIFY code matches the canonical IoTeXPQAccount runtime code
	// (including EIP-7702 0xef0100 and EIP-7851 0xef0101 delegations, direct
	// IoTeXPQAccount deployments, and atomic codeless-EOA SET_DELEGATE +
	// initialization upgrades to an official IoTeXPQAccount).
	FrameTxAdmissionModeOfficial FrameTxAdmissionMode = "official"
	// FrameTxAdmissionModeOff disables FrameTx admission, relay, and local
	// block production on this node.
	FrameTxAdmissionModeOff FrameTxAdmissionMode = "off"
)

var (
	canonicalProofVerifierAddr = common.HexToAddress(pq.PQProofVerifierAdapterAddr)
	canonicalFrameOpsAddr      = common.HexToAddress(pq.EIP8141FrameOpsAddr)
	officialAccountInitMethods = buildOfficialAccountInitMethods()
)

type officialInitMethodSpec struct {
	selector   [4]byte
	minDataLen int // 4-byte selector + 32-byte ABI head word per argument
}

func buildOfficialAccountInitMethods() []officialInitMethodSpec {
	accountABI := pq.IoTeXPQAccountABI()
	names := []string{
		"initializeSingle",
		"initializeHybrid",
		"initializeSingleAndLock",
		"initializeHybridAndLock",
	}
	specs := make([]officialInitMethodSpec, 0, len(names))
	for _, name := range names {
		method, ok := accountABI.Methods[name]
		if !ok || len(method.ID) != 4 {
			panic("evm: missing official IoTeXPQAccount init method " + name)
		}
		var sel [4]byte
		copy(sel[:], method.ID)
		specs = append(specs, officialInitMethodSpec{
			selector:   sel,
			minDataLen: 4 + len(method.Inputs)*32,
		})
	}
	return specs
}

func isOfficialAccountInitCall(data []byte) bool {
	if len(data) <= 4 {
		return false
	}
	for _, spec := range officialAccountInitMethods {
		if bytes.Equal(data[:4], spec.selector[:]) {
			return len(data) >= spec.minDataLen
		}
	}
	return false
}

// ParseFrameTxAdmissionMode normalizes and validates a configured
// frameTxAdmissionMode string. An empty value defaults to "all".
func ParseFrameTxAdmissionMode(raw string) (FrameTxAdmissionMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(FrameTxAdmissionModeAll):
		return FrameTxAdmissionModeAll, nil
	case string(FrameTxAdmissionModeOfficial):
		return FrameTxAdmissionModeOfficial, nil
	case string(FrameTxAdmissionModeOff):
		return FrameTxAdmissionModeOff, nil
	case "false":
		return "", errors.Errorf(
			"invalid frameTxAdmissionMode %q: must be one of %q, %q, or %q (quote \"off\" in YAML to avoid YAML 1.1 boolean parsing)",
			raw,
			FrameTxAdmissionModeAll,
			FrameTxAdmissionModeOfficial,
			FrameTxAdmissionModeOff,
		)
	default:
		return "", errors.Errorf(
			"invalid frameTxAdmissionMode %q: must be one of %q, %q, or %q",
			raw,
			FrameTxAdmissionModeAll,
			FrameTxAdmissionModeOfficial,
			FrameTxAdmissionModeOff,
		)
	}
}

func normalizeFrameTxAdmissionMode(mode FrameTxAdmissionMode) (FrameTxAdmissionMode, error) {
	if mode == "" {
		return FrameTxAdmissionModeAll, nil
	}
	return ParseFrameTxAdmissionMode(string(mode))
}

// CheckFrameTxAdmissionPolicyStatic checks the stateless, pre-state portion of
// the node-local FrameTx admission policy. It never reads state or runs EVM.
func CheckFrameTxAdmissionPolicyStatic(mode FrameTxAdmissionMode, ftx *types.FrameTx) error {
	normalized, err := normalizeFrameTxAdmissionMode(mode)
	if err != nil {
		return errors.Wrap(action.ErrFrameTxPolicyRejected, err.Error())
	}
	switch normalized {
	case FrameTxAdmissionModeAll:
		return nil
	case FrameTxAdmissionModeOff:
		return action.ErrFrameTxAdmissionDisabled
	case FrameTxAdmissionModeOfficial:
		return checkOfficialFrameTxStatic(ftx)
	default:
		return errors.Wrapf(action.ErrFrameTxPolicyRejected, "unsupported frameTxAdmissionMode %q", mode)
	}
}

func checkOfficialFrameTxStatic(ftx *types.FrameTx) error {
	if ftx == nil || len(ftx.Frames) == 0 {
		return errors.Wrap(action.ErrFrameTxPolicyRejected, "empty frame transaction")
	}
	var (
		verifyCount   int
		approvedScope uint64
		seenBody      bool
	)
	for i := range ftx.Frames {
		frame := &ftx.Frames[i]
		target := frame.ResolvedTarget(ftx.Sender)
		switch frame.Mode {
		case types.ModeProof:
			if seenBody {
				return errors.Wrapf(action.ErrFrameTxPolicyRejected, "PROOF frame %d after body frame", i)
			}
		case types.ModeVerify:
			if seenBody {
				return errors.Wrapf(action.ErrFrameTxPolicyRejected, "VERIFY frame %d after body frame", i)
			}
			if target != ftx.Sender {
				return errors.Wrapf(action.ErrFrameTxPolicyRejected, "VERIFY frame %d targets non-sender %s", i, target.Hex())
			}
			verifyCount++
			approvedScope |= frame.Flags & types.ApproveScopeMask
		default:
			seenBody = true
		}
		if frame.Flags&types.ApprovePayment != 0 && target != ftx.Sender {
			return errors.Wrapf(action.ErrFrameTxPolicyRejected, "frame %d approves payment for non-sender %s", i, target.Hex())
		}
	}
	if verifyCount == 0 {
		return errors.Wrap(action.ErrFrameTxPolicyRejected, "official mode requires at least one sender VERIFY frame")
	}
	if approvedScope&types.ApproveExecutionAndPayment != types.ApproveExecutionAndPayment {
		return errors.Wrap(action.ErrFrameTxPolicyRejected, "official mode requires self-paid sender VERIFY approval for execution and payment")
	}
	return nil
}

// CheckFrameTxAdmissionPolicy enforces the node-local FrameTx admission policy
// against live state sr without executing EVM. Used consistently across
// actpool admission, gossip validation, and local block production.
func CheckFrameTxAdmissionPolicy(
	ctx context.Context,
	mode FrameTxAdmissionMode,
	sr protocol.StateReader,
	selp *action.SealedEnvelope,
) error {
	if selp == nil || selp.TxType() != action.FrameTxType {
		return nil
	}
	normalized, err := normalizeFrameTxAdmissionMode(mode)
	if err != nil {
		return errors.Wrap(action.ErrFrameTxPolicyRejected, err.Error())
	}
	switch normalized {
	case FrameTxAdmissionModeAll:
		return nil
	case FrameTxAdmissionModeOff:
		return action.ErrFrameTxAdmissionDisabled
	case FrameTxAdmissionModeOfficial:
	default:
		return errors.Wrapf(action.ErrFrameTxPolicyRejected, "unsupported frameTxAdmissionMode %q", mode)
	}

	ethTx, err := selp.ToEthTx()
	if err != nil {
		return errors.Wrap(action.ErrFrameTxPolicyRejected, err.Error())
	}
	ftx, ok := ethTx.FrameTxData()
	if !ok {
		return errors.Wrap(action.ErrFrameTxPolicyRejected, "envelope does not contain a frame transaction")
	}
	if err := checkOfficialFrameTxStatic(ftx); err != nil {
		return err
	}
	if sr == nil {
		return errors.Wrap(action.ErrFrameTxPolicyRejected, "missing state reader for official FrameTx policy check")
	}

	// On Erigon dryrun working sets, code lives in the Erigon IntraBlockState
	// rather than the MPT CodeKVNameSpace.
	if erigonSR, ok := sr.(interface {
		Erigon() (*erigonstate.IntraBlockState, bool)
	}); ok {
		if intra, dryrun := erigonSR.Erigon(); intra != nil && dryrun {
			return checkOfficialFrameTxPolicyWithReader(
				ftx,
				func(addr common.Address) []byte {
					return intra.GetCode(libcommon.Address(addr))
				},
				func(addr common.Address) common.Hash {
					return common.Hash(intra.GetCodeHash(libcommon.Address(addr)))
				},
				intra.Error,
			)
		}
	}

	var readErr error
	readAccount := func(addr common.Address) (*state.Account, bool) {
		if readErr != nil {
			return nil, false
		}
		pkHash := hash.BytesToHash160(addr.Bytes())
		acc := &state.Account{}
		if _, err := sr.State(acc, protocol.LegacyKeyOption(pkHash)); err != nil {
			if errors.Is(err, state.ErrStateNotExist) {
				return nil, false
			}
			readErr = errors.Wrapf(action.ErrFrameTxStateChanged, "read FrameTx policy account %s: %v", addr.Hex(), err)
			return nil, false
		}
		if len(acc.CodeHash) == 0 || bytes.Equal(acc.CodeHash, types.EmptyCodeHash.Bytes()) {
			return nil, false
		}
		return acc, true
	}
	getCodeHash := func(addr common.Address) common.Hash {
		acc, ok := readAccount(addr)
		if !ok {
			return common.Hash{}
		}
		return common.BytesToHash(acc.CodeHash)
	}
	getCode := func(addr common.Address) []byte {
		acc, ok := readAccount(addr)
		if !ok {
			return nil
		}
		var code protocol.SerializableBytes
		if _, err := sr.State(&code, protocol.NamespaceOption(state.CodeKVNameSpace), protocol.KeyOption(acc.CodeHash[:])); err != nil {
			if !errors.Is(err, state.ErrStateNotExist) {
				readErr = errors.Wrapf(action.ErrFrameTxStateChanged, "read FrameTx policy code for %s: %v", addr.Hex(), err)
			}
			return nil
		}
		return code[:]
	}
	return checkOfficialFrameTxPolicyWithReader(ftx, getCode, getCodeHash, func() error { return readErr })
}

func isAnyDelegationCode(code []byte) bool {
	_, ok := types.ParseDelegationForFork(code, true)
	return ok
}

func checkOfficialFrameTxPolicyWithReader(
	ftx *types.FrameTx,
	getCode func(common.Address) []byte,
	getCodeHash func(common.Address) common.Hash,
	checkErr func() error,
) error {
	if err := checkOfficialFrameTxStatic(ftx); err != nil {
		return err
	}
	stateErr := func() error {
		if checkErr == nil {
			return nil
		}
		if err := checkErr(); err != nil {
			if errors.Is(err, action.ErrFrameTxStateChanged) {
				return err
			}
			return errors.Wrapf(action.ErrFrameTxStateChanged, "read FrameTx policy state: %v", err)
		}
		return nil
	}

	verifyOfficialDeps := func(pvAddr, foAddr common.Address) (bool, error) {
		pvHash := getCodeHash(pvAddr)
		if err := stateErr(); err != nil {
			return false, err
		}
		if pvHash != pq.ExpectedProofVerifierCodeHash {
			return false, nil
		}
		foHash := getCodeHash(foAddr)
		if err := stateErr(); err != nil {
			return false, err
		}
		if foHash != pq.ExpectedFrameOpsCodeHash {
			return false, nil
		}
		return true, nil
	}

	verifyOfficialAccountTarget := func(target common.Address) (bool, error) {
		targetHash := getCodeHash(target)
		if err := stateErr(); err != nil {
			return false, err
		}
		if targetHash == (common.Hash{}) || targetHash == types.EmptyCodeHash {
			return false, nil
		}
		// Fast path for the canonical Arachnid IoTeXPQAccount singleton.
		if targetHash == pq.CanonicalIoTeXPQAccountSingletonCodeHash {
			return verifyOfficialDeps(canonicalProofVerifierAddr, canonicalFrameOpsAddr)
		}
		code := getCode(target)
		if err := stateErr(); err != nil {
			return false, err
		}
		if len(code) == 0 || isAnyDelegationCode(code) {
			return false, nil
		}
		pvAddr, foAddr, ok := pq.MatchIoTeXPQAccountRuntimeCode(code)
		if !ok {
			return false, nil
		}
		return verifyOfficialDeps(pvAddr, foAddr)
	}

	senderCode := getCode(ftx.Sender)
	if err := stateErr(); err != nil {
		return err
	}

	// Codeless EOA: reject general FrameTxs, permitting only an atomic self-paid
	// EIP-7851 SET_DELEGATE + IoTeXPQAccount initialization upgrade whose
	// delegate target is an official IoTeXPQAccount (verified via protocol
	// 0x81a1 + default EOA VERIFY code, executing no user EVM bytecode during
	// VERIFY).
	if len(senderCode) == 0 {
		delegate, ok := extractOfficialSetDelegateUpgradeTarget(ftx)
		if !ok {
			return errors.Wrapf(action.ErrFrameTxPolicyRejected, "sender %s has no code", ftx.Sender.Hex())
		}
		validTarget, err := verifyOfficialAccountTarget(delegate)
		if err != nil {
			return err
		}
		if !validTarget {
			return errors.Wrapf(action.ErrFrameTxPolicyRejected, "SET_DELEGATE target %s is not an official IoTeXPQAccount", delegate.Hex())
		}
		return nil
	}

	// Delegated account (EIP-7702 0xef0100 or EIP-7851 0xef0101): resolve one
	// delegation hop and verify the implementation contract matches official
	// IoTeXPQAccount runtime code (and is not itself delegated).
	if implAddr, delegated := types.ParseDelegationForFork(senderCode, true); delegated {
		if implAddr == (common.Address{}) || implAddr == ftx.Sender {
			return errors.Wrapf(action.ErrFrameTxPolicyRejected, "sender %s delegates to invalid target %s", ftx.Sender.Hex(), implAddr.Hex())
		}
		validImpl, err := verifyOfficialAccountTarget(implAddr)
		if err != nil {
			return err
		}
		if !validImpl {
			return errors.Wrapf(action.ErrFrameTxPolicyRejected, "delegated implementation %s for sender %s is not an official IoTeXPQAccount", implAddr.Hex(), ftx.Sender.Hex())
		}
	} else {
		// Direct contract account: verify the sender's own runtime code matches
		// official IoTeXPQAccount runtime code.
		validDirect, err := verifyOfficialAccountTarget(ftx.Sender)
		if err != nil {
			return err
		}
		if !validDirect {
			return errors.Wrapf(action.ErrFrameTxPolicyRejected, "sender %s code is not an official IoTeXPQAccount", ftx.Sender.Hex())
		}
	}

	// Ensure PROOF frames only target protocol 0x81a1 or canonical
	// PQProofVerifierAdapter even on local block-production rechecks.
	for i := range ftx.Frames {
		if ftx.Frames[i].Mode != types.ModeProof {
			continue
		}
		target := ftx.Frames[i].ResolvedTarget(ftx.Sender)
		allowed := types.IsLowFloorProofTarget(target, getCodeHash)
		if err := stateErr(); err != nil {
			return err
		}
		if !allowed {
			return errors.Wrapf(action.ErrFrameTxPolicyRejected, "PROOF frame %d target %s is not an official verifier", i, target.Hex())
		}
	}
	return nil
}

// extractOfficialSetDelegateUpgradeTarget recognizes a self-paid codeless-EOA
// atomic EIP-7851 upgrade FrameTx (IIP-64 §4.2, §5.1):
//   - At least one ModeProof frame, and every ModeProof targets 0x81a1 (secp256k1).
//   - Every ModeVerify frame has empty data (protocol default EOA verification).
//   - All body frames form a single EIP-8141 atomic batch (AtomicBatchFlag on
//     every body frame except the final frame, whose Flags must be 0), with at
//     least two body frames.
//   - The first body frame is ModeSender targeting ftx.Sender with zero value
//     and FrameTxSetDelegateSelector || delegate20 (24 bytes), where delegate20
//     is non-zero and distinct from ftx.Sender.
//   - At least one subsequent ModeSender frame in the same atomic batch targets
//     ftx.Sender with zero value and calls one of IoTeXPQAccount's self-callable
//     initialization entry points (initializeSingle, initializeHybrid,
//     initializeSingleAndLock, or initializeHybridAndLock) with ABI arguments so
//     any initialization failure rolls back SET_DELEGATE atomically.
func extractOfficialSetDelegateUpgradeTarget(ftx *types.FrameTx) (common.Address, bool) {
	proofCount := 0
	prefixEnd := 0
	for i := range ftx.Frames {
		f := &ftx.Frames[i]
		switch f.Mode {
		case types.ModeProof:
			if f.ResolvedTarget(ftx.Sender) != params.Secp256k1VerifierAddress {
				return common.Address{}, false
			}
			proofCount++
			prefixEnd = i + 1
		case types.ModeVerify:
			if len(f.Data) != 0 {
				return common.Address{}, false
			}
			prefixEnd = i + 1
		default:
			goto checkBody
		}
	}
checkBody:
	if proofCount == 0 || prefixEnd+1 >= len(ftx.Frames) {
		return common.Address{}, false
	}
	firstBody := &ftx.Frames[prefixEnd]
	if firstBody.Mode != types.ModeSender ||
		firstBody.Flags != types.AtomicBatchFlag ||
		firstBody.ResolvedTarget(ftx.Sender) != ftx.Sender ||
		(firstBody.Value != nil && !firstBody.Value.IsZero()) ||
		len(firstBody.Data) != types.FrameTxSetDelegateDataLength ||
		!bytes.HasPrefix(firstBody.Data, types.FrameTxSetDelegateSelector) {
		return common.Address{}, false
	}
	delegate := common.BytesToAddress(firstBody.Data[len(types.FrameTxSetDelegateSelector):])
	if delegate == (common.Address{}) || delegate == ftx.Sender {
		return common.Address{}, false
	}

	lastIdx := len(ftx.Frames) - 1
	hasOfficialInit := false
	for i := prefixEnd + 1; i <= lastIdx; i++ {
		f := &ftx.Frames[i]
		if f.Mode != types.ModeSender && f.Mode != types.ModeDefault {
			return common.Address{}, false
		}
		if i < lastIdx {
			if f.Flags != types.AtomicBatchFlag {
				return common.Address{}, false
			}
		} else if f.Flags != 0 {
			return common.Address{}, false
		}
		if f.Mode == types.ModeSender &&
			f.ResolvedTarget(ftx.Sender) == ftx.Sender &&
			(f.Value == nil || f.Value.IsZero()) &&
			isOfficialAccountInitCall(f.Data) {
			hasOfficialInit = true
		}
	}
	if !hasOfficialInit {
		return common.Address{}, false
	}
	return delegate, true
}
