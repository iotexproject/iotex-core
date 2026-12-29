// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"bytes"
	"unicode/utf8"
)

const addressLen = 20

var zeroAddress [addressLen]byte

// Validate performs the stateless checks of BindBucketGuard (IIP-65 §5).
// Errors wrap ErrMalformed.
func (m *BindBucketGuard) Validate(p Params) error {
	if err := validateKey(p, m.AlgID, m.PublicKey, m.AcceptSig); err != nil {
		return err
	}
	if !m.hasAnyCoSignerField() {
		if size := m.CanonicalSize(); size > p.MaxBindSize {
			return malformed("canonical size %d exceeds %d", size, p.MaxBindSize)
		}
		return nil
	}
	// Scenario 2: all four co-signer fields 5–8 must be present together.
	if m.CoSignerAlgID == 0 || len(m.CoSignerPubKey) == 0 || m.CoSignerExpiryHeight == 0 || len(m.CoSignerAcceptSig) == 0 {
		return malformed("co-signer fields must either all be empty or all be set")
	}
	if err := validateKey(p, m.CoSignerAlgID, m.CoSignerPubKey, m.CoSignerAcceptSig); err != nil {
		return err
	}
	if bytes.Equal(m.CoSignerPubKey, m.PublicKey) {
		return malformed("coSignerPubKey must not equal publicKey")
	}
	if size := m.CanonicalSize(); size > p.MaxBind2SigSize {
		return malformed("canonical size %d exceeds %d", size, p.MaxBind2SigSize)
	}
	return nil
}

// Validate performs the stateless checks of GuardedBucketOp under standalone
// IIP-65 (prior to IIP-66 QConGuardHeight, so endorsement ops 7–9 are rejected).
func (m *GuardedBucketOp) Validate(p Params) error {
	return m.ValidateForFork(p, false)
}

// ValidateForFork performs the stateless checks of GuardedBucketOp (IIP-65
// §9.1). allowEndorsementOps is true iff height >= max(QSBHeight, QConGuardHeight).
func (m *GuardedBucketOp) ValidateForFork(p Params, allowEndorsementOps bool) error {
	if m.Deadline == 0 {
		return malformed("deadline must be > 0")
	}
	if err := m.validateAnchor(p); err != nil {
		return err
	}
	if !p.acceptsSigSize(len(m.Sig)) {
		return malformed("CALL signature has invalid size %d", len(m.Sig))
	}
	if len(m.Sponsor) != 0 {
		if err := checkAccount("sponsor", m.Sponsor); err != nil {
			return err
		}
	}
	if !utf8.ValidString(m.CandidateName) {
		return malformed("candidateName is not valid UTF-8")
	}
	if err := m.validateFields(p, allowEndorsementOps); err != nil {
		return err
	}
	limit := p.MaxOpSize
	if m.Verifications() == 2 {
		limit = p.MaxOp2SigSize
	}
	if size := m.CanonicalSize(); size > limit {
		return malformed("canonical size %d exceeds %d", size, limit)
	}
	return nil
}

func (m *GuardedBucketOp) validateAnchor(p Params) error {
	switch {
	case m.AnchorHeight == 0:
		return malformed("anchorHeight must be > 0")
	case len(m.AnchorHash) != AnchorHashLen:
		return malformed("anchorHash must be %d bytes, got %d", AnchorHashLen, len(m.AnchorHash))
	case m.AnchorHeight > m.Deadline:
		return malformed("anchorHeight %d is after deadline %d", m.AnchorHeight, m.Deadline)
	case m.Deadline-m.AnchorHeight > p.MaxDeadlineWindow:
		return malformed("deadline %d is more than %d blocks after anchorHeight %d", m.Deadline, p.MaxDeadlineWindow, m.AnchorHeight)
	}
	return nil
}

type fieldSet struct {
	recipient, newOwner, candidate, newGuard, clearGuard, restake bool
	allowOptionalCoSig, requireCoSig                              bool
	setCoSigner, renewCoSigner                                    bool
}

