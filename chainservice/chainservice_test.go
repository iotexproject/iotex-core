// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/blocksync"
	"github.com/iotexproject/iotex-core/v2/consensus"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blocksync"
)

func TestChainService_Filter_NilHeader(t *testing.T) {
	r := require.New(t)
	cs := &ChainService{}

	cases := []struct {
		name string
		msg  *iotextypes.Block
	}{
		{"nil block", nil},
		{"nil header", &iotextypes.Block{Header: nil}},
		{"nil header core", &iotextypes.Block{Header: &iotextypes.BlockHeader{Core: nil}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r.NotPanics(func() {
				r.False(cs.Filter(iotexrpc.MessageType_BLOCK, tc.msg, 10))
			})
		})
	}

	// Non-BLOCK messages always pass without inspecting payload.
	r.True(cs.Filter(iotexrpc.MessageType_ACTION, nil, 10))
}

func TestChainService_ReportFullness_NilHeader(t *testing.T) {
	r := require.New(t)
	cs := &ChainService{}

	cases := []struct {
		name string
		msg  *iotextypes.Block
	}{
		{"nil block", nil},
		{"nil header", &iotextypes.Block{Header: nil}},
		{"nil header core", &iotextypes.Block{Header: &iotextypes.BlockHeader{Core: nil}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r.NotPanics(func() {
				cs.ReportFullness(nil, iotexrpc.MessageType_BLOCK, tc.msg, 0.5)
			})
		})
	}
}

func TestChainService_RejectsLossyTxContainer(t *testing.T) {
	r := require.New(t)
	const evmNetworkID = 4689
	unstake, err := action.NewUnstake(1, nil).EthData()
	r.NoError(err)
	// a staking call carrying value does not survive the conversion to a native action
	to := common.BytesToAddress(address.StakingProtocolAddrHash[:])
	tx := types.MustSignNewTx(identityset.PrivateKey(1).EcdsaPrivateKey().(*ecdsa.PrivateKey),
		types.LatestSignerForChainID(big.NewInt(evmNetworkID)), &types.DynamicFeeTx{
			ChainID: big.NewInt(evmNetworkID), Nonce: 1, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2),
			Gas: 100000, To: &to, Value: big.NewInt(1), Data: unstake,
		})
	raw, err := tx.MarshalBinary()
	r.NoError(err)
	_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
	r.NoError(err)
	pb := &iotextypes.Action{
		Core: &iotextypes.ActionCore{
			ChainID: 1,
			Action:  &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: raw}},
		},
		SenderPubKey: pubkey.Bytes(),
		Signature:    sig,
		Encoding:     iotextypes.Encoding_TX_CONTAINER,
	}

	newChainService := func(t *testing.T) *ChainService {
		ctrl := gomock.NewController(t)
		chain := mock_blockchain.NewMockBlockchain(ctrl)
		chain.EXPECT().EvmNetworkID().Return(uint32(evmNetworkID)).AnyTimes()
		ap := mock_actpool.NewMockActPool(ctrl)
		ap.EXPECT().BundlePool().Return(actpool.NewBundlePool(genesis.TestDefault())).AnyTimes()
		// no Add expected: the pool never sees the action
		return &ChainService{chain: chain, actpool: ap}
	}
	t.Run("HandleAction", func(t *testing.T) {
		require.ErrorIs(t, newChainService(t).HandleAction(context.Background(), pb), action.ErrInvalidAct)
	})
	t.Run("HandleBundle", func(t *testing.T) {
		bundle := &iotextypes.Bundle{Actions: []*iotextypes.Action{pb}}
		require.ErrorIs(t, newChainService(t).HandleBundle(context.Background(), bundle), action.ErrInvalidAct)
	})
}

func TestHandleBlockAuthenticatesBeforeBodyDecode(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(0)).AnyTimes()
	cs := &ChainService{chain: chain}
	pb := &iotextypes.Block{
		Header: &iotextypes.BlockHeader{
			Core:           &iotextypes.BlockHeaderCore{Height: 1, Timestamp: timestamppb.New(time.Unix(10, 0))},
			ProducerPubkey: identityset.PrivateKey(0).PublicKey().Bytes(),
		},
		Body: &iotextypes.BlockBody{Actions: make([]*iotextypes.Action, 10000)},
	}
	// No deserializer is needed to reject the unauthenticated body.
	require.EqualError(t, cs.HandleBlock(context.Background(), "peer", pb), "invalid block signature")
}

type headerCheckingConsensus struct {
	consensus.Consensus
	check func(*block.Header) error
}

