// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss10

// chain implements RFC 8391 Algorithm 2; callers bound start+steps to W-1.
func chain(value node, start, steps uint32, seed node, a address) node {
	for i := start; i < start+steps; i++ {
		a.set(6, i)
		a.set(7, 0)
		key := prf(seed, a)
		a.set(7, 1)
		mask := prf(seed, a)
		for j := range N {
			value[j] ^= mask[j]
		}
		value = f(key, value)
	}
	return value
}

// chainLengths extracts base-16 digits, including the MSB-aligned three-digit
// checksum from RFC 8391 §3.1.4.
func chainLengths(msg node) [Len]uint32 {
	var lengths [Len]uint32
	var checksum uint32
	for i, b := range msg {
		lengths[2*i] = uint32(b >> 4)
		lengths[2*i+1] = uint32(b & 15)
		checksum += 30 - lengths[2*i] - lengths[2*i+1]
	}
	lengths[Len1] = checksum >> 8
	lengths[Len1+1] = (checksum >> 4) & 15
	lengths[Len1+2] = checksum & 15
	return lengths
}
func wotsPK(skSeed, seed node, idx uint32) [Len]node {
	var pk [Len]node
	var a address
	a.set(4, idx)
	for i := range Len {
		a.set(5, uint32(i))
		pk[i] = chain(prfKeygen(skSeed, seed, a), 0, W-1, seed, a)
	}
	return pk
}
func wotsSign(out []byte, msg, skSeed, seed node, idx uint32) {
	lengths := chainLengths(msg)
	var a address
	a.set(4, idx)
	for i := range Len {
		a.set(5, uint32(i))
		v := chain(prfKeygen(skSeed, seed, a), 0, lengths[i], seed, a)
		copy(out[i*N:(i+1)*N], v[:])
	}
}
func wotsPKFromSig(sig []byte, msg, seed node, idx uint32) [Len]node {
	lengths := chainLengths(msg)
	var pk [Len]node
	var a address
	a.set(4, idx)
	for i := range Len {
		a.set(5, uint32(i))
		pk[i] = chain(node(sig[i*N:(i+1)*N]), lengths[i], W-1-lengths[i], seed, a)
	}
	return pk
}

// lTree implements RFC 8391 Algorithm 7, carrying odd trailing nodes unchanged.
func lTree(pk *[Len]node, seed node, idx uint32) node {
	var a address
	a.set(3, 1)
	a.set(4, idx)
	count := Len
	for height := uint32(0); count > 1; height++ {
		a.set(5, height)
		for i := 0; i < count/2; i++ {
			a.set(6, uint32(i))
			pk[i] = randHash(pk[2*i], pk[2*i+1], seed, a)
		}
		if count%2 != 0 {
			pk[count/2] = pk[count-1]
		}
		count = (count + 1) / 2
	}
	return pk[0]
}
