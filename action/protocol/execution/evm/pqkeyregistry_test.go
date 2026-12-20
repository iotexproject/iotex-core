// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"crypto/ecdsa"
	"crypto/rand"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

func mustPQRegistryABI(t *testing.T) abi.ABI {
	t.Helper()
	parsed, err := abi.JSON(strings.NewReader(systemcontracts.PQKeyRegistryABI))
	require.NoError(t, err)
	return parsed
}

func setupPQKeyRegistryEVM(t *testing.T, height uint64) (*vm.EVM, *StateDBAdapter, abi.ABI) {
	t.Helper()
	r := require.New(t)
	db := newAdapter(t, EnableCancunEVMOption(), FixRevertSnapshotOption(), RevertLogOption())
	cfg := *params.AllDevChainProtocolChanges
	cfg.ChainID = big.NewInt(4689)
	blockCtx := vm.BlockContext{
		BlockNumber: new(big.Int).SetUint64(height),
		Time:        1,
		Random:      &common.Hash{},
		BlobBaseFee: big.NewInt(1),
		CanTransfer: CanTransfer,
		Transfer:    MakeTransfer,
	}
	fCtx := protocol.FeatureCtx{
		EnablePQVerifierPrecompile: true,
		EnablePQKeyRegistry:        true,
	}
	machine := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
	setPrecompiles(machine, fCtx)
	rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
	db.Prepare(rules, common.Address{}, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)

	// Deploy PQKeyRegistry at 0x640001 identically to DeploySystemContracts.
	db.CreateAccount(PQKeyRegistryAddr)
	db.CreateContract(PQKeyRegistryAddr)
	db.SetCode(PQKeyRegistryAddr, systemcontracts.PQKeyRegistryRuntimeCode)
	db.SetNonce(PQKeyRegistryAddr, 1, tracing.NonceChangeContractCreator)
	r.NoError(db.CommitContracts())
	r.NotEmpty(db.GetCode(PQKeyRegistryAddr))

	return machine, db, mustPQRegistryABI(t)
}

func signECDSADigest(t *testing.T, key *ecdsa.PrivateKey, digest common.Hash) []byte {
	t.Helper()
	sig, err := crypto.Sign(digest.Bytes(), key)
	require.NoError(t, err)
	return sig
}

