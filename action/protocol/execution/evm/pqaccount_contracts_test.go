// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

// TestPQProofVerifierAdapterPureContextBytecode verifies that the compiled
// runtime bytecode of PQProofVerifierAdapter.sol contains ZERO opcodes
// forbidden by EIP-8141's Pure Context specification.
func TestPQProofVerifierAdapterPureContextBytecode(t *testing.T) {
	r := require.New(t)
	code := pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin)
	r.NotEmpty(code)

	forbidden := map[vm.OpCode]bool{
		vm.ADDRESS: true, vm.BALANCE: true, vm.ORIGIN: true, vm.CALLER: true,
		vm.GASPRICE: true, vm.EXTCODESIZE: true, vm.EXTCODECOPY: true, vm.EXTCODEHASH: true,
		vm.BLOCKHASH: true, vm.COINBASE: true, vm.TIMESTAMP: true, vm.NUMBER: true,
		vm.PREVRANDAO: true, vm.GASLIMIT: true, vm.CHAINID: true, vm.SELFBALANCE: true,
		vm.BASEFEE: true, vm.BLOBHASH: true, vm.BLOBBASEFEE: true,
		vm.SLOAD: true, vm.SSTORE: true, vm.TLOAD: true, vm.TSTORE: true,
		vm.CREATE: true, vm.CALL: true, vm.CALLCODE: true, vm.DELEGATECALL: true,
		vm.CREATE2: true, vm.SELFDESTRUCT: true,
		// EIP-8141 frame/claim instructions forbidden inside pure context
		0x4b: true,                                                 // SLOTNUM
		0xaa: true,                                                 // APPROVE
		0xb0: true, 0xb1: true, 0xb2: true, 0xb3: true, 0xb4: true, // TXPARAM..HASCLAIM
	}

	var sawStaticCall bool
	for pc := 0; pc < len(code); pc++ {
		op := vm.OpCode(code[pc])
		r.False(forbidden[op], "forbidden EIP-8141 pure-context opcode %s (0x%02x) at pc=%d", op.String(), byte(op), pc)
		if op == vm.STATICCALL {
			sawStaticCall = true
		}
		if op >= vm.PUSH1 && op <= vm.PUSH32 {
			pc += int(op - vm.PUSH1 + 1)
		}
	}
	r.True(sawStaticCall, "adapter must STATICCALL 0x64000B")
}

func pqKeyHash(algID uint16, pk []byte) common.Hash {
	pkHash := crypto.Keccak256Hash(pk)
	buf := make([]byte, 34)
	binary.BigEndian.PutUint16(buf[0:2], algID)
	copy(buf[2:34], pkHash.Bytes())
	return crypto.Keccak256Hash(buf)
}

func pqBundleHash(id1 uint16, pk1 []byte, id2 uint16, pk2 []byte) common.Hash {
	h1 := crypto.Keccak256Hash(pk1)
	h2 := crypto.Keccak256Hash(pk2)
	buf := make([]byte, 68)
	binary.BigEndian.PutUint16(buf[0:2], id1)
	copy(buf[2:34], h1.Bytes())
	binary.BigEndian.PutUint16(buf[34:36], id2)
	copy(buf[36:68], h2.Bytes())
	return crypto.Keccak256Hash(buf)
}

func buildProofAdapterInput(claimKey, resolvedMsg common.Hash, algID uint16, pk, sig []byte) []byte {
	out := make([]byte, 0, 72+len(pk)+len(sig))
	out = append(out, claimKey.Bytes()...)
	out = append(out, resolvedMsg.Bytes()...)
	out = binary.BigEndian.AppendUint16(out, algID)
	out = binary.BigEndian.AppendUint16(out, uint16(len(pk)))
	out = append(out, pk...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(sig)))
	out = append(out, sig...)
	return out
}

func newTestPQContractEVM(t *testing.T, enablePQ bool, blockNum uint64) (*vm.EVM, *StateDBAdapter, params.Rules, protocol.FeatureCtx) {
	t.Helper()
	db := newAdapter(t, EnableCancunEVMOption())
	cfg := *params.AllDevChainProtocolChanges
	cfg.ChainID = big.NewInt(4689)
	blockCtx := vm.BlockContext{
		BlockNumber: new(big.Int).SetUint64(blockNum),
		Time:        100,
		Random:      &common.Hash{},
		BlobBaseFee: big.NewInt(1),
		CanTransfer: CanTransfer,
		Transfer:    MakeTransfer,
	}
	fCtx := protocol.FeatureCtx{EnablePQVerifierPrecompile: enablePQ}
	machine := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
	setPrecompiles(machine, fCtx)
	rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
	return machine, db, rules, fCtx
}

