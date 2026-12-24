// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"encoding/binary"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

func mustABI(s string) abi.ABI {
	a, e := abi.JSON(strings.NewReader(s))
	if e != nil {
		panic(e)
	}
	return a
}

var RegistryABI = mustABI(`[{"type":"function","name":"registerArenaScheme","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint8"},{"name":"a1","type":"bytes"},{"name":"a2","type":"uint32"},{"name":"a3","type":"uint32"},{"name":"a4","type":"uint32"},{"name":"a5","type":"uint64"},{"name":"a6","type":"string"}],"outputs":[{"name":"a0","type":"uint16"}]},{"type":"function","name":"enactGovernedScheme","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint8"},{"name":"a2","type":"uint8"},{"name":"a3","type":"bytes"},{"name":"a4","type":"uint32"},{"name":"a5","type":"uint32"},{"name":"a6","type":"uint32"},{"name":"a7","type":"uint64"},{"name":"a8","type":"uint64"},{"name":"a9","type":"string"}],"outputs":[]},{"type":"function","name":"enactGovernedSchemeByQuorum","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint8"},{"name":"a2","type":"uint8"},{"name":"a3","type":"bytes"},{"name":"a4","type":"uint32"},{"name":"a5","type":"uint32"},{"name":"a6","type":"uint32"},{"name":"a7","type":"uint64"},{"name":"a8","type":"uint64"},{"name":"a9","type":"string"},{"name":"a10","type":"uint64"},{"name":"a11","type":"bytes32"},{"name":"a12","type":"uint64"},{"name":"a13","type":"bytes[]"}],"outputs":[]},{"type":"function","name":"proveHashCollision","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"bytes"},{"name":"a2","type":"bytes"}],"outputs":[]},{"type":"function","name":"quarantineScheme","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint64"},{"name":"a2","type":"bytes32"},{"name":"a3","type":"uint64"},{"name":"a4","type":"uint64"},{"name":"a5","type":"bytes32"},{"name":"a6","type":"bytes[]"}],"outputs":[]},{"type":"function","name":"reserveCanonicalPreimage","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"materializeCanonicalPreimage","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"a0","type":"bytes32"}]},{"type":"function","name":"registerDelegateCanaryKey","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"bytes"}],"outputs":[]},{"type":"function","name":"revealCanaryBreak","stateMutability":"payable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"bytes"}],"outputs":[]},{"type":"function","name":"proposePromotion","stateMutability":"payable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint8"},{"name":"a2","type":"bytes32"}],"outputs":[]},{"type":"function","name":"vetoPromotion","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"bytes"}],"outputs":[]},{"type":"function","name":"finalizePromotion","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"}],"outputs":[]},{"type":"function","name":"expirePromotion","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"}],"outputs":[]},{"type":"function","name":"finalizedBlock","stateMutability":"view","inputs":[],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"getScheme","stateMutability":"view","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"record","type":"tuple","components":[{"name":"schemeId","type":"uint16"},{"name":"kind","type":"uint8"},{"name":"tier","type":"uint8"},{"name":"codeHash","type":"bytes32"},{"name":"pubKeyMinBytes","type":"uint32"},{"name":"pubKeyMaxBytes","type":"uint32"},{"name":"sigMaxBytes","type":"uint32"},{"name":"maxVerifyGas","type":"uint64"},{"name":"registrant","type":"address"},{"name":"registeredBlock","type":"uint64"},{"name":"tierUpdatedBlock","type":"uint64"},{"name":"metadataURI","type":"string"}]}]},{"type":"function","name":"getModuleCode","stateMutability":"view","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"a0","type":"bytes"}]},{"type":"function","name":"registerPubKey","stateMutability":"nonpayable","inputs":[{"name":"schemeId","type":"uint16"},{"name":"pubKey","type":"bytes"}],"outputs":[{"name":"keyId","type":"bytes32"}]},{"type":"function","name":"getPubKey","stateMutability":"view","inputs":[{"name":"keyId","type":"bytes32"}],"outputs":[{"name":"schemeId","type":"uint16"},{"name":"pubKey","type":"bytes"}]},{"type":"function","name":"getPubKeyInfo","stateMutability":"view","inputs":[{"name":"keyId","type":"bytes32"}],"outputs":[{"name":"schemeId","type":"uint16"},{"name":"pubKeyLength","type":"uint32"},{"name":"registeredBlock","type":"uint64"}]},{"type":"function","name":"verifyByKeyId","stateMutability":"view","inputs":[{"name":"keyId","type":"bytes32"},{"name":"msgHash","type":"bytes32"},{"name":"sig","type":"bytes"}],"outputs":[{"name":"valid","type":"bool"}]}]`)

