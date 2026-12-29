// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"bytes"
	"crypto/sha512"
	"fmt"
	"math"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// BindScope holds the IIP-65 §3 structural scope facts read from staking state.
// Prior to max(QSBHeight, QConGuardHeight), both SelfStake and Endorsed must be
// false. From max(QSBHeight, QConGuardHeight), a non-candidate-owned bucket
// carrying an active endorsement is permitted so the endorser can bind a
// BucketGuard (caller sets Endorsed = false when that scoped exception holds).
type BindScope struct {
	SelfStake bool
	Endorsed  bool
}

// AuthorizeBind runs IIP-65 §5 execution steps 4–7 and returns the new Guard
// record to persist. No state is mutated here.
func AuthorizeBind(p Params, d Domain, owner address.Address, scope BindScope, cur *Guard, m *BindBucketGuard, height uint64) (*Guard, error) {
	if scope.SelfStake || scope.Endorsed {
		return nil, fmt.Errorf("%w: self-stake or endorsed bucket", ErrGuardScope)
	}
	if cur.IsGuarded() {
		return nil, fmt.Errorf("%w: bucket %d is already guarded", ErrGuardScope, m.BucketIndex)
	}
	gen, nonce := cur.counters()
	if gen == math.MaxUint64 {
		return nil, fmt.Errorf("%w: generation overflow", ErrGuardMismatch)
	}
	if !p.Accepts(m.AlgID) {
		return nil, malformed("unsupported algorithm %s", AlgName(m.AlgID))
	}
	if m.hasAnyCoSignerField() {
		if !m.HasCoSigner() {
			return nil, malformed("co-signer fields must either all be empty or all be set")
		}
		if !p.Accepts(m.CoSignerAlgID) {
			return nil, malformed("unsupported co-signer algorithm %s", AlgName(m.CoSignerAlgID))
		}
		if bytes.Equal(m.CoSignerPubKey, m.PublicKey) {
			return nil, malformed("coSignerPubKey must not equal publicKey")
		}
		if m.CoSignerExpiryHeight <= height || m.CoSignerExpiryHeight-height > p.MaxCoSignerTermBlocks {
			return nil, fmt.Errorf("%w: coSignerExpiryHeight %d outside (height %d, height+%d]",
				ErrGuardMismatch, m.CoSignerExpiryHeight, height, p.MaxCoSignerTermBlocks)
		}
		commit := BindCoSignerCommit(m.CoSignerAlgID, m.CoSignerPubKey, m.CoSignerExpiryHeight)
		if err := verifyAccept(d, m.BucketIndex, gen+1, owner, m.AlgID, m.PublicKey, commit, m.AcceptSig); err != nil {
			return nil, err
		}
		if err := verifyCoAccept(d, m.BucketIndex, gen+1, owner, m.AlgID, m.PublicKey, m.CoSignerAlgID, m.CoSignerPubKey, m.CoSignerExpiryHeight, [CallHashLen]byte{}, m.CoSignerAcceptSig); err != nil {
			return nil, err
		}
		return &Guard{
			AlgID:                m.AlgID,
			PublicKey:            bytes.Clone(m.PublicKey),
			Generation:           gen + 1,
			Nonce:                nonce,
			BoundHeight:          height,
			FirstBoundHeight:     height,
			CoSignerAlgID:        m.CoSignerAlgID,
			CoSignerPubKey:       bytes.Clone(m.CoSignerPubKey),
			CoSignerExpiryHeight: m.CoSignerExpiryHeight,
		}, nil
	}

	if err := verifyAccept(d, m.BucketIndex, gen+1, owner, m.AlgID, m.PublicKey, [CallHashLen]byte{}, m.AcceptSig); err != nil {
		return nil, err
	}
	return &Guard{
		AlgID:            m.AlgID,
		PublicKey:        bytes.Clone(m.PublicKey),
		Generation:       gen + 1,
		Nonce:            nonce,
		BoundHeight:      height,
		FirstBoundHeight: height,
	}, nil
}

