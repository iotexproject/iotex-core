// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/iotexproject/iotex-proto/golang/testingpb"

	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestDummyAgent(t *testing.T) {
	require := require.New(t)
	a := NewDummyAgent()
	require.NoError(a.Start(nil))
	require.NoError(a.Stop(nil))
	require.NoError(a.BroadcastOutbound(nil, nil))
	require.NoError(a.UnicastOutbound(nil, peer.AddrInfo{}, nil))
	info, err := a.Info()
	require.Equal(peer.AddrInfo{}, info)
	require.NoError(err)
	addrs, err := a.Self()
	require.Nil(addrs)
	require.NoError(err)
	neighbors, err := a.ConnectedPeers()
	require.Nil(neighbors)
	require.NoError(err)
}

func TestBroadcast(t *testing.T) {
	r := require.New(t)

	ctx := context.Background()
	n := 10
	agents := make([]Agent, 0)
	defer func() {
		var err error
		for _, agent := range agents {
			err = agent.Stop(ctx)
		}
		r.NoError(err)
	}()
	counts := make(map[uint8]int)
	var mutex sync.RWMutex
	b := func(_ context.Context, _ uint32, _ string, msg proto.Message) {
		mutex.Lock()
		defer mutex.Unlock()
		testMsg, ok := msg.(*testingpb.TestPayload)
		r.True(ok)
		idx := testMsg.MsgBody[0]
		if _, ok = counts[idx]; ok {
			counts[idx]++
		} else {
			counts[idx] = 1
		}
	}
	u := func(_ context.Context, _ uint32, _ peer.AddrInfo, _ proto.Message) {}

	bootnodePort := testutil.RandomPort()
	bootnode, err := p2p.NewHost(context.Background(), p2p.DHTProtocolID(1), p2p.Port(bootnodePort), p2p.SecureIO(), p2p.MasterKey("bootnode"))
	r.NoError(err)
	bootnodeAddr := bootnode.Addresses()

	for i := 0; i < n; i++ {
		port := bootnodePort + i + 1
		agent := NewAgent(Config{
			Host:              "127.0.0.1",
			Port:              port,
			BootstrapNodes:    []string{bootnodeAddr[0].String()},
			ReconnectInterval: 150 * time.Second,
			MaxMessageSize:    p2p.DefaultConfig.MaxMessageSize,
		}, 1, hash.ZeroHash256, func(proto.Message) (bool, error) {
			return false, nil
		}, b, u)
		agent.Start(ctx)
		agents = append(agents, agent)
	}

	for i := 0; i < n; i++ {
		r.NoError(agents[i].BroadcastOutbound(ctx, &testingpb.TestPayload{
			MsgBody: []byte{uint8(i)},
		}))
		r.NoError(testutil.WaitUntil(100*time.Millisecond, 20*time.Second, func() (bool, error) {
			mutex.RLock()
			defer mutex.RUnlock()
			// Broadcast message will be skipped by the source node
			return counts[uint8(i)] == n-1, nil
		}))
	}
}

