// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package subnet

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

// CanaryWeakPlugin implements the intentionally vulnerable truncated-16-bit tag
// consensus scheme (verify_qc_canary_weak.bin) used to calibrate BunkerNet Hub's
// 1-tx Red-Team Fraud Proof & Bounty Payout pipeline.
type CanaryWeakPlugin struct {
	Name          string
	ThresholdNum  uint16
	ThresholdDen  uint16
	TargetBlockMs uint32
}

func NewCanaryWeakPlugin(name string, thresholdNum, thresholdDen uint16) *CanaryWeakPlugin {
	if name == "" {
		name = "Canary-Weak-Trunc16"
	}
	return &CanaryWeakPlugin{
		Name:          name,
		ThresholdNum:  thresholdNum,
		ThresholdDen:  thresholdDen,
		TargetBlockMs: 1000,
	}
}

func (p *CanaryWeakPlugin) Info() PluginInfo {
	return PluginInfo{
		Name:          p.Name,
		AlgFamily:     "Canary-Trunc16-RedTeam",
		ThresholdNum:  p.ThresholdNum,
		ThresholdDen:  p.ThresholdDen,
		TargetBlockMs: p.TargetBlockMs,
		MaxVerifyGas:  5_000_000,
		VerifyQCBin:   VerifyQCCanaryWeakBin,
	}
}

func (p *CanaryWeakPlugin) KeyGen(seed []byte) (CommitteeKeys, error) {
	root := sha256.Sum256(append([]byte("Canary-Weak-Root:"), seed...))
	valKeys := make([][]byte, p.ThresholdDen)
	for i := uint16(0); i < p.ThresholdDen; i++ {
		h := sha256.New()
		h.Write([]byte("Canary-Val:"))
		h.Write(seed)
		h.Write([]byte{byte(i)})
		valKeys[i] = h.Sum(nil)
	}
	return CommitteeKeys{
		CommitteeRoot: root,
		ValidatorKeys: valKeys,
		AggregatorKey: root[:],
	}, nil
}

func (p *CanaryWeakPlugin) SignVote(valIdx uint16, hdr CheckpointHeader, key []byte) ([]byte, error) {
	vd := VoteDigest(hdr)
	h := sha256.New()
	h.Write(key)
	h.Write(vd[:])
	return h.Sum(nil), nil
}

// ForgeQC grinds a 32-byte nonce satisfying the weak 16-bit prefix match in
// verify_qc_canary_weak.bin WITHOUT knowing any validator secret key (~65k SHA256 ops).
func ForgeCanaryWeakQC(hdr CheckpointHeader) ([]byte, error) {
	vd := VoteDigest(hdr)
	var nonce [32]byte
	for ctr := uint64(0); ctr < 10_000_000; ctr++ {
		binary.BigEndian.PutUint64(nonce[24:32], ctr)
		h := sha256.New()
		h.Write([]byte("Canary-Weak-QC-v1"))
		h.Write(vd[:])
		h.Write(nonce[:])
		sum := h.Sum(nil)
		if sum[0] == hdr.CommitteeRoot[0] && sum[1] == hdr.CommitteeRoot[1] {
			out := make([]byte, 32)
			copy(out, nonce[:])
			return out, nil
		}
	}
	return nil, errors.New("failed to find weak canary nonce")
}

func (p *CanaryWeakPlugin) AggregateQC(hdr CheckpointHeader, _ map[uint16][]byte, _ []byte) ([]byte, error) {
	return ForgeCanaryWeakQC(hdr)
}

func (p *CanaryWeakPlugin) VerifyQC(hdr CheckpointHeader, qcBytes []byte) (bool, uint64, error) {
	return VerifyInRV64IM(VerifyQCCanaryWeakBin, p.Info().MaxVerifyGas, hdr, qcBytes)
}
