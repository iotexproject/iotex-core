// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package subnet

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

func TestCompiledRV64IMVerifyQCBinariesValid(t *testing.T) {
	for name, bin := range map[string][]byte{
		"verify_qc_compact_mq":  VerifyQCCompactMQBin,
		"verify_qc_quorum":      VerifyQCQuorumBin,
		"verify_qc_canary_weak": VerifyQCCanaryWeakBin,
	} {
		require.NotEmpty(t, bin, name)
		require.NoError(t, rv64im.ValidateCode(bin), "RV64IM ValidateCode failed for %s", name)
		t.Logf("%s: %d bytes (pure RV64IM validated)", name, len(bin))
	}
}

func TestCompactMQPluginRV64IMParity(t *testing.T) {
	r := require.New(t)
	plugin := NewCompactMQPlugin("CompactMQ", 3, 4)
	keys, err := plugin.KeyGen([]byte("compactmq-flagship-subnet-seed-01"))
	r.NoError(err)

	hdr := CheckpointHeader{
		CommitteeRoot: keys.CommitteeRoot,
		SubnetID:      0x9001,
		Height:        42,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("compactmq-block-42")),
		OutboxRoot:    sha256.Sum256([]byte("compactmq-outbox-42")),
		Bitmap:        0b0111, // 3 of 4
	}
	votes := make(map[uint16][]byte)
	for _, idx := range []uint16{0, 1, 2} {
		v, err := plugin.SignVote(idx, hdr, keys.ValidatorKeys[idx])
		r.NoError(err)
		votes[idx] = v
	}

	qc, err := plugin.AggregateQC(hdr, votes, keys.AggregatorKey)
	r.NoError(err)
	r.Equal(cmqQCLen, len(qc))

	valid, gasUsed, err := plugin.VerifyQC(hdr, qc)
	r.NoError(err)
	r.True(valid, "CompactMQ QC must verify inside pure RV64IM")
	r.Less(gasUsed, plugin.Info().MaxVerifyGas)
	t.Logf("CompactMQ (0x9001): qcBytes=%d B, RV64IM verifyGas=%d", len(qc), gasUsed)

	// Negative 1: bit-flip s0 -> must fail!
	badQC := append([]byte(nil), qc...)
	badQC[len(badQC)-1] ^= 0x01
	validBad, _, err := plugin.VerifyQC(hdr, badQC)
	r.NoError(err)
	r.False(validBad, "tampered CompactMQ vector must fail")

	// Negative 2: wrong blockHash -> must fail!
	badHdr := hdr
	badHdr.BlockHash[0] ^= 0xff
	validBadHdr, _, err := plugin.VerifyQC(badHdr, qc)
	r.NoError(err)
	r.False(validBadHdr, "mismatched blockHash must fail")

	// Negative 3: insufficient quorum in bitmap -> must fail!
	lowBitmapHdr := hdr
	lowBitmapHdr.Bitmap = 0b0011 // only 2 of 4
	validLow, _, err := plugin.VerifyQC(lowBitmapHdr, qc)
	r.NoError(err)
	r.False(validLow, "quorum below threshold must fail")
}

func TestWOTSQuorumPluginRV64IMParity(t *testing.T) {
	r := require.New(t)
	plugin := NewWOTSQuorumPlugin("Alice-WOTS-Quorum", 3, 4)
	keys, err := plugin.KeyGen([]byte("alice-subnet-seed-02"))
	r.NoError(err)

	hdr := CheckpointHeader{
		CommitteeRoot: keys.CommitteeRoot,
		SubnetID:      0x9002,
		Height:        17,
		Round:         1,
		BlockHash:     sha256.Sum256([]byte("alice-block-17")),
		OutboxRoot:    sha256.Sum256([]byte("alice-outbox-17")),
		Bitmap:        0b1011, // validators 0, 1, 3
	}
	votes := make(map[uint16][]byte)
	for _, idx := range []uint16{0, 1, 3} {
		v, err := plugin.SignVote(idx, hdr, keys.ValidatorKeys[idx])
		r.NoError(err)
		votes[idx] = v
	}

	qc, err := plugin.AggregateQC(hdr, votes, keys.AggregatorKey)
	r.NoError(err)

	valid, gasUsed, err := plugin.VerifyQC(hdr, qc)
	r.NoError(err)
	r.True(valid, "WOTS-Quorum QC must verify inside pure RV64IM")
	r.Less(gasUsed, plugin.Info().MaxVerifyGas)
	t.Logf("WOTS-Quorum (0x9002): qcBytes=%d B, RV64IM verifyGas=%d", len(qc), gasUsed)

	// Negative: flip 1 bit in a WOTS signature -> must fail!
	badQC := append([]byte(nil), qc...)
	badQC[len(badQC)-10] ^= 0x80
	validBad, _, err := plugin.VerifyQC(hdr, badQC)
	r.NoError(err)
	r.False(validBad, "tampered WOTS quorum signature must fail")

	// Oversized WOTS quorum (> 5 signers exceeds RV64IM 12 KiB input frame) must be rejected at KeyGen.
	oversized := NewWOTSQuorumPlugin("TooBig-WOTS", 6, 8)
	_, err = oversized.KeyGen([]byte("oversized-seed"))
	r.Error(err, "WOTS quorum exceeding RV64IM MaxInputBytes must fail explicitly")
}

