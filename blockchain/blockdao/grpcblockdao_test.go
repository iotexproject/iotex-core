// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockdao

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao/blockdaopb"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type ctxCheckBlockDAOClient struct {
	blockdaopb.BlockDAOServiceClient
	heightCtx context.Context
	blockCtx  context.Context
	blk       *block.Block
}

func (c *ctxCheckBlockDAOClient) Height(ctx context.Context, _ *emptypb.Empty, _ ...grpc.CallOption) (*blockdaopb.BlockHeightResponse, error) {
	c.heightCtx = ctx
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &blockdaopb.BlockHeightResponse{Height: 5}, nil
}

func (c *ctxCheckBlockDAOClient) GetBlockByHeight(ctx context.Context, _ *blockdaopb.BlockHeightRequest, _ ...grpc.CallOption) (*blockdaopb.GetBlockResponse, error) {
	c.blockCtx = ctx
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &blockdaopb.GetBlockResponse{Block: c.blk.ConvertToBlockPb()}, nil
}

func TestGrpcBlockDAOThreadsContext(t *testing.T) {
	r := require.New(t)
	blk, err := block.NewTestingBuilder().
		SetHeight(1).
		SetTimeStamp(time.Now()).
		SignAndBuild(identityset.PrivateKey(0))
	r.NoError(err)

	client := &ctxCheckBlockDAOClient{blk: &blk}
	gbd := &grpcBlockDAO{
		client:       client,
		deserializer: block.NewDeserializer(0),
		cache:        newMemoryDao(16),
	}

	type ctxKey struct{}
	baseCtx := context.WithValue(context.Background(), ctxKey{}, "trace-val")

	h, err := gbd.rpcHeight(baseCtx)
	r.NoError(err)
	r.Equal(uint64(5), h)
	r.Equal("trace-val", client.heightCtx.Value(ctxKey{}))

	gotBlk, err := gbd.blockByHeight(baseCtx, 1)
	r.NoError(err)
	r.Equal(uint64(1), gotBlk.Height())
	r.Equal("trace-val", client.blockCtx.Value(ctxKey{}))

	// Canceled context must propagate into rpcHeight (via PutBlock) and blockByHeight.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err = gbd.PutBlock(canceledCtx, &block.Block{})
	r.ErrorIs(err, context.Canceled)

	_, err = gbd.blockByHeight(canceledCtx, 1)
	r.ErrorIs(err, context.Canceled)
}
