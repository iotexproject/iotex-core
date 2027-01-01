// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

// TestIoTeXPQAccountRound4AntiTakeoverGuards tests the five anti-takeover and
// anti-theft authorization guards identified by Round 4 mutation testing, with
// one isolated test per check (every other parameter and signature valid) and
// exact custom error assertions:
//  1. current key signature in rotateKey -> InvalidSignature
//  2. SingleSchemeExpected in upgradeToHybridBundle -> SingleSchemeExpected
//  3. current lattice signature in rotateHybridBundle -> InvalidSignature
//  4. onlySelf on initializeHybrid -> OnlySelf
//  5. onlySelf on executeBatch -> OnlySelf
func TestIoTeXPQAccountRound4AntiTakeoverGuards(t *testing.T) {
	const (
		chainID  = uint64(4689)
		blockNum = uint64(100)
		deadline = uint64(200)
	)
	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	type callStruct struct {
		Target common.Address `abi:"target"`
		Value  *big.Int       `abi:"value"`
		Data   []byte         `abi:"data"`
	}
	accountABI := pq.IoTeXPQAccountABI()

	ml1PK, ml1SK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	require.NoError(t, err)
	atkPK, atkSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	require.NoError(t, err)
	slh1PK, slh1SK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	require.NoError(t, err)
	atkSlhPK, atkSlhSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	require.NoError(t, err)

	t.Run("1_rotateKey_current_key_signature", func(t *testing.T) {
		r := require.New(t)
		acct := common.BytesToAddress([]byte{0x41})
		sponsor := common.BytesToAddress([]byte{0x42})
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, sponsor, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		curBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, 0, nil)
		initDigest := pqInitDigest(chainID, acct, curBHash, false, 0, deadline)
		initSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		initCD, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml1PK, deadline, initSig)
		r.NoError(err)
		_, _, err = machine.Call(acct, acct, initCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// Attacker knows victim's public key ml1PK, computes the exact rotation
		// digest at nonce=1, signs a valid newPopSig with atkSK, and submits
		// victim's ml1PK with a forged/corrupted currentSig.
		newBHash := pqBundleHash(pqcrypto.AlgMLDSA65, atkPK, 0, nil)
		rotDigest := pqRotateDigest(chainID, acct, curBHash, newBHash, false, 1, deadline)
		validNewPop, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		forgedCurSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)

		rotCD, err := accountABI.Pack("rotateKey", pqcrypto.AlgMLDSA65, atkPK, deadline, ml1PK, forgedCurSig, validNewPop)
		r.NoError(err)
		ret, _, err := machine.Call(sponsor, acct, rotCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

		// Control: with valid currentSig from ml1SK and the exact same validNewPop, rotateKey succeeds.
		validCurSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		validRotCD, err := accountABI.Pack("rotateKey", pqcrypto.AlgMLDSA65, atkPK, deadline, ml1PK, validCurSig, validNewPop)
		r.NoError(err)
		_, _, err = machine.Call(sponsor, acct, validRotCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
	})

	t.Run("2_upgradeToHybridBundle_SingleSchemeExpected", func(t *testing.T) {
		r := require.New(t)
		acct := common.BytesToAddress([]byte{0x43})
		sponsor := common.BytesToAddress([]byte{0x44})
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, sponsor, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		// Initialize locked 2-of-2 hybrid (ML-DSA-65 + SLH-DSA-192s, isHybridRequired = true).
		hybBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		initDigest := pqInitDigest(chainID, acct, hybBHash, true, 0, deadline)
		s1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		s2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		initCD, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, s1, s2)
		r.NoError(err)
		_, _, err = machine.Call(acct, acct, initCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// Attack if SingleSchemeExpected regresses: compromised lattice key ml1SK
		// alone signs the exact single-key curBHash formula used by upgradeToHybridBundle
		// plus valid new primary and new anchor PoPs to replace the anchor!
		singleCurBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, 0, nil)
		atkHybBHash := pqBundleHash(pqcrypto.AlgMLDSA65, atkPK, pqcrypto.AlgSLHDSASHA2192s, atkSlhPK)
		upgDigest := pqRotateDigest(chainID, acct, singleCurBHash, atkHybBHash, true, 1, deadline)
		curSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, upgDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		newPrimPop, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, upgDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		newSecPop, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, atkSlhSK, upgDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)

		upgCD, err := accountABI.Pack(
			"upgradeToHybridBundle",
			pqcrypto.AlgMLDSA65, atkPK,
			pqcrypto.AlgSLHDSASHA2192s, atkSlhPK,
			true, deadline,
			ml1PK, curSig, newPrimPop, newSecPop,
		)
		r.NoError(err)
		ret, _, err := machine.Call(sponsor, acct, upgCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "SingleSchemeExpected"), ret[:4])
	})

	t.Run("3_rotateHybridBundle_current_lattice_signature", func(t *testing.T) {
		r := require.New(t)
		acct := common.BytesToAddress([]byte{0x45})
		sponsor := common.BytesToAddress([]byte{0x46})
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, sponsor, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		hybBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		initDigest := pqInitDigest(chainID, acct, hybBHash, true, 0, deadline)
		s1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		s2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		initCD, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, s1, s2)
		r.NoError(err)
		_, _, err = machine.Call(acct, acct, initCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// Everything valid except currentPrimarySig (anchor sig + both new PoPs valid,
		// both current public keys match stored hashes).
		newHybBHash := pqBundleHash(pqcrypto.AlgMLDSA65, atkPK, pqcrypto.AlgSLHDSASHA2192s, atkSlhPK)
		rotDigest := pqRotateDigest(chainID, acct, hybBHash, newHybBHash, true, 1, deadline)
		forgedPrimSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		validAnchorSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		validNewPrimPop, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		validNewSecPop, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, atkSlhSK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)

		rotCD, err := accountABI.Pack(
			"rotateHybridBundle",
			keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: atkPK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: atkSlhPK},
			true, deadline,
			ml1PK, slh1PK,
			forgedPrimSig, validAnchorSig, validNewPrimPop, validNewSecPop,
		)
		r.NoError(err)
		ret, _, err := machine.Call(sponsor, acct, rotCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

		// Control: with valid currentPrimarySig from ml1SK, the exact same rotation succeeds.
		validPrimSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, rotDigest.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		validRotCD, err := accountABI.Pack(
			"rotateHybridBundle",
			keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: atkPK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: atkSlhPK},
			true, deadline,
			ml1PK, slh1PK,
			validPrimSig, validAnchorSig, validNewPrimPop, validNewSecPop,
		)
		r.NoError(err)
		_, _, err = machine.Call(sponsor, acct, validRotCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
	})

	t.Run("4_initializeHybrid_onlySelf", func(t *testing.T) {
		r := require.New(t)
		acct := common.BytesToAddress([]byte{0x47})
		stranger := common.BytesToAddress([]byte{0x48})
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, stranger, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		// Uninitialized delegated account: stranger submits completely valid PoPs
		// bound to acct's address. Must revert with OnlySelf.
		atkBHash := pqBundleHash(pqcrypto.AlgMLDSA65, atkPK, pqcrypto.AlgSLHDSASHA2192s, atkSlhPK)
		initDigest := pqInitDigest(chainID, acct, atkBHash, true, 0, deadline)
		pPop, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		sPop, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, atkSlhSK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)

		initCD, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, atkPK, pqcrypto.AlgSLHDSASHA2192s, atkSlhPK, true, deadline, pPop, sPop)
		r.NoError(err)
		ret, _, err := machine.Call(stranger, acct, initCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlySelf"), ret[:4])

		// Control: calling the exact same valid payload from acct itself succeeds.
		_, _, err = machine.Call(acct, acct, initCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
	})

	t.Run("5_executeBatch_onlySelf", func(t *testing.T) {
		r := require.New(t)
		acct := common.BytesToAddress([]byte{0x49})
		stranger := common.BytesToAddress([]byte{0x4a})
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		db.AddBalance(acct, uint256.NewInt(1_000_000), 0)
		db.Prepare(rules, stranger, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		batchCD, err := accountABI.Pack("executeBatch", []callStruct{
			{Target: stranger, Value: big.NewInt(750), Data: nil},
		})
		r.NoError(err)
		ret, _, err := machine.Call(stranger, acct, batchCD, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlySelf"), ret[:4])
		r.Equal(uint64(1_000_000), db.GetBalance(acct).Uint64())

		// Control: calling the exact same batch from acct itself transfers 750 wei.
		_, _, err = machine.Call(acct, acct, batchCD, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.NoError(err)
		r.Equal(uint64(750), db.GetBalance(stranger).Uint64())
	})
}

// TestIoTeXPQAccountRound4OwnerGuardsDisabledAnchorAndRetirement covers Round 4
// Before-Deployment Items 2 and 4 plus P3 guard checks:
//   - AlreadyInitialized in _initializeHybrid (self-call on initialized account)
//   - SingleSchemeExpected in rotateKey (on unlocked hybrid account where !isHybridRequired)
//   - Disabled-anchor checks in initializeHybrid, upgradeToHybridBundle, and rotateHybridBundle
//   - Locked-hybrid grace-period downgradeToSingleKey when SLH-DSA-192s is disabled in 0x64000c
//   - P3 checks: OnlyEntryPoint / InvalidApproveScope / NotInitialized on validateFrame,
//     ExpiredDeadline, new-key PoP verification, and allowed algorithm lists
func TestIoTeXPQAccountRound4OwnerGuardsDisabledAnchorAndRetirement(t *testing.T) {
	const (
		chainID    = uint64(4689)
		blockNum   = uint64(100)
		deadline   = uint64(200)
		algMLDSA44 = uint16(0x0001)
		algMLDSA87 = uint16(0x0003)
		algSLH128s = uint16(0x0010)
		algSLH256s = uint16(0x0014)
	)
	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	accountABI := pq.IoTeXPQAccountABI()
	oracleAddr := common.HexToAddress("0x000000000000000000000000000000000064000c")

	// Bytecode helper returning true iff oracle input algID == disabledAlg.
	singleDisabledOracleCode := func(disabledAlg byte) []byte {
		return []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.PUSH1), disabledAlg, byte(vm.EQ),
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		}
	}

	ml1PK, ml1SK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	require.NoError(t, err)
	ml2PK, ml2SK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	require.NoError(t, err)
	ml87Pub, ml87Priv, err := mldsa87.GenerateKey(nil)
	require.NoError(t, err)
	ml87PK, err := ml87Pub.MarshalBinary()
	require.NoError(t, err)
	signML87 := func(msg, ctx []byte) []byte {
		sig := make([]byte, mldsa87.SignatureSize)
		require.NoError(t, mldsa87.SignTo(ml87Priv, msg, ctx, false, sig))
		return sig
	}
	slh1PK, slh1SK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	require.NoError(t, err)
	slh2PK, slh2SK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	require.NoError(t, err)

	t.Run("AlreadyInitialized_in_initializeHybrid_and_SingleSchemeExpected_in_rotateKey", func(t *testing.T) {
		r := require.New(t)
		acct := common.BytesToAddress([]byte{0x51})
		sponsor := common.BytesToAddress([]byte{0x52})
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, sponsor, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		// Initialize as UNLOCKED hybrid (isHybridRequired = false, nonce = 1).
		hyb1BHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		dInit := pqInitDigest(chainID, acct, hyb1BHash, false, 0, deadline)
		pInit, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		sInit, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		initCD, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, pInit, sInit)
		r.NoError(err)
		_, _, err = machine.Call(acct, acct, initCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// Bump nonce to 2 so re-init would observably reset keyNonce if AlreadyInitialized regressed.
		bumpCD, err := accountABI.Pack("bumpKeyNonce")
		r.NoError(err)
		_, _, err = machine.Call(acct, acct, bumpCD, vm.GasBudget{ExecutionGas: 1_000_000}, new(uint256.Int))
		r.NoError(err)

		// 1. Self-call to initializeHybrid with completely valid PoPs MUST revert AlreadyInitialized.
		hyb2BHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml2PK, pqcrypto.AlgSLHDSASHA2192s, slh2PK)
		dReInit := pqInitDigest(chainID, acct, hyb2BHash, true, 0, deadline)
		pRe, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, dReInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		sRe, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dReInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		reInitCD, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml2PK, pqcrypto.AlgSLHDSASHA2192s, slh2PK, true, deadline, pRe, sRe)
		r.NoError(err)
		ret, _, err := machine.Call(acct, acct, reInitCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlreadyInitialized"), ret[:4])

		// 2. Calling rotateKey on an UNLOCKED hybrid (!isHybridRequired && secondaryAlgID != 0)
		// with valid primary signature and valid new PoP MUST revert SingleSchemeExpected
		// (not HybridPolicyLocked).
		singleCurBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, 0, nil)
		singleNewBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml2PK, 0, nil)
		dRot := pqRotateDigest(chainID, acct, singleCurBHash, singleNewBHash, false, 2, deadline)
		curSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		newPop, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, dRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		rotCD, err := accountABI.Pack("rotateKey", pqcrypto.AlgMLDSA65, ml2PK, deadline, ml1PK, curSig, newPop)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, acct, rotCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "SingleSchemeExpected"), ret[:4])
	})

	t.Run("disabled_anchor_and_primary_oracle_checks_and_locked_hybrid_retirement", func(t *testing.T) {
		r := require.New(t)
		uninitAcct := common.BytesToAddress([]byte{0x53})
		singleAcct := common.BytesToAddress([]byte{0x54})
		lockedHybAcct := common.BytesToAddress([]byte{0x55})
		sponsor := common.BytesToAddress([]byte{0x56})

		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		for _, a := range []common.Address{uninitAcct, singleAcct, lockedHybAcct} {
			db.SetCode(a, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		}
		db.Prepare(rules, sponsor, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)

		// Setup singleAcct (ML-DSA-65) and lockedHybAcct (ML-DSA-65 + SLH-DSA-192s, locked) BEFORE oracle disables SLH-DSA-192s.
		singleBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, 0, nil)
		dSingle := pqInitDigest(chainID, singleAcct, singleBHash, false, 0, deadline)
		sSingle, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dSingle.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdSingle, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml1PK, deadline, sSingle)
		r.NoError(err)
		_, _, err = machine.Call(singleAcct, singleAcct, cdSingle, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		hybBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		dHyb := pqInitDigest(chainID, lockedHybAcct, hybBHash, true, 0, deadline)
		sHyb1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dHyb.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		sHyb2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dHyb.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdHyb, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, sHyb1, sHyb2)
		r.NoError(err)
		_, _, err = machine.Call(lockedHybAcct, lockedHybAcct, cdHyb, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// Now deploy oracle at 0x64000c disabling ONLY SLH-DSA-192s (0x0012), while 0x64000B stays active (Step 1 grace period).
		db.SetCode(oracleAddr, singleDisabledOracleCode(0x12), tracing.CodeChangeUnspecified)

		// (a) initializeHybrid rejects disabled anchor (ML-DSA-65 enabled, SLH-DSA-192s disabled) -> AlgorithmDisabled.
		dUninitHyb := pqInitDigest(chainID, uninitAcct, hybBHash, true, 0, deadline)
		sU1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dUninitHyb.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		sU2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dUninitHyb.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdUninitHyb, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, sU1, sU2)
		r.NoError(err)
		ret, _, err := machine.Call(uninitAcct, uninitAcct, cdUninitHyb, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		// (b) upgradeToHybridBundle rejects disabled anchor (ML-DSA-65 enabled, SLH-DSA-192s disabled) -> AlgorithmDisabled.
		dUpg := pqRotateDigest(chainID, singleAcct, singleBHash, hybBHash, true, 1, deadline)
		sUpgCur, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dUpg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sUpgAnch, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dUpg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		cdUpg, err := accountABI.Pack("upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, ml1PK, sUpgCur, sUpgCur, sUpgAnch)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, singleAcct, cdUpg, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		// (c) rotateHybridBundle rejects disabled new anchor (ML-DSA-87 enabled, SLH-DSA-192s disabled) -> AlgorithmDisabled.
		hyb87BHash := pqBundleHash(algMLDSA87, ml87PK, pqcrypto.AlgSLHDSASHA2192s, slh2PK)
		dRotHyb := pqRotateDigest(chainID, lockedHybAcct, hybBHash, hyb87BHash, true, 1, deadline)
		sRH1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dRotHyb.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sRH2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dRotHyb.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sRH3 := signML87(dRotHyb.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		sRH4, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dRotHyb.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		cdRotHyb, err := accountABI.Pack(
			"rotateHybridBundle",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, deadline,
			ml1PK, slh1PK, sRH1, sRH2, sRH3, sRH4,
		)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, lockedHybAcct, cdRotHyb, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		// (d) Locked hybrid grace-period migration via downgradeToSingleKey when anchor is retired in 0x64000c:
		// First, downgrading INTO the disabled SLH-DSA-192s must fail with AlgorithmDisabled.
		disabledTargetBHash := pqBundleHash(pqcrypto.AlgSLHDSASHA2192s, slh2PK, 0, nil)
		dDownBadAlg := pqRotateDigest(chainID, lockedHybAcct, hybBHash, disabledTargetBHash, false, 1, deadline)
		sDB1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dDownBadAlg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sDB2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dDownBadAlg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sDB3, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dDownBadAlg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		cdDownBadAlg, err := accountABI.Pack("downgradeToSingleKey", pqcrypto.AlgSLHDSASHA2192s, slh2PK, deadline, ml1PK, slh1PK, sDB1, sDB2, sDB3)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, lockedHybAcct, cdDownBadAlg, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		// Second, if ONLY ML-DSA-65 (0x02) is disabled (anchor SLH-DSA-192s is NOT disabled),
		// locked hybrid still reverts HybridPolicyLocked on downgradeToSingleKey!
		ml87SingleBHash := pqBundleHash(algMLDSA87, ml87PK, 0, nil)
		dDown87 := pqRotateDigest(chainID, lockedHybAcct, hybBHash, ml87SingleBHash, false, 1, deadline)
		sD1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dDown87.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sD2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dDown87.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sD3 := signML87(dDown87.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))

		db.SetCode(oracleAddr, singleDisabledOracleCode(0x02), tracing.CodeChangeUnspecified)
		// Verify disabled-primary oracle checks when ML-DSA-65 (0x02) is disabled and SLH-DSA-192s (0x12) is enabled:
		cdUninitSingle, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml1PK, deadline, sSingle)
		r.NoError(err)
		ret, _, err = machine.Call(uninitAcct, uninitAcct, cdUninitSingle, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		ret, _, err = machine.Call(uninitAcct, uninitAcct, cdUninitHyb, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		cdRotDisabledNew, err := accountABI.Pack("rotateKey", pqcrypto.AlgMLDSA65, ml2PK, deadline, ml1PK, sSingle, sSingle)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, singleAcct, cdRotDisabledNew, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		ret, _, err = machine.Call(sponsor, singleAcct, cdUpg, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		cdRotHybDisabledPrim, err := accountABI.Pack(
			"rotateHybridBundle",
			keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: ml2PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, deadline,
			ml1PK, slh1PK, sRH1, sRH2, sRH1, sRH4,
		)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, lockedHybAcct, cdRotHybDisabledPrim, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		cdDown87, err := accountABI.Pack("downgradeToSingleKey", algMLDSA87, ml87PK, deadline, ml1PK, slh1PK, sD1, sD2, sD3)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, lockedHybAcct, cdDown87, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "HybridPolicyLocked"), ret[:4])

		// Restore oracle disabling SLH-DSA-192s (0x12).
		db.SetCode(oracleAddr, singleDisabledOracleCode(0x12), tracing.CodeChangeUnspecified)

		// Third, neither a compromised lattice key alone (corrupted anchor sig), nor anchor alone
		// (corrupted primary sig), nor missing new-key PoP can downgrade during the grace period!
		for _, tc := range []struct {
			p, s, n []byte
		}{
			{sD1, flipped(sD2, 0), sD3},
			{flipped(sD1, 0), sD2, sD3},
			{sD1, sD2, flipped(sD3, 0)},
		} {
			cdBad, err := accountABI.Pack("downgradeToSingleKey", algMLDSA87, ml87PK, deadline, ml1PK, slh1PK, tc.p, tc.s, tc.n)
			r.NoError(err)
			ret, _, err = machine.Call(sponsor, lockedHybAcct, cdBad, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])
		}

		// Fourth, owner with BOTH valid primary + retiring anchor signatures + new ML-DSA-87 PoP
		// cleanly migrates to enabled ML-DSA-87 at the same 0x address!
		_, _, err = machine.Call(sponsor, lockedHybAcct, cdDown87, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		cfgCD, err := accountABI.Pack("getAccountConfig")
		r.NoError(err)
		cfgOut, _, err := machine.StaticCall(sponsor, lockedHybAcct, cfgCD, vm.GasBudget{ExecutionGas: 1_000_000})
		r.NoError(err)
		cfgVals, err := accountABI.Unpack("getAccountConfig", cfgOut)
		r.NoError(err)
		r.Equal(algMLDSA87, cfgVals[0].(uint16))
		r.Equal(uint16(0), cfgVals[1].(uint16))
		r.False(cfgVals[2].(bool), "isHybridRequired must be cleared after retired-anchor downgrade")
		r.Equal(uint64(2), cfgVals[3].(uint64))

		baseSlot := common.HexToHash("0x1537ef3affa891b578dbc0960e8f3ff67da9cb60ba7be5d1bc23452a6047e100")
		slot2 := common.BigToHash(new(big.Int).Add(baseSlot.Big(), big.NewInt(2)))
		r.Equal(common.Hash{}, db.GetState(lockedHybAcct, slot2), "slot+2 must be zeroed back to 2-slot single-key layout")

		// Fifth, subsequent rotateKey on the kept address works cleanly (ML-DSA-87 -> ML-DSA-65, nonce 2 -> 3)!
		ml2SingleBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml2PK, 0, nil)
		dNextRot := pqRotateDigest(chainID, lockedHybAcct, ml87SingleBHash, ml2SingleBHash, false, 2, deadline)
		sNextCur := signML87(dNextRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		sNextPop, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, dNextRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		cdNextRot, err := accountABI.Pack("rotateKey", pqcrypto.AlgMLDSA65, ml2PK, deadline, ml87PK, sNextCur, sNextPop)
		r.NoError(err)
		_, _, err = machine.Call(sponsor, lockedHybAcct, cdNextRot, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
	})

	t.Run("p3_validateFrame_deadlines_new_pops_and_allowlists", func(t *testing.T) {
		r := require.New(t)
		deployer := common.BytesToAddress([]byte{0x61})
		adapterAddr := common.BytesToAddress([]byte{0x62})
		frameOpsAddr := common.BytesToAddress([]byte{0x63})
		entryPoint := common.HexToAddress("0x00000000000000000000000000000000000000AA")

		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		db.SetCode(adapterAddr, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin), tracing.CodeChangeUnspecified)
		db.SetCode(frameOpsAddr, pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, deployer, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)

		ctorArgs, err := accountABI.Pack("", adapterAddr, frameOpsAddr, keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{})
		r.NoError(err)
		_, uninitConfigured, _, err := machine.Create(deployer, append(pq.MustDecodeHex(pq.IoTeXPQAccountBin), ctorArgs...), vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// validateFrame guards: OnlyEntryPoint, InvalidApproveScope, NotInitialized.
		vfValidScope, err := accountABI.Pack("validateFrame", uint8(3))
		r.NoError(err)
		ret, _, err := machine.Call(deployer, uninitConfigured, vfValidScope, vm.GasBudget{ExecutionGas: 1_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlyEntryPoint"), ret[:4])

		for _, badScope := range []uint8{0, 4} {
			vfBad, err := accountABI.Pack("validateFrame", badScope)
			r.NoError(err)
			ret, _, err = machine.Call(entryPoint, uninitConfigured, vfBad, vm.GasBudget{ExecutionGas: 1_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "InvalidApproveScope"), ret[:4])
		}

		ret, _, err = machine.Call(entryPoint, uninitConfigured, vfValidScope, vm.GasBudget{ExecutionGas: 1_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "NotInitialized"), ret[:4])

		// ExpiredDeadline & corrupted new-key PoP on initializeHybrid.
		eoa := common.BytesToAddress([]byte{0x64})
		db.SetCode(eoa, db.GetCode(uninitConfigured), tracing.CodeChangeUnspecified)
		hyb1BHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		dExpInit := pqInitDigest(chainID, eoa, hyb1BHash, false, 0, blockNum-1)
		pExp, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dExpInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		sExp, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dExpInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdExpInit, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, blockNum-1, pExp, sExp)
		r.NoError(err)
		ret, _, err = machine.Call(eoa, eoa, cdExpInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "ExpiredDeadline"), ret[:4])

		dOkInit := pqInitDigest(chainID, eoa, hyb1BHash, false, 0, deadline)
		pOk, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dOkInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		sOk, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dOkInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		for _, tc := range []struct {
			p, s []byte
		}{
			{flipped(pOk, 0), sOk},
			{pOk, flipped(sOk, 0)},
		} {
			cdBadPop, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, tc.p, tc.s)
			r.NoError(err)
			ret, _, err = machine.Call(eoa, eoa, cdBadPop, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])
		}

		// Initialize eoa as single-key first to test rotateKey & upgradeToHybridBundle deadlines/PoPs/allowlists.
		bSingle1 := pqBundleHash(pqcrypto.AlgMLDSA65, ml1PK, 0, nil)
		bSingle2 := pqBundleHash(pqcrypto.AlgMLDSA65, ml2PK, 0, nil)
		dSingleInit := pqInitDigest(chainID, eoa, bSingle1, false, 0, deadline)
		sSingleInit, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dSingleInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdSingleInit, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml1PK, deadline, sSingleInit)
		r.NoError(err)
		_, _, err = machine.Call(eoa, eoa, cdSingleInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// rotateKey: unrotatable alg -> InvalidAlgorithm; expired -> ExpiredDeadline; corrupted newPopSig -> InvalidSignature.
		cdRotBadAlg, err := accountABI.Pack("rotateKey", algSLH256s, make([]byte, 64), deadline, ml1PK, sSingleInit, sSingleInit)
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdRotBadAlg, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])

		dRotExp := pqRotateDigest(chainID, eoa, bSingle1, bSingle2, false, 1, blockNum-1)
		sRE1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dRotExp.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sRE2, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, dRotExp.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		cdRotExp, err := accountABI.Pack("rotateKey", pqcrypto.AlgMLDSA65, ml2PK, blockNum-1, ml1PK, sRE1, sRE2)
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdRotExp, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "ExpiredDeadline"), ret[:4])

		dRotOk := pqRotateDigest(chainID, eoa, bSingle1, bSingle2, false, 1, deadline)
		sRO1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dRotOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sRO2, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, dRotOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		cdRotBadNewPop, err := accountABI.Pack("rotateKey", pqcrypto.AlgMLDSA65, ml2PK, deadline, ml1PK, sRO1, flipped(sRO2, 0))
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdRotBadNewPop, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

		// upgradeToHybridBundle: ML-DSA-44 primary -> InvalidAlgorithm; SLH-128s secondary -> AnchorRequired;
		// expired -> ExpiredDeadline; corrupted newPrimaryPopSig / newSecondaryPopSig -> InvalidSignature.
		cdUpg44, err := accountABI.Pack("upgradeToHybridBundle", algMLDSA44, make([]byte, 1312), pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, ml1PK, sRO1, sRO1, sOk)
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdUpg44, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])

		cdUpg128s, err := accountABI.Pack("upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml1PK, algSLH128s, make([]byte, 32), false, deadline, ml1PK, sRO1, sRO1, sOk)
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdUpg128s, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AnchorRequired"), ret[:4])

		dUpgExp := pqRotateDigest(chainID, eoa, bSingle1, hyb1BHash, false, 1, blockNum-1)
		sUE1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dUpgExp.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sUE2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dUpgExp.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		cdUpgExp, err := accountABI.Pack("upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, blockNum-1, ml1PK, sUE1, sUE1, sUE2)
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdUpgExp, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "ExpiredDeadline"), ret[:4])

		dUpgOk := pqRotateDigest(chainID, eoa, bSingle1, hyb1BHash, false, 1, deadline)
		sUO1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dUpgOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sUO2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dUpgOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		for _, tc := range []struct {
			p, s []byte
		}{
			{flipped(sUO1, 0), sUO2},
			{sUO1, flipped(sUO2, 0)},
		} {
			cdBad, err := accountABI.Pack("upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, ml1PK, sUO1, tc.p, tc.s)
			r.NoError(err)
			ret, _, err = machine.Call(deployer, eoa, cdBad, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])
		}
		// Upgrade eoa to unlocked hybrid (nonce 1 -> 2).
		cdUpgOk, err := accountABI.Pack("upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml1PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, ml1PK, sUO1, sUO1, sUO2)
		r.NoError(err)
		_, _, err = machine.Call(deployer, eoa, cdUpgOk, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// downgradeToSingleKey: unrotatable alg -> InvalidAlgorithm; expired -> ExpiredDeadline; corrupted newPopSig -> InvalidSignature.
		cdDownBadAlg, err := accountABI.Pack("downgradeToSingleKey", algSLH256s, make([]byte, 64), deadline, ml1PK, slh1PK, sUO1, sUO2, sUO1)
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdDownBadAlg, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])

		cdDownExp, err := accountABI.Pack("downgradeToSingleKey", pqcrypto.AlgMLDSA65, ml2PK, blockNum-1, ml1PK, slh1PK, sUO1, sUO2, sUO1)
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdDownExp, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "ExpiredDeadline"), ret[:4])

		dDownOk := pqRotateDigest(chainID, eoa, hyb1BHash, bSingle2, false, 2, deadline)
		sDO1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dDownOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sDO2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dDownOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sDO3, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, dDownOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		cdDownBadNewPop, err := accountABI.Pack("downgradeToSingleKey", pqcrypto.AlgMLDSA65, ml2PK, deadline, ml1PK, slh1PK, sDO1, sDO2, flipped(sDO3, 0))
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdDownBadNewPop, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

		// rotateHybridBundle: expired -> ExpiredDeadline; corrupted newPrimaryPopSig / newSecondaryPopSig -> InvalidSignature.
		hyb2BHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml2PK, pqcrypto.AlgSLHDSASHA2192s, slh2PK)
		cdHybExp, err := accountABI.Pack(
			"rotateHybridBundle",
			keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: ml2PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			false, blockNum-1,
			ml1PK, slh1PK, sDO1, sDO2, sDO3, sDO2,
		)
		r.NoError(err)
		ret, _, err = machine.Call(deployer, eoa, cdHybExp, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "ExpiredDeadline"), ret[:4])

		dHybOk := pqRotateDigest(chainID, eoa, hyb1BHash, hyb2BHash, false, 2, deadline)
		sHO1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml1SK, dHybOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sHO2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dHybOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sHO3, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml2SK, dHybOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sHO4, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dHybOk.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		for _, tc := range []struct {
			p, s []byte
		}{
			{flipped(sHO3, 0), sHO4},
			{sHO3, flipped(sHO4, 0)},
		} {
			cdBad, err := accountABI.Pack(
				"rotateHybridBundle",
				keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: ml2PK},
				keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
				false, deadline,
				ml1PK, slh1PK, sHO1, sHO2, tc.p, tc.s,
			)
			r.NoError(err)
			ret, _, err = machine.Call(deployer, eoa, cdBad, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])
		}
	})
}

