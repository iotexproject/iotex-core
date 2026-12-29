// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import "google.golang.org/protobuf/encoding/protowire"

// Canonical proto3 encoding C(m) matching QSBSizeV1 (IIP-65 §8): fields in
// ascending field-number order, each at most once; default scalars and empty
// bytes/strings omitted; minimal varints and length prefixes; nested messages
// emitted iff set; no unknown fields. Tag lengths are 1 byte for fields 1–15
// and 2 bytes for fields 16–22 of GuardedBucketOp, matching protowire.AppendTag.

func appendVarintField(b []byte, num protowire.Number, v uint64) []byte {
	if v == 0 {
		return b
	}
	b = protowire.AppendTag(b, num, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}

func appendBoolField(b []byte, num protowire.Number, v bool) []byte {
	if !v {
		return b
	}
	return appendVarintField(b, num, 1)
}

func appendBytesField(b []byte, num protowire.Number, v []byte) []byte {
	if len(v) == 0 {
		return b
	}
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}

func (n *NewGuard) canonicalBytes() []byte {
	var b []byte
	b = appendVarintField(b, 1, uint64(n.AlgID))
	b = appendBytesField(b, 2, n.PublicKey)
	b = appendBytesField(b, 3, n.AcceptSig)
	return b
}

func (m *BindBucketGuard) canonicalBytes() []byte {
	b := make([]byte, 0, 64+len(m.PublicKey)+len(m.AcceptSig)+len(m.CoSignerPubKey)+len(m.CoSignerAcceptSig))
	b = appendVarintField(b, 1, m.BucketIndex)
	b = appendVarintField(b, 2, uint64(m.AlgID))
	b = appendBytesField(b, 3, m.PublicKey)
	b = appendBytesField(b, 4, m.AcceptSig)
	b = appendVarintField(b, 5, uint64(m.CoSignerAlgID))
	b = appendBytesField(b, 6, m.CoSignerPubKey)
	b = appendVarintField(b, 7, m.CoSignerExpiryHeight)
	b = appendBytesField(b, 8, m.CoSignerAcceptSig)
	return b
}

func (m *GuardedBucketOp) canonicalBytes() []byte {
	b := make([]byte, 0, 224+len(m.Sig)+len(m.CoSignerSig)+len(m.CoSignerAcceptSig))
	b = appendVarintField(b, 1, m.BucketIndex)
	b = appendVarintField(b, 2, m.Generation)
	b = appendVarintField(b, 3, m.Nonce)
	b = appendVarintField(b, 4, m.Deadline)
	b = appendVarintField(b, 5, uint64(m.Op))
	b = appendBytesField(b, 6, m.Recipient)
	b = appendBytesField(b, 7, m.NewOwner)
	b = appendBytesField(b, 8, []byte(m.CandidateName))
	b = appendBytesField(b, 9, m.ExpectedCandidateID)
	b = appendVarintField(b, 10, uint64(m.Duration))
	b = appendBoolField(b, 11, m.AutoStake)
	if m.NewGuard != nil {
		// A set nested message is emitted even when all its fields are empty.
		b = protowire.AppendTag(b, 12, protowire.BytesType)
		b = protowire.AppendBytes(b, m.NewGuard.canonicalBytes())
	}
	b = appendBoolField(b, 13, m.ClearGuard)
	b = appendBytesField(b, 14, m.Sig)
	b = appendBytesField(b, 15, m.Sponsor)
	b = appendVarintField(b, 16, m.AnchorHeight)
	b = appendBytesField(b, 17, m.AnchorHash)
	b = appendBytesField(b, 18, m.CoSignerSig)
	b = appendVarintField(b, 19, uint64(m.CoSignerAlgID))
	b = appendBytesField(b, 20, m.CoSignerPubKey)
	b = appendVarintField(b, 21, m.CoSignerExpiryHeight)
	b = appendBytesField(b, 22, m.CoSignerAcceptSig)
	return b
}

// CanonicalSize returns the consensus size QSBSizeV1 of m, len(C(m)).
func (m *BindBucketGuard) CanonicalSize() int { return len(m.canonicalBytes()) }

// CanonicalSize returns the consensus size QSBSizeV1 of m, len(C(m)).
func (m *GuardedBucketOp) CanonicalSize() int { return len(m.canonicalBytes()) }

// Verifications returns k in {1, 2}, the number of SLH-DSA signature
// verifications carried by m (IIP-65 §8).
func (m *BindBucketGuard) Verifications() uint64 {
	if m.hasAnyCoSignerField() {
		return 2
	}
	return 1
}

// Verifications returns k in {1, 2}, the number of SLH-DSA signature
// verifications carried by m (IIP-65 §8).
func (m *GuardedBucketOp) Verifications() uint64 {
	if m.installsKey() || len(m.CoSignerSig) > 0 || len(m.CoSignerAcceptSig) > 0 ||
		m.Op == OpSetCoSigner || m.Op == OpRenewCoSigner || m.Op == OpClearCoSigner {
		return 2
	}
	return 1
}

// IntrinsicGas prices BIND (k = 1 without co-signer, k = 2 with co-signer).
func (m *BindBucketGuard) IntrinsicGas(p Params) uint64 {
	return p.gas(m.CanonicalSize(), m.Verifications())
}

// IntrinsicGas prices GuardedBucketOp (k in {1, 2}, IIP-65 §8).
func (m *GuardedBucketOp) IntrinsicGas(p Params) uint64 {
	return p.gas(m.CanonicalSize(), m.Verifications())
}
