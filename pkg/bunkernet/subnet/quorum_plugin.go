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

const wotsChains = 67

// WOTSQuorumPlugin implements a hash-based WOTS-w16 + Committee Merkle Proof QC
// scheme verified inside pure RV64IM (verify_qc_quorum.bin). Used by community
// subnets such as Alice Subnet (#0x9002) and Bob Subnet (#0x9003).
type WOTSQuorumPlugin struct {
	Name          string
	ThresholdNum  uint16
	ThresholdDen  uint16
	TargetBlockMs uint32
}

func NewWOTSQuorumPlugin(name string, thresholdNum, thresholdDen uint16) *WOTSQuorumPlugin {
	if name == "" {
		name = "WOTS-Quorum"
	}
	return &WOTSQuorumPlugin{
		Name:          name,
		ThresholdNum:  thresholdNum,
		ThresholdDen:  thresholdDen,
		TargetBlockMs: 2000,
	}
}

func (p *WOTSQuorumPlugin) Info() PluginInfo {
	return PluginInfo{
		Name:          p.Name,
		AlgFamily:     "WOTS-w16-Merkle-Quorum",
		ThresholdNum:  p.ThresholdNum,
		ThresholdDen:  p.ThresholdDen,
		TargetBlockMs: p.TargetBlockMs,
		MaxVerifyGas:  15_000_000,
		VerifyQCBin:   VerifyQCQuorumBin,
	}
}