func PackRegistryCall(method string, args ...any) ([]byte, error) {
	return RegistryABI.Pack(method, args...)
}

var VaultABI = mustABI(`[{"type":"function","name":"reserveChallenge","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"bytes32"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"createSignatureVault","stateMutability":"payable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint64"},{"name":"a2","type":"bytes"},{"name":"a3","type":"bytes32"},{"name":"a4","type":"string"},{"name":"a5","type":"uint64"},{"name":"a6","type":"bytes"},{"name":"a7","type":"bytes"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"createHashVault","stateMutability":"payable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint8"},{"name":"a2","type":"uint64"},{"name":"a3","type":"uint64"},{"name":"a4","type":"bytes"},{"name":"a5","type":"string"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"topUpBounty","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"backShield","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"backSword","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"submitAttackTicket","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"bytes"}],"outputs":[{"name":"a0","type":"bool"}]},{"type":"function","name":"commitBreak","stateMutability":"payable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"bytes32"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"revealBreak","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"uint64"},{"name":"a2","type":"bytes32"},{"name":"a3","type":"bytes"}],"outputs":[]},{"type":"function","name":"slashExpiredCommit","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"uint64"}],"outputs":[]},{"type":"function","name":"pruneExpiredCommits","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"releaseAward","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"withdrawExpiredVault","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"}],"outputs":[]},{"type":"function","name":"claimCredit","stateMutability":"nonpayable","inputs":[],"outputs":[]},{"type":"function","name":"claimCreditRange","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint64"},{"name":"a1","type":"uint64"}],"outputs":[{"name":"a0","type":"uint256"}]},{"type":"function","name":"advanceExposure","stateMutability":"nonpayable","inputs":[{"name":"a0","type":"uint16"},{"name":"a1","type":"uint64"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"getVault","stateMutability":"view","inputs":[{"name":"a0","type":"uint64"}],"outputs":[{"name":"record","type":"tuple","components":[{"name":"vaultId","type":"uint64"},{"name":"schemeId","type":"uint16"},{"name":"mode","type":"uint8"},{"name":"status","type":"uint8"},{"name":"creator","type":"address"},{"name":"bountyBalance","type":"uint256"},{"name":"createdBlock","type":"uint64"},{"name":"lockUntilBlock","type":"uint64"},{"name":"pinnedCodeHash","type":"bytes32"},{"name":"brokenBlock","type":"uint64"},{"name":"winner","type":"address"},{"name":"winnerEscrow","type":"uint256"},{"name":"qualificationCommitment","type":"bytes32"},{"name":"activeUnrevealedCommits","type":"uint32"},{"name":"challengePubKey","type":"bytes"},{"name":"oracleCorpusRoot","type":"bytes32"},{"name":"targetHash","type":"bytes32"},{"name":"seedInputHash","type":"bytes32"},{"name":"corpusURI","type":"string"}]}]},{"type":"function","name":"survivedBountyBlocks","stateMutability":"view","inputs":[{"name":"a0","type":"uint64"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"schemeSurvivedBountyBlocks","stateMutability":"view","inputs":[{"name":"a0","type":"uint16"}],"outputs":[{"name":"a0","type":"uint64"}]},{"type":"function","name":"pendingCredit","stateMutability":"view","inputs":[{"name":"a0","type":"address"}],"outputs":[{"name":"a0","type":"uint256"}]},{"type":"function","name":"accountingTotals","stateMutability":"view","inputs":[],"outputs":[{"name":"a0","type":"uint256"},{"name":"a1","type":"uint256"},{"name":"a2","type":"uint256"},{"name":"a3","type":"uint256"},{"name":"a4","type":"uint256"},{"name":"a5","type":"uint256"},{"name":"a6","type":"uint256"},{"name":"a7","type":"uint256"},{"name":"a8","type":"uint256"},{"name":"a9","type":"uint256"}]}]`)

