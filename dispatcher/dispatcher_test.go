// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package dispatcher

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/iotexproject/iotex-proto/golang/testingpb"

	"github.com/iotexproject/iotex-core/v2/testutil"
)

// TODO: define defaultChainID in chain.DefaultConfig
var (
	defaultChainID        uint32 = 1
	dummyVerificationFunc        = func(proto.Message) (string, error) { return "", nil }
)

func createDispatcher(t *testing.T, chainID uint32) Dispatcher {
	dp, err := NewDispatcher(DefaultConfig, dummyVerificationFunc)
	assert.NoError(t, err)
	dp.AddSubscriber(chainID, &dummySubscriber{})
	return dp
}

func startDispatcher(t *testing.T) (ctx context.Context, d Dispatcher) {
	ctx = context.Background()
	d = createDispatcher(t, defaultChainID)
	assert.NotNil(t, d)
	err := d.Start(ctx)
	assert.NoError(t, err)
	return
}

func stopDispatcher(ctx context.Context, d Dispatcher, t *testing.T) {
	err := d.Stop(ctx)
	assert.NoError(t, err)
}

func setTestCase() []proto.Message {
	return []proto.Message{
		&iotextypes.Action{},
		&iotextypes.Actions{
			Actions: []*iotextypes.Action{
				&iotextypes.Action{},
			},
		},
		&iotextypes.ConsensusMessage{},
		&iotextypes.Block{},
		&iotexrpc.BlockSync{},
		&testingpb.TestPayload{},
		&iotextypes.NodeInfoRequest{},
		&iotextypes.NodeInfo{},
	}
}

func TestHandleBroadcast(t *testing.T) {
	msgs := setTestCase()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx, d := startDispatcher(t)
	defer stopDispatcher(ctx, d, t)

	for i := 0; i < 100; i++ {
		for _, msg := range msgs {
			d.HandleBroadcast(ctx, defaultChainID, "peer1", msg)
		}
	}
}

func TestHandleTell(t *testing.T) {
	msgs := setTestCase()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx, d := startDispatcher(t)
	defer stopDispatcher(ctx, d, t)

	for i := 0; i < 100; i++ {
		for _, msg := range msgs {
			d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: "peer1"}, msg)
		}
	}
}

func TestHandleTellDropsConsensus(t *testing.T) {
	d := createDispatcher(t, defaultChainID).(*IotxDispatcher)
	// Enable admission without starting workers so queue assertions are deterministic.
	require.NoError(t, d.TurnOn())
	t.Cleanup(func() { require.NoError(t, d.TurnOff()) })
	ctx := context.Background()
	msg := &iotextypes.ConsensusMessage{}
	d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: "peer1"}, msg)
	require.Empty(t, d.queueMgr.queues[consensusQ])
	require.Empty(t, d.EventAudit())
	// Broadcast consensus still reaches the same queue.
	d.HandleBroadcast(ctx, defaultChainID, "peer1", msg)
	require.Len(t, d.queueMgr.queues[consensusQ], 1)
	require.Same(t, msg, (<-d.queueMgr.queues[consensusQ]).msg)
}