func TestUnicast(t *testing.T) {
	r := require.New(t)

	ctx := context.Background()
	n := 10
	agents := make([]Agent, 0)
	defer func() {
		var err error
		for _, agent := range agents {
			err = agent.Stop(ctx)
		}
		r.NoError(err)
	}()
	counts := make(map[uint8]int)
	var src string
	var mutex sync.RWMutex
	b := func(_ context.Context, _ uint32, _ string, _ proto.Message) {}
	u := func(_ context.Context, _ uint32, peer peer.AddrInfo, msg proto.Message) {
		mutex.Lock()
		defer mutex.Unlock()
		testMsg, ok := msg.(*testingpb.TestPayload)
		r.True(ok)
		idx := testMsg.MsgBody[0]
		if _, ok = counts[idx]; ok {
			counts[idx]++
		} else {
			counts[idx] = 1
		}
		src = peer.ID.String()
	}

	bootnode, err := p2p.NewHost(context.Background(), p2p.DHTProtocolID(2), p2p.Port(testutil.RandomPort()), p2p.SecureIO(), p2p.MasterKey("bootnode"))
	r.NoError(err)
	addrs := bootnode.Addresses()
	for i := 0; i < n; i++ {
		agent := NewAgent(Config{
			Host:              "127.0.0.1",
			Port:              testutil.RandomPort(),
			BootstrapNodes:    []string{addrs[0].String()},
			ReconnectInterval: 150 * time.Second,
			MasterKey:         strconv.Itoa(i),
		}, 2, hash.ZeroHash256, func(proto.Message) (bool, error) {
			return false, nil
		}, b, u)
		r.NoError(agent.Start(ctx))
		agents = append(agents, agent)
	}

	for i := 0; i < n; i++ {
		neighbors, err := agents[i].ConnectedPeers()
		r.NoError(err)
		r.True(len(neighbors) >= n/3)
		for _, neighbor := range neighbors {
			r.NoError(agents[i].UnicastOutbound(ctx, neighbor, &testingpb.TestPayload{
				MsgBody: []byte{uint8(i)},
			}))
		}
		r.NoError(testutil.WaitUntil(100*time.Millisecond, 20*time.Second, func() (bool, error) {
			mutex.RLock()
			defer mutex.RUnlock()
			info, err := agents[i].Info()
			r.NoError(err)
			return counts[uint8(i)] == len(neighbors) && src == info.ID.String(), nil
		}))
	}
}

func TestConsensusTopicMsgTypes(t *testing.T) {
	r := require.New(t)
	for _, unified := range []bool{false, true} {
		p := &agent{}
		p.unifiedTopic.Store(unified)
		consensusTopic := _broadcastTopic + _broadcastSubTopicConsensus + p.topicSuffix
		for v := range iotexrpc.MessageType_name {
			mt := iotexrpc.MessageType(v)
			// every type routed to the consensus topic must pass its validator
			if p.messageTopic(mt) == consensusTopic {
				r.True(isConsensusTopicMsgType(mt), mt.String())
			}
		}
	}
	r.True(isConsensusTopicMsgType(iotexrpc.MessageType_CONSENSUS))
	for _, mt := range []iotexrpc.MessageType{
		iotexrpc.MessageType_ACTION,
		iotexrpc.MessageType_ACTIONS,
		iotexrpc.MessageType_BLOCK,
		iotexrpc.MessageType_BUNDLE,
	} {
		r.False(isConsensusTopicMsgType(mt), mt.String())
	}
}

func TestMsgTypeLabel(t *testing.T) {
	r := require.New(t)
	for v := range iotexrpc.MessageType_name {
		r.Equal(strconv.Itoa(int(v)), msgTypeLabel(iotexrpc.MessageType(v)))
	}
	for _, v := range []int32{-1, 10, 10000, 10003, math.MaxInt32, math.MinInt32} {
		r.Equal(_unknownMsgTypeLabel, msgTypeLabel(iotexrpc.MessageType(v)), v)
	}
}

func ingressPeer(t *testing.T) peer.ID {
	t.Helper()
	_, pub, err := crypto.GenerateKeyPair(crypto.Ed25519, -1)
	require.NoError(t, err)
	pid, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)
	return pid
}

