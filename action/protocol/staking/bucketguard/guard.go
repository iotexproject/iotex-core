// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
)

// Guard is the guard record of one native bucket (IIP-65 §4). A record with an
// empty PublicKey is a tombstone: the bucket is unguarded, AlgID and
// FirstBoundHeight and all co-signer fields are zero/empty, the monotonic
// counters (Generation, Nonce) are retained, and BoundHeight records the
// clearing height. A nil *Guard means no record exists.
type Guard struct {
	AlgID                uint32
	PublicKey            []byte
	Generation           uint64 // incremented on every key-set change: bind, rotate, transfer, clear, set/clear co-signer
	Nonce                uint64 // incremented on every successful GuardedBucketOp
	BoundHeight          uint64 // height of the most recent key-set change, kept in a tombstone
	FirstBoundHeight     uint64 // immutable initial bind height from absent/tombstone; cleared (0) on clearGuard/tombstone
	CoSignerAlgID        uint32 // 0 if absent; 0x12 when expiring co-signer attached (Scenario 2)
	CoSignerPubKey       []byte // empty if absent; 48 bytes (!= PublicKey) when attached (Scenario 2)
	CoSignerExpiryHeight uint64 // 0 if absent; passive expiry block height
}

// IsGuarded reports whether g actively guards its bucket.
func (g *Guard) IsGuarded() bool { return g != nil && len(g.PublicKey) > 0 }

// IsCoSignerActive reports whether g has an active expiring co-signer at
// execution block height blockHeight (IIP-65 §4, §6.1). Checked strictly
// against blockHeight, never wall-clock time.
func (g *Guard) IsCoSignerActive(blockHeight uint64) bool {
	return g.IsGuarded() && len(g.CoSignerPubKey) > 0 && blockHeight < g.CoSignerExpiryHeight
}

// KeyID returns guardKeyID = SHA-256(uint32_be(algID) || publicKey) of the
// primary guard key (IIP-65 §11), or 32 zero bytes when g guards nothing.
func (g *Guard) KeyID() [32]byte {
	if !g.IsGuarded() {
		return [32]byte{}
	}
	return GuardKeyID(g.AlgID, g.PublicKey)
}

// GuardKeyID computes SHA-256(uint32_be(algID) || publicKey) (IIP-65 §11).
func GuardKeyID(algID uint32, publicKey []byte) [32]byte {
	if len(publicKey) == 0 {
		return [32]byte{}
	}
	b := make([]byte, 0, 4+len(publicKey))
	b = binary.BigEndian.AppendUint32(b, algID)
	b = append(b, publicKey...)
	return sha256.Sum256(b)
}

func (g *Guard) counters() (generation, nonce uint64) {
	if g == nil {
		return 0, 0
	}
	return g.Generation, g.Nonce
}

func (g *Guard) effectiveFirstBoundHeight() uint64 {
	if !g.IsGuarded() {
		return 0
	}
	if g.FirstBoundHeight != 0 {
		return g.FirstBoundHeight
	}
	return g.BoundHeight
}

// Serialize encodes g in canonical protobuf form (IIP-65 §4):
//
//	message BucketGuard {
//	  uint32 algID = 1; bytes publicKey = 2; uint64 generation = 3;
//	  uint64 nonce = 4; uint64 boundHeight = 5; uint64 firstBoundHeight = 6;
//	  uint32 coSignerAlgID = 7; bytes coSignerPubKey = 8; uint64 coSignerExpiryHeight = 9;
//	}
//
// Scenario 1 records omit fields 7–9 completely.
func (g *Guard) Serialize() ([]byte, error) {
	if err := g.check(); err != nil {
		return nil, err
	}
	var b []byte
	b = appendVarintField(b, 1, uint64(g.AlgID))
	b = appendBytesField(b, 2, g.PublicKey)
	b = appendVarintField(b, 3, g.Generation)
	b = appendVarintField(b, 4, g.Nonce)
	b = appendVarintField(b, 5, g.BoundHeight)
	b = appendVarintField(b, 6, g.FirstBoundHeight)
	b = appendVarintField(b, 7, uint64(g.CoSignerAlgID))
	b = appendBytesField(b, 8, g.CoSignerPubKey)
	b = appendVarintField(b, 9, g.CoSignerExpiryHeight)
	return b, nil
}

