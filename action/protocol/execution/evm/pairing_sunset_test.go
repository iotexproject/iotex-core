// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

type pairingPrecompileCase struct {
	name    string
	addr    common.Address
	input   []byte
	wantLen int
	wantErr error
}

func pairingPrecompileCases() []pairingPrecompileCase {
	return []pairingPrecompileCase{
		{"bn254_add_0x06", common.BytesToAddress([]byte{0x06}), make([]byte, 128), 64, ErrBN254PrecompileDisabled},
		{"bn254_mul_0x07", common.BytesToAddress([]byte{0x07}), make([]byte, 96), 64, ErrBN254PrecompileDisabled},
		{"bn254_pairing_0x08", common.BytesToAddress([]byte{0x08}), make([]byte, 192), 32, ErrBN254PrecompileDisabled},
		{"bls_g1_add_0x0b", common.BytesToAddress([]byte{0x0b}), make([]byte, 256), 128, ErrBLS12381PrecompileDisabled},
		{"bls_g1_msm_0x0c", common.BytesToAddress([]byte{0x0c}), make([]byte, 160), 128, ErrBLS12381PrecompileDisabled},
		{"bls_g2_add_0x0d", common.BytesToAddress([]byte{0x0d}), make([]byte, 512), 256, ErrBLS12381PrecompileDisabled},
		{"bls_g2_msm_0x0e", common.BytesToAddress([]byte{0x0e}), make([]byte, 288), 256, ErrBLS12381PrecompileDisabled},
		{"bls_pairing_0x0f", common.BytesToAddress([]byte{0x0f}), make([]byte, 384), 32, ErrBLS12381PrecompileDisabled},
		{"bls_map_g1_0x10", common.BytesToAddress([]byte{0x10}), make([]byte, 64), 128, ErrBLS12381PrecompileDisabled},
		{"bls_map_g2_0x11", common.BytesToAddress([]byte{0x11}), make([]byte, 128), 256, ErrBLS12381PrecompileDisabled},
	}
}

func makePairingTestGenesis(forkHeight uint64, useBunkerNet bool) genesis.Genesis {
	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	g.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	if useBunkerNet {
		g.BunkerNetBlockHeight = forkHeight
	} else {
		g.PairingSunsetBlockHeight = forkHeight
	}
	return g
}

func makePairingEVMCtx(t *testing.T, g genesis.Genesis, height uint64, caller common.Address) context.Context {
	t.Helper()
	callerIo, err := address.FromBytes(caller[:])
	require.NoError(t, err)
	ctx := protocol.WithActionCtx(context.Background(), protocol.ActionCtx{
		Caller:     callerIo,
		ActionHash: hash.BytesToHash256([]byte{byte(height), byte(height >> 8), 0xaa}),
	})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    height,
		BlockTimeStamp: time.Unix(g.Timestamp, 0).Add(time.Duration(height) * time.Second),
		Producer:       identityset.Address(27),
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(1),
	})
	ctx = genesis.WithGenesisContext(ctx, g)
	ctx = protocol.WithFeatureCtx(ctx)
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{
		ChainID:      1,
		EvmNetworkID: 100,
	})
	ctx = WithHelperCtx(ctx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		GetBlockTime: func(uint64) (time.Time, error) { return time.Time{}, nil },
		DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
			return nil, nil
		},
	})
	return ctx
}

func initMockReadOnlyStateManager(ctrl *gomock.Controller) *mock_chainmanager.MockStateManager {
	sm := mock_chainmanager.NewMockStateManager(ctrl)
	sm.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), state.ErrStateNotExist).AnyTimes()
	sm.EXPECT().Snapshot().Return(1).AnyTimes()
	sm.EXPECT().PutState(gomock.Any(), gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().Revert(gomock.Any()).Return(nil).AnyTimes()
	return sm
}

