// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_factory"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_poll"
)

func TestEpochMetaInvalidEpoch(t *testing.T) {
	for _, test := range []struct {
		name  string
		epoch uint64
		tip   uint64
		code  codes.Code
	}{
		{"zero", 0, 4, codes.InvalidArgument},
		{"future", 3, 4, codes.NotFound},
		{"genesis", 1, 0, codes.NotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			registry := protocol.NewRegistry()
			require.NoError(t, rolldpos.NewProtocol(2, 2, 1).Register(registry))
			bc.EXPECT().TipHeight().Return(test.tip).AnyTimes()
			core := &coreService{bc: bc, registry: registry}
			_, _, _, err := core.EpochMeta(test.epoch)
			require.Equal(t, test.code, status.Code(err))
		})
	}
}

func TestEpochMetaMissingState(t *testing.T) {
	for _, method := range []string{"ActiveBlockProducersByEpoch", "BlockProducersByEpoch"} {
		t.Run(method, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			sf := mock_factory.NewMockFactory(ctrl)
			pp := mock_poll.NewMockProtocol(ctrl)
			registry := protocol.NewRegistry()
			require.NoError(t, rolldpos.NewProtocol(2, 2, 1).Register(registry))
			require.NoError(t, registry.Register("poll", pp))
			core := &coreService{bc: bc, sf: sf, registry: registry, readCache: NewReadCache()}
			bc.EXPECT().TipHeight().Return(uint64(4)).AnyTimes()
			bc.EXPECT().Context(gomock.Any()).Return(readTestContext(4), nil).AnyTimes()
			bc.EXPECT().Genesis().Return(genesis.Default).AnyTimes()
			pp.EXPECT().Name().Return("poll").AnyTimes()
			pp.EXPECT().ReadState(gomock.Any(), sf, []byte("GetGravityChainStartHeight"), []byte("1")).Return([]byte("1"), uint64(4), nil)
			if method == "BlockProducersByEpoch" {
				candidates := state.CandidateList{}
				data, err := candidates.Serialize()
				require.NoError(t, err)
				pp.EXPECT().ReadState(gomock.Any(), sf, []byte("ActiveBlockProducersByEpoch"), []byte("1")).Return(data, uint64(1), nil)
				blk, _ := buildBlockWithActions(t, 0)
				bc.EXPECT().BlockHeaderByHeight(gomock.Any()).Return(&blk.Header, nil).Times(2)
			}
			pp.EXPECT().ReadState(gomock.Any(), sf, []byte(method), []byte("1")).Return(nil, uint64(0), state.ErrStateNotExist)
			_, _, _, err := core.EpochMeta(1)
			require.Equal(t, codes.NotFound, status.Code(err))
			require.ErrorContains(t, err, state.ErrStateNotExist.Error())
		})
	}
}
