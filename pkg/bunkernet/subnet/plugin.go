// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package subnet implements the BunkerNet v2 Pluggable Consensus Subnet SDK:
//   - ConsensusCryptoPlugin interface (Info / KeyGen / SignVote / AggregateQC / VerifyQC)
//   - Embedded pure-RV64IM VerifyQC binaries (CompactMQ, WOTS-Quorum, Canary-Weak)
//   - Isolated Unix-domain-socket JSON-RPC Sidecar (ServeSidecar / DialSidecar)
//   - Live Hub <-> Subnet PQ-ICM Relayer
package subnet

import (
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

//go:embed testdata/verify_qc_compact_mq.bin
var VerifyQCCompactMQBin []byte

//go:embed testdata/verify_qc_quorum.bin
var VerifyQCQuorumBin []byte

//go:embed testdata/verify_qc_canary_weak.bin
var VerifyQCCanaryWeakBin []byte

// PluginInfo describes a pluggable PQ consensus signature scheme.
type PluginInfo struct {
	Name          string `json:"name"`
	AlgFamily     string `json:"algFamily"`
	ThresholdNum  uint16 `json:"thresholdNum"`
	ThresholdDen  uint16 `json:"thresholdDen"`
	TargetBlockMs uint32 `json:"targetBlockMs"`
	MaxVerifyGas  uint64 `json:"maxVerifyGas"`
	VerifyQCBin   []byte `json:"verifyQCBin"`
}

// CheckpointHeader is the canonical header committed in a subnet QC and verified
// inside BunkerNet Hub's LightClientRegistry (0x67000C RV64IM sandbox).
type CheckpointHeader struct {
	CommitteeRoot common.Hash `json:"committeeRoot"`
	SubnetID      uint32      `json:"subnetId"`
	Height        uint64      `json:"height"`
	Round         uint64      `json:"round"`
	BlockHash     common.Hash `json:"blockHash"`
	OutboxRoot    common.Hash `json:"outboxRoot"`
	Bitmap        uint64      `json:"bitmap"`
}

// CommitteeKeys holds the generated committee commitment and per-validator keys.
type CommitteeKeys struct {
	CommitteeRoot common.Hash
	ValidatorKeys [][]byte
	AggregatorKey []byte
}

// ConsensusCryptoPlugin is the 4-function BunkerNet Subnet SDK interface.
type ConsensusCryptoPlugin interface {
	Info() PluginInfo
	KeyGen(seed []byte) (CommitteeKeys, error)
	SignVote(valIdx uint16, hdr CheckpointHeader, key []byte) ([]byte, error)
	AggregateQC(hdr CheckpointHeader, votes map[uint16][]byte, aggregatorKey []byte) ([]byte, error)
	VerifyQC(hdr CheckpointHeader, qcBytes []byte) (valid bool, gasUsed uint64, err error)
}

// EncodeQCFrame encodes CheckpointHeader + qcBytes into the exact byte layout
// passed by LightClientRegistry.encodeQCFrame to 0x67000C.
func EncodeQCFrame(hdr CheckpointHeader, qcBytes []byte) []byte {
	frame := make([]byte, 128+len(qcBytes))
	copy(frame[0:32], hdr.CommitteeRoot[:])
	binary.BigEndian.PutUint32(frame[32:36], hdr.SubnetID)
	binary.BigEndian.PutUint64(frame[36:44], hdr.Height)
	binary.BigEndian.PutUint64(frame[44:52], hdr.Round)
	copy(frame[52:84], hdr.BlockHash[:])
	copy(frame[84:116], hdr.OutboxRoot[:])
	binary.BigEndian.PutUint64(frame[116:124], hdr.Bitmap)
	binary.BigEndian.PutUint32(frame[124:128], uint32(len(qcBytes)))
	copy(frame[128:], qcBytes)
	return frame
}

// VoteDigest computes SHA256("BunkerNet-QC-v1" || frame[0..124]), matching all
// compiled RV64IM VerifyQC binaries.
func VoteDigest(hdr CheckpointHeader) [32]byte {
	frame := EncodeQCFrame(hdr, nil)
	h := sha256.New()
	h.Write([]byte("BunkerNet-QC-v1"))
	h.Write(frame[:124])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// VerifyInRV64IM executes a compiled RV64IM VerifyQC binary against hdr + qcBytes
// using the exact same deterministic sandbox engine as BunkerNet Hub 0x67000C.
func VerifyInRV64IM(code []byte, maxGas uint64, hdr CheckpointHeader, qcBytes []byte) (bool, uint64, error) {
	if len(code) == 0 {
		return false, 0, fmt.Errorf("empty RV64IM VerifyQC binary")
	}
	if maxGas == 0 {
		maxGas = 20_000_000
	}
	frame := EncodeQCFrame(hdr, qcBytes)
	res := rv64im.Execute(code, frame, maxGas)
	if res.Trap != nil {
		return false, res.GasUsed, res.Trap
	}
	return res.Success && res.Valid, res.GasUsed, nil
}
