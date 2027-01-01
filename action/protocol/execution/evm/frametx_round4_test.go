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
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type dynamicHeightWSProvider struct {
	sm     protocol.StateManager
	height *atomic.Uint64
	opens  *atomic.Int32
}

type heightOverrideWS struct {
	protocol.StateManager
	h uint64
}

func (w heightOverrideWS) Height() (uint64, error) { return w.h, nil }
func (w heightOverrideWS) Close()                  {}

func (p dynamicHeightWSProvider) WorkingSet(context.Context) (protocol.StateManagerWithCloser, error) {
	p.opens.Add(1)
	return heightOverrideWS{StateManager: p.sm, h: p.height.Load()}, nil
}

func TestRound4_P1_2_AdmissionBlocksForbiddenOpcodesAndSharedState(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	const evmChainID = uint64(4689)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork-1, nil).AnyTimes()

	setupCtx := genesis.WithGenesisContext(context.Background(), g)
	setupCtx = protocol.WithBlockCtx(setupCtx, protocol.BlockCtx{
		BlockHeight:    fork,
		BlockTimeStamp: time.Unix(1_800_000_000, 0),
		Producer:       identityset.Address(1),
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(1_000_000_000),
	})
	setupCtx = protocol.WithBlockchainCtx(setupCtx, protocol.BlockchainCtx{EvmNetworkID: uint32(evmChainID)})
	setupCtx = protocol.WithActionCtx(setupCtx, protocol.ActionCtx{Caller: identityset.Address(1), ActionHash: hash.Hash256{0x44}})
	setupCtx = WithHelperCtx(setupCtx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
	})
	setupCtx = protocol.WithFeatureCtx(setupCtx)

	deployAt := func(ethAddr common.Address, code []byte, bal *big.Int) address.Address {
		ioAddr, cerr := address.FromBytes(ethAddr.Bytes())
		r.NoError(cerr)
		acc, cerr := accountutil.LoadOrCreateAccount(sm, ioAddr)
		r.NoError(cerr)
		if bal != nil && bal.Sign() > 0 {
			r.NoError(acc.AddBalance(bal))
		}
		r.NoError(accountutil.StoreAccount(sm, ioAddr, acc))
		if len(code) > 0 {
			r.NoError(DeploySystemContracts(setupCtx, sm, []address.Address{ioAddr}, [][]byte{code}))
		}
		return ioAddr
	}

	approveBoth := []byte{
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}
	rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	maxFee := uint256.MustFromBig(new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18)))

	val := NewFrameTxAdmissionValidator(
		mockWorkingSetProvider{sm: sm},
		uint32(evmChainID),
		WithAdmissionBaseFee(func() *big.Int { return big.NewInt(1_000_000_000) }),
	)
	admitCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), g),
		protocol.BlockCtx{BlockHeight: fork},
	))

	// 1. P1-2 Vector B: COINBASE == 0 attack (approves only when COINBASE == 0) +
	//    all other forbidden mint-divergent / balance opcodes MUST be rejected at admission!
	coinbaseZeroAttack := []byte{
		byte(vm.COINBASE), byte(vm.ISZERO),
		byte(vm.PUSH1), 9, byte(vm.JUMPI),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT),
		byte(vm.JUMPDEST),
	}
	coinbaseZeroAttack = append(coinbaseZeroAttack, approveBoth...)
	cbSender := common.HexToAddress("0x000000000000000000000000000000000000c100")
	deployAt(cbSender, coinbaseZeroAttack, rich)
	cbTx, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  cbSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	err = val.Validate(admitCtx, cbTx)
	r.Error(err)
	r.ErrorContains(err, "forbidden opcode COINBASE")

	for idx, op := range []struct {
		code []byte
		name string
	}{
		{[]byte{byte(vm.DIFFICULTY), byte(vm.POP)}, "DIFFICULTY"},
		{[]byte{byte(vm.GASLIMIT), byte(vm.POP)}, "GASLIMIT"},
		{[]byte{byte(vm.BLOBBASEFEE), byte(vm.POP)}, "BLOBBASEFEE"},
		{[]byte{byte(vm.PUSH0), byte(vm.BLOBHASH), byte(vm.POP)}, "BLOBHASH"},
		{[]byte{byte(vm.SELFBALANCE), byte(vm.POP)}, "SELFBALANCE"},
		{[]byte{byte(vm.ADDRESS), byte(vm.BALANCE), byte(vm.POP)}, "BALANCE"},
	} {
		addr := common.BigToAddress(big.NewInt(int64(0xc110 + idx)))
		deployAt(addr, append(append([]byte{}, op.code...), approveBoth...), rich)
		selp, cerr := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   1,
			Sender:  addr,
			Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
			Frames: []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
			},
		}))
		r.NoError(cerr)
		err = val.Validate(admitCtx, selp)
		r.Error(err, "opcode %s must be rejected at admission", op.name)
		r.ErrorContains(err, "forbidden opcode")
	}

	// 2. P1-2 Vector A: Shared third-party account read (both via nested SLOAD and
	//    direct auxiliary VERIFY frame reading its own storage!) MUST be rejected!
	sharedOracle := common.HexToAddress("0x000000000000000000000000000000000000c200")
	// Oracle reads slot 0; if 0 returns without reverting.
	deployAt(sharedOracle, []byte{
		byte(vm.PUSH0), byte(vm.SLOAD), byte(vm.ISZERO),
		byte(vm.PUSH1), 9, byte(vm.JUMPI),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT),
		byte(vm.JUMPDEST), byte(vm.STOP),
	}, big.NewInt(0))

	// 2a. Direct auxiliary ModeVerify targeting stateful sharedOracle -> rejected!
	directAuxSender := common.HexToAddress("0x000000000000000000000000000000000000c201")
	deployAt(directAuxSender, approveBoth, rich)
	directAuxSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  directAuxSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Target: &sharedOracle, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	err = val.Validate(admitCtx, directAuxSelp)
	r.Error(err)
	r.ErrorContains(err, "read storage of unassociated account")

	// 2b. EXTCODESIZE on an undeployed/EOA third-party address (which an attacker
	//     could later populate via CREATE2 or SetCodeTx to mass-invalidate pooled
	//     FrameTxs) -> rejected!
	unassociatedEOA := common.HexToAddress("0x000000000000000000000000000000000000c202")
	extSizeProbeCode := append([]byte{byte(vm.PUSH20)}, unassociatedEOA.Bytes()...)
	extSizeProbeCode = append(extSizeProbeCode, byte(vm.EXTCODESIZE), byte(vm.POP))
	extSizeProbeCode = append(extSizeProbeCode, approveBoth...)
	extProbeSender := common.HexToAddress("0x000000000000000000000000000000000000c203")
	deployAt(extProbeSender, extSizeProbeCode, rich)
	extProbeSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  extProbeSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 80_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	err = val.Validate(admitCtx, extProbeSelp)
	r.Error(err)
	r.ErrorContains(err, "read unassociated account")

	// 3. Legitimate 0xef0101 delegated Sender + 0xef0101 delegated Paymaster +
	//    PQAlgRegistry (0x64000c) storage read + stateless FrameTxExpiryVerifier -> PASSES!
	deployAt(pqAlgRegistryAddress, []byte{byte(vm.PUSH0), byte(vm.SLOAD), byte(vm.POP), byte(vm.STOP)}, big.NewInt(0))
	deployAt(params.FrameTxExpiryVerifier, params.FrameTxExpiryVerifierCode, big.NewInt(0))

	senderImpl := common.HexToAddress("0x000000000000000000000000000000000000c301")
	// senderImpl reads its own slot 0 (which executes on delegated sender's storage!),
	// STATICCALLs 0x64000c, and APPROVEs execution.
	var senderImplCode []byte
	senderImplCode = append(senderImplCode,
		byte(vm.PUSH0), byte(vm.SLOAD), byte(vm.POP),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0),
		byte(vm.PUSH20),
	)
	senderImplCode = append(senderImplCode, pqAlgRegistryAddress.Bytes()...)
	senderImplCode = append(senderImplCode,
		byte(vm.PUSH2), 0x4e, 0x20, byte(vm.STATICCALL), byte(vm.POP),
		byte(vm.PUSH1), byte(types.ApproveExecution), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	)
	deployAt(senderImpl, senderImplCode, big.NewInt(0))

	payerImpl := common.HexToAddress("0x000000000000000000000000000000000000c302")
	// payerImpl reads its own slot 0 (executing on delegated payer's storage) and APPROVEs payment.
	deployAt(payerImpl, []byte{
		byte(vm.PUSH0), byte(vm.SLOAD), byte(vm.POP),
		byte(vm.PUSH1), byte(types.ApprovePayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}, big.NewInt(0))

	delSender := common.HexToAddress("0x000000000000000000000000000000000000c303")
	deployAt(delSender, types.AddressToEIP7851Delegation(senderImpl), big.NewInt(0))
	delPayer := common.HexToAddress("0x000000000000000000000000000000000000c304")
	deployAt(delPayer, types.AddressToEIP7851Delegation(payerImpl), rich)

	expTarget := params.FrameTxExpiryVerifier
	legitSelp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  delSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			// declared VERIFY gas sums to 65k, within the admission cap
			{Mode: types.ModeVerify, Target: &expTarget, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: []byte{0, 0, 0, 0, 0x7f, 0xff, 0xff, 0xff}},
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &delPayer, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	r.NoError(val.Validate(admitCtx, legitSelp))
}

