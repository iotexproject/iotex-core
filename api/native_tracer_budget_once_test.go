// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

// The budget charges what a native tracer retains. Each test below sets the
// limit to exactly that amount, so any byte charged twice aborts the trace.

func TestCallTracerTopLevelExitChargedOnce(t *testing.T) {
	from, to := common.Address{2}, common.Address{1}
	tx := types.NewTx(&types.LegacyTx{To: &to, Gas: 100_000})
	run := func(t *testing.T, limit int, outputs ...[]byte) (json.RawMessage, int, error) {
		inner, err := tracers.DefaultDirectory.New("callTracer", nil, nil, nil)
		require.NoError(t, err)
		aborts := 0
		wrapped := wrapNativeTracerWithBudget(inner, "callTracer", nil, limit, func(err error) {
			aborts++
			inner.Stop(err)
		})
		wrapped.OnTxStart(&tracing.VMContext{}, tx, from)
		wrapped.EmitEnter(0, 0xf1, from, to, nil, tracing.Gas{Execution: 100_000}, big.NewInt(0))
		// geth reports the top-level exit, and evm.TraceEnd reports it again.
		for _, out := range outputs {
			wrapped.EmitExit(0, out, tracing.Gas{Execution: 100_000}, tracing.Gas{Execution: 79_000}, nil, false)
		}
		wrapped.EmitTxEnd(&types.Receipt{GasUsed: 21_000}, nil, nil)
		res, err := wrapped.GetResult()
		return res, aborts, err
	}
	out := make([]byte, 1000)
	t.Run("same output twice", func(t *testing.T) {
		res, aborts, err := run(t, 256+2*len(out), out, out)
		require.NoError(t, err)
		require.Zero(t, aborts)
		var frame struct{ Output string }
		require.NoError(t, json.Unmarshal(res, &frame))
		require.Len(t, frame.Output, 2+2*len(out))
	})
	t.Run("growth is charged", func(t *testing.T) {
		_, aborts, err := run(t, 256+2*len(out), out[:500], out)
		require.NoError(t, err)
		require.Zero(t, aborts)
		_, aborts, err = run(t, 256+2*len(out), out[:500], out, make([]byte, len(out)+1))
		require.ErrorIs(t, err, errTraceOutputLimit)
		require.Equal(t, 1, aborts)
	})
}

func TestPrestateDiffModeCodeChargedOnce(t *testing.T) {
	config := json.RawMessage(`{"diffMode":true}`)
	inner, err := tracers.DefaultDirectory.New("prestateTracer", nil, config, &params.ChainConfig{})
	require.NoError(t, err)
	aborts := 0
	// from, to and coinbase: balance and nonce (64 each) plus 1 KiB of code,
	// then the tx-end diff re-reads balance and nonce; code is unchanged.
	const accounts = 3
	limit := accounts*(64+64+2*1024) + accounts*(64+64)
	wrapped := wrapNativeTracerWithBudget(inner, "prestateTracer", config, limit, func(err error) {
		aborts++
		inner.Stop(err)
	})
	to := common.Address{1}
	wrapped.OnTxStart(&tracing.VMContext{StateDB: nativeBudgetState{}}, types.NewTx(&types.LegacyTx{To: &to}), common.Address{2})
	wrapped.OnTxEnd(&types.Receipt{}, nil)
	require.Zero(t, aborts)
	res, err := wrapped.GetResult()
	require.NoError(t, err)
	require.JSONEq(t, `{"post":{},"pre":{}}`, string(res))
}

func TestFourByteTracerBudget(t *testing.T) {
	inner, err := tracers.DefaultDirectory.New("4byteTracer", nil, nil, nil)
	require.NoError(t, err)
	aborts := 0
	wrapped := wrapNativeTracerWithBudget(inner, "4byteTracer", nil, 128*2, func(err error) {
		aborts++
		inner.Stop(err)
	})
	enter := func(typ byte, input []byte) {
		wrapped.EmitEnter(1, typ, common.Address{}, common.Address{0xff}, input, tracing.Gas{}, nil)
	}
	input := make([]byte, 64*1024)
	// Repeated (selector, size) keys only bump a counter.
	for range 100 {
		enter(0xf1, input)
	}
	// Short inputs and creations are not recorded.
	enter(0xf1, input[:3])
	enter(0xf0, input[:100])
	enter(0xfa, input[:100])
	require.Zero(t, aborts)
	result, err := wrapped.GetResult()
	require.NoError(t, err)
	require.JSONEq(t, `{"0x00000000-65532":100,"0x00000000-96":1}`, string(result))
	// A third distinct key exceeds the budget.
	enter(0xf1, input[:200])
	require.Equal(t, 1, aborts)
	_, err = wrapped.GetResult()
	require.ErrorIs(t, err, errTraceOutputLimit)
}

// The code cache must not keep bytecode the tracer drops: only diffMode with
// code reads code twice, and there the tracer keeps the same slice.
func TestPrestateCodeCacheOnlyInDiffModeWithCode(t *testing.T) {
	for config, cached := range map[string]bool{
		`{}`:                                   false,
		`{"disableCode":true}`:                 false,
		`{"diffMode":true,"disableCode":true}`: false,
		`{"diffMode":true}`:                    true,
	} {
		var state tracing.StateDB
		inner := &tracers.Tracer{Hooks: &tracing.Hooks{
			OnTxStart: func(env *tracing.VMContext, _ *types.Transaction, _ common.Address) { state = env.StateDB },
		}}
		wrapped := wrapNativeTracerWithBudget(inner, "prestateTracer", json.RawMessage(config), 1<<20, func(error) {})
		wrapped.OnTxStart(&tracing.VMContext{StateDB: nativeBudgetState{}}, nil, common.Address{})
		require.Equal(t, cached, state.(budgetTraceState).code != nil, config)
	}
}
