// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package bountybridge implements the two Zero-Custody Origin-Locked Post-Quantum
// Bounty Settlement Channels for BunkerNet:
//
//  1. Channel 1 (IoTeX): Origin-Locked BunkerBountyEscrow.sol settled trustlessly
//     on the Origin IoTeX Chain via native precompile 0x64000B (SLH-DSA-SHA2-192s)
//     kill-root attestations, sorted-pair Merkle proofs, and EIP-191/ERC-1271 payout
//     redirect signatures.
//  2. Channel 2 (Zcash): Pure RV64IM Zcash Equihash (200,9)/(48,5) SPV light client
//     (verify_zcash_spv.bin executed inside Hub 0x67000C) + CLTV P2SH time-locked
//     vault + ML-KEM-768 encrypted ZIP-316 Orchard Unified Address claims + 2-of-3
//     threshold FROST(secp256k1) shielded Orchard payout engine.
package bountybridge

import (
	"encoding/binary"
	"errors"
	"math/bits"
)

var blake2bIV = [8]uint64{
	0x6a09e667f3bcc908,
	0xbb67ae8584caa73b,
	0x3c6ef372fe94f82b,
	0xa54ff53a5f1d36f1,
	0x510e527fade682d1,
	0x9b05688c2b3e6c1f,
	0x1f83d9abfb41bd6b,
	0x5be0cd19137e2179,
}

var blake2bSigma = [12][16]uint8{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
	{14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3},
	{11, 8, 12, 0, 5, 2, 15, 13, 10, 14, 3, 6, 7, 1, 9, 4},
	{7, 9, 3, 1, 13, 12, 11, 14, 2, 6, 5, 10, 4, 0, 15, 8},
	{9, 0, 5, 7, 2, 4, 10, 15, 14, 1, 11, 12, 6, 8, 3, 13},
	{2, 12, 6, 10, 0, 11, 8, 3, 4, 13, 7, 5, 15, 14, 1, 9},
	{12, 5, 1, 15, 14, 13, 4, 10, 0, 7, 6, 3, 9, 2, 8, 11},
	{13, 11, 7, 14, 12, 1, 3, 9, 5, 0, 15, 4, 8, 6, 2, 10},
	{6, 15, 14, 9, 11, 3, 0, 8, 12, 2, 13, 7, 1, 4, 10, 5},
	{10, 2, 8, 4, 7, 6, 1, 5, 15, 11, 9, 14, 3, 12, 13, 0},
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
	{14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3},
}

// PersonalizedBlake2b implements RFC 7693 BLAKE2b with arbitrary digest lengths
// (1..64 bytes) and 16-byte personalization strings, as required by Zcash
// Equihash ("ZcashPoW"), ZIP-316 F4Jumble ("UA_F4Jumble_G"/"UA_F4Jumble_H"),
// ZIP-243 SigHash ("ZcashSigHash"), and ZIP-244 v5 TxId ("ZcashTxHash_").
type PersonalizedBlake2b struct {
	h      [8]uint64
	tLo    uint64
	tHi    uint64
	buf    [128]byte
	bufLen int
	outLen int
}

// NewPersonalizedBlake2b initializes an unkeyed BLAKE2b state with outLen (1..64)
// and a 16-byte personalization tag (shorter tags are right-padded with zeros).
func NewPersonalizedBlake2b(outLen int, personal []byte) (*PersonalizedBlake2b, error) {
	if outLen < 1 || outLen > 64 || len(personal) > 16 {
		return nil, errors.New("blake2b: invalid output or personalization length")
	}
	var p [16]byte
	copy(p[:], personal)

	st := &PersonalizedBlake2b{
		h:      blake2bIV,
		outLen: outLen,
	}
	st.h[0] ^= 0x01010000 ^ uint64(outLen)
	st.h[6] ^= binary.LittleEndian.Uint64(p[0:8])
	st.h[7] ^= binary.LittleEndian.Uint64(p[8:16])
	return st, nil
}

// Clone returns an independent copy of the midstate (used in Equihash to reuse
// the first 128-byte header compression across all 2^(c+1) leaf indices).
func (b *PersonalizedBlake2b) Clone() *PersonalizedBlake2b {
	cp := *b
	return &cp
}

func blake2bG(v *[16]uint64, a, b, c, d int, x, y uint64) {
	v[a] = v[a] + v[b] + x
	v[d] = bits.RotateLeft64(v[d]^v[a], -32)
	v[c] = v[c] + v[d]
	v[b] = bits.RotateLeft64(v[b]^v[c], -24)
	v[a] = v[a] + v[b] + y
	v[d] = bits.RotateLeft64(v[d]^v[a], -16)
	v[c] = v[c] + v[d]
	v[b] = bits.RotateLeft64(v[b]^v[c], -63)
}

