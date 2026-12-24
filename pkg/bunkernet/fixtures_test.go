// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"crypto/sha256"
	"encoding/binary"
)

func wotsChain(seed [32]byte, chainIdx uint8, startStep, endStep uint8) [32]byte {
	cur := seed
	for step := startStep; step < endStep; step++ {
		h := sha256.New()
		h.Write([]byte{'W', 'O', 'T', 'S', chainIdx, step})
		h.Write(cur[:])
		copy(cur[:], h.Sum(nil))
	}
	return cur
}

func wotsDigits(digest [32]byte) [67]uint8 {
	var d [67]uint8
	var csum uint32
	for i := 0; i < 32; i++ {
		hi := (digest[i] >> 4) & 0x0f
		lo := digest[i] & 0x0f
		d[2*i] = hi
		d[2*i+1] = lo
		csum += uint32(15-hi) + uint32(15-lo)
	}
	d[64] = uint8((csum >> 8) & 0x0f)
	d[65] = uint8((csum >> 4) & 0x0f)
	d[66] = uint8(csum & 0x0f)
	return d
}

func wotsKeygen(masterSeed [32]byte) (sk [67][32]byte, pk [32]byte) {
	pkHasher := sha256.New()
	pkHasher.Write([]byte("IoTeX-WOTS-PK-v1"))
	for i := 0; i < 67; i++ {
		h := sha256.New()
		h.Write([]byte{'W', 'O', 'T', 'S', '-', 'S', 'K', byte(i)})
		h.Write(masterSeed[:])
		copy(sk[i][:], h.Sum(nil))
		tip := wotsChain(sk[i], uint8(i), 0, 15)
		pkHasher.Write(tip[:])
	}
	copy(pk[:], pkHasher.Sum(nil))
	return
}

func wotsSign(sk [67][32]byte, digest [32]byte) []byte {
	digits := wotsDigits(digest)
	sig := make([]byte, 67*32)
	for i := 0; i < 67; i++ {
		val := wotsChain(sk[i], uint8(i), 0, digits[i])
		copy(sig[i*32:(i+1)*32], val[:])
	}
	return sig
}

const toyQ = 257

func toyExpandA(seedA []byte) [16][32]int {
	var A [16][32]int
	for i := 0; i < 16; i++ {
		h0 := sha256.New()
		h0.Write([]byte("TOY-A"))
		h0.Write(seedA)
		h0.Write([]byte{byte(i), 0})
		r0 := h0.Sum(nil)

		h1 := sha256.New()
		h1.Write([]byte("TOY-A"))
		h1.Write(seedA)
		h1.Write([]byte{byte(i), 1})
		r1 := h1.Sum(nil)

		for j := 0; j < 16; j++ {
			A[i][j] = int(binary.LittleEndian.Uint16(r0[2*j:2*j+2])) % toyQ
			A[i][16+j] = int(binary.LittleEndian.Uint16(r1[2*j:2*j+2])) % toyQ
		}
	}
	return A
}

func modQ(x int) int {
	r := x % toyQ
	if r < 0 {
		r += toyQ
	}
	return r
}

func invModQ(a int) int {
	a = modQ(a)
	res, base, exp := 1, a, toyQ-2
	for exp > 0 {
		if exp&1 == 1 {
			res = (res * base) % toyQ
		}
		base = (base * base) % toyQ
		exp >>= 1
	}
	return res
}

