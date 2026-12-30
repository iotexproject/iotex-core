// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/ethereum/go-ethereum/params"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestTraceFloorDataGasShortfall traces, from the next hardfork, a call and a
// create whose gas limit is below the data floor, the way a trace replay does
// (TraceStart, ExecuteContract, TraceEnd). The EVM settles them before running
// anything, so the frame the EVM would report is reported for it: the struct
// logger, the call tracer and the prestate tracer all finish and report the
// failure and the whole gas limit. A reverted create is traced alongside,
// since TraceEnd now reports its failure to the struct logger as well.
func TestTraceFloorDataGasShortfall(t *testing.T) {
	var (
		caller = identityset.Address(28)
		to     = identityset.Address(29)
		data   = make([]byte, 100)
	)
	floor, err := action.FloorDataGas(data)
	require.NoError(t, err)
	for _, c := range []struct {
		name       string
		to         string
		gas        uint64
		data       []byte
		status     iotextypes.ReceiptStatus
		callType   string
		frameError string
	}{
		{"call below the floor", to.String(), floor - 1, data, iotextypes.ReceiptStatus_ErrOutOfGas, "CALL", vm.ErrOutOfGas.Error()},
		{"create below the floor", "", floor - 1, data, iotextypes.ReceiptStatus_ErrOutOfGas, "CREATE", vm.ErrOutOfGas.Error()},
		// PUSH1 0 PUSH1 0 REVERT
		{"reverted create", "", 100_000, []byte{0x60, 0, 0x60, 0, 0xfd}, iotextypes.ReceiptStatus_ErrExecutionReverted, "CREATE", vm.ErrExecutionReverted.Error()},
	} {
		for _, tracerName := range []string{"structLogger", "callTracer", "prestateTracer"} {
			t.Run(c.name+"/"+tracerName, func(t *testing.T) {
				r := require.New(t)
				sm, err := initMockStateManager(gomock.NewController(t))
				r.NoError(err)
				acc, err := accountutil.LoadOrCreateAccount(sm, caller)
				r.NoError(err)
				r.NoError(acc.AddBalance(big.NewInt(1_000_000_000)))
				r.NoError(accountutil.StoreAccount(sm, caller, acc))
				var deposits []*big.Int
				ctx := pragueExecutionCtx(t, 1, caller, &deposits, nil)

				var tracer *tracers.Tracer
				if tracerName == "structLogger" {
					l := logger.NewStructLogger(nil)
					tracer = &tracers.Tracer{Hooks: l.Hooks(), GetResult: l.GetResult}
				} else {
					tracer, err = tracers.DefaultDirectory.New(tracerName, &tracers.Context{}, nil, params.MergedTestChainConfig)
					r.NoError(err)
				}
				ctx = protocol.WithVMConfigCtx(ctx, vm.Config{Tracer: tracer.Hooks})
				elp := (&action.EnvelopeBuilder{}).SetNonce(acc.PendingNonce()).SetGasPrice(big.NewInt(1)).
					SetGasLimit(c.gas).SetAction(action.NewExecution(c.to, big.NewInt(0), c.data)).Build()
				r.NoError(TraceStart(ctx, sm, elp))
				_, receipt, err := ExecuteContract(ctx, sm, elp)
				r.NoError(err)
				r.Equal(uint64(c.status), receipt.Status)
				r.NotPanics(func() { TraceEnd(ctx, receipt) })
				res, err := tracer.GetResult()
				r.NoError(err)

				switch tracerName {
				case "structLogger":
					var out struct {
						Gas    uint64 `json:"gas"`
						Failed bool   `json:"failed"`
					}
					r.NoError(json.Unmarshal(res, &out))
					r.True(out.Failed, string(res))
					r.Equal(receipt.GasConsumed, out.Gas, string(res))
				case "callTracer":
					var out struct {
						Type    string `json:"type"`
						From    string `json:"from"`
						GasUsed string `json:"gasUsed"`
						Error   string `json:"error"`
					}
					r.NoError(json.Unmarshal(res, &out))
					r.Equal(c.callType, out.Type, string(res))
					r.Equal(c.frameError, out.Error, string(res))
					r.Equal(fmt.Sprintf("0x%x", receipt.GasConsumed), out.GasUsed, string(res))
					r.Equal(common.BytesToAddress(caller.Bytes()), common.HexToAddress(out.From))
				case "prestateTracer":
					var out map[common.Address]json.RawMessage
					r.NoError(json.Unmarshal(res, &out))
					r.Contains(out, common.BytesToAddress(caller.Bytes()), string(res))
				}
			})
		}
	}
}
