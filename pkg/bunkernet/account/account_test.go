// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package account

import (
	"bytes"
	"crypto/sha256"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

type gethStateBackend struct {
	db      vm.StateDB
	chainID uint64
	height  uint64
}

func (b *gethStateBackend) GetState(a common.Address, k common.Hash) common.Hash {
	return b.db.GetState(a, k)
}
func (b *gethStateBackend) SetState(a common.Address, k, v common.Hash) {
	b.db.SetState(a, k, v)
}
func (b *gethStateBackend) GetBalance(a common.Address) *big.Int {
	return b.db.GetBalance(a).ToBig()
}
func (b *gethStateBackend) Transfer(from, to common.Address, amount *big.Int) error {
	u, overflow := uint256.FromBig(amount)
	if overflow {
		return bunkernet.ErrOverflow
	}
	if b.db.GetBalance(from).Cmp(u) < 0 {
		return bunkernet.ErrInvalidInput
	}
	b.db.SubBalance(from, u, tracing.BalanceChangeUnspecified)
	b.db.AddBalance(to, u, tracing.BalanceChangeUnspecified)
	return nil
}
func (b *gethStateBackend) AddLog(addr common.Address, topics []common.Hash, data []byte) {
	b.db.AddLog(&types.Log{Address: addr, Topics: topics, Data: data, BlockNumber: b.height})
}
func (b *gethStateBackend) BlockNumber() uint64          { return b.height }
func (b *gethStateBackend) BlockHash(uint64) common.Hash { return common.Hash{} }
func (b *gethStateBackend) ChainID() uint64              { return b.chainID }
func (b *gethStateBackend) FinalizedHeight() uint64      { return b.height }
func (b *gethStateBackend) ActiveDelegateSnapshot() (uint64, [32]byte, [24]bunkernet.DelegateKeyInfo, bool) {
	return 0, [32]byte{}, [24]bunkernet.DelegateKeyInfo{}, false
}

func TestABCFixtureParityAndBuild(t *testing.T) {
	pkgBin, err := os.ReadFile(filepath.Join("testdata", "abc.bin"))
	require.NoError(t, err)
	sdkDir := filepath.Join("..", "..", "..", "sdk", "bunkernet-supplier-template")
	sdkBin, err := os.ReadFile(filepath.Join(sdkDir, "testdata", "abc.bin"))
	require.NoError(t, err)

	pkgSum := sha256.Sum256(pkgBin)
	sdkSum := sha256.Sum256(sdkBin)
	require.Equal(t, sdkSum, pkgSum, "pkg/bunkernet/account/testdata/abc.bin must match sdk/bunkernet-supplier-template/testdata/abc.bin")
	require.NoError(t, rv64im.ValidateCode(pkgBin))

	if tc, pinned, ok := selectRV64IMToolchain(); ok {
		cmd := exec.Command("./build.sh")
		cmd.Dir = sdkDir
		if tc != "" {
			cmd.Env = append(os.Environ(), "RUSTUP_TOOLCHAIN="+tc)
		}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "build.sh failed: %s", string(out))
		builtBin, err := os.ReadFile(filepath.Join(sdkDir, "build", "abc.bin"))
		require.NoError(t, err)
		require.NoError(t, rv64im.ValidateCode(builtBin))
		if pinned {
			require.Equal(t, sdkSum, sha256.Sum256(builtBin), "rebuilt build/abc.bin must match checked-in testdata/abc.bin")
		}
		pkgBin = builtBin
	}

	secret := []byte("abc-wots-test-secret-01")
	pk := ABCPublicKey(secret)
	require.Len(t, pk, ABCPubKeySize)
	digest := sha256.Sum256([]byte("abc-wots-test-message"))
	sig := ABCSign(secret, digest)
	require.Len(t, sig, ABCSigSize)
	require.True(t, ABCVerifyLocal(pk, digest, sig))

	frame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, digest[:], sig)
	require.NoError(t, err)
	res := rv64im.Execute(pkgBin, frame, rv64im.MaxVerifyGasMainnet)
	require.True(t, res.Success, "trap: %v", res.Trap)
	require.True(t, res.Valid)
	require.Less(t, res.GasUsed, uint64(rv64im.MaxVerifyGasMainnet))
	t.Logf("WOTS-w16 abc.bin verify gas: %d (steps=%d, code=%d bytes)", res.GasUsed, res.Steps, len(pkgBin))

	// Worst-case all-zero digest (maximum 990 WOTS chain steps) must also fit well within MaxVerifyGasMainnet.
	zeroDigest := [32]byte{}
	zeroSig := ABCSign(secret, zeroDigest)
	zeroFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, zeroDigest[:], zeroSig)
	require.NoError(t, err)
	zeroRes := rv64im.Execute(pkgBin, zeroFrame, rv64im.MaxVerifyGasMainnet)
	require.True(t, zeroRes.Success && zeroRes.Valid, "trap: %v", zeroRes.Trap)
	require.Less(t, zeroRes.GasUsed, uint64(rv64im.MaxVerifyGasMainnet))
	t.Logf("WOTS-w16 abc.bin worst-case verify gas: %d (steps=%d)", zeroRes.GasUsed, zeroRes.Steps)

	// Naive forgery attempts without the secret seed must fail.
	forgedZero := make([]byte, ABCSigSize)
	badFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, digest[:], forgedZero)
	require.NoError(t, err)
	badRes := rv64im.Execute(pkgBin, badFrame, rv64im.MaxVerifyGasMainnet)
	require.True(t, badRes.Success)
	require.False(t, badRes.Valid)

	// Old toy-ABC style forgery (r || tag) must fail length/verification.
	forgedToy := make([]byte, 64)
	toyFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, digest[:], forgedToy)
	require.NoError(t, err)
	toyRes := rv64im.Execute(pkgBin, toyFrame, rv64im.MaxVerifyGasMainnet)
	require.True(t, toyRes.Success)
	require.False(t, toyRes.Valid)

	// Verify the checked-in README sample test vector against abc.bin.
	sampleSigRaw, err := os.ReadFile(filepath.Join(sdkDir, "testdata", "abc.sig.hex"))
	require.NoError(t, err)
	sampleSig := common.FromHex(strings.TrimSpace(string(sampleSigRaw)))
	require.Len(t, sampleSig, ABCSigSize)
	samplePK := common.FromHex("0x81e4d0ef4ff23d2c4449e02feeeb4670aa4e58478b6c00112dadf3343d29edd1")
	sampleDig := common.HexToHash("0x9a0ab1d6b9c121804409a011120cc40693e4bdb271da5b14818f2e0164353cb2")
	sampleFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, samplePK, sampleDig[:], sampleSig)
	require.NoError(t, err)
	sampleRes := rv64im.Execute(pkgBin, sampleFrame, rv64im.MaxVerifyGasMainnet)
	require.True(t, sampleRes.Success && sampleRes.Valid, "README sample vector failed: trap=%v", sampleRes.Trap)

	// 1-bit flip in signature must fail.
	flipped := bytes.Clone(sig)
	flipped[0] ^= 1
	flipFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, digest[:], flipped)
	require.NoError(t, err)
	flipRes := rv64im.Execute(pkgBin, flipFrame, rv64im.MaxVerifyGasMainnet)
	require.True(t, flipRes.Success)
	require.False(t, flipRes.Valid)
}

