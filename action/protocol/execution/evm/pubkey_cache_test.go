// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

func TestPubKeyCacheAndKeyIdAccount(t *testing.T) {
	ctrl := gomock.NewController(t)
	sm, err := initMockStateManager(ctrl)
	require.NoError(t, err)

	g := bunkerNetTestGenesis(5)
	height := uint64(10)
	success := uint64(iotextypes.ReceiptStatus_Success)
	reverted := uint64(iotextypes.ReceiptStatus_ErrExecutionReverted)

	supplier := common.HexToAddress("0x1111111111111111111111111111111111111111")
	relayer := common.HexToAddress("0x2222222222222222222222222222222222222222")
	recipient := common.HexToAddress("0x3333333333333333333333333333333333333333")
	fundEVMAddress(t, sm, supplier, unit.ConvertIotxToRau(1000))
	fundEVMAddress(t, sm, relayer, unit.ConvertIotxToRau(1000))

	// Register ML-DSA-44 (0x8000) and the WOTS-w16 ABC template (0x8001).
	mldsaDesc, err := arsenal.GetCipher(arsenal.CipherMLDSA44)
	require.NoError(t, err)
	regML, err := bunkernet.PackRegistryCall("registerArenaScheme", uint8(bunkernet.Signature), mldsaDesc.Code,
		mldsaDesc.PubKeySize, mldsaDesc.PubKeySize, mldsaDesc.SigSize, mldsaDesc.MaxVerifyGas, mldsaDesc.CorpusURI)
	require.NoError(t, err)
	out, receipt := execPrecompileTx(t, sm, g, height, supplier, bunkernet.AddrCipherRegistry, nil, regML, nil)
	require.Equal(t, success, receipt.Status)
	mldsaID := uint16(new(big.Int).SetBytes(out).Uint64())
	abcCode := loadABCModule(t)
	regABC, err := bunkernet.PackRegistryCall("registerArenaScheme", uint8(bunkernet.Signature), abcCode,
		uint32(account.ABCPubKeySize), uint32(account.ABCPubKeySize), uint32(account.ABCSigSize), mldsaDesc.MaxVerifyGas, "sha256:abc")
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, supplier, bunkernet.AddrCipherRegistry, nil, regABC, nil)
	require.Equal(t, success, receipt.Status)
	abcID := uint16(new(big.Int).SetBytes(out).Uint64())

	// 1. registerPubKey through a transaction, idempotent re-registration, lookup, and verifyByKeyId.
	seedA := []byte("keyid-cache-mldsa44-seed-A")
	pkA, err := mldsaDesc.PublicKey(seedA)
	require.NoError(t, err)
	keyA := bunkernet.PubKeyID(mldsaID, pkA)
	regA, err := bunkernet.PackRegistryCall("registerPubKey", mldsaID, pkA)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, supplier, bunkernet.AddrCipherRegistry, nil, regA, nil)
	require.Equal(t, success, receipt.Status)
	require.Equal(t, keyA[:], out)
	freshGas := receipt.GasConsumed
	require.Greater(t, freshGas, bunkernet.PubKeyStoreGas(len(pkA)))
	out, receipt = execPrecompileTx(t, sm, g, height, relayer, bunkernet.AddrCipherRegistry, nil, regA, nil)
	require.Equal(t, success, receipt.Status)
	require.Equal(t, keyA[:], out)
	// Re-registration skips the storage charge; the remaining cost is bounded by the EIP-7623 calldata floor.
	require.Less(t, receipt.GasConsumed, freshGas)
	floor, err := action.FloorDataGas(regA)
	require.NoError(t, err)
	require.Equal(t, floor, receipt.GasConsumed)
	t.Logf("registerPubKey(ML-DSA-44, %d B): fresh=%d gas, idempotent=%d gas", len(pkA), freshGas, receipt.GasConsumed)

	getA, err := bunkernet.PackRegistryCall("getPubKey", keyA)
	require.NoError(t, err)
	out, _ = readEVMContract(t, sm, g, height, relayer, bunkernet.AddrCipherRegistry, getA, nil)
	vals, err := bunkernet.RegistryABI.Methods["getPubKey"].Outputs.Unpack(out)
	require.NoError(t, err)
	require.Equal(t, mldsaID, vals[0].(uint16))
	require.Equal(t, pkA, vals[1].([]byte))

	probe := [32]byte{0x42}
	_, probeSig, err := mldsaDesc.Sign(seedA, probe)
	require.NoError(t, err)
	verifyCall, err := bunkernet.PackRegistryCall("verifyByKeyId", keyA, probe, probeSig)
	require.NoError(t, err)
	out, _ = readEVMContract(t, sm, g, height, relayer, bunkernet.AddrCipherRegistry, verifyCall, nil)
	require.Equal(t, byte(1), out[31])
	badProbe := bytes.Clone(probeSig)
	badProbe[7] ^= 0x80
	verifyBad, err := bunkernet.PackRegistryCall("verifyByKeyId", keyA, probe, badProbe)
	require.NoError(t, err)
	out, _ = readEVMContract(t, sm, g, height, relayer, bunkernet.AddrCipherRegistry, verifyBad, nil)
	require.Equal(t, byte(0), out[31])
	verifyUnknown, err := bunkernet.PackRegistryCall("verifyByKeyId", bunkernet.PubKeyID(mldsaID, pkA[1:]), probe, probeSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, bunkernet.AddrCipherRegistry, nil, verifyUnknown, nil)
	require.Equal(t, reverted, receipt.Status)

	// 2. Factory keyId mode: counterfactual address, unregistered-key rejection, and cheaper creation than inline.
	factoryAddr := deployEVMContract(t, sm, g, height, supplier, account.FactoryBytecode, nil)
	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x24}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)
	slhPK := slhKey.PublicKey().Bytes()
	slhPKHash := crypto.Keccak256Hash(slhPK)
	userSalt := crypto.Keccak256Hash([]byte("keyid-wallet-0"))

	unregistered := bunkernet.PubKeyID(mldsaID, bytes.Repeat([]byte{7}, len(pkA)))
	badCreate, err := account.PackFactoryCreateAccountWithKeyID(unregistered, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, factoryAddr, nil, badCreate, nil)
	require.Equal(t, reverted, receipt.Status)
	require.Contains(t, receipt.ExecutionRevertMsg(), "unregistered keyId")

	predicted, err := account.ComputeCreate2AddressWithKeyID(factoryAddr, keyA, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)
	inlinePredicted, err := account.ComputeCreate2Address(factoryAddr, mldsaID, pkA, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)
	require.NotEqual(t, inlinePredicted, predicted, "keyId and inline salts are domain-separated")
	computeCall, err := account.PackFactoryComputeAddressWithKeyID(keyA, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)
	out, _ = readEVMContract(t, sm, g, height, relayer, factoryAddr, computeCall, nil)
	onchainPredicted, err := account.UnpackFactoryAddress("computeAddressWithKeyId", out)
	require.NoError(t, err)
	require.Equal(t, predicted, onchainPredicted)

	createCall, err := account.PackFactoryCreateAccountWithKeyID(keyA, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, relayer, factoryAddr, nil, createCall, nil)
	require.Equal(t, success, receipt.Status)
	keyIDCreateGas := receipt.GasConsumed
	acct, err := account.UnpackFactoryAddress("createAccountWithKeyId", out)
	require.NoError(t, err)
	require.Equal(t, predicted, acct)

	inlineCreate, err := account.PackFactoryCreateAccount(mldsaID, pkA, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, factoryAddr, nil, inlineCreate, nil)
	require.Equal(t, success, receipt.Status)
	t.Logf("createAccountWithKeyId=%d gas vs inline createAccount=%d gas (ML-DSA-44 %d B key)", keyIDCreateGas, receipt.GasConsumed, len(pkA))
	require.Less(t, keyIDCreateGas, receipt.GasConsumed)

	viewKey := func(method string) []byte {
		call, err := account.PackAccountView(method)
		require.NoError(t, err)
		o, _ := readEVMContract(t, sm, g, height, relayer, acct, call, nil)
		return o
	}
	gotKey, err := account.UnpackBytes32Output("activeKeyId", viewKey("activeKeyId"))
	require.NoError(t, err)
	require.Equal(t, [32]byte(keyA), gotKey)
	gotSID, err := account.UnpackUint16Output("activeSchemeId", viewKey("activeSchemeId"))
	require.NoError(t, err)
	require.Equal(t, mldsaID, gotSID)
	gotPK, err := account.UnpackBytesOutput("activePubKey", viewKey("activePubKey"))
	require.NoError(t, err)
	require.Empty(t, gotPK)

	reinit, err := account.PackAccountInitializeWithKeyID(keyA, 0, [32]byte{})
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, reinit, nil)
	require.Equal(t, reverted, receipt.Status)

	// 3. executeWithCipher in keyId mode: the transaction carries only the compact signature.
	fundEVMAddress(t, sm, acct, unit.ConvertIotxToRau(20))
	three := unit.ConvertIotxToRau(3)
	dig, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acct, recipient, three, nil, 0, 0)
	require.NoError(t, err)
	_, sig, err := mldsaDesc.Sign(seedA, dig)
	require.NoError(t, err)
	forged := bytes.Clone(sig)
	forged[100] ^= 0x01
	forgedCall, err := account.PackExecuteWithCipher(recipient, three, nil, 0, forged)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, forgedCall, nil)
	require.Equal(t, reverted, receipt.Status)
	execCall, err := account.PackExecuteWithCipher(recipient, three, nil, 0, sig)
	require.NoError(t, err)
	require.Less(t, len(execCall), len(sig)+256)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, execCall, nil)
	require.Equal(t, success, receipt.Status)
	t.Logf("keyId-mode executeWithCipher=%d gas", receipt.GasConsumed)
	require.Equal(t, 0, three.Cmp(readBalance(t, sm, recipient)))
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, execCall, nil)
	require.Equal(t, reverted, receipt.Status, "nonce replay must fail")

	// 4. ERC-1271 under the cached key.
	orderHash := crypto.Keccak256Hash([]byte("keyid-order"))
	ercDig := account.ERC1271Digest(bunkernet.BunkerNetEVMChainID, acct, orderHash)
	_, ercSig, err := mldsaDesc.Sign(seedA, ercDig)
	require.NoError(t, err)
	isValid, err := account.PackIsValidSignature(orderHash, ercSig)
	require.NoError(t, err)
	out, _ = readEVMContract(t, sm, g, height, relayer, acct, isValid, nil)
	magic, err := account.UnpackBytes4Output("isValidSignature", out)
	require.NoError(t, err)
	require.Equal(t, account.ERC1271MagicValue, magic)

	// 5. rotateCipherToKeyId (recovery-signed) to a second cached ML-DSA key.
	seedB := []byte("keyid-cache-mldsa44-seed-B")
	pkB, err := mldsaDesc.PublicKey(seedB)
	require.NoError(t, err)
	keyB := bunkernet.PubKeyID(mldsaID, pkB)
	rotDig := account.RotateKeyIDDigest(bunkernet.BunkerNetEVMChainID, acct, 1, keyB, 0)
	getRot, err := account.PackGetRotateKeyIDDigest(keyB, 1, 0)
	require.NoError(t, err)
	out, _ = readEVMContract(t, sm, g, height, relayer, acct, getRot, nil)
	require.Equal(t, rotDig[:], out)
	rotSig, err := slhKey.SignDeterministic(nil, rotDig[:])
	require.NoError(t, err)
	rotCall, err := account.PackRotateCipherToKeyID(keyB, 0, slhPK, rotSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, rotCall, nil)
	require.Equal(t, reverted, receipt.Status, "rotation to an unregistered keyId must revert")
	regB, err := bunkernet.PackRegistryCall("registerPubKey", mldsaID, pkB)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, bunkernet.AddrCipherRegistry, nil, regB, nil)
	require.Equal(t, success, receipt.Status)
	wrongRotSig := bytes.Clone(rotSig)
	wrongRotSig[0] ^= 1
	wrongRot, err := account.PackRotateCipherToKeyID(keyB, 0, slhPK, wrongRotSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, wrongRot, nil)
	require.Equal(t, reverted, receipt.Status)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, rotCall, nil)
	require.Equal(t, success, receipt.Status)
	gotKey, err = account.UnpackBytes32Output("activeKeyId", viewKey("activeKeyId"))
	require.NoError(t, err)
	require.Equal(t, [32]byte(keyB), gotKey)

	dig2, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acct, recipient, three, nil, 2, 0)
	require.NoError(t, err)
	_, oldSig, err := mldsaDesc.Sign(seedA, dig2)
	require.NoError(t, err)
	oldCall, err := account.PackExecuteWithCipher(recipient, three, nil, 0, oldSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, oldCall, nil)
	require.Equal(t, reverted, receipt.Status, "rotated-out key must no longer authorize")
	_, newSig, err := mldsaDesc.Sign(seedB, dig2)
	require.NoError(t, err)
	newCall, err := account.PackExecuteWithCipher(recipient, three, nil, 0, newSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, newCall, nil)
	require.Equal(t, success, receipt.Status)

	// 6. rotateCipher back to an inline key clears keyId mode.
	abcSecret := []byte("keyid-cache-abc-secret")
	abcPK := account.ABCPublicKey(abcSecret)
	inlineRotDig := account.RotateDigest(bunkernet.BunkerNetEVMChainID, acct, 3, abcID, abcPK, 0)
	inlineRotSig, err := slhKey.SignDeterministic(nil, inlineRotDig[:])
	require.NoError(t, err)
	inlineRot, err := account.PackRotateCipher(abcID, abcPK, 0, slhPK, inlineRotSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, inlineRot, nil)
	require.Equal(t, success, receipt.Status)
	gotKey, err = account.UnpackBytes32Output("activeKeyId", viewKey("activeKeyId"))
	require.NoError(t, err)
	require.Equal(t, [32]byte{}, gotKey)
	gotPK, err = account.UnpackBytesOutput("activePubKey", viewKey("activePubKey"))
	require.NoError(t, err)
	require.Equal(t, abcPK, gotPK)
	dig4, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acct, recipient, three, nil, 4, 0)
	require.NoError(t, err)
	abcCall, err := account.PackExecuteWithCipher(recipient, three, nil, 0, account.ABCSign(abcSecret, dig4))
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acct, nil, abcCall, nil)
	require.Equal(t, success, receipt.Status)
	require.Equal(t, 0, unit.ConvertIotxToRau(9).Cmp(readBalance(t, sm, recipient)))
}
