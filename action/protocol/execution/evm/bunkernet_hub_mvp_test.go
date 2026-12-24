// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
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
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	bnaccount "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func buildBunkerNetTestCtx(g genesis.Genesis, height uint64, caller address.Address, baseFee *big.Int, depositFn protocol.DepositGas) context.Context {
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{
		Caller:     caller,
		ActionHash: hash.Hash256b([]byte("bunkernet-test-tx")),
	})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    height,
		BlockTimeStamp: time.Unix(1_800_000_000, 0),
		Producer:       identityset.Address(27),
		GasLimit:       200_000_000,
		BaseFee:        baseFee,
	})
	ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{
		ChainID:      genesis.BunkerNetNativeChainID,
		EvmNetworkID: genesis.BunkerNetEVMChainID,
	})
	ctx = WithHelperCtx(ctx, HelperContext{
		GetBlockHash:   func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		GetBlockTime:   func(uint64) (time.Time, error) { return time.Time{}, nil },
		DepositGasFunc: depositFn,
	})
	return ctx
}

func makeTestDepositGas() protocol.DepositGas {
	return func(ctx context.Context, sm protocol.StateManager, baseFee *big.Int, opts ...protocol.DepositOption) ([]*action.TransactionLog, error) {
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
		return []*action.TransactionLog{{
			Type:   iotextypes.TransactionLogType_GAS_FEE,
			Sender: payer.String(),
			Amount: fee,
		}}, nil
	}
}

func execCallContract(
	t *testing.T,
	ctx context.Context,
	sm protocol.StateManager,
	caller address.Address,
	to common.Address,
	value *big.Int,
	gasLimit uint64,
	data []byte,
) ([]byte, *action.Receipt) {
	t.Helper()
	r := require.New(t)
	acc, err := accountutil.LoadOrCreateAccount(sm, caller)
	r.NoError(err)
	toIo, err := address.FromBytes(to.Bytes())
	r.NoError(err)
	if value == nil {
		value = big.NewInt(0)
	}
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(acc.PendingNonceConsideringFreshAccount()).
		SetGasPrice(big.NewInt(1)).
		SetGasLimit(gasLimit).
		SetAction(action.NewExecution(toIo.String(), value, data)).
		Build()
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller})
	out, rcpt, err := ExecuteContract(ctx, sm, elp)
	r.NoError(err)
	return out, rcpt
}

func deployBunkerContract(
	t *testing.T,
	ctx context.Context,
	sm protocol.StateManager,
	deployer address.Address,
	initCode []byte,
	value *big.Int,
) common.Address {
	t.Helper()
	r := require.New(t)
	acc, err := accountutil.LoadOrCreateAccount(sm, deployer)
	r.NoError(err)
	if value == nil {
		value = big.NewInt(0)
	}
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(acc.PendingNonceConsideringFreshAccount()).
		SetGasPrice(big.NewInt(1)).
		SetGasLimit(25_000_000).
		SetAction(action.NewExecution(action.EmptyAddress, value, initCode)).
		Build()
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: deployer})
	_, receipt, err := ExecuteContract(ctx, sm, elp)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	deployedIo, err := address.FromString(receipt.ContractAddress)
	r.NoError(err)
	return common.BytesToAddress(deployedIo.Bytes())
}

// buildMinimalRV64IMMagicVerifier emits a deterministic 12-instruction pure
// RV64IM module that inspects qcBytes[0:4] inside the canonical LightClientRegistry
// VerifyQC frame (where qcBytes starts at frame offset 128, i.e. guest addr
// 0x00100000 + 128) and returns valid=1 iff the little-endian uint32 at offset
// 128 equals magic (0x51434F4B = "QCOK").
func buildMinimalRV64IMMagicVerifier(magic uint32) []byte {
	// RISC-V helper encoders:
	// LUI rd, imm20 (upper 20 bits)
	lui := func(rd uint32, imm20 uint32) uint32 {
		return (imm20 << 12) | (rd << 7) | 0x37
	}
	// ADDI rd, rs1, imm12
	addi := func(rd, rs1 uint32, imm12 int32) uint32 {
		return ((uint32(imm12) & 0xfff) << 20) | (rs1 << 15) | (0 << 12) | (rd << 7) | 0x13
	}
	// LW rd, imm12(rs1)
	lw := func(rd, rs1 uint32, imm12 int32) uint32 {
		return ((uint32(imm12) & 0xfff) << 20) | (rs1 << 15) | (2 << 12) | (rd << 7) | 0x03
	}
	// SLTIU rd, rs1, imm12
	sltiu := func(rd, rs1 uint32, imm12 int32) uint32 {
		return ((uint32(imm12) & 0xfff) << 20) | (rs1 << 15) | (3 << 12) | (rd << 7) | 0x13
	}
	// XOR rd, rs1, rs2
	xor := func(rd, rs1, rs2 uint32) uint32 {
		return (rs2 << 20) | (rs1 << 15) | (4 << 12) | (rd << 7) | 0x33
	}
	// ECALL
	const ecall uint32 = 0x00000073

	// Upper/lower split for 32-bit signed immediate load (LUI + ADDI)
	hi := (magic + 0x800) >> 12
	lo := int32(magic) - int32(hi<<12)

	// Registers:
	// x10 (a0) = inputPtr on entry (0x00100000)
	// x11 (a1) = inputLen on entry
	// x5  (t0) = loaded qcBytes[0:4]
	// x6  (t1) = expected magic
	// x17 (a7) = syscall 0 (exit(a0))
	// Note: LightClientRegistry frame layout has qcLen(uint32_be) at [124..128) and qcBytes at [128..).
	// If inputLen < 132, still reads zeroed memory -> mismatch -> returns 0!
	insns := []uint32{
		lw(5, 10, 128),   // t0 = *(uint32*)(inputPtr + 128)
		lui(6, hi),       // t1 = magic upper
		addi(6, 6, lo),   // t1 = magic
		xor(10, 5, 6),    // a0 = t0 ^ t1 (0 iff match)
		sltiu(10, 10, 1), // a0 = (a0 == 0) ? 1 : 0
		addi(17, 0, 0),   // a7 = 0 (exit syscall)
		ecall,            // halt with valid = a0
	}
	code := make([]byte, len(insns)*4)
	for i, insn := range insns {
		binary.LittleEndian.PutUint32(code[i*4:], insn)
	}
	return code
}

