// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss10

import (
	"crypto/subtle"
	"encoding/binary"
)

// PublicKey is an immutable XMSS public key. Its zero value is invalid.
type PublicKey struct {
	oid     uint32
	root    node
	pubSeed node
}

func parsePublicKey(pk *PublicKey, b []byte) bool {
	if len(b) != PubKeySize {
		return false
	}
	oid := binary.BigEndian.Uint32(b[:4])
	if heightForOID(oid) == 0 {
		return false
	}
	pk.oid = oid
	copy(pk.root[:], b[4:4+N])
	copy(pk.pubSeed[:], b[4+N:])
	return true
}

// ParsePublicKey validates the OID and exact wire length and copies the key.
func ParsePublicKey(b []byte) (*PublicKey, error) {
	var pk PublicKey
	if !parsePublicKey(&pk, b) {
		return nil, ErrInvalidPublicKey
	}
	return &pk, nil
}

// Bytes returns an independent OID || root || pubSeed encoding, or nil for nil.
func (pk *PublicKey) Bytes() []byte {
	if pk == nil {
		return nil
	}
	b := make([]byte, PubKeySize)
	binary.BigEndian.PutUint32(b, pk.oid)
	copy(b[4:], pk.root[:])
	copy(b[4+N:], pk.pubSeed[:])
	return b
}

// Equal reports whether both keys are non-nil and have identical fields.
func (pk *PublicKey) Equal(other *PublicKey) bool {
	return pk != nil && other != nil && *pk == *other
}

// Verify verifies a signature over msg without heap allocations.
func (pk *PublicKey) Verify(msg, sig []byte) bool { return Verify(pk, msg, sig) }

// Verify rejects malformed encodings before reconstructing the WOTS+ public
// key and authentication path according to RFC 8391 Algorithm 14.
func Verify(pk *PublicKey, msg, sig []byte) bool {
	if pk == nil {
		return false
	}
	height := heightForOID(pk.oid)
	if height == 0 || len(sig) != signatureSize(height) {
		return false
	}
	idx := binary.BigEndian.Uint32(sig[:4])
	if idx >= 1<<height {
		return false
	}
	digest := hMsg(node(sig[4:4+N]), pk.root, idx, msg)
	ots := wotsPKFromSig(sig[4+N:4+N+Len*N], digest, pk.pubSeed, idx)
	value := lTree(&ots, pk.pubSeed, idx)
	var a address
	a.set(3, 2)
	for level := uint32(0); level < height; level++ {
		offset := 4 + N + Len*N + int(level)*N
		sibling := node(sig[offset : offset+N])
		a.set(5, level)
		a.set(6, idx>>1)
		if idx&1 == 0 {
			value = randHash(value, sibling, pk.pubSeed, a)
		} else {
			value = randHash(sibling, value, pk.pubSeed, a)
		}
		idx >>= 1
	}
	return subtle.ConstantTimeCompare(value[:], pk.root[:]) == 1
}

// VerifyRaw parses and verifies a wire key without heap allocations.
func VerifyRaw(pkBytes, msg, sig []byte) bool {
	var pk PublicKey
	return parsePublicKey(&pk, pkBytes) && Verify(&pk, msg, sig)
}

// VerifyItem describes one independent signature verification.
type VerifyItem struct {
	PK       *PublicKey
	Msg, Sig []byte
}

// VerifyBatch returns one result per input in input order. Callers must not
// modify the inputs while verification runs. Nonpositive workers uses NumCPU.
func VerifyBatch(items []VerifyItem, workers int) []bool {
	results := make([]bool, len(items))
	parallelFor(len(items), workers, func(i int) { results[i] = Verify(items[i].PK, items[i].Msg, items[i].Sig) })
	return results
}

// VerifyBatchAll reports whether every item verifies; the empty batch is true.
func VerifyBatchAll(items []VerifyItem, workers int) bool {
	for _, valid := range VerifyBatch(items, workers) {
		if !valid {
			return false
		}
	}
	return true
}