func TestPQKeyRegistry_SLHDSA_FullLifecycleAndEIP7702Clear(t *testing.T) {
	r := require.New(t)
	const (
		chainID       = uint64(4689)
		height        = uint64(100)
		deadlineBlock = uint64(200)
		gasLimit      = uint64(20_000_000)
	)
	machine, db, regABI := setupPQKeyRegistryEVM(t, height)
	relayer := common.HexToAddress("0x000000000000000000000000000000000000BEEF")

	// Legacy EOA with a pre-existing EIP-7702 delegation designator.
	eoaKey, err := crypto.GenerateKey()
	r.NoError(err)
	eoaAddr := crypto.PubkeyToAddress(eoaKey.PublicKey)
	delegTarget := common.HexToAddress("0x000000000000000000000000000000000000CAFE")
	db.SetCode(eoaAddr, types.AddressToDelegation(delegTarget))
	_, hasDeleg := types.ParseDelegation(db.GetCode(eoaAddr))
	r.True(hasDeleg)

	// Pre-registration: Go reader reports UNREGISTERED.
	r.Equal(PQAccountModeUnregistered, ReadPQAccountMeta(db, eoaAddr).Mode())
	r.False(IsPQAccountActive(db, eoaAddr))
	r.False(IsPQOnlyAccount(db, eoaAddr))

	// Generate SLH-DSA-SHA2-192s (0x0012) keypair #1.
	slhPub1, slhPriv1, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	bHash1 := PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, slhPub1, 0, nil)
	regDigest := PQRegisterDigest(chainID, PQKeyRegistryAddr, eoaAddr, bHash1, false, false, 0, deadlineBlock)
	slhSig1, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv1, regDigest.Bytes(), []byte(PQDomainRegister))
	r.NoError(err)
	ecdsaSig1 := signECDSADigest(t, eoaKey, regDigest)

	// 1. registerDualSignature (enablePQOnly = false -> TRANSITIONAL_HYBRID).
	calldata, err := regABI.Pack(
		"registerDualSignature",
		eoaAddr, uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub1, false, deadlineBlock, slhSig1, ecdsaSig1,
	)
	r.NoError(err)
	_, _, err = machine.Call(relayer, PQKeyRegistryAddr, calldata, gasLimit, new(uint256.Int))
	r.NoError(err)
	r.NoError(applyPQKeyRegistryPostEffects(db))

	// Verify Go O(1) storage reader matches Solidity views.
	st := ReadPQAccountState(db, eoaAddr)
	r.Equal(PQAccountModeTransitionalHybrid, st.Mode())
	r.True(st.Active)
	r.False(st.PQOnly)
	r.False(st.IsNativePQ)
	r.False(st.IsHybridRequired)
	r.Equal(uint16(pqcrypto.AlgSLHDSASHA2192s), st.SchemeID)
	r.Equal(uint16(0), st.SecondarySchemeID)
	r.Equal(height, st.RegisteredBlock)
	r.Equal(uint64(1), st.RegistrationNonce)
	r.Equal(slhPub1, st.PublicKey)
	r.Empty(st.SecondaryPublicKey)
	r.Equal(eoaAddr, ReadPQActiveKeyOwner(db, bHash1))
	r.Equal(eoaAddr, ReadPQActiveKeyOwner(db, PQKeyHash(pqcrypto.AlgSLHDSASHA2192s, slhPub1)))

	// Solidity view check: isPQOnly == false, accountMode == 1.
	viewData, err := regABI.Pack("accountMode", eoaAddr)
	r.NoError(err)
	out, _, err := machine.StaticCall(relayer, PQKeyRegistryAddr, viewData, 1_000_000)
	r.NoError(err)
	vals, err := regABI.Unpack("accountMode", out)
	r.NoError(err)
	r.Equal(uint8(PQAccountModeTransitionalHybrid), vals[0].(uint8))

	// Re-enrollment by ECDSA MUST REVERT (IIP-64 §4.4).
	_, _, err = machine.Call(relayer, PQKeyRegistryAddr, calldata, gasLimit, new(uint256.Int))
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// New EIP-7702 authorization targeting active PQ account MUST be rejected (§5.3 #3).
	auth, err := types.SignSetCode(eoaKey, types.SetCodeAuthorization{
		ChainID: *uint256.NewInt(chainID),
		Address: delegTarget,
		Nonce:   db.GetNonce(eoaAddr),
	})
	r.NoError(err)
	_, err = validateAuthorization(machine, db, &auth, nil, height, true)
	r.Error(err)
	r.Contains(err.Error(), "active PQ key registration")
	// Pre-fork flag off: same authorization is still accepted.
	_, err = validateAuthorization(machine, db, &auth, nil, height, false)
	r.NoError(err)

	// 2. Sponsored activatePQOnlyWithSignature -> PQ_ONLY + atomic EIP-7702 clearing.
	actDigest := PQActivateDigest(chainID, PQKeyRegistryAddr, eoaAddr, bHash1, 1, deadlineBlock)
	actSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv1, actDigest.Bytes(), []byte(PQDomainActivate))
	r.NoError(err)
	actCall, err := regABI.Pack("activatePQOnlyWithSignature", eoaAddr, deadlineBlock, actSig, []byte{})
	r.NoError(err)
	_, _, err = machine.Call(relayer, PQKeyRegistryAddr, actCall, gasLimit, new(uint256.Int))
	r.NoError(err)
	r.NoError(applyPQKeyRegistryPostEffects(db))

	// Delegation designator MUST be atomically cleared and mode MUST be PQ_ONLY.
	r.Empty(db.GetCode(eoaAddr))
	r.True(IsPQOnlyAccount(db, eoaAddr))
	r.Equal(PQAccountModePQOnly, ReadPQAccountMeta(db, eoaAddr).Mode())
	r.Equal(uint64(2), ReadPQAccountMeta(db, eoaAddr).RegistrationNonce)

	// 3. rotateKey to a fresh SLH-DSA-SHA2-192s keypair #2.
	slhPub2, slhPriv2, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	bHash2 := PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, slhPub2, 0, nil)
	rotDigest := PQRotateDigest(chainID, PQKeyRegistryAddr, eoaAddr, bHash1, bHash2, false, 2, deadlineBlock)
	curSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv1, rotDigest.Bytes(), []byte(PQDomainRotate))
	r.NoError(err)
	newPoP, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv2, rotDigest.Bytes(), []byte(PQDomainRotate))
	r.NoError(err)

	rotCall, err := regABI.Pack(
		"rotateKey",
		eoaAddr, deadlineBlock, uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub2, curSig, newPoP,
	)
	r.NoError(err)
	_, _, err = machine.Call(relayer, PQKeyRegistryAddr, rotCall, gasLimit, new(uint256.Int))
	r.NoError(err)

	// Old activeKeyOwner cleared; new activeKeyOwner installed; Go reader matches.
	r.Equal(common.Address{}, ReadPQActiveKeyOwner(db, bHash1))
	r.Equal(eoaAddr, ReadPQActiveKeyOwner(db, bHash2))
	st2 := ReadPQAccountState(db, eoaAddr)
	r.Equal(slhPub2, st2.PublicKey)
	r.Equal(uint64(3), st2.RegistrationNonce)

	// Another account CANNOT bind the retired SLH-DSA key #1 (everBoundOwner).
	otherKey, err := crypto.GenerateKey()
	r.NoError(err)
	otherAddr := crypto.PubkeyToAddress(otherKey.PublicKey)
	otherDigest := PQRegisterDigest(chainID, PQKeyRegistryAddr, otherAddr, bHash1, false, true, 0, deadlineBlock)
	otherPQSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv1, otherDigest.Bytes(), []byte(PQDomainRegister))
	r.NoError(err)
	otherECDSASig := signECDSADigest(t, otherKey, otherDigest)
	rebindCall, err := regABI.Pack(
		"registerDualSignature",
		otherAddr, uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub1, true, deadlineBlock, otherPQSig, otherECDSASig,
	)
	r.NoError(err)
	_, _, err = machine.Call(relayer, PQKeyRegistryAddr, rebindCall, gasLimit, new(uint256.Int))
	r.ErrorIs(err, vm.ErrExecutionReverted)
}

