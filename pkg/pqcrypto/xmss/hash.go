// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import "encoding/binary"

// Address types (RFC 8391 §2.5).
const (
	addrTypeOTS      = 0
	addrTypeLTree    = 1
	addrTypeHashTree = 2
)

// address is the 32-byte hash address ADRS as eight big-endian words:
//
//	0 layer, 1-2 tree, 3 type,
//	4 OTS / L-tree address (0 for hash-tree addresses),
//	5 chain / tree height, 6 hash / tree index, 7 keyAndMask.
//
// XMSS (not XMSS^MT) always has layer = tree = 0.
type address [8]uint32

func (a *address) put(dst []byte) {
	for i, v := range a {
		binary.BigEndian.PutUint32(dst[4*i:], v)
	}
}

// prfAddr is PRF(pubSeed, ADRS) with the 32-byte encoded address as input.
func (p *params) prfAddr(pubSeed *[n]byte, a *address) [n]byte {
	var buf [padLen + n + 32]byte
	buf[padLen-1] = padPRF
	copy(buf[padLen:], pubSeed[:])
	a.put(buf[padLen+n:])
	return p.hash(buf[:])
}

// prf32 is PRF(key, in) for a 32-byte input: it derives the message
// randomizer r = PRF(SK_PRF, toByte(idx, 32)).
func (p *params) prf32(key *[n]byte, in *[32]byte) [n]byte {
	var buf [padLen + n + 32]byte
	buf[padLen-1] = padPRF
	copy(buf[padLen:], key[:])
	copy(buf[padLen+n:], in[:])
	out := p.hash(buf[:])
	clear(buf[:]) // best effort: the key was copied into buf
	return out
}

// prfKeygen is SP 800-208 PRF_keygen(SK_SEED, PUB_SEED || ADRS): it derives
// one WOTS+ secret chain start.
func (p *params) prfKeygen(skSeed, pubSeed *[n]byte, a *address) [n]byte {
	var buf [padLen + 2*n + 32]byte
	buf[padLen-1] = padPRFKeygen
	copy(buf[padLen:], skSeed[:])
	copy(buf[padLen+n:], pubSeed[:])
	a.put(buf[padLen+2*n:])
	out := p.hash(buf[:])
	clear(buf[:]) // best effort: SK_SEED was copied into buf
	return out
}

// thashF is the keyed, masked chaining function F (RFC 8391 Algorithm 2's
// inner step). It sets keyAndMask in a.
func (p *params) thashF(in *[n]byte, pubSeed *[n]byte, a *address) [n]byte {
	var buf [padLen + 2*n]byte
	buf[padLen-1] = padF
	a[7] = 0
	key := p.prfAddr(pubSeed, a)
	a[7] = 1
	mask := p.prfAddr(pubSeed, a)
	copy(buf[padLen:], key[:])
	for i := range n {
		buf[padLen+n+i] = in[i] ^ mask[i]
	}
	return p.hash(buf[:])
}

// thashH is the keyed, masked tree hash RAND_HASH (RFC 8391 Algorithm 7). It
// sets keyAndMask in a.
func (p *params) thashH(left, right *[n]byte, pubSeed *[n]byte, a *address) [n]byte {
	var buf [padLen + 3*n]byte
	buf[padLen-1] = padH
	a[7] = 0
	key := p.prfAddr(pubSeed, a)
	a[7] = 1
	mask0 := p.prfAddr(pubSeed, a)
	a[7] = 2
	mask1 := p.prfAddr(pubSeed, a)
	copy(buf[padLen:], key[:])
	for i := range n {
		buf[padLen+n+i] = left[i] ^ mask0[i]
		buf[padLen+2*n+i] = right[i] ^ mask1[i]
	}
	return p.hash(buf[:])
}

// hashMessage is H_msg(r || root || toByte(idx, n), M). It streams msg and
// does not copy it.
func (p *params) hashMessage(r, root *[n]byte, idx uint32, msg []byte) [n]byte {
	var prefix [padLen + 3*n]byte
	prefix[padLen-1] = padHashMsg
	copy(prefix[padLen:], r[:])
	copy(prefix[padLen+n:], root[:])
	binary.BigEndian.PutUint32(prefix[padLen+3*n-4:], idx)
	h := p.hashMsg()
	_, _ = h.Write(prefix[:]) // hash.Hash writes never fail
	_, _ = h.Write(msg)
	var sum [64]byte
	var out [n]byte
	copy(out[:], h.Sum(sum[:0]))
	return out
}
