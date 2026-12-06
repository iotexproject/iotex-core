// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package arsenal

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
)

var ErrSolveFailed = errors.New("arsenal: canary solver failed")

// SolveCanaryRung1 breaks Canary Rung 1 (truncated 20-bit MAC WOTS) by
// deterministically searching for a salt whose 20-bit MAC tag on targetDigest
// collides with the tag of an observed honest signature, reusing its WOTS chains.
func SolveCanaryRung1(pk []byte, honestDigest [32]byte, honestSig []byte, targetDigest [32]byte) ([]byte, error) {
	if len(pk) != 32 || len(honestSig) != 288 {
		return nil, ErrSolveFailed
	}
	var honestSalt [32]byte
	copy(honestSalt[:], honestSig[:32])

	h0 := sha256.New()
	h0.Write([]byte("IoTeX-Rung1-MAC-v1"))
	h0.Write(pk)
	h0.Write(honestDigest[:])
	h0.Write(honestSalt[:])
	honestMac := h0.Sum(nil)
	wantB0 := honestMac[0]
	wantB1 := honestMac[1]
	wantHi2 := honestMac[2] >> 4

	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 1
	}
	if workers > 16 {
		workers = 16
	}

	const chunk = uint64(4096)
	const limit = uint64(1 << 24)
	var nextStart atomic.Uint64
	var bestCounter atomic.Uint64
	bestCounter.Store(^uint64(0))

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buf [18 + 32 + 32 + 32]byte
			copy(buf[0:18], "IoTeX-Rung1-MAC-v1")
			copy(buf[18:50], pk)
			copy(buf[50:82], targetDigest[:])
			copy(buf[82:106], targetDigest[:24])
			for {
				start := nextStart.Add(chunk) - chunk
				if start >= limit || start >= bestCounter.Load() {
					return
				}
				end := start + chunk
				if end > limit {
					end = limit
				}
				for counter := start; counter < end; counter++ {
					binary.LittleEndian.PutUint64(buf[106:114], counter)
					mac := sha256.Sum256(buf[:])
					if mac[0] == wantB0 && mac[1] == wantB1 && (mac[2]>>4) == wantHi2 {
						for {
							cur := bestCounter.Load()
							if counter >= cur || bestCounter.CompareAndSwap(cur, counter) {
								break
							}
						}
						return
					}
				}
			}
		}()
	}
	wg.Wait()

	winner := bestCounter.Load()
	if winner == ^uint64(0) {
		return nil, ErrSolveFailed
	}
	out := make([]byte, 288)
	copy(out[:24], targetDigest[:24])
	binary.LittleEndian.PutUint64(out[24:32], winner)
	copy(out[32:], honestSig[32:])
	return out, nil
}

func invMod97(a int) int {
	a = modRung2(a)
	res, base, exp := 1, a, rung2Q-2
	for exp > 0 {
		if exp&1 == 1 {
			res = (res * base) % rung2Q
		}
		base = (base * base) % rung2Q
		exp >>= 1
	}
	return res
}

