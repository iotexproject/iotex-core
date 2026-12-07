// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"fmt"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
)

func TestTransactionByBlockIndexLookupResults(t *testing.T) {
	lookupErr := errors.New("block lookup failed")
	for _, method := range []string{"hash", "number"} {
		for _, test := range []struct {
			name string
			blk  *apitypes.BlockWithReceipts
			err  error
			want error
		}{
			{name: "lookup error", err: lookupErr, want: lookupErr},
			{name: "not found", err: errors.Wrap(ErrNotFound, "block")},
			{name: "nil block"},
			{name: "nil block body", blk: &apitypes.BlockWithReceipts{}},
			{name: "missing receipts", blk: &apitypes.BlockWithReceipts{Block: &block.Block{}}},
			{name: "missing actions", blk: &apitypes.BlockWithReceipts{Block: &block.Block{}, Receipts: []*action.Receipt{{}}}},
		} {
			t.Run(method+"/"+test.name, func(t *testing.T) {
				core := NewMockCoreService(gomock.NewController(t))
				svr := &web3Handler{coreService: core}
				var result interface{}
				var err error
				require.NotPanics(t, func() {
					if method == "hash" {
						core.EXPECT().BlockByHash(gomock.Any()).Return(test.blk, test.err)
						in := gjson.Parse(`{"params":["0x0000000000000000000000000000000000000000000000000000000000000000","0x0"]}`)
						result, err = svr.getTransactionByBlockHashAndIndex(&in)
					} else {
						core.EXPECT().BlockByHeight(uint64(1)).Return(test.blk, test.err)
						in := gjson.Parse(`{"params":["0x1","0x0"]}`)
						result, err = svr.getTransactionByBlockNumberAndIndex(&in)
					}
				})
				require.ErrorIs(t, err, test.want)
				require.Nil(t, result)
			})
		}
	}
}

func TestTransactionByBlockHashAndIndexMalformedHash(t *testing.T) {
	core := NewMockCoreService(gomock.NewController(t))
	svr := &web3Handler{coreService: core}
	_, hashErr := hash.HexStringToHash256("invalid")
	require.Error(t, hashErr)
	core.EXPECT().BlockByHash("invalid").Return(nil, hashErr)
	in := gjson.Parse(`{"params":["0xinvalid","0x0"]}`)
	require.NotPanics(t, func() {
		result, err := svr.getTransactionByBlockHashAndIndex(&in)
		require.ErrorIs(t, err, hashErr)
		require.Nil(t, result)
	})
}

func TestTraceBlockByNumberBlockTags(t *testing.T) {
	for _, tag := range []string{"latest", "pending", "safe", "finalized", "0x0", "0x5"} {
		t.Run(tag, func(t *testing.T) {
			core := NewMockCoreService(gomock.NewController(t))
			svr := &web3Handler{coreService: core}
			height := uint64(12)
			switch tag {
			case "0x0":
				height = 0
			case "0x5":
				height = 5
			default:
				core.EXPECT().TipHeight().Return(height)
			}
			core.EXPECT().TraceBlockByNumber(gomock.Any(), height, gomock.Any()).Return(nil, nil, "trace result", nil)
			in := gjson.Parse(fmt.Sprintf(`{"params":[%q]}`, tag))
			result, err := svr.traceBlockByNumber(context.Background(), &in)
			require.NoError(t, err)
			require.Equal(t, "trace result", result)
		})
	}
}

func TestTraceBlockInvalidHeader(t *testing.T) {
	genesis, err := block.NewTestingBuilder().SetHeight(0).SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	unsigned := &block.Block{Header: block.NewBuilder(block.RunnableActions{}).SetHeight(1).GetCurrentBlockHeader()}
	for _, test := range []struct {
		name string
		blk  *block.Block
		want string
	}{
		{"genesis", &genesis, "tracing genesis block is not supported"},
		{"genesis without public key", &block.Block{}, "tracing genesis block is not supported"},
		{"missing public key", unsigned, "block public key is nil"},
		{"nil block", nil, "block is nil"},
	} {
		for _, method := range []string{"number", "hash"} {
			t.Run(test.name+"/"+method, func(t *testing.T) {
				dao := mock_blockdao.NewMockBlockDAO(gomock.NewController(t))
				core := &coreService{dao: dao}
				svr := &web3Handler{coreService: core}
				require.NotPanics(t, func() {
					var result any
					var err error
					if method == "number" {
						height := uint64(0)
						if test.blk != nil {
							height = test.blk.Height()
						}
						dao.EXPECT().GetBlockByHeight(height).Return(test.blk, nil)
						in := gjson.Parse(fmt.Sprintf(`{"params":[%q]}`, uint64ToHex(height)))
						result, err = svr.traceBlockByNumber(context.Background(), &in)
					} else {
						dao.EXPECT().GetBlock(hash.ZeroHash256).Return(test.blk, nil)
						_, _, result, err = core.TraceBlockByHash(context.Background(), fmt.Sprintf("0x%x", hash.ZeroHash256), nil)
					}
					require.Equal(t, codes.InvalidArgument, status.Code(err))
					require.Equal(t, test.want, status.Convert(err).Message())
					require.Nil(t, result)
				})
			})
		}
	}
}
