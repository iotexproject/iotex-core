// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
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

type pairingVector struct {
	name  string
	addr  common.Address
	valid []byte // an input the stock precompile accepts
}

func pairingWord(v uint64) []byte {
	return common.LeftPadBytes(new(big.Int).SetUint64(v).Bytes(), 32)
}

// pairingVectors returns one valid input for each sunset precompile, in the
// order of _pairingPrecompileAddrs.
func pairingVectors() []pairingVector {
	// BN254 G1 generator (1, 2)
	g1 := append(pairingWord(1), pairingWord(2)...)
	return []pairingVector{
		{"ecAdd", common.BytesToAddress([]byte{0x06}), append(append([]byte{}, g1...), make([]byte, 64)...)}, // G + O
		{"ecMul", common.BytesToAddress([]byte{0x07}), append(append([]byte{}, g1...), pairingWord(2)...)},   // 2·G
		{"ecPairing", common.BytesToAddress([]byte{0x08}), make([]byte, 192)},                                // e(O, O) == 1
		{"G1ADD", common.BytesToAddress([]byte{0x0b}), make([]byte, 256)},                                    // O + O
		{"G1MSM", common.BytesToAddress([]byte{0x0c}), make([]byte, 160)},                                    // 0·O
		{"G2ADD", common.BytesToAddress([]byte{0x0d}), make([]byte, 512)},                                    // O + O
		{"G2MSM", common.BytesToAddress([]byte{0x0e}), make([]byte, 288)},                                    // 0·O
		{"PAIRING_CHECK", common.BytesToAddress([]byte{0x0f}), make([]byte, 384)},                            // e(O, O) == 1
		{"MAP_FP_TO_G1", common.BytesToAddress([]byte{0x10}), make([]byte, 64)},                              // map 0
		{"MAP_FP2_TO_G2", common.BytesToAddress([]byte{0x11}), make([]byte, 128)},                            // map 0
	}
}

// _pairingInvalidInput is rejected by every BN254 and BLS12-381 precompile:
// its coordinates and field elements are above the field moduli, and its
// length fits no BLS12-381 encoding other than MAP_FP_TO_G1's.
var _pairingInvalidInput = bytes.Repeat([]byte{0xff}, 64)

