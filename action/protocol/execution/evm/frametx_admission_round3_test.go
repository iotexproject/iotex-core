// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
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

type countingWSProvider struct {
	sm    protocol.StateManager
	opens atomic.Int64
}

func (p *countingWSProvider) WorkingSet(ctx context.Context) (protocol.StateManagerWithCloser, error) {
	p.opens.Add(1)
	return noopCloserSM{p.sm}, nil
}

// TestFrameTxAdmissionRound3Hardening covers:
//   - Must-Fix 1: zero-balance sender + 1e-8 IOTX contract payer rejected under real nextBaseFee
//   - Must-Fix 3: read-set > 64 accounts rejected at admission
//   - Must-Fix 4: ReadsBlockEnv accurate for GASPRICE/TIMESTAMP vs IoTeXPQAccount validateFrame
//   - Must-Fix 5: Validate -> EvaluateFrameTxWithDetailedSnapshot reuses gossip cache (single prefix run)
//   - P2-9: PROOF verifier allowlist rejects arbitrary STOP contract, accepts 0x81a1 & canonical adapter
//   - P2-12: state-dependent MaxGas check against blkCtx.GasLimit and per-frame gasUsed
func TestFrameTxAdmissionRound3Hardening(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	const evmChainID = uint64(4689)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork, nil).AnyTimes()

	tipTime := time.Unix(1_800_000_000, 0)
	setupCtx := genesis.WithGenesisContext(context.Background(), g)
	setupCtx = protocol.WithBlockCtx(setupCtx, protocol.BlockCtx{
		BlockHeight:    fork,
		BlockTimeStamp: tipTime,
		Producer:       identityset.Address(1),
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(action.InitialBaseFee),
	})
	setupCtx = protocol.WithBlockchainCtx(setupCtx, protocol.BlockchainCtx{EvmNetworkID: uint32(evmChainID)})
	setupCtx = protocol.WithActionCtx(setupCtx, protocol.ActionCtx{Caller: identityset.Address(1), ActionHash: hash.Hash256{0x11}})
	setupCtx = WithHelperCtx(setupCtx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
	})
	setupCtx = protocol.WithFeatureCtx(setupCtx)

	deployAt := func(ethAddr common.Address, code []byte, bal *big.Int) address.Address {
		ioAddr, err := address.FromBytes(ethAddr.Bytes())
		r.NoError(err)
		if bal != nil && bal.Sign() > 0 {
			acc, err := accountutil.LoadOrCreateAccount(sm, ioAddr)
			r.NoError(err)
			r.NoError(acc.AddBalance(bal))
			r.NoError(accountutil.StoreAccount(sm, ioAddr, acc))
		}
		if len(code) > 0 {
			r.NoError(DeploySystemContracts(setupCtx, sm, []address.Address{ioAddr}, [][]byte{code}))
		}
		return ioAddr
	}

	// Simple APPROVE_EXECUTION (1) contract and APPROVE_PAYMENT (2) paymaster contract.
	approveExecCode := []byte{byte(vm.PUSH1), byte(types.ApproveExecution), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}
	approvePayCode := []byte{byte(vm.PUSH1), byte(types.ApprovePayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}
	approveBothCode := []byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}

	zeroBalSenderEth := common.HexToAddress("0x000000000000000000000000000000000000aa01")
	deployAt(zeroBalSenderEth, approveExecCode, nil) // balance = 0

	// Contract payer holding 1e-8 IOTX = 1e10 rau (envestcc Must-Fix 1 scenario!).
	tinyPayerEth := common.HexToAddress("0x000000000000000000000000000000000000aa02")
	deployAt(tinyPayerEth, approvePayCode, big.NewInt(10_000_000_000)) // 1e-8 IOTX

	// Rich contract payer holding 100 IOTX.
	richPayerEth := common.HexToAddress("0x000000000000000000000000000000000000aa03")
	richPayerIo := deployAt(richPayerEth, approvePayCode, new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18)))

	// 1. Must-Fix 1: Zero-balance sender + 1e-8 IOTX contract payer MUST fail under real nextBaseFee!
	baseFee := big.NewInt(action.InitialBaseFee) // 1e12 rau
	val := NewFrameTxAdmissionValidator(
		mockWorkingSetProvider{sm: sm},
		uint32(evmChainID),
		WithAdmissionBaseFee(func() *big.Int { return baseFee }),
	)
	admitCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), g),
		protocol.BlockCtx{BlockHeight: fork},
	))

	makeSponsored := func(sender, payer common.Address, nonce uint64, maxFee *uint256.Int) *action.SealedEnvelope {
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   nonce,
			Sender:  sender,
			Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
			Frames: []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				{Mode: types.ModeVerify, Target: &payer, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			},
		}
		selp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(ftx))
		r.NoError(err)
		return selp
	}

	tinySponsored := makeSponsored(zeroBalSenderEth, tinyPayerEth, 1, uint256.NewInt(1_000_000_000_000_000_000))
	r.Error(val.Validate(admitCtx, tinySponsored),
		"zero-balance sender with 1e-8 IOTX payer MUST be rejected when nextBaseFee = InitialBaseFee")

	// Underfunded MaxFee (< maxGas * nextBaseFee) is rejected even with rich payer.
	lowMaxFee := makeSponsored(zeroBalSenderEth, richPayerEth, 1, uint256.NewInt(1_000_000))
	r.Error(val.Validate(admitCtx, lowMaxFee), "MaxFee below maxGas*nextBaseFee must be rejected")

	// Sufficient MaxFee + rich payer succeeds and reserves full MaxFee!
	wantMaxFee := uint256.NewInt(2_000_000_000_000_000_000) // 2 IOTX
	goodSponsored := makeSponsored(zeroBalSenderEth, richPayerEth, 1, wantMaxFee)
	dse := val.(interface {
		EvaluateFrameTxWithDetailedSnapshot(
			context.Context,
			*action.SealedEnvelope,
			func(protocol.StateReader, address.Address, []address.Address, bool, uint64),
		) (address.Address, *big.Int, error)
	})
	var gotBlockDep bool
	var gotMaxGas uint64
	gotPayer, gotReserve, err := dse.EvaluateFrameTxWithDetailedSnapshot(admitCtx, goodSponsored, func(_ protocol.StateReader, _ address.Address, _ []address.Address, bd bool, mg uint64) {
		gotBlockDep = bd
		gotMaxGas = mg
	})
	r.NoError(err)
	r.True(address.Equal(richPayerIo, gotPayer))
	r.Equal(wantMaxFee.ToBig().String(), gotReserve.String(), "admission must reserve up to MaxFee")
	r.False(gotBlockDep, "simple APPROVE contract must not set ReadsBlockEnv")
	r.Positive(gotMaxGas)

	// 2. Must-Fix 3 & Round 4 P1-2: VERIFY reading > _maxFrameTxAdmissionReadAccounts
	//    distinct accounts (using EXTCODESIZE, since BALANCE is also a forbidden opcode)
	//    MUST be rejected!
	var readManyCode []byte
	for i := 1; i <= _maxFrameTxAdmissionReadAccounts+2; i++ {
		readManyCode = append(readManyCode, byte(vm.PUSH3), 0x01, byte(i>>8), byte(i), byte(vm.EXTCODESIZE), byte(vm.POP))
	}
	readManyCode = append(readManyCode, approveBothCode...)
	readManyEth := common.HexToAddress("0x000000000000000000000000000000000000aa04")
	deployAt(readManyEth, readManyCode, new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18)))
	readManyTx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  readManyEth,
		Fees:    types.Fees{MaxFee: wantMaxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			// 18 cold EXTCODESIZE reads use ~47k
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 60_000}, Value: new(uint256.Int)},
		},
	})
	readManySelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), readManyTx)
	r.NoError(err)
	err = val.Validate(admitCtx, readManySelp)
	r.Error(err)
	r.ErrorContains(err, "exceeding limit")

	// 3. Must-Fix 4 + Round 6 Item A (OP-011):
	//    - GASPRICE is now rejected per ERC-7562 OP-011.
	//    - Canonical FrameTxExpiryVerifier sets ReadsBlockEnv=true.
	//    - A contract that contains NUMBER only in an unexecuted branch (like
	//      IoTeXPQAccount.rotateKey) passes admission with ReadsBlockEnv=false.
	gasPriceCode := append([]byte{byte(vm.GASPRICE), byte(vm.POP)}, approveBothCode...)
	gasPriceEth := common.HexToAddress("0x000000000000000000000000000000000000aa05")
	deployAt(gasPriceEth, gasPriceCode, new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18)))

	// Unexecuted NUMBER opcode after APPROVE (simulates IoTeXPQAccount having block.number only in rotateKey).
	deadNumberCode := append(append([]byte{}, approveBothCode...), byte(vm.NUMBER), byte(vm.POP), byte(vm.STOP))
	deadNumberEth := common.HexToAddress("0x000000000000000000000000000000000000aa06")
	deployAt(deadNumberEth, deadNumberCode, new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18)))
	deployAt(params.FrameTxExpiryVerifier, params.FrameTxExpiryVerifierCode, big.NewInt(0))

	gasPriceSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  gasPriceEth,
		Fees:    types.Fees{MaxFee: wantMaxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	r.ErrorContains(val.Validate(admitCtx, gasPriceSelp), "forbidden opcode GASPRICE")

	evalBlockDep := func(sender common.Address, extraFrames ...types.Frame) bool {
		frames := append([]types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
		}, extraFrames...)
		tx := types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   1,
			Sender:  sender,
			Fees:    types.Fees{MaxFee: wantMaxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
			Frames:  frames,
		})
		selp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), tx)
		r.NoError(err)
		var bd bool
		_, _, err = dse.EvaluateFrameTxWithDetailedSnapshot(admitCtx, selp, func(_ protocol.StateReader, _ address.Address, _ []address.Address, b bool, _ uint64) {
			bd = b
		})
		r.NoError(err)
		return bd
	}
	expTarget := params.FrameTxExpiryVerifier
	expData := []byte{0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff}
	r.True(evalBlockDep(deadNumberEth, types.Frame{
		Mode: types.ModeVerify, Target: &expTarget, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: expData,
	}), "canonical FrameTxExpiryVerifier must set ReadsBlockEnv=true")
	r.False(evalBlockDep(deadNumberEth), "unexecuted NUMBER opcode (like IoTeXPQAccount.rotateKey) must NOT set ReadsBlockEnv=true")

	// 4. P2-9: PROOF verifier allowlist — arbitrary STOP contract rejected, canonical adapter & 0x81a1 accepted!
	fakeVerifierEth := common.HexToAddress("0x000000000000000000000000000000000000aa07")
	deployAt(fakeVerifierEth, []byte{byte(vm.STOP)}, nil)
	fakeProofData := make([]byte, 64)
	fakeProofData[31] = 1 // non-zero claim key so static format check passes and hits verifier allowlist
	fakeProofTx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  deadNumberEth,
		Fees:    types.Fees{MaxFee: wantMaxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &fakeVerifierEth, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: fakeProofData},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
		},
	})
	fakeProofSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), fakeProofTx)
	r.NoError(err)
	err = val.Validate(admitCtx, fakeProofSelp)
	r.Error(err)
	r.ErrorContains(err, "not an allowed verifier")

	// Canonical PQProofVerifierAdapter runtime bytecode passes allowlist!
	adapterEth := common.HexToAddress("0x000000000000000000000000000000000000aa08")
	adapterRuntime := pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin)
	r.Equal(types.CanonicalPQProofVerifierAdapterCodeHash, crypto.Keccak256Hash(adapterRuntime))
	deployAt(adapterEth, adapterRuntime, nil)

	mlPK, mlSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	mlInfo, _ := pqcrypto.Lookup(pqcrypto.AlgMLDSA65)
	canonProofFtx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  deadNumberEth,
		Fees:    types.Fees{MaxFee: wantMaxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			// ML-DSA-65 through the adapter uses ~9.5k
			{Mode: types.ModeProof, Target: &adapterEth, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, make([]byte, mlInfo.SignatureSize))},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
		},
	}
	mlSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, canonProofFtx.SigHash().Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
	r.NoError(err)
	canonProofFtx.Frames[0].Data = buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, mlSig)
	canonProofSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(canonProofFtx))
	r.NoError(err)
	r.NoError(val.Validate(admitCtx, canonProofSelp), "canonical PQProofVerifierAdapter must pass PROOF allowlist")

	// 5. Must-Fix 5: Validate (gossip) -> EvaluateFrameTxWithDetailedSnapshot (actpool.Add)
	//    reuses cached prefix evaluation WITHOUT running ExecuteFramePrefix twice!
	cacheVal := NewFrameTxAdmissionValidator(
		&countingWSProvider{sm: sm},
		uint32(evmChainID),
		WithAdmissionBaseFee(func() *big.Int { return baseFee }),
	)
	cacheSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  deadNumberEth,
		Fees:    types.Fees{MaxFee: wantMaxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &expTarget, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: expData},
		},
	}))
	r.NoError(err)
	r.NoError(cacheVal.Validate(admitCtx, cacheSelp))
	r.Equal(1, cacheVal.(*frameTxAdmissionValidator).gossipCache.Len(), "gossip Validate populates cache")
	_, _, err = cacheVal.(interface {
		EvaluateFrameTxWithDetailedSnapshot(
			context.Context,
			*action.SealedEnvelope,
			func(protocol.StateReader, address.Address, []address.Address, bool, uint64),
		) (address.Address, *big.Int, error)
	}).EvaluateFrameTxWithDetailedSnapshot(admitCtx, cacheSelp, func(_ protocol.StateReader, _ address.Address, _ []address.Address, bd bool, mg uint64) {
		r.True(bd)
		r.Positive(mg)
	})
	r.NoError(err)
	r.Equal(0, cacheVal.(*frameTxAdmissionValidator).gossipCache.Len(), "subsequent Add at same (height, baseFee) MUST consume gossip cache without re-running ExecuteFramePrefix")

	// 6. P2-12 group 5: state-dependent MaxGas check against blkCtx.GasLimit + per-frame gasUsed!
	tightBlockCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), g),
		protocol.BlockCtx{BlockHeight: fork, GasLimit: gotMaxGas - 1},
	))
	r.ErrorIs(val.Validate(tightBlockCtx, goodSponsored), action.ErrGasLimit,
		"admission must reject FrameTx whose state-dependent MaxGas exceeds blkCtx.GasLimit")

	// Execute canonProofSelp on-chain and assert positive per-frame gasUsed in FrameReceipts!
	ch, err := canonProofSelp.Hash()
	r.NoError(err)
	execCtx := protocol.WithActionCtx(setupCtx, protocol.ActionCtx{Caller: identityset.Address(1), ActionHash: ch, GasPrice: baseFee})
	execCtx = WithHelperCtx(execCtx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
			return nil, nil
		},
	})
	rcpt, err := ExecuteFrameTx(execCtx, sm, canonProofSelp.Envelope)
	r.NoError(err)
	r.Len(rcpt.FrameReceipts, 2)
	r.Positive(rcpt.FrameReceipts[0].GasUsed, "PROOF frame must report positive gasUsed")
	r.Positive(rcpt.FrameReceipts[1].GasUsed, "VERIFY frame must report positive gasUsed")
	r.GreaterOrEqual(rcpt.GasConsumed, rcpt.FrameReceipts[0].GasUsed+rcpt.FrameReceipts[1].GasUsed)
}