const pinnedABCNightlyToolchain = "nightly-2026-03-18"

func selectRV64IMToolchain() (toolchain string, pinned bool, ok bool) {
	for _, bin := range []string{"cargo", "rustup", "rustc"} {
		if _, err := exec.LookPath(bin); err != nil {
			return "", false, false
		}
	}
	if listOut, err := exec.Command("rustup", "toolchain", "list").Output(); err == nil &&
		strings.Contains(string(listOut), pinnedABCNightlyToolchain) &&
		rv64imToolchainReady(pinnedABCNightlyToolchain) {
		return pinnedABCNightlyToolchain, true, true
	}
	if rv64imToolchainReady("") {
		verOut, _ := exec.Command("rustc", "--version").Output()
		isPinnedVer := strings.Contains(string(verOut), "1.96.0-nightly (91021ccc7")
		return "", isPinnedVer, true
	}
	return "", false, false
}

func rv64imToolchainReady(tc string) bool {
	withTC := func(name string, args ...string) *exec.Cmd {
		cmd := exec.Command(name, args...)
		if tc != "" {
			cmd.Env = append(os.Environ(), "RUSTUP_TOOLCHAIN="+tc)
		}
		return cmd
	}
	verOut, err := withTC("rustc", "--version").Output()
	if err != nil || !strings.Contains(string(verOut), "nightly") {
		return false
	}
	tgtOut, err := withTC("rustup", "target", "list", "--installed").Output()
	if err != nil || !strings.Contains(string(tgtOut), "riscv64imac-unknown-none-elf") {
		return false
	}
	compOut, err := withTC("rustup", "component", "list", "--installed").Output()
	if err != nil || !strings.Contains(string(compOut), "rust-src") {
		return false
	}
	sysrootOut, err := withTC("rustc", "--print", "sysroot").Output()
	if err == nil {
		sysroot := strings.TrimSpace(string(sysrootOut))
		if matches, _ := filepath.Glob(filepath.Join(sysroot, "lib", "rustlib", "*", "bin", "llvm-objcopy")); len(matches) > 0 {
			return true
		}
	}
	if _, err := exec.LookPath("llvm-objcopy"); err == nil {
		return true
	}
	_, err = exec.LookPath("rust-objcopy")
	return err == nil
}