func TestRound4_P2_7_GossipCacheRejectsStaleStateHeight(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	const evmChainID = uint64(4689)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)

	setupCtx := genesis.WithGenesisContext(context.Background(), g)
	setupCtx = protocol.WithBlockCtx(setupCtx, protocol.BlockCtx{
		BlockHeight:    fork,
		BlockTimeStamp: time.Unix(1_800_000_000, 0),
		Producer:       identityset.Address(1),
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(1_000_000_000),
	})
	setupCtx = protocol.WithBlockchainCtx(setupCtx, protocol.BlockchainCtx{EvmNetworkID: uint32(evmChainID)})
	setupCtx = protocol.WithActionCtx(setupCtx, protocol.ActionCtx{Caller: identityset.Address(1), ActionHash: hash.Hash256{0x77}})
	setupCtx = WithHelperCtx(setupCtx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
	})
	setupCtx = protocol.WithFeatureCtx(setupCtx)

	// Contract checks slot 0 == 0 -> APPROVE(3), else REVERT.
	senderEth := common.HexToAddress("0x000000000000000000000000000000000000d701")
	senderIo, err := address.FromBytes(senderEth.Bytes())
	r.NoError(err)
	acc, err := accountutil.LoadOrCreateAccount(sm, senderIo)
	r.NoError(err)
	r.NoError(acc.AddBalance(new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))))
	r.NoError(accountutil.StoreAccount(sm, senderIo, acc))
	code := []byte{
		byte(vm.PUSH0), byte(vm.SLOAD), byte(vm.ISZERO),
		byte(vm.PUSH1), 9, byte(vm.JUMPI),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT),
		byte(vm.JUMPDEST),
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}
	r.NoError(DeploySystemContracts(setupCtx, sm, []address.Address{senderIo}, [][]byte{code}))

	var wsHeight atomic.Uint64
	var wsOpens atomic.Int32
	wsHeight.Store(fork - 1) // old state height during commit race!

	val := NewFrameTxAdmissionValidator(
		dynamicHeightWSProvider{sm: sm, height: &wsHeight, opens: &wsOpens},
		uint32(evmChainID),
		WithAdmissionBaseFee(func() *big.Int { return big.NewInt(1_000_000_000) }),
	)
	dse := val.(interface {
		EvaluateFrameTxWithDetailedSnapshot(
			context.Context,
			*action.SealedEnvelope,
			func(protocol.StateReader, address.Address, []address.Address, bool, uint64),
		) (address.Address, *big.Int, error)
	})

	selp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   1,
		Sender:  senderEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(1_000_000_000_000_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 80_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)

	// Simulate commit-window race: BlockCtx already says BlockHeight = fork+1,
	// while ws.Height() is still fork-1 when gossip Validate() runs!
	raceCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), g),
		protocol.BlockCtx{BlockHeight: fork + 1, BaseFee: big.NewInt(1_000_000_000)},
	))
	r.NoError(val.Validate(raceCtx, selp))

	// Now block commit finishes: ws.Height() advances to fork AND sender's slot 0
	// flips from 0 -> 1 (invalidating selp's VERIFY check!).
	wsHeight.Store(fork)
	mutateDB, err := NewStateDBAdapter(sm, fork, hash.Hash256{0x78}, EnableCancunEVMOption())
	r.NoError(err)
	mutateDB.SetState(senderEth, common.Hash{}, common.BigToHash(big.NewInt(1)))
	r.NoError(mutateDB.CommitContracts())

	// actpool calls EvaluateFrameTxWithDetailedSnapshot at the SAME BlockHeight (fork+1) and BaseFee:
	// MUST NOT reuse the stale wsHeight=fork-1 gossip cache entry — MUST re-execute and reject!
	_, _, err = dse.EvaluateFrameTxWithDetailedSnapshot(raceCtx, selp, nil)
	r.Error(err, "P2-7: gossip cache entry from old ws.Height() must not be reused after state height advances")
}

