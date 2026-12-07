// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestSimulationOutOfRangeAmounts checks that API simulations with a value of
// 2^256 or more, or a gas price whose product with the gas limit does not fit
// in 256 bits, are refused as invalid arguments before they reach the EVM's
// uint256 conversions.
func TestSimulationOutOfRangeAmounts(t *testing.T) {
	cs, _, _, _, cleanup := setupTestCoreService()
	defer cleanup()
	pow := func(n uint) *big.Int { return new(big.Int).Lsh(big.NewInt(1), n) }
	to := identityset.Address(28).String()
	for _, tc := range []struct {
		name     string
		value    *big.Int
		gasPrice *big.Int
	}{
		{"value 2^256", pow(256), big.NewInt(0)},
		{"gas price 2^250", big.NewInt(0), pow(250)},
		{"gas price 2^256", big.NewInt(0), pow(256)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			elp := (&action.EnvelopeBuilder{}).SetGasLimit(100000).SetGasPrice(tc.gasPrice).
				SetAction(action.NewExecution(to, tc.value, nil)).Build()
			var err error
			require.NotPanics(t, func() {
				_, _, err = cs.ReadContract(context.Background(), identityset.Address(27), elp)
			})
			require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
			require.NotPanics(t, func() {
				_, _, err = cs.EstimateExecutionGasConsumption(context.Background(), elp, identityset.Address(27))
			})
			require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		})
	}
	// A large gas price is accepted while gas * price still fits in 256 bits:
	// 2^192 * 100000 is a 209-bit fee. The simulation may fail for lack of
	// funds, but not as an out-of-range input.
	for _, price := range []*big.Int{pow(192), new(big.Int).Div(maxUint256, big.NewInt(100000))} {
		elp := (&action.EnvelopeBuilder{}).SetGasLimit(100000).SetGasPrice(price).
			SetAction(action.NewExecution(to, big.NewInt(0), nil)).Build()
		var err error
		require.NotPanics(t, func() {
			_, _, err = cs.ReadContract(context.Background(), identityset.Address(27), elp)
		})
		require.NotEqual(t, codes.InvalidArgument, status.Code(err), "price %d bits: %v", price.BitLen(), err)
		require.NoError(t, checkSimulationAmounts(elp))
	}
	// in-range values still simulate
	elp := (&action.EnvelopeBuilder{}).SetGasLimit(100000).SetGasPrice(big.NewInt(0)).
		SetAction(action.NewExecution(to, big.NewInt(0), nil)).Build()
	_, _, err := cs.ReadContract(context.Background(), identityset.Address(27), elp)
	require.NoError(t, err)
}
