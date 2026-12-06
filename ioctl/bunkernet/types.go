// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

// ParseWitnessMode maps a CLI witness mode string to IIP-67 SchemeKind and ChallengeMode.
func ParseWitnessMode(mode string) (bn.SchemeKind, bn.ChallengeMode, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "forgery", "euf-cma", "sig":
		return bn.Signature, bn.SigEUFCMA, nil
	case "collision", "hash-collision":
		return bn.Hash, bn.HashCollision, nil
	case "second-preimage", "2nd-preimage", "preimage":
		return bn.Hash, bn.HashSecondPreimage, nil
	case "canonical-preimage", "canonical":
		return bn.Hash, bn.CanonicalPreimage, nil
	default:
		return bn.None, bn.ModeNone, fmt.Errorf("unsupported witness mode %q (expected forgery, collision, second-preimage, or canonical-preimage)", mode)
	}
}

// SchemeKindName returns a human-readable name for a SchemeKind.
func SchemeKindName(k bn.SchemeKind) string {
	switch k {
	case bn.Signature:
		return "Signature"
	case bn.Hash:
		return "Hash"
	default:
		return fmt.Sprintf("Unknown(%d)", k)
	}
}

// SchemeTierName returns a human-readable name for a SchemeTier.
func SchemeTierName(t bn.SchemeTier) string {
	switch t {
	case bn.Unregistered:
		return "Unregistered"
	case bn.Tier0Shadow:
		return "Tier0Shadow"
	case bn.Tier1Combiner:
		return "Tier1Combiner"
	case bn.Tier2Active:
		return "Tier2Active"
	case bn.Tier2Anchor:
		return "Tier2Anchor"
	case bn.Tier3Quarantined:
		return "Tier3Quarantined"
	default:
		return fmt.Sprintf("Unknown(%d)", t)
	}
}

// ChallengeModeName returns a human-readable name for a ChallengeMode.
func ChallengeModeName(m bn.ChallengeMode) string {
	switch m {
	case bn.SigEUFCMA:
		return "SigEUFCMA"
	case bn.HashCollision:
		return "HashCollision"
	case bn.HashSecondPreimage:
		return "HashSecondPreimage"
	case bn.CanonicalPreimage:
		return "CanonicalPreimage"
	default:
		return fmt.Sprintf("Unknown(%d)", m)
	}
}

// VaultStatusName returns a human-readable name for a VaultStatus.
func VaultStatusName(s bn.VaultStatus) string {
	switch s {
	case bn.Active:
		return "Active"
	case bn.Broken:
		return "Broken"
	case bn.Withdrawn:
		return "Withdrawn"
	default:
		return fmt.Sprintf("Unknown(%d)", s)
	}
}

// DecodeHex decodes a hex string with optional 0x prefix.
func DecodeHex(s string) ([]byte, error) {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	if trimmed == "" {
		return nil, nil
	}
	b, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid hex string: %w", err)
	}
	return b, nil
}

// DecodeHex32 decodes an exact 32-byte hex string.
func DecodeHex32(s string) ([32]byte, error) {
	var out [32]byte
	b, err := DecodeHex(s)
	if err != nil {
		return out, err
	}
	if len(b) != 32 {
		return out, fmt.Errorf("expected 32 bytes (64 hex chars), got %d bytes", len(b))
	}
	copy(out[:], b)
	return out, nil
}

// EncodeHex formats bytes as a 0x-prefixed lowercase hex string.
func EncodeHex(b []byte) string {
	return "0x" + hex.EncodeToString(b)
}

// ParseCommonAddress parses an EVM 0x address or IoTeX io1 address into common.Address.
func ParseCommonAddress(s string) (common.Address, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return common.Address{}, fmt.Errorf("empty address")
	}
	if common.IsHexAddress(trimmed) {
		return common.HexToAddress(trimmed), nil
	}
	ioAddr, err := address.FromString(trimmed)
	if err != nil {
		return common.Address{}, fmt.Errorf("invalid address %q: %w", s, err)
	}
	return common.BytesToAddress(ioAddr.Bytes()), nil
}

// IoAddress converts a common.Address to its io1... representation.
func IoAddress(a common.Address) string {
	ioAddr, err := address.FromBytes(a.Bytes())
	if err != nil {
		return a.Hex()
	}
	return ioAddr.String()
}

// ParseIOTXToRau parses a decimal IOTX amount string into Rau.
func ParseIOTXToRau(amount string) (*big.Int, error) {
	trimmed := strings.TrimSpace(amount)
	if trimmed == "" {
		return nil, fmt.Errorf("empty IOTX amount")
	}
	rau, err := util.StringToRau(trimmed, util.IotxDecimalNum)
	if err != nil {
		return nil, fmt.Errorf("invalid IOTX amount %q: %w", amount, err)
	}
	return rau, nil
}

// FormatRauToIOTX formats a Rau amount into an IOTX decimal string.
func FormatRauToIOTX(amount *big.Int) string {
	if amount == nil {
		return "0"
	}
	return util.RauToString(amount, util.IotxDecimalNum)
}

// ResolveProofBytes returns raw proof bytes or packs a HashCollision (a, b) pair.
func ResolveProofBytes(proofHex, collisionAHex, collisionBHex string) ([]byte, error) {
	hasRaw := strings.TrimSpace(proofHex) != ""
	hasCol := strings.TrimSpace(collisionAHex) != "" || strings.TrimSpace(collisionBHex) != ""
	if hasRaw && hasCol {
		return nil, fmt.Errorf("specify either --proof or --collision-a/--collision-b, not both")
	}
	if hasCol {
		a, err := DecodeHex(collisionAHex)
		if err != nil {
			return nil, fmt.Errorf("invalid --collision-a: %w", err)
		}
		b, err := DecodeHex(collisionBHex)
		if err != nil {
			return nil, fmt.Errorf("invalid --collision-b: %w", err)
		}
		if len(a) == 0 || len(b) == 0 {
			return nil, fmt.Errorf("both --collision-a and --collision-b must be non-empty")
		}
		packed, err := bn.PackCollisionProof(a, b)
		if err != nil {
			return nil, fmt.Errorf("pack collision proof: %w", err)
		}
		return packed, nil
	}
	if !hasRaw {
		return nil, fmt.Errorf("proof is required (pass --proof or --collision-a/--collision-b)")
	}
	proof, err := DecodeHex(proofHex)
	if err != nil {
		return nil, fmt.Errorf("invalid --proof: %w", err)
	}
	if len(proof) == 0 {
		return nil, fmt.Errorf("proof must be non-empty")
	}
	return proof, nil
}