func TestPQKeyRegistry_SLHDSA_NativePQAndNonceGuard(t *testing.T) {
	r := require.New(t)
	const (
		chainID       = uint64(4689)
		height        = uint64(100)
		deadlineBlock = uint64(200)
		gasLimit      = uint64(20_000_000)
	)
	machine, db, regABI := setupPQKeyRegistryEVM(t, height)
	relayer := common.HexToAddress("0x000000000000000000000000000000000000BEEF")

	slhPub, slhPriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	bHash := PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, slhPub, 0, nil)
	wantAddr := DeriveNativePQAddress(chainID, bHash)
	digest := PQRegisterDigest(chainID, PQKeyRegistryAddr, wantAddr, bHash, false, true, 0, deadlineBlock)
	sig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv, digest.Bytes(), []byte(PQDomainRegister))
	r.NoError(err)

	calldata, err := regABI.Pack(
		"registerNativePQ",
		uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub, deadlineBlock, sig,
	)
	r.NoError(err)

	// Sub-check 1: if native_addr already has nonce != 0, post-effects MUST fail closed.
	{
		m1, db1, _ := setupPQKeyRegistryEVM(t, height)
		db1.SetNonce(wantAddr, 1, tracing.NonceChangeUnspecified)
		_, _, err = m1.Call(relayer, PQKeyRegistryAddr, calldata, gasLimit, new(uint256.Int))
		r.NoError(err)
		r.ErrorIs(applyPQKeyRegistryPostEffects(db1), ErrPQNativeAddrNonZeroNonce)
	}

	// Sub-check 2: normal counterfactual case (nonce == 0, codeSize == 0) succeeds cleanly.
	ret, _, err := machine.Call(relayer, PQKeyRegistryAddr, calldata, gasLimit, new(uint256.Int))
	r.NoError(err)
	r.NoError(applyPQKeyRegistryPostEffects(db))

	vals, err := regABI.Unpack("registerNativePQ", ret)
	r.NoError(err)
	r.Equal(wantAddr, vals[0].(common.Address))

	st := ReadPQAccountState(db, wantAddr)
	r.Equal(PQAccountModeNativePQ, st.Mode())
	r.True(st.PQOnly)
	r.True(st.IsNativePQ)
	r.Equal(slhPub, st.PublicKey)
	r.Equal(wantAddr, ReadPQActiveKeyOwner(db, bHash))
}

