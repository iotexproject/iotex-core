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
	"github.com/ethereum/go-ethereum/core/tracing"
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
	g.AtlanticBlockHeight = forkHeight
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

		db.SetCode(adapterAddr, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin), tracing.CodeChangeUnspecified)
		db.SetCode(frameOpsAddr, pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin), tracing.CodeChangeUnspecified)
		db.SetCode(badAddr, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
		db.Prepare(rules, factory, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)

		packCtor := func(v, f common.Address) []byte {
			args, err := accountABI.Pack("", v, f, keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{})
			r.NoError(err)
			return append(append([]byte(nil), creationBin...), args...)
		}

		// Malicious verifier codehash -> InvalidVerifierCodeHash
		ret, _, _, err := machine.Create(factory, packCtor(badAddr, frameOpsAddr), vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidVerifierCodeHash"), ret[:4])

		// Malicious frameOps codehash -> InvalidFrameOpsCodeHash
		ret, _, _, err = machine.Create(factory, packCtor(adapterAddr, badAddr), vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidFrameOpsCodeHash"), ret[:4])

		// Standalone native account with keys MUST have non-zero proofVerifier & frameOps -> InvalidConstructorArgs
		zeroDepsWithKeyArgs, err := accountABI.Pack("", common.Address{}, common.Address{},
			keySpec{AlgID: pqcrypto.AlgMLDSA65, PubKey: ml65PK}, keySpec{}, false, deadline, []byte{1}, []byte{})
		r.NoError(err)
		ret, _, _, err = machine.Create(factory, append(append([]byte(nil), creationBin...), zeroDepsWithKeyArgs...), vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidConstructorArgs"), ret[:4])

		// P3: An instance deployed without dependencies MUST NOT be initializable via initialize*FromFactory
		_, zeroDepsInst, _, err := machine.Create(factory, packCtor(common.Address{}, common.Address{}), vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
		cdZeroInitSingle, err := accountABI.Pack("initializeSingleFromFactory", pqcrypto.AlgMLDSA65, ml65PK, deadline, []byte{1})
		r.NoError(err)
		ret, _, err = machine.Call(factory, zeroDepsInst, cdZeroInitSingle, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "FrameValidationNotConfigured"), ret[:4])
		cdZeroInitHyb, err := accountABI.Pack("initializeHybridFromFactory", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, []byte{1}, []byte{1})
		r.NoError(err)
		ret, _, err = machine.Call(factory, zeroDepsInst, cdZeroInitHyb, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "FrameValidationNotConfigured"), ret[:4])

		// Real IoTeXPQAccountFactory: key-bound counterfactual CREATE2 deployment (single + hybrid)
		factoryABI := pq.IoTeXPQAccountFactoryABI()
		factoryArgs, err := factoryABI.Pack("", adapterAddr, frameOpsAddr)
		r.NoError(err)
		factoryInit := append(pq.MustDecodeHex(pq.IoTeXPQAccountFactoryBin), factoryArgs...)
		_, factoryAddr, _, err := machine.Create(factory, factoryInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// Independently compute initCodeHash and exact CREATE2 addresses from the IIP-64 §5.1 formulas
		expectedInitCodeHash := crypto.Keccak256Hash(packCtor(adapterAddr, frameOpsAddr))
		initHashCD, err := factoryABI.Pack("accountInitCodeHash")
		r.NoError(err)
		initHashOut, _, err := machine.StaticCall(stranger, factoryAddr, initHashCD, vm.GasBudget{ExecutionGas: 5_000_000})
		r.NoError(err)
		initHashVals, err := factoryABI.Unpack("accountInitCodeHash", initHashOut)
		r.NoError(err)
		r.Equal(expectedInitCodeHash, common.Hash(initHashVals[0].([32]byte)), "factory accountInitCodeHash must match independently computed initCode hash")

		computeIndependentSingleAddr := func(algID uint16, pk []byte, uSalt common.Hash) (common.Hash, common.Address) {
			buf := make([]byte, 0, len("IoTeX-PQ-Factory-Single-v1")+2+32+32)
			buf = append(buf, []byte("IoTeX-PQ-Factory-Single-v1")...)
			buf = binary.BigEndian.AppendUint16(buf, algID)
			buf = append(buf, crypto.Keccak256(pk)...)
			buf = append(buf, uSalt.Bytes()...)
			s := crypto.Keccak256Hash(buf)
			return s, crypto.CreateAddress2(factoryAddr, s, expectedInitCodeHash.Bytes())
		}
		computeIndependentHybridAddr := func(pAlg uint16, pPk []byte, sAlg uint16, sPk []byte, lock bool, uSalt common.Hash) (common.Hash, common.Address) {
			var lockByte byte
			if lock {
				lockByte = 1
			}
			buf := make([]byte, 0, len("IoTeX-PQ-Factory-Hybrid-v1")+2+32+2+32+1+32)
			buf = append(buf, []byte("IoTeX-PQ-Factory-Hybrid-v1")...)
			buf = binary.BigEndian.AppendUint16(buf, pAlg)
			buf = append(buf, crypto.Keccak256(pPk)...)
			buf = binary.BigEndian.AppendUint16(buf, sAlg)
			buf = append(buf, crypto.Keccak256(sPk)...)
			buf = append(buf, lockByte)
			buf = append(buf, uSalt.Bytes()...)
			s := crypto.Keccak256Hash(buf)
			return s, crypto.CreateAddress2(factoryAddr, s, expectedInitCodeHash.Bytes())
		}

		userSalt := common.HexToHash("0x1234")
		indepSingleSalt, indepSingleAddr := computeIndependentSingleAddr(pqcrypto.AlgMLDSA65, ml65PK, userSalt)
		singleSaltCD, err := factoryABI.Pack("singleSalt", pqcrypto.AlgMLDSA65, crypto.Keccak256Hash(ml65PK), userSalt)
		r.NoError(err)
		singleSaltOut, _, err := machine.StaticCall(stranger, factoryAddr, singleSaltCD, vm.GasBudget{ExecutionGas: 5_000_000})
		r.NoError(err)
		singleSaltVals, err := factoryABI.Unpack("singleSalt", singleSaltOut)
		r.NoError(err)
		r.Equal(indepSingleSalt, common.Hash(singleSaltVals[0].([32]byte)), "factory singleSalt must match IIP-64 formula")

		compCD, err := factoryABI.Pack("computeSingleAddress", pqcrypto.AlgMLDSA65, ml65PK, userSalt)
		r.NoError(err)
		compOut, _, err := machine.StaticCall(stranger, factoryAddr, compCD, vm.GasBudget{ExecutionGas: 5_000_000})
		r.NoError(err)
		compVals, err := factoryABI.Unpack("computeSingleAddress", compOut)
		r.NoError(err)
		predictedSingle := compVals[0].(common.Address)
		r.Equal(indepSingleAddr, predictedSingle, "computeSingleAddress must match independently computed CREATE2 address")

		// Attacker with different key + same userSalt gets a DIFFERENT counterfactual address (no front-run/hijack)
		atkCompCD, err := factoryABI.Pack("computeSingleAddress", pqcrypto.AlgMLDSA65, atkPK, userSalt)
		r.NoError(err)
		atkCompOut, _, err := machine.StaticCall(stranger, factoryAddr, atkCompCD, vm.GasBudget{ExecutionGas: 5_000_000})
		r.NoError(err)
		atkCompVals, err := factoryABI.Unpack("computeSingleAddress", atkCompOut)
		r.NoError(err)
		r.NotEqual(predictedSingle, atkCompVals[0].(common.Address), "different key must yield different CREATE2 address")

		// Victim signs PoP for predictedSingle BEFORE deployment, and any relayer deploys + initializes atomically!
		bHashSingle := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, 0, nil)
		digestSingle := pqInitDigest(chainID, predictedSingle, bHashSingle, false, 0, deadline)
		popSingle, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, digestSingle.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		deploySingleCD, err := factoryABI.Pack("deploySingle", pqcrypto.AlgMLDSA65, ml65PK, deadline, popSingle, userSalt)
		r.NoError(err)
		depOut, _, err := machine.Call(stranger, factoryAddr, deploySingleCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
		depVals, err := factoryABI.Unpack("deploySingle", depOut)
		r.NoError(err)
		r.Equal(predictedSingle, depVals[0].(common.Address))
		r.Equal(indepSingleAddr, depVals[0].(common.Address))

		// P2-5: Duplicate / front-run deploySingle returns existing address cheaply without burning gas on CREATE2 collision!
		dupOut, dupRem, err := machine.Call(stranger, factoryAddr, deploySingleCD, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err, "duplicate deploySingle must return existing address rather than colliding CREATE2")
		dupVals, err := factoryABI.Unpack("deploySingle", dupOut)
		r.NoError(err)
		r.Equal(predictedSingle, dupVals[0].(common.Address))
		r.Less(uint64(10_000_000)-dupRem.ExecutionGas, uint64(50_000), "duplicate deploySingle must exit cheaply (<50k gas)")

		// Verify 2-slot storage compaction on factory-deployed single-key account
		baseSlot := common.HexToHash("0x1537ef3affa891b578dbc0960e8f3ff67da9cb60ba7be5d1bc23452a6047e100")
		slot2 := common.BigToHash(new(big.Int).Add(baseSlot.Big(), big.NewInt(2)))
		r.Equal(common.Hash{}, db.GetState(predictedSingle, slot2), "single-key account must leave slot+2 zero (2 slots total)")

		// Hybrid factory counterfactual deployment + independent CREATE2 address verification
		indepHybSalt, indepHybAddr := computeIndependentHybridAddr(pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, userSalt)
		hybSaltCD, err := factoryABI.Pack("hybridSalt", pqcrypto.AlgMLDSA65, crypto.Keccak256Hash(ml65PK), pqcrypto.AlgSLHDSASHA2192s, crypto.Keccak256Hash(slh1PK), true, userSalt)
		r.NoError(err)
		hybSaltOut, _, err := machine.StaticCall(stranger, factoryAddr, hybSaltCD, vm.GasBudget{ExecutionGas: 5_000_000})
		r.NoError(err)
		hybSaltVals, err := factoryABI.Unpack("hybridSalt", hybSaltOut)
		r.NoError(err)
		r.Equal(indepHybSalt, common.Hash(hybSaltVals[0].([32]byte)), "factory hybridSalt must match IIP-64 formula")

		compHybCD, err := factoryABI.Pack("computeHybridAddress", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, userSalt)
		r.NoError(err)
		compHybOut, _, err := machine.StaticCall(stranger, factoryAddr, compHybCD, vm.GasBudget{ExecutionGas: 5_000_000})
		r.NoError(err)
		compHybVals, err := factoryABI.Unpack("computeHybridAddress", compHybOut)
		r.NoError(err)
		predictedHyb := compHybVals[0].(common.Address)
		r.Equal(indepHybAddr, predictedHyb, "computeHybridAddress must match independently computed CREATE2 address")

		// Item 2: Different primary OR secondary key hashes in factory hybrid salt MUST change precomputed address!
		atkHybPrimCD, err := factoryABI.Pack("computeHybridAddress", pqcrypto.AlgMLDSA65, atkPK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, userSalt)
		r.NoError(err)
		atkHybPrimOut, _, err := machine.StaticCall(stranger, factoryAddr, atkHybPrimCD, vm.GasBudget{ExecutionGas: 5_000_000})
		r.NoError(err)
		atkHybPrimVals, err := factoryABI.Unpack("computeHybridAddress", atkHybPrimOut)
		r.NoError(err)
		r.NotEqual(predictedHyb, atkHybPrimVals[0].(common.Address), "different primary key in hybrid salt must yield different CREATE2 address")

		atkHybSecCD, err := factoryABI.Pack("computeHybridAddress", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, atkSlhPK, true, userSalt)
		r.NoError(err)
		atkHybSecOut, _, err := machine.StaticCall(stranger, factoryAddr, atkHybSecCD, vm.GasBudget{ExecutionGas: 5_000_000})
		r.NoError(err)
		atkHybSecVals, err := factoryABI.Unpack("computeHybridAddress", atkHybSecOut)
		r.NoError(err)
		r.NotEqual(predictedHyb, atkHybSecVals[0].(common.Address), "different secondary key in hybrid salt must yield different CREATE2 address")

		bHashHyb := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		digestHyb := pqInitDigest(chainID, predictedHyb, bHashHyb, true, 0, deadline)
		popHybML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, digestHyb.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		popHybSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, digestHyb.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		deployHybCD, err := factoryABI.Pack("deployHybrid", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, popHybML, popHybSLH, userSalt)
		r.NoError(err)
		depHybOut, _, err := machine.Call(stranger, factoryAddr, deployHybCD, vm.GasBudget{ExecutionGas: 15_000_000}, new(uint256.Int))
		r.NoError(err)
		depHybVals, err := factoryABI.Unpack("deployHybrid", depHybOut)
		r.NoError(err)
		r.Equal(predictedHyb, depHybVals[0].(common.Address))
		r.Equal(indepHybAddr, depHybVals[0].(common.Address))

		// P2-5: Duplicate / front-run deployHybrid returns existing address cheaply without burning gas!
		dupHybOut, dupHybRem, err := machine.Call(stranger, factoryAddr, deployHybCD, vm.GasBudget{ExecutionGas: 15_000_000}, new(uint256.Int))
		r.NoError(err, "duplicate deployHybrid must return existing address rather than colliding CREATE2")
		dupHybVals, err := factoryABI.Unpack("deployHybrid", dupHybOut)
		r.NoError(err)
		r.Equal(predictedHyb, dupHybVals[0].(common.Address))
		r.Less(uint64(15_000_000)-dupHybRem.ExecutionGas, uint64(50_000), "duplicate deployHybrid must exit cheaply (<50k gas)")

		// Direct CREATE2 check for OnlyFactory isolation on delegated EOAs
		constInit := packCtor(adapterAddr, frameOpsAddr)
		salt := crypto.Keccak256Hash(bHashSingle.Bytes(), []byte{0x00}, common.HexToHash("0x5678").Bytes())
		predicted := crypto.CreateAddress2(factory, salt, crypto.Keccak256(constInit))
		digest := pqInitDigest(chainID, predicted, bHashSingle, false, 0, deadline)
		popSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, digest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)

		_, deployed, _, err := machine.Create2(factory, constInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int), new(uint256.Int).SetBytes(salt.Bytes()))
		r.NoError(err)
		r.Equal(predicted, deployed)

		// Stranger cannot call initializeSingleFromFactory -> OnlyFactory
		calldata, err := accountABI.Pack("initializeSingleFromFactory", pqcrypto.AlgMLDSA65, ml65PK, deadline, popSig)
		r.NoError(err)
		ret, _, err = machine.Call(stranger, deployed, calldata, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlyFactory"), ret[:4])

		// Factory initializes deployed native CREATE2 account atomically!
		_, _, err = machine.Call(factory, deployed, calldata, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// On a delegated EOA copy (address(this) != SELF), even factory reverts OnlyFactory!
		eoaAddr := common.BytesToAddress([]byte{0xea})
		db.SetCode(eoaAddr, db.GetCode(deployed), tracing.CodeChangeUnspecified)
		ret, _, err = machine.Call(factory, eoaAddr, calldata, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlyFactory"), ret[:4])
	})

	t.Run("initializeAndLock_and_lock_always_target_SELF", func(t *testing.T) {
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		deployer := common.BytesToAddress([]byte{0xd1})
		adapterAddr := common.BytesToAddress([]byte{0xd2})
		frameOpsAddr := common.BytesToAddress([]byte{0xd3})
		stranger := common.BytesToAddress([]byte{0xd4})

		db.SetCode(adapterAddr, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin), tracing.CodeChangeUnspecified)
		db.SetCode(frameOpsAddr, pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, deployer, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)

		// Deploy canonical singleton via constructor so immutables SELF and frameOps are bound.
		ctorArgs, err := accountABI.Pack("", adapterAddr, frameOpsAddr, keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{})
		r.NoError(err)
		_, singletonAddr, _, err := machine.Create(deployer, append(append([]byte(nil), creationBin...), ctorArgs...), vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
		singletonRuntime := db.GetCode(singletonAddr)

		// Replace frameOps with a spy contract that requires calldata == 0x04 || 20-byte addr,
		// stores the 21-byte word in slot 0xbeef of address(this) via DELEGATECALL, and returns.
		// Bytecode:
		//   CALLDATASIZE PUSH1 0x15 EQ PUSH1 0x0a JUMPI PUSH0 PUSH0 REVERT
		//   JUMPDEST PUSH0 CALLDATALOAD PUSH2 0xbeef SSTORE STOP
		spySlot := common.BigToHash(big.NewInt(0xbeef))
		spyCode := []byte{
			byte(vm.CALLDATASIZE), byte(vm.PUSH1), 0x15, byte(vm.EQ), byte(vm.PUSH1), 0x0a, byte(vm.JUMPI),
			byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT),
			byte(vm.JUMPDEST), byte(vm.PUSH0), byte(vm.CALLDATALOAD), byte(vm.PUSH2), 0xbe, 0xef, byte(vm.SSTORE), byte(vm.STOP),
		}
		db.SetCode(frameOpsAddr, spyCode, tracing.CodeChangeUnspecified)

		expectedSpyWord := make([]byte, 32)
		expectedSpyWord[0] = 0x04
		copy(expectedSpyWord[1:21], singletonAddr.Bytes())

		// 1. initializeSingleAndLock: non-self rejected, self initializes AND locks strictly to SELF!
		eoa1 := common.BytesToAddress([]byte{0xe1})
		db.SetCode(eoa1, singletonRuntime, tracing.CodeChangeUnspecified)
		bHash1 := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, 0, nil)
		d1 := pqInitDigest(chainID, eoa1, bHash1, false, 0, deadline)
		s1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, d1.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdSingleLock, err := accountABI.Pack("initializeSingleAndLock", pqcrypto.AlgMLDSA65, ml65PK, deadline, s1)
		r.NoError(err)
		ret, _, err := machine.Call(stranger, eoa1, cdSingleLock, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlySelf"), ret[:4])

		_, _, err = machine.Call(eoa1, eoa1, cdSingleLock, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
		r.Equal(common.BytesToHash(expectedSpyWord), db.GetState(eoa1, spySlot), "initializeSingleAndLock must lock strictly to SELF")

		// 2. initializeHybridAndLock: non-self rejected, self initializes hybrid AND locks strictly to SELF!
		eoa2 := common.BytesToAddress([]byte{0xe2})
		db.SetCode(eoa2, singletonRuntime, tracing.CodeChangeUnspecified)
		bHash2 := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		d2 := pqInitDigest(chainID, eoa2, bHash2, true, 0, deadline)
		s2ML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, d2.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		s2SLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, d2.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdHybLock, err := accountABI.Pack("initializeHybridAndLock", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, s2ML, s2SLH)
		r.NoError(err)
		ret, _, err = machine.Call(stranger, eoa2, cdHybLock, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlySelf"), ret[:4])

		_, _, err = machine.Call(eoa2, eoa2, cdHybLock, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
		r.Equal(common.BytesToHash(expectedSpyWord), db.GetState(eoa2, spySlot), "initializeHybridAndLock must lock strictly to SELF")

		// 3. lock(): uninitialized reverts NotInitialized, non-self reverts OnlySelf, initialized self locks to SELF!
		eoa3 := common.BytesToAddress([]byte{0xe3})
		db.SetCode(eoa3, singletonRuntime, tracing.CodeChangeUnspecified)
		cdLock, err := accountABI.Pack("lock")
		r.NoError(err)
		ret, _, err = machine.Call(stranger, eoa3, cdLock, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "OnlySelf"), ret[:4])

		ret, _, err = machine.Call(eoa3, eoa3, cdLock, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "NotInitialized"), ret[:4])

		// Initialize eoa3 without locking first, then call lock()
		d3 := pqInitDigest(chainID, eoa3, bHash1, false, 0, deadline)
		s3, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, d3.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdInit3, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml65PK, deadline, s3)
		r.NoError(err)
		_, _, err = machine.Call(eoa3, eoa3, cdInit3, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
		r.Equal(common.Hash{}, db.GetState(eoa3, spySlot))

		_, _, err = machine.Call(eoa3, eoa3, cdLock, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.NoError(err)
		r.Equal(common.BytesToHash(expectedSpyWord), db.GetState(eoa3, spySlot), "lock() must lock initialized EOA to SELF")
	})

	t.Run("rotatability_limits_and_wrong_length_gas_bound", func(t *testing.T) {
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		acct := common.BytesToAddress([]byte{0xb1})
		adapter := common.BytesToAddress([]byte{0xb2})
		sponsor := common.BytesToAddress([]byte{0xb3})
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		db.SetCode(adapter, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, sponsor, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		// Unrotatable schemes rejected on initializeSingle (SLH-192f/256s/256f)
		for _, alg := range []uint16{algSLHDSA192f, algSLHDSA256s, algSLHDSA256f} {
			cd, err := accountABI.Pack("initializeSingle", alg, make([]byte, 48), deadline, []byte{1})
			r.NoError(err)
			ret, _, err := machine.Call(acct, acct, cd, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])
		}

		// ML-DSA-44 rejected as hybrid primary (InvalidAlgorithm)
		cd, err := accountABI.Pack("initializeHybrid", algMLDSA44, ml44PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, []byte{1}, []byte{1})
		r.NoError(err)
		ret, _, err := machine.Call(acct, acct, cd, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])

		// SLH-DSA-256s rejected as hybrid anchor (AnchorRequired)
		cd, err = accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml65PK, algSLHDSA256s, make([]byte, 64), false, deadline, []byte{1}, []byte{1})
		r.NoError(err)
		ret, _, err = machine.Call(acct, acct, cd, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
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
		_, rem, err := machine.StaticCall(sponsor, adapter, badAlgIn, vm.GasBudget{ExecutionGas: 1_000_000})
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Less(uint64(1_000_000)-rem.ExecutionGas, uint64(10_000), "unknown algID must fail cheaply without burning forwarded gas")

		badLenIn := buildProofAdapterInput(pqKeyHash(pqcrypto.AlgMLDSA65, ml65PK), common.HexToHash("0x02"), pqcrypto.AlgMLDSA65, ml65PK, make([]byte, 100))
		_, rem, err = machine.StaticCall(sponsor, adapter, badLenIn, vm.GasBudget{ExecutionGas: 1_000_000})
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Less(uint64(1_000_000)-rem.ExecutionGas, uint64(10_000), "wrong sig length in adapter must fail cheaply without burning forwarded gas")

		// Wrong-length signature in ERC-1271 must NOT burn forwarded gas!
		bHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, 0, nil)
		d := pqInitDigest(chainID, acct, bHash, false, 0, deadline)
		s, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, d.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		initCD, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml65PK, deadline, s)
		r.NoError(err)
		_, _, err = machine.Call(acct, acct, initCD, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.NoError(err)

		bytesType, _ := abi.NewType("bytes", "", nil)
		singleSigArgs := abi.Arguments{{Type: bytesType}, {Type: bytesType}}
		shortSig, err := singleSigArgs.Pack(ml65PK, make([]byte, 100))
		r.NoError(err)
		ercCD, err := accountABI.Pack("isValidSignature", common.HexToHash("0xabcd"), shortSig)
		r.NoError(err)
		out, rem, err := machine.StaticCall(sponsor, acct, ercCD, vm.GasBudget{ExecutionGas: 10_000_000})
		r.NoError(err)
		r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(out[:4]))
		r.Less(uint64(10_000_000)-rem.ExecutionGas, uint64(50_000), "wrong-length ERC-1271 sig must not burn forwarded gas")
	})

	t.Run("attacker_valid_key_mutations_downgrade_bump_and_recovery", func(t *testing.T) {
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		acct := common.BytesToAddress([]byte{0xc5})
		sponsor := common.BytesToAddress([]byte{0xc6})
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, sponsor, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		callAs := func(caller common.Address, method string, args ...any) ([]byte, error) {
			cd, err := accountABI.Pack(method, args...)
			r.NoError(err)
			out, _, err := machine.Call(caller, acct, cd, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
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

		// Attacker tries upgradeToHybridBundle with attacker's OWN valid key + valid sigs -> PublicKeyMismatch!
		hybBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		dUpg := pqRotateDigest(chainID, acct, bHash1, hybBHash, false, 2, deadline)
		sUpgML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dUpg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sUpgSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dUpg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sUpgAtkML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, dUpg.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		ret, err = callAs(sponsor, "upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, atkPK, sUpgAtkML, sUpgML, sUpgSLH)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "PublicKeyMismatch"), ret[:4])

		// Item 2: Corrupted current key signature in upgradeToHybridBundle (everything else valid) -> InvalidSignature!
		badUpgCurSig := append([]byte(nil), sUpgML...)
		badUpgCurSig[0] ^= 0xff
		ret, err = callAs(sponsor, "upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, ml65PK, badUpgCurSig, sUpgML, sUpgSLH)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

		// Upgrade to UNLOCKED hybrid (isHybridRequired = false, nonce 2 -> 3)
		_, err = callAs(sponsor, "upgradeToHybridBundle", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, false, deadline, ml65PK, sUpgML, sUpgML, sUpgSLH)
		r.NoError(err)

		// Hybrid ERC-1271 negative checks: BOTH key hashes & BOTH signatures MUST be enforced!
		hybridSigArgs := abi.Arguments{{Type: bytesType}, {Type: bytesType}, {Type: bytesType}, {Type: bytesType}}
		sErcML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, ercDigest.Bytes(), []byte("IoTeX-PQ-ERC1271-v1"))
		r.NoError(err)
		sErcSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, ercDigest.Bytes(), []byte("IoTeX-PQ-ERC1271-v1"))
		r.NoError(err)
		sErcAtkSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, atkSlhSK, ercDigest.Bytes(), []byte("IoTeX-PQ-ERC1271-v1"))
		r.NoError(err)
		// Valid 2-of-2 ERC-1271 returns ERC1271_MAGICVALUE (0x1626ba7e)
		validHybErc, err := hybridSigArgs.Pack(ml65PK, sErcML, slh1PK, sErcSLH)
		r.NoError(err)
		out, err = callAs(sponsor, "isValidSignature", appHash, validHybErc)
		r.NoError(err)
		r.Equal([4]byte{0x16, 0x26, 0xba, 0x7e}, [4]byte(out[:4]))
		// Item 2: Attacker's OWN valid primary key & sig + valid secondary -> 0xffffffff (primary key hash check)
		badKey1Erc, err := hybridSigArgs.Pack(atkPK, sAtkErc, slh1PK, sErcSLH)
		r.NoError(err)
		out, err = callAs(sponsor, "isValidSignature", appHash, badKey1Erc)
		r.NoError(err)
		r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(out[:4]))
		// Valid primary + attacker's OWN valid secondary key & sig -> 0xffffffff (second key hash check)
		badKey2Erc, err := hybridSigArgs.Pack(ml65PK, sErcML, atkSlhPK, sErcAtkSLH)
		r.NoError(err)
		out, err = callAs(sponsor, "isValidSignature", appHash, badKey2Erc)
		r.NoError(err)
		r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(out[:4]))
		// Valid primary + real secondary key + corrupted secondary sig -> 0xffffffff (second sig check)
		corruptSLH := append([]byte(nil), sErcSLH...)
		corruptSLH[0] ^= 0xff
		badSig2Erc, err := hybridSigArgs.Pack(ml65PK, sErcML, slh1PK, corruptSLH)
		r.NoError(err)
		out, err = callAs(sponsor, "isValidSignature", appHash, badSig2Erc)
		r.NoError(err)
		r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(out[:4]))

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

		// Unlocked hybrid downgrade negative checks (Item 2):
		dDown := pqRotateDigest(chainID, acct, hybBHash, bHash1, false, 3, deadline)
		sDownML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dDown.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sDownSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dDown.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sAtkDownML, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, atkSK, dDown.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sAtkDownSLH, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, atkSlhSK, dDown.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		// (a) Wrong primary key hash (attacker's own valid primary key+sig, valid victim anchor) -> PublicKeyMismatch!
		ret, err = callAs(sponsor, "downgradeToSingleKey", pqcrypto.AlgMLDSA65, ml65PK, deadline, atkPK, slh1PK, sAtkDownML, sDownSLH, sDownML)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "PublicKeyMismatch"), ret[:4])
		// (b) Corrupted primary signature (real primary key, valid victim anchor, valid PoP) -> InvalidSignature!
		badDownML := append([]byte(nil), sDownML...)
		badDownML[0] ^= 0xff
		ret, err = callAs(sponsor, "downgradeToSingleKey", pqcrypto.AlgMLDSA65, ml65PK, deadline, ml65PK, slh1PK, badDownML, sDownSLH, sDownML)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])
		// (c) Wrong anchor key hash (valid victim primary, attacker's own valid anchor key+sig) -> PublicKeyMismatch!
		ret, err = callAs(sponsor, "downgradeToSingleKey", pqcrypto.AlgMLDSA65, ml65PK, deadline, ml65PK, atkSlhPK, sDownML, sAtkDownSLH, sDownML)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "PublicKeyMismatch"), ret[:4])
		// (d) Corrupted anchor signature (valid victim primary, real anchor key, valid PoP) -> InvalidSignature!
		badDownSLH := append([]byte(nil), sDownSLH...)
		badDownSLH[0] ^= 0xff
		ret, err = callAs(sponsor, "downgradeToSingleKey", pqcrypto.AlgMLDSA65, ml65PK, deadline, ml65PK, slh1PK, sDownML, badDownSLH, sDownML)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

		// Unlocked hybrid CAN downgrade to single key with BOTH valid signatures (nonce 3 -> 4)!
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
		}, tracing.CodeChangeUnspecified)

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

		// Corrupted anchor signature with everything else valid -> InvalidSignature!
		badRecAnchor := append([]byte(nil), sRecAnchor...)
		badRecAnchor[0] ^= 0xff
		ret, err = callAs(sponsor, "recoverDisabledLattice",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			false, deadline, slh1PK, badRecAnchor, sRecNewML, sRecNewSLH)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])

		// Item 2: Single-key anchor fallback MUST fail when ONLY ML-DSA-65 is disabled (ML-DSA-87 still enabled)!
		anchorOnlyFrom65BHash := pqBundleHash(pqcrypto.AlgSLHDSASHA2192s, slh2PK, 0, nil)
		dRecAnchorFrom65 := pqRecoverDigest(chainID, acct, hybBHash, anchorOnlyFrom65BHash, false, 5, deadline)
		sRecAnchorOnlyCur, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dRecAnchorFrom65.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		sRecAnchorOnlyNew, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dRecAnchorFrom65.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		ret, err = callAs(sponsor, "recoverDisabledLattice",
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			keySpec{PubKey: []byte{}},
			false, deadline, slh1PK, sRecAnchorOnlyCur, sRecAnchorOnlyNew, []byte{})
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmNotDisabled"), ret[:4])

		// P3: Surviving anchor itself disabled in oracle (both ML-DSA-65=0x02 and SLH-DSA-192s=0x12 disabled) -> AlgorithmDisabled!
		db.SetCode(oracleAddr, []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.DUP1), byte(vm.PUSH1), 2, byte(vm.EQ),
			byte(vm.SWAP1), byte(vm.PUSH1), 0x12, byte(vm.EQ),
			byte(vm.OR),
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		}, tracing.CodeChangeUnspecified)
		ret, err = callAs(sponsor, "recoverDisabledLattice",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			false, deadline, slh1PK, sRecAnchor, sRecNewML, sRecNewSLH)
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmDisabled"), ret[:4])

		// Hardened oracle decode: oracle returning non-0/1 uint256 word (2) for ML-DSA-65 must NOT revert!
		db.SetCode(oracleAddr, []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.PUSH1), 2, byte(vm.EQ),
			byte(vm.PUSH1), 2, byte(vm.MUL), // returns 2 for ML-DSA-65, 0 otherwise
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		}, tracing.CodeChangeUnspecified)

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

		// Single-key anchor fallback MUST fail when ONLY ML-DSA-87 is disabled (ML-DSA-65 still active)!
		db.SetCode(oracleAddr, []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.PUSH1), 3, byte(vm.EQ),
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		}, tracing.CodeChangeUnspecified)
		anchorOnlyBHash := pqBundleHash(pqcrypto.AlgSLHDSASHA2192s, slh1PK, 0, nil)
		dRecAnchor := pqRecoverDigest(chainID, acct, hyb2BHash, anchorOnlyBHash, false, 6, deadline)
		sCurAnchor2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dRecAnchor.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		sNewAnchor1, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dRecAnchor.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		ret, err = callAs(sponsor, "recoverDisabledLattice",
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh1PK},
			keySpec{PubKey: []byte{}},
			false, deadline, slh2PK, sCurAnchor2, sNewAnchor1, []byte{})
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AlgorithmNotDisabled"), ret[:4])

		// Now oracle disables BOTH ML-DSA-65 (2) AND ML-DSA-87 (3) -> single-key Core Hash Anchor fallback succeeds!
		// Bytecode: arg := CALLDATALOAD(4); res := (arg == 2) | (arg == 3); MSTORE(0, res); RETURN(0, 32)
		db.SetCode(oracleAddr, []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.DUP1), byte(vm.PUSH1), 2, byte(vm.EQ),
			byte(vm.SWAP1), byte(vm.PUSH1), 3, byte(vm.EQ),
			byte(vm.OR),
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		}, tracing.CodeChangeUnspecified)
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
		dbPre.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		dbPre.Prepare(rPre, acct, common.Address{}, &acct, activePrecompiles(rPre, fPre), nil)
		dPre := pqInitDigest(chainID, acct, bHash, false, 0, forkH+10)
		sPre, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dPre.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cd, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml65PK, forkH+10, sPre)
		r.NoError(err)
		_, _, err = mPre.Call(acct, acct, cd, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted, "H-1 must fail closed before fork activation")

		// H: genesis FeatureCtx derives EnablePQVerifierPrecompile == true -> init succeeds!
		mPost, dbPost, rPost, fPost := newTestPQContractEVMFromGenesis(t, forkH, forkH)
		r.True(fPost.EnablePQVerifierPrecompile)
		dbPost.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		dbPost.Prepare(rPost, acct, common.Address{}, &acct, activePrecompiles(rPost, fPost), nil)
		_, _, err = mPost.Call(acct, acct, cd, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.NoError(err, "H must succeed at fork activation")
	})
}