// SolveCanaryRung2 breaks Canary Rung 2 (6x12 lattice mod 97, ||z||_inf <= 8)
// without knowing the secret key by extracting an invertible 6x6 basis via
// Gaussian elimination mod 97 and performing a deterministic incremental search
// over short free-column vectors z_F in [-8, 8]^6.
func SolveCanaryRung2(pk []byte, targetDigest [32]byte) ([]byte, error) {
	if len(pk) != 22 {
		return nil, ErrSolveFailed
	}
	A := rung2ExpandA(pk[:16])
	var t [rung2Rows]int
	for i := 0; i < rung2Rows; i++ {
		t[i] = int(pk[16+i])
		if t[i] >= rung2Q {
			return nil, ErrSolveFailed
		}
	}

	// Find 6 linearly independent pivot columns of A mod 97 and invert A_B.
	var aug [rung2Rows][rung2Cols]int
	var invB [rung2Rows][rung2Rows]int
	for i := 0; i < rung2Rows; i++ {
		for j := 0; j < rung2Cols; j++ {
			aug[i][j] = A[i][j]
		}
		invB[i][i] = 1
	}

	var pivCols [rung2Rows]int
	usedCol := [rung2Cols]bool{}
	rank := 0
	for col := 0; col < rung2Cols && rank < rung2Rows; col++ {
		piv := -1
		for r := rank; r < rung2Rows; r++ {
			if aug[r][col] != 0 {
				piv = r
				break
			}
		}
		if piv == -1 {
			continue
		}
		aug[rank], aug[piv] = aug[piv], aug[rank]
		invB[rank], invB[piv] = invB[piv], invB[rank]
		inv := invMod97(aug[rank][col])
		for j := 0; j < rung2Cols; j++ {
			aug[rank][j] = (aug[rank][j] * inv) % rung2Q
		}
		for j := 0; j < rung2Rows; j++ {
			invB[rank][j] = (invB[rank][j] * inv) % rung2Q
		}
		for r := 0; r < rung2Rows; r++ {
			if r == rank || aug[r][col] == 0 {
				continue
			}
			f := aug[r][col]
			for j := 0; j < rung2Cols; j++ {
				aug[r][j] = modRung2(aug[r][j] - f*aug[rank][j])
			}
			for j := 0; j < rung2Rows; j++ {
				invB[r][j] = modRung2(invB[r][j] - f*invB[rank][j])
			}
		}
		pivCols[rank] = col
		usedCol[col] = true
		rank++
	}
	if rank < rung2Rows {
		return nil, ErrSolveFailed
	}

	var freeCols [rung2Cols - rung2Rows]int
	fi := 0
	for c := 0; c < rung2Cols; c++ {
		if !usedCol[c] {
			freeCols[fi] = c
			fi++
		}
	}

	// M[i][k] = (A_B^{-1} * A_F)[i][k] = aug[i][freeCols[k]]
	var M [rung2Rows][6]int
	for i := 0; i < rung2Rows; i++ {
		for k := 0; k < 6; k++ {
			M[i][k] = aug[i][freeCols[k]]
		}
	}

	for attempt := 0; attempt < 64; attempt++ {
		var wSeed [36]byte
		copy(wSeed[:32], targetDigest[:])
		binary.LittleEndian.PutUint32(wSeed[32:], uint32(attempt))
		wh := sha256.Sum256(wSeed[:])
		w := make([]byte, rung2Rows)
		for i := 0; i < rung2Rows; i++ {
			w[i] = wh[i] % rung2Q
		}
		cHash := rung2ChallengeHash(pk, targetDigest, w)
		c := rung2ChallengeFromHash(cHash)
		ct := rung2RingMul(c, t)

		var rhs [rung2Rows]int
		for i := 0; i < rung2Rows; i++ {
			rhs[i] = modRung2(int(w[i]) + ct[i])
		}
		var base [rung2Rows]int
		for i := 0; i < rung2Rows; i++ {
			acc := 0
			for r := 0; r < rung2Rows; r++ {
				acc += invB[i][r] * rhs[r]
			}
			base[i] = modRung2(acc)
		}

		// Search deterministic lexicographic tuples z_F in [-8, 8]^6.
		// Using incremental Gray-like odometer on the inner 4 coordinates.
		var zF [6]int
		for k := range zF {
			zF[k] = -rung2Bound
		}
		// Compute initial cur = base - M*zF mod 97.
		var cur [rung2Rows]int
		for i := 0; i < rung2Rows; i++ {
			acc := base[i]
			for k := 0; k < 6; k++ {
				acc -= M[i][k] * zF[k]
			}
			cur[i] = modRung2(acc)
		}

		for iter := 0; iter < 250000; iter++ {
			ok := true
			for i := 0; i < rung2Rows; i++ {
				v := cur[i]
				if v > rung2Q/2 {
					v -= rung2Q
				}
				if v < -rung2Bound || v > rung2Bound {
					ok = false
					break
				}
			}
			if ok {
				var z [rung2Cols]int8
				for i := 0; i < rung2Rows; i++ {
					v := cur[i]
					if v > rung2Q/2 {
						v -= rung2Q
					}
					z[pivCols[i]] = int8(v)
				}
				for k := 0; k < 6; k++ {
					z[freeCols[k]] = int8(zF[k])
				}
				sig := make([]byte, 44)
				copy(sig[:32], cHash[:])
				for j := 0; j < rung2Cols; j++ {
					sig[32+j] = byte(z[j])
				}
				return sig, nil
			}

			// Increment zF odometer and update cur in O(rows).
			pos := 0
			for pos < 6 {
				if zF[pos] < rung2Bound {
					zF[pos]++
					for i := 0; i < rung2Rows; i++ {
						cur[i] = modRung2(cur[i] - M[i][pos])
					}
					break
				}
				// Reset zF[pos] from +8 back to -8 (delta = -16, so add 16*M[i][pos]).
				zF[pos] = -rung2Bound
				for i := 0; i < rung2Rows; i++ {
					cur[i] = modRung2(cur[i] + (2*rung2Bound)*M[i][pos])
				}
				pos++
			}
			if pos == 6 {
				break
			}
		}
	}
	return nil, ErrSolveFailed
}