// TestPQProofVerifierAdapterLiveEVM executes PQProofVerifierAdapter inside
// IoTeX's EVM against the real 0x64000B precompile for ML-DSA-65 and SLH-DSA-192s.
func TestPQProofVerifierAdapterLiveEVM(t *testing.T) {
	r := require.New(t)
	ctxTag := []byte("IoTeX-PQ-FrameTx-v1")
	sigHash := sha256.Sum256([]byte("eip-8141-sample-sig-hash"))
	msgHash := common.BytesToHash(sigHash[:])

	// Generate real ML-DSA-65 and SLH-DSA-192s signatures via pkg/pqcrypto.
	mldsaPK, mldsaSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	mldsaSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mldsaSK, msgHash.Bytes(), ctxTag)
	r.NoError(err)

	slhPK, slhSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)
	slhSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, msgHash.Bytes(), ctxTag)
	r.NoError(err)

	origin := common.BytesToAddress([]byte{0x91})
	adapterAddr := common.BytesToAddress([]byte{0x92})

	// Post-fork: 0x64000B active.
	machine, db, rules, fCtx := newTestPQContractEVM(t, true, 10)
	db.SetCode(adapterAddr, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin), tracing.CodeChangeUnspecified)
	db.Prepare(rules, origin, common.Address{}, &adapterAddr, activePrecompiles(rules, fCtx), nil)

	callAdapter := func(in []byte) ([]byte, error) {
		out, _, err := machine.StaticCall(origin, adapterAddr, in, vm.GasBudget{ExecutionGas: 5_000_000})
		return out, err
	}

	// Valid ML-DSA-65 PROOF frame.
	mldsaKey := pqKeyHash(pqcrypto.AlgMLDSA65, mldsaPK)
	out, err := callAdapter(buildProofAdapterInput(mldsaKey, msgHash, pqcrypto.AlgMLDSA65, mldsaPK, mldsaSig))
	r.NoError(err)
	r.Empty(out)

	// Valid SLH-DSA-SHA2-192s PROOF frame.
	slhKey := pqKeyHash(pqcrypto.AlgSLHDSASHA2192s, slhPK)
	out, err = callAdapter(buildProofAdapterInput(slhKey, msgHash, pqcrypto.AlgSLHDSASHA2192s, slhPK, slhSig))
	r.NoError(err)
	r.Empty(out)

	// Negative 1: key-substitution attack (claimedKey != keyHash(algID, pk)).
	_, err = callAdapter(buildProofAdapterInput(slhKey, msgHash, pqcrypto.AlgMLDSA65, mldsaPK, mldsaSig))
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// Negative 2: bit-flipped signature.
	_, err = callAdapter(buildProofAdapterInput(mldsaKey, msgHash, pqcrypto.AlgMLDSA65, mldsaPK, flipped(mldsaSig, 10)))
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// Negative 3: wrong resolved message.
	wrongMsg := common.HexToHash("0x1234")
	_, err = callAdapter(buildProofAdapterInput(mldsaKey, wrongMsg, pqcrypto.AlgMLDSA65, mldsaPK, mldsaSig))
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// Negative 4: zero claim key.
	_, err = callAdapter(buildProofAdapterInput(common.Hash{}, msgHash, pqcrypto.AlgMLDSA65, mldsaPK, mldsaSig))
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// Negative 5: truncated input (< 72 bytes).
	_, err = callAdapter(make([]byte, 71))
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// Negative 6: trailing byte appended.
	trailing := append(buildProofAdapterInput(mldsaKey, msgHash, pqcrypto.AlgMLDSA65, mldsaPK, mldsaSig), 0x00)
	_, err = callAdapter(trailing)
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// Pre-fork: 0x64000B disabled -> adapter fails closed (reverts because 0x64000B returns 0 bytes).
	preMachine, preDB, preRules, preFCtx := newTestPQContractEVM(t, false, 9)
	preDB.SetCode(adapterAddr, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin), tracing.CodeChangeUnspecified)
	preDB.Prepare(preRules, origin, common.Address{}, &adapterAddr, activePrecompiles(preRules, preFCtx), nil)
	_, _, err = preMachine.StaticCall(origin, adapterAddr, buildProofAdapterInput(mldsaKey, msgHash, pqcrypto.AlgMLDSA65, mldsaPK, mldsaSig), vm.GasBudget{ExecutionGas: 5_000_000})
	r.ErrorIs(err, vm.ErrExecutionReverted)
}

