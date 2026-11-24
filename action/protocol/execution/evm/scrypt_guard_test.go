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
		name         string
		n, r, p, key uint64
		ok           bool
		work         uint64
	}{
		{"small", 1 << 10, 1, 1, 32, true, 1 << 10},
		{"exactly 64 MiB", 1<<16 - 1, 8, 1, 0, true, (1<<16 - 1) * 8},
		{"64 MiB plus r·p", 1 << 16, 8, 1, 0, false, 0},
		{"keyLen over", 1 << 10, 1, 1, 64 << 20, false, 0},
		{"N·r overflow", 1 << 63, 4, 1, 32, false, 0},
		{"N·r·p overflow", 1 << 40, 1 << 20, 1 << 10, 32, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, ok := scryptCost(tc.n, tc.r, tc.p, tc.key)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.work, work)
		})
	}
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
	half := scryptInput(t, 1<<14, 8, 4, 32) // N·r·p = 2^19
	_, err = g.Run(half)
	r.NoError(err)
	_, err = g.Run(half)
	r.NoError(err)
	r.Equal(uint64(_scryptMaxWork), g.work)
	_, err = g.Run(in)
	r.ErrorIs(err, errScryptOverBudget)
	r.True(g.tripped)
}

func TestExecuteContractScryptGuard(t *testing.T) {
	heavy := func(t *testing.T) []byte { return scryptInput(t, 1<<20, 8, 1, 32) } // 1 GiB
	light := func(t *testing.T) []byte { return scryptInput(t, 1<<10, 1, 1, 32) }
	for _, tc := range []struct {
		name    string
		mint    bool
		sim     bool
		input   func(*testing.T) []byte
		wantErr bool
		status  iotextypes.ReceiptStatus
	}{
		{"mint drops an over-budget call", true, false, heavy, true, 0},
		{"mint runs a call within the budget", true, false, light, false, iotextypes.ReceiptStatus_Success},
		{"simulation fails an over-budget call", false, true, heavy, false, iotextypes.ReceiptStatus_ErrUnknown},
		{"validation keeps the stock precompile", false, false, light, false, iotextypes.ReceiptStatus_Success},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			sm, err := initMockStateManager(gomock.NewController(t))
			r.NoError(err)
			g := genesis.TestDefault()
			ctx := genesis.WithGenesisContext(context.Background(), g)
			ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: identityset.Address(27), ReadOnly: tc.sim})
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
