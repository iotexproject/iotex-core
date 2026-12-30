// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"crypto/subtle"
	"encoding/binary"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// Verify checks that sig is a valid XMSS signature over msg under pubKey,
// for algorithm algID (only pqcrypto.AlgXMSSSHA2_16_192 is implemented).
// It returns nil on success. Verification is stateless and pure: the
// public key always comes from the caller (never from the signature), and
// the parameter set always comes from algID, never from key or signature
// bytes.
//
// Every byte of pubKey and sig is treated as attacker-controlled. Checks
// run in this fixed order and the first failure is returned:
//
//  1. algID is implemented, else pqcrypto.ErrUnsupportedAlg;
//  2. len(pubKey) == PublicKeySize, else pqcrypto.ErrInvalidPublicKey;
//  3. the public key OID is the one of algID, else ErrInvalidOID;
//  4. len(sig) == SignatureSize, else pqcrypto.ErrInvalidSignature;
//  5. the signature leaf index is below NumLeaves, else ErrInvalidLeafIndex;
//  6. the root recomputed from sig equals the public key root, else
//     pqcrypto.ErrVerifyFailed.
//
// No hashing happens before every check up to 5 passes. Each signature
// therefore has exactly one accepted encoding: lengths are exact, the
// index has a single valid 4-byte form, and every other field is a hash
// value that a different byte string could only replace by a hash
// collision. Errors never contain input bytes.
//
// Verify never panics, never allocates memory sized by its input, and its
// work is bounded independently of the signature: at most 765 F (WOTS+
// chains), 50 + 16 H (L-tree and authentication path) and one H_msg over
// 76 + len(msg) bytes, which is at most 4,353 SHA-256 compressions plus
// ceil((len(msg) + 85) / 64). Callers MUST bound len(msg) and charge for
// it before calling Verify; nil and empty msg are equivalent.
//
// Heap allocation depends on the build. In a default (optimized) build,
// Verify makes no heap allocation on any path: success, ErrVerifyFailed
// and every structural rejection (the rejection errors are preallocated).
// Building with inlining disabled (-gcflags=all=-l, as the repository's
// CI and make test do) makes the fixed-size hash buffers escape: a
// verification that reaches the hashing step then makes about 4,000 small
// allocations (about 300 KB in total, measured with Go 1.26 on arm64),
// bounded by the fixed number of hash calls; structural rejections still
// allocate nothing.
func Verify(algID uint16, pubKey, msg, sig []byte) error {
	p, err := lookup(algID)
	if err != nil {
		return err
	}
	return p.verify(pubKey, msg, sig)
}

// LeafIndex returns the leaf index encoded in sig, for algorithm algID,
// after the same length and range checks as Verify. It does not verify the
// signature. Protocols use it to compare the signature's index with a
// separately transmitted one (IIP-66 §2 rejects inconsistent indexes).
func LeafIndex(algID uint16, sig []byte) (uint32, error) {
	p, err := lookup(algID)
	if err != nil {
		return 0, err
	}
	return p.leafIndex(sig)
}

func (p *params) leafIndex(sig []byte) (uint32, error) {
	if len(sig) != p.sigSize() {
		return 0, p.errSigSize()
	}
	idx := binary.BigEndian.Uint32(sig)
	if uint64(idx) >= p.leaves() {
		return 0, ErrInvalidLeafIndex
	}
	return idx, nil
}

// verify is RFC 8391 Algorithm 14 (XMSS_verify) with the input checks
// described on Verify.
func (p *params) verify(pubKey, msg, sig []byte) error {
	if len(pubKey) != PublicKeySize {
		return errPublicKeySize
	}
	if binary.BigEndian.Uint32(pubKey) != p.oid {
		return ErrInvalidOID
	}
	idx, err := p.leafIndex(sig)
	if err != nil {
		return err
	}
	root := (*[n]byte)(pubKey[4 : 4+n])
	pubSeed := (*[n]byte)(pubKey[4+n:])
	r := (*[n]byte)(sig[4 : 4+n])
	ots := sig[4+n : 4+n+wotsLen*n]
	auth := sig[4+n+wotsLen*n:]

	digest := p.hashMessage(r, root, idx, msg)
	var wotsPK [wotsLen][n]byte
	p.wotsPKFromSig(&wotsPK, ots, &digest, pubSeed, idx)
	leaf := p.lTree(&wotsPK, pubSeed, idx)
	got := p.rootFromAuthPath(&leaf, idx, auth, pubSeed)
	if subtle.ConstantTimeCompare(got[:], root[:]) != 1 {
		return pqcrypto.ErrVerifyFailed
	}
	return nil
}