func TestDispatcherV2(t *testing.T) {
	r := require.New(t)
	t.Run("limitBlockSync", func(t *testing.T) {
		cfg := DefaultConfig
		// burst of 1 with effectively no refill: the first request from each
		// peer is served, an immediate second from the same peer is throttled.
		cfg.BlockSyncRequestBurst = 1
		cfg.BlockSyncRequestRefillPerSecond = 0.0001
		dsp, err := NewDispatcher(cfg, dummyVerificationFunc)
		r.NoError(err)
		r.NoError(dsp.Start(context.Background()))
		defer func() {
			r.NoError(dsp.Stop(context.Background()))
		}()
		peer1 := peer.AddrInfo{ID: "peer1"}
		peer2 := peer.AddrInfo{ID: "peer2"}
		sub := &counterSubscriber{}
		dsp.AddSubscriber(defaultChainID, sub)
		dsp.HandleTell(context.Background(), defaultChainID, peer1, &iotexrpc.BlockSync{})
		dsp.HandleTell(context.Background(), defaultChainID, peer2, &iotexrpc.BlockSync{})
		dsp.HandleTell(context.Background(), defaultChainID, peer2, &iotexrpc.BlockSync{})
		r.NoError(testutil.WaitUntil(100*time.Millisecond, time.Second, func() (bool, error) {
			return dispatcherIsClean(dsp.(*IotxDispatcher)), nil
		}))
		r.Equal(int32(2), sub.blockSync.Load())
	})
	t.Run("broadcast", func(t *testing.T) {
		dsp, err := NewDispatcher(DefaultConfig, dummyVerificationFunc)
		r.NoError(err)
		r.NoError(dsp.Start(context.Background()))
		defer func() {
			r.NoError(dsp.Stop(context.Background()))
		}()
		// add subscriber
		sub := &counterSubscriber{}
		dsp.AddSubscriber(defaultChainID, sub)
		// Test handle broadcast
		cases := setTestCase()
		for _, msg := range cases {
			dsp.HandleBroadcast(context.Background(), defaultChainID, "peer1", msg)
		}
		r.NoError(testutil.WaitUntil(100*time.Millisecond, time.Second, func() (bool, error) {
			return dispatcherIsClean(dsp.(*IotxDispatcher)), nil
		}))
		r.Equal(int32(2), sub.action.Load())
		r.Equal(int32(1), sub.block.Load())
		r.Equal(int32(1), sub.consensus.Load())
		r.Equal(int32(1), sub.nodeInfo.Load())
	})
	t.Run("unicast", func(t *testing.T) {
		dsp, err := NewDispatcher(DefaultConfig, dummyVerificationFunc)
		r.NoError(err)
		r.NoError(dsp.Start(context.Background()))
		defer func() {
			r.NoError(dsp.Stop(context.Background()))
		}()
		// add subscriber
		sub := &counterSubscriber{}
		dsp.AddSubscriber(defaultChainID, sub)
		// Test handle broadcast
		cases := setTestCase()
		for _, msg := range cases {
			dsp.HandleTell(context.Background(), defaultChainID, peer.AddrInfo{ID: "peer1"}, msg)
		}
		r.NoError(testutil.WaitUntil(100*time.Millisecond, time.Second, func() (bool, error) {
			return dispatcherIsClean(dsp.(*IotxDispatcher)), nil
		}))
		r.Equal(int32(1), sub.blockSync.Load())
		r.Equal(int32(1), sub.nodeInfoReq.Load())
		r.Equal(int32(1), sub.nodeInfo.Load())
		r.Equal(int32(1), sub.block.Load())
	})
}

func dispatcherIsClean(dsp *IotxDispatcher) bool {
	for k := range dsp.queueMgr.queues {
		if len(dsp.queueMgr.queues[k]) != 0 {
			return false
		}
	}
	return true
}

type dummySubscriber struct{}

func (ds *dummySubscriber) Filter(iotexrpc.MessageType, proto.Message, int) bool {
	return true
}

func (ds *dummySubscriber) ReportFullness(context.Context, iotexrpc.MessageType, proto.Message, float32) {
}

func (ds *dummySubscriber) HandleBlock(context.Context, string, *iotextypes.Block) error { return nil }

func (ds *dummySubscriber) HandleSyncRequest(context.Context, peer.AddrInfo, *iotexrpc.BlockSync) error {
	return nil
}

func (ds *dummySubscriber) HandleBundle(context.Context, *iotextypes.Bundle) error {
	return nil
}

func (ds *dummySubscriber) HandleAction(context.Context, *iotextypes.Action) error { return nil }

func (ds *dummySubscriber) HandleConsensusMsg(*iotextypes.ConsensusMessage) error { return nil }

func (ds *dummySubscriber) HandleNodeInfoRequest(context.Context, peer.AddrInfo, *iotextypes.NodeInfoRequest) error {
	return nil
}

func (ds *dummySubscriber) HandleNodeInfo(context.Context, string, *iotextypes.NodeInfo) error {
	return nil
}

func (ds *dummySubscriber) HandleActionRequest(context.Context, peer.AddrInfo, hash.Hash256) error {
	return nil
}

func (ds *dummySubscriber) HandleActionHash(context.Context, hash.Hash256, string) error {
	return nil
}

type counterSubscriber struct {
	block       atomic.Int32
	blockSync   atomic.Int32
	action      atomic.Int32
	consensus   atomic.Int32
	nodeInfo    atomic.Int32
	nodeInfoReq atomic.Int32
	actionReq   atomic.Int32
	actionHash  atomic.Int32
}

func (cs *counterSubscriber) Filter(iotexrpc.MessageType, proto.Message, int) bool {
	return true
}

func (cs *counterSubscriber) ReportFullness(context.Context, iotexrpc.MessageType, proto.Message, float32) {
}

func (cs *counterSubscriber) HandleBlock(context.Context, string, *iotextypes.Block) error {
	cs.block.Inc()
	return nil
}

