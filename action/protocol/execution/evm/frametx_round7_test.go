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

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestRound7_P1_1_ExpiryVerifierTopLevelVerifyTargetOnly verifies that TIMESTAMP
// is allowed ONLY when params.FrameTxExpiryVerifier is invoked as a top-level
// VERIFY frame target (depth == 0), and is REJECTED when called via an inner
// CALL or STATICCALL subcall from another VERIFY contract (which could catch
// and invert a revert into approval).
func TestRound7_P1_1_ExpiryVerifierTopLevelVerifyTargetOnly(t *testing.T) {
	r, _, _, _, _, admitCtx, deployAt, val := setupRound5AdmissionEnv(t)
	const evmChainID = uint32(4689)
	rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	maxFee := uint256.MustFromBig(new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18)))

	approveBoth := []byte{
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}

	deployAt(params.FrameTxExpiryVerifier, params.FrameTxExpiryVerifierCode, big.NewInt(0))
	expAddr := params.FrameTxExpiryVerifier
	var expData [8]byte
	binary.BigEndian.PutUint64(expData[:], 0xffffffff)

	// (a) Top-level VERIFY frame targeting FrameTxExpiryVerifier passes admission.
	cleanSender := common.HexToAddress("0x000000000000000000000000000000000000f701")
	deployAt(cleanSender, approveBoth, rich)
	topLevelSelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  cleanSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &expAddr, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: expData[:]},
		},
	}))
	r.NoError(err)
	r.NoError(val.Validate(admitCtx, topLevelSelp), "top-level VERIFY frame targeting FrameTxExpiryVerifier must pass admission")

	// (b) Inner CALL and STATICCALL to FrameTxExpiryVerifier from another VERIFY
	// contract must be REJECTED (depth > 0).
	buildInnerCallCode := func(callOp vm.OpCode) []byte {
		var code []byte
		// Store 8-byte expiry at memory[0x18..0x20] via MSTORE(0, 0xffffffff)
		code = append(code,
			byte(vm.PUSH8), 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff,
			byte(vm.PUSH0), byte(vm.MSTORE),
		)
		if callOp == vm.CALL {
			// CALL(gas, addr, value=0, argOffset=0x18, argSize=8, retOffset=0, retSize=0)
			code = append(code,
				byte(vm.PUSH0), byte(vm.PUSH0),
				byte(vm.PUSH1), 0x08, byte(vm.PUSH1), 0x18,
				byte(vm.PUSH0),
				byte(vm.PUSH20),
			)
		} else {
			// STATICCALL(gas, addr, argOffset=0x18, argSize=8, retOffset=0, retSize=0)
			code = append(code,
				byte(vm.PUSH0), byte(vm.PUSH0),
				byte(vm.PUSH1), 0x08, byte(vm.PUSH1), 0x18,
				byte(vm.PUSH20),
			)
		}
		code = append(code, params.FrameTxExpiryVerifier.Bytes()...)
		code = append(code,
			byte(vm.GAS), byte(callOp), byte(vm.POP),
		)
		code = append(code, approveBoth...)
		return code
	}

	for idx, tc := range []struct {
		name string
		op   vm.OpCode
	}{
		{"CALL", vm.CALL},
		{"STATICCALL", vm.STATICCALL},
	} {
		t.Run("Inner_"+tc.name, func(t *testing.T) {
			sender := common.BigToAddress(big.NewInt(int64(0xf710 + idx)))
			deployAt(sender, buildInnerCallCode(tc.op), rich)
			selp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   1,
				Sender:  sender,
				Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 150_000}, Value: new(uint256.Int)},
				},
			}))
			r.NoError(err)
			err = val.Validate(admitCtx, selp)
			r.ErrorIs(err, action.ErrInvalidAct)
			r.ErrorContains(err, "forbidden opcode TIMESTAMP")
		})
	}
}