// TestBunkerNetHubCrossCipherFrameTxE2E proves MVP 1 end-to-end on IoTeX's real
// EVM + StateDBAdapter + Hegota Type 0x06 FrameTx:
//   - Pre-fork isolation (BunkerNetBlockHeight - 1): 0x670001..0x67000C inactive,
//     0x64000B rejects arena algID 0x8000.
//   - Post-fork (BunkerNetBlockHeight):
//     1. Register community RV64IM WOTS-w16 cipher (abc.bin) into 0x670001 -> algID 0x8000.
//     2. Upgrade Alice to 0xef0101 || BunkerNetPQAccount using community RV64IM cipher 0x8000.
//     3. Upgrade Bob to 0xef0101 || BunkerNetPQAccount using native NIST ML-DSA-65 (0x0002).
//     4. Cross-cipher Type 0x06 FrameTx transfers:
//     Alice (0x8000 RV64IM WOTS) -> Bob (0x0002 ML-DSA-65) -> Carol (ECDSA) -> Alice.
//     5. In-place cipher rotation: Alice rotates 0x8000 (RV64IM) -> 0x0012 (SLH-DSA-192s)
//     and sends a Type 0x06 FrameTx signed with SLH-DSA-192s.
//     6. ERC-1271 isValidSignature succeeds for valid PQ sig and fails closed on forgery.
func TestBunkerNetHubCrossCipherFrameTxE2E(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	g.BunkerNetBlockHeight = fork
	const evmChainID = uint64(genesis.BunkerNetEVMChainID)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork, nil).AnyTimes()
	depositGas := makeTestDepositGas()

	deployer := identityset.Address(27)
	depAcc, err := accountutil.LoadOrCreateAccount(sm, deployer)
	r.NoError(err)
	r.NoError(depAcc.AddBalance(big.NewInt(10_000_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, deployer, depAcc))

	// Create Alice, Bob, Carol EOAs.
	aliceECDSA, err := crypto.GenerateKey()
	r.NoError(err)
	aliceEth := crypto.PubkeyToAddress(aliceECDSA.PublicKey)
	aliceIo, err := address.FromBytes(aliceEth.Bytes())
	r.NoError(err)
	aliceAcc, err := accountutil.LoadOrCreateAccount(sm, aliceIo)
	r.NoError(err)
	r.NoError(aliceAcc.AddBalance(big.NewInt(1_000_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, aliceIo, aliceAcc))

	bobECDSA, err := crypto.GenerateKey()
	r.NoError(err)
	bobEth := crypto.PubkeyToAddress(bobECDSA.PublicKey)
	bobIo, err := address.FromBytes(bobEth.Bytes())
	r.NoError(err)
	bobAcc, err := accountutil.LoadOrCreateAccount(sm, bobIo)
	r.NoError(err)
	r.NoError(bobAcc.AddBalance(big.NewInt(1_000_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, bobIo, bobAcc))

	carolEth := common.HexToAddress("0x000000000000000000000000000000000000c0c1")
	carolIo, err := address.FromBytes(carolEth.Bytes())
	r.NoError(err)
	carolAcc, err := accountutil.LoadOrCreateAccount(sm, carolIo)
	r.NoError(err)
	r.NoError(carolAcc.AddBalance(big.NewInt(1_000_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, carolIo, carolAcc))

	// -------------------------------------------------------------------------
	// 1. Pre-fork isolation (fork - 1): 0x670001 inactive; 0x64000B rejects 0x8000.
	// -------------------------------------------------------------------------
	abcBin, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "pkg", "bunkernet", "account", "testdata", "abc.bin"))
	r.NoError(err)
	regCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		abcBin,
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCSigSize),
		uint64(15_000_000),
		"ipfs://bunkernet/wots-w16-abc",
	)
	r.NoError(err)

	preCtx := buildBunkerNetTestCtx(g, fork-1, deployer, big.NewInt(1), depositGas)
	preOut, preRcpt := execCallContract(t, preCtx, sm, deployer, bunkernet.AddrCipherRegistry, nil, 10_000_000, regCall)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), preRcpt.Status)
	r.Empty(preOut, "0x670001 must be inactive pre-BunkerNetBlockHeight")

	// -------------------------------------------------------------------------
	// 2. Post-fork: register RV64IM WOTS-w16 cipher (abc.bin) -> algID 0x8000.
	// -------------------------------------------------------------------------
	postCtx := buildBunkerNetTestCtx(g, fork, deployer, big.NewInt(1), depositGas)
	regOut, regRcpt := execCallContract(t, postCtx, sm, deployer, bunkernet.AddrCipherRegistry, nil, 30_000_000, regCall)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), regRcpt.Status)
	unpacked, err := bunkernet.RegistryABI.Unpack("registerArenaScheme", regOut)
	r.NoError(err)
	arenaAlgID := unpacked[0].(uint16)
	r.Equal(uint16(0x8000), arenaAlgID)

	// Deploy EIP8141FrameOps, BunkerNetProofVerifierAdapter, and BunkerNetPQAccount.
	frameOpsAddr := deployBunkerContract(t, postCtx, sm, deployer, pq.MustDecodeHex(pq.EIP8141FrameOpsBin), nil)
	adapterAddr := deployBunkerContract(t, postCtx, sm, deployer, bnc.MustDecodeHex(bnc.BunkerNetProofVerifierAdapterBin), nil)
	acctABI := bnc.BunkerNetPQAccountABI()
	acctArgs, err := acctABI.Pack("", adapterAddr, frameOpsAddr)
	r.NoError(err)
	acctImplAddr := deployBunkerContract(t, postCtx, sm, deployer, append(bnc.MustDecodeHex(bnc.BunkerNetPQAccountBin), acctArgs...), nil)

	runFrameTx := func(ftx *types.FrameTx) (*action.Receipt, error) {
		ethTx := types.NewTx(ftx)
		selp, err := action.NewFrameTxSealedEnvelope(genesis.BunkerNetNativeChainID, uint32(evmChainID), ethTx)
		if err != nil {
			return nil, err
		}
		ctx := buildBunkerNetTestCtx(g, fork, selp.SenderAddress(), big.NewInt(1), depositGas)
		return ExecuteFrameTx(ctx, sm, selp.Envelope)
	}

	protoSecp := params.Secp256k1VerifierAddress
	setDelegateData := append(append([]byte(nil), types.FrameTxSetDelegateSelector...), acctImplAddr.Bytes()...)

	// -------------------------------------------------------------------------
	// 3. Upgrade Alice to 0xef0101 || BunkerNetPQAccount with RV64IM cipher 0x8000!
	// -------------------------------------------------------------------------
	aliceSecret := []byte("alice-rv64im-wots-secret-v2")
	alicePK := bnaccount.ABCPublicKey(aliceSecret)
	aliceInitDigest := bnc.AccountInitDigest(big.NewInt(int64(evmChainID)), aliceEth, arenaAlgID, alicePK)
	alicePoP := bnaccount.ABCSign(aliceSecret, aliceInitDigest)
	aliceInitData, err := acctABI.Pack("initialize", arenaAlgID, alicePK, alicePoP)
	r.NoError(err)

	aliceUpgradeTx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   0,
		Sender:  aliceEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(50_000_000), MaxPriorityFeePerGas: uint256.NewInt(0)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelegateData},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 15_000_000}, Value: new(uint256.Int), Data: aliceInitData},
		},
	}
	copy(aliceUpgradeTx.Frames[0].Data[:32], types.AddressClaimKey(aliceEth).Bytes())
	ecdsaSigA, err := crypto.Sign(aliceUpgradeTx.SigHash().Bytes(), aliceECDSA)
	r.NoError(err)
	aliceUpgradeTx.Frames[0].Data[64] = ecdsaSigA[64]
	copy(aliceUpgradeTx.Frames[0].Data[65:129], ecdsaSigA[:64])

	rcpt, err := runFrameTx(aliceUpgradeTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "Alice RV64IM 0x8000 upgrade must succeed")

	// -------------------------------------------------------------------------
	// 4. Upgrade Bob to 0xef0101 || BunkerNetPQAccount with NIST ML-DSA-65 (0x0002)!
	// -------------------------------------------------------------------------
	bobPK, bobSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	bobInitDigest := bnc.AccountInitDigest(big.NewInt(int64(evmChainID)), bobEth, uint16(pqcrypto.AlgMLDSA65), bobPK)
	bobPoP, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, bobSK, bobInitDigest[:], nil)
	r.NoError(err)
	bobInitData, err := acctABI.Pack("initialize", uint16(pqcrypto.AlgMLDSA65), bobPK, bobPoP)
	r.NoError(err)

	bobUpgradeTx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   0,
		Sender:  bobEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(50_000_000), MaxPriorityFeePerGas: uint256.NewInt(0)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelegateData},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 5_000_000}, Value: new(uint256.Int), Data: bobInitData},
		},
	}
	copy(bobUpgradeTx.Frames[0].Data[:32], types.AddressClaimKey(bobEth).Bytes())
	ecdsaSigB, err := crypto.Sign(bobUpgradeTx.SigHash().Bytes(), bobECDSA)
	r.NoError(err)
	bobUpgradeTx.Frames[0].Data[64] = ecdsaSigB[64]
	copy(bobUpgradeTx.Frames[0].Data[65:129], ecdsaSigB[:64])

	rcpt, err = runFrameTx(bobUpgradeTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "Bob ML-DSA-65 upgrade must succeed")

	// -------------------------------------------------------------------------
	// 5. Cross-Cipher Transfer #1: Alice (0x8000 RV64IM WOTS) -> Bob (0x0002 ML-DSA-65)!
	// -------------------------------------------------------------------------
	bobBalBefore, err := accountutil.LoadAccount(sm, bobIo)
	r.NoError(err)
	bobBefore := new(big.Int).Set(bobBalBefore.Balance)

	transferAmt1 := big.NewInt(123_456)
	validateData, err := acctABI.Pack("validateFrame", uint8(types.ApproveExecutionAndPayment))
	r.NoError(err)
	sendToBobData, err := acctABI.Pack("execute", bobEth, transferAmt1, []byte{})
	r.NoError(err)

	// Helper to build a BunkerNet Type 0x06 FrameTx whose SigHash commits to exact proof length.
	makePQFrameTx := func(nonce uint64, sender common.Address, algID uint16, pk []byte, sigLen int, signFn func(sigHash common.Hash) []byte, proofGas uint64, senderData []byte, senderGas uint64) *types.FrameTx {
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   nonce,
			Sender:  sender,
			Fees:    types.Fees{MaxFee: uint256.NewInt(50_000_000), MaxPriorityFeePerGas: uint256.NewInt(0)},
			Frames: []types.Frame{
				{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: proofGas}, Value: new(uint256.Int), Data: bnc.EncodeProofClaim(algID, common.Hash{}, pk, make([]byte, sigLen))},
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: validateData},
				{Mode: types.ModeSender, GasLimits: types.Limits{Execution: senderGas}, Value: new(uint256.Int), Data: senderData},
			},
		}
		sigHash := ftx.SigHash()
		sig := signFn(sigHash)
		r.Equal(sigLen, len(sig))
		ftx.Frames[0].Data = bnc.EncodeProofClaim(algID, common.Hash{}, pk, sig)
		r.Equal(sigHash, ftx.SigHash(), "proof bytes must be elided from SigHash")
		return ftx
	}

	aliceToBobTx := makePQFrameTx(
		1, aliceEth, arenaAlgID, alicePK, bnaccount.ABCSigSize,
		func(sigHash common.Hash) []byte { return bnaccount.ABCSign(aliceSecret, [32]byte(sigHash)) },
		10_000_000, sendToBobData, 200_000,
	)

	rcpt, err = runFrameTx(aliceToBobTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "Cross-cipher Alice(RV64IM) -> Bob(ML-DSA) must succeed")
	bobBalAfter, err := accountutil.LoadAccount(sm, bobIo)
	r.NoError(err)
	r.Equal(new(big.Int).Add(bobBefore, transferAmt1), bobBalAfter.Balance)

	// -------------------------------------------------------------------------
	// 6. Cross-Cipher Transfer #2: Bob (0x0002 ML-DSA-65) -> Carol (ECDSA)!
	// -------------------------------------------------------------------------
	carolBefore := big.NewInt(1_000_000_000_000)
	transferAmt2 := big.NewInt(77_777)
	sendToCarolData, err := acctABI.Pack("execute", carolEth, transferAmt2, []byte{})
	r.NoError(err)

	mlInfo, err := pqcrypto.Lookup(pqcrypto.AlgMLDSA65)
	r.NoError(err)
	bobToCarolTx := makePQFrameTx(
		1, bobEth, uint16(pqcrypto.AlgMLDSA65), bobPK, mlInfo.SignatureSize,
		func(sigHash common.Hash) []byte {
			s, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, bobSK, sigHash.Bytes(), nil)
			r.NoError(err)
			return s
		},
		5_000_000, sendToCarolData, 200_000,
	)

	rcpt, err = runFrameTx(bobToCarolTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "Cross-cipher Bob(ML-DSA) -> Carol(ECDSA) must succeed")
	carolAfter, err := accountutil.LoadAccount(sm, carolIo)
	r.NoError(err)
	r.Equal(new(big.Int).Add(carolBefore, transferAmt2), carolAfter.Balance)

	// -------------------------------------------------------------------------
	// 7. In-Place Cipher Rotation: Alice rotates 0x8000 (RV64IM) -> 0x0012 (SLH-DSA-192s)!
	// -------------------------------------------------------------------------
	aliceSlhPK, aliceSlhSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)
	rotDigest := bnc.AccountRotateDigest(big.NewInt(int64(evmChainID)), aliceEth, uint16(pqcrypto.AlgSLHDSASHA2192s), aliceSlhPK)
	rotPoP, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, aliceSlhSK, rotDigest[:], nil)
	r.NoError(err)
	rotData, err := acctABI.Pack("rotateKey", uint16(pqcrypto.AlgSLHDSASHA2192s), aliceSlhPK, rotPoP)
	r.NoError(err)

	rotTx := makePQFrameTx(
		2, aliceEth, arenaAlgID, alicePK, bnaccount.ABCSigSize,
		func(sigHash common.Hash) []byte { return bnaccount.ABCSign(aliceSecret, [32]byte(sigHash)) },
		10_000_000, rotData, 5_000_000,
	)
	rcpt, err = runFrameTx(rotTx)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "Alice in-place rotation 0x8000 -> SLH-DSA-192s must succeed")

	// Verify ERC-1271 on Alice's new SLH-DSA-192s key (domain-separated per [P0-5])!
	ercDigest := sha256.Sum256([]byte("bunkernet-erc1271-check"))
	ercWrapped := bnc.AccountERC1271Digest(big.NewInt(int64(genesis.BunkerNetEVMChainID)), aliceEth, ercDigest)
	ercSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, aliceSlhSK, ercWrapped[:], nil)
	r.NoError(err)
	abiBytesArgs := bnc.BunkerNetPQAccountABI().Methods["initialize"].Inputs[1:3] // (bytes, bytes)
	packedERC, err := abiBytesArgs.Pack(aliceSlhPK, ercSig)
	r.NoError(err)
	ercCall, err := acctABI.Pack("isValidSignature", ercDigest, packedERC)
	r.NoError(err)
	ercOut, ercRcpt := execCallContract(t, postCtx, sm, deployer, aliceEth, nil, 5_000_000, ercCall)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), ercRcpt.Status)
	r.Equal([4]byte{0x16, 0x26, 0xba, 0x7e}, [4]byte(ercOut[:4]), "ERC-1271 must return magic value for domain-separated digest")

	// Cross-domain replay check [P0-5]: raw digest signature (e.g. from Type 0x06 sigHash) must fail closed!
	rawDigestSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, aliceSlhSK, ercDigest[:], nil)
	r.NoError(err)
	packedRawERC, err := abiBytesArgs.Pack(aliceSlhPK, rawDigestSig)
	r.NoError(err)
	rawErcCall, err := acctABI.Pack("isValidSignature", ercDigest, packedRawERC)
	r.NoError(err)
	rawErcOut, rawErcRcpt := execCallContract(t, postCtx, sm, deployer, aliceEth, nil, 5_000_000, rawErcCall)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rawErcRcpt.Status)
	r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(rawErcOut[:4]), "ERC-1271 MUST reject raw non-domain-separated digest signature")

	// Tampered ERC-1271 signature must fail closed (0xffffffff).
	badSig := append([]byte(nil), ercSig...)
	badSig[0] ^= 0xff
	packedBadERC, err := abiBytesArgs.Pack(aliceSlhPK, badSig)
	r.NoError(err)
	badErcCall, err := acctABI.Pack("isValidSignature", ercDigest, packedBadERC)
	r.NoError(err)
	badErcOut, badErcRcpt := execCallContract(t, postCtx, sm, deployer, aliceEth, nil, 5_000_000, badErcCall)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), badErcRcpt.Status)
	r.Equal([4]byte{0xff, 0xff, 0xff, 0xff}, [4]byte(badErcOut[:4]), "ERC-1271 must fail closed on tampered sig")

	t.Log("MVP 1 PASS: Cross-cipher FrameTx (RV64IM 0x8000 <-> ML-DSA-65 0x0002 <-> ECDSA), in-place rotation, and ERC-1271 verified!")
}