func wotsChainStep(chainIdx, step byte, node [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("BN-WOTS16-CH"))
	h.Write([]byte{chainIdx, step})
	h.Write(node[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func wotsSecretLeaf(secret []byte, chainIdx byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("BN-WOTS16-SK"))
	h.Write([]byte{chainIdx})
	h.Write(secret)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func wotsPubKey(secret []byte) [32]byte {
	pkH := sha256.New()
	pkH.Write([]byte("BN-WOTS16-PK"))
	for i := 0; i < wotsChains; i++ {
		node := wotsSecretLeaf(secret, byte(i))
		for step := 0; step < 15; step++ {
			node = wotsChainStep(byte(i), byte(step), node)
		}
		pkH.Write(node[:])
	}
	var out [32]byte
	copy(out[:], pkH.Sum(nil))
	return out
}

func wotsSign(secret []byte, msg [32]byte) []byte {
	var digits [wotsChains]byte
	var csum uint32
	for i := 0; i < 32; i++ {
		hi := msg[i] >> 4
		lo := msg[i] & 0x0f
		digits[i*2] = hi
		digits[i*2+1] = lo
		csum += uint32(15-hi) + uint32(15-lo)
	}
	digits[64] = byte((csum >> 8) & 0x0f)
	digits[65] = byte((csum >> 4) & 0x0f)
	digits[66] = byte(csum & 0x0f)

	sig := make([]byte, wotsChains*32)
	for i := 0; i < wotsChains; i++ {
		node := wotsSecretLeaf(secret, byte(i))
		for step := byte(0); step < digits[i]; step++ {
			node = wotsChainStep(byte(i), step, node)
		}
		copy(sig[i*32:(i+1)*32], node[:])
	}
	return sig
}

func quorumNodeHash(a, b [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("BN-NODE"))
	h.Write(a[:])
	h.Write(b[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func quorumValLeaf(threshold, n, idx uint16, pk [32]byte) [32]byte {
	var buf [6]byte
	binary.BigEndian.PutUint16(buf[0:2], threshold)
	binary.BigEndian.PutUint16(buf[2:4], n)
	binary.BigEndian.PutUint16(buf[4:6], idx)
	h := sha256.New()
	h.Write([]byte("BN-VAL-LEAF"))
	h.Write(buf[:])
	h.Write(pk[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func nextPow2(n int) (int, int) {
	size := 1
	depth := 0
	for size < n {
		size <<= 1
		depth++
	}
	return size, depth
}

func buildQuorumTree(leaves [][32]byte) ([32]byte, [][][32]byte, int) {
	size, depth := nextPow2(len(leaves))
	levels := make([][][32]byte, depth+1)
	levels[0] = make([][32]byte, size)
	copy(levels[0], leaves)
	for d := 0; d < depth; d++ {
		cur := levels[d]
		next := make([][32]byte, len(cur)/2)
		for i := range next {
			next[i] = quorumNodeHash(cur[i*2], cur[i*2+1])
		}
		levels[d+1] = next
	}
	return levels[depth][0], levels, depth
}

// quorumFrameSize returns the exact RV64IM VerifyQC input frame length (128-byte
// LightClientRegistry header + qcBytes) for numSigs signers at Merkle depth.
func quorumFrameSize(numSigs uint16, depth int) int {
	return 128 + 7 + int(numSigs)*(2+32+depth*32+wotsChains*32)
}

// AggregatorKey layout for WOTSQuorumPlugin:
//
//	threshold(2) || n(2) || depth(1) || pk[0..n](32*n)
func (p *WOTSQuorumPlugin) KeyGen(seed []byte) (CommitteeKeys, error) {
	if p.ThresholdNum == 0 || p.ThresholdDen == 0 || p.ThresholdNum > p.ThresholdDen || p.ThresholdDen > 64 {
		return CommitteeKeys{}, errors.New("invalid WOTS quorum threshold parameters")
	}
	_, depth := nextPow2(int(p.ThresholdDen))
	if frameSize := quorumFrameSize(p.ThresholdNum, depth); frameSize > rv64im.MaxSandboxInputBytes {
		return CommitteeKeys{}, fmt.Errorf("WOTS quorum threshold=%d (depth=%d) frame size %d exceeds RV64IM sandbox MaxInputBytes (%d); use CompactMQ for larger committees",
			p.ThresholdNum, depth, frameSize, rv64im.MaxSandboxInputBytes)
	}
	valKeys := make([][]byte, p.ThresholdDen)
	pks := make([][32]byte, p.ThresholdDen)
	leaves := make([][32]byte, p.ThresholdDen)
	for i := uint16(0); i < p.ThresholdDen; i++ {
		h := sha256.New()
		h.Write([]byte("BN-WOTS-QUORUM-SK:"))
		h.Write(seed)
		var ibuf [2]byte
		binary.BigEndian.PutUint16(ibuf[:], i)
		h.Write(ibuf[:])
		valKeys[i] = h.Sum(nil)
		pks[i] = wotsPubKey(valKeys[i])
		leaves[i] = quorumValLeaf(p.ThresholdNum, p.ThresholdDen, i, pks[i])
	}
	root, _, depth := buildQuorumTree(leaves)

	aggKey := make([]byte, 5+int(p.ThresholdDen)*32)
	binary.BigEndian.PutUint16(aggKey[0:2], p.ThresholdNum)
	binary.BigEndian.PutUint16(aggKey[2:4], p.ThresholdDen)
	aggKey[4] = byte(depth)
	for i := 0; i < int(p.ThresholdDen); i++ {
		copy(aggKey[5+i*32:5+(i+1)*32], pks[i][:])
	}

	return CommitteeKeys{
		CommitteeRoot: root,
		ValidatorKeys: valKeys,
		AggregatorKey: aggKey,
	}, nil
}

func (p *WOTSQuorumPlugin) SignVote(valIdx uint16, hdr CheckpointHeader, key []byte) ([]byte, error) {
	if valIdx >= p.ThresholdDen || len(key) == 0 {
		return nil, errors.New("invalid validator index or key")
	}
	vd := VoteDigest(hdr)
	var ibuf [2]byte
	binary.BigEndian.PutUint16(ibuf[:], valIdx)
	h := sha256.New()
	h.Write([]byte("BN-QUORUM-VOTE"))
	h.Write(ibuf[:])
	h.Write(vd[:])
	var valMsg [32]byte
	copy(valMsg[:], h.Sum(nil))
	return wotsSign(key, valMsg), nil
}

func (p *WOTSQuorumPlugin) AggregateQC(hdr CheckpointHeader, votes map[uint16][]byte, aggregatorKey []byte) ([]byte, error) {
	if len(aggregatorKey) < 5 {
		return nil, errors.New("invalid quorum aggregator key")
	}
	threshold := binary.BigEndian.Uint16(aggregatorKey[0:2])
	committeeN := binary.BigEndian.Uint16(aggregatorKey[2:4])
	depth := int(aggregatorKey[4])
	if len(aggregatorKey) != 5+int(committeeN)*32 {
		return nil, errors.New("quorum aggregator key length mismatch")
	}

	numSigs := uint16(bits.OnesCount64(hdr.Bitmap))
	if numSigs < threshold {
		return nil, fmt.Errorf("insufficient quorum: %d < %d", numSigs, threshold)
	}
	if frameSize := quorumFrameSize(numSigs, depth); frameSize > rv64im.MaxSandboxInputBytes {
		return nil, fmt.Errorf("WOTS quorum frame size %d for %d signers exceeds RV64IM MaxInputBytes (%d)",
			frameSize, numSigs, rv64im.MaxSandboxInputBytes)
	}

	pks := make([][32]byte, committeeN)
	leaves := make([][32]byte, committeeN)
	for i := uint16(0); i < committeeN; i++ {
		copy(pks[i][:], aggregatorKey[5+int(i)*32:5+(int(i)+1)*32])
		leaves[i] = quorumValLeaf(threshold, committeeN, i, pks[i])
	}
	_, levels, gotDepth := buildQuorumTree(leaves)
	if gotDepth != depth {
		return nil, errors.New("quorum tree depth mismatch")
	}

	entrySize := 2 + 32 + depth*32 + wotsChains*32
	qc := make([]byte, 0, 7+int(numSigs)*entrySize)
	var hdr7 [7]byte
	binary.BigEndian.PutUint16(hdr7[0:2], threshold)
	binary.BigEndian.PutUint16(hdr7[2:4], committeeN)
	binary.BigEndian.PutUint16(hdr7[4:6], numSigs)
	hdr7[6] = byte(depth)
	qc = append(qc, hdr7[:]...)

	for idx := uint16(0); idx < committeeN; idx++ {
		if (hdr.Bitmap & (1 << idx)) == 0 {
			continue
		}
		sig := votes[idx]
		if len(sig) != wotsChains*32 {
			return nil, fmt.Errorf("missing or invalid WOTS vote for validator %d", idx)
		}
		var ibuf [2]byte
		binary.BigEndian.PutUint16(ibuf[:], idx)
		qc = append(qc, ibuf[:]...)
		qc = append(qc, pks[idx][:]...)

		curIdx := int(idx)
		for d := 0; d < depth; d++ {
			sibIdx := curIdx ^ 1
			qc = append(qc, levels[d][sibIdx][:]...)
			curIdx >>= 1
		}
		qc = append(qc, sig...)
	}
	return qc, nil
}

func (p *WOTSQuorumPlugin) VerifyQC(hdr CheckpointHeader, qcBytes []byte) (bool, uint64, error) {
	return VerifyInRV64IM(VerifyQCQuorumBin, p.Info().MaxVerifyGas, hdr, qcBytes)
}