func configureAccountTestEVM(sdb *state.StateDB, caller common.Address, cfg vm.Config) *vm.EVM {
	chainCfg := *params.AllDevChainProtocolChanges
	chainCfg.ChainID = big.NewInt(int64(bunkernet.BunkerNetEVMChainID))

	evm := vm.NewEVM(vm.BlockContext{
		BlockNumber: big.NewInt(100),
		Time:        1700000000,
		Random:      &common.Hash{},
		CanTransfer: func(db vm.StateDB, addr common.Address, amount *uint256.Int) bool {
			return db.GetBalance(addr).Cmp(amount) >= 0
		},
		Transfer: func(db vm.StateDB, sender, recipient common.Address, amount *uint256.Int, _ *params.Rules) {
			db.SubBalance(sender, amount, tracing.BalanceChangeTransfer)
			db.AddBalance(recipient, amount, tracing.BalanceChangeTransfer)
		},
	}, sdb, &chainCfg, cfg)

	backend := &gethStateBackend{db: sdb, chainID: bunkernet.BunkerNetEVMChainID, height: 100}
	evm.SetPrecompiles(vm.PrecompiledContracts{
		common.BytesToAddress([]byte{2}): vm.PrecompiledContractsCancun[common.BytesToAddress([]byte{2})],
		bunkernet.AddrCipherRegistry: &bunkernet.CipherRegistry{
			Backend:     backend,
			Context:     bunkernet.CallContext{Caller: caller, To: bunkernet.AddrCipherRegistry},
			IsBunkerNet: true,
		},
		bunkernet.AddrPQVerifier: &bunkernet.PQVerifier{
			Backend:     backend,
			IsBunkerNet: true,
		},
	})
	return evm
}

func newAccountTestEVM(t *testing.T, caller common.Address) (*vm.EVM, *state.StateDB) {
	t.Helper()
	sdb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	sdb.AddBalance(caller, uint256.MustFromBig(new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))), tracing.BalanceChangeUnspecified)
	return configureAccountTestEVM(sdb, caller, vm.Config{}), sdb
}

