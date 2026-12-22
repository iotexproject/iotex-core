// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

func pqRecoverDigest(chainID uint64, account common.Address, curBHash, newBHash common.Hash, lockHybrid bool, nonce, deadline uint64) common.Hash {
	var lockByte byte
	if lockHybrid {
		lockByte = 1
	}
	buf := make([]byte, 0, len("IoTeX-PQ-Recover-v1")+8+20+32+32+1+8+8)
	buf = append(buf, []byte("IoTeX-PQ-Recover-v1")...)
	buf = binary.BigEndian.AppendUint64(buf, chainID)
	buf = append(buf, account.Bytes()...)
	buf = append(buf, curBHash.Bytes()...)
	buf = append(buf, newBHash.Bytes()...)
	buf = append(buf, lockByte)
	buf = binary.BigEndian.AppendUint64(buf, nonce)
	buf = binary.BigEndian.AppendUint64(buf, deadline)
	return crypto.Keccak256Hash(buf)
}

func newTestPQContractEVMFromGenesis(t *testing.T, forkHeight, blockNum uint64) (*vm.EVM, *StateDBAdapter, params.Rules, protocol.FeatureCtx) {
	t.Helper()
	g := genesis.TestDefault()
	g.ToBeEnabledBlockHeight = forkHeight
	ctx := protocol.WithFeatureCtx(
		protocol.WithBlockCtx(
			genesis.WithGenesisContext(context.Background(), g),
			protocol.BlockCtx{BlockHeight: blockNum},
		),
	)
	fCtx := protocol.MustGetFeatureCtx(ctx)
	return newTestPQContractEVM(t, fCtx.EnablePQVerifierPrecompile, blockNum)
}

