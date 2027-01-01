// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pq_test

import (
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	ethstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

func TestPQContractsArtifactsAndCanonicalAddresses(t *testing.T) {
	r := require.New(t)

	// Hard-pinned IIP-64 §10.1 constants (Arachnid deterministic deployment proxy, salt = 0).
	r.Equal("0x4e59b44847b379578588920cA78FbF26c0B4956C", pq.CanonicalCreate2Deployer)
	r.Equal("0x0000000000000000000000000000000000000000000000000000000000000000", pq.CanonicalCreate2Salt)
	r.Equal("0xcade8615ff045EB052a6997728B030CeDffD8a16", pq.PQProofVerifierAdapterAddr)
	r.Equal("0xcBBA7F2c3475A6f17A00982f1799E5F727DE4640", pq.EIP8141FrameOpsAddr)
	r.Equal("0x4a2959b92EB2C8e0609c0839E92F655D67Cd08b7", pq.IoTeXPQAccountSingletonAddr)
	r.Equal("0xCddF42A2072FD6aE5d0939C2b2a3710Aaa68DD5E", pq.IoTeXPQAccountFactoryAddr)
	r.Equal("0x6a48873590286887873f97a2fb09cdf1bb7f64135e399b5d49cc654d97c997b2", pq.CanonicalAccountInitCodeHash)

	frameOpsInit := pq.MustDecodeHex(pq.EIP8141FrameOpsBin)
	frameOpsRun := pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin)
	adapterInit := pq.MustDecodeHex(pq.PQProofVerifierAdapterBin)
	adapterRun := pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin)
	accountInit := pq.MustDecodeHex(pq.IoTeXPQAccountBin)
	accountRun := pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin)
	factoryInit := pq.MustDecodeHex(pq.IoTeXPQAccountFactoryBin)
	factoryRun := pq.MustDecodeHex(pq.IoTeXPQAccountFactoryRuntimeBin)

	// Exact creation & runtime byte lengths (IIP-64 §10.1).
	r.Len(frameOpsInit, 127)
	r.Len(frameOpsRun, 118)
	r.Len(adapterInit, 472)
	r.Len(adapterRun, 446)
	r.Len(accountInit, 17728)
	r.Len(accountRun, 14390)
	r.Len(factoryInit, 38914)
	r.Len(factoryRun, 20433)
	r.Less(len(accountRun), 24576, "IoTeXPQAccount runtime must fit EIP-170 MaxCodeSize")
	r.Less(len(factoryRun), 24576, "IoTeXPQAccountFactory runtime must fit EIP-170 MaxCodeSize")
	r.Less(len(factoryInit)+64+32, 49152, "IoTeXPQAccountFactory deployment payload must fit 48 KiB limit")

	// Pinned codehashes enforced in IoTeXPQAccount and IoTeXPQAccountFactory constructors.
	r.Equal(
		common.HexToHash("0x50260acb8a6813e85c714a1890c018190c72a715fd42ea94ee05ca52dc1ddb71"),
		crypto.Keccak256Hash(frameOpsRun),
	)
	r.Equal(
		common.HexToHash("0x51d2221479a0b4326a1653ca5c8956d78481474d45430eeb6a198710392366c1"),
		crypto.Keccak256Hash(adapterRun),
	)

	accountABI := pq.IoTeXPQAccountABI()
	factoryABI := pq.IoTeXPQAccountFactoryABI()

	deployer := common.HexToAddress("0x4e59b44847b379578588920cA78FbF26c0B4956C")
	salt := common.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000000")

	wantAdapterAddr := crypto.CreateAddress2(deployer, salt, crypto.Keccak256(adapterInit))
	wantFrameOpsAddr := crypto.CreateAddress2(deployer, salt, crypto.Keccak256(frameOpsInit))
	r.Equal("0xcade8615ff045EB052a6997728B030CeDffD8a16", wantAdapterAddr.Hex())
	r.Equal("0xcBBA7F2c3475A6f17A00982f1799E5F727DE4640", wantFrameOpsAddr.Hex())

	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	acctCtorArgs, err := accountABI.Pack(
		"",
		wantAdapterAddr,
		wantFrameOpsAddr,
		keySpec{},
		keySpec{},
		false,
		uint64(0),
		[]byte{},
		[]byte{},
	)
	r.NoError(err)
	singletonFullInit := append(append([]byte(nil), accountInit...), acctCtorArgs...)
	wantInitCodeHash := crypto.Keccak256Hash(singletonFullInit)
	r.Equal("0x6a48873590286887873f97a2fb09cdf1bb7f64135e399b5d49cc654d97c997b2", wantInitCodeHash.Hex())

	wantSingletonAddr := crypto.CreateAddress2(deployer, salt, wantInitCodeHash.Bytes())
	r.Equal("0x4a2959b92EB2C8e0609c0839E92F655D67Cd08b7", wantSingletonAddr.Hex())

	factoryCtorArgs, err := factoryABI.Pack("", wantAdapterAddr, wantFrameOpsAddr)
	r.NoError(err)
	factoryFullInit := append(append([]byte(nil), factoryInit...), factoryCtorArgs...)
	wantFactoryAddr := crypto.CreateAddress2(deployer, salt, crypto.Keccak256(factoryFullInit))
	r.Equal("0xCddF42A2072FD6aE5d0939C2b2a3710Aaa68DD5E", wantFactoryAddr.Hex())

	// Deploy all 4 contracts through the Arachnid deterministic deployment proxy
	// in an EVM instance to verify the deployed runtime codehashes (with immutables bound)
	// and the ML-DSA-65 single-key CREATE2 conformance vector.
	sdb, err := ethstate.New(common.Hash{}, ethstate.NewDatabaseForTesting())
	r.NoError(err)
	_ = rawdb.NewMemoryDatabase
	arachnidRuntime := pq.MustDecodeHex(
		"7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe03601600081602082378035828234f58015156039578182fd5b8082525050506014600cf3",
	)
	caller := common.BytesToAddress([]byte{0x01})
	sdb.CreateAccount(deployer)
	sdb.SetCode(deployer, arachnidRuntime, tracing.CodeChangeUnspecified)
	sdb.CreateAccount(caller)

	zeroTime := uint64(0)
	chainCfg := &params.ChainConfig{
		ChainID:             big.NewInt(4689),
		HomesteadBlock:      big.NewInt(0),
		EIP150Block:         big.NewInt(0),
		EIP155Block:         big.NewInt(0),
		EIP158Block:         big.NewInt(0),
		ByzantiumBlock:      big.NewInt(0),
		ConstantinopleBlock: big.NewInt(0),
		PetersburgBlock:     big.NewInt(0),
		IstanbulBlock:       big.NewInt(0),
		BerlinBlock:         big.NewInt(0),
		LondonBlock:         big.NewInt(0),
		ShanghaiTime:        &zeroTime,
		CancunTime:          &zeroTime,
		PragueTime:          &zeroTime,
		BogotaTime:          &zeroTime,
	}
	blkCtx := vm.BlockContext{
		CanTransfer: func(db vm.StateDB, addr common.Address, amount *uint256.Int) bool {
			return db.GetBalance(addr).Cmp(amount) >= 0
		},
		Transfer: func(db vm.StateDB, s, rec common.Address, amount *uint256.Int, _ *params.Rules) {
			db.SubBalance(s, amount, tracing.BalanceChangeTransfer)
			db.AddBalance(rec, amount, tracing.BalanceChangeTransfer)
		},
		GetHash:     func(uint64) common.Hash { return common.Hash{} },
		BlockNumber: big.NewInt(100),
		Time:        1_800_000_000,
		GasLimit:    50_000_000,
		BaseFee:     big.NewInt(1),
		Random:      &common.Hash{},
	}
	rules := chainCfg.Rules(blkCtx.BlockNumber, true, blkCtx.Time)
	sdb.Prepare(rules, caller, common.Address{}, nil, vm.ActivePrecompiles(rules), nil)
	evmInst := vm.NewEVM(blkCtx, sdb, chainCfg, vm.Config{})

	deployViaArachnid := func(initCode []byte) common.Address {
		payload := append(append([]byte(nil), salt.Bytes()...), initCode...)
		out, _, cerr := evmInst.Call(caller, deployer, payload, vm.GasBudget{ExecutionGas: 20_000_000}, new(uint256.Int))
		r.NoError(cerr)
		r.Len(out, 20)
		return common.BytesToAddress(out)
	}

	deployedAdapter := deployViaArachnid(adapterInit)
	deployedFrameOps := deployViaArachnid(frameOpsInit)
	deployedSingleton := deployViaArachnid(singletonFullInit)
	deployedFactory := deployViaArachnid(factoryFullInit)

	r.Equal("0xcade8615ff045EB052a6997728B030CeDffD8a16", deployedAdapter.Hex())
	r.Equal("0xcBBA7F2c3475A6f17A00982f1799E5F727DE4640", deployedFrameOps.Hex())
	r.Equal("0x4a2959b92EB2C8e0609c0839E92F655D67Cd08b7", deployedSingleton.Hex())
	r.Equal("0xCddF42A2072FD6aE5d0939C2b2a3710Aaa68DD5E", deployedFactory.Hex())

	// Pinned deployed runtime lengths & codehashes (IIP-64 §10.1).
	r.Len(sdb.GetCode(deployedSingleton), 14390)
	r.Len(sdb.GetCode(deployedFactory), 20433)
	r.Equal(
		common.HexToHash("0xd650355a3f6ad5be539786ba74068f4354931472e33bc8ec375fc58979d1b56d"),
		sdb.GetCodeHash(deployedSingleton),
	)
	r.Equal(
		common.HexToHash("0xcc5658e00f47b68fc17368ceb1d0697c1cb3803cf337d50e1eb46bcac12156d7"),
		sdb.GetCodeHash(deployedFactory),
	)

	// Pinned NIST FIPS 204 ML-DSA-65 (algID = 0x0002) single-key CREATE2 conformance vector:
	// seed = 0x000102..1f, userSalt = bytes32(1) -> 0xc82D69522293812a238752E44d3cE98eC7017FAa.
	var seed [mldsa65.SeedSize]byte
	for i := range seed {
		seed[i] = byte(i)
	}
	pub, _ := mldsa65.NewKeyFromSeed(&seed)
	pubKey, err := pub.MarshalBinary()
	r.NoError(err)
	r.Len(pubKey, 1952)

	const algMLDSA65 = uint16(0x0002)
	pkHash := crypto.Keccak256Hash(pubKey)
	r.Equal("0x837ee9749c5976bf15efe169c04e7e8933966eac97dfbe95a89c125095cf27c9", pkHash.Hex())

	userSalt := common.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000001")
	saltBuf := make([]byte, 0, len("IoTeX-PQ-Factory-Single-v1")+2+32+32)
	saltBuf = append(saltBuf, []byte("IoTeX-PQ-Factory-Single-v1")...)
	saltBuf = binary.BigEndian.AppendUint16(saltBuf, algMLDSA65)
	saltBuf = append(saltBuf, pkHash.Bytes()...)
	saltBuf = append(saltBuf, userSalt.Bytes()...)
	singleSalt := crypto.Keccak256Hash(saltBuf)
	r.Equal("0x6fa97e43591667ccaf2118820c183b78468cfd09d06f1f53da37dc52bbc2f953", singleSalt.Hex())

	offlinePredicted := crypto.CreateAddress2(deployedFactory, singleSalt, wantInitCodeHash.Bytes())
	r.Equal("0xc82D69522293812a238752E44d3cE98eC7017FAa", offlinePredicted.Hex())

	compCD, err := factoryABI.Pack("computeSingleAddress", algMLDSA65, pubKey, userSalt)
	r.NoError(err)
	compOut, _, err := evmInst.StaticCall(caller, deployedFactory, compCD, vm.GasBudget{ExecutionGas: 1_000_000})
	r.NoError(err)
	compVals, err := factoryABI.Unpack("computeSingleAddress", compOut)
	r.NoError(err)
	r.Equal("0xc82D69522293812a238752E44d3cE98eC7017FAa", compVals[0].(common.Address).Hex())

	// Verify MatchIoTeXPQAccountRuntimeCode against the deployed canonical singleton
	// and a second CREATE2 deployment at a distinct address (distinct SELF immutable).
	pv, fo, ok := pq.MatchIoTeXPQAccountRuntimeCode(sdb.GetCode(deployedSingleton))
	r.True(ok)
	r.Equal(deployedAdapter, pv)
	r.Equal(deployedFrameOps, fo)
	r.Equal(pq.CanonicalIoTeXPQAccountSingletonCodeHash, sdb.GetCodeHash(deployedSingleton))

	altSalt := common.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000002")
	altPayload := append(append([]byte(nil), altSalt.Bytes()...), singletonFullInit...)
	altOut, _, err := evmInst.Call(caller, deployer, altPayload, vm.GasBudget{ExecutionGas: 20_000_000}, new(uint256.Int))
	r.NoError(err)
	r.Len(altOut, 20)
	altAddr := common.BytesToAddress(altOut)
	r.NotEqual(deployedSingleton, altAddr)
	r.NotEqual(pq.CanonicalIoTeXPQAccountSingletonCodeHash, sdb.GetCodeHash(altAddr))
	pv, fo, ok = pq.MatchIoTeXPQAccountRuntimeCode(sdb.GetCode(altAddr))
	r.True(ok)
	r.Equal(deployedAdapter, pv)
	r.Equal(deployedFrameOps, fo)
}

