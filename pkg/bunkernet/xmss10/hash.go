// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss10

import (
	"crypto/sha256"
	"encoding/binary"
)

type node [N]byte
type address [32]byte

func (a *address) set(word int, value uint32) { binary.BigEndian.PutUint32(a[word*4:word*4+4], value) }

// f, h, prf and prfKeygen use the four-byte prefixes of NIST SP 800-208 §5.2.
func f(key, m node) node {
	var b [4 + 2*N]byte
	copy(b[4:], key[:])
	copy(b[4+N:], m[:])
	s := sha256.Sum256(b[:])
	return node(s[:N])
}
func h(key, left, right node) node {
	var b [4 + 3*N]byte
	b[3] = 1
	copy(b[4:], key[:])
	copy(b[4+N:], left[:])
	copy(b[4+2*N:], right[:])
	s := sha256.Sum256(b[:])
	return node(s[:N])
}
func prf(key node, m address) node {
	var b [4 + N + 32]byte
	b[3] = 3
	copy(b[4:], key[:])
	copy(b[4+N:], m[:])
	s := sha256.Sum256(b[:])
	return node(s[:N])
}
func prfKeygen(skSeed, pubSeed node, a address) node {
	var b [4 + 2*N + 32]byte
	b[3] = 4
	copy(b[4:], skSeed[:])
	copy(b[4+N:], pubSeed[:])
	copy(b[4+2*N:], a[:])
	s := sha256.Sum256(b[:])
	return node(s[:N])
}
func hMsg(r, root node, idx uint32, msg []byte) node {
	var b [4 + 3*N]byte
	b[3] = 2
	copy(b[4:], r[:])
	copy(b[4+N:], root[:])
	binary.BigEndian.PutUint32(b[len(b)-4:], idx)
	d := sha256.New()
	_, _ = d.Write(b[:])
	_, _ = d.Write(msg)
	var digest [sha256.Size]byte
	d.Sum(digest[:0])
	return node(digest[:N])
}

// randHash implements RFC 8391 Algorithm 6. Addresses are passed by value so
// keyAndMask changes cannot leak into subsequent key generation operations.
func randHash(left, right, seed node, a address) node {
	a.set(7, 0)
	key := prf(seed, a)
	a.set(7, 1)
	bm0 := prf(seed, a)
	a.set(7, 2)
	bm1 := prf(seed, a)
	for i := range N {
		left[i] ^= bm0[i]
		right[i] ^= bm1[i]
	}
	return h(key, left, right)
}