func TestValidateBroadcastBlockedPublisher(t *testing.T) {
	calls := 0
	a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) {
		calls++
		return false, nil
	}, nil, nil).(*agent)
	blocked, honest := ingressPeer(t), ingressPeer(t)
	a.BlockPeer(blocked.String())
	body, err := proto.Marshal(&testingpb.TestPayload{MsgBody: []byte("hello")})
	require.NoError(t, err)
	data, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_TEST, MsgBody: body})
	require.NoError(t, err)
	msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(blocked), Data: data}}
	// Even the self-forwarder shortcut must not bypass a publisher ban.
	for _, self := range []string{"", honest.String()} {
		require.Equal(t, pubsub.ValidationReject, a.validateBroadcast(context.Background(), honest, msg, self, nil))
	}
	require.Zero(t, calls)
	_, cached := a.caches.Get(hash.Hash256b(data))
	require.False(t, cached)
	// A nil embedded message makes Data inaccessible: rejection must happen
	// before unmarshaling (GetFrom safely returns the empty publisher).
	a.blockedPeers[peer.ID("").String()] = time.Now().Add(time.Hour)
	require.Equal(t, pubsub.ValidationReject, a.validateBroadcast(context.Background(), honest, &pubsub.Message{}, "", nil))
	msg.From = []byte(honest)
	require.Equal(t, pubsub.ValidationAccept, a.validateBroadcast(context.Background(), blocked, msg, "", nil))
	require.Equal(t, 1, calls)
	// A rejected action must not poison deduplication for an honest publisher.
	actionData, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_ACTION})
	require.NoError(t, err)
	msg.Data, msg.From = actionData, []byte(blocked)
	require.Equal(t, pubsub.ValidationReject, a.validateBroadcast(context.Background(), honest, msg, "", nil))
	_, seen := a.dedup.Get(hash.Hash160b(nil))
	require.False(t, seen)
	msg.From = []byte(honest)
	require.Equal(t, pubsub.ValidationAccept, a.validateBroadcast(context.Background(), blocked, msg, "", nil))
	require.Equal(t, 2, calls)
}

func TestValidateBroadcastPeerValidatorUsesPublisherNotRelay(t *testing.T) {
	publisher, relay := ingressPeer(t), ingressPeer(t)
	var gotPeer string
	a := NewAgent(
		DefaultConfig,
		1,
		hash.ZeroHash256,
		func(proto.Message) (bool, error) {
			t.Fatal("legacy validator must not be called when peer validator is set")
			return false, nil
		},
		nil,
		nil,
		WithPeerBroadcastValidator(func(peer string, _ proto.Message) (bool, error) {
			gotPeer = peer
			return false, nil
		}),
	).(*agent)
	body, err := proto.Marshal(&testingpb.TestPayload{MsgBody: []byte("hello")})
	require.NoError(t, err)
	data, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_TEST, MsgBody: body})
	require.NoError(t, err)
	msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(publisher), Data: data}}
	require.Equal(t, pubsub.ValidationAccept, a.validateBroadcast(context.Background(), relay, msg, "", nil))
	require.Equal(t, publisher.String(), gotPeer)
	require.NotEqual(t, relay.String(), gotPeer)
}

func TestValidateBroadcastForwardingPeerValidatorPassesBothPeers(t *testing.T) {
	publisher, relay := ingressPeer(t), ingressPeer(t)
	var gotPublisher, gotRelay string
	a := NewAgent(
		DefaultConfig,
		1,
		hash.ZeroHash256,
		nil,
		nil,
		nil,
		WithForwardingPeerBroadcastValidator(func(pub, fwd string, _ proto.Message) (bool, error) {
			gotPublisher = pub
			gotRelay = fwd
			return false, nil
		}),
	).(*agent)
	body, err := proto.Marshal(&testingpb.TestPayload{MsgBody: []byte("hello")})
	require.NoError(t, err)
	data, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_TEST, MsgBody: body})
	require.NoError(t, err)
	msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(publisher), Data: data}}
	require.Equal(t, pubsub.ValidationAccept, a.validateBroadcast(context.Background(), relay, msg, "", nil))
	require.Equal(t, publisher.String(), gotPublisher)
	require.Equal(t, relay.String(), gotRelay)
	require.NotEqual(t, gotPublisher, gotRelay)
}

func TestUnicastIngressRejectsConsensus(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "valid empty consensus"},
		{name: "malformed consensus", body: []byte{0xff}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, nil, nil,
				func(context.Context, uint32, peer.AddrInfo, proto.Message) { calls++ }).(*agent)
			data, err := proto.Marshal(&iotexrpc.UnicastMsg{
				ChainId: 1, MsgType: iotexrpc.MessageType_CONSENSUS,
				MsgBody: tc.body, Timestamp: timestamppb.Now(),
			})
			require.NoError(t, err)
			// The malformed body must hit the admission guard before TypifyRPCMsg.
			require.EqualError(t, a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: ingressPeer(t)}, data),
				"consensus messages are not allowed over unicast")
			require.Zero(t, calls)
		})
	}
}