// AuthorizeMigrationToBucketGuard validates and constructs a Guard record for
// an IIP-66 MIGRATE_TO_BUCKET_GUARD handoff (IIP-65 §2): the incoming key's
// algorithm must be in p.Algs ({0x0012} under ParamsV1), rejecting unactivated
// backup algorithms (such as 0x0022 SLH-DSA-SHAKE-192s) before candidate
// protection is removed.
func AuthorizeMigrationToBucketGuard(p Params, cur *Guard, algID uint32, publicKey []byte, height uint64) (*Guard, error) {
	if cur.IsGuarded() {
		return nil, fmt.Errorf("%w: bucket is already guarded", ErrGuardScope)
	}
	if !p.Accepts(algID) || len(publicKey) != AlgPublicKeySize(algID) {
		return nil, fmt.Errorf("%w: unsupported migration algorithm %s", ErrGuardScope, AlgName(algID))
	}
	gen, nonce := cur.counters()
	if gen == math.MaxUint64 {
		return nil, fmt.Errorf("%w: generation overflow", ErrGuardMismatch)
	}
	return &Guard{
		AlgID:            algID,
		PublicKey:        bytes.Clone(publicKey),
		Generation:       gen + 1,
		Nonce:            nonce,
		BoundHeight:      height,
		FirstBoundHeight: height,
	}, nil
}

// CheckEndorserConsentEligible enforces IIP-65 §3 on IIP-66 ENDORSER_CONSENT
// handoffs: the bucket must be guarded and must NOT have an active co-signer.
func CheckEndorserConsentEligible(cur *Guard, height uint64) error {
	if !cur.IsGuarded() {
		return ErrBucketNotGuarded
	}
	if cur.IsCoSignerActive(height) {
		return fmt.Errorf("%w: active co-signer forbids unilateral ENDORSER_CONSENT", ErrGuardScope)
	}
	return nil
}

// AnchorEntry is one slot read from the in-state _anchorRing = 13 buffer (IIP-65 §4).
type AnchorEntry struct {
	RecordedHeight uint64
	Hash           [32]byte
	Exists         bool
}

// OpEnv supplies execution-context state to CheckOp (IIP-65 §9.2).
type OpEnv struct {
	// Height is BlockCtx.BlockHeight of the block being executed.
	Height uint64
	// QSBHeight is the chain's IIP-65 activation height.
	QSBHeight uint64
	// Sender is the authenticated outer sender of the action.
	Sender address.Address
	// AnchorRing reads _anchorRing[height % AnchorRingSize]. An absent slot
	// returns Exists = false, err = nil (which CheckOp maps to ErrGuardMismatch);
	// a non-nil err is a backend/IO failure and propagates unwrapped as fatal (§9.3).
	// For legacy unit tests that supply BlockHash instead, AnchorRing takes
	// precedence when non-nil.
	AnchorRing func(height uint64) (AnchorEntry, error)
	// BlockHash is an optional test convenience hook used only when AnchorRing is nil.
	BlockHash func(height uint64) ([32]byte, error)
}

