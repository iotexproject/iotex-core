// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"crypto/sha512"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// CallHashLen is the size of the 64-byte SHA-512 commitment an incoming key
// signs in ACCEPT or CO_ACCEPT (IIP-65 §7).
const CallHashLen = sha512.Size

// EncodeCall returns the byte-exact CALL transcript of IIP-65 §7, signed by
// the current primary guard key under CallContext (and by an active co-signer
// under CoSignContext). For ops 1–9 and 12, no trailing co-signer parameter
// bytes are appended, keeping CALL byte-for-byte identical to Scenario 1.
func EncodeCall(d Domain, owner address.Address, op *GuardedBucketOp) []byte {
	t := pqcrypto.NewTranscript().
		Fixed(d[:]).
		Uint64(op.BucketIndex).
		Fixed(owner.Bytes()).
		Uint64(op.Generation).
		Uint64(op.Nonce).
		Uint64(op.Deadline).
		Uint64(op.AnchorHeight).
		Fixed(op.AnchorHash).
		Uint32(uint32(op.Op)).
		Bytes(op.Recipient).
		Bytes(op.NewOwner).
		Bytes([]byte(op.CandidateName)).
		Bytes(op.ExpectedCandidateID).
		Uint32(op.Duration).
		Bool(op.AutoStake).
		Bool(op.NewGuard != nil)
	if op.NewGuard != nil {
		t.Uint32(op.NewGuard.AlgID).Bytes(op.NewGuard.PublicKey)
	}
	t.Bool(op.ClearGuard).Bytes(op.Sponsor)
	switch op.Op {
	case OpSetCoSigner:
		t.Uint32(op.CoSignerAlgID).Bytes(op.CoSignerPubKey).Uint64(op.CoSignerExpiryHeight)
	case OpRenewCoSigner:
		t.Uint64(op.CoSignerExpiryHeight)
	}
	return t.Message()
}

// CallHash returns SHA-512(CALL) (IIP-65 §7).
func CallHash(d Domain, owner address.Address, op *GuardedBucketOp) [CallHashLen]byte {
	return sha512.Sum512(EncodeCall(d, owner, op))
}

// BindCoSignerCommit returns the 64-byte commitment signed as callHash in the
// primary key's ACCEPT transcript when BindBucketGuard attaches an expiring
// co-signer (IIP-65 §7):
//
//	SHA-512("IoTeX-PQ-Bucket-BindCoSigner-v1" || uint32 coSignerAlgID || bytes(coSignerPubKey) || uint64 coSignerExpiryHeight)
func BindCoSignerCommit(coSignerAlgID uint32, coSignerPubKey []byte, coSignerExpiryHeight uint64) [CallHashLen]byte {
	msg := pqcrypto.NewTranscript().
		Fixed([]byte("IoTeX-PQ-Bucket-BindCoSigner-v1")).
		Uint32(coSignerAlgID).
		Bytes(coSignerPubKey).
		Uint64(coSignerExpiryHeight).
		Message()
	return sha512.Sum512(msg)
}

// EncodeAccept returns the byte-exact ACCEPT transcript of IIP-65 §7, signed
// by an incoming primary guard key under AcceptContext.
func EncodeAccept(d Domain, bucketIndex, newGeneration uint64, resultingOwner address.Address, alg uint32, publicKey []byte, callHash [CallHashLen]byte) []byte {
	return pqcrypto.NewTranscript().
		Fixed(d[:]).
		Uint64(bucketIndex).
		Uint64(newGeneration).
		Fixed(resultingOwner.Bytes()).
		Uint32(alg).
		Bytes(publicKey).
		Fixed(callHash[:]).
		Message()
}

// EncodeCoAccept returns the byte-exact CO_ACCEPT transcript of IIP-65 §7,
// signed by an incoming co-signer key under CoAcceptContext on BindBucketGuard
// (with callHash = 0^64) or SET_COSIGNER (with callHash = SHA-512(CALL)).
func EncodeCoAccept(
	d Domain,
	bucketIndex, newGeneration uint64,
	resultingOwner address.Address,
	primaryAlg uint32, primaryPublicKey []byte,
	coSignerAlg uint32, coSignerPubKey []byte,
	coSignerExpiryHeight uint64,
	callHash [CallHashLen]byte,
) []byte {
	return pqcrypto.NewTranscript().
		Fixed(d[:]).
		Uint64(bucketIndex).
		Uint64(newGeneration).
		Fixed(resultingOwner.Bytes()).
		Uint32(primaryAlg).
		Bytes(primaryPublicKey).
		Uint32(coSignerAlg).
		Bytes(coSignerPubKey).
		Uint64(coSignerExpiryHeight).
		Fixed(callHash[:]).
		Message()
}