func TestArtifactsAndDigestParity(t *testing.T) {
	require.NotEmpty(t, AccountBytecode)
	require.NotEmpty(t, AccountRuntimeBytecode)
	require.NotEmpty(t, FactoryBytecode)
	require.LessOrEqual(t, len(AccountRuntimeBytecode), 24576)
	require.LessOrEqual(t, len(FactoryBytecode), 49152)

	_, err := IntentDigest(4691, common.Address{}, common.Address{}, big.NewInt(-1), nil, 0, 0)
	require.ErrorIs(t, err, ErrInvalidValue)
	_, err = PackExecuteWithCipher(common.Address{}, big.NewInt(-1), nil, 0, nil)
	require.ErrorIs(t, err, ErrInvalidValue)

	caller := common.HexToAddress("0x1000000000000000000000000000000000000001")
	recipient := common.HexToAddress("0x2000000000000000000000000000000000000002")
	evm, sdb := newAccountTestEVM(t, caller)

	// Register WOTS-w16 ABC module and a Hash module on 0x670001.
	abcCode, err := os.ReadFile(filepath.Join("testdata", "abc.bin"))
	require.NoError(t, err)
	regData, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		abcCode,
		uint32(ABCPubKeySize),
		uint32(ABCPubKeySize),
		uint32(ABCSigSize),
		uint64(rv64im.MaxVerifyGasMainnet),
		"sha256:abc-wots",
	)
	require.NoError(t, err)
	regOut, _, err := evm.Call(caller, bunkernet.AddrCipherRegistry, regData, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
	require.NoError(t, err)
	schemeID := uint16(new(big.Int).SetBytes(regOut).Uint64())
	require.Equal(t, uint16(0x8000), schemeID)

	canaryHashCode, err := os.ReadFile(filepath.Join("..", "..", "rv64im", "testdata", "canary_hash.bin"))
	require.NoError(t, err)
	regHashData, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Hash),
		canaryHashCode,
		uint32(0),
		uint32(0),
		uint32(0),
		uint64(rv64im.MaxVerifyGasMainnet),
		"sha256:canary-hash",
	)
	require.NoError(t, err)
	regHashOut, _, err := evm.Call(caller, bunkernet.AddrCipherRegistry, regHashData, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
	require.NoError(t, err)
	hashSchemeID := uint16(new(big.Int).SetBytes(regHashOut).Uint64())
	require.Equal(t, uint16(0x8001), hashSchemeID)

	// Deploy CipherAccountFactory.
	_, factoryAddr, _, err := evm.Create(caller, FactoryBytecode, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
	require.NoError(t, err)

	acctImplCall, err := PackFactoryAccountImplementation()
	require.NoError(t, err)
	acctImplOut, _, err := evm.StaticCall(caller, factoryAddr, acctImplCall, vm.GasBudget{ExecutionGas: 100_000})
	require.NoError(t, err)
	acctImplAddr, err := UnpackFactoryAddress("accountImplementation", acctImplOut)
	require.NoError(t, err)
	require.Equal(t, crypto.CreateAddress(factoryAddr, 1), acctImplAddr)

	implCall, err := PackFactoryImplementation()
	require.NoError(t, err)
	implOut, _, err := evm.StaticCall(caller, factoryAddr, implCall, vm.GasBudget{ExecutionGas: 100_000})
	require.NoError(t, err)
	implAddr, err := UnpackFactoryAddress("implementation", implOut)
	require.NoError(t, err)
	require.Equal(t, crypto.CreateAddress(factoryAddr, 2), implAddr)

	pk := ABCPublicKey([]byte("abc-secret"))
	recPKHash := crypto.Keccak256Hash([]byte("recovery-pk"))
	salt := crypto.Keccak256Hash([]byte("salt-1"))

	// Registry validation: reject unregistered, Hash-kind, or wrong-length pubkey on createAccount.
	badCreateUnreg, err := PackFactoryCreateAccount(0x9999, pk, bunkernet.SchemeSLHDSA192s, recPKHash, salt)
	require.NoError(t, err)
	_, _, err = evm.Call(caller, factoryAddr, badCreateUnreg, vm.GasBudget{ExecutionGas: 2_000_000}, new(uint256.Int))
	require.Error(t, err)

	badCreateHash, err := PackFactoryCreateAccount(hashSchemeID, pk, bunkernet.SchemeSLHDSA192s, recPKHash, salt)
	require.NoError(t, err)
	_, _, err = evm.Call(caller, factoryAddr, badCreateHash, vm.GasBudget{ExecutionGas: 2_000_000}, new(uint256.Int))
	require.Error(t, err)

	badCreateLen, err := PackFactoryCreateAccount(schemeID, []byte{1, 2, 3}, bunkernet.SchemeSLHDSA192s, recPKHash, salt)
	require.NoError(t, err)
	_, _, err = evm.Call(caller, factoryAddr, badCreateLen, vm.GasBudget{ExecutionGas: 2_000_000}, new(uint256.Int))
	require.Error(t, err)

	badCreateRecHash, err := PackFactoryCreateAccount(schemeID, pk, hashSchemeID, recPKHash, salt)
	require.NoError(t, err)
	_, _, err = evm.Call(caller, factoryAddr, badCreateRecHash, vm.GasBudget{ExecutionGas: 2_000_000}, new(uint256.Int))
	require.Error(t, err)

	// Verify CREATE2 address parity (Go vs Solidity).
	predictedGo, err := ComputeCreate2Address(factoryAddr, schemeID, pk, bunkernet.SchemeSLHDSA192s, recPKHash, salt)
	require.NoError(t, err)
	compData, err := PackFactoryComputeAddress(schemeID, pk, bunkernet.SchemeSLHDSA192s, recPKHash, salt)
	require.NoError(t, err)
	compOut, _, err := evm.StaticCall(caller, factoryAddr, compData, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	predictedSol, err := UnpackFactoryAddress("computeAddress", compOut)
	require.NoError(t, err)
	require.Equal(t, predictedGo, predictedSol)

	// Create 45-byte EIP-1167 clone and assert < 200k total deployment gas!
	createData, err := PackFactoryCreateAccount(schemeID, pk, bunkernet.SchemeSLHDSA192s, recPKHash, salt)
	require.NoError(t, err)
	const deployGasLimit = uint64(5_000_000)
	createOut, leftGas, err := evm.Call(caller, factoryAddr, createData, vm.GasBudget{ExecutionGas: deployGasLimit}, uint256.NewInt(1e17))
	require.NoError(t, err)
	deployGasUsed := deployGasLimit - leftGas.ExecutionGas
	t.Logf("EIP-1167 clone createAccount gasUsed=%d", deployGasUsed)
	require.Less(t, deployGasUsed, uint64(200_000), "EIP-1167 clone deployment must stay under 200k gas")
	createdAddr, err := UnpackFactoryAddress("createAccount", createOut)
	require.NoError(t, err)
	require.Equal(t, predictedGo, createdAddr)
	require.Len(t, sdb.GetCode(createdAddr), 45)

	// Verify all domain-separated digests (Go vs Solidity).
	callData := []byte{0xde, 0xad, 0xbe, 0xef}
	val := big.NewInt(12345)
	goIntent, err := IntentDigest(bunkernet.BunkerNetEVMChainID, createdAddr, recipient, val, callData, 0, 1700001000)
	require.NoError(t, err)
	intentCall, err := PackGetIntentDigest(recipient, val, callData, 0, 1700001000)
	require.NoError(t, err)
	intentOut, _, err := evm.StaticCall(caller, createdAddr, intentCall, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	solIntent, err := UnpackBytes32Output("getIntentDigest", intentOut)
	require.NoError(t, err)
	require.Equal(t, goIntent, solIntent)

	batchCalls := []Call{
		{To: recipient, Value: big.NewInt(100), Data: []byte{0x01}},
		{To: caller, Value: big.NewInt(0), Data: []byte{0x02, 0x03}},
	}
	goBatch, err := BatchDigest(bunkernet.BunkerNetEVMChainID, createdAddr, batchCalls, 7, 1700001234)
	require.NoError(t, err)
	batchDigestCall, err := PackGetBatchDigest(batchCalls, 7, 1700001234)
	require.NoError(t, err)
	batchOut, _, err := evm.StaticCall(caller, createdAddr, batchDigestCall, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	solBatch, err := UnpackBytes32Output("getBatchDigest", batchOut)
	require.NoError(t, err)
	require.Equal(t, goBatch, solBatch)

	goDeploy, err := DeployDigest(bunkernet.BunkerNetEVMChainID, createdAddr, big.NewInt(5), []byte{0x60, 0x00}, salt, true, 3, 1700001500)
	require.NoError(t, err)
	deployDigestCall, err := PackGetDeployDigest(big.NewInt(5), []byte{0x60, 0x00}, salt, true, 3, 1700001500)
	require.NoError(t, err)
	deployOut, _, err := evm.StaticCall(caller, createdAddr, deployDigestCall, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	solDeploy, err := UnpackBytes32Output("getDeployDigest", deployOut)
	require.NoError(t, err)
	require.Equal(t, goDeploy, solDeploy)

	newPK := bytes.Repeat([]byte{0xab}, 48)
	goRot := RotateDigest(bunkernet.BunkerNetEVMChainID, createdAddr, 1, bunkernet.SchemeSLHDSA192s, newPK, 1700002000)
	rotCall, err := PackGetRotateDigest(bunkernet.SchemeSLHDSA192s, newPK, 1, 1700002000)
	require.NoError(t, err)
	rotOut, _, err := evm.StaticCall(caller, createdAddr, rotCall, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	solRot, err := UnpackBytes32Output("getRotateDigest", rotOut)
	require.NoError(t, err)
	require.Equal(t, goRot, solRot)

	goRotRec := RotateRecoveryDigest(bunkernet.BunkerNetEVMChainID, createdAddr, 2, bunkernet.SchemeSLHDSA192s, recPKHash, 1700003000)
	rotRecCall, err := PackGetRotateRecoveryDigest(bunkernet.SchemeSLHDSA192s, recPKHash, 2, 1700003000)
	require.NoError(t, err)
	rotRecOut, _, err := evm.StaticCall(caller, createdAddr, rotRecCall, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	solRotRec, err := UnpackBytes32Output("getRotateRecoveryDigest", rotRecOut)
	require.NoError(t, err)
	require.Equal(t, goRotRec, solRotRec)

	goRepRec := ReplaceRecoveryDigest(bunkernet.BunkerNetEVMChainID, createdAddr, 2, bunkernet.SchemeSLHDSA192s, recPKHash, 1700003000)
	repRecCall, err := PackGetReplaceRecoveryDigest(bunkernet.SchemeSLHDSA192s, recPKHash, 2, 1700003000)
	require.NoError(t, err)
	repRecOut, _, err := evm.StaticCall(caller, createdAddr, repRecCall, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	solRepRec, err := UnpackBytes32Output("getReplaceRecoveryDigest", repRecOut)
	require.NoError(t, err)
	require.Equal(t, goRepRec, solRepRec)

	appHash := crypto.Keccak256Hash([]byte("permit-order"))
	goERC := ERC1271Digest(bunkernet.BunkerNetEVMChainID, createdAddr, appHash)
	ercCall, err := PackGetERC1271Digest(appHash)
	require.NoError(t, err)
	ercOut, _, err := evm.StaticCall(caller, createdAddr, ercCall, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	solERC, err := UnpackBytes32Output("getERC1271Digest", ercOut)
	require.NoError(t, err)
	require.Equal(t, goERC, solERC)

	userOpHash := crypto.Keccak256Hash([]byte("userop-1"))
	goUOp := UserOpDigest(bunkernet.BunkerNetEVMChainID, createdAddr, userOpHash)
	uopCall, err := PackGetUserOpDigest(userOpHash)
	require.NoError(t, err)
	uopOut, _, err := evm.StaticCall(caller, createdAddr, uopCall, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	solUOp, err := UnpackBytes32Output("getUserOpDigest", uopOut)
	require.NoError(t, err)
	require.Equal(t, goUOp, solUOp)

	goInit7702, err := EIP7702InitDigest(bunkernet.BunkerNetEVMChainID, createdAddr, schemeID, pk, bunkernet.SchemeSLHDSA192s, recPKHash, 1700004000)
	require.NoError(t, err)
	init7702Call, err := PackGetEIP7702InitDigest(schemeID, pk, bunkernet.SchemeSLHDSA192s, recPKHash, 1700004000)
	require.NoError(t, err)
	init7702Out, _, err := evm.StaticCall(caller, createdAddr, init7702Call, vm.GasBudget{ExecutionGas: 1_000_000})
	require.NoError(t, err)
	solInit7702, err := UnpackBytes32Output("getEIP7702InitDigest", init7702Out)
	require.NoError(t, err)
	require.Equal(t, goInit7702, solInit7702)

	// Verify executeWithCipher via WOTS-w16 ABC signature and 0x64000B -> RV64IM.
	sig := ABCSign([]byte("abc-secret"), goIntent)
	execCall, err := PackExecuteWithCipher(recipient, val, callData, 1700001000, sig)
	require.NoError(t, err)
	_, _, err = evm.Call(caller, createdAddr, execCall, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
	require.NoError(t, err)
	require.Equal(t, uint256.NewInt(12345), sdb.GetBalance(recipient))

	// Verify ERC-1271 isValidSignature via WOTS-w16 ABC (fresh secret or single-sig parity check).
	ercSig := ABCSign([]byte("abc-secret"), goERC)
	isValidCall, err := PackIsValidSignature(appHash, ercSig)
	require.NoError(t, err)
	isValidOut, _, err := evm.StaticCall(caller, createdAddr, isValidCall, vm.GasBudget{ExecutionGas: 5_000_000})
	require.NoError(t, err)
	magic, err := UnpackBytes4Output("isValidSignature", isValidOut)
	require.NoError(t, err)
	require.Equal(t, ERC1271MagicValue, magic)

	// Verify ERC-165 supportsInterface.
	for _, iid := range [][4]byte{ERC165InterfaceID, ERC1271MagicValue, ERC721ReceiverMagic, ERC1155ReceiverInterfaceID} {
		supCall, err := PackSupportsInterface(iid)
		require.NoError(t, err)
		supOut, _, err := evm.StaticCall(caller, createdAddr, supCall, vm.GasBudget{ExecutionGas: 100_000})
		require.NoError(t, err)
		supported, err := UnpackBoolOutput("supportsInterface", supOut)
		require.NoError(t, err)
		require.True(t, supported)
	}

	// Verify malformed 1-byte signature on SLH-DSA account returns ERC1271InvalidValue cheaply (< 60k gas).
	slhPK, _, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, bytes.NewReader(bytes.Repeat([]byte{0x11}, 128)))
	require.NoError(t, err)
	slhCreate, err := PackFactoryCreateAccount(bunkernet.SchemeSLHDSA192s, slhPK, 0, [32]byte{}, salt)
	require.NoError(t, err)
	slhOut, _, err := evm.Call(caller, factoryAddr, slhCreate, vm.GasBudget{ExecutionGas: 2_000_000}, new(uint256.Int))
	require.NoError(t, err)
	slhAcct, err := UnpackFactoryAddress("createAccount", slhOut)
	require.NoError(t, err)

	badSLHCall, err := PackIsValidSignature(appHash, []byte{0x01})
	require.NoError(t, err)
	const badSLHGas = uint64(5_000_000)
	badSLHOut, badSLHLeft, err := evm.StaticCall(caller, slhAcct, badSLHCall, vm.GasBudget{ExecutionGas: badSLHGas})
	require.NoError(t, err)
	badSLHMagic, err := UnpackBytes4Output("isValidSignature", badSLHOut)
	require.NoError(t, err)
	require.Equal(t, ERC1271InvalidValue, badSLHMagic)
	require.Less(t, badSLHGas-badSLHLeft.ExecutionGas, uint64(60_000), "malformed SLH-DSA sig must fail cheaply before 0x64000B")

	// Verify both singletons are locked against unauthorized initialization.
	initCall, err := PackAccountInitialize(schemeID, pk, 0, [32]byte{})
	require.NoError(t, err)
	_, _, err = evm.Call(caller, implAddr, initCall, vm.GasBudget{ExecutionGas: 500_000}, new(uint256.Int))
	require.Error(t, err)
	_, _, err = evm.Call(caller, acctImplAddr, initCall, vm.GasBudget{ExecutionGas: 500_000}, new(uint256.Int))
	require.Error(t, err)

	// Verify ERC-4337 validateUserOp obeys ERC-7562 bundler opcode rules:
	// - OP-012: GAS (0x5a) may ONLY be followed immediately by CALL/CALLCODE/DELEGATECALL/STATICCALL.
	// - OP-011: banned environment/creation opcodes are never executed during validation.
	// Note: WOTS-w16 key is OTS; create a fresh account for validateUserOp validation tracing.
	uopSecret := []byte("erc7562-bundler-validation-secret")
	uopPK := ABCPublicKey(uopSecret)
	uopCreate, err := PackFactoryCreateAccount(schemeID, uopPK, 0, [32]byte{}, salt)
	require.NoError(t, err)
	uopCreateOut, _, err := evm.Call(caller, factoryAddr, uopCreate, vm.GasBudget{ExecutionGas: 2_000_000}, uint256.NewInt(1e16))
	require.NoError(t, err)
	uopAcct, err := UnpackFactoryAddress("createAccount", uopCreateOut)
	require.NoError(t, err)

	epAddr := CanonicalEntryPointV07
	uopDigest := UserOpDigest(bunkernet.BunkerNetEVMChainID, uopAcct, userOpHash)
	uopSig := ABCSign(uopSecret, uopDigest)
	valCall, err := PackValidateUserOp(PackedUserOperation{
		Sender:    uopAcct,
		Nonce:     big.NewInt(0),
		Signature: uopSig,
	}, userOpHash, big.NewInt(1e15))
	require.NoError(t, err)

	var violations []string
	prevOpByDepth := make(map[int]vm.OpCode)
	banned7562 := map[vm.OpCode]bool{
		vm.ORIGIN:       true,
		vm.GASPRICE:     true,
		vm.BLOCKHASH:    true,
		vm.COINBASE:     true,
		vm.TIMESTAMP:    true,
		vm.NUMBER:       true,
		vm.DIFFICULTY:   true,
		vm.GASLIMIT:     true,
		vm.BASEFEE:      true,
		vm.SELFBALANCE:  true,
		vm.CREATE:       true,
		vm.CREATE2:      true,
		vm.SELFDESTRUCT: true,
	}
	hooks := &tracing.Hooks{
		OnOpcode: func(pc uint64, rawOp byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, opErr error) {
			op := vm.OpCode(rawOp)
			if prev, ok := prevOpByDepth[depth]; ok && prev == vm.GAS {
				if op != vm.CALL && op != vm.CALLCODE && op != vm.DELEGATECALL && op != vm.STATICCALL {
					violations = append(violations, "OP-012: standalone GAS before "+op.String())
				}
			}
			if banned7562[op] {
				violations = append(violations, "OP-011: banned opcode "+op.String())
			}
			prevOpByDepth[depth] = op
		},
		OnExit: func(depth int, output []byte, gasUsed uint64, exitErr error, reverted bool) {
			delete(prevOpByDepth, depth)
		},
	}
	tracedEVM := configureAccountTestEVM(sdb, caller, vm.Config{Tracer: hooks})
	valOut, _, err := tracedEVM.Call(epAddr, uopAcct, valCall, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
	require.NoError(t, err)
	valData, err := UnpackUint256Output("validateUserOp", valOut)
	require.NoError(t, err)
	require.Zero(t, valData.Uint64())
	require.Empty(t, violations, "validateUserOp violated ERC-7562 bundler opcode rules: %v", violations)

	// Also trace invalid/dummy signature validateUserOp with prefund > 0: returns 1 AND transfers missingAccountFunds.
	badValCall, err := PackValidateUserOp(PackedUserOperation{
		Sender:    uopAcct,
		Nonce:     big.NewInt(0),
		Signature: []byte{0x01},
	}, userOpHash, big.NewInt(1e15))
	require.NoError(t, err)
	prevOpByDepth = make(map[int]vm.OpCode)
	epBalBefore := sdb.GetBalance(epAddr).ToBig()
	badValOut, _, err := tracedEVM.Call(epAddr, uopAcct, badValCall, vm.GasBudget{ExecutionGas: 1_000_000}, new(uint256.Int))
	require.NoError(t, err)
	badValData, err := UnpackUint256Output("validateUserOp", badValOut)
	require.NoError(t, err)
	require.Equal(t, uint64(1), badValData.Uint64())
	require.Equal(t, big.NewInt(1e15), new(big.Int).Sub(sdb.GetBalance(epAddr).ToBig(), epBalBefore))
	require.Empty(t, violations, "invalid-sig validateUserOp violated ERC-7562 bundler opcode rules: %v", violations)
}

func TestKeyIDModeHelpers(t *testing.T) {
	for _, m := range []string{"initializeWithKeyId", "rotateCipherToKeyId", "getRotateKeyIdDigest", "activeKeyId"} {
		require.Contains(t, AccountABI.Methods, m)
	}
	for _, m := range []string{"createAccountWithKeyId", "computeAddressWithKeyId"} {
		require.Contains(t, FactoryABI.Methods, m)
	}
	require.Contains(t, AccountABI.Events, "AccountInitializedWithKeyId")
	require.Contains(t, AccountABI.Events, "CipherRotatedToKeyId")
	require.Contains(t, FactoryABI.Events, "AccountCreatedWithKeyId")
	require.Equal(t, crypto.Keccak256Hash([]byte("IOTEX_BUNKERNET_KEYID_ACCOUNT_V1")), KeyIDAccountSaltTag)

	factory := common.HexToAddress("0x00000000000000000000000000000000000fac70")
	keyID := crypto.Keccak256Hash([]byte("key"))
	recHash := crypto.Keccak256Hash([]byte("recovery"))
	salt := crypto.Keccak256Hash([]byte("salt"))
	a1, err := ComputeCreate2AddressWithKeyID(factory, keyID, bunkernet.SchemeSLHDSA192s, recHash, salt)
	require.NoError(t, err)
	a2, err := ComputeCreate2AddressWithKeyID(factory, keyID, bunkernet.SchemeSLHDSA192s, recHash, salt)
	require.NoError(t, err)
	require.Equal(t, a1, a2)
	other, err := ComputeCreate2AddressWithKeyID(factory, crypto.Keccak256Hash([]byte("key2")), bunkernet.SchemeSLHDSA192s, recHash, salt)
	require.NoError(t, err)
	require.NotEqual(t, a1, other)

	d1 := RotateKeyIDDigest(bunkernet.BunkerNetEVMChainID, a1, 1, keyID, 0)
	require.NotEqual(t, d1, RotateKeyIDDigest(bunkernet.BunkerNetEVMChainID, a1, 2, keyID, 0))
	require.NotEqual(t, d1, RotateKeyIDDigest(bunkernet.MainnetEVMChainID, a1, 1, keyID, 0))
	require.NotEqual(t, d1, RotateDigest(bunkernet.BunkerNetEVMChainID, a1, 1, 0, keyID[:], 0))

	b, err := PackRotateCipherToKeyID(keyID, 9, []byte{1, 2}, []byte{3})
	require.NoError(t, err)
	vals, err := AccountABI.Methods["rotateCipherToKeyId"].Inputs.Unpack(b[4:])
	require.NoError(t, err)
	require.Equal(t, [32]byte(keyID), vals[0].([32]byte))
	require.Equal(t, uint64(9), vals[1].(uint64))
	b, err = PackAccountInitializeWithKeyID(keyID, bunkernet.SchemeSLHDSA192s, recHash)
	require.NoError(t, err)
	require.Equal(t, AccountABI.Methods["initializeWithKeyId"].ID, b[:4])
	b, err = PackFactoryCreateAccountWithKeyID(keyID, bunkernet.SchemeSLHDSA192s, recHash, salt)
	require.NoError(t, err)
	require.Equal(t, FactoryABI.Methods["createAccountWithKeyId"].ID, b[:4])
}
