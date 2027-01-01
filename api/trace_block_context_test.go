// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_factory"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_poll"
)

func TestTraceBlockUsesParentHeightContext(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	sf := mock_factory.NewMockFactory(ctrl)
	core := &coreService{
		bc:       bc,
		sf:       sf,
		registry: protocol.NewRegistry(),
	}

	blk, err := block.NewTestingBuilder().
		SetHeight(42).
		SetPrevBlockHash(hash.ZeroHash256).
		SignAndBuild(identityset.PrivateKey(0))
	r.NoError(err)

	bc.EXPECT().ContextAtHeight(gomock.Any(), uint64(41)).Return(readTestContext(41), nil)
	bc.EXPECT().Genesis().Return(genesis.Default)
	sf.EXPECT().WorkingSetAtTransaction(gomock.Any(), uint64(42)).DoAndReturn(
		func(ctx context.Context, _ uint64, _ ...*action.SealedEnvelope) (protocol.StateManagerWithCloser, error) {
			bcCtx := protocol.MustGetBlockchainCtx(ctx)
			r.Equal(uint64(41), bcCtx.Tip.Height, "traceBlock must populate bcCtx.Tip from parent block H-1")
			blkCtx := protocol.MustGetBlockCtx(ctx)
			r.Equal(uint64(42), blkCtx.BlockHeight, "traceBlock must execute with BlockCtx.BlockHeight == H")
			return &mockWS{}, nil
		})

	_, _, _, err = core.traceBlock(context.Background(), &blk, nil)
	r.NoError(err)
}

func TestWithHeightNonArchiveRejectsHistoricalHeight(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	bc.EXPECT().TipHeight().Return(uint64(100)).AnyTimes()

	core := &coreService{
		bc:               bc,
		archiveSupported: false,
	}

	// Height 0 (latest) and current tip stay on the live core service.
	r.Same(core, core.WithHeight(0))
	r.Same(core, core.WithHeight(100))

	// Explicit historical height must return ErrArchiveNotSupported, not live tip state.
	histReader := core.WithHeight(50)
	_, _, err := histReader.Account(identityset.Address(0))
	r.ErrorIs(err, ErrArchiveNotSupported)

	elp := (&action.EnvelopeBuilder{}).
		SetAction(action.NewExecution(identityset.Address(1).String(), nil, nil)).
		Build()
	_, _, err = histReader.ReadContract(context.Background(), identityset.Address(0), elp)
	r.ErrorIs(err, ErrArchiveNotSupported)
}

func TestReaderWithHeightProtocolAccountPassesExplicitHeight(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	sf := mock_factory.NewMockFactory(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	pp := mock_poll.NewMockProtocol(ctrl)

	registry := protocol.NewRegistry()
	r.NoError(registry.Register("rewarding", pp))

	core := &coreService{
		bc:               bc,
		sf:               sf,
		dao:              dao,
		registry:         registry,
		archiveSupported: true,
		readCache:        NewReadCache(),
	}

	bc.EXPECT().TipHeight().Return(uint64(100)).AnyTimes()
	bc.EXPECT().Context(gomock.Any()).Return(readTestContext(100), nil)
	bc.EXPECT().Genesis().Return(genesis.Default)
	pp.EXPECT().Name().Return("rewarding").AnyTimes()

	ws := &mockWS{}
	sf.EXPECT().WorkingSetAtHeight(gomock.Any(), uint64(25)).DoAndReturn(
		func(ctx context.Context, h uint64) (protocol.StateManagerWithCloser, error) {
			blkCtx := protocol.MustGetBlockCtx(ctx)
			r.Equal(uint64(25), blkCtx.BlockHeight)
			return ws, nil
		})
	pp.EXPECT().ReadState(gomock.Any(), ws, []byte("TotalBalance")).Return([]byte("12345"), uint64(25), nil)
	dao.EXPECT().GetBlockHash(uint64(25)).Return(hash.ZeroHash256, nil)

	rewardAddr, err := address.FromString(address.RewardingPoolAddr)
	r.NoError(err)
	meta, blkID, err := core.WithHeight(25).Account(rewardAddr)
	r.NoError(err)
	r.Equal("12345", meta.Balance)
	r.Equal(uint64(25), blkID.Height)
}

func TestReadStateFutureAndHistoricalHeight(t *testing.T) {
	r := require.New(t)

	t.Run("rejects height greater than tip", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		pp := mock_poll.NewMockProtocol(ctrl)
		core := &coreService{
			bc:               bc,
			archiveSupported: true,
			readCache:        NewReadCache(),
		}
		bc.EXPECT().TipHeight().Return(uint64(10))

		_, _, err := core.readState(context.Background(), pp, "11", []byte("method"))
		r.Error(err)
		r.Equal(codes.InvalidArgument, status.Code(err))
	})

	t.Run("rejects historical height on non-archive node", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		pp := mock_poll.NewMockProtocol(ctrl)
		core := &coreService{
			bc:               bc,
			archiveSupported: false,
			readCache:        NewReadCache(),
		}
		bc.EXPECT().TipHeight().Return(uint64(10))

		_, _, err := core.readState(context.Background(), pp, "5", []byte("method"))
		r.ErrorIs(err, ErrArchiveNotSupported)
	})

	t.Run("uses requested height for BlockCtx and FeatureCtx on historical read", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		sf := mock_factory.NewMockFactory(ctrl)
		pp := mock_poll.NewMockProtocol(ctrl)
		core := &coreService{
			bc:               bc,
			sf:               sf,
			registry:         protocol.NewRegistry(),
			archiveSupported: true,
			readCache:        NewReadCache(),
		}
		g := genesis.Default
		g.HawaiiBlockHeight = 50
		bc.EXPECT().TipHeight().Return(uint64(100))
		bc.EXPECT().Context(gomock.Any()).Return(readTestContext(100), nil)
		bc.EXPECT().Genesis().Return(g)
		pp.EXPECT().Name().Return("poll")

		ws := &mockWS{}
		sf.EXPECT().WorkingSetAtHeight(gomock.Any(), uint64(20)).Return(ws, nil)
		pp.EXPECT().ReadState(gomock.Any(), ws, []byte("method")).DoAndReturn(
			func(ctx context.Context, _ protocol.StateReader, _ []byte, _ ...[]byte) ([]byte, uint64, error) {
				blkCtx := protocol.MustGetBlockCtx(ctx)
				r.Equal(uint64(20), blkCtx.BlockHeight, "historical readState must use requested height in BlockCtx")
				return []byte("ok"), uint64(20), nil
			})

		data, h, err := core.readState(context.Background(), pp, "20", []byte("method"))
		r.NoError(err)
		r.Equal([]byte("ok"), data)
		r.Equal(uint64(20), h)
	})
}
