// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"encoding/json"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestNativeTracerBudgetAbortsTraceCall(t *testing.T) {
	core, _, _, _, cleanup := setupTestCoreService()
	defer cleanup()
	// Exercise the shared tracer budget with repeated calls.
	code := []byte{0x60, 0, 0x61, 0xff, 0xe0, 0x52,
		0x5b, 0x60, 0, 0x60, 0, 0x62, 1, 0, 0, 0x60, 0, 0x60, 0xff, 0x5a, 0xfa, 0x50, 0x60, 6, 0x56}
	for _, name := range []string{"callTracer", "flatCallTracer"} {
		t.Run(name, func(t *testing.T) {
			timeout := "30s"
			started := time.Now()
			_, receipt, result, err := core.TraceCall(context.Background(), identityset.Address(29), 0,
				"", 0, big.NewInt(0), 1_000_000_000, code, &tracers.TraceConfig{Tracer: &name, Timeout: &timeout})
			require.NoError(t, err)
			require.Less(t, time.Since(started), 5*time.Second)
			require.NotNil(t, receipt)
			require.Less(t, receipt.GasConsumed, uint64(10_000_000), "must cancel well before gas exhaustion")
			res, err := result.(*tracers.Tracer).GetResult()
			require.ErrorIs(t, err, errTraceOutputLimit)
			require.Nil(t, res)
		})
	}
}

func TestTraceTxLockedRejectsOversizedResult(t *testing.T) {
	tr := &tracers.Tracer{GetResult: func() (json.RawMessage, error) {
		return make(json.RawMessage, maxTraceOutputLimit+1), nil
	}}
	patch := gomonkey.ApplyFunc(parseTracer, func(context.Context, *tracers.Context, *tracers.TraceConfig) (*tracers.Tracer, context.CancelFunc, error) {
		return tr, func() {}, nil
	})
	defer patch.Reset()
	ctx := protocol.WithBlockchainCtx(context.Background(), protocol.BlockchainCtx{})
	_, _, result, err := (&coreService{}).traceTxLocked(ctx, nil, nil, func(context.Context) ([]byte, *action.Receipt, error) {
		return nil, nil, nil
	})
	require.NoError(t, err)
	res, err := result.(*tracers.Tracer).GetResult()
	require.Nil(t, res)
	require.ErrorIs(t, err, errTraceOutputLimit)
}

func TestNativeTracerSmallResultsUnchanged(t *testing.T) {
	core, _, _, _, cleanup := setupTestCoreService()
	defer cleanup()
	for _, name := range []string{"callTracer", "flatCallTracer", "prestateTracer"} {
		t.Run(name, func(t *testing.T) {
			run := func() json.RawMessage {
				_, _, result, err := core.TraceCall(context.Background(), identityset.Address(29), 0,
					"", 0, big.NewInt(0), 100_000, []byte{0x60, 1, 0x60, 0, 0x55, 0x00}, &tracers.TraceConfig{Tracer: &name})
				require.NoError(t, err)
				res, err := result.(*tracers.Tracer).GetResult()
				require.NoError(t, err)
				return res
			}
			guarded := run()
			patch := gomonkey.ApplyFunc(wrapNativeTracerWithBudget, func(tr *tracers.Tracer, _ string, _ json.RawMessage, _ int, _ func(error)) *tracers.Tracer { return tr })
			defer patch.Reset()
			require.JSONEq(t, string(run()), string(guarded))
		})
	}
}

func TestNativeTracerBudgetBoundaryAndHookPresence(t *testing.T) {
	calls, aborts := 0, 0
	inner := &tracers.Tracer{Hooks: &tracing.Hooks{
		OnEnter: func(int, byte, common.Address, common.Address, []byte, uint64, *big.Int) { calls++ },
	}, GetResult: func() (json.RawMessage, error) { return json.RawMessage(`{}`), nil }}
	wrapped := wrapNativeTracerWithBudget(inner, "", nil, 258, func(err error) { aborts++; require.ErrorIs(t, err, errTraceOutputLimit) })
	before, after := reflect.ValueOf(*inner.Hooks), reflect.ValueOf(*wrapped.Hooks)
	for i := 0; i < before.NumField(); i++ {
		require.Equal(t, before.Field(i).IsNil(), after.Field(i).IsNil(), before.Type().Field(i).Name)
	}
	wrapped.OnEnter(0, 0, common.Address{}, common.Address{}, []byte{1}, 0, nil)
	require.Equal(t, 1, calls)
	for range 2 {
		wrapped.OnEnter(0, 0, common.Address{}, common.Address{}, nil, 0, nil)
	}
	require.Equal(t, 1, calls)
	require.Equal(t, 1, aborts)
	_, err := wrapped.GetResult()
	require.ErrorIs(t, err, errTraceOutputLimit)
}