func PackVaultCall(method string, args ...any) ([]byte, error) { return VaultABI.Pack(method, args...) }

var SandboxABI = mustABI(`[{"type":"function","name":"execute","stateMutability":"view","inputs":[{"name":"a0","type":"bytes"},{"name":"a1","type":"bytes"},{"name":"a2","type":"uint64"}],"outputs":[{"name":"a0","type":"bool"},{"name":"a1","type":"bool"},{"name":"a2","type":"uint64"},{"name":"a3","type":"bytes32"}]}]`)

func PackSandboxCall(method string, args ...any) ([]byte, error) {
	return SandboxABI.Pack(method, args...)
}

const (
	// maxABIPayloadBytes caps ABI inputs above the largest legitimate payload
	// (128 KiB RV64IM module + 24 * 16,224 B SLH-DSA quorum signatures + metadata).
	maxABIPayloadBytes = 640 << 10
	maxABINestingDepth = 8
)

func abiWordUint64(word []byte) (uint64, bool) {
	if len(word) != 32 {
		return 0, false
	}
	for i := 0; i < 24; i++ {
		if word[i] != 0 {
			return 0, false
		}
	}
	return binary.BigEndian.Uint64(word[24:]), true
}

func abiPadded32(n uint64, avail int) (int, bool) {
	if avail < 0 || n > uint64(avail) {
		return 0, false
	}
	rem := n % 32
	if rem == 0 {
		return int(n), true
	}
	pad := 32 - rem
	if n > uint64(avail)-pad {
		return 0, false
	}
	return int(n + pad), true
}

func abiAllByte(b []byte, want byte) bool {
	for _, v := range b {
		if v != want {
			return false
		}
	}
	return true
}

