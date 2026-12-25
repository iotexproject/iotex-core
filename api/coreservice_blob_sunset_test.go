// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
)

// TestEstimateGasForActionBlobSunset checks that gas estimation refuses a
// blob-carrying action once the block after the tip is past the blob sunset,
// whatever its payload. A transfer payload is estimated without simulation,
// so the simulation's own gate does not cover it.
func TestEstimateGasForActionBlobSunset(t *testing.T) {
	g := genesis.TestDefault()
	g.ToBeEnabledBlockHeight = 6
	blob := action.NewBlobTx(1, 1, 100000, big.NewInt(1), big.NewInt(1), nil,
		action.NewBlobTxData(uint256.NewInt(1), []common.Hash{{1}}, nil))
	selp, err := action.Sign(action.NewEnvelope(blob, action.NewTransfer(big.NewInt(1), identityset.Address(2).String(), nil)), identityset.PrivateKey(1))
	require.NoError(t, err)
	require.True(t, selp.HasBlob())
	for _, tc := range []struct {
		name string
		tip  uint64 // the next block is tip+1
	}{
		{"fork-1", g.ToBeEnabledBlockHeight - 2},
		{"fork", g.ToBeEnabledBlockHeight - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			bc := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
			bc.EXPECT().EvmNetworkID().Return(uint32(4690)).AnyTimes()
			bc.EXPECT().Genesis().Return(g).AnyTimes()
			bc.EXPECT().TipHeight().Return(tc.tip).AnyTimes()
			core := &coreService{bc: bc}
			gas, err := core.EstimateGasForAction(context.Background(), selp.Proto())
			if tc.tip+1 < g.ToBeEnabledBlockHeight {
				r.NoError(err)
				intrinsic, err := selp.IntrinsicGas()
				r.NoError(err)
				r.Equal(intrinsic, gas)
				return
			}
			r.Equal(codes.InvalidArgument, status.Code(err))
			r.ErrorContains(err, "blob transaction is disabled")
			r.Zero(gas)
		})
	}
}