func (cs *counterSubscriber) HandleSyncRequest(context.Context, peer.AddrInfo, *iotexrpc.BlockSync) error {
	cs.blockSync.Inc()
	return nil
}

func (cs *counterSubscriber) HandleBundle(_ context.Context, bundle *iotextypes.Bundle) error {
	for range bundle.Actions {
		cs.action.Inc()
	}
	return nil
}

func (cs *counterSubscriber) HandleAction(context.Context, *iotextypes.Action) error {
	cs.action.Inc()
	return nil
}

func (cs *counterSubscriber) HandleConsensusMsg(*iotextypes.ConsensusMessage) error {
	cs.consensus.Inc()
	return nil
}

func (cs *counterSubscriber) HandleNodeInfoRequest(context.Context, peer.AddrInfo, *iotextypes.NodeInfoRequest) error {
	cs.nodeInfoReq.Inc()
	return nil
}

func (cs *counterSubscriber) HandleNodeInfo(context.Context, string, *iotextypes.NodeInfo) error {
	cs.nodeInfo.Inc()
	return nil
}

func (cs *counterSubscriber) HandleActionRequest(context.Context, peer.AddrInfo, hash.Hash256) error {
	cs.actionReq.Inc()
	return nil
}

func (cs *counterSubscriber) HandleActionHash(context.Context, hash.Hash256, string) error {
	cs.actionHash.Inc()
	return nil
}

func TestHandleBroadcastDoesNotBlockOnRateLimit(t *testing.T) {
	r := require.New(t)
	ctx, d := startDispatcher(t)
	defer stopDispatcher(ctx, d, t)

	// far more actions from one sender than the per-sender burst; the old
	// blocking Wait would hold the caller for ~(n-burst)/rate seconds
	acts := make([]*iotextypes.Action, 1000)
	for i := range acts {
		acts[i] = &iotextypes.Action{SenderPubKey: []byte("same-sender")}
	}
	start := time.Now()
	d.HandleBroadcast(ctx, defaultChainID, "peer1", &iotextypes.Actions{Actions: acts})
	d.HandleBroadcast(ctx, defaultChainID, "peer1", &iotextypes.Action{SenderPubKey: []byte("same-sender")})
	r.Less(time.Since(start), time.Second)
}

func TestActionsDeliveryBounds(t *testing.T) {
	for _, broadcast := range []bool{false, true} {
		t.Run(fmt.Sprint("broadcast=", broadcast), func(t *testing.T) {
			dp, err := NewDispatcher(DefaultConfig, dummyVerificationFunc)
			require.NoError(t, err)
			d := dp.(*IotxDispatcher)
			d.ratelimiter = NewRateLimiter(maxActionsPerMessage+1, 0, 1)
			sub := &counterSubscriber{}
			d.AddSubscriber(defaultChainID, sub)
			require.NoError(t, d.Start(context.Background()))
			defer func() { require.NoError(t, d.Stop(context.Background())) }()
			send := func(acts []*iotextypes.Action) {
				msg := &iotextypes.Actions{Actions: acts}
				if broadcast {
					d.HandleBroadcast(context.Background(), defaultChainID, "peer", msg)
				} else {
					d.HandleTell(context.Background(), defaultChainID, peer.AddrInfo{}, msg)
				}
			}
			// Oversize is checked before inspecting any of the nil elements.
			send(make([]*iotextypes.Action, maxActionsPerMessage+1))
			require.Empty(t, d.EventAudit())
			acts := make([]*iotextypes.Action, maxActionsPerMessage)
			for i := range acts {
				acts[i] = &iotextypes.Action{SenderPubKey: []byte("sender")}
			}
			send(acts)
			require.Eventually(t, func() bool { return sub.action.Load() == 1 }, time.Second, time.Millisecond)
			send([]*iotextypes.Action{{SenderPubKey: []byte("sender")}, {SenderPubKey: []byte("other")}})
			expected := 1
			if broadcast {
				expected = 2
			}
			require.Equal(t, expected, d.EventAudit()[iotexrpc.MessageType_ACTIONS])
			require.Eventually(t, func() bool { return sub.action.Load() == int32(expected) }, time.Second, time.Millisecond)
		})
	}
}