func TestUnicastIngressLimitsAndBans(t *testing.T) {
	cfg := DefaultConfig
	cfg.EnableRateLimit = true
	cfg.RateLimit.GlobalUnicastAvg = 4
	cfg.RateLimit.GlobalUnicastBurst = 8
	calls := 0
	a := NewAgent(cfg, 1, hash.ZeroHash256, nil, nil, func(context.Context, uint32, peer.AddrInfo, proto.Message) { calls++ }).(*agent)
	// Zero refill makes budget assertions independent of machine speed.
	a.unicastGlobalLimiter = rate.NewLimiter(0, 8)
	peers := make([]peer.ID, 6)
	for i := range peers {
		peers[i] = ingressPeer(t)
		a.unicastPeerLimiters.Add(peers[i].String(), rate.NewLimiter(0, 2))
	}
	body, err := proto.Marshal(&testingpb.TestPayload{MsgBody: []byte("hello")})
	require.NoError(t, err)
	data, err := proto.Marshal(&iotexrpc.UnicastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_TEST, MsgBody: body, Timestamp: timestamppb.Now()})
	require.NoError(t, err)
	receive := func(pid peer.ID, data []byte) error {
		return a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: pid}, data)
	}
	a.BlockPeer(peers[5].String())
	require.ErrorContains(t, receive(peers[5], []byte{0xff}), "is blocked")
	require.ErrorContains(t, receive(peers[5], data), "is blocked")
	require.Zero(t, calls)
	require.Equal(t, float64(8), a.unicastGlobalLimiter.Tokens())
	for i := 0; i < 4; i++ {
		require.NoError(t, receive(peers[i], data))
		require.NoError(t, receive(peers[i], data))
		require.ErrorContains(t, receive(peers[i], []byte{0xff}), "rate limit exceeded")
		require.Equal(t, float64(8-2*(i+1)), a.unicastGlobalLimiter.Tokens())
	}
	// A fresh peer still has its entire local quota, but the global budget is empty.
	require.ErrorContains(t, receive(peers[4], data), "rate limit exceeded")
	require.Equal(t, 8, calls)
}

func TestBlockPeerRefreshAndExpiry(t *testing.T) {
	a := &agent{blockedPeers: make(map[string]time.Time)}
	pid := ingressPeer(t).String()
	for i := 0; i < 1000; i++ {
		a.blockedPeers[pid] = time.Now().Add(-time.Second)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); <-start; a.isPeerBlocked(pid) }()
		go func() { defer wg.Done(); <-start; a.BlockPeer(pid) }()
		close(start)
		wg.Wait()
		require.True(t, a.isPeerBlocked(pid), "refresh lost in iteration %d", i)
	}
}

