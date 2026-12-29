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
// applies) with the next hardfork at gateHeight, and returns its core service
func floorDataGasAPI(t *testing.T, gateHeight uint64) CoreService {
	r := require.New(t)
	cfg := newConfig()
	cfg.genesis.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&cfg.genesis.Blockchain)
	cfg.genesis.ToBeEnabledBlockHeight = gateHeight
	bc, dao, indexer, bfIndexer, sf, ap, registry, bfIndexFile, err := setupChain(cfg)
	r.NoError(err)
	t.Cleanup(func() { testutil.CleanupPath(bfIndexFile) })
	ctx := context.Background()
	r.NoError(bc.Start(ctx))
	t.Cleanup(func() { r.NoError(bc.Stop(ctx)) })
	// past the first block, so the base fee and the rules of the next block
	// are those of a running chain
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

var floorDataGasGates = []struct {
	name       string
	gateHeight uint64
}{
	{"before the next hardfork", math.MaxUint64},
	{"from the next hardfork", 1},
}

// TestEthCallFloorDataGas sends eth_call (and the gRPC ReadContract it rides
// on) with a gas limit below the intrinsic gas, below the EIP-7623 data floor
// and at the floor. A call below the floor is refused with the same error on
// both sides of the next hardfork, rather than reported as a successful "0x"
// once the EVM settles it as a failed receipt.
func TestEthCallFloorDataGas(t *testing.T) {
	data, belowIntrinsic, belowFloor, atFloor := floorDataGasLimits(t)
	errs := map[uint64][]string{}
	for _, gate := range floorDataGasGates {
		t.Run(gate.name, func(t *testing.T) {
			r := require.New(t)
			core := floorDataGasAPI(t, gate.gateHeight)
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
				errs[gas] = append(errs[gas], err.Error())
			}
			r.Contains(errs[belowFloor][len(errs[belowFloor])-1], action.ErrFloorDataGas.Error())

			ret, err := ethCall(atFloor)
			r.NoError(err)
			r.Equal("0x", ret)
			receipt, err := readContract(atFloor)
			r.NoError(err)
			r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
		})
	}
	// the same error text on both sides of the fork
	for gas, e := range errs {
		require.Len(t, e, 2)
		require.Equal(t, e[0], e[1], "gas %d", gas)
	}
}

// TestEstimateGasFloorDataGas checks that gas estimation lands on the data
// floor on both sides of the next hardfork: a trial below the floor counts as
// not enough gas whether it fails with an error or settles a failed receipt.
func TestEstimateGasFloorDataGas(t *testing.T) {
	data, _, _, atFloor := floorDataGasLimits(t)
	var estimates []uint64
	for _, gate := range floorDataGasGates {
		r := require.New(t)
		core := floorDataGasAPI(t, gate.gateHeight)
		elp := (&action.EnvelopeBuilder{}).SetAction(action.NewExecution(identityset.Address(29).String(), big.NewInt(0), data)).Build()
		gas, _, err := core.EstimateExecutionGasConsumption(context.Background(), elp, identityset.Address(28))
		r.NoError(err)
		r.Equal(atFloor, gas, gate.name)
		estimates = append(estimates, gas)
	}
	require.Equal(t, estimates[0], estimates[1])
}

// TestTraceCallFloorDataGas traces a call whose gas limit is below the data
// floor. Before the next hardfork the call is refused. From it, the EVM
// settles a failed receipt without running the call, and every tracer must
// still see a paired start and end and report the failure and the gas.
func TestTraceCallFloorDataGas(t *testing.T) {
	data, _, belowFloor, _ := floorDataGasLimits(t)
	callTracer, prestateTracer := "callTracer", "prestateTracer"
	for _, gate := range floorDataGasGates {
		for _, tc := range []struct {
			name   string
			config *tracers.TraceConfig
			check  func(r *require.Assertions, res json.RawMessage)
		}{
			{"struct logger", nil, func(r *require.Assertions, res json.RawMessage) {
				var out struct {
					Gas    uint64 `json:"gas"`
					Failed bool   `json:"failed"`
				}
				r.NoError(json.Unmarshal(res, &out))
				r.True(out.Failed, string(res))
				r.Equal(belowFloor, out.Gas, string(res))
			}},
			{"callTracer", &tracers.TraceConfig{Tracer: &callTracer}, func(r *require.Assertions, res json.RawMessage) {
				var out struct {
					GasUsed string `json:"gasUsed"`
					Error   string `json:"error"`
					Type    string `json:"type"`
				}
				r.NoError(json.Unmarshal(res, &out))
				r.Equal("CALL", out.Type, string(res))
				r.NotEmpty(out.Error, string(res))
				r.Equal(fmt.Sprintf("0x%x", belowFloor), out.GasUsed, string(res))
			}},
			{"prestateTracer", &tracers.TraceConfig{Tracer: &prestateTracer}, func(r *require.Assertions, res json.RawMessage) {
				var out map[string]json.RawMessage
				r.NoError(json.Unmarshal(res, &out))
				// the sender's prestate is recorded
				r.Contains(out, "0x"+hex.EncodeToString(identityset.Address(28).Bytes()), string(res))
			}},
		} {
			t.Run(gate.name+"/"+tc.name, func(t *testing.T) {
				r := require.New(t)
				core := floorDataGasAPI(t, gate.gateHeight)
				_, receipt, tracer, err := core.TraceCall(context.Background(), identityset.Address(28), 0,
					identityset.Address(29).String(), 0, big.NewInt(0), belowFloor, data, tc.config)
				if gate.gateHeight == math.MaxUint64 {
					r.ErrorIs(err, action.ErrFloorDataGas)
					return
				}
				r.NoError(err)
				r.Equal(uint64(iotextypes.ReceiptStatus_ErrOutOfGas), receipt.Status)
				r.Equal(belowFloor, receipt.GasConsumed)
				res, err := tracer.(*tracers.Tracer).GetResult()
				r.NoError(err)
				tc.check(r, res)
			})
		}
	}
}
