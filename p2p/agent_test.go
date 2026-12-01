// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"math"
	"strconv"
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
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/testingpb"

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
	for _, typ := range []iotexrpc.MessageType{iotexrpc.MessageType_NODE_INFO_REQUEST, iotexrpc.MessageType_NODE_INFO, iotexrpc.MessageType_BLOCK_REQUEST} {
		t.Run(typ.String(), func(t *testing.T) {
			for _, size := range []int{maxControlBroadcastBytes, maxControlBroadcastBytes + 1} {
				calls := 0
				a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { calls++; return false, nil }, nil, nil).(*agent)
				// Unknown length-delimited protobuf field, retained by proto.Unmarshal.
				body := protowire.AppendTag(nil, 100, protowire.BytesType)
				body = protowire.AppendBytes(body, make([]byte, size-5))
				require.Len(t, body, size)
				data, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 1, MsgType: typ, MsgBody: body})
				require.NoError(t, err)
				publisher := ingressPeer(t)
				result := a.validateBroadcast(context.Background(), publisher, &pubsub.Message{Message: &pubsubpb.Message{From: []byte(publisher), Data: data}}, "", nil)
				if size > maxControlBroadcastBytes {
					require.Equal(t, pubsub.ValidationReject, result)
					require.Zero(t, calls)
				} else {
					require.Equal(t, pubsub.ValidationAccept, result)
					require.Equal(t, 1, calls)
				}
				_, cached := a.caches.Get(hash.Hash256b(data))
				require.False(t, cached) // Envelope exceeds the per-entry limit even at the body boundary.
			}
		})
	}
}

func TestRPCCacheBoundsAndDelivery(t *testing.T) {
	delivered := 0
	a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { return false, nil }, func(context.Context, uint32, string, proto.Message) { delivered++ }, nil).(*agent)
	publisher := ingressPeer(t)
	// TEST is cacheable; padding the envelope must also count toward the cap.
	for _, size := range []int{maxRPCCacheEntryBytes, maxRPCCacheEntryBytes + 1} {
		envelope := &iotexrpc.BroadcastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_TEST}
		padding := protowire.AppendTag(nil, 100, protowire.BytesType)
		padding = protowire.AppendBytes(padding, make([]byte, size-proto.Size(envelope)-5))
		envelope.ProtoReflect().SetUnknown(padding)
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
	for _, typ := range []iotexrpc.MessageType{iotexrpc.MessageType_NODE_INFO_REQUEST, iotexrpc.MessageType_NODE_INFO, iotexrpc.MessageType_BLOCK_REQUEST} {
		t.Run(typ.String(), func(t *testing.T) {
			for _, size := range []int{maxControlBroadcastBytes, maxControlBroadcastBytes + 1} {
				calls := 0
				a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, nil, nil,
					func(context.Context, uint32, peer.AddrInfo, proto.Message) { calls++ }).(*agent)
				// Valid unknown fields must not bypass the raw body limit.
				body := protowire.AppendTag(nil, 100, protowire.BytesType)
				body = protowire.AppendBytes(body, make([]byte, size-5))
				require.Len(t, body, size)
				data, err := proto.Marshal(&iotexrpc.UnicastMsg{ChainId: 1, MsgType: typ, MsgBody: body, Timestamp: timestamppb.Now()})
				require.NoError(t, err)
				err = a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: ingressPeer(t)}, data)
				if size > maxControlBroadcastBytes {
					require.EqualError(t, err, "unicast control message body exceeds 64 KiB")
					require.Zero(t, calls)
				} else {
					require.NoError(t, err)
					require.Equal(t, 1, calls)
				}
			}
		})
	}
}