func TestDisablePairingPrecompiles(t *testing.T) {
	r := require.New(t)
	vectors := pairingVectors()
	r.Len(_pairingPrecompileAddrs, len(vectors))
	for i, v := range vectors {
		r.Equal(v.addr, _pairingPrecompileAddrs[i], v.name)
		r.True(IsPairingPrecompile(v.addr), v.name)
	}
	for i := 0; i <= 0xff; i++ {
		addr := common.BytesToAddress([]byte{byte(i)})
		r.Equal(containsAddr(_pairingPrecompileAddrs, addr), IsPairingPrecompile(addr), "byte=%#x", i)
		nonZeroPrefix := addr
		nonZeroPrefix[0] = 0x01
		r.False(IsPairingPrecompile(nonZeroPrefix), "non-zero high byte=%#x", i)
		nonZeroMid := addr
		nonZeroMid[common.AddressLength-2] = 0x01
		r.False(IsPairingPrecompile(nonZeroMid), "non-zero mid byte=%#x", i)
	}
	r.False(IsPairingPrecompile(_scryptAddress))

	var (
		bn254 = _pairingPrecompileAddrs[:3]
		all   = _pairingPrecompileAddrs
	)
	for _, tc := range []struct {
		name   string
		rules  params.Rules
		active []common.Address
	}{
		{"Homestead", params.Rules{}, nil},
		{"Byzantium", params.Rules{IsByzantium: true}, bn254},
		{"Istanbul", params.Rules{IsByzantium: true, IsIstanbul: true}, bn254},
		{"Cancun", params.Rules{IsByzantium: true, IsIstanbul: true, IsBerlin: true, IsCancun: true}, bn254},
		{"Prague", params.Rules{IsByzantium: true, IsIstanbul: true, IsBerlin: true, IsCancun: true, IsPrague: true}, all},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			stock := vm.ActivePrecompiledContracts(tc.rules)
			table := vm.ActivePrecompiledContracts(tc.rules)
			r.Equal(len(tc.active) > 0, disablePairingPrecompiles(table))
			// no precompile is added or removed
			r.Len(table, len(stock))
			for addr, p := range stock {
				if !IsPairingPrecompile(addr) {
					r.Equal(p, table[addr], addr.Hex())
					continue
				}
				r.Contains(tc.active, addr)
				r.Equal(disabledPairingPrecompile{inner: p}, table[addr], addr.Hex())
				for _, in := range [][]byte{nil, _pairingInvalidInput, make([]byte, 384), make([]byte, 576)} {
					r.Equal(p.RequiredGas(in), table[addr].RequiredGas(in), addr.Hex())
					out, err := table[addr].Run(in)
					r.ErrorIs(err, ErrPairingPrecompileDisabled, addr.Hex())
					r.Nil(out)
				}
			}
			for _, addr := range tc.active {
				_, ok := stock[addr]
				r.True(ok, addr.Hex())
			}
			// the shared geth table is untouched
			for _, p := range vm.ActivePrecompiledContracts(tc.rules) {
				_, disabled := p.(disabledPairingPrecompile)
				r.False(disabled)
			}
		})
	}

	// the KZG and pairing sunsets are applied independently
	prague := params.Rules{IsByzantium: true, IsIstanbul: true, IsBerlin: true, IsCancun: true, IsPrague: true}
	for _, fCtx := range []protocol.FeatureCtx{
		{},
		{DisableBlobAndKZG: true},
		{DisablePairingPrecompiles: true},
		{DisableBlobAndKZG: true, DisablePairingPrecompiles: true},
	} {
		table := vm.ActivePrecompiledContracts(prague)
		r.Equal(fCtx.DisableBlobAndKZG || fCtx.DisablePairingPrecompiles, sunsetPrecompiles(table, fCtx))
		_, kzgDisabled := table[kzgPrecompileAddr].(disabledKZGPrecompile)
		r.Equal(fCtx.DisableBlobAndKZG, kzgDisabled)
		for _, addr := range _pairingPrecompileAddrs {
			_, disabled := table[addr].(disabledPairingPrecompile)
			r.Equal(fCtx.DisablePairingPrecompiles, disabled, addr.Hex())
		}
	}
}

// pairingVerifier returns bytecode that copies calldata to memory, calls the
// precompile at addr with 100000 gas through op (CALL, STATICCALL or
// DELEGATECALL) and returns only the call's success flag, ignoring the return
// data.
func pairingVerifier(op string, addr common.Address) []byte {
	switch op {
	case "CALL":
		return common.FromHex(fmt.Sprintf("365f5f375f5f365f5f60%02x620186a0f15f5260205ff3", addr[19]))
	case "STATICCALL":
		return common.FromHex(fmt.Sprintf("365f5f375f5f365f60%02x620186a0fa5f5260205ff3", addr[19]))
	case "DELEGATECALL":
		return common.FromHex(fmt.Sprintf("365f5f375f5f365f60%02x620186a0f45f5260205ff3", addr[19]))
	}
	panic(op)
}