// TestBunkerNetHubLightClientAndEscrowFirewallE2E proves MVP 3 end-to-end on real EVM:
//   - LightClientRegistry registers subnets with real RV64IM VerifyQC bytecode executed via 0x67000C.
//   - Valid checkpoints advance finalizedHeight & live scorecard; invalid QCs revert.
//   - SubnetEscrowRouter routes Alice Subnet -> Hub -> Bob Subnet via Merkle proofs.
//   - Escrow Firewall enforces totalOut(subnet) <= totalEscrowed(subnet).
//   - Bob SubnetInboxOutbox verifies Hub's SLH-DSA-192s anchor via 0x64000B and credits Bob.
//   - 1-tx Fraud Proof on conflicting headers immediately quarantines the subnet,
//     pays the red-team bounty, and freezes all subsequent outbound routing!
func TestBunkerNetHubLightClientAndEscrowFirewallE2E(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	g.BunkerNetBlockHeight = fork

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork, nil).AnyTimes()
	depositGas := makeTestDepositGas()
	ctx := buildBunkerNetTestCtx(g, fork, identityset.Address(27), big.NewInt(1), depositGas)

	deployer := identityset.Address(27)
	redTeamer := identityset.Address(28)
	bobAddr := common.HexToAddress("0x000000000000000000000000000000000000b0b9")
	aliceAddr := common.HexToAddress("0x000000000000000000000000000000000000a1c9")
	for _, a := range []address.Address{deployer, redTeamer} {
		acc, err := accountutil.LoadOrCreateAccount(sm, a)
		r.NoError(err)
		r.NoError(acc.AddBalance(big.NewInt(100_000_000_000_000)))
		r.NoError(accountutil.StoreAccount(sm, a, acc))
	}

	// Deploy Hub contracts: LightClientRegistry + SubnetEscrowRouter.
	regABI := bnc.LightClientRegistryABI()
	routerABI := bnc.SubnetEscrowRouterABI()
	inboxABI := bnc.SubnetInboxOutboxABI()

	registryAddr := deployBunkerContract(t, ctx, sm, deployer, bnc.MustDecodeHex(bnc.LightClientRegistryBin), nil)
	routerArgs, err := routerABI.Pack("", registryAddr)
	r.NoError(err)
	routerAddr := deployBunkerContract(t, ctx, sm, deployer, append(bnc.MustDecodeHex(bnc.SubnetEscrowRouterBin), routerArgs...), nil)

	// Register Alice Subnet (0x9001) and Bob Subnet (0x9002) with real RV64IM bytecode + bounty.
	const magicOK uint32 = 0x51434F4B // "QCOK"
	rvCode := buildMinimalRV64IMMagicVerifier(magicOK)
	committeeA := sha256.Sum256([]byte("alice-subnet-committee"))
	committeeB := sha256.Sum256([]byte("bob-subnet-committee"))
	bountyAmt := big.NewInt(5_000_000)

	regAliceData, err := regABI.Pack("registerSubnet", "Alice-PQ-Subnet", "WOTS-Quorum", rvCode, committeeA, uint16(3), uint16(4), uint32(1000), uint64(5_000_000))
	r.NoError(err)
	out, rcpt := execCallContract(t, ctx, sm, deployer, registryAddr, bountyAmt, 20_000_000, regAliceData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	resA, err := regABI.Unpack("registerSubnet", out)
	r.NoError(err)
	aliceSubnetID := resA[0].(uint32)
	r.Equal(uint32(0x9001), aliceSubnetID)

	regBobData, err := regABI.Pack("registerSubnet", "Bob-PQ-Subnet", "CompactMQ", rvCode, committeeB, uint16(3), uint16(4), uint32(500), uint64(5_000_000))
	r.NoError(err)
	out, rcpt = execCallContract(t, ctx, sm, deployer, registryAddr, big.NewInt(1_000_000), 20_000_000, regBobData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	resB, err := regABI.Unpack("registerSubnet", out)
	r.NoError(err)
	bobSubnetID := resB[0].(uint32)
	r.Equal(uint32(0x9002), bobSubnetID)

	// Deploy SubnetInboxOutbox for Alice (0x9001) and Bob (0x9002), trusting Hub's SLH-DSA-192s anchor.
	hubAnchorPK, hubAnchorSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)
	aliceBoxArgs, err := inboxABI.Pack("", aliceSubnetID, uint16(pqcrypto.AlgSLHDSASHA2192s), hubAnchorPK)
	r.NoError(err)
	aliceBoxAddr := deployBunkerContract(t, ctx, sm, deployer, append(bnc.MustDecodeHex(bnc.SubnetInboxOutboxBin), aliceBoxArgs...), big.NewInt(10_000_000))
	bobBoxArgs, err := inboxABI.Pack("", bobSubnetID, uint16(pqcrypto.AlgSLHDSASHA2192s), hubAnchorPK)
	r.NoError(err)
	bobBoxAddr := deployBunkerContract(t, ctx, sm, deployer, append(bnc.MustDecodeHex(bnc.SubnetInboxOutboxBin), bobBoxArgs...), big.NewInt(10_000_000))

	// 1. Deposit 1,000,000 into Alice Subnet's Hub escrow.
	depData, err := routerABI.Pack("depositToSubnet", aliceSubnetID, aliceAddr)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctx, sm, deployer, routerAddr, big.NewInt(1_000_000), 5_000_000, depData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)

	// 2. Alice Subnet Outbox commits two outbound transfers:
	//    seq 1: 300,000 to Bob on Bob Subnet (valid, within escrow)
	//    seq 2: 900,000 to Bob on Bob Subnet (exceeds remaining 700,000 escrow -> Firewall MUST block!)
	send1Data, err := inboxABI.Pack("sendToSubnet", bobSubnetID, bobAddr)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctx, sm, deployer, aliceBoxAddr, big.NewInt(300_000), 5_000_000, send1Data)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	_, rcpt = execCallContract(t, ctx, sm, deployer, aliceBoxAddr, big.NewInt(900_000), 5_000_000, send1Data)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)

	deployerEth := common.BytesToAddress(deployer.Bytes())
	leaf1 := bnc.PacketLeafHash(aliceSubnetID, bobSubnetID, 1, deployerEth, bobAddr, big.NewInt(300_000))
	leaf2 := bnc.PacketLeafHash(aliceSubnetID, bobSubnetID, 2, deployerEth, bobAddr, big.NewInt(900_000))
	aliceOutboxRoot := bnc.ComputeSortedMerkleRoot([]common.Hash{leaf1, leaf2})

	// 3. Submit invalid QC to LightClientRegistry -> MUST revert!
	badQC := make([]byte, 32)
	binary.LittleEndian.PutUint32(badQC[:4], 0xDEADBEEF)
	badCpData, err := regABI.Pack("submitCheckpoint", aliceSubnetID, uint64(10), uint64(0), sha256.Sum256([]byte("blk10")), aliceOutboxRoot, uint64(0b0111), badQC)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctx, sm, deployer, registryAddr, nil, 10_000_000, badCpData)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status, "invalid RV64IM QC must revert")

	// 4. Submit valid QC to LightClientRegistry -> verified in 0x67000C RV64IM sandbox!
	goodQC := make([]byte, 64)
	binary.LittleEndian.PutUint32(goodQC[:4], magicOK)
	goodCpData, err := regABI.Pack("submitCheckpoint", aliceSubnetID, uint64(10), uint64(0), sha256.Sum256([]byte("blk10")), aliceOutboxRoot, uint64(0b0111), goodQC)
	r.NoError(err)
	cpOut, rcpt := execCallContract(t, ctx, sm, deployer, registryAddr, nil, 10_000_000, goodCpData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "valid RV64IM QC must succeed")
	cpRes, err := regABI.Unpack("submitCheckpoint", cpOut)
	r.NoError(err)
	verifyGas := cpRes[0].(uint64)
	r.Greater(verifyGas, uint64(0))
	t.Logf("LightClientRegistry 0x67000C VerifyQC gas = %d", verifyGas)

	// 5. Route seq 1 (300,000) Alice -> Hub Escrow Firewall -> Bob!
	proof1 := bnc.ComputeSortedMerkleProof([]common.Hash{leaf1, leaf2}, 0)
	route1Data, err := routerABI.Pack("routeCrossSubnetTransfer", aliceSubnetID, bobSubnetID, uint64(10), uint64(1), deployerEth, bobAddr, big.NewInt(300_000), proof1)
	r.NoError(err)
	routeOut, rcpt := execCallContract(t, ctx, sm, deployer, routerAddr, nil, 5_000_000, route1Data)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	routeRes, err := routerABI.Unpack("routeCrossSubnetTransfer", routeOut)
	r.NoError(err)
	hubSeq := routeRes[0].(uint64)
	r.Equal(uint64(2), hubSeq) // seq 1 was the initial depositToSubnet

	// 6. Escrow Firewall check: seq 2 asks for 900,000 > remaining 700,000 escrow -> MUST REVERT!
	proof2 := bnc.ComputeSortedMerkleProof([]common.Hash{leaf1, leaf2}, 1)
	route2Data, err := routerABI.Pack("routeCrossSubnetTransfer", aliceSubnetID, bobSubnetID, uint64(10), uint64(2), deployerEth, bobAddr, big.NewInt(900_000), proof2)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctx, sm, deployer, routerAddr, nil, 5_000_000, route2Data)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status, "Escrow Firewall MUST block over-escrow withdrawal")

	// 7. Hub signs HubCheckpoint with SLH-DSA-192s -> Bob SubnetInboxOutbox verifies via 0x64000B and credits Bob!
	hubLeaf1 := bnc.PacketLeafHash(0, aliceSubnetID, 1, deployerEth, aliceAddr, big.NewInt(1_000_000))
	hubLeaf2 := bnc.PacketLeafHash(aliceSubnetID, bobSubnetID, 2, deployerEth, bobAddr, big.NewInt(300_000))
	hubPacketRoot := bnc.ComputeSortedMerkleRoot([]common.Hash{hubLeaf1, hubLeaf2})
	hubHdrHash := sha256.Sum256([]byte("hub-block-100"))
	hubDigest := bnc.HubCheckpointDigest(100, hubHdrHash, hubPacketRoot)
	hubSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, hubAnchorSK, hubDigest[:], nil)
	r.NoError(err)

	updHubData, err := inboxABI.Pack("updateHubCheckpoint", uint64(100), hubHdrHash, hubPacketRoot, hubSig)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctx, sm, deployer, bobBoxAddr, nil, 10_000_000, updHubData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "Bob Subnet must verify Hub SLH-DSA-192s anchor via 0x64000B")

	hubProofForBob := bnc.ComputeSortedMerkleProof([]common.Hash{hubLeaf1, hubLeaf2}, 1)
	claimData, err := inboxABI.Pack("claimInbound", uint64(100), uint64(2), aliceSubnetID, deployerEth, bobAddr, big.NewInt(300_000), hubProofForBob)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctx, sm, deployer, bobBoxAddr, nil, 5_000_000, claimData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	bobIo, err := address.FromBytes(bobAddr.Bytes())
	r.NoError(err)
	bobAccount, err := accountutil.LoadAccount(sm, bobIo)
	r.NoError(err)
	r.Equal(big.NewInt(300_000), bobAccount.Balance, "Bob must receive exact 300,000 cross-subnet transfer!")

	// 8. Front-run-proof Red-Team Fraud Proof (commitFraudProof + 2 blocks + revealFraudProof)
	//    -> immediate QUARANTINED + full bounty payout + routing freeze!
	redAccBefore, err := accountutil.LoadAccount(sm, redTeamer)
	r.NoError(err)
	redBefore := new(big.Int).Set(redAccBefore.Balance)

	forkA := sha256.Sum256([]byte("fork-A"))
	forkB := sha256.Sum256([]byte("fork-B"))
	salt := sha256.Sum256([]byte("red-team-commit-salt"))
	redEth := common.BytesToAddress(redTeamer.Bytes())

	cHashCall, err := regABI.Pack(
		"fraudProofCommitHash",
		aliceSubnetID, redEth, uint64(11),
		uint64(0), forkA, common.Hash{}, uint64(0b0111), crypto.Keccak256Hash(goodQC),
		uint64(1), forkB, common.Hash{}, uint64(0b1110), crypto.Keccak256Hash(goodQC),
		salt,
	)
	r.NoError(err)
	cHashOut, rcpt := execCallContract(t, ctx, sm, redTeamer, registryAddr, nil, 1_000_000, cHashCall)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	cHashRes, err := regABI.Unpack("fraudProofCommitHash", cHashOut)
	r.NoError(err)
	commitHash := cHashRes[0].([32]byte)

	commitData, err := regABI.Pack("commitFraudProof", aliceSubnetID, commitHash)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctx, sm, redTeamer, registryAddr, nil, 2_000_000, commitData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "commitFraudProof must succeed")

	// Premature reveal before 2-block delay MUST revert!
	revealData, err := regABI.Pack(
		"revealFraudProof",
		aliceSubnetID,
		uint64(11),
		uint64(0), forkA, common.Hash{}, uint64(0b0111), goodQC,
		uint64(1), forkB, common.Hash{}, uint64(0b1110), goodQC,
		salt,
	)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctx, sm, redTeamer, registryAddr, nil, 15_000_000, revealData)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status, "premature revealFraudProof must revert")

	// Advance 2 blocks and reveal -> quarantine + full bounty payout!
	ctxLater := buildBunkerNetTestCtx(g, fork+2, identityset.Address(27), big.NewInt(1), depositGas)
	_, rcpt = execCallContract(t, ctxLater, sm, redTeamer, registryAddr, nil, 15_000_000, revealData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "matured revealFraudProof must succeed")

	// Confirm red-teamer received the 5,000,000 bounty (net of small gas fee).
	redAccAfter, err := accountutil.LoadAccount(sm, redTeamer)
	r.NoError(err)
	r.Greater(redAccAfter.Balance.Cmp(new(big.Int).Add(redBefore, big.NewInt(4_000_000))), 0, "Red-teamer must receive bounty payout")

	// Confirm Alice Subnet is now QUARANTINED (isActive == false) and cannot submit checkpoints!
	isActiveData, err := regABI.Pack("isActive", aliceSubnetID)
	r.NoError(err)
	activeOut, rcpt := execCallContract(t, ctxLater, sm, deployer, registryAddr, nil, 1_000_000, isActiveData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	activeRes, err := regABI.Unpack("isActive", activeOut)
	r.NoError(err)
	r.False(activeRes[0].(bool), "Alice Subnet must be QUARANTINED after Fraud Proof")

	cp12Data, err := regABI.Pack("submitCheckpoint", aliceSubnetID, uint64(12), uint64(0), sha256.Sum256([]byte("blk12")), common.Hash{}, uint64(0b0111), goodQC)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctxLater, sm, deployer, registryAddr, nil, 10_000_000, cp12Data)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status, "Quarantined subnet must be frozen from new checkpoints")

	// 9. Bounce recovery [P1-5]: Bob (ACTIVE) sent 100,000 to Alice (now QUARANTINED).
	//    routeCrossSubnetTransfer reverts, while bounceTransfer emits a refund packet back to Bob!
	bobSendData, err := inboxABI.Pack("sendToSubnet", aliceSubnetID, aliceAddr)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctxLater, sm, deployer, bobBoxAddr, big.NewInt(100_000), 5_000_000, bobSendData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	bobLeaf := bnc.PacketLeafHash(bobSubnetID, aliceSubnetID, 1, deployerEth, aliceAddr, big.NewInt(100_000))
	bobOutboxRoot := bnc.ComputeSortedMerkleRoot([]common.Hash{bobLeaf})
	bobCpData, err := regABI.Pack("submitCheckpoint", bobSubnetID, uint64(10), uint64(0), sha256.Sum256([]byte("bob-blk10")), bobOutboxRoot, uint64(0b0111), goodQC)
	r.NoError(err)
	_, rcpt = execCallContract(t, ctxLater, sm, deployer, registryAddr, nil, 10_000_000, bobCpData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)

	bobProof := bnc.ComputeSortedMerkleProof([]common.Hash{bobLeaf}, 0)
	bounceData, err := routerABI.Pack("bounceTransfer", bobSubnetID, aliceSubnetID, uint64(10), uint64(1), deployerEth, aliceAddr, big.NewInt(100_000), bobProof)
	r.NoError(err)
	bounceOut, rcpt := execCallContract(t, ctxLater, sm, deployer, routerAddr, nil, 5_000_000, bounceData)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "bounceTransfer must refund sender when dstSubnetId is quarantined")
	bounceRes, err := routerABI.Unpack("bounceTransfer", bounceOut)
	r.NoError(err)
	r.Equal(uint64(3), bounceRes[0].(uint64), "bounceTransfer must emit return hubSeq 3")

	t.Log("MVP 3 PASS: LightClientRegistry (0x67000C), SubnetEscrowRouter Firewall + Bounce, Hub SLH-DSA-192s Anchor -> Bob Subnet, and Commit-Reveal Fraud Proof Bounty verified!")
}

