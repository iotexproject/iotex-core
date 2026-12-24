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
)

const (
	cmqM      = 16
	cmqV      = 16
	cmqO      = 16
	cmqP3PerE = (cmqO * (cmqO + 1)) / 2 // 136
	cmqP3Len  = cmqM * cmqP3PerE        // 2176
	cmqQCLen  = 4 + 32 + cmqP3Len + 32 + 32 + 32
)

// CompactMQPlugin implements BunkerNet Flagship Subnet #1 (CompactMQ compact
// 1-round threshold multivariate quadratic QC over GF(256), verified inside pure RV64IM).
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
		AlgFamily:     "CompactMQ-GF256",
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
	// a^254 in GF(256)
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
	var stream [416]byte
	for blk := 0; blk < 13; blk++ {
		h := sha256.New()
		h.Write([]byte("CMQ-P12"))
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

// cmqAggSecret encodes: threshold(2) || n(2) || seedP(32) || O(256) || P3(2176)
const cmqAggSecretLen = 4 + 32 + cmqV*cmqO + cmqP3Len

func (p *CompactMQPlugin) KeyGen(seed []byte) (CommitteeKeys, error) {
	if p.ThresholdNum == 0 || p.ThresholdDen == 0 || p.ThresholdNum > p.ThresholdDen || p.ThresholdDen > 64 {
		return CommitteeKeys{}, errors.New("invalid CompactMQ threshold parameters")
	}
	seedH := sha256.Sum256(append([]byte("CMQ-SeedP:"), seed...))
	seedP := seedH[:]

	// Derive secret oil subspace matrix O (V x O = 16x16 bytes)
	var oilMat [cmqV][cmqO]byte
	for row := 0; row < cmqV; row++ {
		h := sha256.New()
		h.Write([]byte("CMQ-OilRow:"))
		h.Write(seed)
		h.Write([]byte{byte(row)})
		sum := h.Sum(nil)
		copy(oilMat[row][:], sum[:cmqO])
	}

	// Compute public P3 upper-triangular oil block for each equation so quadratic oil terms cancel:
	// P3_e(o, o) = P1_e(O*o, O*o) + P2_e(O*o, o) in char 2.
	p3 := make([]byte, cmqP3Len)
	for eq := 0; eq < cmqM; eq++ {
		p1, p2 := expandCompactMQP12(seedP, eq)
		var quad [cmqO][cmqO]byte
		for i := 0; i < cmqV; i++ {
			for j := i; j < cmqV; j++ {
				c := p1[i][j]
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
				c := p2[i][l]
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

	var hdr4 [4]byte
	binary.BigEndian.PutUint16(hdr4[0:2], p.ThresholdNum)
	binary.BigEndian.PutUint16(hdr4[2:4], p.ThresholdDen)

	ch := sha256.New()
	ch.Write([]byte("CompactMQ-v1"))
	ch.Write(hdr4[:])
	ch.Write(seedP)
	ch.Write(p3)
	var committeeRoot [32]byte
	copy(committeeRoot[:], ch.Sum(nil))

	aggKey := make([]byte, 0, cmqAggSecretLen)
	aggKey = append(aggKey, hdr4[:]...)
	aggKey = append(aggKey, seedP...)
	for i := 0; i < cmqV; i++ {
		aggKey = append(aggKey, oilMat[i][:]...)
	}
	aggKey = append(aggKey, p3...)

	// Per-validator secret shares (used to sign authenticated partial votes into the aggregator)
	valKeys := make([][]byte, p.ThresholdDen)
	for i := uint16(0); i < p.ThresholdDen; i++ {
		vh := sha256.New()
		vh.Write([]byte("CompactMQ-ValShare:"))
		vh.Write(seed)
		var ibuf [2]byte
		binary.BigEndian.PutUint16(ibuf[:], i)
		vh.Write(ibuf[:])
		valKeys[i] = vh.Sum(nil)
	}

	return CommitteeKeys{
		CommitteeRoot: committeeRoot,
		ValidatorKeys: valKeys,
		AggregatorKey: aggKey,
	}, nil
}

func (p *CompactMQPlugin) SignVote(valIdx uint16, hdr CheckpointHeader, key []byte) ([]byte, error) {
	if valIdx >= p.ThresholdDen || len(key) == 0 {
		return nil, errors.New("invalid validator index or key")
	}
	vd := VoteDigest(hdr)
	h := sha256.New()
	h.Write([]byte("CMQ-PartialVote-v1"))
	var ibuf [2]byte
	binary.BigEndian.PutUint16(ibuf[:], valIdx)
	h.Write(ibuf[:])
	h.Write(key)
	h.Write(vd[:])
	return h.Sum(nil), nil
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
) ([32]byte, error) {
	for attempt := uint32(0); attempt < 256; attempt++ {
		var vp [cmqV]byte
		h := sha256.New()
		h.Write([]byte("CMQ-Vinegar:"))
		h.Write(seed)
		var abuf [4]byte
		binary.BigEndian.PutUint32(abuf[:], attempt)
		h.Write(abuf[:])
		copy(vp[:], h.Sum(nil)[:cmqV])

		var lin [cmqM][cmqO]byte
		var rhs [cmqM]byte
		for eq := 0; eq < cmqM; eq++ {
			// Constant term P1(vp, vp)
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

			// Linear term L_{eq, k}(vp)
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
		var out [32]byte
		// v = vp XOR (O * oSol)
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
	return [32]byte{}, errors.New("CompactMQ linear system solve exhausted attempts")
}

func (p *CompactMQPlugin) AggregateQC(hdr CheckpointHeader, votes map[uint16][]byte, aggregatorKey []byte) ([]byte, error) {
	if len(aggregatorKey) != cmqAggSecretLen {
		return nil, fmt.Errorf("invalid CompactMQ aggregator key length: got %d want %d", len(aggregatorKey), cmqAggSecretLen)
	}
	threshold := binary.BigEndian.Uint16(aggregatorKey[0:2])
	committeeN := binary.BigEndian.Uint16(aggregatorKey[2:4])
	if bits.OnesCount64(hdr.Bitmap) < int(threshold) {
		return nil, fmt.Errorf("insufficient quorum in bitmap: %d < %d", bits.OnesCount64(hdr.Bitmap), threshold)
	}
	if len(votes) < int(threshold) {
		return nil, fmt.Errorf("insufficient partial votes: %d < %d", len(votes), threshold)
	}
	for idx := uint16(0); idx < committeeN; idx++ {
		if (hdr.Bitmap&(1<<idx)) != 0 && len(votes[idx]) == 0 {
			return nil, fmt.Errorf("missing partial vote for validator %d in bitmap", idx)
		}
	}

	seedP := aggregatorKey[4:36]
	var oilMat [cmqV][cmqO]byte
	for i := 0; i < cmqV; i++ {
		copy(oilMat[i][:], aggregatorKey[36+i*cmqO:36+(i+1)*cmqO])
	}
	p3 := aggregatorKey[36+cmqV*cmqO:]

	// Bind deterministic salt from voteDigest + sorted partial votes
	vd := VoteDigest(hdr)
	sh := sha256.New()
	sh.Write([]byte("CMQ-Salt-v1"))
	sh.Write(vd[:])
	for idx := uint16(0); idx < committeeN; idx++ {
		if v, ok := votes[idx]; ok {
			sh.Write(v)
		}
	}
	salt := sh.Sum(nil)

	th := sha256.New()
	th.Write([]byte("CMQ-Target-v1"))
	th.Write(vd[:])
	th.Write(salt)
	target := th.Sum(nil)

	var p1s [cmqM][cmqV][cmqV]byte
	var p2s [cmqM][cmqV][cmqO]byte
	for eq := 0; eq < cmqM; eq++ {
		p1s[eq], p2s[eq] = expandCompactMQP12(seedP, eq)
	}

	s0, err := solveCompactMQVector(&p1s, &p2s, &oilMat, target[0:16], append([]byte("s0"), salt...))
	if err != nil {
		return nil, err
	}
	s1, err := solveCompactMQVector(&p1s, &p2s, &oilMat, target[16:32], append([]byte("s1"), salt...))
	if err != nil {
		return nil, err
	}

	qc := make([]byte, 0, cmqQCLen)
	qc = append(qc, aggregatorKey[0:4]...)
	qc = append(qc, seedP...)
	qc = append(qc, p3...)
	qc = append(qc, salt...)
	qc = append(qc, s0[:]...)
	qc = append(qc, s1[:]...)
	return qc, nil
}

func (p *CompactMQPlugin) VerifyQC(hdr CheckpointHeader, qcBytes []byte) (bool, uint64, error) {
	return VerifyInRV64IM(VerifyQCCompactMQBin, p.Info().MaxVerifyGas, hdr, qcBytes)
}