func TestPairingPrecompileSunset(t *testing.T) {
	const fork = 6
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = fork
	type result struct {
		success bool
		gasUsed uint64
	}
	var (
		origin   = common.BytesToAddress([]byte{0x80})
		contract = common.BytesToAddress([]byte{0x81})
		results  = map[uint64]map[string]result{}
		costs    = map[string]uint64{}
		vectors  = pairingVectors()
		ops      = []string{"CALL", "STATICCALL", "DELEGATECALL"}
	)
	for _, height := range []uint64{fork - 1, fork} {
		r := require.New(t)
		fCtx := protocol.MustGetFeatureCtx(protocol.WithFeatureCtx(protocol.WithBlockCtx(
			genesis.WithGenesisContext(context.Background(), g), protocol.BlockCtx{BlockHeight: height})))
		sunset := fCtx.DisablePairingPrecompiles
		r.Equal(height == fork, sunset)
		db := newAdapter(t, EnableCancunEVMOption())
		cfg := *params.AllDevChainProtocolChanges
		blockCtx := vm.BlockContext{BlockNumber: new(big.Int).SetUint64(height), Time: 1, Random: &common.Hash{}, BlobBaseFee: big.NewInt(1),
			CanTransfer: CanTransfer, Transfer: MakeTransfer}
		machine := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
		setPrecompiles(machine, fCtx)
		rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
		r.True(rules.IsPrague)
		stock := vm.ActivePrecompiledContracts(rules)
		db.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)
		db.CreateAccount(contract)
		results[height] = map[string]result{}
		for _, v := range vectors {
			p, ok := stock[v.addr]
			r.True(ok, v.name)
			want, err := p.Run(v.valid)
			r.NoError(err, v.name)
			r.NotEmpty(want, v.name)
			_, err = p.Run(_pairingInvalidInput)
			r.Error(err, v.name)
			cost := p.RequiredGas(v.valid)
			r.Positive(cost, v.name)
			r.Less(cost, uint64(100000), v.name)
			costs[v.name] = cost

			// the precompile stays active and warm after the sunset
			r.Contains(vm.ActivePrecompiles(rules), v.addr, v.name)
			db.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)
			r.True(db.AddressInAccessList(v.addr), v.name)

			// a transaction calling the precompile directly
			out, gasLeft, err := machine.Call(origin, v.addr, v.valid, vm.GasBudget{ExecutionGas: 100000}, new(uint256.Int))
			if !sunset {
				r.NoError(err, v.name)
				r.Equal(want, out, v.name)
				r.Equal(cost, 100000-gasLeft.ExecutionGas, v.name)
			} else {
				// fails, and like any failing precompile burns all supplied gas
				r.ErrorIs(err, ErrPairingPrecompileDisabled, v.name)
				r.Empty(out, v.name)
				r.Zero(gasLeft.ExecutionGas, v.name)
			}
			// below the precompile's price, both fail with out of gas
			_, gasLeft, err = machine.Call(origin, v.addr, v.valid, vm.GasBudget{ExecutionGas: cost - 1}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrOutOfGas, v.name)
			r.Zero(gasLeft.ExecutionGas, v.name)

			for _, op := range ops {
				db.SetCode(contract, pairingVerifier(op, v.addr), tracing.CodeChangeUnspecified)
				for _, in := range []struct {
					name string
					data []byte
				}{{"valid", v.valid}, {"invalid", _pairingInvalidInput}} {
					key := v.name + "/" + op + "/" + in.name
					db.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)
					out, gasLeft, err := machine.Call(origin, contract, in.data, vm.GasBudget{ExecutionGas: 300000}, new(uint256.Int))
					r.NoError(err, key)
					r.Len(out, 32, key)
					results[height][key] = result{
						success: new(big.Int).SetBytes(out).Sign() != 0,
						gasUsed: 300000 - gasLeft.ExecutionGas,
					}
				}
			}
		}
	}
	for _, v := range vectors {
		for _, op := range ops {
			key := v.name + "/" + op
			pre, post := results[fork-1][key+"/valid"], results[fork][key+"/valid"]
			// a verifier checking only the success flag accepts the input
			// before the sunset and rejects it after
			require.True(t, pre.success, key)
			require.False(t, post.success, key)
			// the failing call burns the 100000 forwarded gas instead of the
			// precompile's price
			require.Equal(t, pre.gasUsed+100000-costs[v.name], post.gasUsed, key)
			pre, post = results[fork-1][key+"/invalid"], results[fork][key+"/invalid"]
			require.False(t, pre.success, key)
			require.False(t, post.success, key)
			// warm access and the burned forwarded gas match the pre-sunset cost
			require.Equal(t, pre.gasUsed, post.gasUsed, key)
		}
	}
}