func TestPQKeyRegistry_HybridBundle_MLDSA65_And_SLHDSA192s(t *testing.T) {
	r := require.New(t)
	const (
		chainID       = uint64(4689)
		height        = uint64(100)
		deadlineBlock = uint64(200)
		gasLimit      = uint64(25_000_000)
	)
	machine, db, regABI := setupPQKeyRegistryEVM(t, height)
	relayer := common.HexToAddress("0x000000000000000000000000000000000000BEEF")

	eoaKey, err := crypto.GenerateKey()
	r.NoError(err)
	eoaAddr := crypto.PubkeyToAddress(eoaKey.PublicKey)

	mlPub, mlPriv, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, rand.Reader)
	r.NoError(err)
	slhPub, slhPriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)

	bHash := PQBundleHash(pqcrypto.AlgMLDSA65, mlPub, pqcrypto.AlgSLHDSASHA2192s, slhPub)
	digest := PQRegisterDigest(chainID, PQKeyRegistryAddr, eoaAddr, bHash, true, true, 0, deadlineBlock)

	mlSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlPriv, digest.Bytes(), []byte(PQDomainRegister))
	r.NoError(err)
	slhSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv, digest.Bytes(), []byte(PQDomainRegister))
	r.NoError(err)
	ecdsaSig := signECDSADigest(t, eoaKey, digest)

	calldata, err := regABI.Pack(
		"registerHybridBundle",
		eoaAddr,
		uint16(pqcrypto.AlgMLDSA65), mlPub,
		uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub,
		true, true, deadlineBlock,
		mlSig, slhSig, ecdsaSig,
	)
	r.NoError(err)
	_, _, err = machine.Call(relayer, PQKeyRegistryAddr, calldata, gasLimit, new(uint256.Int))
	r.NoError(err)
	r.NoError(applyPQKeyRegistryPostEffects(db))

	// Verify Go reader decodes both the 1,952-byte ML-DSA-65 key and 48-byte SLH-DSA-192s key.
	st := ReadPQAccountState(db, eoaAddr)
	r.Equal(PQAccountModePQOnly, st.Mode())
	r.True(st.IsHybridRequired)
	r.Equal(uint16(pqcrypto.AlgMLDSA65), st.SchemeID)
	r.Equal(uint16(pqcrypto.AlgSLHDSASHA2192s), st.SecondarySchemeID)
	r.Equal(mlPub, st.PublicKey)
	r.Equal(slhPub, st.SecondaryPublicKey)

	// Single-key downgrade via rotateKey MUST REVERT when isHybridRequired == true.
	rotCall, err := regABI.Pack(
		"rotateKey",
		eoaAddr, deadlineBlock, uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub, mlSig, slhSig,
	)
	r.NoError(err)
	_, _, err = machine.Call(relayer, PQKeyRegistryAddr, rotCall, gasLimit, new(uint256.Int))
	r.ErrorIs(err, vm.ErrExecutionReverted)

	// Verify permanent historical owner lookup persists in slot 4 (everBoundOwner).
	r.Equal(eoaAddr, ReadPQEverBoundOwner(db, bHash))
}