// CheckOp runs IIP-65 §9.2 steps 2–4 in exact normative order:
//
//  2. bucket is guarded (ErrBucketNotGuarded);
//  3. non-empty sponsor equals Sender (ErrSponsorMismatch -> ErrUnauthorizedOperator);
//  4. generation & nonce match without overflow, max(1, QSBHeight)-1 <= anchorHeight < Height <= deadline,
//     deadline <= anchorHeight + MaxDeadlineWindow, and _anchorRing[anchorHeight % AnchorRingSize]
//     exists with recordedHeight == anchorHeight and recordedHash == anchorHash (ErrGuardMismatch).
func CheckOp(p Params, cur *Guard, op *GuardedBucketOp, env OpEnv) error {
	if !cur.IsGuarded() {
		return fmt.Errorf("%w: bucket %d", ErrBucketNotGuarded, op.BucketIndex)
	}
	if len(op.Sponsor) > 0 && (env.Sender == nil || !bytes.Equal(env.Sender.Bytes(), op.Sponsor)) {
		return fmt.Errorf("%w: op is bound to sponsor %x", ErrSponsorMismatch, op.Sponsor)
	}
	switch {
	case op.Generation != cur.Generation || op.Nonce != cur.Nonce:
		return fmt.Errorf("%w: op is for generation %d nonce %d, guard is at %d/%d",
			ErrGuardMismatch, op.Generation, op.Nonce, cur.Generation, cur.Nonce)
	case cur.Nonce == math.MaxUint64:
		return fmt.Errorf("%w: nonce overflow", ErrGuardMismatch)
	case op.advancesGeneration() && cur.Generation == math.MaxUint64:
		return fmt.Errorf("%w: generation overflow", ErrGuardMismatch)
	case op.AnchorHeight == 0:
		return fmt.Errorf("%w: anchorHeight is 0", ErrGuardMismatch)
	case env.QSBHeight > 0 && op.AnchorHeight < env.QSBHeight-1:
		return fmt.Errorf("%w: anchor %d precedes ring initialization height %d",
			ErrGuardMismatch, op.AnchorHeight, env.QSBHeight-1)
	case op.AnchorHeight >= env.Height:
		return fmt.Errorf("%w: anchor %d is not below execution height %d",
			ErrGuardMismatch, op.AnchorHeight, env.Height)
	case env.Height > op.Deadline:
		return fmt.Errorf("%w: deadline %d passed at height %d",
			ErrGuardMismatch, op.Deadline, env.Height)
	case op.Deadline-op.AnchorHeight > p.MaxDeadlineWindow:
		return fmt.Errorf("%w: deadline %d is more than %d blocks after anchor %d",
			ErrGuardMismatch, op.Deadline, p.MaxDeadlineWindow, op.AnchorHeight)
	}
	if env.AnchorRing != nil {
		entry, err := env.AnchorRing(op.AnchorHeight)
		if err != nil {
			return fmt.Errorf("failed to read anchor ring slot for block %d: %w", op.AnchorHeight, err)
		}
		if !entry.Exists || entry.RecordedHeight != op.AnchorHeight {
			return fmt.Errorf("%w: anchor block %d not in anchor ring (exists=%v, recorded=%d)",
				ErrGuardMismatch, op.AnchorHeight, entry.Exists, entry.RecordedHeight)
		}
		if !bytes.Equal(entry.Hash[:], op.AnchorHash) {
			return fmt.Errorf("%w: block %d has hash %x, op is anchored to %x",
				ErrGuardMismatch, op.AnchorHeight, entry.Hash, op.AnchorHash)
		}
		return nil
	}
	h, err := env.BlockHash(op.AnchorHeight)
	if err != nil {
		return fmt.Errorf("failed to read the hash of anchor block %d: %w", op.AnchorHeight, err)
	}
	if !bytes.Equal(h[:], op.AnchorHash) {
		return fmt.Errorf("%w: block %d has hash %x, op is anchored to %x", ErrGuardMismatch, op.AnchorHeight, h, op.AnchorHash)
	}
	return nil
}

// CheckCoSignerPreconditions enforces the Scenario 2 co-signer preconditions of
// IIP-65 §9.2 step 5 (excluding the trailing coSignerSig presence check, which
// runs after op-specific staking preconditions via CheckCoSignerSigPresence).
func CheckCoSignerPreconditions(p Params, cur *Guard, op *GuardedBucketOp, height uint64) error {
	coActive := cur.IsCoSignerActive(height)
	switch op.Op {
	case OpTransfer:
		if op.installsKey() && coActive {
			return fmt.Errorf("%w: TRANSFER with newGuard is not allowed while co-signer is active", ErrGuardScope)
		}
	case OpRotate:
		if coActive {
			return fmt.Errorf("%w: ROTATE is not allowed while co-signer is active", ErrGuardScope)
		}
	case OpSetCoSigner:
		if coActive {
			return fmt.Errorf("%w: SET_COSIGNER is not allowed while a co-signer is already active", ErrGuardScope)
		}
		if bytes.Equal(op.CoSignerPubKey, cur.PublicKey) {
			return fmt.Errorf("%w: coSignerPubKey must differ from current primary publicKey", ErrGuardScope)
		}
		if op.CoSignerExpiryHeight <= height || op.CoSignerExpiryHeight-height > p.MaxCoSignerTermBlocks {
			return fmt.Errorf("%w: coSignerExpiryHeight %d outside (height %d, height+%d]",
				ErrGuardMismatch, op.CoSignerExpiryHeight, height, p.MaxCoSignerTermBlocks)
		}
	case OpRenewCoSigner:
		if !coActive {
			return fmt.Errorf("%w: RENEW_COSIGNER requires an active co-signer", ErrGuardScope)
		}
		if op.CoSignerExpiryHeight <= cur.CoSignerExpiryHeight || op.CoSignerExpiryHeight <= height ||
			op.CoSignerExpiryHeight-height > p.MaxCoSignerTermBlocks {
			return fmt.Errorf("%w: renewed coSignerExpiryHeight %d must exceed %d and be <= %d",
				ErrGuardMismatch, op.CoSignerExpiryHeight, cur.CoSignerExpiryHeight, height+p.MaxCoSignerTermBlocks)
		}
	case OpClearCoSigner:
		if !coActive {
			return fmt.Errorf("%w: CLEAR_COSIGNER requires an active co-signer", ErrGuardScope)
		}
	}
	return nil
}