func (m *GuardedBucketOp) validateFields(p Params, allowEndorsementOps bool) error {
	var want fieldSet
	switch m.Op {
	case OpUnstake:
		want.allowOptionalCoSig = true
	case OpWithdraw:
		want.recipient = true
		want.allowOptionalCoSig = true
	case OpTransfer:
		want.newOwner = true
		if m.installsKey() == m.ClearGuard {
			return malformed("TRANSFER requires exactly one of newGuard or clearGuard")
		}
		want.newGuard, want.clearGuard = m.installsKey(), m.ClearGuard
		// TRANSFER + clearGuard permits coSignerSig; TRANSFER + newGuard forbids it (strict <= 2 sigs).
		want.allowOptionalCoSig = m.ClearGuard
	case OpChangeCandidate:
		want.candidate = true
		want.allowOptionalCoSig = true
	case OpRestake:
		want.restake = true
		want.allowOptionalCoSig = true
	case OpRotate:
		want.newGuard = true
	case OpIntentToRevoke, OpRevoke, OpEndorse:
		if !allowEndorsementOps {
			return malformed("endorsement op %s is disabled before QConGuardHeight", m.Op)
		}
		want.allowOptionalCoSig = true
	case OpSetCoSigner:
		want.setCoSigner = true
	case OpRenewCoSigner:
		want.renewCoSigner = true
		want.requireCoSig = true
	case OpClearCoSigner:
		want.requireCoSig = true
	default:
		return malformed("unknown op %d", uint32(m.Op))
	}

	if err := checkAddr(m.Op, "recipient", m.Recipient, want.recipient); err != nil {
		return err
	}
	if err := checkAddr(m.Op, "newOwner", m.NewOwner, want.newOwner); err != nil {
		return err
	}
	if want.recipient {
		if err := checkAccount("recipient", m.Recipient); err != nil {
			return err
		}
	}
	if want.newOwner {
		if err := checkAccount("newOwner", m.NewOwner); err != nil {
			return err
		}
	}
	if err := checkAddr(m.Op, "expectedCandidateID", m.ExpectedCandidateID, want.candidate); err != nil {
		return err
	}
	if want.candidate != (m.CandidateName != "") {
		return unexpected(m.Op, "candidateName", want.candidate)
	}
	if !want.restake && (m.Duration != 0 || m.AutoStake) {
		return unexpected(m.Op, "duration/autoStake", false)
	}
	if want.newGuard != m.installsKey() {
		return unexpected(m.Op, "newGuard", want.newGuard)
	}
	if want.clearGuard != m.ClearGuard {
		return unexpected(m.Op, "clearGuard", want.clearGuard)
	}
	if m.installsKey() {
		if err := validateKey(p, m.NewGuard.AlgID, m.NewGuard.PublicKey, m.NewGuard.AcceptSig); err != nil {
			return err
		}
	}

	// Scenario 2 fields 18–22 (IIP-65 §9.1):
	switch {
	case want.requireCoSig:
		if !p.acceptsSigSize(len(m.CoSignerSig)) {
			return malformed("%s coSignerSig has invalid size %d", m.Op, len(m.CoSignerSig))
		}
	case want.allowOptionalCoSig:
		if len(m.CoSignerSig) != 0 && !p.acceptsSigSize(len(m.CoSignerSig)) {
			return malformed("%s coSignerSig has invalid size %d", m.Op, len(m.CoSignerSig))
		}
	default:
		if len(m.CoSignerSig) != 0 {
			return unexpected(m.Op, "coSignerSig", false)
		}
	}

	switch {
	case want.setCoSigner:
		if err := validateKey(p, m.CoSignerAlgID, m.CoSignerPubKey, m.CoSignerAcceptSig); err != nil {
			return err
		}
		if m.CoSignerExpiryHeight == 0 {
			return malformed("SET_COSIGNER coSignerExpiryHeight must be > 0")
		}
	case want.renewCoSigner:
		if m.CoSignerExpiryHeight == 0 {
			return malformed("RENEW_COSIGNER coSignerExpiryHeight must be > 0")
		}
		if m.CoSignerAlgID != 0 || len(m.CoSignerPubKey) != 0 || len(m.CoSignerAcceptSig) != 0 {
			return unexpected(m.Op, "coSignerAlgID/coSignerPubKey/coSignerAcceptSig", false)
		}
	default:
		if m.CoSignerAlgID != 0 || len(m.CoSignerPubKey) != 0 || m.CoSignerExpiryHeight != 0 || len(m.CoSignerAcceptSig) != 0 {
			return unexpected(m.Op, "co-signer parameter fields", false)
		}
	}
	return nil
}

func checkAddr(op Op, name string, v []byte, required bool) error {
	switch {
	case required && len(v) != addressLen:
		return malformed("%s %s must be %d bytes, got %d", op, name, addressLen, len(v))
	case !required && len(v) != 0:
		return unexpected(op, name, false)
	}
	return nil
}

func checkAccount(name string, v []byte) error {
	if len(v) != addressLen {
		return malformed("%s must be %d bytes, got %d", name, addressLen, len(v))
	}
	if bytes.Equal(v, zeroAddress[:]) {
		return malformed("%s must not be the zero address", name)
	}
	return nil
}

func validateKey(p Params, alg uint32, pub, sig []byte) error {
	if !p.Accepts(alg) {
		return malformed("unsupported algorithm %s", AlgName(alg))
	}
	if want := AlgPublicKeySize(alg); len(pub) != want {
		return malformed("%s public key must be %d bytes, got %d", AlgName(alg), want, len(pub))
	}
	if want := AlgSignatureSize(alg); len(sig) != want {
		return malformed("%s signature must be %d bytes, got %d", AlgName(alg), want, len(sig))
	}
	return nil
}