func abiIsDynamic(t abi.Type, depth int) bool {
	if depth > maxABINestingDepth {
		return true
	}
	switch t.T {
	case abi.StringTy, abi.BytesTy, abi.SliceTy:
		return true
	case abi.ArrayTy:
		return t.Elem != nil && abiIsDynamic(*t.Elem, depth+1)
	case abi.TupleTy:
		for _, elem := range t.TupleElems {
			if elem != nil && abiIsDynamic(*elem, depth+1) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func abiHeadSize(t abi.Type, depth int) (int, bool) {
	if depth > maxABINestingDepth {
		return 0, false
	}
	if abiIsDynamic(t, 0) {
		return 32, true
	}
	switch t.T {
	case abi.IntTy, abi.UintTy, abi.BoolTy, abi.AddressTy, abi.FixedBytesTy, abi.HashTy, abi.FunctionTy:
		return 32, true
	case abi.ArrayTy:
		if t.Elem == nil || t.Size < 0 {
			return 0, false
		}
		if t.Size == 0 {
			return 0, true
		}
		esz, ok := abiHeadSize(*t.Elem, depth+1)
		if !ok || esz > maxABIPayloadBytes/t.Size {
			return 0, false
		}
		return t.Size * esz, true
	case abi.TupleTy:
		total := 0
		for _, elem := range t.TupleElems {
			if elem == nil {
				return 0, false
			}
			esz, ok := abiHeadSize(*elem, depth+1)
			if !ok || esz > maxABIPayloadBytes-total {
				return 0, false
			}
			total += esz
		}
		return total, true
	default:
		return 0, false
	}
}

func abiValidateStatic(t abi.Type, word []byte, depth int) error {
	if depth > maxABINestingDepth {
		return ErrInvalidInput
	}
	switch t.T {
	case abi.UintTy:
		if len(word) != 32 || t.Size < 8 || t.Size > 256 || t.Size%8 != 0 {
			return ErrInvalidInput
		}
		if !abiAllByte(word[:32-t.Size/8], 0) {
			return ErrInvalidInput
		}
		return nil
	case abi.IntTy:
		if len(word) != 32 || t.Size < 8 || t.Size > 256 || t.Size%8 != 0 {
			return ErrInvalidInput
		}
		padBytes := 32 - t.Size/8
		if padBytes > 0 {
			signByte := byte(0)
			if word[padBytes]&0x80 != 0 {
				signByte = 0xff
			}
			if !abiAllByte(word[:padBytes], signByte) {
				return ErrInvalidInput
			}
		}
		return nil
	case abi.BoolTy:
		if len(word) != 32 || !abiAllByte(word[:31], 0) || (word[31] != 0 && word[31] != 1) {
			return ErrInvalidInput
		}
		return nil
	case abi.AddressTy:
		if len(word) != 32 || !abiAllByte(word[:12], 0) {
			return ErrInvalidInput
		}
		return nil
	case abi.FixedBytesTy:
		if len(word) != 32 || t.Size < 1 || t.Size > 32 || !abiAllByte(word[t.Size:], 0) {
			return ErrInvalidInput
		}
		return nil
	case abi.HashTy:
		if len(word) != 32 {
			return ErrInvalidInput
		}
		return nil
	case abi.FunctionTy:
		if len(word) != 32 || !abiAllByte(word[24:], 0) {
			return ErrInvalidInput
		}
		return nil
	case abi.ArrayTy:
		if t.Elem == nil || t.Size < 0 {
			return ErrInvalidInput
		}
		if t.Size == 0 {
			if len(word) != 0 {
				return ErrInvalidInput
			}
			return nil
		}
		esz, ok := abiHeadSize(*t.Elem, depth+1)
		if !ok || esz > maxABIPayloadBytes/t.Size || len(word) != t.Size*esz {
			return ErrInvalidInput
		}
		for i := 0; i < t.Size; i++ {
			if err := abiValidateStatic(*t.Elem, word[i*esz:(i+1)*esz], depth+1); err != nil {
				return err
			}
		}
		return nil
	case abi.TupleTy:
		pos := 0
		for _, elem := range t.TupleElems {
			if elem == nil {
				return ErrInvalidInput
			}
			esz, ok := abiHeadSize(*elem, depth+1)
			if !ok || esz > len(word)-pos {
				return ErrInvalidInput
			}
			if err := abiValidateStatic(*elem, word[pos:pos+esz], depth+1); err != nil {
				return err
			}
			pos += esz
		}
		if pos != len(word) {
			return ErrInvalidInput
		}
		return nil
	default:
		return ErrInvalidInput
	}
}

func abiValidateDynamicTail(t abi.Type, tail []byte, depth int, maxSliceLen uint64) (int, error) {
	if depth > maxABINestingDepth {
		return 0, ErrInvalidInput
	}
	switch t.T {
	case abi.BytesTy, abi.StringTy:
		if len(tail) < 32 {
			return 0, ErrInvalidInput
		}
		n, ok := abiWordUint64(tail[:32])
		if !ok {
			return 0, ErrInvalidInput
		}
		padded, ok := abiPadded32(n, len(tail)-32)
		if !ok {
			return 0, ErrInvalidInput
		}
		if !abiAllByte(tail[32+int(n):32+padded], 0) {
			return 0, ErrInvalidInput
		}
		return 32 + padded, nil
	case abi.SliceTy:
		if t.Elem == nil || len(tail) < 32 {
			return 0, ErrInvalidInput
		}
		cnt, ok := abiWordUint64(tail[:32])
		if !ok || (maxSliceLen > 0 && cnt > maxSliceLen) {
			return 0, ErrInvalidInput
		}
		body := tail[32:]
		if abiIsDynamic(*t.Elem, 0) {
			if cnt > uint64(len(body))/32 {
				return 0, ErrInvalidInput
			}
			n := int(cnt)
			elemHeads := 32 * n
			headPos := 0
			innerCursor := elemHeads
			for i := 0; i < n; i++ {
				if err := abiStepField(*t.Elem, body, &headPos, &innerCursor, depth+1, maxSliceLen); err != nil {
					return 0, err
				}
			}
			return 32 + innerCursor, nil
		}
		esz, ok := abiHeadSize(*t.Elem, depth+1)
		if !ok || esz == 0 || cnt > uint64(len(body))/uint64(esz) {
			return 0, ErrInvalidInput
		}
		n := int(cnt)
		for i := 0; i < n; i++ {
			if err := abiValidateStatic(*t.Elem, body[i*esz:(i+1)*esz], depth+1); err != nil {
				return 0, err
			}
		}
		return 32 + n*esz, nil
	case abi.ArrayTy:
		if t.Elem == nil || t.Size < 0 || t.Size > maxABIPayloadBytes/32 {
			return 0, ErrInvalidInput
		}
		elemHeads := 32 * t.Size
		if len(tail) < elemHeads {
			return 0, ErrInvalidInput
		}
		headPos := 0
		innerCursor := elemHeads
		for i := 0; i < t.Size; i++ {
			if err := abiStepField(*t.Elem, tail, &headPos, &innerCursor, depth+1, maxSliceLen); err != nil {
				return 0, err
			}
		}
		return innerCursor, nil
	case abi.TupleTy:
		headSize := 0
		for _, elem := range t.TupleElems {
			if elem == nil {
				return 0, ErrInvalidInput
			}
			esz, ok := abiHeadSize(*elem, depth+1)
			if !ok || esz > len(tail)-headSize {
				return 0, ErrInvalidInput
			}
			headSize += esz
		}
		headPos := 0
		innerCursor := headSize
		for _, elem := range t.TupleElems {
			if err := abiStepField(*elem, tail, &headPos, &innerCursor, depth+1, maxSliceLen); err != nil {
				return 0, err
			}
		}
		return innerCursor, nil
	default:
		return 0, ErrInvalidInput
	}
}

func abiStepField(t abi.Type, frame []byte, headPos, cursor *int, depth int, maxSliceLen uint64) error {
	if abiIsDynamic(t, 0) {
		if *headPos+32 > len(frame) {
			return ErrInvalidInput
		}
		off, ok := abiWordUint64(frame[*headPos : *headPos+32])
		if !ok || off != uint64(*cursor) || *cursor > len(frame) {
			return ErrInvalidInput
		}
		consumed, err := abiValidateDynamicTail(t, frame[*cursor:], depth, maxSliceLen)
		if err != nil {
			return err
		}
		*cursor += consumed
		*headPos += 32
		return nil
	}
	sz, ok := abiHeadSize(t, depth)
	if !ok || sz > len(frame)-*headPos {
		return ErrInvalidInput
	}
	if err := abiValidateStatic(t, frame[*headPos:*headPos+sz], depth); err != nil {
		return err
	}
	*headPos += sz
	return nil
}

func validateCanonicalABIWithMaxSlice(args abi.Arguments, raw []byte, maxSliceLen uint64) error {
	if len(raw) > maxABIPayloadBytes || len(raw)%32 != 0 {
		return ErrInvalidInput
	}
	headSize := 0
	for _, arg := range args {
		if arg.Indexed {
			return ErrInvalidInput
		}
		sz, ok := abiHeadSize(arg.Type, 0)
		if !ok || sz > len(raw)-headSize {
			return ErrInvalidInput
		}
		headSize += sz
	}
	headPos := 0
	cursor := headSize
	for _, arg := range args {
		if err := abiStepField(arg.Type, raw, &headPos, &cursor, 0, maxSliceLen); err != nil {
			return err
		}
	}
	if cursor != len(raw) {
		return ErrInvalidInput
	}
	return nil
}

// ValidateCanonicalABI verifies canonical ABI encoding, monotonic non-overlapping offsets,
// and zero-padded tails/scalars with zero heap allocations.
func ValidateCanonicalABI(args abi.Arguments, raw []byte) error {
	return validateCanonicalABIWithMaxSlice(args, raw, 0)
}

func checkPrecompileInputGas(hasLimit bool, gasLimit uint64, inputLen int) (uint64, error) {
	if inputLen < 0 || uint64(inputLen) > (^uint64(0)-5000)/16 {
		return ^uint64(0), ErrInvalidInput
	}
	minAdmission := basePrecompileGas(true, inputLen)
	if hasLimit && gasLimit < minAdmission {
		return minAdmission, rv64im.ErrOutOfGas
	}
	if inputLen > maxABIPayloadBytes+4 {
		return minAdmission, ErrInvalidInput
	}
	return minAdmission, nil
}

var (
	registryMethods = indexABIMethods(&RegistryABI)
	vaultMethods    = indexABIMethods(&VaultABI)
	sandboxMethods  = indexABIMethods(&SandboxABI)
)

func indexABIMethods(a *abi.ABI) map[[4]byte]*abi.Method {
	idx := make(map[[4]byte]*abi.Method, len(a.Methods))
	for _, m := range a.Methods {
		mCopy := m
		var id [4]byte
		copy(id[:], m.ID)
		idx[id] = &mCopy
	}
	return idx
}

func lookupMethod(a *abi.ABI, sigdata []byte) (*abi.Method, bool) {
	if len(sigdata) < 4 {
		return nil, false
	}
	var id [4]byte
	copy(id[:], sigdata[:4])
	switch a {
	case &RegistryABI:
		m, ok := registryMethods[id]
		return m, ok
	case &VaultABI:
		m, ok := vaultMethods[id]
		return m, ok
	case &SandboxABI:
		m, ok := sandboxMethods[id]
		return m, ok
	default:
		m, err := a.MethodById(sigdata[:4])
		return m, err == nil
	}
}

func decodeCall(a *abi.ABI, input []byte) (*abi.Method, []any, error) {
	if len(input) < 4 || len(input) > maxABIPayloadBytes+4 {
		return nil, nil, ErrInvalidInput
	}
	m, ok := lookupMethod(a, input[:4])
	if !ok {
		return nil, nil, ErrInvalidInput
	}
	if e := validateCanonicalABIWithMaxSlice(m.Inputs, input[4:], ActiveDelegateCount); e != nil {
		return nil, nil, ErrInvalidInput
	}
	v, e := m.Inputs.Unpack(input[4:])
	if e != nil {
		return nil, nil, ErrInvalidInput
	}
	b, e := m.Inputs.Pack(v...)
	if e != nil || !bytes.Equal(b, input[4:]) {
		return nil, nil, ErrInvalidInput
	}
	return m, v, nil
}
func arguments(types ...string) abi.Arguments {
	a := make(abi.Arguments, len(types))
	for i, s := range types {
		t, e := abi.NewType(s, "", nil)
		if e != nil {
			panic(e)
		}
		a[i] = abi.Argument{Type: t}
	}
	return a
}
func unpack(a abi.Arguments, b []byte) ([]any, error) {
	if e := validateCanonicalABIWithMaxSlice(a, b, ActiveDelegateCount); e != nil {
		return nil, ErrInvalidInput
	}
	v, e := a.Unpack(b)
	if e != nil {
		return nil, ErrInvalidInput
	}
	p, e := a.Pack(v...)
	if e != nil || !bytes.Equal(p, b) {
		return nil, ErrInvalidInput
	}
	return v, nil
}
