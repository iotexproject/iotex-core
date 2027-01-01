// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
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

// TestFrameTxTraceLastFrameRevert verifies that tracing a Type 0x06 FrameTx
// whose last frame reverts (after executing SLOAD and SSTORE on a distinct
// frame target contract) works cleanly across StructLogger, callTracer, and
// prestateTracer (both default and diffMode).
func TestFrameTxTraceLastFrameRevert(t *testing.T) {
	const evmChainID = uint64(4689)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork

	// VERIFY target: APPROVE(offset=0, length=0, scope=ApproveExecutionAndPayment)
	approveCode := []byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}
	// SENDER target: reads slot 0 (SLOAD), writes slot 0 = 1 (SSTORE), then REVERT(0, 0).
	// PUSH1 0, SLOAD, POP, PUSH1 1, PUSH1 0, SSTORE, PUSH1 0, PUSH1 0, REVERT
	sloadSstoreRevertCode := []byte{
		0x60, 0x00, 0x54, 0x50,
		0x60, 0x01, 0x60, 0x00, 0x55,
		0x60, 0x00, 0x60, 0x00, 0xfd,
	}

	senderIo := identityset.Address(28)
	senderEth := common.BytesToAddress(senderIo.Bytes())
	targetIo := identityset.Address(29)
	targetEth := common.BytesToAddress(targetIo.Bytes())

	setupState := func(t *testing.T) protocol.StateManager {
		t.Helper()
		r := require.New(t)
		sm, err := initMockStateManager(gomock.NewController(t))
		r.NoError(err)
		sm.EXPECT().Height().Return(fork, nil).AnyTimes()

		// Fund sender and deploy approveCode at senderEth (so VERIFY frame targeting sender succeeds).
		sAcc, err := accountutil.LoadOrCreateAccount(sm, senderIo)
		r.NoError(err)
		r.NoError(sAcc.AddBalance(new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))))
		r.NoError(accountutil.StoreAccount(sm, senderIo, sAcc))

		deployCtx := buildHegotaTestCtx(g, fork, senderIo, big.NewInt(1), nil)
		sdb, err := prepareStateDB(deployCtx, sm)
		r.NoError(err)
		sdb.SetCode(senderEth, approveCode, 0)
		sdb.SetCode(targetEth, sloadSstoreRevertCode, 0)
		r.NoError(sdb.CommitContracts())
		return sm
	}

	buildRevertingFrameTx := func(t *testing.T) *action.SealedEnvelope {
		t.Helper()
		r := require.New(t)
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
					GasLimits: types.Limits{Execution: 100_000},
					Value:     new(uint256.Int),
				},
				{
					Mode:      types.ModeSender,
					Target:    &targetEth,
					GasLimits: types.Limits{Execution: 100_000},
					Value:     new(uint256.Int),
				},
			},
		}
		selp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(ftx))
		r.NoError(err)
		return selp
	}

	depositGas := func(ctx context.Context, sm protocol.StateManager, amount *big.Int, opts ...protocol.DepositOption) ([]*action.TransactionLog, error) {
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

	cases := []struct {
		name         string
		tracerName   string
		tracerConfig json.RawMessage
	}{
		{name: "structLogger", tracerName: "structLogger"},
		{name: "callTracer", tracerName: "callTracer"},
		{name: "prestateTracer", tracerName: "prestateTracer"},
		{name: "prestateTracer_diffMode", tracerName: "prestateTracer", tracerConfig: json.RawMessage(`{"diffMode":true}`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			sm := setupState(t)
			selp := buildRevertingFrameTx(t)

			var tr *tracers.Tracer
			var err error
			if tc.tracerName == "structLogger" {
				l := logger.NewStructLogger(&logger.Config{DisableStack: true})
				tr = &tracers.Tracer{Hooks: l.Hooks(), GetResult: l.GetResult}
			} else {
				tr, err = tracers.DefaultDirectory.New(tc.tracerName, &tracers.Context{}, tc.tracerConfig, params.MergedTestChainConfig)
				r.NoError(err)
			}

			baseCtx := buildHegotaTestCtx(g, fork+1, senderIo, big.NewInt(1), depositGas)
			actHash, err := selp.Hash()
			r.NoError(err)
			actCtx := protocol.MustGetActionCtx(baseCtx)
			actCtx.ActionHash = actHash
			baseCtx = protocol.WithActionCtx(baseCtx, actCtx)
			traceCtx := protocol.WithVMConfigCtx(baseCtx, vm.Config{Tracer: tr.Hooks})

			r.NoError(TraceStart(traceCtx, sm, selp.Envelope))
			receipt, err := ExecuteFrameTx(traceCtx, sm, selp.Envelope)
			r.NoError(err)
			r.Equal(uint64(iotextypes.ReceiptStatus_Failure), receipt.Status)
			r.Len(receipt.FrameReceipts, 2)
			r.Equal(uint64(1), receipt.FrameReceipts[0].Status)
			r.Equal(uint64(0), receipt.FrameReceipts[1].Status)
			r.NotPanics(func() { TraceEnd(traceCtx, receipt) })

			res, err := tr.GetResult()
			r.NoError(err)

			switch tc.name {
			case "structLogger":
				var out struct {
					Gas    uint64 `json:"gas"`
					Failed bool   `json:"failed"`
				}
				r.NoError(json.Unmarshal(res, &out))
				r.True(out.Failed, "StructLogger must report failed=true when FrameTx last frame reverts: %s", string(res))
				r.Equal(receipt.GasConsumed, out.Gas)
			case "callTracer":
				var out struct {
					From    string `json:"from"`
					GasUsed string `json:"gasUsed"`
					Calls   []struct {
						To    string `json:"to"`
						Error string `json:"error"`
					} `json:"calls"`
				}
				r.NoError(json.Unmarshal(res, &out))
				r.Equal(senderEth, common.HexToAddress(out.From))
				r.Equal(fmt.Sprintf("0x%x", receipt.GasConsumed), out.GasUsed)
				r.Len(out.Calls, 2)
				r.Empty(out.Calls[0].Error)
				r.Equal(vm.ErrExecutionReverted.Error(), out.Calls[1].Error)
				r.Equal(targetEth, common.HexToAddress(out.Calls[1].To))
			case "prestateTracer":
				var out map[common.Address]json.RawMessage
				r.NoError(json.Unmarshal(res, &out))
				r.Contains(out, senderEth, "prestateTracer must include sender: %s", string(res))
				r.Contains(out, targetEth, "prestateTracer must include frame target: %s", string(res))
			case "prestateTracer_diffMode":
				var out struct {
					Pre  map[common.Address]json.RawMessage `json:"pre"`
					Post map[common.Address]json.RawMessage `json:"post"`
				}
				r.NoError(json.Unmarshal(res, &out))
				// Verify JSON is well-formed and non-empty without panicking.
				_ = address.Address(senderIo)
				r.NotNil(out.Pre)
				r.NotNil(out.Post)
			}
		})
	}
}