func (b *PersonalizedBlake2b) addCounter(inc uint64) {
	nl, carry := bits.Add64(b.tLo, inc, 0)
	b.tLo = nl
	b.tHi += carry
}

func (b *PersonalizedBlake2b) compress(block *[128]byte, isLast bool) {
	var m [16]uint64
	for i := 0; i < 16; i++ {
		m[i] = binary.LittleEndian.Uint64(block[i*8 : (i+1)*8])
	}
	f0 := uint64(0)
	if isLast {
		f0 = ^uint64(0)
	}
	v := [16]uint64{
		b.h[0], b.h[1], b.h[2], b.h[3],
		b.h[4], b.h[5], b.h[6], b.h[7],
		blake2bIV[0], blake2bIV[1], blake2bIV[2], blake2bIV[3],
		blake2bIV[4] ^ b.tLo,
		blake2bIV[5] ^ b.tHi,
		blake2bIV[6] ^ f0,
		blake2bIV[7],
	}
	for r := 0; r < 12; r++ {
		s := &blake2bSigma[r]
		blake2bG(&v, 0, 4, 8, 12, m[s[0]], m[s[1]])
		blake2bG(&v, 1, 5, 9, 13, m[s[2]], m[s[3]])
		blake2bG(&v, 2, 6, 10, 14, m[s[4]], m[s[5]])
		blake2bG(&v, 3, 7, 11, 15, m[s[6]], m[s[7]])
		blake2bG(&v, 0, 5, 10, 15, m[s[8]], m[s[9]])
		blake2bG(&v, 1, 6, 11, 12, m[s[10]], m[s[11]])
		blake2bG(&v, 2, 7, 8, 13, m[s[12]], m[s[13]])
		blake2bG(&v, 3, 4, 9, 14, m[s[14]], m[s[15]])
	}
	for i := 0; i < 8; i++ {
		b.h[i] ^= v[i] ^ v[i+8]
	}
}

// Write absorbs data into the BLAKE2b state, keeping the trailing 128-byte block
// buffered until more bytes arrive or Finalize is called.
func (b *PersonalizedBlake2b) Write(data []byte) {
	if len(data) == 0 {
		return
	}
	idx := 0
	if b.bufLen == 128 {
		b.addCounter(128)
		blk := b.buf
		b.compress(&blk, false)
		b.bufLen = 0
	}
	if b.bufLen > 0 {
		take := min(128-b.bufLen, len(data))
		copy(b.buf[b.bufLen:], data[:take])
		b.bufLen += take
		idx += take
		if b.bufLen == 128 && idx < len(data) {
			b.addCounter(128)
			blk := b.buf
			b.compress(&blk, false)
			b.bufLen = 0
		}
	}
	for idx+128 < len(data) {
		var blk [128]byte
		copy(blk[:], data[idx:idx+128])
		b.addCounter(128)
		b.compress(&blk, false)
		idx += 128
	}
	if idx < len(data) {
		n := copy(b.buf[b.bufLen:], data[idx:])
		b.bufLen += n
	}
}

// FinalizeInto finalizes a cloned copy of the state into dst (up to outLen bytes).
func (b *PersonalizedBlake2b) FinalizeInto(dst []byte) {
	st := *b
	st.addCounter(uint64(st.bufLen))
	clear(st.buf[st.bufLen:])
	blk := st.buf
	st.compress(&blk, true)

	var full [64]byte
	for i := 0; i < 8; i++ {
		binary.LittleEndian.PutUint64(full[i*8:(i+1)*8], st.h[i])
	}
	copy(dst, full[:min(st.outLen, len(dst))])
}

// Sum finalizes and returns a fresh slice of length outLen.
func (b *PersonalizedBlake2b) Sum() []byte {
	out := make([]byte, b.outLen)
	b.FinalizeInto(out)
	return out
}

// Blake2bPersonalized computes a one-shot personalized BLAKE2b digest.
func Blake2bPersonalized(outLen int, personal, data []byte) ([]byte, error) {
	st, err := NewPersonalizedBlake2b(outLen, personal)
	if err != nil {
		return nil, err
	}
	st.Write(data)
	return st.Sum(), nil
}

// Blake2b256Personalized computes a 32-byte personalized BLAKE2b-256 digest.
func Blake2b256Personalized(personal []byte, chunks ...[]byte) [32]byte {
	st, err := NewPersonalizedBlake2b(32, personal)
	if err != nil {
		panic(err)
	}
	for _, c := range chunks {
		st.Write(c)
	}
	var out [32]byte
	st.FinalizeInto(out[:])
	return out
}