func TestMatchIoTeXPQAccountRuntimeCode(t *testing.T) {
	r := require.New(t)

	self := common.HexToAddress("0x1111111111111111111111111111111111111111")
	deployer := common.HexToAddress("0x2222222222222222222222222222222222222222")
	pvAddr := common.HexToAddress("0x3333333333333333333333333333333333333333")
	foAddr := common.HexToAddress("0x4444444444444444444444444444444444444444")

	valid := pq.IoTeXPQAccountRuntimeCodeWithImmutables(self, deployer, pvAddr, foAddr)
	gotPV, gotFO, ok := pq.MatchIoTeXPQAccountRuntimeCode(valid)
	r.True(ok)
	r.Equal(pvAddr, gotPV)
	r.Equal(foAddr, gotFO)

	// Unpatched template (zero proofVerifier / frameOps) is rejected.
	_, _, ok = pq.MatchIoTeXPQAccountRuntimeCode(pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin))
	r.False(ok)

	// Zero proofVerifier or zero frameOps is rejected.
	_, _, ok = pq.MatchIoTeXPQAccountRuntimeCode(pq.IoTeXPQAccountRuntimeCodeWithImmutables(self, deployer, common.Address{}, foAddr))
	r.False(ok)
	_, _, ok = pq.MatchIoTeXPQAccountRuntimeCode(pq.IoTeXPQAccountRuntimeCodeWithImmutables(self, deployer, pvAddr, common.Address{}))
	r.False(ok)

	// Length mismatch is rejected.
	_, _, ok = pq.MatchIoTeXPQAccountRuntimeCode(valid[:len(valid)-1])
	r.False(ok)
	_, _, ok = pq.MatchIoTeXPQAccountRuntimeCode(append(append([]byte(nil), valid...), 0x00))
	r.False(ok)

	// Modifying any non-immutable byte is rejected.
	mutatedStatic := append([]byte(nil), valid...)
	mutatedStatic[0] ^= 0x01
	_, _, ok = pq.MatchIoTeXPQAccountRuntimeCode(mutatedStatic)
	r.False(ok)

	// Non-zero upper 12 bytes in an immutable word is rejected.
	dirtyUpper := append([]byte(nil), valid...)
	dirtyUpper[0x01bd] = 0x01
	_, _, ok = pq.MatchIoTeXPQAccountRuntimeCode(dirtyUpper)
	r.False(ok)

	// Inconsistent immutable copies across slots are rejected.
	inconsistent := append([]byte(nil), valid...)
	inconsistent[0x02a8+31] ^= 0xff
	_, _, ok = pq.MatchIoTeXPQAccountRuntimeCode(inconsistent)
	r.False(ok)
}