// TestIoTeXPQAccountCanonicalAddressesAndCreate2Vector deploys all four IIP-64
// §10.1 canonical contracts via the EIP-2470 Deterministic Deployment Proxy
// (0x4e59b44847b379578588920cA78FbF26c0B4956C) in live EVM, verifies
// accountInitCodeHash and every canonical CREATE2 address, and pins a complete,
// self-contained NIST FIPS 204 ML-DSA-65 single-key CREATE2 address test vector
// for wallet conformance testing.
func TestIoTeXPQAccountCanonicalAddressesAndCreate2Vector(t *testing.T) {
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

	caller := common.BytesToAddress([]byte{0x71})
	eip2470Proxy := common.HexToAddress(pq.CanonicalCreate2Deployer)
	eip2470Runtime := pq.MustDecodeHex(
		"7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe03601600081602082378035828234f58015156039578182fd5b8082525050506014600cf3",
	)
	zeroSalt := common.HexToHash(pq.CanonicalCreate2Salt)

	machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
	db.SetCode(eip2470Proxy, eip2470Runtime, tracing.CodeChangeUnspecified)
	db.Prepare(rules, caller, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)

	deployViaEIP2470 := func(initCode []byte) common.Address {
		payload := append(append([]byte(nil), zeroSalt.Bytes()...), initCode...)
		out, _, err := machine.Call(caller, eip2470Proxy, payload, vm.GasBudget{ExecutionGas: 15_000_000}, new(uint256.Int))
		r.NoError(err)
		r.Len(out, 20)
		return common.BytesToAddress(out)
	}

	// 1. Deploy PQProofVerifierAdapter & EIP8141FrameOps at canonical addresses.
	adapterAddr := deployViaEIP2470(pq.MustDecodeHex(pq.PQProofVerifierAdapterBin))
	frameOpsAddr := deployViaEIP2470(pq.MustDecodeHex(pq.EIP8141FrameOpsBin))
	r.Equal(pq.PQProofVerifierAdapterAddr, adapterAddr.Hex())
	r.Equal(pq.EIP8141FrameOpsAddr, frameOpsAddr.Hex())

	// 2. Deploy IoTeXPQAccount canonical singleton & IoTeXPQAccountFactory.
	accountABI := pq.IoTeXPQAccountABI()
	acctArgs, err := accountABI.Pack("", adapterAddr, frameOpsAddr, keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{})
	r.NoError(err)
	singletonInitCode := append(pq.MustDecodeHex(pq.IoTeXPQAccountBin), acctArgs...)
	r.Equal(pq.CanonicalAccountInitCodeHash, crypto.Keccak256Hash(singletonInitCode).Hex())

	singletonAddr := deployViaEIP2470(singletonInitCode)
	r.Equal(pq.IoTeXPQAccountSingletonAddr, singletonAddr.Hex())
	singletonRuntimeCodeHash := db.GetCodeHash(singletonAddr)

	factoryABI := pq.IoTeXPQAccountFactoryABI()
	factoryArgs, err := factoryABI.Pack("", adapterAddr, frameOpsAddr)
	r.NoError(err)
	factoryInitCode := append(pq.MustDecodeHex(pq.IoTeXPQAccountFactoryBin), factoryArgs...)
	factoryAddr := deployViaEIP2470(factoryInitCode)
	r.Equal(pq.IoTeXPQAccountFactoryAddr, factoryAddr.Hex())

	// Verify factory.accountInitCodeHash() in EVM matches CanonicalAccountInitCodeHash.
	initHashCD, err := factoryABI.Pack("accountInitCodeHash")
	r.NoError(err)
	initHashOut, _, err := machine.StaticCall(caller, factoryAddr, initHashCD, vm.GasBudget{ExecutionGas: 1_000_000})
	r.NoError(err)
	initHashVals, err := factoryABI.Unpack("accountInitCodeHash", initHashOut)
	r.NoError(err)
	evmAccountInitCodeHash := common.Hash(initHashVals[0].([32]byte))
	r.Equal(pq.CanonicalAccountInitCodeHash, evmAccountInitCodeHash.Hex())

	// 3. Deterministic NIST FIPS 204 ML-DSA-65 (algID = 0x0002) single-key CREATE2 vector:
	//    seed ξ = 0x000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f
	//    userSalt = 0x0000000000000000000000000000000000000000000000000000000000000001
	var seed [mldsa65.SeedSize]byte
	for i := range seed {
		seed[i] = byte(i)
	}
	pub, priv := mldsa65.NewKeyFromSeed(&seed)
	pubKey, err := pub.MarshalBinary()
	r.NoError(err)
	r.Len(pubKey, 1952)
	privKey, err := priv.MarshalBinary()
	r.NoError(err)

	const algID = pqcrypto.AlgMLDSA65 // 0x0002
	pkHash := crypto.Keccak256Hash(pubKey)
	keyHash := pqKeyHash(algID, pubKey)
	userSalt := common.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000001")

	saltBuf := make([]byte, 0, len("IoTeX-PQ-Factory-Single-v1")+2+32+32)
	saltBuf = append(saltBuf, []byte("IoTeX-PQ-Factory-Single-v1")...)
	saltBuf = binary.BigEndian.AppendUint16(saltBuf, algID)
	saltBuf = append(saltBuf, pkHash.Bytes()...)
	saltBuf = append(saltBuf, userSalt.Bytes()...)
	expectedSingleSalt := crypto.Keccak256Hash(saltBuf)
	expectedPredictedAddr := crypto.CreateAddress2(factoryAddr, expectedSingleSalt, evmAccountInitCodeHash.Bytes())

	// Verify factory.singleSalt and factory.computeSingleAddress in EVM.
	ssCD, err := factoryABI.Pack("singleSalt", algID, pkHash, userSalt)
	r.NoError(err)
	ssOut, _, err := machine.StaticCall(caller, factoryAddr, ssCD, vm.GasBudget{ExecutionGas: 1_000_000})
	r.NoError(err)
	ssVals, err := factoryABI.Unpack("singleSalt", ssOut)
	r.NoError(err)
	r.Equal(expectedSingleSalt, common.Hash(ssVals[0].([32]byte)))

	compCD, err := factoryABI.Pack("computeSingleAddress", algID, pubKey, userSalt)
	r.NoError(err)
	compOut, _, err := machine.StaticCall(caller, factoryAddr, compCD, vm.GasBudget{ExecutionGas: 1_000_000})
	r.NoError(err)
	compVals, err := factoryABI.Unpack("computeSingleAddress", compOut)
	r.NoError(err)
	predictedAddr := compVals[0].(common.Address)
	r.Equal(expectedPredictedAddr, predictedAddr)

	// Deploy live via factory.deploySingle and confirm deployed address & stored keyHash.
	bHash := pqBundleHash(algID, pubKey, 0, nil)
	initDigest := pqInitDigest(chainID, predictedAddr, bHash, false, 0, deadline)
	popSig, err := pqcrypto.Sign(algID, privKey, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)
	depCD, err := factoryABI.Pack("deploySingle", algID, pubKey, deadline, popSig, userSalt)
	r.NoError(err)
	depOut, _, err := machine.Call(caller, factoryAddr, depCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
	r.NoError(err)
	depVals, err := factoryABI.Unpack("deploySingle", depOut)
	r.NoError(err)
	r.Equal(predictedAddr, depVals[0].(common.Address))

	t.Logf("IIP-64 §10.1 Canonical CREATE2 Parameters & Single-Key Conformance Vector:")
	t.Logf("  eip2470Deployer             = %s", eip2470Proxy.Hex())
	t.Logf("  create2Salt                 = %s", zeroSalt.Hex())
	t.Logf("  PQProofVerifierAdapterAddr  = %s", adapterAddr.Hex())
	t.Logf("  EIP8141FrameOpsAddr         = %s", frameOpsAddr.Hex())
	t.Logf("  IoTeXPQAccountSingletonAddr = %s (runtimeCodeHash = %s)", singletonAddr.Hex(), singletonRuntimeCodeHash.Hex())
	t.Logf("  IoTeXPQAccountFactoryAddr   = %s", factoryAddr.Hex())
	t.Logf("  accountInitCodeHash         = %s", evmAccountInitCodeHash.Hex())
	t.Logf("  vector.algID                = 0x%04x (ML-DSA-65, FIPS 204 seed 0x000102..1f)", algID)
	t.Logf("  vector.keccak256(pubKey)    = %s", pkHash.Hex())
	t.Logf("  vector.keyHash              = %s", keyHash.Hex())
	t.Logf("  vector.userSalt             = %s", userSalt.Hex())
	t.Logf("  vector.singleSalt           = %s", expectedSingleSalt.Hex())
	t.Logf("  vector.predictedAddress     = %s", predictedAddr.Hex())
}