func TestHandleTellSharesSingleAndBatchActionBudget(t *testing.T) {
	for _, batchFirst := range []bool{false, true} {
		t.Run(fmt.Sprint("batchFirst=", batchFirst), func(t *testing.T) {
			dp, err := NewDispatcher(DefaultConfig, dummyVerificationFunc)
			require.NoError(t, err)
			d := dp.(*IotxDispatcher)
			d.ratelimiter = NewRateLimiter(10, 0, 2)
			sub := &counterSubscriber{}
			d.AddSubscriber(defaultChainID, sub)
			ctx := context.Background()
			require.NoError(t, d.Start(ctx))
			defer func() { require.NoError(t, d.Stop(ctx)) }()
			act := &iotextypes.Action{SenderPubKey: []byte("sender")}
			batch := &iotextypes.Actions{Actions: []*iotextypes.Action{act, act}}
			if batchFirst {
				d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: peer.ID("peer-a")}, batch)
				d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: peer.ID("peer-a")}, act)
			} else {
				d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: peer.ID("peer-a")}, act)
				d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: peer.ID("peer-a")}, batch)
			}
			// Neither message form nor another pubkey gets past the peer budget.
			d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: peer.ID("peer-a")}, act)
			d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: peer.ID("peer-a")}, batch)
			d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: peer.ID("peer-a")}, &iotextypes.Action{SenderPubKey: []byte("other")})
			audit := d.EventAudit()
			require.Equal(t, 2, audit[iotexrpc.MessageType_ACTION]+audit[iotexrpc.MessageType_ACTIONS])
			// Another authenticated peer has its own bucket, even for the same pubkey.
			d.HandleTell(ctx, defaultChainID, peer.AddrInfo{ID: peer.ID("other-peer")}, act)
			// Those unicasts have not spent the other sender's broadcast tokens.
			d.HandleBroadcast(ctx, defaultChainID, "honest-peer", act)
			d.HandleBroadcast(ctx, defaultChainID, "honest-peer", batch)
			d.HandleBroadcast(ctx, defaultChainID, "honest-peer", act)
			audit = d.EventAudit()
			require.Equal(t, 5, audit[iotexrpc.MessageType_ACTION]+audit[iotexrpc.MessageType_ACTIONS])
			require.Eventually(t, func() bool { return sub.action.Load() == 5 }, time.Second, time.Millisecond)
		})
	}
}

func TestHandleBroadcastEmptyPubkeyPerPeerRateLimit(t *testing.T) {
	verifier := func(msg proto.Message) (string, error) {
		act, ok := msg.(*iotextypes.Action)
		if !ok {
			return "", nil
		}
		if len(act.GetCore().GetTxContainer().GetRaw()) == 0 {
			return "", fmt.Errorf("invalid empty action")
		}
		// Empty key mirrors FrameTx: sender is unauthenticated at pubsub ingress,
		// so rate limiting must charge the authenticated publisher peer, never
		// the claimed victim sender.
		return "", nil
	}
	dp, err := NewDispatcher(DefaultConfig, verifier)
	require.NoError(t, err)
	d := dp.(*IotxDispatcher)
	d.ratelimiter = NewRateLimiter(10, 0, 1)
	sub := &counterSubscriber{}
	d.AddSubscriber(defaultChainID, sub)
	ctx := context.Background()
	require.NoError(t, d.Start(ctx))
	defer func() { require.NoError(t, d.Stop(ctx)) }()

	spoofClaimingVictim := &iotextypes.Action{
		Encoding: iotextypes.Encoding_TX_CONTAINER,
		Core:     &iotextypes.ActionCore{Action: &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: []byte("victim-sender")}}},
	}
	badAct := &iotextypes.Action{}

	// Malicious peer floods impersonations claiming victim-sender and exhausts its own peer bucket.
	ignore, err := d.ValidatePeerMessage("malicious-peer", spoofClaimingVictim)
	require.NoError(t, err)
	require.False(t, ignore)
	d.HandleBroadcast(ctx, defaultChainID, "malicious-peer", &iotextypes.Actions{Actions: []*iotextypes.Action{spoofClaimingVictim, spoofClaimingVictim, badAct}})
	ignore, err = d.ValidatePeerMessage("malicious-peer", spoofClaimingVictim)
	require.NoError(t, err)
	require.True(t, ignore, "malicious peer budget must now be exhausted")

	// Honest peer relaying the legitimate tx for the same victim-sender is completely unaffected.
	ignore, err = d.ValidatePeerMessage("honest-peer", spoofClaimingVictim)
	require.NoError(t, err)
	require.False(t, ignore, "malicious peer impersonation must not exhaust honest peer budget")
	d.HandleBroadcast(ctx, defaultChainID, "honest-peer", spoofClaimingVictim)
	require.Eventually(t, func() bool { return sub.action.Load() == 2 }, time.Second, time.Millisecond)
}