func TestBlockPeerSaturationAndExpiry(t *testing.T) {
	a := &agent{blockedPeers: make(map[string]time.Time)}
	live := ingressPeer(t).String()
	a.BlockPeer(live)
	for i := 1; i < _blockedPeerCacheSize; i++ {
		a.blockedPeers[strconv.Itoa(i)] = time.Now().Add(-time.Second)
	}
	fresh := ingressPeer(t).String()
	a.BlockPeer(fresh)
	require.True(t, a.isPeerBlocked(live))
	require.True(t, a.isPeerBlocked(fresh))
	require.Len(t, a.blockedPeers, 2)
	for i := 2; i < _blockedPeerCacheSize; i++ {
		a.blockedPeers[strconv.Itoa(i)] = time.Now().Add(time.Hour)
	}
	// Refresh at capacity must extend the ban without evicting another peer.
	a.blockedPeers[live] = time.Now().Add(time.Minute)
	previousExpiry := a.blockedPeers[live]
	a.BlockPeer(live)
	require.True(t, a.blockedPeers[live].After(previousExpiry))
	require.Len(t, a.blockedPeers, _blockedPeerCacheSize)
	activeBans := make(map[string]time.Time, len(a.blockedPeers))
	for pid, expiry := range a.blockedPeers {
		activeBans[pid] = expiry
	}
	newPeer := ingressPeer(t).String()
	a.BlockPeer(newPeer)
	require.Equal(t, activeBans, a.blockedPeers)
	require.False(t, a.isPeerBlocked(newPeer))
	for pid := range activeBans {
		require.True(t, a.isPeerBlocked(pid), "active ban lost for %s", pid)
	}

	// Once a ban expires, the rejected peer can occupy the reclaimed slot.
	a.blockedPeers[fresh] = time.Now().Add(-time.Second)
	a.BlockPeer(newPeer)
	require.Len(t, a.blockedPeers, _blockedPeerCacheSize)
	require.NotContains(t, a.blockedPeers, fresh)
	require.True(t, a.isPeerBlocked(newPeer))
	for pid, expiry := range activeBans {
		if pid != fresh {
			require.Equal(t, expiry, a.blockedPeers[pid])
			require.True(t, a.isPeerBlocked(pid))
		}
	}
}

func TestLargeBroadcastsAreNotCached(t *testing.T) {
	for _, typ := range []iotexrpc.MessageType{iotexrpc.MessageType_CONSENSUS, iotexrpc.MessageType_BLOCK, iotexrpc.MessageType_BUNDLE, iotexrpc.MessageType_ACTIONS, iotexrpc.MessageType_TEST} {
		t.Run(typ.String(), func(t *testing.T) {
			a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { return false, nil }, nil, nil).(*agent)
			publisher := ingressPeer(t)
			data, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 1, MsgType: typ})
			require.NoError(t, err)
			msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(publisher), Data: data}}
			require.Equal(t, pubsub.ValidationAccept, a.validateBroadcast(context.Background(), publisher, msg, "", nil))
			_, cached := a.caches.Get(hash.Hash256b(data))
			require.Equal(t, typ == iotexrpc.MessageType_TEST, cached)
		})
	}
}

func TestControlBroadcastSizeLimit(t *testing.T) {
	for _, typ := range []iotexrpc.MessageType{iotexrpc.MessageType_NODE_INFO_REQUEST, iotexrpc.MessageType_NODE_INFO, iotexrpc.MessageType_BLOCK_REQUEST, iotexrpc.MessageType_ACTION_HASH, iotexrpc.MessageType_ACTION_REQUEST, iotexrpc.MessageType_TEST} {
		t.Run(typ.String(), func(t *testing.T) {
			for _, size := range []int{maxControlBroadcastBytes - 1, maxControlBroadcastBytes, maxControlBroadcastBytes + 1, maxControlBroadcastBytes + 32} {
				calls := 0
				a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { calls++; return false, nil }, nil, nil).(*agent)
				// Unknown length-delimited protobuf field, retained by proto.Unmarshal.
				body := protowire.AppendTag(nil, 100, protowire.BytesType)
				body = protowire.AppendBytes(body, make([]byte, size-5))
				require.Len(t, body, size)
				envelope := &iotexrpc.BroadcastMsg{ChainId: 1, MsgType: typ, MsgBody: body}
				// Account for the envelope overhead to test exact wire-size boundaries.
				bodySize := size - (proto.Size(envelope) - len(body))
				body = protowire.AppendTag(nil, 100, protowire.BytesType)
				envelope.MsgBody = protowire.AppendBytes(body, make([]byte, bodySize-5))
				data, err := proto.Marshal(envelope)
				require.NoError(t, err)
				require.Len(t, data, size)
				publisher := ingressPeer(t)
				msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(publisher), Data: data}}
				result := a.validateBroadcast(context.Background(), publisher, msg, "", nil)
				require.Equal(t, result, a.validateBroadcast(context.Background(), publisher, msg, publisher.String(), nil))
				if size > maxControlBroadcastBytes {
					require.Equal(t, pubsub.ValidationReject, result)
					require.Zero(t, calls)
				} else {
					require.Equal(t, pubsub.ValidationAccept, result)
					require.Equal(t, 1, calls)
				}
				_, cached := a.caches.Get(hash.Hash256b(data))
				require.Equal(t, size <= maxControlBroadcastBytes, cached)
			}
		})
	}
}