// CheckCoSignerSigPresence rejects spurious co-signer signatures when no
// co-signer is active at height (IIP-65 §9.2 step 5). Missing coSignerSig when
// a co-signer IS active fails in step 6 (VerifyOp) with ErrGuardSignature.
func CheckCoSignerSigPresence(cur *Guard, op *GuardedBucketOp, height uint64) error {
	if !cur.IsCoSignerActive(height) && len(op.CoSignerSig) > 0 {
		return fmt.Errorf("%w: unexpected coSignerSig when no co-signer is active", ErrGuardScope)
	}
	return nil
}

// CheckCandidate is the CHANGE_CANDIDATE precondition of IIP-65 §9.2 step 5.
func (m *GuardedBucketOp) CheckCandidate(resolved address.Address) error {
	if resolved == nil || !bytes.Equal(resolved.Bytes(), m.ExpectedCandidateID) {
		return ErrCandidateMismatch
	}
	return nil
}

// Grant is the authority of one verified guarded operation (IIP-65 §6, §10).
// Only VerifyOp issues a Grant.
type Grant struct {
	bucketIndex, generation, nonce uint64
	op                             Op
}

// Op returns the operation g authorizes.
func (g *Grant) Op() Op { return g.op }

// Covers reports whether g authorizes a write to bucket index whose current
// guard record is cur.
func (g *Grant) Covers(index uint64, cur *Guard) bool {
	return g != nil && cur.IsGuarded() && g.bucketIndex == index &&
		g.generation == cur.Generation && g.nonce == cur.Nonce
}

// VerifyOp runs IIP-65 §9.2 step 6 (strictly k in {1, 2} SLH-DSA verifications,
// before any state write). On success it returns the Grant authorizing step 7.
func VerifyOp(p Params, d Domain, owner address.Address, cur *Guard, op *GuardedBucketOp, height uint64) (*Grant, error) {
	if err := CheckCoSignerSigPresence(cur, op, height); err != nil {
		return nil, err
	}
	call := EncodeCall(d, owner, op)
	if err := verifyPQ(cur.AlgID, cur.PublicKey, call, []byte(CallContext), op.Sig); err != nil {
		return nil, fmt.Errorf("%w: CALL: %v", ErrGuardSignature, err)
	}
	switch {
	case cur.IsCoSignerActive(height):
		if len(op.CoSignerSig) == 0 {
			return nil, fmt.Errorf("%w: missing active co-signer signature", ErrGuardSignature)
		}
		if err := verifyPQ(cur.CoSignerAlgID, cur.CoSignerPubKey, call, []byte(CoSignContext), op.CoSignerSig); err != nil {
			return nil, fmt.Errorf("%w: COSIGN: %v", ErrGuardSignature, err)
		}
	case op.installsKey():
		ng := op.NewGuard
		if !p.Accepts(ng.AlgID) {
			return nil, malformed("unsupported algorithm %s", AlgName(ng.AlgID))
		}
		resultingOwner := owner
		if op.Op == OpTransfer {
			var err error
			if resultingOwner, err = address.FromBytes(op.NewOwner); err != nil {
				return nil, malformed("TRANSFER newOwner: %v", err)
			}
		}
		if err := verifyAccept(d, op.BucketIndex, cur.Generation+1, resultingOwner, ng.AlgID, ng.PublicKey, sha512.Sum512(call), ng.AcceptSig); err != nil {
			return nil, err
		}
	case op.Op == OpSetCoSigner:
		if !p.Accepts(op.CoSignerAlgID) {
			return nil, malformed("unsupported co-signer algorithm %s", AlgName(op.CoSignerAlgID))
		}
		if err := verifyCoAccept(d, op.BucketIndex, cur.Generation+1, owner, cur.AlgID, cur.PublicKey, op.CoSignerAlgID, op.CoSignerPubKey, op.CoSignerExpiryHeight, sha512.Sum512(call), op.CoSignerAcceptSig); err != nil {
			return nil, err
		}
	}
	return &Grant{bucketIndex: op.BucketIndex, generation: cur.Generation, nonce: cur.Nonce, op: op.Op}, nil
}

func verifyPQ(alg uint32, pubKey, msg, ctx, sig []byte) error {
	if !AlgSupported(alg) {
		return pqcrypto.ErrUnsupportedAlg
	}
	return pqcrypto.Verify(uint16(alg), pubKey, msg, ctx, sig)
}