// Deserialize decodes a canonical BucketGuard record (IIP-65 §4). It rejects
// unknown, repeated, out-of-order, non-minimal or inconsistent fields. For
// pre-existing guarded records stored without field 6 (firstBoundHeight == 0),
// FirstBoundHeight is read-normalized to BoundHeight after verifying canonical
// wire encoding.
func (g *Guard) Deserialize(b []byte) error {
	var out Guard
	orig := b
	last := protowire.Number(0)
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fmt.Errorf("bucket guard: %w", protowire.ParseError(n))
		}
		if num <= last || num > 9 {
			return fmt.Errorf("bucket guard: unexpected field %d", num)
		}
		last = num
		b = b[n:]
		if num == 2 || num == 8 {
			if typ != protowire.BytesType {
				return fmt.Errorf("bucket guard: field %d has wire type %d", num, typ)
			}
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return fmt.Errorf("bucket guard: %w", protowire.ParseError(n))
			}
			if num == 2 {
				out.PublicKey = bytes.Clone(v)
			} else {
				out.CoSignerPubKey = bytes.Clone(v)
			}
			b = b[n:]
			continue
		}
		if typ != protowire.VarintType {
			return fmt.Errorf("bucket guard: field %d has wire type %d", num, typ)
		}
		v, n := protowire.ConsumeVarint(b)
		if n < 0 {
			return fmt.Errorf("bucket guard: %w", protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1:
			if v > 0xffffffff {
				return fmt.Errorf("bucket guard: algID %d overflows uint32", v)
			}
			out.AlgID = uint32(v)
		case 3:
			out.Generation = v
		case 4:
			out.Nonce = v
		case 5:
			out.BoundHeight = v
		case 6:
			out.FirstBoundHeight = v
		case 7:
			if v > 0xffffffff {
				return fmt.Errorf("bucket guard: coSignerAlgID %d overflows uint32", v)
			}
			out.CoSignerAlgID = uint32(v)
		case 9:
			out.CoSignerExpiryHeight = v
		}
	}
	if err := out.check(); err != nil {
		return err
	}
	if enc, _ := out.Serialize(); !bytes.Equal(enc, orig) {
		return fmt.Errorf("bucket guard: non-canonical encoding")
	}
	// IIP-65 §4 read-normalization: pre-existing guarded records stored
	// without field 6 normalize FirstBoundHeight to BoundHeight; tombstones
	// retain FirstBoundHeight = 0.
	if out.IsGuarded() && out.FirstBoundHeight == 0 {
		out.FirstBoundHeight = out.BoundHeight
	}
	*g = out
	return nil
}

func (g *Guard) check() error {
	if len(g.PublicKey) == 0 {
		if g.AlgID != 0 {
			return fmt.Errorf("bucket guard: tombstone must have algID 0")
		}
		if g.FirstBoundHeight != 0 {
			return fmt.Errorf("bucket guard: tombstone must have firstBoundHeight 0")
		}
		if g.CoSignerAlgID != 0 || len(g.CoSignerPubKey) != 0 || g.CoSignerExpiryHeight != 0 {
			return fmt.Errorf("bucket guard: tombstone must not have co-signer fields")
		}
		return nil
	}
	if !AlgSupported(g.AlgID) || len(g.PublicKey) != AlgPublicKeySize(g.AlgID) {
		return fmt.Errorf("bucket guard: invalid %s public key of %d bytes", AlgName(g.AlgID), len(g.PublicKey))
	}
	hasAnyCo := g.CoSignerAlgID != 0 || len(g.CoSignerPubKey) != 0 || g.CoSignerExpiryHeight != 0
	if !hasAnyCo {
		return nil
	}
	if !AlgSupported(g.CoSignerAlgID) || len(g.CoSignerPubKey) != AlgPublicKeySize(g.CoSignerAlgID) {
		return fmt.Errorf("bucket guard: invalid co-signer %s public key of %d bytes", AlgName(g.CoSignerAlgID), len(g.CoSignerPubKey))
	}
	if bytes.Equal(g.CoSignerPubKey, g.PublicKey) {
		return fmt.Errorf("bucket guard: co-signer public key equals primary public key")
	}
	if g.CoSignerExpiryHeight == 0 {
		return fmt.Errorf("bucket guard: co-signer must have non-zero expiry height")
	}
	return nil
}
