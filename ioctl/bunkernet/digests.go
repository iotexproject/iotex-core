// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

// DigestsReport contains computed IIP-67 transcripts for self-tests and whitehat targets.
type DigestsReport struct {
	ChainID        uint64 `json:"chainId"`
	SchemeID       uint16 `json:"schemeId"`
	SelfTestA      string `json:"selfTestDigestA,omitempty"`
	SelfTestB      string `json:"selfTestDigestB,omitempty"`
	TargetDigest   string `json:"targetDigest,omitempty"`
	ConfigHash     string `json:"configHash,omitempty"`
	AnchorBlock    uint64 `json:"anchorBlock,omitempty"`
	AnchorHash     string `json:"anchorHash,omitempty"`
	VaultID        uint64 `json:"vaultId,omitempty"`
	ChallengerAddr string `json:"challenger,omitempty"`
}

// ComputeSelfTestDigests calculates IIP-67 SelfTestA and SelfTestB digests for an anchor block hash.
func ComputeSelfTestDigests(chainID uint64, schemeID uint16, anchorHash [32]byte, pubkey []byte) DigestsReport {
	a, b := bn.SelfTestDigests(chainID, schemeID, common.Hash(anchorHash), pubkey)
	return DigestsReport{
		ChainID:    chainID,
		SchemeID:   schemeID,
		SelfTestA:  EncodeHex(a[:]),
		SelfTestB:  EncodeHex(b[:]),
		AnchorHash: EncodeHex(anchorHash[:]),
	}
}

// ComputeTargetDigest calculates the IIP-67 EUF-CMA TargetDigest for a challenger on a vault.
func ComputeTargetDigest(chainID uint64, v bn.Vault, challenger common.Address) DigestsReport {
	d := bn.TargetDigest(chainID, v, challenger)
	return DigestsReport{
		ChainID:        chainID,
		SchemeID:       v.SchemeId,
		VaultID:        v.VaultId,
		ChallengerAddr: challenger.Hex(),
		TargetDigest:   EncodeHex(d[:]),
	}
}

// String renders DigestsReport in human-readable form.
func (r *DigestsReport) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet Transcript Digests (chainId=%d schemeId=%d)\n", r.ChainID, r.SchemeID)
	if r.AnchorHash != "" {
		fmt.Fprintf(&sb, "  AnchorHash    : %s\n", r.AnchorHash)
	}
	if r.SelfTestA != "" {
		fmt.Fprintf(&sb, "  SelfTestA     : %s\n", r.SelfTestA)
		fmt.Fprintf(&sb, "  SelfTestB     : %s\n", r.SelfTestB)
	}
	if r.TargetDigest != "" {
		fmt.Fprintf(&sb, "  VaultID       : %d\n", r.VaultID)
		fmt.Fprintf(&sb, "  Challenger    : %s\n", r.ChallengerAddr)
		fmt.Fprintf(&sb, "  TargetDigest  : %s\n", r.TargetDigest)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func parseUintAuto(raw string, bitSize int) (uint64, error) {
	return strconv.ParseUint(strings.TrimSpace(raw), 0, bitSize)
}

func unpackUint64TopicOrOutput(tx *TxResult, method string, contract common.Address, eventSig string, topicIdx int) (uint64, bool) {
	if tx == nil {
		return 0, false
	}
	if len(tx.ReturnData) > 0 {
		if vals, err := bn.VaultABI.Methods[method].Outputs.Unpack(tx.ReturnData); err == nil && len(vals) == 1 {
			if id, ok := vals[0].(uint64); ok {
				return id, true
			}
		}
	}
	if eventSig != "" {
		sigHash := crypto.Keccak256Hash([]byte(eventSig))
		for _, lg := range tx.Logs {
			if lg.Address == contract && len(lg.Topics) > topicIdx && lg.Topics[0] == sigHash {
				return new(big.Int).SetBytes(lg.Topics[topicIdx][:]).Uint64(), true
			}
		}
	}
	return 0, false
}