func TestPairingPrecompileSunsetDirectEVM(t *testing.T) {
	cases := pairingPrecompileCases()
	origin := common.BytesToAddress([]byte{0x80})
	contract := common.BytesToAddress([]byte{0x81})
	sha256Addr := common.BytesToAddress([]byte{0x02})

	for _, disablePairings := range []bool{false, true} {
		t.Run(fmt.Sprintf("disabled_%v", disablePairings), func(t *testing.T) {
			db := newAdapter(t, EnableCancunEVMOption())
			cfg := *params.AllDevChainProtocolChanges
			blockCtx := vm.BlockContext{
				BlockNumber: big.NewInt(10),
				Time:        1,
				Random:      &common.Hash{},
				BlobBaseFee: big.NewInt(1),
				CanTransfer: CanTransfer,
				Transfer:    MakeTransfer,
			}
			machine := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
			configureFeaturePrecompiles(context.Background(), machine, false, false, disablePairings)

			rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
			basePrecompiles := vm.ActivePrecompiledContracts(rules)
			db.CreateAccount(contract)

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					origPrecompile := basePrecompiles[tc.addr]
					require.NotNil(t, origPrecompile, "expected %s in Prague precompile table", tc.addr)
					reqGas := origPrecompile.RequiredGas(tc.input)
					require.Positive(t, reqGas)

					// EIP-2929 warm entry must remain intact even after sunset.
					db.Prepare(rules, origin, common.Address{}, &contract, activePrecompileAddrs(rules, false), nil)
					require.True(t, db.AddressInAccessList(tc.addr))

					// Direct EVM call with sufficient gas.
					out, gasLeft, err := machine.Call(origin, tc.addr, tc.input, reqGas+50_000, new(uint256.Int))
					if !disablePairings {
						require.NoError(t, err)
						require.Len(t, out, tc.wantLen)
						require.Equal(t, uint64(50_000), gasLeft)
					} else {
						require.ErrorIs(t, err, tc.wantErr)
						require.Empty(t, out)
						require.Zero(t, gasLeft)
					}

					// Out-of-gas boundary must remain identical pre- and post-fork.
					_, oomGasLeft, oomErr := machine.Call(origin, tc.addr, tc.input, reqGas-1, new(uint256.Int))
					require.ErrorIs(t, oomErr, vm.ErrOutOfGas)
					require.Zero(t, oomGasLeft)

					// CALL, STATICCALL, DELEGATECALL from a contract must observe success=1 pre-fork and success=0 post-fork.
					addrByte := tc.addr[19]
					for opName, opcode := range map[string]byte{
						"CALL":         0xf1,
						"STATICCALL":   0xfa,
						"DELEGATECALL": 0xf4,
					} {
						var code []byte
						if opcode == 0xf1 {
							// CALL(gas=200000, addr, value=0, argOffset=0, argSize=CALLDATASIZE, retOffset=0, retSize=0)
							code = common.FromHex(fmt.Sprintf("365f5f375f5f365f5f60%02x62030d40f15f5260205ff3", addrByte))
						} else {
							// STATICCALL/DELEGATECALL(gas=200000, addr, argOffset=0, argSize=CALLDATASIZE, retOffset=0, retSize=0)
							code = common.FromHex(fmt.Sprintf("365f5f375f5f365f60%02x62030d40%02x5f5260205ff3", addrByte, opcode))
						}
						db.SetCode(contract, code)
						db.Prepare(rules, origin, common.Address{}, &contract, activePrecompileAddrs(rules, false), nil)
						resOut, _, callErr := machine.Call(origin, contract, tc.input, 400_000, new(uint256.Int))
						require.NoError(t, callErr, opName)
						require.Len(t, resOut, 32, opName)
						success := new(big.Int).SetBytes(resOut).Sign() != 0
						require.Equal(t, !disablePairings, success, "%s at %s", opName, tc.name)
					}
				})
			}

			// Non-pairing precompile (SHA256 at 0x02) must continue working.
			db.Prepare(rules, origin, common.Address{}, &contract, activePrecompileAddrs(rules, false), nil)
			shaOut, _, err := machine.Call(origin, sha256Addr, []byte("hello"), 100_000, new(uint256.Int))
			require.NoError(t, err)
			wantSha := sha256.Sum256([]byte("hello"))
			require.Equal(t, wantSha[:], shaOut)
		})
	}

	// Global geth precompile table must remain unmutated.
	rules := params.AllDevChainProtocolChanges.Rules(big.NewInt(10), true, 1)
	fresh := vm.ActivePrecompiledContracts(rules)
	for _, tc := range cases {
		_, isDisabled := fresh[tc.addr].(disabledPrecompile)
		require.False(t, isDisabled, "shared geth table mutated at %s", tc.addr)
	}
}

