// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func scryptInput(t *testing.T, n uint64, r, p, keyLen uint32) []byte {
	in, err := _scryptArguments.Pack([]byte("password"), []byte("salt"), n, r, p, keyLen, uint32(0))
	require.NoError(t, err)
	return in
}

func TestScryptCost(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		pw, salt, n, r, p, keyLen uint64
		ok                        bool
	}{
		{"small", 8, 4, 1 << 10, 1, 1, 32, true},
		{"under 64 MiB with every buffer", 8, 4, 1<<16 - 1024, 8, 1, 32, true},
		{"over 64 MiB", 8, 4, 1 << 16, 8, 1, 32, false},
		{"keyLen over the memory bound", 8, 4, 1 << 10, 1, 1, 64 << 20, false},
		{"N·r overflow", 8, 4, 1 << 63, 4, 1, 32, false},
		{"N·r·p overflow", 8, 4, 1 << 40, 1 << 20, 1 << 10, 32, false},
		{"keyLen overflow", 8, 4, 2, 1, 1, 1<<64 - 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := scryptCost(tc.pw, tc.salt, tc.n, tc.r, tc.p, tc.keyLen)
			require.Equal(t, tc.ok, ok)
		})
	}
	// the mix dominates small parameters
	work, ok := scryptCost(8, 4, 1<<10, 1, 1, 32)
	require.True(t, ok)
	require.Equal(t, uint64(1<<10+(2+4*4)+(2+1*6)), work) // mix, salt pass (4 blocks), output pass (1 block)
	// both PBKDF2 passes count: a long output, or a long salt, alone is over the budget
	work, ok = scryptCost(8, 4, 2, 1, 1, 8<<20)
	require.True(t, ok)
	require.Greater(t, work, uint64(_scryptMaxWork))
	work, ok = scryptCost(8, 1<<20, 2, 1, 1<<10, 32)
	require.True(t, ok)
	require.Greater(t, work, uint64(_scryptMaxWork))
}

func stockScrypt(t *testing.T) vm.PrecompiledContract {
	p, ok := vm.ActivePrecompiledContracts(params.Rules{IsByzantium: true, IsIstanbul: true, IsBerlin: true, IsCancun: true})[_scryptAddress]
	require.True(t, ok)
	return p
}

func TestScryptGuardRun(t *testing.T) {
	r := require.New(t)
	stock := stockScrypt(t)
	g := &scryptGuard{inner: stock, phase: "simulate"}

	// within the bounds: same output as the stock precompile
	in := scryptInput(t, 1<<10, 1, 1, 32)
	want, err := stock.Run(in)
	r.NoError(err)
	got, err := g.Run(in)
	r.NoError(err)
	r.Equal(want, got)
	r.Equal(stock.RequiredGas(in), g.RequiredGas(in))
	r.False(g.tripped)

	// parameters the stock precompile refuses before allocating are passed
	// through unchanged and cost nothing
	for _, bad := range [][]byte{
		scryptInput(t, 1, 1, 1, 64<<20),         // N must be > 1
		scryptInput(t, 3, 1, 1, 32),             // N must be a power of 2
		scryptInput(t, 1<<10, 0, 1, 32),         // r must be non-zero
		scryptInput(t, 1<<10, 1<<16, 1<<16, 32), // r·p too large
	} {
		_, wantErr := stock.Run(bad)
		r.Error(wantErr)
		_, err = g.Run(bad)
		r.EqualError(err, wantErr.Error())
		r.False(g.tripped)
	}
	r.Equal(uint64(1<<10+(2+4*4)+(2+1*6)), g.work)

	// malformed input fails as the stock precompile does
	_, wantErr := stock.Run([]byte{1, 2, 3})
	_, err = g.Run([]byte{1, 2, 3})
	r.Error(wantErr)
	r.EqualError(err, wantErr.Error())
	r.False(g.tripped)

	// one call over the memory bound is refused before it allocates
	_, err = g.Run(scryptInput(t, 1<<30, 8, 1, 32))
	r.ErrorIs(err, errScryptOverBudget)
	r.True(g.tripped)
	// and the execution stays refused, even for a small call
	_, err = g.Run(in)
	r.ErrorIs(err, errScryptOverBudget)

	// calls within the memory bound share one work budget
	g = &scryptGuard{inner: stock, phase: "simulate"}
	third := scryptInput(t, 1<<14, 8, 2, 32) // N·r·p = 2^18, plus PBKDF2
	for i := 0; i < 3; i++ {
		_, err = g.Run(third)
		r.NoError(err)
	}
	_, err = g.Run(third)
	r.ErrorIs(err, errScryptOverBudget)
	r.True(g.tripped)
}

func TestExecuteContractScryptGuard(t *testing.T) {
	heavy := func(t *testing.T) []byte { return scryptInput(t, 1<<20, 8, 1, 32) } // 1 GiB
	light := func(t *testing.T) []byte { return scryptInput(t, 1<<10, 1, 1, 32) }
	// over the work budget through the output PBKDF2 pass, yet quick to run
	longKey := func(t *testing.T) []byte { return scryptInput(t, 2, 1, 1, 8<<20) }
	for _, tc := range []struct {
		name    string
		mint    bool
		sim     bool
		trace   bool
		input   func(*testing.T) []byte
		wantErr bool
		status  iotextypes.ReceiptStatus
	}{
		{"mint drops an over-budget call", true, false, false, heavy, true, 0},
		{"mint runs a call within the budget", true, false, false, light, false, iotextypes.ReceiptStatus_Success},
		{"API simulation fails an over-budget call", false, true, false, heavy, false, iotextypes.ReceiptStatus_ErrUnknown},
		{"API simulation counts the output pass", false, true, false, longKey, false, iotextypes.ReceiptStatus_ErrUnknown},
		{"trace replay stops on an over-budget call", false, false, true, longKey, true, 0},
		{"validation keeps the stock precompile", false, false, false, longKey, false, iotextypes.ReceiptStatus_Success},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			sm, err := initMockStateManager(gomock.NewController(t))
			r.NoError(err)
			g := genesis.TestDefault()
			ctx := genesis.WithGenesisContext(context.Background(), g)
			// protocol contract reads during validation are read-only too
			ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: identityset.Address(27), ReadOnly: true})
			ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
				BlockHeight:    g.VanuatuBlockHeight,
				BlockTimeStamp: time.Unix(1_800_000_000, 0),
				Producer:       identityset.Address(27),
				GasLimit:       10_000_000,
			})
			ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{
				ChainID: 1, EvmNetworkID: 100,
			})
			ctx = WithHelperCtx(ctx, HelperContext{
				GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
				GetBlockTime: func(uint64) (time.Time, error) { return time.Time{}, nil },
				DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
					return nil, nil
				},
			})
			if tc.mint {
				ctx = WithBlockProductionCtx(ctx)
			}
			if tc.sim {
				ctx = WithAPISimulationCtx(ctx)
			}
			if tc.trace {
				ctx = WithTraceReplayCtx(ctx)
			}
			to, err := address.FromBytes(_scryptAddress.Bytes())
			r.NoError(err)
			elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(0)).
				SetGasLimit(1_000_000).
				SetAction(action.NewExecution(to.String(), big.NewInt(0), tc.input(t))).Build()
			_, receipt, err := ExecuteContract(ctx, sm, elp)
			if tc.wantErr {
				r.ErrorIs(err, errScryptOverBudget)
				return
			}
			r.NoError(err)
			r.Equal(uint64(tc.status), receipt.Status)
		})
	}
}
