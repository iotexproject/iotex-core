// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package subnet

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"

	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// Unbalanced Oil & Vinegar parameters over GF(256) with V = 3*O (defeats
// Kipnis-Shamir balanced-OV recovery) and per-validator independent secret oil
// matrices O_i committed into committeeRoot (zero single-aggregator trust!).
// Each validator signs a 240-bit Fiat-Shamir target via 3 independent vectors
// (s0, s1, s2) of N = V + O = 40 bytes each (120 bytes per validator vote).
const (
	cmqM          = 10
	cmqO          = 10
	cmqV          = 30 // V = 3*O (strictly unbalanced)
	cmqN          = cmqV + cmqO
	cmqVecs       = 3
	cmqSigLen     = cmqVecs * cmqN          // 120 bytes per validator vote
	cmqP3PerE     = (cmqO * (cmqO + 1)) / 2 // 55 bytes
	cmqP3Len      = cmqM * cmqP3PerE        // 550 bytes per validator
	cmqValKeyLen  = 32 + cmqV*cmqO          // seedP(32) || O_i(300) = 332 bytes
	cmqHeaderLen  = 2 + 2 + 2 + 1 + 32      // threshold(2)||n(2)||numSigs(2)||commDepth(1)||seedP(32) = 39
	cmqStreamBlks = 24                      // 24*32 = 768 >= 465(P1) + 300(P2) = 765 coeffs/eq
)

// CompactMQPlugin implements BunkerNet Flagship Subnet #1: Unbalanced Multi-Key
// Multivariate Quadratic QC over GF(256) (V=30, O=10, M=10), verified inside
// pure RV64IM (verify_qc_compact_mq.bin) with per-validator cryptographic binding.
type CompactMQPlugin struct {
	Name          string
	ThresholdNum  uint16
	ThresholdDen  uint16
	TargetBlockMs uint32
}

func NewCompactMQPlugin(name string, thresholdNum, thresholdDen uint16) *CompactMQPlugin {
	if name == "" {
		name = "CompactMQ"
	}
	return &CompactMQPlugin{
		Name:          name,
		ThresholdNum:  thresholdNum,
		ThresholdDen:  thresholdDen,
		TargetBlockMs: 1000,
	}
}

func (p *CompactMQPlugin) Info() PluginInfo {
	return PluginInfo{
		Name:          p.Name,
		AlgFamily:     "CompactMQ-UOV-GF256",
		ThresholdNum:  p.ThresholdNum,
		ThresholdDen:  p.ThresholdDen,
		TargetBlockMs: p.TargetBlockMs,
		MaxVerifyGas:  15_000_000,
		VerifyQCBin:   VerifyQCCompactMQBin,
	}
}

func gf256Mul(a, b byte) byte {
	var p byte
	for i := 0; i < 8; i++ {
		if (b & 1) != 0 {
			p ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= 0x1b
		}
		b >>= 1
	}
	return p
}

func gf256Inv(a byte) byte {
	if a == 0 {
		return 0
	}
	res := byte(1)
	base := a
	exp := 254
	for exp > 0 {
		if (exp & 1) != 0 {
			res = gf256Mul(res, base)
		}
		base = gf256Mul(base, base)
		exp >>= 1
	}
	return res
}

func expandCompactMQP12(seedP []byte, eq int) (p1 [cmqV][cmqV]byte, p2 [cmqV][cmqO]byte) {
	var stream [cmqStreamBlks * 32]byte
	for blk := 0; blk < cmqStreamBlks; blk++ {
		h := sha256.New()
		h.Write([]byte("CMQ2-P12"))
		h.Write(seedP)
		h.Write([]byte{byte(eq), byte(blk)})
		copy(stream[blk*32:(blk+1)*32], h.Sum(nil))
	}
	pos := 0
	for i := 0; i < cmqV; i++ {
		for j := i; j < cmqV; j++ {
			p1[i][j] = stream[pos]
			pos++
		}
	}
	for i := 0; i < cmqV; i++ {
		for j := 0; j < cmqO; j++ {
			p2[i][j] = stream[pos]
			pos++
		}
	}
	return p1, p2
}