func TestRPCCacheBoundsAndDelivery(t *testing.T) {
	delivered := 0
	a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { return false, nil }, func(context.Context, uint32, string, proto.Message) { delivered++ }, nil).(*agent)
	publisher := ingressPeer(t)
	// TEST is cacheable. Exercise valid envelopes up to the ingress cap;
	// the direct cache checks below cover entries exceeding the cache cap.
	for _, size := range []int{maxRPCCacheEntryBytes - 1, maxRPCCacheEntryBytes} {
		envelope := &iotexrpc.BroadcastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_TEST}
		body, err := proto.Marshal(&testingpb.TestPayload{MsgBody: make([]byte, size-proto.Size(envelope)-8)})
		require.NoError(t, err)
		envelope.MsgBody = body
		data, err := proto.Marshal(envelope)
		require.NoError(t, err)
		require.Len(t, data, size)
		require.Equal(t, pubsub.ValidationAccept, a.validateBroadcast(context.Background(), publisher, &pubsub.Message{Message: &pubsubpb.Message{From: []byte(publisher), Data: data}}, "", nil))
		_, cached := a.caches.Get(hash.Hash256b(data))
		require.Equal(t, size <= maxRPCCacheEntryBytes, cached)
		require.NoError(t, a.handleBroadcast(context.Background(), publisher, data))
		_, cached = a.caches.Get(hash.Hash256b(data))
		require.False(t, cached)
		require.Zero(t, a.caches.totalBytes)
	}
	require.Equal(t, 2, delivered)
	c := newRPCCache(10000)
	key := func(i int) hash.Hash256 { return hash.Hash256b([]byte(strconv.Itoa(i))) }
	for i := 0; i < 300; i++ {
		c.Add(key(i), &cacheValue{}, maxRPCCacheEntryBytes)
	}
	require.Equal(t, maxRPCCacheTotalBytes, c.totalBytes)
	require.Equal(t, 256, c.lru.Len())
	_, ok := c.Get(key(0))
	require.False(t, ok)
	c.Add(key(299), &cacheValue{}, 1)
	require.Equal(t, maxRPCCacheTotalBytes-maxRPCCacheEntryBytes+1, c.totalBytes)
	c.Add(key(400), &cacheValue{}, maxRPCCacheEntryBytes+1)
	_, ok = c.Get(key(400))
	require.False(t, ok)
	for i := 0; i < 300; i++ {
		c.Pop(key(i))
	}
	require.Zero(t, c.totalBytes)
	c = newRPCCache(2)
	for i := 0; i < 3; i++ {
		c.Add(key(i), &cacheValue{}, 10)
	}
	require.Equal(t, 20, c.totalBytes)
	_, ok = c.Get(key(0))
	require.False(t, ok)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				c.Add(key(j), &cacheValue{}, 100)
				c.Get(key(j))
				c.Pop(key(j))
			}
		}()
	}
	wg.Wait()
	for i := 0; i < 500; i++ {
		c.Pop(key(i))
	}
	require.Zero(t, c.totalBytes)
}

