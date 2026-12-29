// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// FIPS 205 signing contexts, one per message role (IIP-65 §7). FIPS 205
// prepends 0x00 || uint8(len(ctx)) || ctx, so length-delimited contexts alone
// separate CALL, ACCEPT, COSIGN and CO_ACCEPT.
const (
	// CallContext is signed by the current primary guard key over CALL.
	CallContext = "IoTeX-PQ-Bucket-Call-v1"
	// AcceptContext is signed by an incoming primary guard key over ACCEPT.
	AcceptContext = "IoTeX-PQ-Bucket-Accept-v1"
	// CoSignContext is signed by an active co-signer key over CALL.
	CoSignContext = "IoTeX-PQ-Bucket-CoSign-v1"
	// CoAcceptContext is signed by an incoming co-signer key over CO_ACCEPT.
	CoAcceptContext = "IoTeX-PQ-Bucket-CoAccept-v1"
)

// AnchorHashLen is the size in bytes of GuardedBucketOp.AnchorHash.
const AnchorHashLen = 32

// Domain identifies one chain instance in every transcript (IIP-65 §7).
type Domain [32]byte

// NewDomain returns SHA-256("IoTeX-PQ-Bucket-Domain-v1" || uint32_be(chainID)
// || genesisHash). chainID is the native chain ID (Mainnet 1, Testnet 2,
// BunkerNet 3), never the EVM network ID; genesisHash is the network's
// canonical genesis block hash.
func NewDomain(chainID uint32, genesisHash [32]byte) Domain {
	b := make([]byte, 0, len("IoTeX-PQ-Bucket-Domain-v1")+4+32)
	b = append(b, "IoTeX-PQ-Bucket-Domain-v1"...)
	b = binary.BigEndian.AppendUint32(b, chainID)
	b = append(b, genesisHash[:]...)
	return sha256.Sum256(b)
}

// Op is a guarded operation tag (IIP-65 §6). Unknown tags are invalid.
type Op uint32

// Guarded operations (IIP-65 §6).
const (
	OpUnstake         Op = 1
	OpWithdraw        Op = 2
	OpTransfer        Op = 3
	OpChangeCandidate Op = 4
	OpRestake         Op = 5
	OpRotate          Op = 6
	// Guarded endorsement operations (active iff height >= max(QSBHeight, QConGuardHeight)).
	OpIntentToRevoke Op = 7
	OpRevoke         Op = 8
	OpEndorse        Op = 9
	// Scenario 2 expiring 2-of-2 co-signer lifecycle operations (height >= QSBHeight).
	OpSetCoSigner   Op = 10
	OpRenewCoSigner Op = 11
	OpClearCoSigner Op = 12
)

// String returns the normative IIP-65 operation name.
func (o Op) String() string {
	switch o {
	case OpUnstake:
		return "UNSTAKE"
	case OpWithdraw:
		return "WITHDRAW"
	case OpTransfer:
		return "TRANSFER"
	case OpChangeCandidate:
		return "CHANGE_CANDIDATE"
	case OpRestake:
		return "RESTAKE"
	case OpRotate:
		return "ROTATE"
	case OpIntentToRevoke:
		return "INTENT_TO_REVOKE"
	case OpRevoke:
		return "REVOKE"
	case OpEndorse:
		return "ENDORSE"
	case OpSetCoSigner:
		return "SET_COSIGNER"
	case OpRenewCoSigner:
		return "RENEW_COSIGNER"
	case OpClearCoSigner:
		return "CLEAR_COSIGNER"
	default:
		return fmt.Sprintf("OP_%d", uint32(o))
	}
}

// IsEndorsementOp reports whether o is one of the IIP-66 coordinated guarded
// endorsement operations (7 = INTENT_TO_REVOKE, 8 = REVOKE, 9 = ENDORSE).
func (o Op) IsEndorsementOp() bool {
	return o == OpIntentToRevoke || o == OpRevoke || o == OpEndorse
}

// NewGuard is the incoming primary guard key carried by TRANSFER (without
// ClearGuard) and ROTATE.
type NewGuard struct {
	AlgID     uint32
	PublicKey []byte
	AcceptSig []byte
}

// BindBucketGuard attaches a primary guard key (and optionally an expiring
// Scenario 2 co-signer key) to an eligible native bucket (IIP-65 §5).
type BindBucketGuard struct {
	BucketIndex uint64
	AlgID       uint32
	PublicKey   []byte
	AcceptSig   []byte
	// Optional Scenario 2 expiring co-signer fields (5–8); all four must be
	// set together or all four empty/zero.
	CoSignerAlgID        uint32
	CoSignerPubKey       []byte
	CoSignerExpiryHeight uint64
	CoSignerAcceptSig    []byte
}

// HasCoSigner reports whether all four Scenario 2 co-signer fields are set.
func (m *BindBucketGuard) HasCoSigner() bool {
	return m != nil && m.CoSignerAlgID != 0 && len(m.CoSignerPubKey) > 0 &&
		m.CoSignerExpiryHeight > 0 && len(m.CoSignerAcceptSig) > 0
}

func (m *BindBucketGuard) hasAnyCoSignerField() bool {
	return m != nil && (m.CoSignerAlgID != 0 || len(m.CoSignerPubKey) > 0 ||
		m.CoSignerExpiryHeight != 0 || len(m.CoSignerAcceptSig) > 0)
}

// GuardedBucketOp performs one operation on a guarded bucket (IIP-65 §6).
type GuardedBucketOp struct {
	BucketIndex         uint64
	Generation          uint64
	Nonce               uint64
	Deadline            uint64
	AnchorHeight        uint64
	AnchorHash          []byte
	Op                  Op
	Recipient           []byte // WITHDRAW (op 2)
	NewOwner            []byte // TRANSFER (op 3)
	CandidateName       string // CHANGE_CANDIDATE (op 4)
	ExpectedCandidateID []byte // CHANGE_CANDIDATE (op 4)
	Duration            uint32 // RESTAKE (op 5)
	AutoStake           bool   // RESTAKE (op 5)
	NewGuard            *NewGuard
	ClearGuard          bool // TRANSFER (op 3)
	Sig                 []byte
	Sponsor             []byte
	// Scenario 2 expiring 2-of-2 co-signer fields (18–22):
	CoSignerSig          []byte // active co-signer over CALL (IoTeX-PQ-Bucket-CoSign-v1)
	CoSignerAlgID        uint32 // SET_COSIGNER (op 10)
	CoSignerPubKey       []byte // SET_COSIGNER (op 10)
	CoSignerExpiryHeight uint64 // SET_COSIGNER (op 10) or RENEW_COSIGNER (op 11)
	CoSignerAcceptSig    []byte // SET_COSIGNER (op 10): over CO_ACCEPT (IoTeX-PQ-Bucket-CoAccept-v1)
}

// installsKey reports whether op carries a new primary guard key.
func (m *GuardedBucketOp) installsKey() bool { return m.NewGuard != nil }

// advancesGeneration reports whether op changes the key set (primary or
// co-signer), which increments generation and updates boundHeight (IIP-65 §4, §9.4).
func (m *GuardedBucketOp) advancesGeneration() bool {
	return m.installsKey() || m.ClearGuard || m.Op == OpSetCoSigner || m.Op == OpClearCoSigner
}
