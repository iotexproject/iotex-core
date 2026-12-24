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

const (
	wotsChains        = 67
	defaultXMSSHeight = 8 // 256 one-time WOTS-w16 leaves per validator (leaf index = hdr.Height)
)

// WOTSQuorumPlugin implements a stateful hash-based XMSS-w16 + Committee Merkle
// Proof QC scheme verified inside pure RV64IM (verify_qc_quorum.bin).
//
// Each validator owns an independent XMSS tree of 2^XMSSHeight one-time WOTS-w16
// keys; checkpoint height binds 1-to-1 to the WOTS leaf index so a one-time WOTS
// key is NEVER reused across checkpoints.
type WOTSQuorumPlugin struct {
	Name          string
	ThresholdNum  uint16
	ThresholdDen  uint16
	TargetBlockMs uint32
	XMSSHeight    uint8
}

func NewWOTSQuorumPlugin(name string, thresholdNum, thresholdDen uint16) *WOTSQuorumPlugin {
	if name == "" {
		name = "XMSS-Quorum"
	}
	return &WOTSQuorumPlugin{
		Name:          name,
		ThresholdNum:  thresholdNum,
		ThresholdDen:  thresholdDen,
		TargetBlockMs: 2000,
		XMSSHeight:    defaultXMSSHeight,
	}
}

func (p *WOTSQuorumPlugin) xmssHeight() uint8 {
	if p.XMSSHeight == 0 {
		return defaultXMSSHeight
	}
	return p.XMSSHeight
}

func (p *WOTSQuorumPlugin) Info() PluginInfo {
	return PluginInfo{
		Name:          p.Name,
		AlgFamily:     "XMSS-w16-Merkle-Quorum",
		ThresholdNum:  p.ThresholdNum,
		ThresholdDen:  p.ThresholdDen,
		TargetBlockMs: p.TargetBlockMs,
		MaxVerifyGas:  15_000_000,
		VerifyQCBin:   VerifyQCQuorumBin,
	}
}

