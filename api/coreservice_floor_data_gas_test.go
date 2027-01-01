// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// floorDataGasAPI starts a chain past Yap (Prague, so the EIP-7623 data floor
// applies) with the next hardfork at gateHeight, mints one block, and returns
// its core service. With erigon the node keeps the Erigon history store, so
// simulations run on the Erigon state adapter.
func floorDataGasAPI(t *testing.T, gateHeight uint64, erigon bool) CoreService {
	r := require.New(t)
	cfg := newConfig()
	cfg.genesis.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&cfg.genesis.Blockchain)
	cfg.genesis.ToBeEnabledBlockHeight = gateHeight
	if erigon {
		cfg.chain.HistoryIndexPath = t.TempDir()
	}
	bc, dao, indexer, bfIndexer, sf, ap, registry, bfIndexFile, err := setupChain(cfg)
	r.NoError(err)
	t.Cleanup(func() { testutil.CleanupPath(bfIndexFile) })
	ctx := context.Background()
	r.NoError(bc.Start(ctx))
	t.Cleanup(func() { r.NoError(bc.Stop(ctx)) })
	// past the first block, so the base fee and the rules of the next block
	// are those of a running chain; calls run in block 2
	blk, err := bc.MintNewBlock(testutil.TimestampNow())
	r.NoError(err)
	r.NoError(bc.CommitBlock(blk))
	svr, err := newCoreService(cfg.api, bc, nil, sf, dao, indexer, bfIndexer, ap, registry)
	r.NoError(err)
	return svr
}

// floorDataGasLimits returns calldata with an intrinsic gas below its data
// floor, and the gas limits one below the intrinsic gas, one below the floor
// and at the floor
func floorDataGasLimits(t *testing.T) (data []byte, belowIntrinsic, belowFloor, atFloor uint64) {
	r := require.New(t)
	data = make([]byte, 100)
	intrinsic, err := action.NewExecution(identityset.Address(29).String(), big.NewInt(0), data).IntrinsicGas()
	r.NoError(err)
	floor, err := action.FloorDataGas(data)
	r.NoError(err)
	r.Less(intrinsic, floor)
	return data, intrinsic - 1, floor - 1, floor
}

// floorDataGasGates places the next hardfork relative to block 2, where the
// calls run: never, one block after it, at it, and before it
var floorDataGasGates = []struct {
	name       string
	gateHeight uint64
	active     bool
}{
	{"before the next hardfork", math.MaxUint64, false},
	{"one block before the next hardfork", 3, false},
	{"at the next hardfork height", 2, true},
	{"from the next hardfork", 1, true},
}

var floorDataGasBackends = []struct {
	name   string
	erigon bool
}{
	{"statedb", false},
	{"erigon", true},
}

// TestEthCallFloorDataGas sends eth_call, through the Web3 handler, and
// ReadContract, the core call the gRPC handler makes, with a gas limit below
// the intrinsic gas, below the EIP-7623 data floor and at the floor, on the
// statedb and the Erigon backend. A call below the floor is refused with the
// same error on both sides of the next hardfork, rather than reported as a
// successful "0x" once the EVM settles it as a failed receipt.
func TestEthCallFloorDataGas(t *testing.T) {
	data, belowIntrinsic, belowFloor, atFloor := floorDataGasLimits(t)
	errs := map[uint64]map[string]bool{}
	for _, backend := range floorDataGasBackends {
		for _, gate := range floorDataGasGates {
			t.Run(backend.name+"/"+gate.name, func(t *testing.T) {
				r := require.New(t)
				core := floorDataGasAPI(t, gate.gateHeight, backend.erigon)
				web3 := &web3Handler{coreService: core, batchRequestLimit: _defaultBatchRequestLimit}
				from := common.BytesToAddress(identityset.Address(28).Bytes()).Hex()
				to := common.BytesToAddress(identityset.Address(29).Bytes()).Hex()
				ethCall := func(gas uint64) (any, error) {
					in := gjson.Parse(fmt.Sprintf(`{"params":[{"from":%q,"to":%q,"gas":"0x%x","data":"0x%s"},"latest"]}`,
						from, to, gas, hex.EncodeToString(data)))
					return web3.call(context.Background(), &in)
				}
				readContract := func(gas uint64) (*iotextypes.Receipt, error) {
					elp := (&action.EnvelopeBuilder{}).SetAction(action.NewExecution(identityset.Address(29).String(), big.NewInt(0), data)).
						SetGasLimit(gas).Build()
					_, receipt, err := core.ReadContract(context.Background(), identityset.Address(28), elp)
					return receipt, err
				}

				for _, gas := range []uint64{belowIntrinsic, belowFloor} {
					ret, err := ethCall(gas)
					r.Error(err, "eth_call with gas %d returned %v", gas, ret)
					receipt, rcErr := readContract(gas)
					r.Error(rcErr, "ReadContract with gas %d returned %v", gas, receipt)
					r.Equal(err.Error(), rcErr.Error())
					if errs[gas] == nil {
						errs[gas] = map[string]bool{}
					}
					errs[gas][err.Error()] = true
				}
				ret, err := ethCall(belowIntrinsic)
				r.ErrorContains(err, "intrinsic", "%v", ret)
				ret, err = ethCall(belowFloor)
				r.ErrorContains(err, action.ErrFloorDataGas.Error(), "%v", ret)

				ret, err = ethCall(atFloor)
				r.NoError(err)
				r.Equal("0x", ret)
				receipt, err := readContract(atFloor)
				r.NoError(err)
				r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
				r.Equal(atFloor, receipt.GasConsumed)
			})
		}
	}
	// the same error text on both sides of the fork and on both backends
	for gas, e := range errs {
		require.Len(t, e, 1, "gas %d: %v", gas, e)
	}
}