func (c headerCheckingConsensus) ValidateBlockHeader(h *block.Header) error { return c.check(h) }

func TestValidateBlockBroadcastChecksEligibilityAndLookaheadBeforeBody(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	calls := 0
	cs := &ChainService{chain: chain, consensus: headerCheckingConsensus{check: func(h *block.Header) error {
		calls++
		require.Equal(t, uint64(11), h.Height())
		return errors.New("ineligible producer")
	}}}
	for _, height := range []uint64{9, 10, 11, 1000} {
		blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(height).SetTimestamp(time.Unix(10, 0)).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		pb := blk.ConvertToBlockPb()
		pb.Body.Actions = make([]*iotextypes.Action, 10000)
		if height <= 10 {
			require.EqualError(t, cs.ValidateBlockBroadcast(pb), "block height already committed")
		} else if height == 11 {
			require.EqualError(t, cs.ValidateBlockBroadcast(pb), "ineligible producer")
		} else {
			require.ErrorIs(t, cs.ValidateBlockBroadcast(pb), ErrBlockParentUnavailable)
		}
	}
	require.Equal(t, 1, calls)
}

func TestValidateBlockBroadcastActionLimitAndReplay(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	cs := &ChainService{chain: chain, consensus: headerCheckingConsensus{check: func(*block.Header) error { return nil }}}
	blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(11).SetTimestamp(time.Unix(10, 0)).SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	pb := blk.ConvertToBlockPb()
	pb.Body.Actions = make([]*iotextypes.Action, maxLiveBlockActions+1)
	require.EqualError(t, cs.ValidateBlockBroadcast(pb), "too many live block actions")
	// The rejected oversized message must not consume the header's attempt.
	pb.Body.Actions = pb.Body.Actions[:maxLiveBlockActions]
	require.NoError(t, cs.ValidateBlockBroadcast(pb))
	for i := 0; i < 10; i++ {
		require.ErrorIs(t, cs.ValidateBlockBroadcast(pb), ErrBlockAlreadySeen)
	}
	// The cache stays bounded even for a stream of authenticated headers.
	for i := 0; i < 256; i++ {
		next, err := block.NewBuilder(block.RunnableActions{}).SetHeight(11).SetTimestamp(time.Unix(int64(11+i), 0)).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		require.NoError(t, cs.ValidateBlockBroadcast(next.ConvertToBlockPb()))
	}
	require.Equal(t, 256, cs.broadcastHeaders.Len())
	require.NoError(t, cs.ValidateBlockBroadcast(pb)) // oldest entry was evicted
}

func TestHandleBlockAllowsOutOfOrderSync(t *testing.T) {
	ctrl := gomock.NewController(t)
	chain := mock_blockchain.NewMockBlockchain(ctrl)
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	chain.EXPECT().EvmNetworkID().Return(uint32(4689)).AnyTimes()
	chain.EXPECT().Context(gomock.Any()).DoAndReturn(func(ctx context.Context) (context.Context, error) { return ctx, nil }).AnyTimes()
	syncer := mock_blocksync.NewMockBlockSync(ctrl)
	cs := &ChainService{chain: chain, blocksync: syncer, consensus: headerCheckingConsensus{check: func(*block.Header) error {
		t.Fatal("unicast must not check eligibility against the local tip")
		return nil
	}}}
	for _, height := range []uint64{14, 13, 12, 11} {
		blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(height).SetTimestamp(time.Unix(10, 0)).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		syncer.EXPECT().ProcessBlock(gomock.Any(), "peer", gomock.Any()).DoAndReturn(func(_ context.Context, _ string, got *block.Block) error {
			require.Equal(t, height, got.Height())
			return nil
		})
		require.NoError(t, cs.HandleBlock(context.Background(), "peer", blk.ConvertToBlockPb()))
	}
}

func TestHandleBlockRejectsCommittedBeforeBody(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	cs := &ChainService{chain: chain}
	for _, height := range []uint64{9, 10} {
		blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(height).SetTimestamp(time.Unix(10, 0)).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		pb := blk.ConvertToBlockPb()
		pb.Body.Actions = make([]*iotextypes.Action, 50000)
		require.EqualError(t, cs.HandleBlock(context.Background(), "peer", pb), "block height already committed")
	}
}