// pairingSunsetGenesis enables EIP-2537 (Prague, at Yap) and schedules the
// pairing sunset at the returned height.
func pairingSunsetGenesis() (genesis.Genesis, uint64) {
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 6
	g.AtlanticBlockHeight = fork
	return g, fork
}

func pairingSunsetCtx(g genesis.Genesis, height uint64) context.Context {
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: identityset.Address(27), ReadOnly: true})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    height,
		BlockTimeStamp: time.Unix(1_800_000_000, 0),
		Producer:       identityset.Address(27),
		GasLimit:       10_000_000,
	})
	ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{
		ChainID: 1, EvmNetworkID: 100,
	})
	return WithHelperCtx(ctx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		GetBlockTime: func(uint64) (time.Time, error) { return time.Time{}, nil },
		DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
			return nil, nil
		},
	})
}

func pairingExecution(t *testing.T, addr common.Address, data []byte) *action.EnvelopeBuilder {
	to, err := address.FromBytes(addr.Bytes())
	require.NoError(t, err)
	return (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(0)).
		SetGasLimit(1_000_000).SetAction(action.NewExecution(to.String(), big.NewInt(0), data))
}

func pairingStock(ctx context.Context, t *testing.T, addr common.Address) vm.PrecompiledContract {
	chainCfg, err := NewChainConfig(ctx)
	require.NoError(t, err)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	rules := chainCfg.Rules(new(big.Int).SetUint64(blkCtx.BlockHeight), true, uint64(blkCtx.BlockTimeStamp.Unix()))
	require.True(t, rules.IsPrague)
	p, ok := vm.ActivePrecompiledContracts(rules)[addr]
	require.True(t, ok, addr.Hex())
	return p
}

func TestExecuteContractPairingSunset(t *testing.T) {
	g, fork := pairingSunsetGenesis()
	// validation and sync use setPrecompiles; block production, API
	// simulations and trace replays install the scrypt guard's table
	phases := []struct {
		name string
		mark func(context.Context) context.Context
	}{
		{"validation", func(ctx context.Context) context.Context { return ctx }},
		{"mint", WithBlockProductionCtx},
		{"simulate", WithAPISimulationCtx},
		{"trace", WithTraceReplayCtx},
	}
	for _, v := range pairingVectors() {
		for _, phase := range phases {
			t.Run(v.name+"/"+phase.name, func(t *testing.T) {
				r := require.New(t)
				type outcome struct {
					status   uint64
					consumed uint64
				}
				outcomes := map[string]outcome{}
				for _, height := range []uint64{fork - 1, fork} {
					ctx := phase.mark(pairingSunsetCtx(g, height))
					r.Equal(height == fork, protocol.MustGetFeatureCtx(ctx).DisablePairingPrecompiles)
					want, err := pairingStock(ctx, t, v.addr).Run(v.valid)
					r.NoError(err)
					for _, in := range []struct {
						name string
						data []byte
					}{{"valid", v.valid}, {"invalid", _pairingInvalidInput}} {
						sm, err := initMockStateManager(gomock.NewController(t))
						r.NoError(err)
						out, receipt, err := ExecuteContract(ctx, sm, pairingExecution(t, v.addr, in.data).Build())
						r.NoError(err, in.name)
						key := fmt.Sprintf("%d/%s", height, in.name)
						outcomes[key] = outcome{receipt.Status, receipt.GasConsumed}
						if height < fork && in.name == "valid" {
							r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status, key)
							r.Equal(want, out, key)
							continue
						}
						r.NotEqual(uint64(iotextypes.ReceiptStatus_Success), receipt.Status, key)
						r.Empty(out, key)
					}
				}
				pre, post := outcomes[fmt.Sprintf("%d/valid", fork-1)], outcomes[fmt.Sprintf("%d/valid", fork)]
				// the disabled precompile fails like a failed call before the fork
				r.Equal(outcomes[fmt.Sprintf("%d/invalid", fork-1)].status, post.status)
				r.Greater(post.consumed, pre.consumed)
				// a failed call costs the same across the fork
				r.Equal(outcomes[fmt.Sprintf("%d/invalid", fork-1)], outcomes[fmt.Sprintf("%d/invalid", fork)])
			})
		}
	}
}

