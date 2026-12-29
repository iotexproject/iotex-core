// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

// chainLengths converts an n-byte message digest into the 51 WOTS+ chain
// positions: 48 base-16 digits of the digest followed by the 3 base-16
// digits of its checksum (RFC 8391 Algorithm 5). Every value is in [0, w-1].
func chainLengths(digest *[n]byte) (lengths [wotsLen]uint8) {
	csum := 0
	for i, b := range digest {
		lengths[2*i] = b >> 4
		lengths[2*i+1] = b & 0x0f
		csum += 2*(w-1) - int(lengths[2*i]) - int(lengths[2*i+1])
	}
	// csum <= 48 * 15 = 720 fits the 12 bits of len2 = 3 digits; shift so
	// the unused low bits of its 2-byte encoding are zero (RFC 8391 §3.1.5).
	csum <<= 4
	lengths[len1] = uint8(csum>>12) & 0x0f
	lengths[len1+1] = uint8(csum>>8) & 0x0f
	lengths[len1+2] = uint8(csum>>4) & 0x0f
	return lengths
}

// chain applies F steps times starting at position start of a WOTS+ chain
// (RFC 8391 Algorithm 2). Positions never exceed w-1, so it runs at most
// w-1 = 15 steps whatever start and steps are. a must hold the OTS and
// chain address; chain sets its hash address and keyAndMask.
func (p *params) chain(x [n]byte, start, steps int, pubSeed *[n]byte, a *address) [n]byte {
	for i := start; i < start+steps && i < w; i++ {
		a[6] = uint32(i)
		x = p.thashF(&x, pubSeed, a)
	}
	return x
}

// wotsSecret derives the secret start of chain i of the WOTS+ key pair at
// OTS address a (SP 800-208 key generation, as in the reference expand_seed).
func (p *params) wotsSecret(skSeed, pubSeed *[n]byte, a *address, i int) [n]byte {
	a[5] = uint32(i)
	a[6] = 0
	a[7] = 0
	return p.prfKeygen(skSeed, pubSeed, a)
}

// wotsLeaf computes the XMSS leaf of leaf index idx: the WOTS+ public key
// compressed by an L-tree (RFC 8391 Algorithms 4 and 8).
func (p *params) wotsLeaf(skSeed, pubSeed *[n]byte, idx uint32) [n]byte {
	var pk [wotsLen][n]byte
	ots := address{3: addrTypeOTS, 4: idx}
	for i := range pk {
		sk := p.wotsSecret(skSeed, pubSeed, &ots, i)
		pk[i] = p.chain(sk, 0, w-1, pubSeed, &ots)
		clear(sk[:])
	}
	return p.lTree(&pk, pubSeed, idx)
}

// wotsSign writes the WOTS+ signature of digest with the key pair of leaf
// idx into dst (wotsLen*n bytes).
func (p *params) wotsSign(dst []byte, digest *[n]byte, skSeed, pubSeed *[n]byte, idx uint32) {
	lengths := chainLengths(digest)
	ots := address{3: addrTypeOTS, 4: idx}
	for i := range wotsLen {
		sk := p.wotsSecret(skSeed, pubSeed, &ots, i)
		v := p.chain(sk, 0, int(lengths[i]), pubSeed, &ots)
		clear(sk[:])
		copy(dst[i*n:], v[:])
	}
}

// wotsPKFromSig recomputes the WOTS+ public key from a signature (src,
// wotsLen*n bytes) and digest (RFC 8391 Algorithm 6). Each chain runs
// exactly w-1-lengths[i] steps, so the work is at most wotsLen*(w-1) = 765
// F calls for any input.
func (p *params) wotsPKFromSig(pk *[wotsLen][n]byte, src []byte, digest *[n]byte, pubSeed *[n]byte, idx uint32) {
	lengths := chainLengths(digest)
	ots := address{3: addrTypeOTS, 4: idx}
	for i := range wotsLen {
		var x [n]byte
		copy(x[:], src[i*n:(i+1)*n])
		ots[5] = uint32(i)
		pk[i] = p.chain(x, int(lengths[i]), w-1-int(lengths[i]), pubSeed, &ots)
	}
}

// lTree compresses a WOTS+ public key into one n-byte leaf (RFC 8391
// Algorithm 8). It overwrites pk.
func (p *params) lTree(pk *[wotsLen][n]byte, pubSeed *[n]byte, idx uint32) [n]byte {
	a := address{3: addrTypeLTree, 4: idx}
	l := wotsLen
	for height := uint32(0); l > 1; height++ {
		a[5] = height
		for i := 0; i < l/2; i++ {
			a[6] = uint32(i)
			pk[i] = p.thashH(&pk[2*i], &pk[2*i+1], pubSeed, &a)
		}
		if l%2 == 1 {
			pk[l/2] = pk[l-1]
			l = l/2 + 1
		} else {
			l /= 2
		}
	}
	return pk[0]
}