func pqInitDigest(chainID uint64, account common.Address, bHash common.Hash, lockHybrid bool, nonce, deadline uint64) common.Hash {
	var lockByte byte
	if lockHybrid {
		lockByte = 1
	}
	buf := make([]byte, 0, len("IoTeX-PQ-Init-v1")+8+20+32+1+8+8)
	buf = append(buf, []byte("IoTeX-PQ-Init-v1")...)
	buf = binary.BigEndian.AppendUint64(buf, chainID)
	buf = append(buf, account.Bytes()...)
	buf = append(buf, bHash.Bytes()...)
	buf = append(buf, lockByte)
	buf = binary.BigEndian.AppendUint64(buf, nonce)
	buf = binary.BigEndian.AppendUint64(buf, deadline)
	return crypto.Keccak256Hash(buf)
}

func pqRotateDigest(chainID uint64, account common.Address, curBHash, newBHash common.Hash, lockHybrid bool, nonce, deadline uint64) common.Hash {
	var lockByte byte
	if lockHybrid {
		lockByte = 1
	}
	buf := make([]byte, 0, len("IoTeX-PQ-Rotate-v1")+8+20+32+32+1+8+8)
	buf = append(buf, []byte("IoTeX-PQ-Rotate-v1")...)
	buf = binary.BigEndian.AppendUint64(buf, chainID)
	buf = append(buf, account.Bytes()...)
	buf = append(buf, curBHash.Bytes()...)
	buf = append(buf, newBHash.Bytes()...)
	buf = append(buf, lockByte)
	buf = binary.BigEndian.AppendUint64(buf, nonce)
	buf = binary.BigEndian.AppendUint64(buf, deadline)
	return crypto.Keccak256Hash(buf)
}

func pqERC1271Digest(chainID uint64, account common.Address, appHash common.Hash) common.Hash {
	buf := make([]byte, 0, len("IoTeX-PQ-ERC1271-v1")+8+20+32)
	buf = append(buf, []byte("IoTeX-PQ-ERC1271-v1")...)
	buf = binary.BigEndian.AppendUint64(buf, chainID)
	buf = append(buf, account.Bytes()...)
	buf = append(buf, appHash.Bytes()...)
	return crypto.Keccak256Hash(buf)
}