func TestHandleSystemContractCallPairingSunset(t *testing.T) {
	g, fork := pairingSunsetGenesis()
	for _, v := range pairingVectors() {
		t.Run(v.name, func(t *testing.T) {
			r := require.New(t)
			for _, height := range []uint64{fork - 1, fork} {
				ctx := pairingSunsetCtx(g, height)
				want, err := pairingStock(ctx, t, v.addr).Run(v.valid)
				r.NoError(err)
				sm, err := initMockStateManager(gomock.NewController(t))
				r.NoError(err)
				out, err := HandleSystemContractCall(ctx, sm, pairingExecution(t, v.addr, v.valid).Build())
				if height < fork {
					r.NoError(err)
					r.Equal(want, out)
					continue
				}
				r.ErrorIs(err, ErrPairingPrecompileDisabled)
				r.Nil(out)
			}
		})
	}
}

func TestTraceEVMPairingSunset(t *testing.T) {
	g, fork := pairingSunsetGenesis()
	caller := common.BytesToAddress(identityset.Address(27).Bytes())
	for _, height := range []uint64{fork - 1, fork} {
		r := require.New(t)
		ctx := pairingSunsetCtx(g, height)
		sm, err := initMockStateManager(gomock.NewController(t))
		r.NoError(err)
		machine, err := newEVM(ctx, sm, pairingExecution(t, common.BytesToAddress(identityset.Address(28).Bytes()), nil).Build())
		r.NoError(err)
		for _, v := range pairingVectors() {
			want, err := pairingStock(ctx, t, v.addr).Run(v.valid)
			r.NoError(err)
			out, gasLeft, err := machine.Call(caller, v.addr, v.valid, vm.GasBudget{ExecutionGas: 100000}, new(uint256.Int))
			if height < fork {
				r.NoError(err, v.name)
				r.Equal(want, out, v.name)
				continue
			}
			r.ErrorIs(err, ErrPairingPrecompileDisabled, v.name)
			r.Empty(out, v.name)
			r.Zero(gasLeft.ExecutionGas, v.name)
		}
	}
}