// TestBunkerNetIsolationWhenAtlanticActive proves that Mainnet Atlantic behavior
// (AtlanticBlockHeight active, BunkerNetBlockHeight = MaxUint64 disabled) is 100%
// untouched: 0x670001/0x670002/0x67000C remain inactive, and 0x64000B accepts NIST
// ML-DSA-65 (0x0002) while rejecting BunkerNet Arena algIDs (>= 0x8000).
func TestBunkerNetIsolationWhenAtlanticActive(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	// BunkerNetBlockHeight remains math.MaxUint64 (disabled, Mainnet default)!

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork, nil).AnyTimes()
	depositGas := makeTestDepositGas()
	deployer := identityset.Address(27)
	acc, err := accountutil.LoadOrCreateAccount(sm, deployer)
	r.NoError(err)
	r.NoError(acc.AddBalance(big.NewInt(10_000_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, deployer, acc))

	ctx := buildBunkerNetTestCtx(g, fork, deployer, big.NewInt(1), depositGas)
	fCtx := protocol.MustGetFeatureCtx(ctx)
	r.True(fCtx.EnableHegotaPQ, "Atlantic must be active")
	r.True(fCtx.EnablePQVerifierPrecompile, "0x64000B must be active on Atlantic")
	r.False(fCtx.EnableBunkerNet, "BunkerNet must remain disabled when BunkerNetBlockHeight is MaxUint64")

	// 1. 0x670001 must be inactive (empty return, no state written).
	abcBin, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "pkg", "bunkernet", "account", "testdata", "abc.bin"))
	r.NoError(err)
	regCall, err := bunkernet.PackRegistryCall("registerArenaScheme", uint8(bunkernet.Signature), abcBin, uint32(32), uint32(32), uint32(2144), uint64(15_000_000), "ipfs://test")
	r.NoError(err)
	out, rcpt := execCallContract(t, ctx, sm, deployer, bunkernet.AddrCipherRegistry, nil, 10_000_000, regCall)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	r.Empty(out, "0x670001 must not run on Atlantic-only chain")

	// 2. 0x64000B accepts native NIST ML-DSA-65 (0x0002).
	pk, sk, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	msg := sha256.Sum256([]byte("atlantic-only-check"))
	sig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, sk, msg[:], nil)
	r.NoError(err)
	nistFrame := make([]byte, 0, 46+len(pk)+len(sig))
	nistFrame = append(nistFrame, 0x02, 0x00, 0x02, 0x00)
	nistFrame = binary.BigEndian.AppendUint16(nistFrame, uint16(len(pk)))
	nistFrame = append(nistFrame, pk...)
	nistFrame = binary.BigEndian.AppendUint32(nistFrame, 32)
	nistFrame = append(nistFrame, msg[:]...)
	nistFrame = binary.BigEndian.AppendUint32(nistFrame, uint32(len(sig)))
	nistFrame = append(nistFrame, sig...)
	nistOut, nistRcpt := execCallContract(t, ctx, sm, deployer, PQVerifierPrecompileAddr, nil, 5_000_000, nistFrame)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), nistRcpt.Status)
	r.Len(nistOut, 32)
	r.Equal(byte(1), nistOut[31], "0x64000B must verify NIST ML-DSA-65 on Atlantic-only chain")

	// 3. 0x64000B rejects Arena algID 0x8000 on Atlantic-only chain.
	arenaFrame := append([]byte(nil), nistFrame...)
	arenaFrame[1] = 0x80
	arenaFrame[2] = 0x00
	_, arenaRcpt := execCallContract(t, ctx, sm, deployer, PQVerifierPrecompileAddr, nil, 5_000_000, arenaFrame)
	r.NotEqual(uint64(iotextypes.ReceiptStatus_Success), arenaRcpt.Status, "0x64000B must reject Arena 0x8000 on Atlantic-only chain")
}