func TestPairingPrecompileSunsetAllEVMPaths(t *testing.T) {
	const forkHeight = uint64(6)
	cases := pairingPrecompileCases()
	caller := common.HexToAddress("0x1111111111111111111111111111111111111111")

	for _, gate := range []struct {
		name         string
		useBunkerNet bool
	}{
		{"BunkerNetBlockHeight", true},
		{"PairingSunsetBlockHeight", false},
	} {
		t.Run(gate.name, func(t *testing.T) {
			g := makePairingTestGenesis(forkHeight, gate.useBunkerNet)

			for _, height := range []uint64{forkHeight - 1, forkHeight} {
				disabled := height >= forkHeight
				t.Run(fmt.Sprintf("height_%d", height), func(t *testing.T) {
					// 1. ExecuteContract (executeInEVM path)
					t.Run("executeInEVM", func(t *testing.T) {
						ctrl := gomock.NewController(t)
						sm, err := initMockStateManager(ctrl)
						require.NoError(t, err)
						callerIo, err := address.FromBytes(caller[:])
						require.NoError(t, err)
						acc, err := accountutil.LoadOrCreateAccount(sm, callerIo)
						require.NoError(t, err)
						require.NoError(t, acc.AddBalance(unit.ConvertIotxToRau(10_000)))
						require.NoError(t, accountutil.StoreAccount(sm, callerIo, acc))

						for _, tc := range cases {
							t.Run(tc.name, func(t *testing.T) {
								ctx := makePairingEVMCtx(t, g, height, caller)
								toIo, err := address.FromBytes(tc.addr[:])
								require.NoError(t, err)
								loaded, err := accountutil.LoadAccount(sm, callerIo)
								require.NoError(t, err)
								elp := (&action.EnvelopeBuilder{}).
									SetNonce(loaded.PendingNonceConsideringFreshAccount()).
									SetGasPrice(big.NewInt(1)).
									SetGasLimit(2_000_000).
									SetAction(action.NewExecution(toIo.String(), big.NewInt(0), tc.input)).
									Build()
								out, receipt, err := ExecuteContract(ctx, sm, elp)
								require.NoError(t, err)
								if !disabled {
									require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
									require.Len(t, out, tc.wantLen)
								} else {
									require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrUnknown), receipt.Status)
									require.Empty(t, out)
								}
							})
						}
					})

					// 2. HandleSystemContractCall path
					t.Run("HandleSystemContractCall", func(t *testing.T) {
						ctrl := gomock.NewController(t)
						sm := initMockReadOnlyStateManager(ctrl)
						for _, tc := range cases {
							t.Run(tc.name, func(t *testing.T) {
								ctx := makePairingEVMCtx(t, g, height, caller)
								toIo, err := address.FromBytes(tc.addr[:])
								require.NoError(t, err)
								elp := (&action.EnvelopeBuilder{}).
									SetNonce(1).
									SetGasPrice(big.NewInt(1)).
									SetGasLimit(2_000_000).
									SetAction(action.NewExecution(toIo.String(), big.NewInt(0), tc.input)).
									Build()
								out, err := HandleSystemContractCall(ctx, sm, elp)
								if !disabled {
									require.NoError(t, err)
									require.Len(t, out, tc.wantLen)
								} else {
									require.ErrorIs(t, err, tc.wantErr)
									require.Empty(t, out)
								}
							})
						}
					})

					// 3. tracer.go:newEVM path
					t.Run("tracer_newEVM", func(t *testing.T) {
						ctrl := gomock.NewController(t)
						sm := initMockReadOnlyStateManager(ctrl)
						for _, tc := range cases {
							t.Run(tc.name, func(t *testing.T) {
								ctx := makePairingEVMCtx(t, g, height, caller)
								toIo, err := address.FromBytes(tc.addr[:])
								require.NoError(t, err)
								elp := (&action.EnvelopeBuilder{}).
									SetNonce(1).
									SetGasPrice(big.NewInt(1)).
									SetGasLimit(2_000_000).
									SetAction(action.NewExecution(toIo.String(), big.NewInt(0), tc.input)).
									Build()
								machine, err := newEVM(ctx, sm, elp)
								require.NoError(t, err)
								out, _, err := machine.Call(caller, tc.addr, tc.input, 1_000_000, new(uint256.Int))
								if !disabled {
									require.NoError(t, err)
									require.Len(t, out, tc.wantLen)
								} else {
									require.ErrorIs(t, err, tc.wantErr)
									require.Empty(t, out)
								}
							})
						}
					})
				})
			}
		})
	}
}

func TestBunkerNetAlsoDisablesKZGAcrossAllEVMPaths(t *testing.T) {
	blob := new(kzg4844.Blob)
	commitment, err := kzg4844.BlobToCommitment(blob)
	require.NoError(t, err)
	point := kzg4844.Point{}
	proof, claim, err := kzg4844.ComputeProof(blob, point)
	require.NoError(t, err)
	versionedHash := kzg4844.CalcBlobHashV1(sha256.New(), &commitment)
	input := append(append(append(append([]byte{}, versionedHash[:]...), point[:]...), claim[:]...), commitment[:]...)
	input = append(input, proof[:]...)

	const forkHeight = uint64(6)
	g := makePairingTestGenesis(forkHeight, true)
	caller := common.HexToAddress("0x1111111111111111111111111111111111111111")
	kzgIo, err := address.FromBytes(kzgPrecompileAddr[:])
	require.NoError(t, err)

	for _, height := range []uint64{forkHeight - 1, forkHeight} {
		disabled := height >= forkHeight
		t.Run(fmt.Sprintf("height_%d", height), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			sm := initMockReadOnlyStateManager(ctrl)
			ctx := makePairingEVMCtx(t, g, height, caller)
			elp := (&action.EnvelopeBuilder{}).
				SetNonce(1).
				SetGasPrice(big.NewInt(1)).
				SetGasLimit(500_000).
				SetAction(action.NewExecution(kzgIo.String(), big.NewInt(0), input)).
				Build()

			sysOut, sysErr := HandleSystemContractCall(ctx, sm, elp)
			if !disabled {
				require.NoError(t, sysErr)
				require.Len(t, sysOut, 64)
			} else {
				require.ErrorIs(t, sysErr, ErrKZGPrecompileDisabled)
				require.Empty(t, sysOut)
			}

			machine, err := newEVM(ctx, sm, elp)
			require.NoError(t, err)
			traceOut, _, traceErr := machine.Call(caller, kzgPrecompileAddr, input, 500_000, new(uint256.Int))
			if !disabled {
				require.NoError(t, traceErr)
				require.Len(t, traceOut, 64)
			} else {
				require.ErrorIs(t, traceErr, ErrKZGPrecompileDisabled)
				require.Empty(t, traceOut)
			}
		})
	}
}