func TestPrecompileActiveAtHeight(t *testing.T) {
	g := genesis.TestDefault()
	g.GreenlandBlockHeight = 10
	g.IcelandBlockHeight = 12
	g.OkhotskBlockHeight = 14
	g.RedseaBlockHeight = 16
	// Place Vanuatu before Sumatra so heights 18..19 exercise the IsSumatra
	// merge gate required by geth's ChainConfig.Rules for Cancun/KZG.
	g.VanuatuBlockHeight = 18
	g.SumatraBlockHeight = 20
	g.YapBlockHeight = 30

	bn254 := _pairingPrecompileAddrs[:3]
	bls12381 := _pairingPrecompileAddrs[3:]
	nonSunset := []common.Address{
		common.BytesToAddress([]byte{0x01}),
		common.BytesToAddress([]byte{0x05}),
		common.BytesToAddress([]byte{0x09}),
		common.BytesToAddress([]byte{0x12}),
		_scryptAddress,
	}

	cases := []struct {
		name      string
		height    uint64
		wantBN254 bool
		wantKZG   bool
		wantBLS   bool
	}{
		{"pre_greenland", 9, false, false, false},
		{"greenland", 10, true, false, false},
		{"pre_vanuatu", 17, true, false, false},
		{"vanuatu_before_sumatra", 18, true, false, false},
		{"pre_sumatra", 19, true, false, false},
		{"sumatra_activates_cancun", 20, true, true, false},
		{"pre_yap", 29, true, true, false},
		{"yap", 30, true, true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := pairingSunsetCtx(g, tc.height)
			chainCfg, err := NewChainConfig(ctx)
			r.NoError(err)
			blkCtx := protocol.MustGetBlockCtx(ctx)
			rules := chainCfg.Rules(new(big.Int).SetUint64(tc.height), g.IsSumatra(tc.height), uint64(blkCtx.BlockTimeStamp.Unix()))
			active := vm.ActivePrecompiles(rules)

			for _, addr := range bn254 {
				gotPairing, err := IsPairingPrecompileAtHeight(addr, g.Blockchain, tc.height)
				r.NoError(err, addr.Hex())
				r.Equal(tc.wantBN254, gotPairing, addr.Hex())
				r.Equal(tc.wantBN254, containsAddr(active, addr), addr.Hex())
				gotKZG, err := IsKZGPrecompileAtHeight(addr, g.Blockchain, tc.height)
				r.NoError(err, addr.Hex())
				r.False(gotKZG, addr.Hex())
			}
			gotKZG, err := IsKZGPrecompileAtHeight(kzgPrecompileAddr, g.Blockchain, tc.height)
			r.NoError(err)
			r.Equal(tc.wantKZG, gotKZG)
			r.Equal(tc.wantKZG, containsAddr(active, kzgPrecompileAddr))
			gotKZGPairing, err := IsPairingPrecompileAtHeight(kzgPrecompileAddr, g.Blockchain, tc.height)
			r.NoError(err)
			r.False(gotKZGPairing)

			for _, addr := range bls12381 {
				gotPairing, err := IsPairingPrecompileAtHeight(addr, g.Blockchain, tc.height)
				r.NoError(err, addr.Hex())
				r.Equal(tc.wantBLS, gotPairing, addr.Hex())
				r.Equal(tc.wantBLS, containsAddr(active, addr), addr.Hex())
				gotKZG, err := IsKZGPrecompileAtHeight(addr, g.Blockchain, tc.height)
				r.NoError(err, addr.Hex())
				r.False(gotKZG, addr.Hex())
			}
			for _, addr := range nonSunset {
				gotPairing, err := IsPairingPrecompileAtHeight(addr, g.Blockchain, tc.height)
				r.NoError(err, addr.Hex())
				r.False(gotPairing, addr.Hex())
				gotKZG, err := IsKZGPrecompileAtHeight(addr, g.Blockchain, tc.height)
				r.NoError(err, addr.Hex())
				r.False(gotKZG, addr.Hex())
			}
		})
	}

	t.Run("error_propagates_fail_closed", func(t *testing.T) {
		r := require.New(t)
		wantErr := errors.New("block time lookup failed")
		active, err := precompileActiveAtHeightWithTime(kzgPrecompileAddr, g.Blockchain, 30, func(uint64) (*time.Time, error) {
			return nil, wantErr
		})
		r.ErrorIs(err, wantErr)
		r.False(active)
	})

	t.Run("non_sunset_address_zero_allocs", func(t *testing.T) {
		r := require.New(t)
		sysAddr := common.BytesToAddress(identityset.Address(28).Bytes())
		allocs := testing.AllocsPerRun(100, func() {
			p, err := IsPairingPrecompileAtHeight(sysAddr, g.Blockchain, 30)
			if err != nil || p {
				t.Fatal("unexpected pairing match")
			}
			k, err := IsKZGPrecompileAtHeight(sysAddr, g.Blockchain, 30)
			if err != nil || k {
				t.Fatal("unexpected kzg match")
			}
		})
		r.Zero(allocs)
	})
}

func containsAddr(addrs []common.Address, target common.Address) bool {
	for _, a := range addrs {
		if a == target {
			return true
		}
	}
	return false
}