// TestIoTeXPQAccountLifecycleLiveEVM runs the full IoTeXPQAccount lifecycle
// inside IoTeX's EVM against real 0x64000B verification:
//   - Front-run init blocked (OnlySelf)
//   - Authorized SLH-DSA-192s initialization + ERC-1271
//   - Sponsorable in-place algorithm switch: SLH-DSA-192s -> ML-DSA-65
//   - Replay / expired-deadline rejection
//   - Monotonic upgrade to locked 2-of-2 hybrid (ML-DSA-65 + SLH-DSA-192s)
//   - Hybrid ERC-1271 & permanent downgrade rejection (HybridPolicyLocked)
//   - 2-of-2 hybrid rotation requiring all 4 PQ signatures
func TestIoTeXPQAccountLifecycleLiveEVM(t *testing.T) {
	r := require.New(t)
	const (
		chainID  = uint64(4689)
		blockNum = uint64(100)
		deadline = uint64(200)
	)
	accountABI := pq.IoTeXPQAccountABI()
	accountAddr := common.BytesToAddress([]byte{0xa1})
	sponsorAddr := common.BytesToAddress([]byte{0xa2})

	machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
	db.SetCode(accountAddr, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
	db.Prepare(rules, sponsorAddr, common.Address{}, &accountAddr, activePrecompiles(rules, fCtx), nil)

	callAs := func(caller common.Address, method string, args ...any) ([]byte, error) {
		calldata, err := accountABI.Pack(method, args...)
		r.NoError(err)
		out, _, err := machine.Call(caller, accountAddr, calldata, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		return out, err
	}

	// Keys: SLH-1, ML-1, ML-2, SLH-2.
	slh1PK, slh1SK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)
	ml1PK, ml1SK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	ml2PK, ml2SK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	slh2PK, slh2SK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)

	// 1. Front-run initialization by external sponsor must revert (OnlySelf).
	initBHash := pqBundleHash(pqcrypto.AlgSLHDSASHA2192s, slh1PK, 0, nil)
	initDigest := pqInitDigest(chainID, accountAddr, initBHash, false, 0, deadline)
	slh1InitSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)

	_, err = callAs(sponsorAddr, "initializeSingle", pqcrypto.AlgSLHDSASHA2192s, slh1PK, deadline, slh1InitSig)
	r.ErrorIs(err, vm.ErrExecutionReverted, "external caller must not initialize account")

	// 2. Self-authorized initialization with SLH-DSA-192s succeeds.
	_, err = callAs(accountAddr, "initializeSingle", pqcrypto.AlgSLHDSASHA2192s, slh1PK, deadline, slh1InitSig)
	r.NoError(err)

	// Re-initialization must revert.
	_, err = callAs(accountAddr, "initializeSingle", pqcrypto.AlgSLHDSASHA2192s, slh1PK, deadline, slh1InitSig)
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// Verify stored config matches PQProofVerifierAdapter keyHash.
	cfgOut, err := callAs(sponsorAddr, "getAccountConfig")
	r.NoError(err)
	cfgVals, err := accountABI.Unpack("getAccountConfig", cfgOut)
	r.NoError(err)
	r.Equal(pqcrypto.AlgSLHDSASHA2192s, cfgVals[0].(uint16))
	r.Equal(uint16(0), cfgVals[1].(uint16))
	r.False(cfgVals[2].(bool))
	r.Equal(uint64(1), cfgVals[3].(uint64))
	r.Equal(pqKeyHash(pqcrypto.AlgSLHDSASHA2192s, slh1PK), common.Hash(cfgVals[6].([32]byte)))

	// 3. ERC-1271 single-scheme verification.
	bytesType, _ := abi.NewType("bytes", "", nil)
	singleSigArgs := abi.Arguments{{Type: bytesType}, {Type: bytesType}}
	appHash := crypto.Keccak256Hash([]byte("permit-order-1"))
	ercDigest := pqERC1271Digest(chainID, accountAddr, appHash)
	slh1AppSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, ercDigest.Bytes(), []byte("IoTeX-PQ-ERC1271-v1"))
	r.NoError(err)
	packedSig, err := singleSigArgs.Pack(slh1PK, slh1AppSig)
	r.NoError(err)
	magicOut, err := callAs(sponsorAddr, "isValidSignature", appHash, packedSig)
	r.NoError(err)
	r.Equal([4]byte{0x16, 0x26, 0xba, 0x7e}, [4]byte(magicOut[:4]))

	badPackedSig, err := singleSigArgs.Pack(slh1PK, flipped(slh1AppSig, 5))
	r.NoError(err)
	magicOut, err = callAs(sponsorAddr, "isValidSignature", appHash, badPackedSig)
	r.NoError(err)
	r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(magicOut[:4]))

	// 4. Sponsorable in-place algorithm switch: SLH-DSA-192s -> ML-DSA-65 (nonce 1 -> 2).
	ml1BHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, 0, nil)
	rotDigest := pqRotateDigest(chainID, accountAddr, initBHash, ml1BHash, false, 1, deadline)
	slh1RotSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	ml1PopSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)

	_, err = callAs(sponsorAddr, "rotateKey", pqcrypto.AlgMLDSA65, ml1PK, deadline, slh1PK, slh1RotSig, ml1PopSig)
	r.NoError(err)

	// Replaying the same rotation (stale nonce) must revert.
	_, err = callAs(sponsorAddr, "rotateKey", pqcrypto.AlgMLDSA65, ml1PK, deadline, slh1PK, slh1RotSig, ml1PopSig)
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// 5. Monotonic upgrade to locked 2-of-2 hybrid bundle (ML-DSA-65 + SLH-DSA-192s, nonce 2 -> 3).
	hyb1BHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
	upgDigest := pqRotateDigest(chainID, accountAddr, ml1BHash, hyb1BHash, true, 2, deadline)
	ml1UpgSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, upgDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	slh1UpgPop, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, upgDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)

	_, err = callAs(
		sponsorAddr, "upgradeToHybridBundle",
		pqcrypto.AlgMLDSA65, ml1PK,
		pqcrypto.AlgSLHDSASHA2192s, slh1PK,
		true, deadline,
		ml1PK, ml1UpgSig, ml1UpgSig, slh1UpgPop,
	)
	r.NoError(err)

	// 6. Downgrading via rotateKey is now permanently blocked (HybridPolicyLocked).
	_, err = callAs(sponsorAddr, "rotateKey", pqcrypto.AlgMLDSA65, ml2PK, deadline, ml1PK, ml1UpgSig, ml1PopSig)
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// 7. Hybrid ERC-1271 requires BOTH valid signatures.
	hybridSigArgs := abi.Arguments{{Type: bytesType}, {Type: bytesType}, {Type: bytesType}, {Type: bytesType}}
	ml1AppSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, ercDigest.Bytes(), []byte("IoTeX-PQ-ERC1271-v1"))
	r.NoError(err)
	packedHybSig, err := hybridSigArgs.Pack(ml1PK, ml1AppSig, slh1PK, slh1AppSig)
	r.NoError(err)
	magicOut, err = callAs(sponsorAddr, "isValidSignature", appHash, packedHybSig)
	r.NoError(err)
	r.Equal([4]byte{0x16, 0x26, 0xba, 0x7e}, [4]byte(magicOut[:4]))

	// Tamper lattice leg only -> MUST reject (AND never relaxes to OR).
	badHybSig, err := hybridSigArgs.Pack(ml1PK, flipped(ml1AppSig, 3), slh1PK, slh1AppSig)
	r.NoError(err)
	magicOut, err = callAs(sponsorAddr, "isValidSignature", appHash, badHybSig)
	r.NoError(err)
	r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(magicOut[:4]))

	// 8. Full 2-of-2 hybrid rotation (ML-1+SLH-1 -> ML-2+SLH-2, nonce 3 -> 4).
	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	hyb2BHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml2PK, pqcrypto.AlgSLHDSASHA2192s, slh2PK)
	hybRotDigest := pqRotateDigest(chainID, accountAddr, hyb1BHash, hyb2BHash, true, 3, deadline)
	curMLSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, hybRotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	curSLHSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, hybRotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	newMLPop, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, hybRotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	newSLHPop, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, hybRotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)

	// Missing one of the 4 signatures must revert.
	_, err = callAs(
		sponsorAddr, "rotateHybridBundle",
		keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: ml2PK},
		keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
		false, deadline,
		ml1PK, slh1PK, curMLSig, flipped(curSLHSig, 0), newMLPop, newSLHPop,
	)
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// All 4 valid signatures succeed and keep isHybridRequired == true monotonically.
	_, err = callAs(
		sponsorAddr, "rotateHybridBundle",
		keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: ml2PK},
		keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
		false, deadline,
		ml1PK, slh1PK, curMLSig, curSLHSig, newMLPop, newSLHPop,
	)
	r.NoError(err)

	cfgOut, err = callAs(sponsorAddr, "getAccountConfig")
	r.NoError(err)
	cfgVals, err = accountABI.Unpack("getAccountConfig", cfgOut)
	r.NoError(err)
	r.True(cfgVals[2].(bool), "isHybridRequired must remain true monotonically")
	r.Equal(uint64(4), cfgVals[3].(uint64))
	r.Equal(pqKeyHash(pqcrypto.AlgMLDSA65, ml2PK), common.Hash(cfgVals[6].([32]byte)))
	r.Equal(pqKeyHash(pqcrypto.AlgSLHDSASHA2192s, slh2PK), common.Hash(cfgVals[7].([32]byte)))

	// Single-scheme ERC-1271 payload submitted to hybrid account must return 0xffffffff without reverting.
	magicOut, err = callAs(sponsorAddr, "isValidSignature", appHash, packedSig)
	r.NoError(err)
	r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(magicOut[:4]))

	// Cross-family enforcement on rotateHybridBundle: non-lattice primary rejected with InvalidAlgorithm.
	ret, err := callAs(
		sponsorAddr, "rotateHybridBundle",
		keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
		keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
		true, deadline,
		ml2PK, slh2PK, curMLSig, curSLHSig, newMLPop, newSLHPop,
	)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])
}

