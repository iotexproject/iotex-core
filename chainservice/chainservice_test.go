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
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/blocksync"
	"github.com/iotexproject/iotex-core/v2/consensus"
	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/dispatcher"
	"github.com/iotexproject/iotex-core/v2/p2p"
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
	cs := &ChainService{chain: chain, blocksync: &matchingBlockSync{BlockSync: syncer}, consensus: headerCheckingConsensus{check: func(*block.Header) error {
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
	cs := &ChainService{chain: chain, blocksync: &matchingBlockSync{BlockSync: syncer}, consensus: headerCheckingConsensus{check: func(*block.Header) error { return nil }}}
	blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(11).SetTimestamp(time.Unix(10, 0)).SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	junk := blk.ConvertToBlockPb()
	junk.Body.Actions = []*iotextypes.Action{{}}
	require.NoError(t, cs.ValidateBlockBroadcast(junk))
	require.Error(t, cs.HandleBlock(dispatcher.WithBlockBroadcast(context.Background()), "peer-a", junk))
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
	require.ErrorIs(t, cs.ValidateConsensusBroadcast(proposal(9, 0)), ErrConsensusMessageCommitted)
	// An oversized live proposal is rejected before relay.
	require.EqualError(t, cs.ValidateConsensusBroadcast(proposal(11, maxLiveBlockActions+1)), "too many live block actions")
	require.NoError(t, cs.ValidateConsensusBroadcast(proposal(11, maxLiveBlockActions)))
	require.ErrorIs(t, cs.ValidateConsensusBroadcast(&iotextypes.ConsensusMessage{Height: 11}), ErrConsensusProposalUnauthenticated)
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
	err := cs.ValidateConsensusBroadcast(&iotextypes.ConsensusMessage{Height: 11, Msg: &iotextypes.ConsensusMessage_BlockProposal{BlockProposal: &iotextypes.BlockProposal{}}})
	require.ErrorIs(t, err, ErrConsensusProposalUnauthenticated)
	require.Contains(t, err.Error(), "failed to verify signature in endorsement")
	// Committed heights are dropped before authentication.
	require.ErrorIs(t, cs.ValidateConsensusBroadcast(&iotextypes.ConsensusMessage{Height: 10, Msg: &iotextypes.ConsensusMessage_BlockProposal{BlockProposal: &iotextypes.BlockProposal{}}}), ErrConsensusMessageCommitted)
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

// Explicit opt-in for unit tests that exercise delivery after request matching.
type matchingBlockSync struct{ blocksync.BlockSync }

func (*matchingBlockSync) MatchesPendingRequest(peer string, height uint64) bool {
	return peer == "peer" || peer == "honest"
}

func TestHandleBlockUnsolicitedBeforeDecode(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	// No EvmNetworkID expectation: even entering the decode path fails the test.
	blk, err := block.NewTestingBuilder().SetHeight(12).SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	transfer := action.NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)
	act, err := action.Sign((&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(10000).SetGasPrice(big.NewInt(1)).SetAction(transfer).Build(), identityset.PrivateKey(0))
	require.NoError(t, err)
	pb := blk.ConvertToBlockPb()
	for i := 0; i < 9999; i++ {
		pb.Body.Actions = append(pb.Body.Actions, act.Proto())
	}
	for _, syncer := range []blocksync.BlockSync{nil, mock_blocksync.NewMockBlockSync(gomock.NewController(t)), blocksync.NewDummyBlockSyncer(), &matchingBlockSync{}} {
		cs := &ChainService{chain: chain, blocksync: syncer}
		require.EqualError(t, cs.HandleBlock(context.Background(), "unsolicited", pb), "unsolicited unicast block")
	}
}

func TestHandleBlockBroadcastWindowAndDelivery(t *testing.T) {
	ctrl := gomock.NewController(t)
	chain := mock_blockchain.NewMockBlockchain(ctrl)
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	chain.EXPECT().EvmNetworkID().Return(uint32(4689)).Times(1)
	chain.EXPECT().Context(gomock.Any()).Return(context.Background(), nil)
	syncer := mock_blocksync.NewMockBlockSync(ctrl)
	syncer.EXPECT().ProcessBlock(gomock.Any(), "gossip", gomock.Any()).Return(nil)
	observed := &observingBlockSync{BlockSync: syncer}
	cs := &ChainService{chain: chain, blocksync: observed, syncBufferSize: 200}
	for _, height := range []uint64{11, 211} {
		blk, err := block.NewTestingBuilder().SetHeight(height).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		pb := blk.ConvertToBlockPb()
		if height == 11 {
			require.NoError(t, cs.ValidateBlockBroadcast(pb))
		} else {
			require.ErrorIs(t, cs.ValidateBlockBroadcast(pb), ErrBlockParentUnavailable)
		} // NOOP consensus
		err = cs.HandleBlock(dispatcher.WithBlockBroadcast(context.Background()), "gossip", pb)
		if height == 11 {
			require.NoError(t, err)
		} else {
			require.EqualError(t, err, "block height outside sync window")
		}
	}
	require.Equal(t, []uint64{211, 211}, observed.observed)
}

type blockingAgent struct {
	p2p.Agent
	blocked []string
}

func (a *blockingAgent) BlockPeer(peer string) { a.blocked = append(a.blocked, peer) }

func TestHandleBlockDecodeErrorDoesNotBlockPeer(t *testing.T) {
	for _, delivery := range []string{"unicast", "broadcast"} {
		t.Run(delivery, func(t *testing.T) {
			chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
			chain.EXPECT().TipHeight().Return(uint64(10))
			chain.EXPECT().EvmNetworkID().Return(uint32(4689))
			agent := &blockingAgent{}
			cs := &ChainService{chain: chain, blocksync: &matchingBlockSync{}, p2pAgent: agent}
			blk, err := block.NewTestingBuilder().SetHeight(11).SignAndBuild(identityset.PrivateKey(0))
			require.NoError(t, err)
			pb := blk.ConvertToBlockPb()
			const payload = "UNTRUSTED_TRANSFER_AMOUNT_7391"
			pb.Body.Actions = []*iotextypes.Action{{Signature: make([]byte, 65), Core: &iotextypes.ActionCore{
				Action: &iotextypes.ActionCore_Transfer{Transfer: &iotextypes.Transfer{Amount: payload + strings.Repeat("invalid", 300000)}},
			}}}
			_, rawErr := block.NewDeserializer(4689).FromBlockProto(pb)
			require.Error(t, rawErr)
			require.NotContains(t, rawErr.Error(), payload)
			require.Less(t, len(rawErr.Error()), 512)
			core, logs := observer.New(zap.DebugLevel)
			restore := zap.ReplaceGlobals(zap.New(core))
			defer restore()
			ctx := context.Background()
			if delivery == "broadcast" {
				ctx = dispatcher.WithBlockBroadcast(ctx)
			}
			err = cs.HandleBlock(ctx, "peer", pb)
			require.EqualError(t, err, "failed to deserialize block")
			require.NotContains(t, err.Error(), payload)
			require.Empty(t, agent.blocked)
			require.Equal(t, 1, logs.Len())
			entry := logs.All()[0]
			require.Equal(t, "failed to deserialize block", entry.Message)
			require.NotContains(t, entry.Message, payload)
			require.Equal(t, map[string]interface{}{
				"peer": "peer", "height": uint64(11), "delivery": delivery,
			}, entry.ContextMap())
		})
	}
}

func TestHandleBlockEIP155ChainIDMismatchDoesNotBlockPeer(t *testing.T) {
	const remoteEVMChainID = 4689
	const localEVMChainID = 4690
	sk := identityset.PrivateKey(0)
	envelope := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(10000).
		SetGasPrice(big.NewInt(1)).
		SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)).Build()
	ethTx, err := envelope.ToEthTx()
	require.NoError(t, err)
	signer, err := action.NewEthSigner(iotextypes.Encoding_ETHEREUM_EIP155, remoteEVMChainID)
	require.NoError(t, err)
	sig, err := sk.Sign(signer.Hash(ethTx).Bytes())
	require.NoError(t, err)
	act, err := (&action.Deserializer{}).SetEvmNetworkID(remoteEVMChainID).ActionToSealedEnvelope(&iotextypes.Action{
		Core: envelope.Proto(), SenderPubKey: sk.PublicKey().Bytes(), Signature: sig,
		Encoding: iotextypes.Encoding_ETHEREUM_EIP155,
	})
	require.NoError(t, err)
	require.NoError(t, act.VerifySignature())
	blk, err := block.NewTestingBuilder().SetHeight(11).AddActions(act).SignAndBuild(sk)
	require.NoError(t, err)
	pb := blk.ConvertToBlockPb()
	_, err = block.NewDeserializer(remoteEVMChainID).FromBlockProto(pb)
	require.NoError(t, err)
	_, err = block.NewDeserializer(localEVMChainID).FromBlockProto(pb)
	require.ErrorIs(t, err, action.ErrInvalidSender)

	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10))
	chain.EXPECT().EvmNetworkID().Return(uint32(localEVMChainID))
	agent := &blockingAgent{}
	cs := &ChainService{chain: chain, blocksync: &matchingBlockSync{}, p2pAgent: agent}
	require.EqualError(t, cs.HandleBlock(context.Background(), "honest", pb), "failed to deserialize block")
	require.Empty(t, agent.blocked)
}