func TestHandleBlockRecoversInvalidBroadcast(t *testing.T) {
	ctrl := gomock.NewController(t)
	chain := mock_blockchain.NewMockBlockchain(ctrl)
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	chain.EXPECT().EvmNetworkID().Return(uint32(4689)).Times(2)
	chain.EXPECT().Context(gomock.Any()).Return(context.Background(), nil)
	syncer := mock_blocksync.NewMockBlockSync(ctrl)
	syncer.EXPECT().ProcessBlock(gomock.Any(), "honest", gomock.Any()).Return(nil)
	cs := &ChainService{chain: chain, blocksync: syncer, consensus: headerCheckingConsensus{check: func(*block.Header) error { return nil }}}
	blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(11).SetTimestamp(time.Unix(10, 0)).SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	junk := blk.ConvertToBlockPb()
	junk.Body.Actions = []*iotextypes.Action{{}}
	require.NoError(t, cs.ValidateBlockBroadcast(junk))
	require.Error(t, cs.HandleBlock(context.Background(), "peer-a", junk))
	require.ErrorIs(t, cs.ValidateBlockBroadcast(junk), ErrBlockAlreadySeen)
	require.NoError(t, cs.HandleBlock(context.Background(), "honest", blk.ConvertToBlockPb()))
}

func TestValidateConsensusBroadcastDropsStaleAndOversizedProposals(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	cs := &ChainService{chain: chain}
	proposal := func(height uint64, n int) *iotextypes.ConsensusMessage {
		return &iotextypes.ConsensusMessage{
			Height: height,
			Msg: &iotextypes.ConsensusMessage_BlockProposal{BlockProposal: &iotextypes.BlockProposal{
				Block: &iotextypes.Block{Body: &iotextypes.BlockBody{Actions: make([]*iotextypes.Action, n)}},
			}},
		}
	}
	// A replayed proposal for a committed height is ignored before relay.
	require.ErrorIs(t, cs.ValidateConsensusBroadcast(proposal(10, 1)), ErrConsensusMessageCommitted)
	require.ErrorIs(t, cs.ValidateConsensusBroadcast(&iotextypes.ConsensusMessage{Height: 9}), ErrConsensusMessageCommitted)
	// An oversized live proposal is rejected before relay.
	require.EqualError(t, cs.ValidateConsensusBroadcast(proposal(11, maxLiveBlockActions+1)), "too many live block actions")
	require.NoError(t, cs.ValidateConsensusBroadcast(proposal(11, maxLiveBlockActions)))
	require.NoError(t, cs.ValidateConsensusBroadcast(&iotextypes.ConsensusMessage{Height: 11}))
}

type proposalCheckingConsensus struct {
	consensus.Consensus
	check func(*iotextypes.ConsensusMessage) error
}

func (c proposalCheckingConsensus) ValidateProposalBroadcast(m *iotextypes.ConsensusMessage) error {
	return c.check(m)
}

func TestValidateConsensusBroadcastAuthenticatesProposal(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	calls := 0
	cs := &ChainService{chain: chain, consensus: proposalCheckingConsensus{check: func(m *iotextypes.ConsensusMessage) error {
		calls++
		return errors.New("failed to verify signature in endorsement")
	}}}
	err := cs.ValidateConsensusBroadcast(&iotextypes.ConsensusMessage{Height: 11})
	require.ErrorIs(t, err, ErrConsensusProposalUnauthenticated)
	require.Contains(t, err.Error(), "failed to verify signature in endorsement")
	// Committed heights are dropped before authentication.
	require.ErrorIs(t, cs.ValidateConsensusBroadcast(&iotextypes.ConsensusMessage{Height: 10}), ErrConsensusMessageCommitted)
	require.Equal(t, 1, calls)
}

type observingBlockSync struct {
	blocksync.BlockSync
	observed []uint64
}

func (o *observingBlockSync) ObserveHeight(h uint64) { o.observed = append(o.observed, h) }

func TestValidateBlockBroadcastReportsAheadHeightToSync(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	bs := &observingBlockSync{}
	cs := &ChainService{chain: chain, blocksync: bs, consensus: headerCheckingConsensus{check: func(*block.Header) error { return nil }}}
	for _, height := range []uint64{9, 11, 1000} {
		blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(height).SetTimestamp(time.Unix(10, 0)).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		_ = cs.ValidateBlockBroadcast(blk.ConvertToBlockPb())
	}
	unsigned := &iotextypes.Block{Header: &iotextypes.BlockHeader{
		Core:           &iotextypes.BlockHeaderCore{Height: 2000, Timestamp: timestamppb.New(time.Unix(10, 0))},
		ProducerPubkey: identityset.PrivateKey(0).PublicKey().Bytes(),
	}}
	require.EqualError(t, cs.ValidateBlockBroadcast(unsigned), "invalid block signature")
	// Only the signed header that is ahead of the parent is reported.
	require.Equal(t, []uint64{1000}, bs.observed)
}