func customErrorSelector(accountABI abi.ABI, name string) []byte {
	id := accountABI.Errors[name].ID
	return id[:4]
}

// TestIoTeXPQAccountDeploymentModesLiveEVM verifies both deployment modes of
// IoTeXPQAccount:
//   - Singleton deployment (primary.algID == 0) remains uninitialized for EOA upgrades
//   - Standalone CREATE native PQ account (single & hybrid) binds PoP to its
//     deterministic deployer-nonce address and initializes atomically at deployment
func TestIoTeXPQAccountDeploymentModesLiveEVM(t *testing.T) {
	r := require.New(t)
	const (
		chainID  = uint64(4689)
		blockNum = uint64(100)
		deadline = uint64(200)
	)
	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	accountABI := pq.IoTeXPQAccountABI()
	creationBin := pq.MustDecodeHex(pq.IoTeXPQAccountBin)
	deployer := common.BytesToAddress([]byte{0xc1})

	adapterAddr := common.BytesToAddress([]byte{0xc2})
	frameOpsAddr := common.BytesToAddress([]byte{0xc3})

	machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
	db.SetCode(adapterAddr, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin), tracing.CodeChangeUnspecified)
	db.SetCode(frameOpsAddr, pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin), tracing.CodeChangeUnspecified)
	db.Prepare(rules, deployer, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)

	packInitCodeWithVerifiers := func(verifier, frameOps common.Address, p, s keySpec, lock bool, dl uint64, sig1, sig2 []byte) []byte {
		args, err := accountABI.Pack("", verifier, frameOps, p, s, lock, dl, sig1, sig2)
		r.NoError(err)
		return append(append([]byte(nil), creationBin...), args...)
	}
	packInitCode := func(p, s keySpec, lock bool, dl uint64, sig1, sig2 []byte) []byte {
		return packInitCodeWithVerifiers(adapterAddr, frameOpsAddr, p, s, lock, dl, sig1, sig2)
	}

	// 0. Half-configured frame validation constructor args must revert.
	halfCfg1 := packInitCodeWithVerifiers(common.BytesToAddress([]byte{0x11}), common.Address{}, keySpec{}, keySpec{}, false, 0, nil, nil)
	_, _, _, err := machine.Create(deployer, halfCfg1, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
	r.ErrorIs(err, vm.ErrExecutionReverted)
	halfCfg2 := packInitCodeWithVerifiers(common.Address{}, common.BytesToAddress([]byte{0x12}), keySpec{}, keySpec{}, false, 0, nil, nil)
	_, _, _, err = machine.Create(deployer, halfCfg2, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// 1. Singleton deployment via CREATE2 (all-zero constructor args) stays uninitialized.
	singletonInit := packInitCodeWithVerifiers(common.Address{}, common.Address{}, keySpec{}, keySpec{}, false, 0, nil, nil)
	_, singletonAddr, _, err := machine.Create2(deployer, singletonInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int), uint256.NewInt(1))
	r.NoError(err)

	// Verify validateFrame rejects non-EntryPoint caller and unconfigured frameOps.
	valFrameData, err := accountABI.Pack("validateFrame", uint8(3))
	r.NoError(err)
	_, _, err = machine.Call(deployer, singletonAddr, valFrameData, vm.GasBudget{ExecutionGas: 1_000_000}, new(uint256.Int))
	r.ErrorIs(err, vm.ErrExecutionReverted)
	entryPoint := common.BytesToAddress([]byte{0xaa})
	_, _, err = machine.StaticCall(entryPoint, singletonAddr, valFrameData, vm.GasBudget{ExecutionGas: 1_000_000})
	r.ErrorIs(err, vm.ErrExecutionReverted)
	initData, err := accountABI.Pack("isInitialized")
	r.NoError(err)
	out, _, err := machine.StaticCall(deployer, singletonAddr, initData, vm.GasBudget{ExecutionGas: 1_000_000})
	r.NoError(err)
	vals, err := accountABI.Unpack("isInitialized", out)
	r.NoError(err)
	r.False(vals[0].(bool))

	// 2. Standalone native PQ account (single ML-DSA-65) initialized atomically in constructor.
	mlPK, mlSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	counterfactualAddr := crypto.CreateAddress(deployer, db.GetNonce(deployer))
	bHash := pqBundleHash(pqcrypto.AlgMLDSA65, mlPK, 0, nil)
	digest := pqInitDigest(chainID, counterfactualAddr, bHash, false, 0, deadline)
	mlSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, digest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)

	nativeInit := packInitCode(
		keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: mlPK},
		keySpec{},
		false, deadline, mlSig, nil,
	)
	_, deployedAddr, _, err := machine.Create(deployer, nativeInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
	r.NoError(err)
	r.Equal(counterfactualAddr, deployedAddr)

	out, _, err = machine.StaticCall(deployer, deployedAddr, initData, vm.GasBudget{ExecutionGas: 1_000_000})
	r.NoError(err)
	vals, err = accountABI.Unpack("isInitialized", out)
	r.NoError(err)
	r.True(vals[0].(bool))

	// 3. Standalone hybrid deployment (ML-DSA-65 + SLH-DSA-192s, locked).
	slhPK, slhSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)
	hybAddr := crypto.CreateAddress(deployer, db.GetNonce(deployer))
	hybBHash := pqBundleHash(pqcrypto.AlgMLDSA65, mlPK, pqcrypto.AlgSLHDSASHA2192s, slhPK)
	hybDigest := pqInitDigest(chainID, hybAddr, hybBHash, true, 0, deadline)
	mlHybSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, hybDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)
	slhHybSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, hybDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)

	hybInit := packInitCode(
		keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: mlPK},
		keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slhPK},
		true, deadline, mlHybSig, slhHybSig,
	)
	_, deployedHybAddr, _, err := machine.Create(deployer, hybInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
	r.NoError(err)
	r.Equal(hybAddr, deployedHybAddr)

	// 4. Reject non-lattice primary in hybrid constructor.
	badInit := packInitCode(
		keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slhPK},
		keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slhPK},
		true, deadline, slhHybSig, slhHybSig,
	)
	ret, _, _, err := machine.Create(deployer, badInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])
}