func TestHandleBlockActionLimitAtVanuatu(t *testing.T) {
	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 100
	for _, height := range []uint64{99, 100} {
		chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
		chain.EXPECT().TipHeight().Return(uint64(90))
		chain.EXPECT().Genesis().Return(g)
		if height == 99 {
			chain.EXPECT().EvmNetworkID().Return(uint32(4689))
		}
		cs := &ChainService{chain: chain, blocksync: &matchingBlockSync{}}
		blk, err := block.NewTestingBuilder().SetHeight(height).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		pb := blk.ConvertToBlockPb()
		pb.Body.Actions = make([]*iotextypes.Action, maxLiveBlockActions+1)
		err = cs.HandleBlock(context.Background(), "peer", pb)
		if height == 100 {
			require.EqualError(t, err, "too many live block actions")
		} else {
			require.EqualError(t, err, "failed to deserialize block") // historical body reaches decoder
		}
	}
}

func TestValidateConsensusBroadcastBounds(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	calls := 0
	cs := &ChainService{chain: chain, consensus: proposalCheckingConsensus{check: func(m *iotextypes.ConsensusMessage) error { calls++; return nil }}}
	for _, msg := range []*iotextypes.ConsensusMessage{nil, {}, {Height: 11}, {Height: 13, Msg: &iotextypes.ConsensusMessage_BlockProposal{BlockProposal: &iotextypes.BlockProposal{}}}} {
		require.ErrorIs(t, cs.ValidateConsensusBroadcast(msg), ErrConsensusProposalUnauthenticated)
	}
	for _, height := range []uint64{11, 12} {
		for _, size := range []int{0, 32, 1, 31, 33, 4097} {
			msg := &iotextypes.ConsensusMessage{Height: height, Msg: &iotextypes.ConsensusMessage_Vote{Vote: &iotextypes.ConsensusVote{BlockHash: make([]byte, size)}}}
			if size == 0 || size == 32 {
				require.NoError(t, cs.ValidateConsensusBroadcast(msg))
			} else {
				require.ErrorIs(t, cs.ValidateConsensusBroadcast(msg), ErrConsensusProposalUnauthenticated)
			}
		}
		msg := &iotextypes.ConsensusMessage{Height: height, Msg: &iotextypes.ConsensusMessage_Vote{Vote: &iotextypes.ConsensusVote{}}, Endorsement: &iotextypes.Endorsement{Signature: make([]byte, 4096)}}
		require.ErrorIs(t, cs.ValidateConsensusBroadcast(msg), ErrConsensusProposalUnauthenticated)
		cs.consensus = proposalCheckingConsensus{check: func(m *iotextypes.ConsensusMessage) error { return errors.New("invalid signature") }}
		msg.Endorsement = nil
		require.ErrorIs(t, cs.ValidateConsensusBroadcast(msg), ErrConsensusProposalUnauthenticated)
		msg.Msg = &iotextypes.ConsensusMessage_BlockProposal{BlockProposal: &iotextypes.BlockProposal{}}
		require.ErrorIs(t, cs.ValidateConsensusBroadcast(msg), ErrConsensusProposalUnauthenticated)
		cs.consensus = proposalCheckingConsensus{check: func(m *iotextypes.ConsensusMessage) error { calls++; return nil }}
	}
	require.Equal(t, 4, calls)
}