// Minimal read-only state for exercising prestateTracer's initial account reads.
type nativeBudgetState struct{ tracing.StateDB }

func (nativeBudgetState) GetBalance(common.Address) *uint256.Int           { return new(uint256.Int) }
func (nativeBudgetState) GetNonce(common.Address) uint64                   { return 0 }
func (nativeBudgetState) GetCode(common.Address) []byte                    { return make([]byte, 1024) }
func (nativeBudgetState) GetCodeHash(common.Address) common.Hash           { return common.Hash{1} }
func (nativeBudgetState) GetState(common.Address, common.Hash) common.Hash { return common.Hash{} }

func TestNativeTracerPrestateReadBudget(t *testing.T) {
	inner, err := tracers.DefaultDirectory.New("prestateTracer", nil, nil, &params.ChainConfig{})
	require.NoError(t, err)
	aborts := 0
	wrapped := wrapNativeTracerWithBudget(inner, "", nil, 512, func(err error) {
		aborts++
		inner.Stop(err)
	})
	env := &tracing.VMContext{StateDB: nativeBudgetState{}}
	to := common.Address{1}
	wrapped.OnTxStart(env, types.NewTx(&types.LegacyTx{To: &to}), common.Address{2})
	require.IsType(t, nativeBudgetState{}, env.StateDB, "must not modify EVM state access")
	require.Equal(t, 1, aborts)
	result, err := wrapped.GetResult()
	require.Nil(t, result)
	require.ErrorIs(t, err, errTraceOutputLimit)
}

func TestNativeTracerRetainingHooksShareBudget(t *testing.T) {
	// Use reflection only to supply recording hooks with their exact geth types;
	// the calls below exercise each public hook's accounting and forwarding.
	hooks := &tracing.Hooks{}
	calls := 0
	fields := reflect.ValueOf(hooks).Elem()
	for _, name := range []string{"OnEnter", "OnExit", "OnLog", "OnCodeChange", "OnStorageChange", "OnBalanceChange", "OnNonceChange", "OnNonceChangeV2"} {
		field := fields.FieldByName(name)
		field.Set(reflect.MakeFunc(field.Type(), func([]reflect.Value) []reflect.Value { calls++; return nil }))
	}
	aborts := 0
	inner := &tracers.Tracer{Hooks: hooks}
	// Exactly enough for one of every event: frame 256+2, exit 4, log
	// 64+6+66, code 8, storage/balance/nonce/nonceV2 64 each.
	wrapped := wrapNativeTracerWithBudget(inner, "", nil, 662, func(err error) {
		aborts++
		require.ErrorIs(t, err, errTraceOutputLimit)
	})
	addr, hash := common.Address{}, common.Hash{}
	wrapped.OnEnter(0, 0, addr, addr, make([]byte, 1), 0, nil)
	wrapped.OnExit(0, make([]byte, 2), 0, nil, false)
	wrapped.OnLog(&types.Log{Data: make([]byte, 3), Topics: []common.Hash{hash}})
	wrapped.OnCodeChange(addr, hash, nil, hash, make([]byte, 4))
	wrapped.OnStorageChange(addr, hash, hash, hash)
	wrapped.OnBalanceChange(addr, nil, nil, 0)
	wrapped.OnNonceChange(addr, 0, 1)
	wrapped.OnNonceChangeV2(addr, 1, 2, 0)
	require.Equal(t, 8, calls)
	require.Zero(t, aborts)
	// A nested exit retains its output; a repeated top-level exit does not.
	wrapped.OnExit(1, []byte{1}, 0, nil, false)
	wrapped.OnNonceChange(addr, 2, 3)
	require.Equal(t, 8, calls)
	require.Equal(t, 1, aborts)
}

func TestFlatCallTracerDepthBudget(t *testing.T) {
	inner, err := tracers.DefaultDirectory.New("flatCallTracer", nil, nil, nil)
	require.NoError(t, err)
	flattened := false
	inner.GetResult = func() (json.RawMessage, error) {
		flattened = true
		return nil, nil
	}
	aborts := 0
	const limit = 64 * 1024
	wrapped := wrapNativeTracerWithBudget(inner, "flatCallTracer", nil, limit, func(err error) {
		aborts++
		inner.Stop(err)
	})
	used, depth := 0, 0
	for ; aborts == 0; depth++ {
		wrapped.EmitEnter(depth, 0xf1, common.Address{}, common.Address{}, nil, tracing.Gas{}, big.NewInt(0))
		used += 256 + depth*16
	}
	require.Greater(t, used, limit)
	require.LessOrEqual(t, used-(256+(depth-1)*16), limit)
	require.Less(t, depth, limit/256, "depth must exhaust the budget before frame overhead alone")
	result, err := wrapped.GetResult()
	require.ErrorIs(t, err, errTraceOutputLimit)
	require.Nil(t, result)
	require.False(t, flattened, "must abort before allocating flattened trace addresses")
}