func cmqValLeaf(threshold, n, idx uint16, seedP []byte, p3 []byte) [32]byte {
	var hdr [6]byte
	binary.BigEndian.PutUint16(hdr[0:2], threshold)
	binary.BigEndian.PutUint16(hdr[2:4], n)
	binary.BigEndian.PutUint16(hdr[4:6], idx)
	h := sha256.New()
	h.Write([]byte("CMQ2-VAL-LEAF"))
	h.Write(hdr[:])
	h.Write(seedP)
	h.Write(p3)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func cmqFrameSize(numSigs uint16, commDepth int) int {
	return 128 + cmqHeaderLen + int(numSigs)*(2+cmqP3Len+commDepth*32+cmqSigLen)
}

func cmqQCSize(numSigs uint16, commDepth int) int {
	return cmqHeaderLen + int(numSigs)*(2+cmqP3Len+commDepth*32+cmqSigLen)
}

// AggregatorKey layout for CompactMQPlugin (PUBLIC P3 keys only; holds ZERO secrets!):
//
//	threshold(2) || n(2) || commDepth(1) || seedP(32) || P3[0..n](cmqP3Len * n)
func (p *CompactMQPlugin) KeyGen(seed []byte) (CommitteeKeys, error) {
	if p.ThresholdNum == 0 || p.ThresholdDen == 0 || p.ThresholdNum > p.ThresholdDen || p.ThresholdDen > 64 {
		return CommitteeKeys{}, errors.New("invalid CompactMQ threshold parameters")
	}
	_, commDepth := nextPow2(int(p.ThresholdDen))
	if fs := cmqFrameSize(p.ThresholdNum, commDepth); fs > rv64im.MaxSandboxInputBytes {
		return CommitteeKeys{}, fmt.Errorf("CompactMQ threshold=%d (depth=%d) frame size %d exceeds RV64IM MaxInputBytes (%d)",
			p.ThresholdNum, commDepth, fs, rv64im.MaxSandboxInputBytes)
	}

	seedH := sha256.Sum256(append([]byte("CMQ2-SeedP:"), seed...))
	seedP := seedH[:]

	var p1s [cmqM][cmqV][cmqV]byte
	var p2s [cmqM][cmqV][cmqO]byte
	for eq := 0; eq < cmqM; eq++ {
		p1s[eq], p2s[eq] = expandCompactMQP12(seedP, eq)
	}

	valKeys := make([][]byte, p.ThresholdDen)
	valLeaves := make([][32]byte, p.ThresholdDen)
	aggKey := make([]byte, 0, 5+32+int(p.ThresholdDen)*cmqP3Len)
	var hdr5 [5]byte
	binary.BigEndian.PutUint16(hdr5[0:2], p.ThresholdNum)
	binary.BigEndian.PutUint16(hdr5[2:4], p.ThresholdDen)
	hdr5[4] = byte(commDepth)
	aggKey = append(aggKey, hdr5[:]...)
	aggKey = append(aggKey, seedP...)

	for valIdx := uint16(0); valIdx < p.ThresholdDen; valIdx++ {
		var oilMat [cmqV][cmqO]byte
		var ibuf [2]byte
		binary.BigEndian.PutUint16(ibuf[:], valIdx)
		for row := 0; row < cmqV; row++ {
			h := sha256.New()
			h.Write([]byte("CMQ2-OilRow:"))
			h.Write(seed)
			h.Write(ibuf[:])
			h.Write([]byte{byte(row)})
			copy(oilMat[row][:], h.Sum(nil)[:cmqO])
		}

		// Compute validator's public P3_i so P_i(O_i*o, o) == 0 in char 2.
		p3 := make([]byte, cmqP3Len)
		for eq := 0; eq < cmqM; eq++ {
			var quad [cmqO][cmqO]byte
			for i := 0; i < cmqV; i++ {
				for j := i; j < cmqV; j++ {
					c := p1s[eq][i][j]
					if c == 0 {
						continue
					}
					for k := 0; k < cmqO; k++ {
						oik := oilMat[i][k]
						if oik == 0 {
							continue
						}
						co := gf256Mul(c, oik)
						for l := 0; l < cmqO; l++ {
							quad[k][l] ^= gf256Mul(co, oilMat[j][l])
						}
					}
				}
			}
			for i := 0; i < cmqV; i++ {
				for l := 0; l < cmqO; l++ {
					c := p2s[eq][i][l]
					if c == 0 {
						continue
					}
					for k := 0; k < cmqO; k++ {
						quad[k][l] ^= gf256Mul(c, oilMat[i][k])
					}
				}
			}
			pos := eq * cmqP3PerE
			for k := 0; k < cmqO; k++ {
				p3[pos] = quad[k][k]
				pos++
				for l := k + 1; l < cmqO; l++ {
					p3[pos] = quad[k][l] ^ quad[l][k]
					pos++
				}
			}
		}

		// Validator secret key = seedP(32) || O_i(300)
		vk := make([]byte, 0, cmqValKeyLen)
		vk = append(vk, seedP...)
		for i := 0; i < cmqV; i++ {
			vk = append(vk, oilMat[i][:]...)
		}
		valKeys[valIdx] = vk
		valLeaves[valIdx] = cmqValLeaf(p.ThresholdNum, p.ThresholdDen, valIdx, seedP, p3)
		aggKey = append(aggKey, p3...)
	}

	root, _, _ := buildQuorumTree(valLeaves)
	return CommitteeKeys{
		CommitteeRoot: root,
		ValidatorKeys: valKeys,
		AggregatorKey: aggKey,
	}, nil
}

func solveLinearGF256(a [cmqM][cmqO]byte, rhs [cmqM]byte) ([cmqO]byte, bool) {
	var mat [cmqM][cmqO + 1]byte
	for i := 0; i < cmqM; i++ {
		copy(mat[i][:cmqO], a[i][:])
		mat[i][cmqO] = rhs[i]
	}
	for col := 0; col < cmqO; col++ {
		pivot := -1
		for row := col; row < cmqM; row++ {
			if mat[row][col] != 0 {
				pivot = row
				break
			}
		}
		if pivot < 0 {
			return [cmqO]byte{}, false
		}
		if pivot != col {
			mat[col], mat[pivot] = mat[pivot], mat[col]
		}
		inv := gf256Inv(mat[col][col])
		for c := col; c <= cmqO; c++ {
			mat[col][c] = gf256Mul(mat[col][c], inv)
		}
		for row := 0; row < cmqM; row++ {
			if row == col || mat[row][col] == 0 {
				continue
			}
			f := mat[row][col]
			for c := col; c <= cmqO; c++ {
				mat[row][c] ^= gf256Mul(f, mat[col][c])
			}
		}
	}
	var sol [cmqO]byte
	for i := 0; i < cmqO; i++ {
		sol[i] = mat[i][cmqO]
	}
	return sol, true
}

func solveCompactMQVector(
	p1s *[cmqM][cmqV][cmqV]byte,
	p2s *[cmqM][cmqV][cmqO]byte,
	oilMat *[cmqV][cmqO]byte,
	target []byte,
	seed []byte,
) ([cmqN]byte, error) {
	for attempt := uint32(0); attempt < 256; attempt++ {
		var vp [cmqV]byte
		h := sha256.New()
		h.Write([]byte("CMQ2-Vinegar:"))
		h.Write(seed)
		var abuf [4]byte
		binary.BigEndian.PutUint32(abuf[:], attempt)
		h.Write(abuf[:])
		copy(vp[:], h.Sum(nil)[:cmqV])

		var lin [cmqM][cmqO]byte
		var rhs [cmqM]byte
		for eq := 0; eq < cmqM; eq++ {
			var cTerm byte
			for i := 0; i < cmqV; i++ {
				vi := vp[i]
				if vi == 0 {
					continue
				}
				for j := i; j < cmqV; j++ {
					c := p1s[eq][i][j]
					if c != 0 && vp[j] != 0 {
						cTerm ^= gf256Mul(c, gf256Mul(vi, vp[j]))
					}
				}
			}
			rhs[eq] = target[eq] ^ cTerm

			for i := 0; i < cmqV; i++ {
				for j := i + 1; j < cmqV; j++ {
					c := p1s[eq][i][j]
					if c == 0 {
						continue
					}
					for k := 0; k < cmqO; k++ {
						term := gf256Mul(vp[i], oilMat[j][k]) ^ gf256Mul(vp[j], oilMat[i][k])
						lin[eq][k] ^= gf256Mul(c, term)
					}
				}
			}
			for i := 0; i < cmqV; i++ {
				vi := vp[i]
				if vi == 0 {
					continue
				}
				for k := 0; k < cmqO; k++ {
					c := p2s[eq][i][k]
					if c != 0 {
						lin[eq][k] ^= gf256Mul(c, vi)
					}
				}
			}
		}

		oSol, ok := solveLinearGF256(lin, rhs)
		if !ok {
			continue
		}
		var out [cmqN]byte
		for i := 0; i < cmqV; i++ {
			vi := vp[i]
			for k := 0; k < cmqO; k++ {
				vi ^= gf256Mul(oilMat[i][k], oSol[k])
			}
			out[i] = vi
		}
		copy(out[cmqV:], oSol[:])
		return out, nil
	}
	return [cmqN]byte{}, errors.New("CompactMQ linear system solve exhausted attempts")
}

// SignVote signs the validator-bound 240-bit checkpoint target using ONLY the
// validator's own secret oil subspace O_idx (no trusted aggregator required).
func (p *CompactMQPlugin) SignVote(valIdx uint16, hdr CheckpointHeader, key []byte) ([]byte, error) {
	if valIdx >= p.ThresholdDen || len(key) != cmqValKeyLen {
		return nil, errors.New("invalid validator index or CompactMQ secret key")
	}
	seedP := key[0:32]
	var oilMat [cmqV][cmqO]byte
	for i := 0; i < cmqV; i++ {
		copy(oilMat[i][:], key[32+i*cmqO:32+(i+1)*cmqO])
	}

	var p1s [cmqM][cmqV][cmqV]byte
	var p2s [cmqM][cmqV][cmqO]byte
	for eq := 0; eq < cmqM; eq++ {
		p1s[eq], p2s[eq] = expandCompactMQP12(seedP, eq)
	}

	vd := VoteDigest(hdr)
	var ibuf [2]byte
	binary.BigEndian.PutUint16(ibuf[:], valIdx)
	th := sha256.New()
	th.Write([]byte("CMQ2-ValTarget"))
	th.Write(ibuf[:])
	th.Write(vd[:])
	target := th.Sum(nil) // 32 bytes; first 30 bytes = 3 vectors * 10 equations = 240 bits

	// Derive deterministic signing seed from secret key + target (RFC 6979 style)
	seedH := sha256.New()
	seedH.Write([]byte("CMQ2-SignSeed"))
	seedH.Write(key)
	seedH.Write(target)
	signSeed := seedH.Sum(nil)

	sig := make([]byte, 0, cmqSigLen)
	for vec := 0; vec < cmqVecs; vec++ {
		vSeed := append([]byte{byte(vec)}, signSeed...)
		sVec, err := solveCompactMQVector(&p1s, &p2s, &oilMat, target[vec*cmqM:(vec+1)*cmqM], vSeed)
		if err != nil {
			return nil, err
		}
		sig = append(sig, sVec[:]...)
	}
	return sig, nil
}

// AggregateQC assembles the verified per-validator CompactMQ signatures and
// committee Merkle inclusion proofs using ONLY public committee keys.
func (p *CompactMQPlugin) AggregateQC(hdr CheckpointHeader, votes map[uint16][]byte, aggregatorKey []byte) ([]byte, error) {
	if len(aggregatorKey) < 5+32 {
		return nil, errors.New("invalid CompactMQ aggregator key")
	}
	threshold := binary.BigEndian.Uint16(aggregatorKey[0:2])
	committeeN := binary.BigEndian.Uint16(aggregatorKey[2:4])
	commDepth := int(aggregatorKey[4])
	expectedLen := 5 + 32 + int(committeeN)*cmqP3Len
	if len(aggregatorKey) != expectedLen {
		return nil, fmt.Errorf("CompactMQ aggregator key length mismatch: got %d want %d", len(aggregatorKey), expectedLen)
	}
	seedP := aggregatorKey[5:37]

	numSigs := uint16(bits.OnesCount64(hdr.Bitmap))
	if numSigs < threshold {
		return nil, fmt.Errorf("insufficient quorum in bitmap: %d < %d", numSigs, threshold)
	}
	if fs := cmqFrameSize(numSigs, commDepth); fs > rv64im.MaxSandboxInputBytes {
		return nil, fmt.Errorf("CompactMQ frame size %d for %d signers exceeds RV64IM MaxInputBytes (%d)",
			fs, numSigs, rv64im.MaxSandboxInputBytes)
	}

	p3s := make([][]byte, committeeN)
	valLeaves := make([][32]byte, committeeN)
	pos := 37
	for i := uint16(0); i < committeeN; i++ {
		p3s[i] = aggregatorKey[pos : pos+cmqP3Len]
		pos += cmqP3Len
		valLeaves[i] = cmqValLeaf(threshold, committeeN, i, seedP, p3s[i])
	}
	_, commLevels, gotDepth := buildQuorumTree(valLeaves)
	if gotDepth != commDepth {
		return nil, errors.New("CompactMQ committee tree depth mismatch")
	}

	qc := make([]byte, 0, cmqQCSize(numSigs, commDepth))
	var hdr7 [7]byte
	binary.BigEndian.PutUint16(hdr7[0:2], threshold)
	binary.BigEndian.PutUint16(hdr7[2:4], committeeN)
	binary.BigEndian.PutUint16(hdr7[4:6], numSigs)
	hdr7[6] = byte(commDepth)
	qc = append(qc, hdr7[:]...)
	qc = append(qc, seedP...)

	for idx := uint16(0); idx < committeeN; idx++ {
		if (hdr.Bitmap & (1 << idx)) == 0 {
			continue
		}
		sig := votes[idx]
		if len(sig) != cmqSigLen {
			return nil, fmt.Errorf("missing or invalid CompactMQ vote for validator %d (len=%d)", idx, len(sig))
		}
		var ibuf [2]byte
		binary.BigEndian.PutUint16(ibuf[:], idx)
		qc = append(qc, ibuf[:]...)
		qc = append(qc, p3s[idx]...)

		curIdx := int(idx)
		for d := 0; d < commDepth; d++ {
			sib := curIdx ^ 1
			qc = append(qc, commLevels[d][sib][:]...)
			curIdx >>= 1
		}
		qc = append(qc, sig...)
	}
	return qc, nil
}

func (p *CompactMQPlugin) VerifyQC(hdr CheckpointHeader, qcBytes []byte) (bool, uint64, error) {
	return VerifyInRV64IM(VerifyQCCompactMQBin, p.Info().MaxVerifyGas, hdr, qcBytes)
}
