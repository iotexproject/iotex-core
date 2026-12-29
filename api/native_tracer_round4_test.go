// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"encoding/json"
	"math/big"
	"runtime"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

type mockOpContext struct {
	mem   []byte
	stack []uint256.Int
	addr  common.Address
}

func (m *mockOpContext) MemoryData() []byte       { return m.mem }
func (m *mockOpContext) StackData() []uint256.Int { return m.stack }
func (m *mockOpContext) Caller() common.Address   { return common.Address{} }
func (m *mockOpContext) Address() common.Address  { return m.addr }
func (m *mockOpContext) CallValue() *uint256.Int  { return new(uint256.Int) }
func (m *mockOpContext) CallInput() []byte        { return nil }
func (m *mockOpContext) ContractCode() []byte     { return nil }

type noopTraceStateDB struct {
	tracing.StateDB
}

func (noopTraceStateDB) GetBalance(common.Address) *uint256.Int           { return new(uint256.Int) }
func (noopTraceStateDB) GetNonce(common.Address) uint64                   { return 0 }
func (noopTraceStateDB) GetCode(common.Address) []byte                    { return nil }
func (noopTraceStateDB) GetCodeHash(common.Address) common.Hash           { return common.Hash{} }
func (noopTraceStateDB) GetState(common.Address, common.Hash) common.Hash { return common.Hash{} }
func (noopTraceStateDB) GetTransientState(common.Address, common.Hash) common.Hash {
	return common.Hash{}
}
func (noopTraceStateDB) Exist(common.Address) bool { return true }
func (noopTraceStateDB) GetRefund() uint64         { return 0 }

func TestRound4_P2_6_NativeTracerMemoryBoundedUnder5MGasAttack(t *testing.T) {
	r := require.New(t)
	tx := types.NewTx(&types.LegacyTx{Gas: 5_000_000})

	// 1. keccak256PreimageTracer: 5M-gas attack invoking 64 x 1MB zero-padded KECCAK256
	//    (which previously passed a 2x byte charge up to 32MB raw -> 288MB live heap!).
	//    Must now abort with errTraceOutputLimit after at most 5 calls (< 16 MB live delta)!
	t.Run("keccak256PreimageTracer 1MB preimage flood bounded", func(t *testing.T) {
		rawTracer, err := tracers.DefaultDirectory.New("keccak256PreimageTracer", &tracers.Context{}, nil, params.AllDevChainProtocolChanges)
		r.NoError(err)

		var abortedErr error
		wrapped := wrapNativeTracerWithBudget(rawTracer, "keccak256PreimageTracer", nil, maxTraceOutputLimit, func(e error) {
			abortedErr = e
		})

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		mem := make([]byte, 32)
		for i := 0; i < 64; i++ {
			mem[0] = byte(i)
			scope := &mockOpContext{
				mem: mem,
				// Stack top is offset (0), second from top is length (1 MB).
				stack: []uint256.Int{*uint256.NewInt(1 << 20), *uint256.NewInt(0)},
			}
			wrapped.Hooks.OnOpcodeV2(0, byte(vm.KECCAK256), tracing.Gas{}, tracing.OpCost{}, scope, nil, 1, nil)
		}

		runtime.GC()
		runtime.ReadMemStats(&after)
		r.ErrorIs(abortedErr, errTraceOutputLimit)
		_, resErr := wrapped.GetResult()
		r.ErrorIs(resErr, errTraceOutputLimit)

		var liveDelta uint64
		if after.HeapAlloc > before.HeapAlloc {
			liveDelta = after.HeapAlloc - before.HeapAlloc
		}
		r.Less(liveDelta, uint64(maxTraceOutputLimit), "P2-6: keccak256PreimageTracer retained heap must stay strictly below 64 MB")
	})

	// 2. erc7562Tracer: 5M-gas attack performing 45,000 warm STATICCALL subframes
	//    (100 gas each -> previously 431 MB!) MUST abort with errTraceOutputLimit
	//    well below 64 MB retained heap!
	t.Run("erc7562Tracer 45000 warm subcalls bounded", func(t *testing.T) {
		rawTracer, err := tracers.DefaultDirectory.New("erc7562Tracer", &tracers.Context{}, nil, params.AllDevChainProtocolChanges)
		r.NoError(err)

		var abortedErr error
		wrapped := wrapNativeTracerWithBudget(rawTracer, "erc7562Tracer", nil, maxTraceOutputLimit, func(e error) {
			abortedErr = e
		})

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		if wrapped.Hooks.OnTxStart != nil {
			wrapped.Hooks.OnTxStart(&tracing.VMContext{StateDB: noopTraceStateDB{}}, tx, common.Address{})
		}
		if wrapped.Hooks.OnEnterV2 != nil {
			wrapped.Hooks.OnEnterV2(0, byte(vm.CALL), common.Address{}, common.Address{0x01}, nil, tracing.Gas{Execution: 5_000_000}, big.NewInt(0))
		}
		for i := 0; i < 45_000; i++ {
			target := common.BigToAddress(big.NewInt(int64(i + 10)))
			wrapped.Hooks.OnEnterV2(1, byte(vm.STATICCALL), common.Address{0x01}, target, nil, tracing.Gas{Execution: 100}, big.NewInt(0))
			wrapped.Hooks.OnOpcodeV2(0, byte(vm.TSTORE), tracing.Gas{}, tracing.OpCost{}, &mockOpContext{
				addr:  target,
				stack: []uint256.Int{*uint256.NewInt(1), *uint256.NewInt(uint64(i))},
			}, nil, 2, nil)
			wrapped.Hooks.OnExitV2(1, nil, tracing.Gas{}, nil, false)
			if abortedErr != nil {
				break
			}
		}

		runtime.GC()
		runtime.ReadMemStats(&after)
		r.ErrorIs(abortedErr, errTraceOutputLimit)
		_, resErr := wrapped.GetResult()
		r.ErrorIs(resErr, errTraceOutputLimit)

		var liveDelta uint64
		if after.HeapAlloc > before.HeapAlloc {
			liveDelta = after.HeapAlloc - before.HeapAlloc
		}
		r.Less(liveDelta, uint64(maxTraceOutputLimit), "P2-6: erc7562Tracer retained heap must stay strictly below 64 MB")
	})

	// 3. erc7562Tracer with abusive stackTopItemsSize in tracerConfig is rejected immediately!
	t.Run("erc7562Tracer oversized stackTopItemsSize rejected", func(t *testing.T) {
		cfg := json.RawMessage(`{"stackTopItemsSize":1024}`)
		rawTracer, err := tracers.DefaultDirectory.New("erc7562Tracer", &tracers.Context{}, cfg, params.AllDevChainProtocolChanges)
		r.NoError(err)

		var abortedErr error
		wrapped := wrapNativeTracerWithBudget(rawTracer, "erc7562Tracer", cfg, maxTraceOutputLimit, func(e error) {
			abortedErr = e
		})
		wrapped.Hooks.OnTxStart(&tracing.VMContext{StateDB: noopTraceStateDB{}}, tx, common.Address{})
		wrapped.Hooks.OnEnterV2(0, byte(vm.CALL), common.Address{}, common.Address{0x01}, nil, tracing.Gas{Execution: 5_000_000}, big.NewInt(0))
		wrapped.Hooks.OnOpcodeV2(0, byte(vm.STOP), tracing.Gas{}, tracing.OpCost{}, &mockOpContext{}, nil, 1, nil)
		r.ErrorIs(abortedErr, errTraceOutputLimit)
	})
}