func TestCallTracerTopCallBudget(t *testing.T) {
	config := json.RawMessage(`{"onlyTopCall":true,"withLog":false,"unknown":true}`)
	inner, err := tracers.DefaultDirectory.New("callTracer", nil, config, nil)
	require.NoError(t, err)
	wrapped := wrapNativeTracerWithBudget(inner, "callTracer", config, 258, func(err error) {
		t.Fatalf("unexpected budget abort: %v", err)
	})
	addr := common.Address{}
	large := make([]byte, 64*1024)
	wrapped.EmitEnter(0, 0xf1, addr, addr, []byte{1}, tracing.Gas{}, big.NewInt(0))
	for range 100 {
		wrapped.EmitEnter(1, 0xf1, addr, addr, large, tracing.Gas{}, big.NewInt(0))
		wrapped.OnLog(&types.Log{Data: large, Topics: make([]common.Hash, 4)})
		wrapped.EmitExit(1, large, tracing.Gas{}, tracing.Gas{}, nil, false)
	}
	wrapped.OnLog(&types.Log{Data: large})
	wrapped.EmitExit(0, nil, tracing.Gas{}, tracing.Gas{}, nil, false)
	result, err := wrapped.GetResult()
	require.NoError(t, err)
	require.NotContains(t, string(result), `"calls"`)
	require.NotContains(t, string(result), `"logs"`)
}

func TestCallTracerTopCallWithLogNestedLogsExempt(t *testing.T) {
	config := json.RawMessage(`{"onlyTopCall":true,"withLog":true}`)
	inner, err := tracers.DefaultDirectory.New("callTracer", nil, config, nil)
	require.NoError(t, err)
	aborts := 0
	// Budget allows top-level OnEnter (258) + one tiny top-level log (66), but not a 64 KiB log.
	wrapped := wrapNativeTracerWithBudget(inner, "callTracer", config, 258+66, func(err error) {
		aborts++
		inner.Stop(err)
	})
	addr := common.Address{}
	large := make([]byte, 64*1024)
	wrapped.EmitEnter(0, 0xf1, addr, addr, []byte{1}, tracing.Gas{}, big.NewInt(0))
	for range 50 {
		wrapped.EmitEnter(1, 0xf1, addr, addr, large, tracing.Gas{}, big.NewInt(0))
		wrapped.OnLog(&types.Log{Data: large, Topics: make([]common.Hash, 4)})
		wrapped.EmitExit(1, large, tracing.Gas{}, tracing.Gas{}, nil, false)
	}
	// Small top-level log succeeds; large top-level log still trips the budget.
	wrapped.OnLog(&types.Log{Data: []byte{0xaa}})
	require.Zero(t, aborts)
	wrapped.OnLog(&types.Log{Data: large})
	require.Equal(t, 1, aborts)
	_, err = wrapped.GetResult()
	require.ErrorIs(t, err, errTraceOutputLimit)
}

func TestNoopTracerBudget(t *testing.T) {
	inner, err := tracers.DefaultDirectory.New("noopTracer", nil, nil, nil)
	require.NoError(t, err)
	wrapped := wrapNativeTracerWithBudget(inner, "noopTracer", nil, 0, func(err error) {
		t.Fatalf("unexpected budget abort: %v", err)
	})
	require.Same(t, inner, wrapped)
	input := make([]byte, 64*1024)
	for range 100 {
		wrapped.EmitEnter(1, 0xf1, common.Address{}, common.Address{}, input, tracing.Gas{}, nil)
		wrapped.EmitExit(1, input, tracing.Gas{}, tracing.Gas{}, nil, false)
	}
	_, err = wrapped.GetResult()
	require.NoError(t, err)
}