// TestIoTeXPQAccountSecurityInvariantsLiveEVM tests isolated security edge cases:
//   - Cross-family hybrid enforcement (ML-DSA primary + Core Hash Anchor secondary)
//   - Isolated keyNonce replay protection (rotating K1 -> K2 -> K1, then replaying nonce-1 sig)
//   - Exact deadline boundary (block.number == deadline passes; block.number > deadline reverts)
//   - Cross-account & cross-chain domain separation
//   - Fail-closed ERC-1271 on malformed ABI payloads (returns 0xffffffff, never reverts)
//   - execute / executeBatch value transfer, OnlySelf enforcement, and CallFailed rollback
func TestIoTeXPQAccountSecurityInvariantsLiveEVM(t *testing.T) {
	r := require.New(t)
	const (
		chainID  = uint64(4689)
		blockNum = uint64(100)
	)
	accountABI := pq.IoTeXPQAccountABI()
	accountAddr := common.BytesToAddress([]byte{0xd1})
	otherAccount := common.BytesToAddress([]byte{0xd2})
	sponsorAddr := common.BytesToAddress([]byte{0xd3})
	recipientAddr := common.BytesToAddress([]byte{0xd4})

	machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
	db.SetCode(accountAddr, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
	db.AddBalance(accountAddr, uint256.NewInt(1_000_000), 0)
	db.Prepare(rules, sponsorAddr, common.Address{}, &accountAddr, activePrecompiles(rules, fCtx), nil)

	callAs := func(caller common.Address, method string, args ...any) ([]byte, error) {
		calldata, err := accountABI.Pack(method, args...)
		r.NoError(err)
		out, _, err := machine.Call(caller, accountAddr, calldata, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		return out, err
	}

	ml1PK, ml1SK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	ml2PK, ml2SK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	slhPK, _, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)

	// 1. Cross-family hybrid check on initializeHybrid: hash primary rejected with InvalidAlgorithm.
	ret, err := callAs(
		accountAddr, "initializeHybrid",
		pqcrypto.AlgSLHDSASHA2192s, slhPK,
		pqcrypto.AlgSLHDSASHA2192s, slhPK,
		true, blockNum, []byte{1}, []byte{1},
	)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])

	// Non-anchor secondary (SLH-DSA-128f = 0x0011) rejected with AnchorRequired.
	ret, err = callAs(
		accountAddr, "initializeHybrid",
		pqcrypto.AlgMLDSA65, ml1PK,
		uint16(0x0011), slhPK,
		true, blockNum, []byte{1}, []byte{1},
	)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "AnchorRequired"), ret[:4])

	// 2. Deadline boundary: deadline == blockNum - 1 reverts with ExpiredDeadline.
	bHash1 := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, 0, nil)
	expiredDigest := pqInitDigest(chainID, accountAddr, bHash1, false, 0, blockNum-1)
	expiredSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, expiredDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)
	ret, err = callAs(accountAddr, "initializeSingle", pqcrypto.AlgMLDSA65, ml1PK, blockNum-1, expiredSig)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "ExpiredDeadline"), ret[:4])

	// 3. Cross-account & cross-chain binding rejected with InvalidSignature.
	wrongAcctDigest := pqInitDigest(chainID, otherAccount, bHash1, false, 0, blockNum)
	wrongAcctSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, wrongAcctDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)
	ret, err = callAs(accountAddr, "initializeSingle", pqcrypto.AlgMLDSA65, ml1PK, blockNum, wrongAcctSig)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

	wrongChainDigest := pqInitDigest(4690, accountAddr, bHash1, false, 0, blockNum)
	wrongChainSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, wrongChainDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)
	ret, err = callAs(accountAddr, "initializeSingle", pqcrypto.AlgMLDSA65, ml1PK, blockNum, wrongChainSig)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

	// Exact deadline boundary (deadline == blockNum) succeeds.
	exactDigest := pqInitDigest(chainID, accountAddr, bHash1, false, 0, blockNum)
	exactSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, exactDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)
	_, err = callAs(accountAddr, "initializeSingle", pqcrypto.AlgMLDSA65, ml1PK, blockNum, exactSig)
	r.NoError(err)

	// 4. Isolated keyNonce replay check: rotate ML1 -> ML2 (nonce 1->2), ML2 -> ML1 (nonce 2->3),
	// then replay the exact nonce-1 ML1->ML2 rotation while ML1 is active again.
	bHash2 := pqBundleHash(pqcrypto.AlgMLDSA65, ml2PK, 0, nil)
	d12 := pqRotateDigest(chainID, accountAddr, bHash1, bHash2, false, 1, blockNum)
	sig12Cur, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, d12.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	sig12New, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, d12.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	_, err = callAs(sponsorAddr, "rotateKey", pqcrypto.AlgMLDSA65, ml2PK, blockNum, ml1PK, sig12Cur, sig12New)
	r.NoError(err)

	d21 := pqRotateDigest(chainID, accountAddr, bHash2, bHash1, false, 2, blockNum)
	sig21Cur, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, d21.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	sig21New, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, d21.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	_, err = callAs(sponsorAddr, "rotateKey", pqcrypto.AlgMLDSA65, ml1PK, blockNum, ml2PK, sig21Cur, sig21New)
	r.NoError(err)

	// Now currentPk IS ml1PK again, so PublicKeyMismatch does NOT trigger — keyNonce=3 blocks replay!
	ret, err = callAs(sponsorAddr, "rotateKey", pqcrypto.AlgMLDSA65, ml2PK, blockNum, ml1PK, sig12Cur, sig12New)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

	// Cross-account & cross-chain rotation signatures rejected with InvalidSignature.
	dWrongAcct := pqRotateDigest(chainID, otherAccount, bHash1, bHash2, false, 3, blockNum)
	sWrongAcctCur, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dWrongAcct.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	sWrongAcctNew, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, dWrongAcct.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	ret, err = callAs(sponsorAddr, "rotateKey", pqcrypto.AlgMLDSA65, ml2PK, blockNum, ml1PK, sWrongAcctCur, sWrongAcctNew)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

	dWrongChain := pqRotateDigest(4690, accountAddr, bHash1, bHash2, false, 3, blockNum)
	sWrongChainCur, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dWrongChain.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	sWrongChainNew, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, dWrongChain.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	ret, err = callAs(sponsorAddr, "rotateKey", pqcrypto.AlgMLDSA65, ml2PK, blockNum, ml1PK, sWrongChainCur, sWrongChainNew)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

	// Cross-account & cross-chain ERC-1271 signatures return 0xffffffff.
	bytesType, _ := abi.NewType("bytes", "", nil)
	singleSigArgs := abi.Arguments{{Type: bytesType}, {Type: bytesType}}
	appHash := crypto.Keccak256Hash([]byte("malformed-erc1271"))
	for _, badDigest := range []common.Hash{
		pqERC1271Digest(chainID, otherAccount, appHash),
		pqERC1271Digest(4690, accountAddr, appHash),
	} {
		sig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, badDigest.Bytes(), []byte("IoTeX-PQ-ERC1271-v1"))
		r.NoError(err)
		packed, err := singleSigArgs.Pack(ml1PK, sig)
		r.NoError(err)
		out, err := callAs(sponsorAddr, "isValidSignature", appHash, packed)
		r.NoError(err)
		r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(out[:4]))
	}

	// 5. Cross-family enforcement on upgradeToHybridBundle: hash primary rejected.
	ret, err = callAs(
		sponsorAddr, "upgradeToHybridBundle",
		pqcrypto.AlgSLHDSASHA2192s, slhPK,
		pqcrypto.AlgSLHDSASHA2192s, slhPK,
		true, blockNum, ml1PK, sig12Cur, sig12Cur, sig12Cur,
	)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])

	// 6. Malformed ERC-1271 payloads MUST return 0xffffffff (never revert).
	for _, malformed := range [][]byte{{}, {0x01, 0x02, 0x03}, make([]byte, 63), make([]byte, 128)} {
		out, err := callAs(sponsorAddr, "isValidSignature", appHash, malformed)
		r.NoError(err, "malformed ERC-1271 payload must return 0xffffffff, not revert")
		r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(out[:4]))
	}

	// 7. execute / executeBatch: external caller blocked (OnlySelf), self-call transfers value,
	// failing single execute & failing batch subcall revert atomically with CallFailed.
	ret, err = callAs(sponsorAddr, "execute", recipientAddr, big.NewInt(100), []byte{})
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "OnlySelf"), ret[:4])

	_, err = callAs(accountAddr, "execute", recipientAddr, big.NewInt(250), []byte{})
	r.NoError(err)
	r.Equal(uint64(250), db.GetBalance(recipientAddr).Uint64())

	badCalldata, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml1PK, blockNum, exactSig)
	r.NoError(err)
	ret, err = callAs(accountAddr, "execute", accountAddr, big.NewInt(0), badCalldata)
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "CallFailed"), ret[:4])

	type callStruct struct {
		Target common.Address `abi:"target"`
		Value  *big.Int       `abi:"value"`
		Data   []byte         `abi:"data"`
	}
	_, err = callAs(accountAddr, "executeBatch", []callStruct{
		{Target: recipientAddr, Value: big.NewInt(100), Data: nil},
		{Target: recipientAddr, Value: big.NewInt(150), Data: nil},
	})
	r.NoError(err)
	r.Equal(uint64(500), db.GetBalance(recipientAddr).Uint64())

	// Batch where call[1] fails rolls back call[0].
	ret, err = callAs(accountAddr, "executeBatch", []callStruct{
		{Target: recipientAddr, Value: big.NewInt(500), Data: nil},
		{Target: accountAddr, Value: big.NewInt(0), Data: badCalldata},
	})
	r.ErrorIs(err, vm.ErrExecutionReverted)
	r.Equal(customErrorSelector(accountABI, "CallFailed"), ret[:4])
	r.Equal(uint64(500), db.GetBalance(recipientAddr).Uint64(), "failed batch must roll back earlier subcall")
}
