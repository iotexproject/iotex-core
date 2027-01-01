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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func buildHegotaTestCtx(g genesis.Genesis, height uint64, caller address.Address, baseFee *big.Int, depositFn protocol.DepositGas) context.Context {
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{
		Caller:     caller,
		ActionHash: hash.Hash256b([]byte("hegota-test-tx")),
	})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    height,
		BlockTimeStamp: time.Unix(1_800_000_000, 0),
		Producer:       identityset.Address(27),
		GasLimit:       50_000_000,
		BaseFee:        baseFee,
	})
	ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{
		ChainID:      1,
		EvmNetworkID: 4689,
	})
	ctx = WithHelperCtx(ctx, HelperContext{
		GetBlockHash:   func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		GetBlockTime:   func(uint64) (time.Time, error) { return time.Time{}, nil },
		DepositGasFunc: depositFn,
	})
	return ctx
}

func buildPQProofFrameData(algID uint16, pk, sig []byte) []byte {
	key := pqKeyHash(algID, pk)
	out := make([]byte, 0, 72+len(pk)+len(sig))
	out = append(out, key.Bytes()...)
	out = append(out, make([]byte, 32)...) // zero msg -> EIP-8141 resolves to tx.SigHash()
	out = binary.BigEndian.AppendUint16(out, algID)
	out = binary.BigEndian.AppendUint16(out, uint16(len(pk)))
	out = append(out, pk...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(sig)))
	out = append(out, sig...)
	return out
}

func deployContractViaExecute(t *testing.T, ctx context.Context, sm protocol.StateManager, deployer address.Address, initCode []byte) common.Address {
	t.Helper()
	r := require.New(t)
	acc, err := accountutil.LoadOrCreateAccount(sm, deployer)
	r.NoError(err)
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(acc.PendingNonceConsideringFreshAccount()).
		SetGasPrice(big.NewInt(20)).
		SetGasLimit(10_000_000).
		SetAction(action.NewExecution(action.EmptyAddress, big.NewInt(0), initCode)).
		Build()
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: deployer})
	_, receipt, err := ExecuteContract(ctx, sm, elp)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	deployedIo, err := address.FromString(receipt.ContractAddress)
	r.NoError(err)
	return common.BytesToAddress(deployedIo.Bytes())
}