func TestCanaryWeakRedTeamForgeryInRV64IM(t *testing.T) {
	r := require.New(t)
	plugin := NewCanaryWeakPlugin("Canary-Weak", 3, 4)
	keys, err := plugin.KeyGen([]byte("canary-weak-seed-04"))
	r.NoError(err)

	hdrA := CheckpointHeader{
		CommitteeRoot: keys.CommitteeRoot,
		SubnetID:      0x9004,
		Height:        5,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("canary-fork-A")),
		OutboxRoot:    sha256.Sum256([]byte("canary-outbox-A")),
		Bitmap:        0b0111,
	}
	hdrB := hdrA
	hdrB.Round = 1
	hdrB.BlockHash = sha256.Sum256([]byte("canary-fork-B"))

	qcA, err := ForgeCanaryWeakQC(hdrA)
	r.NoError(err)
	qcB, err := ForgeCanaryWeakQC(hdrB)
	r.NoError(err)

	validA, gasA, err := plugin.VerifyQC(hdrA, qcA)
	r.NoError(err)
	r.True(validA)
	validB, gasB, err := plugin.VerifyQC(hdrB, qcB)
	r.NoError(err)
	r.True(validB)
	t.Logf("Canary-Weak (0x9004) forged conflicting QCs in RV64IM: qcBytes=%d B, gasA=%d, gasB=%d", len(qcA), gasA, gasB)
}

func TestSidecarUnixSocketIPC(t *testing.T) {
	r := require.New(t)
	plugin := NewCompactMQPlugin("CompactMQ-Sidecar-Test", 3, 4)
	keys, err := plugin.KeyGen([]byte("sidecar-ipc-seed"))
	r.NoError(err)

	tmpDir, err := os.MkdirTemp("/tmp", "bn-sc-*")
	r.NoError(err)
	defer os.RemoveAll(tmpDir)
	sockPath := filepath.Join(tmpDir, "sidecar.sock")
	srv, err := StartSidecarServer(sockPath, plugin, keys)
	r.NoError(err)
	defer srv.Close()

	client := DialSidecar(sockPath)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	info, err := client.Info(ctx)
	r.NoError(err)
	r.Equal("CompactMQ-Sidecar-Test", info.Name)
	r.Equal("CompactMQ-GF256", info.AlgFamily)
	r.Equal(len(VerifyQCCompactMQBin), len(info.VerifyQCBin))

	hdr := CheckpointHeader{
		CommitteeRoot: keys.CommitteeRoot,
		SubnetID:      0x9001,
		Height:        1,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("sidecar-blk-1")),
		OutboxRoot:    sha256.Sum256([]byte("sidecar-out-1")),
		Bitmap:        0b1110,
	}
	votes := make(map[uint16][]byte)
	for _, idx := range []uint16{1, 2, 3} {
		sig, err := client.SignVote(ctx, idx, hdr)
		r.NoError(err)
		votes[idx] = sig
	}
	qc, err := client.AggregateQC(ctx, hdr, votes)
	r.NoError(err)
	valid, gas, err := client.VerifyQC(ctx, hdr, qc)
	r.NoError(err)
	r.True(valid)
	r.Greater(gas, uint64(0))
	t.Logf("Unix-socket Sidecar IPC PASS: qcBytes=%d B, verifyGas=%d", len(qc), gas)
}
