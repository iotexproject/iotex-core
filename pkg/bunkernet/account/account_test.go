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
	"path/filepath"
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

func abcKeygen(secret []byte) []byte {
	h := sha256.New()
	h.Write([]byte("ABC-PK-v1"))
	h.Write(secret)
	return h.Sum(nil)
}

func abcSign(secret, pk, digest []byte) []byte {
	rh := sha256.New()
	rh.Write([]byte("ABC-NONCE-v1"))
	rh.Write(secret)
	rh.Write(digest)
	rBytes := rh.Sum(nil)

	th := sha256.New()
	th.Write([]byte("ABC-SIG-v1"))
	th.Write(pk)
	th.Write(digest)
	th.Write(rBytes)
	tag := th.Sum(nil)

	sig := make([]byte, 64)
	copy(sig[:32], rBytes)
	copy(sig[32:], tag)
	return sig
}

func TestArtifactsAndDigestParity(t *testing.T) {
	require.NotEmpty(t, AccountBytecode)
	require.NotEmpty(t, AccountRuntimeBytecode)
	require.NotEmpty(t, FactoryBytecode)
	require.LessOrEqual(t, len(AccountRuntimeBytecode), 24576)
	require.LessOrEqual(t, len(FactoryBytecode), 24576)

	_, err := IntentDigest(4691, common.Address{}, common.Address{}, big.NewInt(-1), nil, 0, 0)
	require.ErrorIs(t, err, ErrInvalidValue)
	_, err = PackExecuteWithCipher(common.Address{}, big.NewInt(-1), nil, 0, nil)
	require.ErrorIs(t, err, ErrInvalidValue)

	// Set up an in-memory geth EVM with BunkerNet precompiles at 0x670001 and 0x64000B.
	sdb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	caller := common.HexToAddress("0x1000000000000000000000000000000000000001")
	recipient := common.HexToAddress("0x2000000000000000000000000000000000000002")
	sdb.AddBalance(caller, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)

	cfg := *params.AllDevChainProtocolChanges
	cfg.ChainID = big.NewInt(int64(bunkernet.BunkerNetEVMChainID))

	evm := vm.NewEVM(vm.BlockContext{
		BlockNumber: big.NewInt(100),
		Time:        1700000000,
		Random:      &common.Hash{},
		CanTransfer: func(db vm.StateDB, addr common.Address, amount *uint256.Int) bool {
			return db.GetBalance(addr).Cmp(amount) >= 0
		},
		Transfer: func(db vm.StateDB, sender, recipient common.Address, amount *uint256.Int) {
			db.SubBalance(sender, amount, tracing.BalanceChangeTransfer)
			db.AddBalance(recipient, amount, tracing.BalanceChangeTransfer)
		},
	}, sdb, &cfg, vm.Config{})

	backend := &gethStateBackend{db: sdb, chainID: bunkernet.BunkerNetEVMChainID, height: 100}
	evm.SetPrecompiles(vm.PrecompiledContracts{
		common.BytesToAddress([]byte{2}): vm.PrecompiledContractsCancun[common.BytesToAddress([]byte{2})], // sha256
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

	// Register ABC RV64IM module.
	abcCode, err := os.ReadFile(filepath.Join("testdata", "abc.bin"))
	require.NoError(t, err)
	regData, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		abcCode,
		uint32(32),
		uint32(32),
		uint32(64),
		uint64(rv64im.MaxVerifyGasMainnet),
		"sha256:abc",
	)
	require.NoError(t, err)
	regOut, _, err := evm.Call(caller, bunkernet.AddrCipherRegistry, regData, 5_000_000, new(uint256.Int))
	require.NoError(t, err)
	schemeID := uint16(new(big.Int).SetBytes(regOut).Uint64())
	require.Equal(t, uint16(0x8000), schemeID)

	// Deploy CipherAccountFactory.
	_, factoryAddr, _, err := evm.Create(caller, FactoryBytecode, 10_000_000, new(uint256.Int))
	require.NoError(t, err)

	pk := abcKeygen([]byte("abc-secret"))
	recPKHash := crypto.Keccak256Hash([]byte("recovery-pk"))
	salt := crypto.Keccak256Hash([]byte("salt-1"))

	// Verify CREATE2 address parity (Go vs Solidity).
	predictedGo, err := ComputeCreate2Address(factoryAddr, schemeID, pk, bunkernet.SchemeSLHDSA192s, recPKHash, salt)
	require.NoError(t, err)
	compData, err := PackFactoryComputeAddress(schemeID, pk, bunkernet.SchemeSLHDSA192s, recPKHash, salt)
	require.NoError(t, err)
	compOut, _, err := evm.StaticCall(caller, factoryAddr, compData, 1_000_000)
	require.NoError(t, err)
	predictedSol, err := UnpackFactoryAddress("computeAddress", compOut)
	require.NoError(t, err)
	require.Equal(t, predictedGo, predictedSol)

	// Create account and fund it.
	createData, err := PackFactoryCreateAccount(schemeID, pk, bunkernet.SchemeSLHDSA192s, recPKHash, salt)
	require.NoError(t, err)
	createOut, _, err := evm.Call(caller, factoryAddr, createData, 5_000_000, uint256.NewInt(1e17))
	require.NoError(t, err)
	createdAddr, err := UnpackFactoryAddress("createAccount", createOut)
	require.NoError(t, err)
	require.Equal(t, predictedGo, createdAddr)

	// Verify IntentDigest, RotateDigest, and ERC1271Digest parity (Go vs Solidity).
	callData := []byte{0xde, 0xad, 0xbe, 0xef}
	val := big.NewInt(12345)
	goIntent, err := IntentDigest(bunkernet.BunkerNetEVMChainID, createdAddr, recipient, val, callData, 0, 1700001000)
	require.NoError(t, err)
	intentCall, err := PackGetIntentDigest(recipient, val, callData, 0, 1700001000)
	require.NoError(t, err)
	intentOut, _, err := evm.StaticCall(caller, createdAddr, intentCall, 1_000_000)
	require.NoError(t, err)
	solIntent, err := UnpackBytes32Output("getIntentDigest", intentOut)
	require.NoError(t, err)
	require.Equal(t, goIntent, solIntent)

	newPK := bytes.Repeat([]byte{0xab}, 48)
	goRot := RotateDigest(bunkernet.BunkerNetEVMChainID, createdAddr, 1, bunkernet.SchemeSLHDSA192s, newPK, 1700002000)
	rotCall, err := PackGetRotateDigest(bunkernet.SchemeSLHDSA192s, newPK, 1, 1700002000)
	require.NoError(t, err)
	rotOut, _, err := evm.StaticCall(caller, createdAddr, rotCall, 1_000_000)
	require.NoError(t, err)
	solRot, err := UnpackBytes32Output("getRotateDigest", rotOut)
	require.NoError(t, err)
	require.Equal(t, goRot, solRot)

	appHash := crypto.Keccak256Hash([]byte("permit-order"))
	goERC := ERC1271Digest(bunkernet.BunkerNetEVMChainID, createdAddr, appHash)
	ercCall, err := PackGetERC1271Digest(appHash)
	require.NoError(t, err)
	ercOut, _, err := evm.StaticCall(caller, createdAddr, ercCall, 1_000_000)
	require.NoError(t, err)
	solERC, err := UnpackBytes32Output("getERC1271Digest", ercOut)
	require.NoError(t, err)
	require.Equal(t, goERC, solERC)

	// Verify executeWithCipher via ABC signature and 0x64000B -> RV64IM.
	sig := abcSign([]byte("abc-secret"), pk, goIntent[:])
	execCall, err := PackExecuteWithCipher(recipient, val, callData, 1700001000, sig)
	require.NoError(t, err)
	_, _, err = evm.Call(caller, createdAddr, execCall, 5_000_000, new(uint256.Int))
	require.NoError(t, err)
	require.Equal(t, uint256.NewInt(12345), sdb.GetBalance(recipient))

	// Verify ERC-1271 isValidSignature via ABC.
	ercSig := abcSign([]byte("abc-secret"), pk, goERC[:])
	isValidCall, err := PackIsValidSignature(appHash, ercSig)
	require.NoError(t, err)
	isValidOut, _, err := evm.StaticCall(caller, createdAddr, isValidCall, 5_000_000)
	require.NoError(t, err)
	magic, err := UnpackBytes4Output("isValidSignature", isValidOut)
	require.NoError(t, err)
	require.Equal(t, ERC1271MagicValue, magic)

	// Verify factory.implementation() is locked against unauthorized initialization.
	implCall, err := PackFactoryImplementation()
	require.NoError(t, err)
	implOut, _, err := evm.StaticCall(caller, factoryAddr, implCall, 100_000)
	require.NoError(t, err)
	implAddr, err := UnpackFactoryAddress("implementation", implOut)
	require.NoError(t, err)
	initCall, err := PackAccountInitialize(schemeID, pk, 0, [32]byte{})
	require.NoError(t, err)
	_, _, err = evm.Call(caller, implAddr, initCall, 500_000, new(uint256.Int))
	require.Error(t, err)
}