func toyKeygenAndSign(seed []byte, digest [32]byte) (pk []byte, sig []byte) {
	seedDigest := sha256.Sum256(seed)
	seedA := seedDigest[:16]
	A := toyExpandA(seedA)

	var s [32]int
	for j := 0; j < 32; j++ {
		s[j] = int(seedDigest[16+(j%16)]%3) - 1 // in {-1, 0, 1}
	}
	var t [16]int
	pk = make([]byte, 48)
	copy(pk[:16], seedA)
	for i := 0; i < 16; i++ {
		acc := 0
		for j := 0; j < 32; j++ {
			acc += A[i][j] * s[j]
		}
		t[i] = modQ(acc)
		binary.LittleEndian.PutUint16(pk[16+2*i:], uint16(t[i]))
	}

	var y [32]int
	ySeed := sha256.Sum256(append(seed, digest[:]...))
	for j := 0; j < 32; j++ {
		y[j] = int(ySeed[j]%81) - 40 // [-40, 40]
	}
	var wBytes [32]byte
	for i := 0; i < 16; i++ {
		acc := 0
		for j := 0; j < 32; j++ {
			acc += A[i][j] * y[j]
		}
		binary.LittleEndian.PutUint16(wBytes[2*i:], uint16(modQ(acc)))
	}

	ch := sha256.New()
	ch.Write([]byte("IoTeX-ToyLattice-v1"))
	ch.Write(pk)
	ch.Write(digest[:])
	ch.Write(wBytes[:])
	cHash := ch.Sum(nil)
	c := int(cHash[0]%15) + 1

	sig = make([]byte, 96)
	copy(sig[:32], wBytes[:])
	for j := 0; j < 32; j++ {
		zj := int16(y[j] + c*s[j]) // |zj| <= 40 + 15 = 55 <= 96
		binary.LittleEndian.PutUint16(sig[32+2*j:], uint16(zj))
	}
	return pk, sig
}

// forgeToyLattice solves A*z = w + c*t (mod 257) with ||z||_inf <= 96 without knowing s.
func forgeToyLattice(pk []byte, digest [32]byte) []byte {
	A := toyExpandA(pk[:16])
	var t [16]int
	for i := 0; i < 16; i++ {
		t[i] = int(binary.LittleEndian.Uint16(pk[16+2*i:]))
	}

	for attempt := 0; attempt < 4096; attempt++ {
		var wBytes [32]byte
		var w [16]int
		for i := 0; i < 16; i++ {
			sample := sha256.Sum256(append(append([]byte(nil), digest[:]...), u32(uint32(attempt*16+i))...))
			w[i] = int(binary.LittleEndian.Uint16(sample[:2])) % toyQ
			binary.LittleEndian.PutUint16(wBytes[2*i:], uint16(w[i]))
		}
		ch := sha256.New()
		ch.Write([]byte("IoTeX-ToyLattice-v1"))
		ch.Write(pk)
		ch.Write(digest[:])
		ch.Write(wBytes[:])
		c := int(ch.Sum(nil)[0]%15) + 1

		// Build 16x17 augmented matrix for first 16 vars z[0..15], fixing z[16..31] = 0.
		var mat [16][17]int
		for i := 0; i < 16; i++ {
			for j := 0; j < 16; j++ {
				mat[i][j] = A[i][j]
			}
			mat[i][16] = modQ(w[i] + c*t[i])
		}
		// Gaussian elimination mod 257.
		rank := 0
		for col := 0; col < 16 && rank < 16; col++ {
			piv := -1
			for r := rank; r < 16; r++ {
				if mat[r][col] != 0 {
					piv = r
					break
				}
			}
			if piv == -1 {
				continue
			}
			mat[rank], mat[piv] = mat[piv], mat[rank]
			inv := invModQ(mat[rank][col])
			for j := col; j <= 16; j++ {
				mat[rank][j] = (mat[rank][j] * inv) % toyQ
			}
			for r := 0; r < 16; r++ {
				if r == rank || mat[r][col] == 0 {
					continue
				}
				f := mat[r][col]
				for j := col; j <= 16; j++ {
					mat[r][j] = modQ(mat[r][j] - f*mat[rank][j])
				}
			}
			rank++
		}
		if rank < 16 {
			continue
		}
		ok := true
		var z [32]int16
		for i := 0; i < 16; i++ {
			v := mat[i][16]
			if v > toyQ/2 {
				v -= toyQ
			}
			if v < -96 || v > 96 {
				ok = false
				break
			}
			z[i] = int16(v)
		}
		if !ok {
			continue
		}
		sig := make([]byte, 96)
		copy(sig[:32], wBytes[:])
		for j := 0; j < 32; j++ {
			binary.LittleEndian.PutUint16(sig[32+2*j:], uint16(z[j]))
		}
		return sig
	}
	return nil
}
