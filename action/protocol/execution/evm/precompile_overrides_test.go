// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestPairingSunsetAndPQVerifierCompose checks that the pairing precompile
// sunset and the IIP-64 PQ verifier, both gated on ToBeEnabled, compose in
// the same precompile table on every path that builds one. At fork-1 ecPairing
// (0x08) verifies and 0x64000B is an empty account; at fork 0x08 fails closed
// while 0x64000B verifies a valid signature.
func TestPairingSunsetAndPQVerifierCompose(t *testing.T) {
	frame := pqTestFixtures(t)[0x0001].frame()
	ecPairing := pairingVectors()[2]
	require.Equal(t, common.BytesToAddress([]byte{0x08}), ecPairing.addr)
	g, fork := pairingSunsetGenesis()
	caller := common.BytesToAddress(identityset.Address(27).Bytes())
	heights := []uint64{fork - 1, fork}

	// check calls 0x08 and 0x64000B on the same EVM
	check := func(r *require.Assertions, machine *vm.EVM, active bool) {
		out, gasLeft, err := machine.Call(caller, ecPairing.addr, ecPairing.valid, vm.GasBudget{ExecutionGas: 100000}, new(uint256.Int))
		if active {
			r.ErrorIs(err, ErrPairingPrecompileDisabled)
			r.Empty(out)
			r.Zero(gasLeft.ExecutionGas)
		} else {
			r.NoError(err)
			r.Equal(pairingWord(1), out)
		}
		out, _, err = machine.Call(caller, PQVerifierPrecompileAddr, frame, vm.GasBudget{ExecutionGas: 1_000_000}, new(uint256.Int))
		r.NoError(err)
		if active {
			r.Equal(pqWord(1), out)
		} else {
			r.Empty(out)
		}
	}

	t.Run("table", func(t *testing.T) {
		prague := params.Rules{IsByzantium: true, IsIstanbul: true, IsBerlin: true, IsCancun: true, IsPrague: true}
		for _, height := range heights {
			r := require.New(t)
			active := height >= fork
			fCtx := protocol.MustGetFeatureCtx(pairingSunsetCtx(g, height))
			r.Equal(active, fCtx.DisableBlobAndKZG)
			r.Equal(active, fCtx.DisablePairingPrecompiles)
			r.Equal(active, fCtx.EnablePQVerifierPrecompile)

			table := vm.ActivePrecompiledContracts(prague)
			r.Equal(active, applyPrecompileOverrides(table, fCtx))
			_, kzgDisabled := table[kzgPrecompileAddr].(disabledKZGPrecompile)
			r.Equal(active, kzgDisabled)
			for _, addr := range _pairingPrecompileAddrs {
				_, disabled := table[addr].(disabledPairingPrecompile)
				r.Equal(active, disabled, addr.Hex())
			}
			_, pq := table[PQVerifierPrecompileAddr].(pqVerifierPrecompile)
			r.Equal(active, pq)

			// the sunset precompiles stay warm; 0x64000B is warm only after
			// the fork
			stock := vm.ActivePrecompiles(prague)
			warm := activePrecompiles(prague, fCtx)
			for _, addr := range append(slices.Clone(_pairingPrecompileAddrs), kzgPrecompileAddr) {
				r.Contains(warm, addr, addr.Hex())
			}
			r.Equal(active, slices.Contains(warm, PQVerifierPrecompileAddr))
			if active {
				r.Len(warm, len(stock)+1)
			} else {
				r.Equal(stock, warm)
			}
			r.NotContains(vm.ActivePrecompiles(prague), PQVerifierPrecompileAddr)
		}
	})

	// block validation and sync use setPrecompiles; block production, API
	// simulations and trace replays install the scrypt guard's table
	for _, path := range []struct {
		name    string
		install func(*testing.T, *vm.EVM, protocol.FeatureCtx)
	}{
		{"setPrecompiles", func(_ *testing.T, m *vm.EVM, f protocol.FeatureCtx) { setPrecompiles(m, f) }},
		{"scryptGuard", func(t *testing.T, m *vm.EVM, f protocol.FeatureCtx) {
			require.NotNil(t, installScryptGuard(m, "simulate", f))
		}},
	} {
		t.Run(path.name, func(t *testing.T) {
			for _, height := range heights {
				r := require.New(t)
				fCtx := protocol.MustGetFeatureCtx(pairingSunsetCtx(g, height))
				db := newAdapter(t, EnableCancunEVMOption())
				cfg := *params.AllDevChainProtocolChanges
				blockCtx := vm.BlockContext{BlockNumber: new(big.Int).SetUint64(height), Time: 1, Random: &common.Hash{},
					BlobBaseFee: big.NewInt(1), CanTransfer: CanTransfer, Transfer: MakeTransfer}
				machine := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
				path.install(t, machine, fCtx)
				rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
				r.True(rules.IsPrague)
				db.Prepare(rules, caller, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)
				r.True(db.AddressInAccessList(ecPairing.addr))
				r.Equal(height >= fork, db.AddressInAccessList(PQVerifierPrecompileAddr))
				check(r, machine, height >= fork)
			}
		})
	}

	t.Run("newEVM", func(t *testing.T) {
		for _, height := range heights {
			r := require.New(t)
			sm, err := initMockStateManager(gomock.NewController(t))
			r.NoError(err)
			machine, err := newEVM(pairingSunsetCtx(g, height), sm,
				pairingExecution(t, common.BytesToAddress(identityset.Address(28).Bytes()), nil).Build())
			r.NoError(err)
			check(r, machine, height >= fork)
		}
	})

	t.Run("HandleSystemContractCall", func(t *testing.T) {
		for _, height := range heights {
			r := require.New(t)
			ctx := pairingSunsetCtx(g, height)
			sm, err := initMockStateManager(gomock.NewController(t))
			r.NoError(err)
			out, err := HandleSystemContractCall(ctx, sm, pairingExecution(t, ecPairing.addr, ecPairing.valid).Build())
			if height >= fork {
				r.ErrorIs(err, ErrPairingPrecompileDisabled)
				r.Nil(out)
			} else {
				r.NoError(err)
				r.Equal(pairingWord(1), out)
			}
			sm, err = initMockStateManager(gomock.NewController(t))
			r.NoError(err)
			out, err = HandleSystemContractCall(ctx, sm, pairingExecution(t, PQVerifierPrecompileAddr, frame).Build())
			r.NoError(err)
			if height >= fork {
				r.Equal(pqWord(1), out)
			} else {
				r.Empty(out)
			}
		}
	})

	t.Run("ExecuteContract", func(t *testing.T) {
		success := uint64(iotextypes.ReceiptStatus_Success)
		for _, phase := range []string{"validation", "simulate"} {
			for _, height := range heights {
				r := require.New(t)
				ctx := pairingSunsetCtx(g, height)
				if phase == "simulate" {
					ctx = WithAPISimulationCtx(ctx)
				}
				sm, err := initMockStateManager(gomock.NewController(t))
				r.NoError(err)
				out, receipt, err := ExecuteContract(ctx, sm, pairingExecution(t, ecPairing.addr, ecPairing.valid).Build())
				r.NoError(err, phase)
				if height >= fork {
					r.NotEqual(success, receipt.Status, phase)
					r.Empty(out, phase)
				} else {
					r.Equal(success, receipt.Status, phase)
					r.Equal(pairingWord(1), out, phase)
				}
				sm, err = initMockStateManager(gomock.NewController(t))
				r.NoError(err)
				out, receipt, err = ExecuteContract(ctx, sm, pairingExecution(t, PQVerifierPrecompileAddr, frame).Build())
				r.NoError(err, phase)
				r.Equal(success, receipt.Status, phase)
				if height >= fork {
					r.Equal(pqWord(1), out, phase)
				} else {
					r.Empty(out, phase)
				}
			}
		}
	})
}
