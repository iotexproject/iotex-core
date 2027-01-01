// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native" // register callTracer & flatCallTracer
	"github.com/ethereum/go-ethereum/params"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestNestedNativeActionTraceWithCallTracerAndFlatCallTracer(t *testing.T) {
	r := require.New(t)

	origin := common.BytesToAddress(identityset.Address(0).Bytes())
	stakingAddr := common.HexToAddress("0x04C22AfaE6a03438b8FED74cb1Cf441168DF3F12")
	nftContract := common.BytesToAddress(identityset.Address(1).Bytes())
	subContract := common.BytesToAddress(identityset.Address(2).Bytes())

	migrateAct := action.NewMigrateStake(1)
	migrateElp := (&action.EnvelopeBuilder{}).
		SetNonce(1).
		SetGasLimit(500_000).
		SetGasPrice(big.NewInt(1_000_000_000_000)).
		SetAction(migrateAct).
		Build()

	innerExec := action.NewExecution(identityset.Address(1).String(), big.NewInt(0), []byte{0xde, 0xad, 0xbe, 0xef})
	innerElp := (&action.EnvelopeBuilder{}).
		SetNonce(1).
		SetGasLimit(300_000).
		SetGasPrice(big.NewInt(1_000_000_000_000)).
		SetAction(innerExec).
		Build()

	baseCtx := func(tracer *tracing.Hooks) context.Context {
		g := genesis.Default
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{
			Tip: protocol.TipInfo{
				Height:    99,
				Timestamp: time.Unix(1_700_000_000, 0),
			},
			EvmNetworkID: 4689,
		})
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    100,
			BlockTimeStamp: time.Unix(1_700_000_005, 0),
			GasLimit:       20_000_000,
			Producer:       identityset.Address(3),
		})
		ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{
			Caller:     identityset.Address(0),
			ActionHash: hash.ZeroHash256,
		})
		ctx = protocol.WithFeatureCtx(ctx)
		ctx = protocol.WithVMConfigCtx(ctx, vm.Config{Tracer: tracer})
		ctx = WithHelperCtx(ctx, HelperContext{
			GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			GetBlockTime: func(uint64) (time.Time, error) { return time.Unix(1_700_000_000, 0), nil },
		})
		return ctx
	}

	runScenario := func(t *testing.T, tracerName string) json.RawMessage {
		tr, err := tracers.DefaultDirectory.New(tracerName, new(tracers.Context), nil, params.AllEthashProtocolChanges)
		r.NoError(err)

		txStartCalls := 0
		txEndCalls := 0
		origHooks := *tr.Hooks
		countingHooks := origHooks
		countingHooks.OnTxStart = func(env *tracing.VMContext, tx *types.Transaction, from common.Address) {
			txStartCalls++
			if origHooks.OnTxStart != nil {
				origHooks.OnTxStart(env, tx, from)
			}
		}
		countingHooks.OnTxEnd = func(receipt *types.Receipt, err error) {
			txEndCalls++
			if origHooks.OnTxEnd != nil {
				origHooks.OnTxEnd(receipt, err)
			}
		}

		ctx := baseCtx(&countingHooks)

		// 1. Outer native action TraceStart (simulating workingset.go).
		outerEthTx, err := migrateElp.ToEthTx()
		r.NoError(err)
		countingHooks.OnTxStart(&tracing.VMContext{
			BlockNumber: big.NewInt(100),
			Time:        1_700_000_005,
		}, outerEthTx, origin)
		countingHooks.OnEnter(0, byte(vm.CALL), origin, stakingAddr, []byte{0x01}, 500_000, big.NewInt(0))

		// 2. Mark native action frame on ctx.
		ctx = WithNativeActionTraceFrame(ctx, migrateElp)

		// 3. Nested TraceStart must be suppressed (no duplicate OnTxStart).
		r.NoError(TraceStart(ctx, nil, innerElp))
		r.Equal(1, txStartCalls, "inner TraceStart must not emit duplicate OnTxStart")

		// 4. Inner ExecuteContract constructs params with wrapped hooks.
		ps, err := newParams(ctx, innerElp)
		r.NoError(err)
		r.NotNil(ps.evmConfig.Tracer)
		r.Nil(ps.evmConfig.Tracer.OnTxStart, "wrapped inner tracer must suppress OnTxStart")
		r.Nil(ps.evmConfig.Tracer.OnTxEnd, "wrapped inner tracer must suppress OnTxEnd")

		// Simulate inner EVM execution: EVM starts at depth 0, with a nested subcall at depth 1.
		ps.evmConfig.Tracer.OnEnter(0, byte(vm.CALL), origin, nftContract, []byte{0xde, 0xad, 0xbe, 0xef}, 300_000, big.NewInt(0))
		ps.evmConfig.Tracer.OnEnter(1, byte(vm.STATICCALL), nftContract, subContract, []byte{0xca, 0xfe}, 100_000, big.NewInt(0))
		ps.evmConfig.Tracer.OnExit(1, []byte{0x01}, 5_000, nil, false)
		ps.evmConfig.Tracer.OnExit(0, []byte{0x02}, 40_000, nil, false)

		// 5. Outer TraceEnd closes top-level depth-0 frame and tx.
		TraceEnd(ctx, &action.Receipt{
			Status:      1,
			GasConsumed: 50_000,
			Output:      []byte{0x03},
		})
		r.Equal(1, txStartCalls)
		r.Equal(1, txEndCalls)

		res, err := tr.GetResult()
		r.NoError(err)
		return res
	}

	t.Run("callTracer preserves nested EVM subcall without top-level conflict", func(t *testing.T) {
		res := runScenario(t, "callTracer")
		var frame struct {
			To    string `json:"to"`
			Calls []struct {
				To    string `json:"to"`
				Calls []struct {
					To string `json:"to"`
				} `json:"calls"`
			} `json:"calls"`
		}
		r.NoError(json.Unmarshal(res, &frame))
		r.Equal(stakingAddr, common.HexToAddress(frame.To))
		r.Len(frame.Calls, 1)
		r.Equal(nftContract, common.HexToAddress(frame.Calls[0].To))
		r.Len(frame.Calls[0].Calls, 1)
		r.Equal(subContract, common.HexToAddress(frame.Calls[0].Calls[0].To))
	})

	t.Run("flatCallTracer preserves outer frame and inner EVM subtrace", func(t *testing.T) {
		res := runScenario(t, "flatCallTracer")
		var traces []struct {
			TraceAddress []int `json:"traceAddress"`
			Action       struct {
				To string `json:"to"`
			} `json:"action"`
		}
		r.NoError(json.Unmarshal(res, &traces))
		r.Len(traces, 3)
		r.Empty(traces[0].TraceAddress)
		r.Equal(stakingAddr, common.HexToAddress(traces[0].Action.To))
		r.Equal([]int{0}, traces[1].TraceAddress)
		r.Equal(nftContract, common.HexToAddress(traces[1].Action.To))
		r.Equal([]int{0, 0}, traces[2].TraceAddress)
		r.Equal(subContract, common.HexToAddress(traces[2].Action.To))
	})
}