func xmssWotsChainStep(valIdx uint16, leafIdx uint32, chainIdx, step byte, node [32]byte) [32]byte {
	var hdr [8]byte
	binary.BigEndian.PutUint16(hdr[0:2], valIdx)
	binary.BigEndian.PutUint32(hdr[2:6], leafIdx)
	hdr[6] = chainIdx
	hdr[7] = step
	h := sha256.New()
	h.Write([]byte("BN-XMSS-CH"))
	h.Write(hdr[:])
	h.Write(node[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func xmssWotsSecretLeaf(valSeed []byte, valIdx uint16, leafIdx uint32, chainIdx byte) [32]byte {
	var hdr [7]byte
	binary.BigEndian.PutUint16(hdr[0:2], valIdx)
	binary.BigEndian.PutUint32(hdr[2:6], leafIdx)
	hdr[6] = chainIdx
	h := sha256.New()
	h.Write([]byte("BN-XMSS-SK"))
	h.Write(hdr[:])
	h.Write(valSeed)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func xmssWotsPubKey(valSeed []byte, valIdx uint16, leafIdx uint32) [32]byte {
	var hdr [6]byte
	binary.BigEndian.PutUint16(hdr[0:2], valIdx)
	binary.BigEndian.PutUint32(hdr[2:6], leafIdx)
	pkH := sha256.New()
	pkH.Write([]byte("BN-XMSS-PK"))
	pkH.Write(hdr[:])
	for i := 0; i < wotsChains; i++ {
		node := xmssWotsSecretLeaf(valSeed, valIdx, leafIdx, byte(i))
		for step := 0; step < 15; step++ {
			node = xmssWotsChainStep(valIdx, leafIdx, byte(i), byte(step), node)
		}
		pkH.Write(node[:])
	}
	var out [32]byte
	copy(out[:], pkH.Sum(nil))
	return out
}

func xmssLeafHash(valIdx uint16, leafIdx uint32, wotsPK [32]byte) [32]byte {
	var hdr [6]byte
	binary.BigEndian.PutUint16(hdr[0:2], valIdx)
	binary.BigEndian.PutUint32(hdr[2:6], leafIdx)
	h := sha256.New()
	h.Write([]byte("BN-XMSS-LEAF"))
	h.Write(hdr[:])
	h.Write(wotsPK[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func xmssWotsSign(valSeed []byte, valIdx uint16, leafIdx uint32, msg [32]byte) []byte {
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
		node := xmssWotsSecretLeaf(valSeed, valIdx, leafIdx, byte(i))
		for step := byte(0); step < digits[i]; step++ {
			node = xmssWotsChainStep(valIdx, leafIdx, byte(i), step, node)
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

func xmssValLeaf(threshold, n, idx uint16, xmssH uint8, xmssRoot [32]byte) [32]byte {
	var buf [7]byte
	binary.BigEndian.PutUint16(buf[0:2], threshold)
	binary.BigEndian.PutUint16(buf[2:4], n)
	binary.BigEndian.PutUint16(buf[4:6], idx)
	buf[6] = xmssH
	h := sha256.New()
	h.Write([]byte("BN-XMSS-VAL"))
	h.Write(buf[:])
	h.Write(xmssRoot[:])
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
// LightClientRegistry header + qcBytes) for numSigs signers.
func quorumFrameSize(numSigs uint16, commDepth int, xmssH uint8) int {
	return 128 + 8 + int(numSigs)*(2+int(xmssH)*32+commDepth*32+wotsChains*32)
}

// AggregatorKey layout for WOTSQuorumPlugin (PUBLIC Merkle leaves only; holds NO secrets!):
//
//	threshold(2) || n(2) || commDepth(1) || xmssHeight(1) || xmssLeaves[n * (1<<xmssHeight) * 32]
func (p *WOTSQuorumPlugin) KeyGen(seed []byte) (CommitteeKeys, error) {
	xmssH := p.xmssHeight()
	if p.ThresholdNum == 0 || p.ThresholdDen == 0 || p.ThresholdNum > p.ThresholdDen || p.ThresholdDen > 64 || xmssH == 0 || xmssH > 16 {
		return CommitteeKeys{}, errors.New("invalid XMSS quorum threshold parameters")
	}
	_, commDepth := nextPow2(int(p.ThresholdDen))
	if frameSize := quorumFrameSize(p.ThresholdNum, commDepth, xmssH); frameSize > rv64im.MaxSandboxInputBytes {
		return CommitteeKeys{}, fmt.Errorf("XMSS quorum threshold=%d (depth=%d, xmssH=%d) frame size %d exceeds RV64IM sandbox MaxInputBytes (%d); use CompactMQ for larger committees",
			p.ThresholdNum, commDepth, xmssH, frameSize, rv64im.MaxSandboxInputBytes)
	}
	numLeaves := 1 << xmssH
	valKeys := make([][]byte, p.ThresholdDen)
	valLeaves := make([][32]byte, p.ThresholdDen)
	aggKey := make([]byte, 0, 6+int(p.ThresholdDen)*numLeaves*32)
	var hdr6 [6]byte
	binary.BigEndian.PutUint16(hdr6[0:2], p.ThresholdNum)
	binary.BigEndian.PutUint16(hdr6[2:4], p.ThresholdDen)
	hdr6[4] = byte(commDepth)
	hdr6[5] = xmssH
	aggKey = append(aggKey, hdr6[:]...)

	for i := uint16(0); i < p.ThresholdDen; i++ {
		h := sha256.New()
		h.Write([]byte("BN-XMSS-QUORUM-SK:"))
		h.Write(seed)
		var ibuf [2]byte
		binary.BigEndian.PutUint16(ibuf[:], i)
		h.Write(ibuf[:])
		valKeys[i] = h.Sum(nil)

		xmssLeaves := make([][32]byte, numLeaves)
		for l := uint32(0); l < uint32(numLeaves); l++ {
			wotsPK := xmssWotsPubKey(valKeys[i], i, l)
			xmssLeaves[l] = xmssLeafHash(i, l, wotsPK)
			aggKey = append(aggKey, xmssLeaves[l][:]...)
		}
		xmssRoot, _, _ := buildQuorumTree(xmssLeaves)
		valLeaves[i] = xmssValLeaf(p.ThresholdNum, p.ThresholdDen, i, xmssH, xmssRoot)
	}
	root, _, _ := buildQuorumTree(valLeaves)

	return CommitteeKeys{
		CommitteeRoot: root,
		ValidatorKeys: valKeys,
		AggregatorKey: aggKey,
	}, nil
}

func (p *WOTSQuorumPlugin) SignVote(valIdx uint16, hdr CheckpointHeader, key []byte) ([]byte, error) {
	xmssH := p.xmssHeight()
	if valIdx >= p.ThresholdDen || len(key) == 0 {
		return nil, errors.New("invalid validator index or key")
	}
	maxLeaves := uint64(1) << xmssH
	if hdr.Height >= maxLeaves {
		return nil, fmt.Errorf("checkpoint height %d exceeds XMSS leaf capacity %d", hdr.Height, maxLeaves)
	}
	leafIdx := uint32(hdr.Height)
	vd := VoteDigest(hdr)
	var ibuf [6]byte
	binary.BigEndian.PutUint16(ibuf[0:2], valIdx)
	binary.BigEndian.PutUint32(ibuf[2:6], leafIdx)
	h := sha256.New()
	h.Write([]byte("BN-XMSS-VOTE"))
	h.Write(ibuf[:])
	h.Write(vd[:])
	var valMsg [32]byte
	copy(valMsg[:], h.Sum(nil))
	return xmssWotsSign(key, valIdx, leafIdx, valMsg), nil
}

func (p *WOTSQuorumPlugin) AggregateQC(hdr CheckpointHeader, votes map[uint16][]byte, aggregatorKey []byte) ([]byte, error) {
	if len(aggregatorKey) < 6 {
		return nil, errors.New("invalid XMSS quorum aggregator key")
	}
	threshold := binary.BigEndian.Uint16(aggregatorKey[0:2])
	committeeN := binary.BigEndian.Uint16(aggregatorKey[2:4])
	commDepth := int(aggregatorKey[4])
	xmssH := aggregatorKey[5]
	if xmssH == 0 || xmssH > 16 {
		return nil, errors.New("invalid XMSS height in aggregator key")
	}
	numLeaves := 1 << xmssH
	expectedLen := 6 + int(committeeN)*numLeaves*32
	if len(aggregatorKey) != expectedLen {
		return nil, fmt.Errorf("XMSS aggregator key length mismatch: got %d want %d", len(aggregatorKey), expectedLen)
	}
	if hdr.Height >= uint64(numLeaves) {
		return nil, fmt.Errorf("checkpoint height %d exceeds XMSS leaf capacity %d", hdr.Height, numLeaves)
	}
	leafIdx := int(hdr.Height)

	numSigs := uint16(bits.OnesCount64(hdr.Bitmap))
	if numSigs < threshold {
		return nil, fmt.Errorf("insufficient quorum: %d < %d", numSigs, threshold)
	}
	if frameSize := quorumFrameSize(numSigs, commDepth, xmssH); frameSize > rv64im.MaxSandboxInputBytes {
		return nil, fmt.Errorf("XMSS quorum frame size %d for %d signers exceeds RV64IM MaxInputBytes (%d)",
			frameSize, numSigs, rv64im.MaxSandboxInputBytes)
	}

	valXMSSLevels := make([][][][32]byte, committeeN)
	valLeaves := make([][32]byte, committeeN)
	pos := 6
	for i := uint16(0); i < committeeN; i++ {
		leaves := make([][32]byte, numLeaves)
		for l := 0; l < numLeaves; l++ {
			copy(leaves[l][:], aggregatorKey[pos:pos+32])
			pos += 32
		}
		xmssRoot, levels, _ := buildQuorumTree(leaves)
		valXMSSLevels[i] = levels
		valLeaves[i] = xmssValLeaf(threshold, committeeN, i, xmssH, xmssRoot)
	}
	_, commLevels, gotDepth := buildQuorumTree(valLeaves)
	if gotDepth != commDepth {
		return nil, errors.New("quorum tree depth mismatch")
	}

	entrySize := 2 + int(xmssH)*32 + commDepth*32 + wotsChains*32
	qc := make([]byte, 0, 8+int(numSigs)*entrySize)
	var hdr8 [8]byte
	binary.BigEndian.PutUint16(hdr8[0:2], threshold)
	binary.BigEndian.PutUint16(hdr8[2:4], committeeN)
	binary.BigEndian.PutUint16(hdr8[4:6], numSigs)
	hdr8[6] = byte(commDepth)
	hdr8[7] = xmssH
	qc = append(qc, hdr8[:]...)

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

		curLeaf := leafIdx
		for d := 0; d < int(xmssH); d++ {
			sib := curLeaf ^ 1
			qc = append(qc, valXMSSLevels[idx][d][sib][:]...)
			curLeaf >>= 1
		}

		curVal := int(idx)
		for d := 0; d < commDepth; d++ {
			sib := curVal ^ 1
			qc = append(qc, commLevels[d][sib][:]...)
			curVal >>= 1
		}
		qc = append(qc, sig...)
	}
	return qc, nil
}

func (p *WOTSQuorumPlugin) VerifyQC(hdr CheckpointHeader, qcBytes []byte) (bool, uint64, error) {
	return VerifyInRV64IM(VerifyQCQuorumBin, p.Info().MaxVerifyGas, hdr, qcBytes)
}