func verifyAccept(d Domain, bucketIndex, newGeneration uint64, resultingOwner address.Address, alg uint32, publicKey []byte, callHash [CallHashLen]byte, sig []byte) error {
	if !AlgSupported(alg) || len(publicKey) != AlgPublicKeySize(alg) {
		return malformed("incoming key: invalid %s public key", AlgName(alg))
	}
	msg := EncodeAccept(d, bucketIndex, newGeneration, resultingOwner, alg, publicKey, callHash)
	if err := verifyPQ(alg, publicKey, msg, []byte(AcceptContext), sig); err != nil {
		return fmt.Errorf("%w: ACCEPT: %v", ErrGuardSignature, err)
	}
	return nil
}

func verifyCoAccept(
	d Domain,
	bucketIndex, newGeneration uint64,
	resultingOwner address.Address,
	primaryAlg uint32, primaryPublicKey []byte,
	coSignerAlg uint32, coSignerPubKey []byte,
	coSignerExpiryHeight uint64,
	callHash [CallHashLen]byte,
	sig []byte,
) error {
	if !AlgSupported(coSignerAlg) || len(coSignerPubKey) != AlgPublicKeySize(coSignerAlg) {
		return malformed("incoming co-signer key: invalid %s public key", AlgName(coSignerAlg))
	}
	msg := EncodeCoAccept(d, bucketIndex, newGeneration, resultingOwner, primaryAlg, primaryPublicKey, coSignerAlg, coSignerPubKey, coSignerExpiryHeight, callHash)
	if err := verifyPQ(coSignerAlg, coSignerPubKey, msg, []byte(CoAcceptContext), sig); err != nil {
		return fmt.Errorf("%w: CO_ACCEPT: %v", ErrGuardSignature, err)
	}
	return nil
}

// Next returns the Guard record after op has succeeded at block height
// (IIP-65 §9.4). deleted is true iff the record must be deleted together with
// the bucket (WITHDRAW). FirstBoundHeight is preserved across ROTATE,
// TRANSFER + newGuard, and all co-signer ops, and cleared to 0 on clearGuard.
// Passively expired co-signer fields are deterministically cleared on write.
func Next(cur *Guard, op *GuardedBucketOp, height uint64) (next *Guard, deleted bool) {
	if op.Op == OpWithdraw {
		return nil, true
	}
	firstBound := cur.effectiveFirstBoundHeight()
	next = &Guard{
		AlgID:            cur.AlgID,
		PublicKey:        bytes.Clone(cur.PublicKey),
		Generation:       cur.Generation,
		Nonce:            cur.Nonce + 1,
		BoundHeight:      cur.BoundHeight,
		FirstBoundHeight: firstBound,
	}
	if cur.IsCoSignerActive(height) {
		next.CoSignerAlgID = cur.CoSignerAlgID
		next.CoSignerPubKey = bytes.Clone(cur.CoSignerPubKey)
		next.CoSignerExpiryHeight = cur.CoSignerExpiryHeight
	}
	switch {
	case op.installsKey():
		next.AlgID = op.NewGuard.AlgID
		next.PublicKey = bytes.Clone(op.NewGuard.PublicKey)
		next.Generation++
		next.BoundHeight = height
		next.CoSignerAlgID, next.CoSignerPubKey, next.CoSignerExpiryHeight = 0, nil, 0
	case op.ClearGuard:
		next.AlgID, next.PublicKey = 0, nil
		next.Generation++
		next.BoundHeight = height
		next.FirstBoundHeight = 0
		next.CoSignerAlgID, next.CoSignerPubKey, next.CoSignerExpiryHeight = 0, nil, 0
	case op.Op == OpSetCoSigner:
		next.Generation++
		next.BoundHeight = height
		next.CoSignerAlgID = op.CoSignerAlgID
		next.CoSignerPubKey = bytes.Clone(op.CoSignerPubKey)
		next.CoSignerExpiryHeight = op.CoSignerExpiryHeight
	case op.Op == OpRenewCoSigner:
		next.CoSignerExpiryHeight = op.CoSignerExpiryHeight
	case op.Op == OpClearCoSigner:
		next.Generation++
		next.BoundHeight = height
		next.CoSignerAlgID, next.CoSignerPubKey, next.CoSignerExpiryHeight = 0, nil, 0
	}
	return next, false
}

// RejectIfGuarded returns ErrBucketGuarded when g actively guards its bucket
// (IIP-65 §10).
func RejectIfGuarded(g *Guard) error {
	if g.IsGuarded() {
		return ErrBucketGuarded
	}
	return nil
}