// TestRound7_P2_8_TracedVsUntracedFrameOpcodeParity executes a Type 0x06 FrameTx
// exercising APPROVE, TXPARAM, FRAMEDATALOAD, FRAMEDATACOPY, FRAMEPARAM, and
// HASCLAIM (plus SSTORE and LOG1) under BOTH:
//  1. the untraced validator interpreter loop (no tracer, no block production ctx),
//  2. the block-production gas-traced loop (WithBlockProductionCtx), and
//  3. a full opcode-traced loop (OnOpcodeV2 tracer),
//
// asserting identical receipt status, gas consumed, per-frame receipts, logs,
// storage state, and account balances across all three loops.
func TestRound7_P2_8_TracedVsUntracedFrameOpcodeParity(t *testing.T) {
	r := require.New(t)
	const evmChainID = uint64(4689)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork

	senderIo := identityset.Address(28)
	senderEth := common.BytesToAddress(senderIo.Bytes())
	targetIo := identityset.Address(29)
	targetEth := common.BytesToAddress(targetIo.Bytes())

	// VERIFY frame code (at senderEth, read-only STATICCALL context):
	//   - TXPARAM(0x09) -> FrameCount; verify == 2 (reverts if not)
	//   - APPROVE(0, 0, ApproveExecutionAndPayment)
	verifyCode := []byte{
		byte(vm.PUSH1), 0x09, byte(vm.TXPARAM),
		byte(vm.PUSH1), 0x02, byte(vm.EQ),
		byte(vm.PUSH1), 0x0c, byte(vm.JUMPI),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT),
		byte(vm.JUMPDEST),
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}

	// SENDER frame code (at targetEth):
	//   - slot 0 = FRAMEPARAM(frame=1, selector=0x04 [data length])
	//   - slot 1 = FRAMEDATALOAD(frame=1, offset=0)
	//   - slot 2 = FRAMEDATACOPY(memOffset=0, dataOffset=0, length=32, frameIndex=1) -> MLOAD(0)
	//   - slot 3 = HASCLAIM(verifier=0x81a1, key=0, msg=0) -> 0
	//   - slot 4 = TXPARAM(0x09) -> FrameCount (2)
	//   - LOG1(offset=0, size=32, topic0=MLOAD(0))
	//   - STOP
	senderFrameCode := []byte{
		// slot 0 = FRAMEPARAM(frame=1, selector=0x04 [data length])
		byte(vm.PUSH1), 0x04, byte(vm.PUSH1), 0x01, byte(vm.FRAMEPARAM), byte(vm.PUSH0), byte(vm.SSTORE),
		// slot 1 = FRAMEDATALOAD(frame=1, offset=0)
		byte(vm.PUSH1), 0x01, byte(vm.PUSH0), byte(vm.FRAMEDATALOAD), byte(vm.PUSH1), 0x01, byte(vm.SSTORE),
		// FRAMEDATACOPY(memOffset=0, dataOffset=0, length=32, frameIndex=1)
		byte(vm.PUSH1), 0x01, byte(vm.PUSH1), 0x20, byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.FRAMEDATACOPY),
		// slot 2 = MLOAD(0)
		byte(vm.PUSH0), byte(vm.MLOAD), byte(vm.PUSH1), 0x02, byte(vm.SSTORE),
		// slot 3 = HASCLAIM(verifier=0x81a1, key=0, msg=0) -> 0
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH2), 0x81, 0xa1, byte(vm.HASCLAIM), byte(vm.PUSH1), 0x03, byte(vm.SSTORE),
		// slot 4 = TXPARAM(0x09) -> FrameCount (2)
		byte(vm.PUSH1), 0x09, byte(vm.TXPARAM), byte(vm.PUSH1), 0x04, byte(vm.SSTORE),
		// LOG1(offset=0, size=32, topic0=MLOAD(0))
		byte(vm.PUSH0), byte(vm.MLOAD), byte(vm.PUSH1), 0x20, byte(vm.PUSH0), byte(vm.LOG1),
		byte(vm.STOP),
	}

	framePayload := common.LeftPadBytes([]byte{0xde, 0xad, 0xbe, 0xef, 0x42}, 32)
	ftx := &types.FrameTx{
		ChainID: uint256.NewInt(evmChainID),
		Nonce:   0,
		Sender:  senderEth,
		Fees: types.Fees{
			MaxFee:               uint256.NewInt(1_000_000_000),
			MaxPriorityFeePerGas: uint256.NewInt(1),
		},
		Frames: []types.Frame{
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecutionAndPayment,
				GasLimits: types.Limits{Execution: 150_000},
				Value:     new(uint256.Int),
			},
			{
				Mode:      types.ModeSender,
				Target:    &targetEth,
				GasLimits: types.Limits{Execution: 200_000},
				Value:     new(uint256.Int),
				Data:      framePayload,
			},
		},
	}
	selp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(ftx))
	r.NoError(err)

	depositGas := func(ctx context.Context, sm protocol.StateManager, amount *big.Int, _ ...protocol.DepositOption) ([]*action.TransactionLog, error) {
		actCtx := protocol.MustGetActionCtx(ctx)
		acc, err := accountutil.LoadOrCreateAccount(sm, actCtx.Caller)
		if err != nil {
			return nil, err
		}
		if err := acc.SubBalance(amount); err != nil {
			return nil, err
		}
		return nil, accountutil.StoreAccount(sm, actCtx.Caller, acc)
	}

	type execOutcome struct {
		receipt     *action.Receipt
		targetSlots [5]common.Hash
		senderBal   *big.Int
	}

	runMode := func(t *testing.T, withBlockProd bool, withOpcodeTracer bool) execOutcome {
		t.Helper()
		sm, err := initMockStateManager(gomock.NewController(t))
		r.NoError(err)
		sm.EXPECT().Height().Return(fork, nil).AnyTimes()

		sAcc, err := accountutil.LoadOrCreateAccount(sm, senderIo)
		r.NoError(err)
		r.NoError(sAcc.AddBalance(new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))))
		r.NoError(accountutil.StoreAccount(sm, senderIo, sAcc))

		deployCtx := buildHegotaTestCtx(g, fork, senderIo, big.NewInt(1), nil)
		sdb, err := prepareStateDB(deployCtx, sm)
		r.NoError(err)
		sdb.SetCode(senderEth, verifyCode, 0)
		sdb.SetCode(targetEth, senderFrameCode, 0)
		r.NoError(sdb.CommitContracts())

		execCtx := buildHegotaTestCtx(g, fork, senderIo, big.NewInt(1), depositGas)
		if withBlockProd {
			execCtx = WithBlockProductionCtx(execCtx)
		}
		var tracedOps int
		if withOpcodeTracer {
			execCtx = protocol.WithVMConfigCtx(execCtx, vm.Config{
				Tracer: &tracing.Hooks{
					OnOpcodeV2: func(_ uint64, _ byte, _ tracing.Gas, _ tracing.OpCost, _ tracing.OpContext, _ []byte, _ int, _ error) {
						tracedOps++
					},
				},
			})
		}

		receipt, err := ExecuteFrameTx(execCtx, sm, selp.Envelope)
		r.NoError(err)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
		if withOpcodeTracer {
			r.Greater(tracedOps, 10, "opcode tracer must observe frame opcodes")
		}

		readSDB, err := prepareStateDB(deployCtx, sm)
		r.NoError(err)
		out := execOutcome{receipt: receipt}
		for i := 0; i < 5; i++ {
			out.targetSlots[i] = readSDB.GetState(targetEth, common.BigToHash(big.NewInt(int64(i))))
		}
		finalAcc, err := accountutil.AccountState(deployCtx, sm, senderIo)
		r.NoError(err)
		out.senderBal = new(big.Int).Set(finalAcc.Balance)
		return out
	}

	untraced := runMode(t, false, false)
	blockProd := runMode(t, true, false)
	opcodeTraced := runMode(t, true, true)

	// Verify expected storage values were actually written by frame opcodes.
	r.Equal(common.BigToHash(big.NewInt(32)), untraced.targetSlots[0], "FRAMEPARAM(dataLen)=32")
	r.Equal(common.BytesToHash(framePayload), untraced.targetSlots[1], "FRAMEDATALOAD word0")
	r.Equal(common.BytesToHash(framePayload), untraced.targetSlots[2], "FRAMEDATACOPY word0")
	r.Equal(common.Hash{}, untraced.targetSlots[3], "HASCLAIM=0")
	r.Equal(common.BigToHash(big.NewInt(2)), untraced.targetSlots[4], "TXPARAM(frameCount)=2")
	r.Len(untraced.receipt.Logs(), 1)

	for _, tc := range []struct {
		name string
		got  execOutcome
	}{
		{"BlockProductionGasTracer", blockProd},
		{"FullOpcodeTracer", opcodeTraced},
	} {
		r.Equal(untraced.receipt.Status, tc.got.receipt.Status, "%s: status mismatch", tc.name)
		r.Equal(untraced.receipt.GasConsumed, tc.got.receipt.GasConsumed, "%s: gas consumed mismatch", tc.name)
		r.Equal(untraced.receipt.Payer, tc.got.receipt.Payer, "%s: payer mismatch", tc.name)
		r.Equal(untraced.receipt.FrameReceipts, tc.got.receipt.FrameReceipts, "%s: frame receipts mismatch", tc.name)
		r.Equal(untraced.targetSlots, tc.got.targetSlots, "%s: target storage mismatch", tc.name)
		r.Equal(0, untraced.senderBal.Cmp(tc.got.senderBal), "%s: sender balance mismatch", tc.name)
		r.Len(tc.got.receipt.Logs(), len(untraced.receipt.Logs()), "%s: log count mismatch", tc.name)
		for i := range untraced.receipt.Logs() {
			r.Equal(untraced.receipt.Logs()[i].Address, tc.got.receipt.Logs()[i].Address)
			r.Equal(untraced.receipt.Logs()[i].Topics, tc.got.receipt.Logs()[i].Topics)
			r.Equal(untraced.receipt.Logs()[i].Data, tc.got.receipt.Logs()[i].Data)
		}
	}
}