func TestControlUnicastSizeLimit(t *testing.T) {
	for _, typ := range []iotexrpc.MessageType{iotexrpc.MessageType_NODE_INFO_REQUEST, iotexrpc.MessageType_NODE_INFO, iotexrpc.MessageType_BLOCK_REQUEST, iotexrpc.MessageType_ACTION_HASH, iotexrpc.MessageType_ACTION_REQUEST, iotexrpc.MessageType_TEST} {
		t.Run(typ.String(), func(t *testing.T) {
			for _, size := range []int{maxControlBroadcastBytes - 1, maxControlBroadcastBytes, maxControlBroadcastBytes + 1, maxControlBroadcastBytes + 32} {
				calls := 0
				a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, nil, nil,
					func(context.Context, uint32, peer.AddrInfo, proto.Message) { calls++ }).(*agent)
				// Unknown body fields must not bypass the envelope size limit.
				body := protowire.AppendTag(nil, 100, protowire.BytesType)
				body = protowire.AppendBytes(body, make([]byte, size-5))
				require.Len(t, body, size)
				envelope := &iotexrpc.UnicastMsg{ChainId: 1, MsgType: typ, MsgBody: body, Timestamp: timestamppb.Now()}
				// Account for the envelope overhead to test exact wire-size boundaries.
				bodySize := size - (proto.Size(envelope) - len(body))
				body = protowire.AppendTag(nil, 100, protowire.BytesType)
				envelope.MsgBody = protowire.AppendBytes(body, make([]byte, bodySize-5))
				data, err := proto.Marshal(envelope)
				require.NoError(t, err)
				require.Len(t, data, size)
				err = a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: ingressPeer(t)}, data)
				if size > maxControlBroadcastBytes {
					require.EqualError(t, err, "unicast control message envelope exceeds 64 KiB")
					require.Zero(t, calls)
				} else {
					require.NoError(t, err)
					require.Equal(t, 1, calls)
				}
			}
		})
	}
}

func TestValidateBroadcastConsensusDuplicate(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want pubsub.ValidationResult
	}{
		{nil, pubsub.ValidationAccept},
		{scheme.ErrDuplicateConsensusBroadcast, pubsub.ValidationIgnore},
		{fmt.Errorf("window budget: %w", scheme.ErrDuplicateConsensusBroadcast), pubsub.ValidationIgnore},
		{fmt.Errorf("invalid endorsement"), pubsub.ValidationReject},
	} {
		a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { return false, tc.err }, nil, nil).(*agent)
		publisher := ingressPeer(t)
		body, err := proto.Marshal(&iotextypes.ConsensusMessage{})
		require.NoError(t, err)
		data, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_CONSENSUS, MsgBody: body})
		require.NoError(t, err)
		msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(publisher), Data: data}}
		require.Equal(t, tc.want, a.validateBroadcast(context.Background(), publisher, msg, "", isConsensusTopicMsgType))
	}
}

