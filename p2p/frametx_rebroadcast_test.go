// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestFrameTxBroadcastRetriesAtIngress(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	publisher, relay := ingressPeer(t), ingressPeer(t)
	key, err := ethcrypto.GenerateKey()
	r.NoError(err)
	sender := ethcrypto.PubkeyToAddress(key.PublicKey)
	target := params.Secp256k1VerifierAddress
	frame := &types.FrameTx{
		ChainID: uint256.NewInt(4689), Sender: sender,
		Fees: types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &target, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 129)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
		},
	}
	copy(frame.Frames[0].Data, types.AddressClaimKey(sender).Bytes())
	sig, err := ethcrypto.Sign(frame.SigHash().Bytes(), key)
	r.NoError(err)
	frame.Frames[0].Data[64] = sig[64]
	copy(frame.Frames[0].Data[65:], sig[:64])
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(frame))
	r.NoError(err)
	transfer, err := action.SignedTransfer(identityset.Address(2).String(), identityset.PrivateKey(1), 1, big.NewInt(1), nil, 10_000, big.NewInt(1))
	r.NoError(err)

	for _, tc := range []struct {
		name      string
		action    proto.Message
		msgType   iotexrpc.MessageType
		wantCalls int
	}{
		{"single frame", selp.Proto(), iotexrpc.MessageType_ACTION, 2},
		{"mixed batch", &iotextypes.Actions{Actions: []*iotextypes.Action{transfer.Proto(), selp.Proto()}}, iotexrpc.MessageType_ACTIONS, 2},
		{"ordinary transfer keeps raw deduplication", transfer.Proto(), iotexrpc.MessageType_ACTION, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			parent := 1
			calls := 0
			agent := NewAgent(DefaultConfig, 1, hash.ZeroHash256, nil, nil, nil,
				WithForwardingPeerBroadcastValidator(func(from, direct string, _ proto.Message) (bool, error) {
					r.Equal(publisher.String(), from)
					r.Equal(relay.String(), direct)
					calls++
					return parent == 1, nil
				})).(*agent)
			body, err := proto.Marshal(tc.action)
			r.NoError(err)
			wire, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 1, MsgType: tc.msgType, MsgBody: body})
			r.NoError(err)
			msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(publisher), Data: wire}}
			r.Equal(pubsub.ValidationIgnore, agent.validateBroadcast(ctx, relay, msg, "", nil))
			parent++
			want := pubsub.ValidationAccept
			if tc.wantCalls == 1 {
				want = pubsub.ValidationIgnore
			}
			r.Equal(want, agent.validateBroadcast(ctx, relay, msg, "", nil))
			r.Equal(tc.wantCalls, calls)
		})
	}
}