// TestEstimateGasFloorDataGas checks that gas estimation lands on the data
// floor on both sides of the next hardfork: a trial below the floor counts as
// not enough gas whether it fails with an error or settles a failed receipt.
func TestEstimateGasFloorDataGas(t *testing.T) {
	data, _, _, atFloor := floorDataGasLimits(t)
	for _, gate := range floorDataGasGates {
		r := require.New(t)
		core := floorDataGasAPI(t, gate.gateHeight, false)
		elp := (&action.EnvelopeBuilder{}).SetAction(action.NewExecution(identityset.Address(29).String(), big.NewInt(0), data)).Build()
		gas, _, err := core.EstimateExecutionGasConsumption(context.Background(), elp, identityset.Address(28))
		r.NoError(err)
		r.Equal(atFloor, gas, gate.name)
	}
}

// TestTraceCallFloorDataGas traces calls with a gas limit below the intrinsic
// gas, below the data floor and at the floor, on the statedb and the Erigon
// backend. Below the intrinsic gas the call is refused either way, and at the
// floor it succeeds. Below the floor, before the next hardfork the call is
// refused. From it the EVM settles a failed receipt without running the call:
// the struct logger and the call tracer must report the failure and the gas,
// and the prestate tracer, which reports state only, the sender's prestate.
func TestTraceCallFloorDataGas(t *testing.T) {
	data, belowIntrinsic, belowFloor, atFloor := floorDataGasLimits(t)
	callTracer, prestateTracer := "callTracer", "prestateTracer"
	tracerCases := []struct {
		name   string
		config *tracers.TraceConfig
		check  func(r *require.Assertions, res json.RawMessage, gas uint64, failed bool)
	}{
		{"struct logger", nil, func(r *require.Assertions, res json.RawMessage, gas uint64, failed bool) {
			var out struct {
				Gas    uint64 `json:"gas"`
				Failed bool   `json:"failed"`
			}
			r.NoError(json.Unmarshal(res, &out))
			r.Equal(failed, out.Failed, string(res))
			r.Equal(gas, out.Gas, string(res))
		}},
		{"callTracer", &tracers.TraceConfig{Tracer: &callTracer}, func(r *require.Assertions, res json.RawMessage, gas uint64, failed bool) {
			var out struct {
				GasUsed string `json:"gasUsed"`
				Error   string `json:"error"`
				Type    string `json:"type"`
			}
			r.NoError(json.Unmarshal(res, &out))
			r.Equal("CALL", out.Type, string(res))
			r.Equal(failed, out.Error != "", string(res))
			r.Equal(fmt.Sprintf("0x%x", gas), out.GasUsed, string(res))
		}},
		{"prestateTracer", &tracers.TraceConfig{Tracer: &prestateTracer}, func(r *require.Assertions, res json.RawMessage, _ uint64, _ bool) {
			var out map[string]json.RawMessage
			r.NoError(json.Unmarshal(res, &out))
			// the sender's prestate is recorded
			r.Contains(out, "0x"+hex.EncodeToString(identityset.Address(28).Bytes()), string(res))
		}},
	}
	for _, backend := range floorDataGasBackends {
		for _, gate := range floorDataGasGates {
			t.Run(backend.name+"/"+gate.name, func(t *testing.T) {
				core := floorDataGasAPI(t, gate.gateHeight, backend.erigon)
				for _, tc := range tracerCases {
					for _, gas := range []uint64{belowIntrinsic, belowFloor, atFloor} {
						r := require.New(t)
						name := fmt.Sprintf("%s, gas %d", tc.name, gas)
						_, receipt, tracer, err := core.TraceCall(context.Background(), identityset.Address(28), 0,
							identityset.Address(29).String(), 0, big.NewInt(0), gas, data, tc.config)
						switch {
						case gas == belowIntrinsic:
							r.ErrorIs(err, action.ErrIntrinsicGas, name)
							continue
						case gas == belowFloor && !gate.active:
							r.ErrorIs(err, action.ErrFloorDataGas, name)
							continue
						}
						r.NoError(err, name)
						failed := gas == belowFloor
						wantStatus := uint64(iotextypes.ReceiptStatus_Success)
						if failed {
							wantStatus = uint64(iotextypes.ReceiptStatus_ErrOutOfGas)
						}
						r.Equal(wantStatus, receipt.Status, name)
						r.Equal(gas, receipt.GasConsumed, name)
						res, err := tracer.(*tracers.Tracer).GetResult()
						r.NoError(err, name)
						tc.check(r, res, gas, failed)
					}
				}
			})
		}
	}
}