func TestIngressEnvelopeSizeLimits(t *testing.T) {
	unknownBytes := func(size int) []byte {
		if size == 0 {
			return nil
		}
		field := protowire.AppendTag(nil, 100, protowire.BytesType)
		for payloadSize := size; payloadSize >= 0; payloadSize-- {
			encoded := protowire.AppendBytes(field, make([]byte, payloadSize))
			if len(encoded) == size {
				return encoded
			}
		}
		t.Fatalf("cannot encode unknown field of size %d", size)
		return nil
	}
	for _, typ := range []iotexrpc.MessageType{
		iotexrpc.MessageType_NODE_INFO_REQUEST, iotexrpc.MessageType_NODE_INFO,
		iotexrpc.MessageType_BLOCK_REQUEST, iotexrpc.MessageType_ACTION_HASH,
		iotexrpc.MessageType_ACTION_REQUEST, iotexrpc.MessageType_CONSENSUS,
		iotexrpc.MessageType_TEST, iotexrpc.MessageType_ACTION,
		iotexrpc.MessageType_ACTIONS, iotexrpc.MessageType_BLOCK, iotexrpc.MessageType_BUNDLE,
	} {
		t.Run(typ.String(), func(t *testing.T) {
			for _, tc := range []struct {
				name          string
				outer, nested int
				overhead      int
				repeated      bool
				accepted      bool
			}{
				{name: "no timestamp", accepted: true},
				{name: "small outer", outer: 64, accepted: true},
				{name: "small timestamp", nested: 64, accepted: true},
				{name: "outer boundary", outer: maxEnvelopeUnknownBytes, accepted: true},
				{name: "timestamp boundary", nested: maxEnvelopeUnknownBytes, accepted: true},
				{name: "combined boundary", outer: 512, nested: 512, accepted: true},
				{name: "large outer", outer: maxEnvelopeUnknownBytes + 1},
				{name: "large timestamp", nested: maxEnvelopeUnknownBytes + 1},
				{name: "large combined", outer: 512, nested: 513},
				{name: "peer ID boundary", overhead: maxEnvelopeOverheadBytes, accepted: true},
				{name: "large peer ID", overhead: maxEnvelopeOverheadBytes + 1},
				{name: "repeated field boundary", overhead: maxEnvelopeOverheadBytes, repeated: true, accepted: true},
				{name: "large repeated fields", overhead: maxEnvelopeOverheadBytes + 1, repeated: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					broadcastCalls, unicastCalls := 0, 0
					a := NewAgent(DefaultConfig, 1, hash.ZeroHash256,
						func(proto.Message) (bool, error) { broadcastCalls++; return false, nil }, nil,
						func(context.Context, uint32, peer.AddrInfo, proto.Message) { unicastCalls++ }).(*agent)
					var timestamp *timestamppb.Timestamp
					if tc.nested > 0 {
						timestamp = &timestamppb.Timestamp{}
						timestamp.ProtoReflect().SetUnknown(unknownBytes(tc.nested))
					}
					broadcast := &iotexrpc.BroadcastMsg{ChainId: 1, MsgType: typ, Timestamp: timestamp}
					unicast := &iotexrpc.UnicastMsg{ChainId: 1, MsgType: typ, Timestamp: timestamp}
					encode := func(envelope proto.Message) []byte {
						envelope.ProtoReflect().SetUnknown(unknownBytes(tc.outer))
						if tc.overhead > 0 && !tc.repeated {
							fields := envelope.ProtoReflect().Descriptor().Fields()
							peerField := fields.ByName("peer_id")
							// The string field's tag and length occupy three bytes at this size.
							envelope.ProtoReflect().Set(peerField, protoreflect.ValueOfString(strings.Repeat("p", tc.overhead-proto.Size(envelope)-3)))
						}
						data, err := proto.Marshal(envelope)
						require.NoError(t, err)
						if tc.repeated {
							field := envelope.ProtoReflect().Descriptor().Fields().ByName("chain_id").Number()
							remaining := tc.overhead - len(data)
							if remaining%2 != 0 {
								data = protowire.AppendTag(data, field, protowire.VarintType)
								data = append(data, 0x81, 0x00)
							}
							for len(data) < tc.overhead {
								data = protowire.AppendTag(data, field, protowire.VarintType)
								data = protowire.AppendVarint(data, 1)
							}
						}
						if tc.overhead > 0 {
							require.Len(t, data, tc.overhead)
						}
						return data
					}
					data := encode(broadcast)
					publisher := ingressPeer(t)
					msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(publisher), Data: data}}
					want := pubsub.ValidationReject
					if tc.accepted {
						want = pubsub.ValidationAccept
					}
					for _, self := range []string{"", publisher.String()} {
						require.Equal(t, want, a.validateBroadcast(context.Background(), publisher, msg, self, nil))
					}
					if tc.accepted {
						require.Equal(t, 1, broadcastCalls)
					} else {
						require.Zero(t, broadcastCalls)
						_, cached := a.caches.Get(hash.Hash256b(data))
						require.False(t, cached)
					}
					err := a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: publisher}, encode(unicast))
					switch {
					case !tc.accepted:
						require.EqualError(t, err, "unicast envelope exceeds size limits")
					case typ == iotexrpc.MessageType_CONSENSUS:
						require.EqualError(t, err, "consensus messages are not allowed over unicast")
					default:
						require.NoError(t, err)
						require.Equal(t, 1, unicastCalls)
					}
					if !tc.accepted || typ == iotexrpc.MessageType_CONSENSUS {
						require.Zero(t, unicastCalls)
					}
				})
			}
		})
	}
}