func invModRung3(a int64) int64 {
	a = modRung3(a)
	res := int64(1)
	base := a
	exp := int64(rung3Q - 2)
	for exp > 0 {
		if exp&1 == 1 {
			res = (res * base) % rung3Q
		}
		base = (base * base) % rung3Q
		exp >>= 1
	}
	return res
}

// SolveCanaryRung3 breaks Canary Rung 3 algebraically from two honest
// signatures exhibiting the affine nonce bias y_B = 2*y_A + 1, recovering the
// full 32-dimensional secret key s mod 8380417 and signing targetDigest.
func SolveCanaryRung3(pk []byte, da [32]byte, sigA []byte, db [32]byte, sigB []byte, targetDigest [32]byte) ([]byte, error) {
	_, _ = da, db
	if len(pk) != 80 || len(sigA) != 96 || len(sigB) != 96 {
		return nil, ErrSolveFailed
	}
	cA := rung3ChallengeFromHash(sigA[:32])
	cB := rung3ChallengeFromHash(sigB[:32])
	diffC := modRung3(cB - 2*cA)
	if diffC == 0 {
		return nil, ErrSolveFailed
	}
	invDiffC := invModRung3(diffC)

	var recoveredS [rung3Cols]int64
	for j := 0; j < rung3Cols; j++ {
		zA := int64(int16(binary.LittleEndian.Uint16(sigA[32+2*j:])))
		zB := int64(int16(binary.LittleEndian.Uint16(sigB[32+2*j:])))
		sj := modRung3((zB - 2*zA - 1) * invDiffC)
		if sj > rung3Q/2 {
			sj -= rung3Q
		}
		recoveredS[j] = sj
	}

	A := rung3ExpandA(pk[:16])
	// Verify recovered secret key against public t = A*s mod q.
	for i := 0; i < rung3Rows; i++ {
		ti := int64(binary.LittleEndian.Uint32(pk[16+4*i:]))
		var acc int64
		for j := 0; j < rung3Cols; j++ {
			acc += A[i][j] * recoveredS[j]
		}
		if modRung3(acc) != ti {
			return nil, ErrSolveFailed
		}
	}

	ySeed := sha256.Sum256(append([]byte("RUNG3-FORGE-Y:"), targetDigest[:]...))
	var y [rung3Cols]int64
	for j := 0; j < rung3Cols; j++ {
		v := int64(binary.LittleEndian.Uint16([]byte{ySeed[j%32], ySeed[(j+11)%32]}))
		y[j] = (v % 1025) - 512
	}
	forgedSig, _ := rung3SignWithY(A, recoveredS, pk, targetDigest, y)
	return forgedSig, nil
}