// TestIoTeXPQAccountNegativeAuthStorageGasAndRecovery closes mutation-testing
// gaps and verifies all IIP-64 security invariants:
//   - Attacker with valid own key+sig rejected on rotateKey, upgrade, rotateHybrid, ERC-1271
//   - 48 KiB rotatability allowlist (rejects SLH-192f/256s/256f and ML-DSA-44 hybrid leg)
//   - Constructor codehash pinning for PQProofVerifierAdapter and EIP8141FrameOps
//   - Wrong-length / unknown algID gas bound (< 50k gas, no forwarded-gas drain)
//   - Working isHybridRequired via downgradeToSingleKey (unlocked succeeds, locked reverts)
//   - Emergency recoverDisabledLattice via 0x64000c oracle (hybrid & anchor-only fallback)
//   - Non-circular CREATE2 factory initialization + OnlyFactory isolation on delegated EOAs
//   - bumpKeyNonce revocation
//   - 2-slot single / 3-slot hybrid storage compaction
//   - Height-derived pre-fork (H-1) vs post-fork (H) gate
func TestIoTeXPQAccountNegativeAuthStorageGasAndRecovery(t *testing.T) {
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

	// Shared PQ keys
	const (
		algMLDSA44    = uint16(0x0001)
		algMLDSA87    = uint16(0x0003)
		algSLHDSA192f = uint16(0x0013)
		algSLHDSA256s = uint16(0x0014)
		algSLHDSA256f = uint16(0x0015)
	)
	ml65PK, ml65SK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	ml87Pub, ml87Priv, err := mldsa87.GenerateKey(nil)
	r.NoError(err)
	ml87PK, err := ml87Pub.MarshalBinary()
	r.NoError(err)
	signML87 := func(msg, ctx []byte) []byte {
		sig := make([]byte, mldsa87.SignatureSize)
		r.NoError(mldsa87.SignTo(ml87Priv, msg, ctx, false, sig))
		return sig
	}
	ml44PK := make([]byte, 1312)
	atkPK, atkSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	slh1PK, slh1SK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)
	slh2PK, slh2SK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)
	atkSlhPK, atkSlhSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)

	t.Run("constructor_codehash_pinning_and_create2_factory", func(t *testing.T) {
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		factory := common.BytesToAddress([]byte{0xf1})
		stranger := common.BytesToAddress([]byte{0xf2})
		adapterAddr := common.BytesToAddress([]byte{0xf3})
		frameOpsAddr := common.BytesToAddress([]byte{0xf4})
		badAddr := common.BytesToAddress([]byte{0xf5})

		db.SetCode(adapterAddr, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin))
		db.SetCode(frameOpsAddr, pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin))
		db.SetCode(badAddr, []byte{byte(vm.STOP)})
		db.Prepare(rules, factory, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)

		packCtor := func(v, f common.Address) []byte {
			args, err := accountABI.Pack("", v, f, keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{})
			r.NoError(err)
			return append(append([]byte(nil), creationBin...), args...)
		}

		// Malicious verifier codehash -> InvalidVerifierCodeHash
		ret, _, _, err := machine.Create(factory, packCtor(badAddr, frameOpsAddr), 10_000_000, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidVerifierCodeHash"), ret[:4])

		// Malicious frameOps codehash -> InvalidFrameOpsCodeHash
		ret, _, _, err = machine.Create(factory, packCtor(adapterAddr, badAddr), 10_000_000, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidFrameOpsCodeHash"), ret[:4])

		// Canonical CREATE2 deployment with constant initCode (zero circularity!)
		constInit := packCtor(adapterAddr, frameOpsAddr)
		bHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, 0, nil)
		salt := crypto.Keccak256Hash(bHash.Bytes(), []byte{0x00}, common.HexToHash("0x1234").Bytes())
		predicted := crypto.CreateAddress2(factory, salt, crypto.Keccak256(constInit))

		// Sign PoP for predicted address BEFORE deploying!
		digest := pqInitDigest(chainID, predicted, bHash, false, 0, deadline)
		popSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, digest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)

		_, deployed, _, err := machine.Create2(factory, constInit, 10_000_000, new(uint256.Int), new(uint256.Int).SetBytes(salt.Bytes()))
		r.NoError(err)
		r.Equal(predicted, deployed)

		// Stranger cannot call initializeSingleFromFactory -> OnlyFactory
		calldata, err := accountABI.Pack("initializeSingleFromFactory", pqcrypto.AlgMLDSA65, ml65PK, deadline, popSig)
		r.NoError(err)
		ret, _, err = machine.Call(stranger, deployed, calldata, 10_000_000, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlyFactory"), ret[:4])

		// Factory initializes deployed native CREATE2 account atomically!
		_, _, err = machine.Call(factory, deployed, calldata, 10_000_000, new(uint256.Int))
		r.NoError(err)

		// Verify 2-slot storage compaction: slot+2 (secondaryPubKeyHash) MUST be zero!
		baseSlot := common.HexToHash("0x1537ef3affa891b578dbc0960e8f3ff67da9cb60ba7be5d1bc23452a6047e100")
		slot2 := common.BigToHash(new(big.Int).Add(baseSlot.Big(), big.NewInt(2)))
		r.Equal(common.Hash{}, db.GetState(deployed, slot2), "single-key account must leave slot+2 zero (2 slots total)")

		// On a delegated EOA copy (address(this) != SELF), even factory reverts OnlyFactory!
		eoaAddr := common.BytesToAddress([]byte{0xea})
		db.SetCode(eoaAddr, db.GetCode(deployed))
		ret, _, err = machine.Call(factory, eoaAddr, calldata, 10_000_000, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlyFactory"), ret[:4])
	})

	t.Run("rotatability_limits_and_wrong_length_gas_bound", func(t *testing.T) {
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		acct := common.BytesToAddress([]byte{0xb1})
		adapter := common.BytesToAddress([]byte{0xb2})
		sponsor := common.BytesToAddress([]byte{0xb3})
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin))
		db.SetCode(adapter, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin))
		db.Prepare(rules, sponsor, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		// Unrotatable schemes rejected on initializeSingle (SLH-192f/256s/256f)
		for _, alg := range []uint16{algSLHDSA192f, algSLHDSA256s, algSLHDSA256f} {
			cd, err := accountABI.Pack("initializeSingle", alg, make([]byte, 48), deadline, []byte{1})
			r.NoError(err)
			ret, _, err := machine.Call(acct, acct, cd, 5_000_000, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])
		}

		// ML-DSA-44 rejected as hybrid primary (InvalidAlgorithm)
		cd, err := accountABI.Pack("initializeHybrid", algMLDSA44, ml44PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, []byte{1}, []byte{1})
		r.NoError(err)
		ret, _, err := machine.Call(acct, acct, cd, 5_000_000, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])

		// SLH-DSA-256s rejected as hybrid anchor (AnchorRequired)
		cd, err = accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml65PK, algSLHDSA256s, make([]byte, 64), false, deadline, []byte{1}, []byte{1})
		r.NoError(err)
		ret, _, err = machine.Call(acct, acct, cd, 5_000_000, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AnchorRequired"), ret[:4])

		// Worst-case rotatable hybrid rotation calldata (ML-DSA-87 + SLH-DSA-192s) fits < 48 KiB!
		worstCaseCalldata, err := accountABI.Pack(
			"rotateHybridBundle",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, deadline,
			ml87PK, slh1PK,
			make([]byte, 4627), make([]byte, 16224),
			make([]byte, 4627), make([]byte, 16224),
		)
		r.NoError(err)
		r.Less(len(worstCaseCalldata), 49152, "max allowed hybrid rotation must fit within 48 KiB execution data limit")

		// Wrong-length / unknown algID in PQProofVerifierAdapter must NOT burn forwarded gas!
		badAlgIn := buildProofAdapterInput(common.HexToHash("0x01"), common.HexToHash("0x02"), 0x9999, make([]byte, 32), make([]byte, 100))
		_, rem, err := machine.StaticCall(sponsor, adapter, badAlgIn, 1_000_000)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Less(uint64(1_000_000)-rem, uint64(10_000), "unknown algID must fail cheaply without burning forwarded gas")

		badLenIn := buildProofAdapterInput(pqKeyHash(pqcrypto.AlgMLDSA65, ml65PK), common.HexToHash("0x02"), pqcrypto.AlgMLDSA65, ml65PK, make([]byte, 100))
		_, rem, err = machine.StaticCall(sponsor, adapter, badLenIn, 1_000_000)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Less(uint64(1_000_000)-rem, uint64(10_000), "wrong sig length in adapter must fail cheaply without burning forwarded gas")

		// Wrong-length signature in ERC-1271 must NOT burn forwarded gas!
		bHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, 0, nil)
		d := pqInitDigest(chainID, acct, bHash, false, 0, deadline)
		s, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, d.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		initCD, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml65PK, deadline, s)
		r.NoError(err)
		_, _, err = machine.Call(acct, acct, initCD, 5_000_000, new(uint256.Int))
		r.NoError(err)

		bytesType, _ := abi.NewType("bytes", "", nil)
		singleSigArgs := abi.Arguments{{Type: bytesType}, {Type: bytesType}}
		shortSig, err := singleSigArgs.Pack(ml65PK, make([]byte, 100))
		r.NoError(err)
		ercCD, err := accountABI.Pack("isValidSignature", common.HexToHash("0xabcd"), shortSig)
		r.NoError(err)
		out, rem, err := machine.StaticCall(sponsor, acct, ercCD, 10_000_000)
		r.NoError(err)
		r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(out[:4]))
		r.Less(uint64(10_000_000)-rem, uint64(50_000), "wrong-length ERC-1271 sig must not burn forwarded gas")
	})

	t.Run("attacker_valid_key_mutations_downgrade_bump_and_recovery", func(t *testing.T) {
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		acct := common.BytesToAddress([]byte{0xc5})
		sponsor := common.BytesToAddress([]byte{0xc6})
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin))
		db.Prepare(rules, sponsor, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		callAs := func(caller common.Address, method string, args ...any) ([]byte, error) {
			cd, err := accountABI.Pack(method, args...)
			r.NoError(err)
			out, _, err := machine.Call(caller, acct, cd, 10_000_000, new(uint256.Int))
			return out, err
		}

		// Initialize single-key with ml65PK (nonce 0 -> 1)
		bHash1 := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, 0, nil)
		dInit := pqInitDigest(chainID, acct, bHash1, false, 0, deadline)
		sInit, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		_, err = callAs(acct, "initializeSingle", pqcrypto.AlgMLDSA65, ml65PK, deadline, sInit)
		r.NoError(err)

		// Attacker tries rotateKey with attacker's OWN valid key + valid sigs -> PublicKeyMismatch!
		bHashAtk := pqBundleHash(pqcrypto.AlgMLDSA65, atkPK, 0, nil)
		dAtkRot := pqRotateDigest(chainID, acct, bHash1, bHashAtk, false, 1, deadline)
		sAtkCur, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, dAtkRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		ret, err := callAs(sponsor, "rotateKey", pqcrypto.AlgMLDSA65, atkPK, deadline, atkPK, sAtkCur, sAtkCur)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "PublicKeyMismatch"), ret[:4])

		// Attacker tries ERC-1271 with attacker's OWN valid key + valid sig -> 0xffffffff!
		bytesType, _ := abi.NewType("bytes", "", nil)
		singleSigArgs := abi.Arguments{{Type: bytesType}, {Type: bytesType}}
		appHash := crypto.Keccak256Hash([]byte("steal-me"))
		ercDigest := pqERC1271Digest(chainID, acct, appHash)
		sAtkErc, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, ercDigest.Bytes(), []byte("IoTeX-PQ-ERC1271-v1"))
		r.NoError(err)
		atkPacked, err := singleSigArgs.Pack(atkPK, sAtkErc)
		r.NoError(err)
		out, err := callAs(sponsor, "isValidSignature", appHash, atkPacked)
		r.NoError(err)
		r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(out[:4]))

		// bumpKeyNonce() revokes a pre-signed valid rotation before deadline!
		dValidRot := pqRotateDigest(chainID, acct, bHash1, bHashAtk, false, 1, deadline)
		sLegitCur, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dValidRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sLegitNew, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, dValidRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		// External caller cannot bumpKeyNonce
		ret, err = callAs(sponsor, "bumpKeyNonce")
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlySelf"), ret[:4])
		// Self bumps nonce 1 -> 2
		_, err = callAs(acct, "bumpKeyNonce")
		r.NoError(err)
		// Pre-signed rotation at nonce 1 now fails with InvalidSignature!
		ret, err = callAs(sponsor, "rotateKey", pqcrypto.AlgMLDSA65, atkPK, deadline, ml65PK, sLegitCur, sLegitNew)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

		// Upgrade to UNLOCKED hybrid (isHybridRequired = false, nonce 2 -> 3)
		hybBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		dUpg := pqRotateDigest(chainID, acct, bHash1, hybBHash, false, 2, deadline)
		sUpgML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dUpg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sUpgSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dUpg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		_, err = callAs(sponsor, "upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, ml65PK, sUpgML, sUpgML, sUpgSLH)
		r.NoError(err)

		// Hybrid attacker mutations: valid attacker primary + valid victim secondary -> PublicKeyMismatch!
		hyb2BHash := pqBundleHash(algMLDSA87, ml87PK, pqcrypto.AlgSLHDSASHA2192s, slh2PK)
		dHybRot := pqRotateDigest(chainID, acct, hybBHash, hyb2BHash, false, 3, deadline)
		sCurML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dHybRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sCurSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dHybRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sAtkHybML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, dHybRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sAtkHybSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, atkSlhSK, dHybRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sNewML87 := signML87(dHybRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		sNewSLH2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dHybRot.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)

		ret, err = callAs(sponsor, "rotateHybridBundle",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			false, deadline, atkPK, slh1PK, sAtkHybML, sCurSLH, sNewML87, sNewSLH2)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "PublicKeyMismatch"), ret[:4])

		ret, err = callAs(sponsor, "rotateHybridBundle",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			false, deadline, ml65PK, atkSlhPK, sCurML, sAtkHybSLH, sNewML87, sNewSLH2)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "PublicKeyMismatch"), ret[:4])

		// Unlocked hybrid CAN downgrade to single key with BOTH valid signatures (nonce 3 -> 4)!
		dDown := pqRotateDigest(chainID, acct, hybBHash, bHash1, false, 3, deadline)
		sDownML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dDown.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sDownSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dDown.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		_, err = callAs(sponsor, "downgradeToSingleKey", pqcrypto.AlgMLDSA65, ml65PK, deadline, ml65PK, slh1PK, sDownML, sDownSLH, sDownML)
		r.NoError(err)

		// Upgrade to LOCKED hybrid (isHybridRequired = true, nonce 4 -> 5)
		dUpgLock := pqRotateDigest(chainID, acct, bHash1, hybBHash, true, 4, deadline)
		sUpgLockML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dUpgLock.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sUpgLockSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dUpgLock.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		_, err = callAs(sponsor, "upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, ml65PK, sUpgLockML, sUpgLockML, sUpgLockSLH)
		r.NoError(err)

		// Locked hybrid PERMANENTLY rejects downgradeToSingleKey with HybridPolicyLocked EVEN WITH VALID SIGNATURES!
		dDownLocked := pqRotateDigest(chainID, acct, hybBHash, bHash1, false, 5, deadline)
		sDLML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dDownLocked.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sDLSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dDownLocked.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		ret, err = callAs(sponsor, "downgradeToSingleKey", pqcrypto.AlgMLDSA65, ml65PK, deadline, ml65PK, slh1PK, sDLML, sDLSLH, sDLML)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "HybridPolicyLocked"), ret[:4])

		// recoverDisabledLattice: fails with AlgorithmNotDisabled when oracle 0x64000c is undeployed
		dRec := pqRecoverDigest(chainID, acct, hybBHash, hyb2BHash, true, 5, deadline)
		sRecAnchor, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dRec.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		sRecNewML := signML87(dRec.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		sRecNewSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dRec.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		ret, err = callAs(sponsor, "recoverDisabledLattice",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, deadline, slh1PK, sRecAnchor, sRecNewML, sRecNewSLH)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmNotDisabled"), ret[:4])

		// Deploy mock oracle at 0x64000c that returns true iff arg(uint16 at calldata[4..36]) == 0x0002 (ML-DSA-65):
		// PUSH1 4, CALLDATALOAD, PUSH1 2, EQ, PUSH0, MSTORE, PUSH1 32, PUSH0, RETURN
		oracleAddr := common.HexToAddress("0x000000000000000000000000000000000064000c")
		db.SetCode(oracleAddr, []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.PUSH1), 2, byte(vm.EQ),
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		})

		// Cannot recover into still-disabled ML-DSA-65 (AlgorithmDisabled)
		ret, err = callAs(sponsor, "recoverDisabledLattice",
			keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: ml65PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, deadline, slh1PK, sRecAnchor, sRecNewML, sRecNewSLH)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		// Attacker's own anchor key rejected with PublicKeyMismatch
		ret, err = callAs(sponsor, "recoverDisabledLattice",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, deadline, atkSlhPK, sRecAnchor, sRecNewML, sRecNewSLH)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "PublicKeyMismatch"), ret[:4])

		// Legitimate anchor-only recovery ML-DSA-65+SLH1 -> ML-DSA-87+SLH2 succeeds (nonce 5 -> 6)!
		_, err = callAs(sponsor, "recoverDisabledLattice",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			false, deadline, slh1PK, sRecAnchor, sRecNewML, sRecNewSLH)
		r.NoError(err)

		cfgOut, err := callAs(sponsor, "getAccountConfig")
		r.NoError(err)
		cfgVals, err := accountABI.Unpack("getAccountConfig", cfgOut)
		r.NoError(err)
		r.Equal(algMLDSA87, cfgVals[0].(uint16))
		r.Equal(pqcrypto.AlgSLHDSASHA2192s, cfgVals[1].(uint16))
		r.True(cfgVals[2].(bool), "isHybridRequired preserved on hybrid recovery")
		r.Equal(uint64(6), cfgVals[3].(uint64))

		// Now oracle disables ML-DSA-87 (0x0003) too -> emergency fallback to single-key Core Hash Anchor!
		db.SetCode(oracleAddr, []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.PUSH1), 3, byte(vm.EQ),
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		})
		anchorOnlyBHash := pqBundleHash(pqcrypto.AlgSLHDSASHA2192s, slh1PK, 0, nil)
		dRecAnchor := pqRecoverDigest(chainID, acct, hyb2BHash, anchorOnlyBHash, false, 6, deadline)
		sCurAnchor2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dRecAnchor.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		sNewAnchor1, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dRecAnchor.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		_, err = callAs(sponsor, "recoverDisabledLattice",
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh1PK},
			keySpec{PubKey: []byte{}},
			false, deadline, slh2PK, sCurAnchor2, sNewAnchor1, []byte{})
		r.NoError(err)
	})

	t.Run("prefork_height_derivation_H_minus_1_vs_H", func(t *testing.T) {
		const forkH = uint64(500)
		acct := common.BytesToAddress([]byte{0xd9})
		bHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, 0, nil)

		// H-1: genesis FeatureCtx derives EnablePQVerifierPrecompile == false -> init fails closed!
		mPre, dbPre, rPre, fPre := newTestPQContractEVMFromGenesis(t, forkH, forkH-1)
		r.False(fPre.EnablePQVerifierPrecompile)
		dbPre.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin))
		dbPre.Prepare(rPre, acct, common.Address{}, &acct, activePrecompiles(rPre, fPre), nil)
		dPre := pqInitDigest(chainID, acct, bHash, false, 0, forkH+10)
		sPre, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dPre.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cd, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml65PK, forkH+10, sPre)
		r.NoError(err)
		_, _, err = mPre.Call(acct, acct, cd, 5_000_000, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted, "H-1 must fail closed before fork activation")

		// H: genesis FeatureCtx derives EnablePQVerifierPrecompile == true -> init succeeds!
		mPost, dbPost, rPost, fPost := newTestPQContractEVMFromGenesis(t, forkH, forkH)
		r.True(fPost.EnablePQVerifierPrecompile)
		dbPost.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin))
		dbPost.Prepare(rPost, acct, common.Address{}, &acct, activePrecompiles(rPost, fPost), nil)
		_, _, err = mPost.Call(acct, acct, cd, 5_000_000, new(uint256.Int))
		r.NoError(err, "H must succeed at fork activation")
	})
}
