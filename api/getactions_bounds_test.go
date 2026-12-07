// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"math"
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockindex"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockindex"
)

func TestGetActionsByteBudget(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		size := 10
		if oversized {
			size = maxGRPCSendMsgBytes / 2
		}
		selp, err := action.SignedTransfer(identityset.Address(1).String(), identityset.PrivateKey(0), 1, big.NewInt(1), make([]byte, size), 100, big.NewInt(1))
		require.NoError(t, err)
		h, err := selp.Hash()
		require.NoError(t, err)
		blk, err := block.NewTestingBuilder().AddActions(selp).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		receipt := &action.Receipt{ActionHash: h}
		for _, path := range []string{"Actions", "index", "address", "unconfirmed", "block", "reverse", "pool"} {
			name := path + "/normal"
			if oversized {
				name = path + "/oversized"
			}
			t.Run(name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				index := mock_blockindex.NewMockIndexer(ctrl)
				dao := mock_blockdao.NewMockBlockDAO(ctrl)
				pool := mock_actpool.NewMockActPool(ctrl)
				core := &coreService{indexer: index, dao: dao, ap: pool, cfg: Config{RangeQueryLimit: math.MaxUint64}}
				// A third action must never be fetched or converted when two exceed the budget.
				n := 2
				if oversized {
					n = 3
				}
				hashes := make([][]byte, n)
				for i := range hashes {
					hashes[i] = h[:]
				}
				var result []*iotexapi.ActionInfo
				var err error
				if path == "Actions" || path == "index" || path == "address" {
					index.EXPECT().GetActionIndex(h[:]).Return(&blockindex.ActionIndex{}, nil).Times(2)
					dao.EXPECT().GetBlockByHeight(uint64(0)).Return(&blk, nil).Times(2)
					dao.EXPECT().Header(gomock.Any()).Return(&blk.Header, nil).Times(2)
					dao.EXPECT().GetReceipts(uint64(0)).Return([]*action.Receipt{receipt}, nil).Times(2)
				}
				switch path {
				case "Actions", "index":
					index.EXPECT().GetActionHashFromIndex(uint64(0), uint64(n)).Return(hashes, nil)
					if path == "Actions" {
						index.EXPECT().GetTotalActions().Return(uint64(n), nil)
						result, err = core.Actions(0, uint64(n))
					} else {
						result, err = core.getActionsFromIndex(0, uint64(n))
					}
				case "address":
					index.EXPECT().GetActionsByAddress(hash.BytesToHash160(identityset.Address(1).Bytes()), uint64(0), uint64(n)).Return(hashes, nil)
					result, err = core.ActionsByAddress(identityset.Address(1), 0, uint64(n))
				case "unconfirmed":
					acts := []*action.SealedEnvelope{selp, selp}
					if oversized {
						acts = append(acts, nil)
					}
					pool.EXPECT().GetUnconfirmedActs("address").Return(acts)
					result, err = core.UnconfirmedActionsByAddress("address", 0, uint64(n))
				case "block", "reverse":
					b := blk
					b.Actions = []*action.SealedEnvelope{selp, selp}
					if oversized {
						b.Actions = append(b.Actions, nil)
					}
					if path == "block" {
						result, err = actionsInBlock(context.Background(), &b, []*action.Receipt{receipt, receipt, receipt}, 0, uint64(n))
					} else {
						dao.EXPECT().GetReceipts(uint64(0)).Return([]*action.Receipt{receipt}, nil)
						var budget int
						result, err = core.reverseActionsInBlockWithContext(context.Background(), &b, 0, uint64(n), &budget)
					}
				case "pool":
					mock := NewMockCoreService(ctrl)
					acts := []*action.SealedEnvelope{selp, selp}
					if oversized {
						acts = append(acts, nil)
					}
					mock.EXPECT().ActionsInActPool(gomock.Any()).Return(acts, nil)
					response, e := newGRPCHandler(mock).GetActPoolActions(context.Background(), &iotexapi.GetActPoolActionsRequest{})
					err = e
					if !oversized {
						require.Len(t, response.Actions, 2)
					}
				}
				if oversized {
					require.Equal(t, codes.ResourceExhausted, status.Code(err))
					require.Nil(t, result)
				} else {
					require.NoError(t, err)
					if path != "pool" {
						require.Len(t, result, 2)
					}
				}
			})
		}
	}
}

func TestGetActionsContextAndStatus(t *testing.T) {
	request := &iotexapi.GetActionsRequest{Lookup: &iotexapi.GetActionsRequest_ByIndex{ByIndex: &iotexapi.GetActionsByIndexRequest{Count: 2}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := newGRPCHandler(&coreService{}).GetActions(ctx, request)
	require.Equal(t, codes.Canceled, status.Code(err))
	for _, code := range []codes.Code{codes.ResourceExhausted, codes.Canceled, codes.DeadlineExceeded} {
		mock := NewMockCoreService(gomock.NewController(t))
		mock.EXPECT().Actions(uint64(0), uint64(2)).Return(nil, status.Error(code, "stopped"))
		_, err := newGRPCHandler(mock).GetActions(context.Background(), request)
		require.Equal(t, code, status.Code(err))
	}
	// Cancellation after reading the index must stop before any action lookup.
	index := mock_blockindex.NewMockIndexer(gomock.NewController(t))
	core := &coreService{indexer: index, cfg: Config{RangeQueryLimit: 2}}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	index.EXPECT().GetTotalActions().Return(uint64(2), nil)
	index.EXPECT().GetActionHashFromIndex(uint64(0), uint64(2)).DoAndReturn(func(uint64, uint64) ([][]byte, error) { cancel(); return [][]byte{{1}, {2}}, nil })
	_, err = newGRPCHandler(core).GetActions(ctx, request)
	require.Equal(t, codes.Canceled, status.Code(err))
}

func TestGetActionsUnconfirmedOverflow(t *testing.T) {
	pool := mock_actpool.NewMockActPool(gomock.NewController(t))
	blk, _ := buildBlockWithActions(t, 2)
	pool.EXPECT().GetUnconfirmedActs("address").Return(blk.Actions)
	core := &coreService{ap: pool, cfg: Config{RangeQueryLimit: math.MaxUint64}}
	result, err := core.UnconfirmedActionsByAddress("address", 1, math.MaxUint64)
	require.NoError(t, err)
	require.Len(t, result, 1)
}

func TestGetActionsCanceledHelpers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	core := &coreService{}
	readers := []func() ([]*iotexapi.ActionInfo, error){
		func() ([]*iotexapi.ActionInfo, error) { return core.actionsWithContext(ctx, 0, 1) },
		func() ([]*iotexapi.ActionInfo, error) { return core.getActionsFromIndexWithContext(ctx, 0, 1) },
		func() ([]*iotexapi.ActionInfo, error) { return core.actionsByAddressWithContext(ctx, nil, 0, 1) },
		func() ([]*iotexapi.ActionInfo, error) {
			return core.unconfirmedActionsByAddressWithContext(ctx, "", 0, 1)
		},
		func() ([]*iotexapi.ActionInfo, error) { return actionsInBlock(ctx, nil, nil, 0, 1) },
	}
	for _, read := range readers {
		result, err := read()
		require.Nil(t, result)
		require.Equal(t, codes.Canceled, status.Code(err))
	}
	_, err := newGRPCHandler(nil).GetActPoolActions(ctx, &iotexapi.GetActPoolActionsRequest{})
	require.Equal(t, codes.Canceled, status.Code(err))
}
