// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pq

import (
	"bytes"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Pinned runtime EXTCODEHASH values for canonical IIP-64 §10.1 deployments.
var (
	// CanonicalIoTeXPQAccountSingletonCodeHash is the deployed runtime EXTCODEHASH
	// of the canonical IoTeXPQAccount singleton deployed via CanonicalCreate2Deployer
	// at IoTeXPQAccountSingletonAddr with canonical PQProofVerifierAdapterAddr and
	// EIP8141FrameOpsAddr immutables.
	CanonicalIoTeXPQAccountSingletonCodeHash = common.HexToHash("0xd650355a3f6ad5be539786ba74068f4354931472e33bc8ec375fc58979d1b56d")

	// ExpectedProofVerifierCodeHash is the pinned runtime EXTCODEHASH of
	// canonical PQProofVerifierAdapter.sol enforced by IoTeXPQAccount's constructor.
	ExpectedProofVerifierCodeHash = common.HexToHash("0x51d2221479a0b4326a1653ca5c8956d78481474d45430eeb6a198710392366c1")

	// ExpectedFrameOpsCodeHash is the pinned runtime EXTCODEHASH of
	// canonical EIP8141FrameOps enforced by IoTeXPQAccount's constructor.
	ExpectedFrameOpsCodeHash = common.HexToHash("0x50260acb8a6813e85c714a1890c018190c72a715fd42ea94ee05ca52dc1ddb71")
)

// Immutable word offsets inside IoTeXPQAccountRuntimeBin (14,390 bytes).
// Each offset is the start of a 32-byte PUSH32 operand patched by the
// IoTeXPQAccount constructor for its four address immutables:
// SELF, deployer, proofVerifier, and frameOps.
var (
	ioTeXPQAccountSelfOffsets          = [...]int{0x01bd, 0x0271, 0x0f78, 0x10a6}
	ioTeXPQAccountDeployerOffsets      = [...]int{0x034f, 0x0393, 0x1038}
	ioTeXPQAccountProofVerifierOffsets = [...]int{0x02a8, 0x0f26, 0x0fa8, 0x1c95}
	ioTeXPQAccountFrameOpsOffsets      = [...]int{0x030e, 0x0ec5, 0x1006, 0x1cf4, 0x1e36, 0x2edc, 0x3277}
)

type byteSpan struct {
	start int
	end   int
}

var (
	ioTeXPQAccountRuntimeTemplate []byte
	ioTeXPQAccountStaticSpans     []byteSpan
	zeroPrefix12                  [12]byte
)

func init() {
	ioTeXPQAccountRuntimeTemplate = MustDecodeHex(IoTeXPQAccountRuntimeBin)

	allOffsets := make([]int, 0,
		len(ioTeXPQAccountSelfOffsets)+
			len(ioTeXPQAccountDeployerOffsets)+
			len(ioTeXPQAccountProofVerifierOffsets)+
			len(ioTeXPQAccountFrameOpsOffsets),
	)
	allOffsets = append(allOffsets, ioTeXPQAccountSelfOffsets[:]...)
	allOffsets = append(allOffsets, ioTeXPQAccountDeployerOffsets[:]...)
	allOffsets = append(allOffsets, ioTeXPQAccountProofVerifierOffsets[:]...)
	allOffsets = append(allOffsets, ioTeXPQAccountFrameOpsOffsets[:]...)
	slices.Sort(allOffsets)

	zero32 := make([]byte, 32)
	cursor := 0
	for _, off := range allOffsets {
		if off <= 0 || off+32 > len(ioTeXPQAccountRuntimeTemplate) || off < cursor {
			panic("pq: invalid IoTeXPQAccount immutable offset table")
		}
		// Every immutable word must be the operand of a PUSH32 (0x7f) instruction
		// initialized to 32 zero bytes in the template bytecode.
		if ioTeXPQAccountRuntimeTemplate[off-1] != 0x7f || !bytes.Equal(ioTeXPQAccountRuntimeTemplate[off:off+32], zero32) {
			panic("pq: IoTeXPQAccount template mismatch at immutable offset")
		}
		if off > cursor {
			ioTeXPQAccountStaticSpans = append(ioTeXPQAccountStaticSpans, byteSpan{start: cursor, end: off})
		}
		cursor = off + 32
	}
	if cursor < len(ioTeXPQAccountRuntimeTemplate) {
		ioTeXPQAccountStaticSpans = append(ioTeXPQAccountStaticSpans, byteSpan{start: cursor, end: len(ioTeXPQAccountRuntimeTemplate)})
	}

	canonicalCode := IoTeXPQAccountRuntimeCodeWithImmutables(
		common.HexToAddress(IoTeXPQAccountSingletonAddr),
		common.HexToAddress(CanonicalCreate2Deployer),
		common.HexToAddress(PQProofVerifierAdapterAddr),
		common.HexToAddress(EIP8141FrameOpsAddr),
	)
	if crypto.Keccak256Hash(canonicalCode) != CanonicalIoTeXPQAccountSingletonCodeHash {
		panic("pq: canonical IoTeXPQAccount singleton runtime codehash mismatch")
	}
}

// IoTeXPQAccountRuntimeCodeWithImmutables returns the deployed runtime bytecode
// of IoTeXPQAccount with its four constructor address immutables populated.
func IoTeXPQAccountRuntimeCodeWithImmutables(self, deployer, proofVerifier, frameOps common.Address) []byte {
	code := bytes.Clone(ioTeXPQAccountRuntimeTemplate)
	writeAddr := func(offsets []int, addr common.Address) {
		var word [32]byte
		copy(word[12:], addr.Bytes())
		for _, off := range offsets {
			copy(code[off:off+32], word[:])
		}
	}
	writeAddr(ioTeXPQAccountSelfOffsets[:], self)
	writeAddr(ioTeXPQAccountDeployerOffsets[:], deployer)
	writeAddr(ioTeXPQAccountProofVerifierOffsets[:], proofVerifier)
	writeAddr(ioTeXPQAccountFrameOpsOffsets[:], frameOps)
	return code
}

func extractImmutableAddress(code []byte, offsets []int) (common.Address, bool) {
	var first common.Address
	for i, off := range offsets {
		word := code[off : off+32]
		if !bytes.Equal(word[:12], zeroPrefix12[:]) {
			return common.Address{}, false
		}
		addr := common.BytesToAddress(word[12:])
		if i == 0 {
			first = addr
		} else if addr != first {
			return common.Address{}, false
		}
	}
	return first, true
}

// MatchIoTeXPQAccountRuntimeCode reports whether code is a valid deployed
// runtime bytecode of the canonical IoTeXPQAccount contract (singleton,
// factory-deployed CREATE2 native account, or standalone CREATE native account)
// with non-zero proofVerifier and frameOps immutables. Callers must also verify
// that the returned proofVerifier and frameOps addresses carry
// ExpectedProofVerifierCodeHash and ExpectedFrameOpsCodeHash in chain state.
func MatchIoTeXPQAccountRuntimeCode(code []byte) (proofVerifier, frameOps common.Address, ok bool) {
	if len(code) != len(ioTeXPQAccountRuntimeTemplate) {
		return common.Address{}, common.Address{}, false
	}
	for _, span := range ioTeXPQAccountStaticSpans {
		if !bytes.Equal(code[span.start:span.end], ioTeXPQAccountRuntimeTemplate[span.start:span.end]) {
			return common.Address{}, common.Address{}, false
		}
	}
	if _, valid := extractImmutableAddress(code, ioTeXPQAccountSelfOffsets[:]); !valid {
		return common.Address{}, common.Address{}, false
	}
	if _, valid := extractImmutableAddress(code, ioTeXPQAccountDeployerOffsets[:]); !valid {
		return common.Address{}, common.Address{}, false
	}
	pv, valid := extractImmutableAddress(code, ioTeXPQAccountProofVerifierOffsets[:])
	if !valid || pv == (common.Address{}) {
		return common.Address{}, common.Address{}, false
	}
	fo, valid := extractImmutableAddress(code, ioTeXPQAccountFrameOpsOffsets[:])
	if !valid || fo == (common.Address{}) {
		return common.Address{}, common.Address{}, false
	}
	return pv, fo, true
}