func TestRound4_P2_8_ExecuteFrameTxStateMaxGasBlockLimit(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	const evmChainID = uint64(4689)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork, nil).AnyTimes()

	senderEth := common.HexToAddress("0x000000000000000000000000000000000000d801")
	senderIo, err := address.FromBytes(senderEth.Bytes())
	r.NoError(err)
	acc, err := accountutil.LoadOrCreateAccount(sm, senderIo)
	r.NoError(err)
	r.NoError(acc.AddBalance(new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))))
	r.NoError(accountutil.StoreAccount(sm, senderIo, acc))

	// Non-low-floor PROOF target with 4 KB of non-zero proof data:
	//   - Static optimistic ethTx.Gas() assumes PROOF frames get the low floor (16 gas/32B),
	//     so static ps.gas is ~85,000.
	//   - State-dependent stateMaxGas (types.FrameTxMaxGasForState) sees non-canonical codehash
	//     at customProofTarget and charges standard EIP-7623 floor (~180,000+ gas)!
	// Setting BlockCtx.GasLimit = 120,000 puts ps.gas <= GasLimit < stateMaxGas,
	// specifically exercising frametx.go:96 (stateMaxGas > ps.blkCtx.GasLimit)!
	customProofTarget := common.HexToAddress("0x000000000000000000000000000000000000d802")
	proofData := make([]byte, 4096)
	for i := range proofData {
		proofData[i] = 0xff
	}
	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   0,
		Sender:  senderEth,
		Fees:    types.Fees{MaxFee: uint256.NewInt(1_000_000_000_000_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &customProofTarget, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: proofData},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 30_000}, Value: new(uint256.Int)},
		},
	})
	selp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), ftx)
	r.NoError(err)

	staticGas := selp.Gas()
	stateMaxGas, err := types.FrameTxMaxGasForState(ftx.Frames(), senderEth, func(common.Address) common.Hash { return common.Hash{} })
	r.NoError(err)
	r.Greater(stateMaxGas, staticGas, "stateMaxGas for non-low-floor PROOF target must exceed static ethTx.Gas()")

	midLimit := (staticGas + stateMaxGas) / 2
	execCtx := genesis.WithGenesisContext(context.Background(), g)
	execCtx = protocol.WithBlockCtx(execCtx, protocol.BlockCtx{
		BlockHeight:    fork,
		BlockTimeStamp: time.Unix(1_800_000_000, 0),
		Producer:       identityset.Address(1),
		GasLimit:       midLimit,
		BaseFee:        big.NewInt(1),
	})
	execCtx = protocol.WithBlockchainCtx(execCtx, protocol.BlockchainCtx{EvmNetworkID: uint32(evmChainID)})
	execCtx = protocol.WithActionCtx(execCtx, protocol.ActionCtx{
		Caller:     senderIo,
		ActionHash: hash.Hash256{0x88},
		GasPrice:   big.NewInt(1),
	})
	execCtx = WithHelperCtx(execCtx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
	})
	execCtx = protocol.WithFeatureCtx(execCtx)

	_, err = ExecuteFrameTx(execCtx, sm, selp.Envelope)
	r.ErrorIs(err, action.ErrGasLimit, "P2-8: frametx.go:96 must reject when stateMaxGas > BlockCtx.GasLimit")
}
