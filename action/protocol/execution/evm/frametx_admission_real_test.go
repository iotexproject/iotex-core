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
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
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
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type mockWorkingSetProvider struct {
	sm protocol.StateManager
}

type noopCloserSM struct {
	protocol.StateManager
}

func (noopCloserSM) Close() {}

func (p mockWorkingSetProvider) WorkingSet(context.Context) (protocol.StateManagerWithCloser, error) {
	return noopCloserSM{p.sm}, nil
}

// TestRealFrameTxAdmissionValidator exercises the real NewFrameTxAdmissionValidator
// (no stub evaluator) across Must-fix #5, P2-10, and P2-11:
//   - queued future nonce gap >= 2 without SetNonce panic
//   - real tip timestamp wired into FrameTxExpiryVerifier (future passes, past fails)
//   - real GetBlockHash wired into BLOCKHASH opcode inside VERIFY
//   - 5M prefix execution gas cap
//   - ReadAccounts reporting for cross-contract SLOAD
//   - ExecuteFrameTx populating Payer and per-frame FrameReceipts on partial failure
func TestRealFrameTxAdmissionValidatorAndFrameReceipts(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	const evmChainID = uint64(4689)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork, nil).AnyTimes()

	eoaKey, err := crypto.GenerateKey()
	r.NoError(err)
	eoaEth := crypto.PubkeyToAddress(eoaKey.PublicKey)
	eoaIo, err := address.FromBytes(eoaEth.Bytes())
	r.NoError(err)
	eoaAcc, err := accountutil.LoadOrCreateAccount(sm, eoaIo)
	r.NoError(err)
	r.NoError(eoaAcc.AddBalance(big.NewInt(100_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, eoaIo, eoaAcc))

	// Deploy FrameTxExpiryVerifier at its canonical address, plus a BLOCKHASH
	// checking verifier and an oracle contract for cross-contract SLOAD tracking.
	tipTime := time.Unix(1_800_000_000, 0)
	prevHash := hash.Hash256b([]byte("real-block-hash-at-fork-minus-1"))
	blockHashes := map[uint64]hash.Hash256{
		fork - 1: prevHash,
	}

	setupCtx := genesis.WithGenesisContext(context.Background(), g)
	setupCtx = protocol.WithBlockCtx(setupCtx, protocol.BlockCtx{
		BlockHeight:    fork,
		BlockTimeStamp: tipTime,
		Producer:       identityset.Address(1),
		GasLimit:       50_000_000,
	})
	setupCtx = protocol.WithBlockchainCtx(setupCtx, protocol.BlockchainCtx{EvmNetworkID: uint32(evmChainID)})
	setupCtx = protocol.WithActionCtx(setupCtx, protocol.ActionCtx{Caller: eoaIo, ActionHash: hash.Hash256{0x01}})
	setupCtx = WithHelperCtx(setupCtx, HelperContext{
		GetBlockHash: func(h uint64) (hash.Hash256, error) { return blockHashes[h], nil },
	})
	setupCtx = protocol.WithFeatureCtx(setupCtx)

	expiryAddr, err := address.FromBytes(params.FrameTxExpiryVerifier.Bytes())
	r.NoError(err)
	r.NoError(DeploySystemContracts(setupCtx, sm, []address.Address{expiryAddr}, [][]byte{params.FrameTxExpiryVerifierCode}))

	// Deploy smart account that checks BLOCKHASH(fork-1) == prevHash AND reads
	// canonical PQAlgRegistry (0x64000c) slot 0, plus an unassociated third-party
	// oracle contract (0x9091) to verify P1-2 entity-scoped read enforcement.
	registryIo, err := address.FromBytes(pqAlgRegistryAddress.Bytes())
	r.NoError(err)
	oracleEth := common.HexToAddress("0x0000000000000000000000000000000000009091")
	oracleIo, err := address.FromBytes(oracleEth.Bytes())
	r.NoError(err)
	smartEth := common.HexToAddress("0x0000000000000000000000000000000000009092")
	smartIo, err := address.FromBytes(smartEth.Bytes())
	r.NoError(err)
	badOracleSmartEth := common.HexToAddress("0x0000000000000000000000000000000000009093")
	badOracleSmartIo, err := address.FromBytes(badOracleSmartEth.Bytes())
	r.NoError(err)
	for _, ioA := range []address.Address{smartIo, badOracleSmartIo} {
		acc, lerr := accountutil.LoadOrCreateAccount(sm, ioA)
		r.NoError(lerr)
		r.NoError(acc.AddBalance(big.NewInt(100_000_000_000)))
		r.NoError(accountutil.StoreAccount(sm, ioA, acc))
	}

	// registry/oracle bytecode: PUSH0, SLOAD, POP, STOP
	slotReadCode := []byte{byte(vm.PUSH0), byte(vm.SLOAD), byte(vm.POP), byte(vm.STOP)}
	buildVerifyWithStaticCall := func(callee common.Address) []byte {
		var code []byte
		code = append(code,
			byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0),
			byte(vm.PUSH20),
		)
		code = append(code, callee.Bytes()...)
		code = append(code,
			byte(vm.PUSH2), 0x75, 0x30, byte(vm.STATICCALL), byte(vm.POP),
			byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
		)
		return code
	}
	r.NoError(DeploySystemContracts(
		setupCtx,
		sm,
		[]address.Address{registryIo, oracleIo, smartIo, badOracleSmartIo},
		[][]byte{slotReadCode, slotReadCode, buildVerifyWithStaticCall(pqAlgRegistryAddress), buildVerifyWithStaticCall(oracleEth)},
	))

	// Construct the REAL NewFrameTxAdmissionValidator wired with real tipTime & GetBlockHash!
	val := NewFrameTxAdmissionValidator(
		mockWorkingSetProvider{sm: sm},
		uint32(evmChainID),
		WithAdmissionBlockInfo(
			func() time.Time { return tipTime },
			func(h uint64) (hash.Hash256, error) { return blockHashes[h], nil },
		),
	)
	rse := val.(interface {
		EvaluateFrameTxWithReads(context.Context, *action.SealedEnvelope) (address.Address, *big.Int, []address.Address, error)
	})

	admitCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), g),
		protocol.BlockCtx{BlockHeight: fork}, // BlockTimeStamp intentionally zero so validator reads real tipTime!
	))

	signEOAFrameTx := func(nonce uint64, extraFrames ...types.Frame) *action.SealedEnvelope {
		secpV := params.Secp256k1VerifierAddress
		frames := []types.Frame{
			{Mode: types.ModeProof, Target: &secpV, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
		}
		frames = append(frames, extraFrames...)
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   nonce,
			Sender:  eoaEth,
			Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
			Frames:  frames,
		}
		copy(ftx.Frames[0].Data[:32], types.AddressClaimKey(eoaEth).Bytes())
		sig, err := crypto.Sign(ftx.SigHash().Bytes(), eoaKey)
		r.NoError(err)
		ftx.Frames[0].Data[64] = sig[64]
		copy(ftx.Frames[0].Data[65:129], sig[:64])
		selp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(ftx))
		r.NoError(err)
		return selp
	}

	// A real signed EOA prefix includes native PROOF and fast VERIFY work.
	// The dependency reports the PROOF declaration and the VERIFY receipt,
	// so the metered charge covers both while refunding unused VERIFY gas.
	metered := val.(interface {
		ValidateWithGas(context.Context, *action.SealedEnvelope) (uint64, error)
	})
	proofAndVerifyGas, err := metered.ValidateWithGas(admitCtx, signEOAFrameTx(0))
	r.NoError(err)
	r.Greater(proofAndVerifyGas, uint64(20_000))
	r.Less(proofAndVerifyGas, uint64(70_000))

	// 1. Queued future nonce gap >= 2 (state nonce is 0, tx nonce is 5!) must pass WITHOUT panicking!
	r.NotPanics(func() {
		payer, maxCost, _, err := rse.EvaluateFrameTxWithReads(admitCtx, signEOAFrameTx(5))
		r.NoError(err)
		r.True(address.Equal(eoaIo, payer))
		r.Positive(maxCost.Sign())
	})

	// 2. Real tip timestamp + FrameTxExpiryVerifier:
	//    Post-Wake consensus block interval is 2.5 s (even when g.BlockInterval is 10 s),
	//    so a FrameTx expiring 6 s after tip passes admission while past expiry fails.
	expAddr := params.FrameTxExpiryVerifier
	makeExpiryFrame := func(ts uint64) types.Frame {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], ts)
		return types.Frame{
			Mode:      types.ModeVerify,
			Target:    &expAddr,
			GasLimits: types.Limits{Execution: 50_000},
			Value:     new(uint256.Int),
			Data:      b[:],
		}
	}
	r.NoError(val.Validate(admitCtx, signEOAFrameTx(0, makeExpiryFrame(uint64(tipTime.Unix()+100)))))
	r.Error(val.Validate(admitCtx, signEOAFrameTx(0, makeExpiryFrame(uint64(tipTime.Unix()-100)))))

	// With legacy g.BlockInterval = 10s and Wake active at fork, admission checks
	// FrameTxExpiryVerifier against tip + 2 * consensusInterval = tip + 5s (2.5s
	// block interval + 2.5s late-block headroom): tip + 3s MUST be rejected for
	// insufficient headroom while tip + 6s MUST pass.
	gMainnetInterval := g
	gMainnetInterval.BlockInterval = 10 * time.Second
	gMainnetInterval.WakeBlockHeight = 1
	admitCtxMainnet := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), gMainnetInterval),
		protocol.BlockCtx{BlockHeight: fork},
	))
	r.Error(val.Validate(admitCtxMainnet, signEOAFrameTx(0, makeExpiryFrame(uint64(tipTime.Unix()+3)))),
		"FrameTx expiring 3s after tip must be rejected for insufficient late-block headroom (tip + 2*2.5s = tip + 5s)")
	r.NoError(val.Validate(admitCtxMainnet, signEOAFrameTx(0, makeExpiryFrame(uint64(tipTime.Unix()+6)))),
		"FrameTx expiring 6s after tip must pass FrameTxExpiryVerifier admission post-Wake")

	// 3. Real GetBlockHash + allowed PQAlgRegistry (0x64000c) ReadAccounts tracking,
	//    while unassociated third-party oracle reads are rejected (P1-2).
	smartTx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1, // deployed via DeploySystemContracts -> nonce 1
		Sender:  smartEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
		},
	})
	smartSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), smartTx)
	r.NoError(err)
	payer, _, reads, err := rse.EvaluateFrameTxWithReads(admitCtx, smartSelp)
	r.NoError(err, "real BLOCKHASH(fork-1) + PQAlgRegistry read must pass admission VERIFY")
	r.True(address.Equal(smartIo, payer))
	foundRegistry := false
	for _, a := range reads {
		if address.Equal(a, registryIo) {
			foundRegistry = true
			break
		}
	}
	r.True(foundRegistry, "ReadAccounts must include canonical PQAlgRegistry (0x64000c) read by VERIFY")

	badOracleTx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  badOracleSmartEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
		},
	})
	badOracleSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), badOracleTx)
	r.NoError(err)
	err = val.Validate(admitCtx, badOracleSelp)
	r.Error(err)
	r.ErrorContains(err, "unassociated account")

	// 4. 5M prefix gas cap enforced by real admission validator.
	overCapTx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  smartEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: _maxFrameTxAdmissionVerifyGas + 1}, Value: new(uint256.Int)},
		},
	})
	overCapSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), overCapTx)
	r.NoError(err)
	r.Error(val.Validate(admitCtx, overCapSelp))

	// 4b. Oversized scrypt precompile (0x8002) call inside a sender VERIFY frame
	//     that otherwise calls APPROVE(3) MUST be rejected specifically by
	//     installScryptGuard (errScryptOverBudget), not merely missing APPROVE!
	scryptInput, err := _scryptArguments.Pack([]byte("pw"), []byte("salt"), uint64(1<<22), uint32(8), uint32(1), uint32(32), uint32(0))
	r.NoError(err)
	scryptCallerEth := common.HexToAddress("0x0000000000000000000000000000000000009094")
	scryptCallerIo, err := address.FromBytes(scryptCallerEth.Bytes())
	r.NoError(err)
	scryptAcc, err := accountutil.LoadOrCreateAccount(sm, scryptCallerIo)
	r.NoError(err)
	r.NoError(scryptAcc.AddBalance(big.NewInt(100_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, scryptCallerIo, scryptAcc))
	// Copy CALLDATA to memory[0..calldatasize], STATICCALL(gas, 0x8002, 0, calldatasize, 0, 0), POP, APPROVE(3).
	var scryptCallerCode []byte
	scryptCallerCode = append(scryptCallerCode,
		byte(vm.CALLDATASIZE), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.CALLDATACOPY),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.CALLDATASIZE), byte(vm.PUSH0),
		byte(vm.PUSH20),
	)
	scryptCallerCode = append(scryptCallerCode, _scryptAddress.Bytes()...)
	scryptCallerCode = append(scryptCallerCode,
		byte(vm.GAS), byte(vm.STATICCALL), byte(vm.POP),
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	)
	r.NoError(DeploySystemContracts(setupCtx, sm, []address.Address{scryptCallerIo}, [][]byte{scryptCallerCode}))

	scryptTx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  scryptCallerEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(5_000_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 1_500_000}, Value: new(uint256.Int), Data: scryptInput},
		},
	})
	scryptSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), scryptTx)
	r.NoError(err)
	r.Error(val.Validate(admitCtx, scryptSelp), "oversized scrypt precompile call must be rejected at admission")

	// 5. ExecuteFrameTx populates Payer and per-frame FrameReceipts even when an
	//    earlier SENDER frame succeeds (moving value) and a later SENDER frame reverts!
	bobEth := common.HexToAddress("0x000000000000000000000000000000000000b0b9")
	reverterEth := common.HexToAddress("0x000000000000000000000000000000000000bad9")
	reverterIo, err := address.FromBytes(reverterEth.Bytes())
	r.NoError(err)
	r.NoError(DeploySystemContracts(setupCtx, sm, []address.Address{reverterIo}, [][]byte{{byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT)}}))

	partialSelp := signEOAFrameTx(0,
		types.Frame{Mode: types.ModeSender, Target: &bobEth, GasLimits: types.Limits{Execution: 30_000}, Value: uint256.NewInt(777)},
		types.Frame{Mode: types.ModeSender, Target: &reverterEth, GasLimits: types.Limits{Execution: 30_000}, Value: new(uint256.Int)},
	)
	ph, err := partialSelp.Hash()
	r.NoError(err)
	execCtx := protocol.WithActionCtx(setupCtx, protocol.ActionCtx{Caller: eoaIo, ActionHash: ph, GasPrice: big.NewInt(1)})
	execCtx = WithHelperCtx(execCtx, HelperContext{
		GetBlockHash: func(h uint64) (hash.Hash256, error) { return blockHashes[h], nil },
		DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
			return nil, nil
		},
	})
	rcpt, err := ExecuteFrameTx(execCtx, sm, partialSelp.Envelope)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), rcpt.Status, "overall status is Failure because frame 3 reverted")
	r.Equal(eoaIo.String(), rcpt.Payer)
	r.Len(rcpt.FrameReceipts, 4)
	r.Equal(uint64(1), rcpt.FrameReceipts[2].Status, "frame 2 transfer SUCCEEDED despite overall status Failure")
	r.Equal(uint64(0), rcpt.FrameReceipts[3].Status, "frame 3 reverter FAILED")
	bobIo, _ := address.FromBytes(bobEth.Bytes())
	bobAcc, err := accountutil.LoadAccount(sm, bobIo)
	r.NoError(err)
	r.Equal("777", bobAcc.Balance.String(), "frame 2 transfer persisted on-chain")
	_ = tracing.CodeChangeUnspecified
}