func TestValidateConsensusBroadcastUnknownFields(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
	calls := 0
	cs := &ChainService{chain: chain, consensus: proposalCheckingConsensus{check: func(*iotextypes.ConsensusMessage) error { calls++; return nil }}}
	for _, proposal := range []bool{false, true} {
		for _, target := range []string{"message", "vote", "endorsement", "timestamp"} {
			if proposal && target == "vote" {
				continue
			}
			msg := &iotextypes.ConsensusMessage{Height: 11, Msg: &iotextypes.ConsensusMessage_Vote{Vote: &iotextypes.ConsensusVote{}}, Endorsement: &iotextypes.Endorsement{Timestamp: timestamppb.New(time.Unix(1, 0))}}
			if proposal {
				msg.Msg = &iotextypes.ConsensusMessage_BlockProposal{BlockProposal: &iotextypes.BlockProposal{}}
			}
			var pb proto.Message = msg
			switch target {
			case "vote":
				pb = msg.GetVote()
			case "endorsement":
				pb = msg.GetEndorsement()
			case "timestamp":
				pb = msg.GetEndorsement().GetTimestamp()
			}
			pb.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 64)))
			require.NoError(t, cs.ValidateConsensusBroadcast(msg), target)
			pb.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 513)))
			require.ErrorIs(t, cs.ValidateConsensusBroadcast(msg), ErrConsensusProposalUnauthenticated, target)
		}
	}
	require.Equal(t, 7, calls)
	msg := &iotextypes.ConsensusMessage{Height: 11, Msg: &iotextypes.ConsensusMessage_Vote{Vote: &iotextypes.ConsensusVote{}}, Endorsement: &iotextypes.Endorsement{Timestamp: timestamppb.New(time.Unix(1, 0))}}
	for _, pb := range []proto.Message{msg, msg.GetVote(), msg.GetEndorsement(), msg.GetEndorsement().GetTimestamp()} {
		pb.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 125)))
	}
	require.NoError(t, cs.ValidateConsensusBroadcast(msg))
	msg.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 126)))
	require.ErrorIs(t, cs.ValidateConsensusBroadcast(msg), ErrConsensusProposalUnauthenticated)
}

func TestValidateConsensusBroadcastDuplicate(t *testing.T) {
	chain := mock_blockchain.NewMockBlockchain(gomock.NewController(t))
	chain.EXPECT().TipHeight().Return(uint64(10))
	cs := &ChainService{chain: chain, consensus: proposalCheckingConsensus{check: func(*iotextypes.ConsensusMessage) error { return scheme.ErrDuplicateConsensusBroadcast }}}
	msg := &iotextypes.ConsensusMessage{Height: 11, Msg: &iotextypes.ConsensusMessage_Vote{Vote: &iotextypes.ConsensusVote{}}}
	require.ErrorIs(t, cs.ValidateConsensusBroadcast(msg), scheme.ErrDuplicateConsensusBroadcast)
}