func TestPrestateDisableCodeBudget(t *testing.T) {
	// Even with disableCode:true, GetCode loads bytecode (which Erigon's state
	// object retains), so GetCode must still be charged; OnCodeChange honors disableCode.
	config := json.RawMessage(`{"disableCode":true}`)
	aborted := false
	inner := &tracers.Tracer{Hooks: &tracing.Hooks{
		OnTxStart: func(env *tracing.VMContext, _ *types.Transaction, _ common.Address) {
			env.StateDB.GetCode(common.Address{})
		},
		OnCodeChange: func(common.Address, common.Hash, []byte, common.Hash, []byte) {},
	}}
	wrapped := wrapNativeTracerWithBudget(inner, "prestateTracer", config, 1, func(error) { aborted = true })
	wrapped.OnCodeChange(common.Address{}, common.Hash{}, nil, common.Hash{}, make([]byte, 1024))
	require.False(t, aborted)
	wrapped.OnTxStart(&tracing.VMContext{StateDB: nativeBudgetState{}}, nil, common.Address{})
	require.True(t, aborted)
}

func TestCallTracerIgnoresMistypedUnrelatedConfigField(t *testing.T) {
	// A mistyped unrelated field (disableCode:"x") must not drop callTracer's
	// onlyTopCall / withLog flags and cause accounting/tracer divergence.
	config := json.RawMessage(`{"onlyTopCall":true,"withLog":true,"disableCode":"x"}`)
	inner, err := tracers.DefaultDirectory.New("callTracer", nil, config, nil)
	require.NoError(t, err)
	aborts := 0
	wrapped := wrapNativeTracerWithBudget(inner, "callTracer", config, 258+66, func(err error) {
		aborts++
		inner.Stop(err)
	})
	addr := common.Address{}
	large := make([]byte, 64*1024)
	wrapped.EmitEnter(0, 0xf1, addr, addr, []byte{1}, tracing.Gas{}, big.NewInt(0))
	wrapped.EmitEnter(1, 0xf1, addr, addr, large, tracing.Gas{}, big.NewInt(0))
	wrapped.OnLog(&types.Log{Data: large})
	wrapped.EmitExit(1, large, tracing.Gas{}, tracing.Gas{}, nil, false)
	require.Zero(t, aborts)
	// Top-level log is still charged because withLog:true was preserved.
	wrapped.OnLog(&types.Log{Data: large})
	require.Equal(t, 1, aborts)
}

type mockKeccakOpContext struct {
	mem   []byte
	stack []uint256.Int
}

func (m mockKeccakOpContext) MemoryData() []byte       { return m.mem }
func (m mockKeccakOpContext) StackData() []uint256.Int { return m.stack }
func (m mockKeccakOpContext) Caller() common.Address   { return common.Address{} }
func (m mockKeccakOpContext) Address() common.Address  { return common.Address{} }
func (m mockKeccakOpContext) CallValue() *uint256.Int  { return new(uint256.Int) }
func (m mockKeccakOpContext) CallInput() []byte        { return nil }
func (m mockKeccakOpContext) ContractCode() []byte     { return nil }

func TestNativeTracerOnOpcodeV2BudgetAbortsNewTracers(t *testing.T) {
	for _, name := range []string{"erc7562Tracer", "keccak256PreimageTracer"} {
		t.Run(name, func(t *testing.T) {
			inner, err := tracers.DefaultDirectory.New(name, nil, nil, &params.ChainConfig{})
			require.NoError(t, err)
			aborts := 0
			const limit = 8 * 1024
			wrapped := wrapNativeTracerWithBudget(inner, name, nil, limit, func(err error) {
				aborts++
				inner.Stop(err)
			})
			if wrapped.OnTxStart != nil {
				wrapped.OnTxStart(&tracing.VMContext{StateDB: nativeBudgetState{}}, types.NewTx(&types.LegacyTx{}), common.Address{1})
			}
			if wrapped.OnEnterV2 != nil {
				wrapped.OnEnterV2(0, byte(vm.CALL), common.Address{1}, common.Address{2}, nil, tracing.Gas{Execution: 100_000}, big.NewInt(0))
			}
			// Simulate repeated KECCAK256 over a 2 KiB memory region: must abort
			// cleanly under the tight budget without unbounded preimage retention.
			scope := mockKeccakOpContext{
				mem: make([]byte, 2048),
				stack: []uint256.Int{
					*uint256.NewInt(2048), // length (StackBack(1))
					*uint256.NewInt(0),    // offset (StackBack(0))
				},
			}
			for i := 0; i < 20 && aborts == 0; i++ {
				wrapped.OnOpcodeV2(uint64(i), byte(vm.KECCAK256), tracing.Gas{}, tracing.OpCost{}, scope, nil, 0, nil)
			}
			require.Equal(t, 1, aborts, "%s must abort via OnOpcodeV2 budget", name)
			res, err := wrapped.GetResult()
			require.ErrorIs(t, err, errTraceOutputLimit)
			require.Nil(t, res)
		})
	}
}
