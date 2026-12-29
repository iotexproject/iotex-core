// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"fmt"
	"math"
	"slices"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// AlgSLHDSA192s is the canonical algorithm identifier for SLH-DSA-SHA2-192s
// (NIST FIPS 205, pure external interface, IIP-65 §2).
const AlgSLHDSA192s uint32 = uint32(pqcrypto.AlgSLHDSASHA2192s)

// AlgSupported reports whether alg is an implemented hash-based bucket-guard
// algorithm in this client build. Under standalone IIP-65 (ParamsV1), only
// SLH-DSA-SHA2-192s (0x0012) is admitted.
func AlgSupported(alg uint32) bool {
	return alg == AlgSLHDSA192s
}

// AlgName returns a human-readable name for alg.
func AlgName(alg uint32) string {
	if alg <= math.MaxUint16 {
		if info, err := pqcrypto.Lookup(uint16(alg)); err == nil {
			return info.Name
		}
	}
	return fmt.Sprintf("alg(0x%x)", alg)
}

// AlgPublicKeySize returns the serialized public key size in bytes for alg, or
// 0 if alg is not a supported guard algorithm.
func AlgPublicKeySize(alg uint32) int {
	if !AlgSupported(alg) {
		return 0
	}
	info, err := pqcrypto.Lookup(uint16(alg))
	if err != nil {
		return 0
	}
	return info.PublicKeySize
}

// AlgSignatureSize returns the serialized signature size in bytes for alg, or
// 0 if alg is not a supported guard algorithm.
func AlgSignatureSize(alg uint32) int {
	if !AlgSupported(alg) {
		return 0
	}
	info, err := pqcrypto.Lookup(uint16(alg))
	if err != nil {
		return 0
	}
	return info.SignatureSize
}

// Params are the consensus parameters of one version of the IIP-65 rules (§8).
// A change to any value is a new ParamsVn activated at a new hardfork so
// historical blocks always replay under the parameters they were produced with.
type Params struct {
	// Algs are the algorithms accepted for primary guard and co-signer keys.
	Algs []uint32
	// MaxBindSize limits the canonical size of a 1-sig BindBucketGuard (Scenario 1).
	MaxBindSize int
	// MaxBind2SigSize limits the canonical size of a 2-sig BindBucketGuard (Scenario 2).
	MaxBind2SigSize int
	// MaxOpSize limits the canonical size of a 1-sig GuardedBucketOp.
	MaxOpSize int
	// MaxOp2SigSize limits the canonical size of a 2-sig GuardedBucketOp
	// (newGuard, SET_COSIGNER, or coSignerSig).
	MaxOp2SigSize int
	// GasBase, GasPerByte and GasPerVerify price an action as
	// GasBase + GasPerByte*size + k*GasPerVerify, k in {1, 2} (IIP-65 §8).
	GasBase      uint64
	GasPerByte   uint64
	GasPerVerify uint64
	// MaxDeadlineWindow bounds deadline - anchorHeight in blocks (7 days at 2.5 s/block).
	MaxDeadlineWindow uint64
	// MaxCoSignerTermBlocks bounds coSignerExpiryHeight - blockHeight in blocks
	// (365 days at 2.5 s/block, IIP-65 §6.1, §8).
	MaxCoSignerTermBlocks uint64
	// AnchorRingSize is the slot capacity of _anchorRing = 13 (IIP-65 §4, §8).
	AnchorRingSize uint64
}

// ParamsV1 returns the normative ParamsV1 parameter set of IIP-65 §8.
// Never mutate these values; introduce ParamsV2 behind a new fork instead.
func ParamsV1() Params {
	return Params{
		Algs:                  []uint32{AlgSLHDSA192s},
		MaxBindSize:           17_000,
		MaxBind2SigSize:       34_000,
		MaxOpSize:             17_000,
		MaxOp2SigSize:         34_000,
		GasBase:               10_000,
		GasPerByte:            100,
		GasPerVerify:          150_000,
		MaxDeadlineWindow:     241_920,
		MaxCoSignerTermBlocks: 12_614_400,
		AnchorRingSize:        262_144,
	}
}

// Accepts reports whether p admits alg for guard or co-signer keys.
func (p Params) Accepts(alg uint32) bool {
	return AlgSupported(alg) && slices.Contains(p.Algs, alg)
}

func (p Params) acceptsSigSize(n int) bool {
	for _, a := range p.Algs {
		if AlgSupported(a) && AlgSignatureSize(a) == n {
			return true
		}
	}
	return false
}

func (p Params) gas(size int, verifications uint64) uint64 {
	return p.GasBase + p.GasPerByte*uint64(size) + verifications*p.GasPerVerify
}