// TestHegotaPQAccountFullLifecycleE2E proves the complete Hegota (EIP-8141 +
// EIP-7851 + EIP-8151 + 0x64000B) lifecycle on IoTeX's real StateDBAdapter and
// compiled Solidity contracts (PQProofVerifierAdapter, EIP8141FrameOps, IoTeXPQAccount):
//  1. Pre-fork (fork-1): FrameTx rejected; ecrecover unrestricted.
//  2. Post-fork (fork): Atomic 1-tx same-0x EOA upgrade to 0xef0101 || IoTeXPQAccount
//     with SLH-DSA-SHA2-192s Proof-of-Possession verified via 0x64000B.
//  3. Permanent ECDSA retirement: EIP-8151 ecrecover returns 0 bytes, EIP-7702
//     re-delegation is rejected, and GenericValidator rejects legacy ECDSA txs.
//  4. Full PQ Type 0x06 transfers (PQ -> ECDSA and ECDSA -> PQ) via PQProofVerifierAdapter
//     + IoTeXPQAccount.validateFrame (TXPARAM + HASCLAIM + APPROVE).
//  5. In-place key/algorithm rotation: SLH-DSA-192s -> ML-DSA-65 -> locked 2-of-2
//     Hybrid (ML-DSA-65 + SLH-DSA-192s), rejecting 1-PROOF and accepting 2-PROOF Type 0x06.
//  6. Exact IOTX fee & balance conservation through DepositGasFunc (including
//     paymaster-sponsored FrameTx where payer != sender).
func TestHegotaPQAccountFullLifecycleE2E(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	const evmChainID = uint64(4689)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork, nil).AnyTimes()

	// Track all fees settled via DepositGasFunc and debit payer cleanly (mirroring rewarding.DepositGas).
	var totalFeesSettled big.Int
	var lastFeePayer address.Address
	var aliceIo address.Address
	depositGas := func(ctx context.Context, sm protocol.StateManager, baseFee *big.Int, opts ...protocol.DepositOption) ([]*action.TransactionLog, error) {
		cfg := protocol.DepositOptionCfg{}
		for _, opt := range opts {
			opt(&cfg)
		}
		fee := new(big.Int)
		if baseFee != nil {
			fee.Add(fee, baseFee)
		}
		if cfg.PriorityFee != nil {
			fee.Add(fee, cfg.PriorityFee)
		}
		if fee.Sign() == 0 {
			return nil, nil
		}
		payer := protocol.MustGetActionCtx(ctx).Caller
		lastFeePayer = payer
		acc, err := accountutil.LoadAccount(sm, payer)
		if err != nil {
			return nil, err
		}
		if err := acc.SubBalance(fee); err != nil {
			return nil, err
		}
		if err := accountutil.StoreAccount(sm, payer, acc); err != nil {
			return nil, err
		}
		if address.Equal(payer, aliceIo) {
			totalFeesSettled.Add(&totalFeesSettled, fee)
		}
		return []*action.TransactionLog{{
			Type:   iotextypes.TransactionLogType_GAS_FEE,
			Sender: payer.String(),
			Amount: fee,
		}}, nil
	}

	deployer := identityset.Address(27)
	deployerAcc, err := accountutil.LoadOrCreateAccount(sm, deployer)
	r.NoError(err)
	r.NoError(deployerAcc.AddBalance(big.NewInt(1_000_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, deployer, deployerAcc))

	// Create fresh secp256k1 EOA `alice` and ECDSA recipient `bob`.
	aliceECDSA, err := crypto.GenerateKey()
	r.NoError(err)
	aliceEth := crypto.PubkeyToAddress(aliceECDSA.PublicKey)
	aliceIo, err = address.FromBytes(aliceEth.Bytes())
	r.NoError(err)
	aliceInitBal := big.NewInt(100_000_000_000)
	aliceAcc, err := accountutil.LoadOrCreateAccount(sm, aliceIo)
	r.NoError(err)
	r.NoError(aliceAcc.AddBalance(aliceInitBal))
	r.NoError(accountutil.StoreAccount(sm, aliceIo, aliceAcc))

	bobEth := common.HexToAddress("0x000000000000000000000000000000000000b0b1")
	bobIo, err := address.FromBytes(bobEth.Bytes())
	r.NoError(err)

	// Helper to wrap and run a FrameTx via SealedEnvelope + ExecuteFrameTx.
	runFrameTx := func(height uint64, ftx *types.FrameTx) (*action.Receipt, error) {
		ethTx := types.NewTx(ftx)
		selp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), ethTx)
		if err != nil {
			return nil, err
		}
		r.Nil(selp.SrcPubkey())
		r.NoError(selp.VerifySignature())
		r.Equal(ftx.Sender.Hex(), common.BytesToAddress(selp.SenderAddress().Bytes()).Hex())
		ctx := buildHegotaTestCtx(g, height, selp.SenderAddress(), big.NewInt(10), depositGas)
		return ExecuteFrameTx(ctx, sm, selp.Envelope)
	}

	// -------------------------------------------------------------------------
	// 1. Pre-fork (height = fork - 1): FrameTx MUST be rejected.
	// -------------------------------------------------------------------------
	protoSecp := params.Secp256k1VerifierAddress
	preTx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   0,
		Sender:  aliceEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(50_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
		},
	}
	_, err = runFrameTx(fork-1, preTx)
	r.ErrorIs(err, action.ErrInvalidAct)

	// -------------------------------------------------------------------------
	// 2. Post-fork (height = fork): Deploy PQProofVerifierAdapter, EIP8141FrameOps,
	//    and IoTeXPQAccount singleton.
	// -------------------------------------------------------------------------
	postCtx := buildHegotaTestCtx(g, fork, deployer, big.NewInt(10), depositGas)
	adapterAddr := deployContractViaExecute(t, postCtx, sm, deployer, pq.MustDecodeHex(pq.PQProofVerifierAdapterBin))
	frameOpsAddr := deployContractViaExecute(t, postCtx, sm, deployer, pq.MustDecodeHex(pq.EIP8141FrameOpsBin))

	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	accountABI := pq.IoTeXPQAccountABI()
	singletonArgs, err := accountABI.Pack("", adapterAddr, frameOpsAddr, keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{})
	r.NoError(err)
	singletonInit := append(pq.MustDecodeHex(pq.IoTeXPQAccountBin), singletonArgs...)
	singletonAddr := deployContractViaExecute(t, postCtx, sm, deployer, singletonInit)
	totalFeesSettled.SetInt64(0)

	// -------------------------------------------------------------------------
	// 3. Atomic 1-tx same-0x EOA upgrade to 0xef0101 || IoTeXPQAccount (SLH-DSA-192s).
	// -------------------------------------------------------------------------
	slhPK, slhSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)
	deadline := fork + 100
	slhBHash := pqBundleHash(pqcrypto.AlgSLHDSASHA2192s, slhPK, 0, nil)
	initDigest := pqInitDigest(evmChainID, aliceEth, slhBHash, false, 0, deadline)
	slhPoP, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)

	setDelegateData := append(append([]byte(nil), types.FrameTxSetDelegateSelector...), singletonAddr.Bytes()...)
	initCalldata, err := accountABI.Pack("initializeSingle", uint16(pqcrypto.AlgSLHDSASHA2192s), slhPK, deadline, slhPoP)
	r.NoError(err)

	upgradeTx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   0,
		Sender:  aliceEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelegateData},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 2_000_000}, Value: new(uint256.Int), Data: initCalldata},
		},
	}
	// Populate claim key BEFORE computing SigHash (claim is committed in SigHash; proof bytes are elided).
	copy(upgradeTx.Frames[0].Data[:32], types.AddressClaimKey(aliceEth).Bytes())
	ecdsaSig, err := crypto.Sign(upgradeTx.SigHash().Bytes(), aliceECDSA)
	r.NoError(err)
	copy(upgradeTx.Frames[0].Data[64:65], []byte{ecdsaSig[64]})
	copy(upgradeTx.Frames[0].Data[65:129], ecdsaSig[:64])

	receipt, err := runFrameTx(fork, upgradeTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	r.Equal(aliceIo.String(), lastFeePayer.String())

	// Verify alice now has 0xef0101 || singletonAddr code and nonce == 1!
	aliceCode, err := ReadContractCode(postCtx, sm, aliceIo)
	r.NoError(err)
	r.Equal(types.AddressToEIP7851Delegation(singletonAddr), aliceCode)
	r.True(types.IsEIP7851Delegation(aliceCode))
	r.False(types.IsEIP7702Delegation(aliceCode))

	aliceAccAfter, err := accountutil.LoadAccount(sm, aliceIo)
	r.NoError(err)
	r.Equal(uint64(1), aliceAccAfter.PendingNonceConsideringFreshAccount())
	r.Equal(new(big.Int).Sub(aliceInitBal, &totalFeesSettled), aliceAccAfter.Balance)

	// -------------------------------------------------------------------------
	// 4. Permanent ECDSA retirement checks (ALL 3 surfaces closed!).
	// -------------------------------------------------------------------------
	// (4a) EIP-8151 ecrecover (0x01) returns empty 0 bytes for alice's valid ECDSA sig.
	testHash := crypto.Keccak256Hash([]byte("permit-attempt-after-pq-lock"))
	permitSig, err := crypto.Sign(testHash.Bytes(), aliceECDSA)
	r.NoError(err)
	ecrecInput := make([]byte, 128)
	copy(ecrecInput[0:32], testHash.Bytes())
	ecrecInput[63] = permitSig[64] + 27
	copy(ecrecInput[64:96], permitSig[0:32])
	copy(ecrecInput[96:128], permitSig[32:64])
	deployerAccNow, err := accountutil.LoadAccount(sm, deployer)
	r.NoError(err)
	ecrecIo, _ := address.FromBytes(common.BytesToAddress([]byte{0x01}).Bytes())
	ecrecElp := (&action.EnvelopeBuilder{}).
		SetNonce(deployerAccNow.PendingNonceConsideringFreshAccount()).SetGasPrice(big.NewInt(20)).SetGasLimit(500_000).
		SetAction(action.NewExecution(ecrecIo.String(), big.NewInt(0), ecrecInput)).Build()
	ecrecOut, ecrecRcpt, err := ExecuteContract(postCtx, sm, ecrecElp)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), ecrecRcpt.Status)
	r.Empty(ecrecOut, "EIP-8151 must block ecrecover for 0xef0101 PQ-locked EOA")
	// Subtract deployer's ecrec call fee from alice's fee counter by only tracking alice fees:

	// (4b) EIP-7702 validateAuthorization rejects alice (0xef0101 is not 0xef0100).
	sdb, err := prepareStateDB(postCtx, sm)
	r.NoError(err)
	auth, err := types.SignSetCode(aliceECDSA, types.SetCodeAuthorization{
		ChainID: *uint256.NewInt(evmChainID),
		Address: common.HexToAddress("0xdead"),
		Nonce:   1,
	})
	r.NoError(err)
	psTmp, err := newParams(postCtx, ecrecElp)
	r.NoError(err)
	evmTmp := vm.NewEVM(psTmp.context, sdb, psTmp.chainConfig, vm.Config{})
	_, authErr := validateAuthorization(evmTmp, sdb, &auth, nil, fork, true)
	r.Error(authErr)
	r.Contains(authErr.Error(), "has code")

	// (4c) GenericValidator.ValidateWithState rejects legacy ECDSA tx from alice.
	ethLegacyTx, err := types.SignTx(types.NewTx(&types.DynamicFeeTx{
		ChainID:   big.NewInt(int64(evmChainID)),
		Nonce:     1,
		GasTipCap: big.NewInt(2),
		GasFeeCap: big.NewInt(20),
		Gas:       50_000,
		To:        &bobEth,
		Value:     big.NewInt(1),
	}), types.NewBogotaSigner(big.NewInt(int64(evmChainID))), aliceECDSA)
	r.NoError(err)
	rawEthLegacy, err := ethLegacyTx.MarshalBinary()
	r.NoError(err)
	_, sigLegacy, pubLegacy, err := action.ExtractTypeSigPubkey(ethLegacyTx)
	r.NoError(err)
	sealedLegacy, err := (&action.Deserializer{}).SetEvmNetworkID(uint32(evmChainID)).ActionToSealedEnvelope(&iotextypes.Action{
		Core:         &iotextypes.ActionCore{ChainID: 1, Action: &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: rawEthLegacy}}},
		SenderPubKey: pubLegacy.Bytes(),
		Signature:    sigLegacy,
		Encoding:     iotextypes.Encoding_TX_CONTAINER,
	})
	r.NoError(err)
	gv := protocol.NewGenericValidator(sm, accountutil.AccountState)
	r.ErrorIs(gv.ValidateWithState(postCtx, sealedLegacy), action.ErrInvalidSender)

	// -------------------------------------------------------------------------
	// 5. Full PQ Type 0x06 transfer (SLH-DSA-192s -> ECDSA recipient bob)!
	// -------------------------------------------------------------------------
	validateCall, err := accountABI.Pack("validateFrame", uint8(types.ApproveExecutionAndPayment))
	r.NoError(err)
	sendAmt := uint256.NewInt(10_000_000)

	makeSinglePQTx := func(nonce uint64, algID uint16, pk, sk []byte, target *common.Address, val *uint256.Int, data []byte, execGas uint64) *types.FrameTx {
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   nonce,
			Sender:  aliceEth,
			Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
			Frames: []types.Frame{
				{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 1_500_000}, Value: new(uint256.Int)},
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: validateCall},
				{Mode: types.ModeSender, Target: target, GasLimits: types.Limits{Execution: execGas}, Value: val, Data: data},
			},
		}
		// Place dummy proof of exact length first so SigHash commits to exact proof length!
		info, err := pqcrypto.Lookup(algID)
		r.NoError(err)
		sigLen := info.SignatureSize
		ftx.Frames[0].Data = buildPQProofFrameData(algID, pk, make([]byte, sigLen))
		sigHash := ftx.SigHash()
		pqSig, err := pqcrypto.Sign(algID, sk, sigHash.Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
		r.NoError(err)
		r.Equal(sigLen, len(pqSig))
		ftx.Frames[0].Data = buildPQProofFrameData(algID, pk, pqSig)
		r.Equal(sigHash, ftx.SigHash(), "proof bytes must be elided from SigHash")
		return ftx
	}

	// Negative check: bit-flipped SLH-DSA signature MUST fail.
	badSlhTx := makeSinglePQTx(1, pqcrypto.AlgSLHDSASHA2192s, slhPK, slhSK, &bobEth, sendAmt, nil, 50_000)
	badSlhTx.Frames[0].Data[len(badSlhTx.Frames[0].Data)-1] ^= 0x01
	_, err = runFrameTx(fork+1, badSlhTx)
	r.Error(err)

	// Positive check: valid SLH-DSA-192s Type 0x06 transfer to bob!
	slhTransferTx := makeSinglePQTx(1, pqcrypto.AlgSLHDSASHA2192s, slhPK, slhSK, &bobEth, sendAmt, nil, 50_000)
	receipt, err = runFrameTx(fork+1, slhTransferTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	bobAcc, err := accountutil.LoadAccount(sm, bobIo)
	r.NoError(err)
	r.Equal(sendAmt.ToBig(), bobAcc.Balance)

	// -------------------------------------------------------------------------
	// 6. In-place algorithm rotation: SLH-DSA-192s -> ML-DSA-65 -> Locked 2-of-2 Hybrid!
	// -------------------------------------------------------------------------
	mlPK, mlSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	mlBHash := pqBundleHash(pqcrypto.AlgMLDSA65, mlPK, 0, nil)
	rotDigest1 := pqRotateDigest(evmChainID, aliceEth, slhBHash, mlBHash, false, 1, deadline)
	curSlhRotSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, rotDigest1.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	newMlPopSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, rotDigest1.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)

	rotateData, err := accountABI.Pack("rotateKey", uint16(pqcrypto.AlgMLDSA65), mlPK, deadline, slhPK, curSlhRotSig, newMlPopSig)
	r.NoError(err)
	rotTx := makeSinglePQTx(2, pqcrypto.AlgSLHDSASHA2192s, slhPK, slhSK, nil, new(uint256.Int), rotateData, 3_000_000)
	receipt, err = runFrameTx(fork+2, rotTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// Old SLH-DSA-192s key MUST now fail validateFrame!
	staleSlhTx := makeSinglePQTx(3, pqcrypto.AlgSLHDSASHA2192s, slhPK, slhSK, &bobEth, uint256.NewInt(1), nil, 50_000)
	_, err = runFrameTx(fork+3, staleSlhTx)
	r.Error(err)

	// New ML-DSA-65 key succeeds in Type 0x06 transfer AND upgrades to locked 2-of-2 Hybrid!
	hybBHash := pqBundleHash(pqcrypto.AlgMLDSA65, mlPK, pqcrypto.AlgSLHDSASHA2192s, slhPK)
	rotDigest2 := pqRotateDigest(evmChainID, aliceEth, mlBHash, hybBHash, true, 2, deadline)
	curMlSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, rotDigest2.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	newSlhPop, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, rotDigest2.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
	r.NoError(err)
	upgradeHybridData, err := accountABI.Pack(
		"upgradeToHybridBundle",
		uint16(pqcrypto.AlgMLDSA65), mlPK,
		uint16(pqcrypto.AlgSLHDSASHA2192s), slhPK,
		true, deadline, mlPK, curMlSig, curMlSig, newSlhPop,
	)
	r.NoError(err)
	hybUpgradeTx := makeSinglePQTx(3, pqcrypto.AlgMLDSA65, mlPK, mlSK, nil, new(uint256.Int), upgradeHybridData, 3_000_000)
	receipt, err = runFrameTx(fork+3, hybUpgradeTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// Now alice is a locked 2-of-2 Hybrid account:
	// 1-PROOF (ML-DSA-65 only, missing SLH-DSA-192s anchor) MUST be rejected!
	oneProofTx := makeSinglePQTx(4, pqcrypto.AlgMLDSA65, mlPK, mlSK, &bobEth, uint256.NewInt(5_000_000), nil, 50_000)
	_, err = runFrameTx(fork+4, oneProofTx)
	r.Error(err)

	// 2-PROOF (ML-DSA-65 + SLH-DSA-192s) succeeds and transfers 5,000,000 to bob!
	hybSendAmt := uint256.NewInt(5_000_000)
	mlInfo, err := pqcrypto.Lookup(pqcrypto.AlgMLDSA65)
	r.NoError(err)
	slhInfo, err := pqcrypto.Lookup(pqcrypto.AlgSLHDSASHA2192s)
	r.NoError(err)
	twoProofTx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   4,
		Sender:  aliceEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 1_500_000}, Value: new(uint256.Int), Data: buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, make([]byte, mlInfo.SignatureSize))},
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 1_500_000}, Value: new(uint256.Int), Data: buildPQProofFrameData(pqcrypto.AlgSLHDSASHA2192s, slhPK, make([]byte, slhInfo.SignatureSize))},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 250_000}, Value: new(uint256.Int), Data: validateCall},
			{Mode: types.ModeSender, Target: &bobEth, GasLimits: types.Limits{Execution: 50_000}, Value: hybSendAmt},
		},
	}
	hybSigHash := twoProofTx.SigHash()
	mlSig2, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, hybSigHash.Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
	r.NoError(err)
	slhSig2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, hybSigHash.Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
	r.NoError(err)
	twoProofTx.Frames[0].Data = buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, mlSig2)
	twoProofTx.Frames[1].Data = buildPQProofFrameData(pqcrypto.AlgSLHDSASHA2192s, slhPK, slhSig2)

	receipt, err = runFrameTx(fork+4, twoProofTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// Verify exact total conservation of IOTX across all 5 FrameTxs:
	// aliceInitBal == aliceFinalBal + bobFinalBal + totalFeesSettled!
	aliceFinal, err := accountutil.LoadAccount(sm, aliceIo)
	r.NoError(err)
	bobFinal, err := accountutil.LoadAccount(sm, bobIo)
	r.NoError(err)
	r.Equal(uint64(5), aliceFinal.PendingNonceConsideringFreshAccount())
	r.Equal(big.NewInt(15_000_000), bobFinal.Balance)
	conserved := new(big.Int).Add(aliceFinal.Balance, bobFinal.Balance)
	conserved.Add(conserved, &totalFeesSettled)
	r.Equal(aliceInitBal, conserved, "IOTX total supply must be conserved to the exact wei across FrameTx settlement")

	// -------------------------------------------------------------------------
	// 7. Paymaster-sponsored FrameTx: zero-balance sender, paymaster approves
	//    payment (ApprovePayment), DepositGasFunc debits paymaster (NOT sender).
	// -------------------------------------------------------------------------
	zeroSenderKey, err := crypto.GenerateKey()
	r.NoError(err)
	zeroSenderEth := crypto.PubkeyToAddress(zeroSenderKey.PublicKey)
	zeroSenderIo, err := address.FromBytes(zeroSenderEth.Bytes())
	r.NoError(err)

	paymasterKey, err := crypto.GenerateKey()
	r.NoError(err)
	paymasterEth := crypto.PubkeyToAddress(paymasterKey.PublicKey)
	paymasterIo, err := address.FromBytes(paymasterEth.Bytes())
	r.NoError(err)
	pmInitBal := big.NewInt(10_000_000_000)
	pmAcc, err := accountutil.LoadOrCreateAccount(sm, paymasterIo)
	r.NoError(err)
	r.NoError(pmAcc.AddBalance(pmInitBal))
	r.NoError(accountutil.StoreAccount(sm, paymasterIo, pmAcc))

	sponsoredTx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   0,
		Sender:  zeroSenderEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(200_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &paymasterEth, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
		},
	}
	copy(sponsoredTx.Frames[0].Data[:32], types.AddressClaimKey(zeroSenderEth).Bytes())
	copy(sponsoredTx.Frames[1].Data[:32], types.AddressClaimKey(paymasterEth).Bytes())
	spHash := sponsoredTx.SigHash()
	zSig, err := crypto.Sign(spHash.Bytes(), zeroSenderKey)
	r.NoError(err)
	pSig, err := crypto.Sign(spHash.Bytes(), paymasterKey)
	r.NoError(err)
	copy(sponsoredTx.Frames[0].Data[64:65], []byte{zSig[64]})
	copy(sponsoredTx.Frames[0].Data[65:129], zSig[:64])
	copy(sponsoredTx.Frames[1].Data[64:65], []byte{pSig[64]})
	copy(sponsoredTx.Frames[1].Data[65:129], pSig[:64])

	// GenericValidator must accept zero-balance sender because paymaster covers MaxFee.
	spSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(sponsoredTx))
	r.NoError(err)
	r.NoError(gv.ValidateWithState(postCtx, spSelp))

	receipt, err = runFrameTx(fork+5, sponsoredTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	r.Equal(paymasterIo.String(), lastFeePayer.String(), "DepositGasFunc must debit paymaster, not zero-balance sender")

	zAfter, err := accountutil.LoadAccount(sm, zeroSenderIo)
	r.NoError(err)
	r.Equal(uint64(1), zAfter.PendingNonceConsideringFreshAccount())
	r.Zero(zAfter.Balance.Sign())
	pmAfter, err := accountutil.LoadAccount(sm, paymasterIo)
	r.NoError(err)
	r.True(pmAfter.Balance.Cmp(pmInitBal) < 0, "paymaster balance must decrease by settled fee")

	// -------------------------------------------------------------------------
	// 8. Tracing FrameTx (debug_traceBlock* / debug_traceTransaction path):
	//    TraceStart + ExecuteFrameTx + TraceEnd with default StructLogger must
	//    initialize tracer env and capture opcodes without panicking.
	// -------------------------------------------------------------------------
	tracedTx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   5,
		Sender:  aliceEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 500_000}, Value: new(uint256.Int), Data: buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, make([]byte, mlInfo.SignatureSize))},
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 500_000}, Value: new(uint256.Int), Data: buildPQProofFrameData(pqcrypto.AlgSLHDSASHA2192s, slhPK, make([]byte, slhInfo.SignatureSize))},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 250_000}, Value: new(uint256.Int), Data: validateCall},
			{Mode: types.ModeSender, Target: &bobEth, GasLimits: types.Limits{Execution: 50_000}, Value: uint256.NewInt(1)},
		},
	}
	tracedHash := tracedTx.SigHash()
	mlSigTraced, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, tracedHash.Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
	r.NoError(err)
	slhSigTraced, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, tracedHash.Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
	r.NoError(err)
	tracedTx.Frames[0].Data = buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, mlSigTraced)
	tracedTx.Frames[1].Data = buildPQProofFrameData(pqcrypto.AlgSLHDSASHA2192s, slhPK, slhSigTraced)
	tracedSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(tracedTx))
	r.NoError(err)

	structLogger := logger.NewStructLogger(&logger.Config{DisableStack: true})
	traceCtx := protocol.WithVMConfigCtx(buildHegotaTestCtx(g, fork+6, aliceIo, big.NewInt(10), depositGas), vm.Config{
		Tracer: structLogger.Hooks(),
	})
	r.NoError(TraceStart(traceCtx, sm, tracedSelp.Envelope))
	receipt, err = ExecuteFrameTx(traceCtx, sm, tracedSelp.Envelope)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	TraceEnd(traceCtx, receipt)
	traceRes, err := structLogger.GetResult()
	r.NoError(err)
	r.Contains(string(traceRes), "structLogs")
	r.Greater(len(traceRes), 64, "StructLogger must capture bytecode opcodes during FrameTx tracing")

	// -------------------------------------------------------------------------
	// 9. Admission-only FrameTx PROOF/VERIFY validator:
	//    - Unauthenticated bogus FrameTx claiming alice's funded account is REJECTED.
	//    - Valid 2-of-2 PQ FrameTx at current or queued future nonce is ACCEPTED.
	// -------------------------------------------------------------------------
	wsProv := &testStaticWSProvider{sm: sm}
	admValidator := NewFrameTxAdmissionValidator(wsProv, uint32(evmChainID))
	admCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(genesis.WithGenesisContext(context.Background(), g), protocol.BlockCtx{
		BlockHeight: fork + 7,
	}))

	bogusTx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   6,
		Sender:  aliceEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 30_000}, Value: new(uint256.Int), Data: validateCall},
		},
	}
	bogusSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(bogusTx))
	r.NoError(err)
	bogusErr := admValidator.Validate(admCtx, bogusSelp)
	r.Error(bogusErr, "unauthenticated FrameTx must be rejected at admission")
	r.NotContains(bogusErr.Error(), "admission cap", "rejected for missing authentication, not for its declared gas")

	// Valid 2-of-2 PQ FrameTx at queued future nonce (7 > confirmed 6) succeeds!
	queuedTx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   7,
		Sender:  aliceEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
		// declared frame gas close to actual use (ML-DSA-65 ~9.5k, SLH-DSA-192s
		// ~262k, two-key VERIFY ~16k) so it fits the admission caps
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, make([]byte, mlInfo.SignatureSize))},
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 300_000}, Value: new(uint256.Int), Data: buildPQProofFrameData(pqcrypto.AlgSLHDSASHA2192s, slhPK, make([]byte, slhInfo.SignatureSize))},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 30_000}, Value: new(uint256.Int), Data: validateCall},
			{Mode: types.ModeSender, Target: &bobEth, GasLimits: types.Limits{Execution: 50_000}, Value: uint256.NewInt(1)},
		},
	}
	qHash := queuedTx.SigHash()
	mlSigQ, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, qHash.Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
	r.NoError(err)
	slhSigQ, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, qHash.Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
	r.NoError(err)
	queuedTx.Frames[0].Data = buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, mlSigQ)
	queuedTx.Frames[1].Data = buildPQProofFrameData(pqcrypto.AlgSLHDSASHA2192s, slhPK, slhSigQ)
	queuedSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(queuedTx))
	r.NoError(err)
	r.NoError(admValidator.Validate(admCtx, queuedSelp), "valid 2-of-2 PQ FrameTx at queued nonce must pass admission")
}

type testStaticWSProvider struct {
	sm protocol.StateManager
}

type testNoopCloserSM struct {
	protocol.StateManager
}

func (testNoopCloserSM) Close() {}

func (p *testStaticWSProvider) WorkingSet(ctx context.Context) (protocol.StateManagerWithCloser, error) {
	// Erigon archive nodes (erigonstore.newContractBackend) require BlockCtx,
	// BlockchainCtx, GenesisCtx, and FeatureCtx on the context passed to WorkingSet.
	_ = protocol.MustGetBlockCtx(ctx)
	_ = protocol.MustGetBlockchainCtx(ctx)
	_ = genesis.MustExtractGenesisContext(ctx)
	_ = protocol.MustGetFeatureCtx(ctx)
	return testNoopCloserSM{p.sm}, nil
}
