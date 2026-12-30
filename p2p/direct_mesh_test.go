// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
)

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func makeConsensusWire(t *testing.T, height uint64, spoofedPeerID string) []byte {
	t.Helper()
	cmsg := &iotextypes.ConsensusMessage{Height: height}
	body, err := proto.Marshal(cmsg)
	require.NoError(t, err)
	wire, err := proto.Marshal(&iotexrpc.BroadcastMsg{
		ChainId:   1,
		PeerId:    spoofedPeerID,
		MsgType:   iotexrpc.MessageType_CONSENSUS,
		MsgBody:   body,
		Timestamp: timestamppb.Now(),
	})
	require.NoError(t, err)
	return wire
}

func TestDirectConsensusMeshFanout(t *testing.T) {
	r := require.New(t)
	const n = 4
	addrs := make([]string, n)
	for i := range addrs {
		addrs[i] = freeTCPAddr(t)
	}
	var received [n]atomic.Int32
	meshes := make([]*directConsensusMesh, n)
	for i := 0; i < n; i++ {
		idx := i
		peers := make([]string, 0, n)
		for j := 0; j < n; j++ {
			if j != i {
				peers = append(peers, addrs[j])
			}
		}
		// Include one unreachable peer to verify slow/offline peers do not stall fanout.
		peers = append(peers, "127.0.0.1:1")
		meshes[i] = newDirectConsensusMesh(addrs[i], peers, 1<<20, func(_ context.Context, _ string, data []byte) {
			if string(data) == "vote-payload" {
				received[idx].Add(1)
			}
		})
		r.NoError(meshes[i].Start(context.Background()))
	}
	t.Cleanup(func() {
		for _, m := range meshes {
			_ = m.Stop()
		}
	})

	time.Sleep(150 * time.Millisecond)

	start := time.Now()
	meshes[0].Broadcast([]byte("vote-payload"))
	r.Eventually(func() bool {
		return received[1].Load() == 1 && received[2].Load() == 1 && received[3].Load() == 1
	}, 2*time.Second, 2*time.Millisecond)
	r.Less(time.Since(start), 200*time.Millisecond)
	r.Zero(received[0].Load())
}

func TestDirectConsensusMeshListenWithoutPeersRefused(t *testing.T) {
	r := require.New(t)
	listenAddr := freeTCPAddr(t)
	mesh := newDirectConsensusMesh(listenAddr, nil, 1<<20, func(_ context.Context, _ string, _ []byte) {})
	r.Error(mesh.Start(context.Background()))
}

func TestDirectConsensusMeshAllowlistRejectsUnauthorizedPeer(t *testing.T) {
	r := require.New(t)
	listenAddr := freeTCPAddr(t)
	var received atomic.Int32
	mesh := newDirectConsensusMesh(listenAddr, []string{"192.0.2.1:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) {
		received.Add(1)
	})
	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })

	conn, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer conn.Close()

	payload := []byte("unauthorized")
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	_, _ = conn.Write(append(hdr[:], payload...))

	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	_, readErr := conn.Read(make([]byte, 1))
	r.Error(readErr)
	time.Sleep(50 * time.Millisecond)
	r.Zero(received.Load())
}

func TestDirectConsensusMeshPerIPCapAndIdleTimeout(t *testing.T) {
	r := require.New(t)
	listenAddr := freeTCPAddr(t)
	mesh := newDirectConsensusMesh(listenAddr, []string{"127.0.0.1:1"}, 1<<20, func(_ context.Context, _ string, _ []byte) {})
	mesh.maxInbound = 10
	mesh.maxPerIP = 2
	mesh.idleReadTimeout = 150 * time.Millisecond
	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })

	c1, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer c1.Close()
	c2, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer c2.Close()

	r.Eventually(func() bool { return mesh.inboundConns.Load() == 2 }, time.Second, 5*time.Millisecond)

	// Third concurrent connection from the same IP is rejected by maxPerIP.
	c3, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer c3.Close()
	_ = c3.SetReadDeadline(time.Now().Add(time.Second))
	_, readErr := c3.Read(make([]byte, 1))
	r.Error(readErr)

	// Idle connections are evicted after idleReadTimeout, freeing slots.
	r.Eventually(func() bool { return mesh.inboundConns.Load() == 0 }, 2*time.Second, 10*time.Millisecond)
}

func TestDirectConsensusMeshPeerRestartResendsFrame(t *testing.T) {
	r := require.New(t)
	recvAddr := freeTCPAddr(t)
	sendAddr := freeTCPAddr(t)

	var mu sync.Mutex
	var got []string
	startRecv := func() *directConsensusMesh {
		m := newDirectConsensusMesh(recvAddr, []string{sendAddr}, 1<<20, func(_ context.Context, _ string, data []byte) {
			mu.Lock()
			got = append(got, string(data))
			mu.Unlock()
		})
		r.NoError(m.Start(context.Background()))
		return m
	}

	recv1 := startRecv()
	sender := newDirectConsensusMesh(sendAddr, []string{recvAddr}, 1<<20, func(_ context.Context, _ string, _ []byte) {})
	r.NoError(sender.Start(context.Background()))
	t.Cleanup(func() { _ = sender.Stop() })

	// Verify initial link works.
	time.Sleep(100 * time.Millisecond)
	sender.Broadcast([]byte("warmup"))
	r.Eventually(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 1
	}, 2*time.Second, 5*time.Millisecond)

	// Restart receiver on the same address, wait briefly for EOF detection, then send 1..5.
	r.NoError(recv1.Stop())
	recv2 := startRecv()
	t.Cleanup(func() { _ = recv2.Stop() })
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	got = nil
	mu.Unlock()

	for i := 1; i <= 5; i++ {
		sender.Broadcast([]byte(fmt.Sprintf("msg-%d", i)))
		time.Sleep(10 * time.Millisecond)
	}
	r.Eventually(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 5
	}, 3*time.Second, 10*time.Millisecond)
	mu.Lock()
	r.Equal([]string{"msg-1", "msg-2", "msg-3", "msg-4", "msg-5"}, got)
	mu.Unlock()
}

func TestDirectConsensusMeshDNSRefreshRemovesStaleIPs(t *testing.T) {
	r := require.New(t)
	var currentIP atomic.Value
	currentIP.Store("192.0.2.10")

	mesh := newDirectConsensusMesh("127.0.0.1:0", []string{"delegate.example:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) {})
	mesh.lookupHost = func(_ context.Context, _ string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP(currentIP.Load().(string))}}, nil
	}
	mesh.ctx, mesh.cancel = context.WithCancel(context.Background())
	defer mesh.cancel()

	mesh.resolveAllowedHosts(context.Background())
	_, ok := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1234})
	r.True(ok)

	// DNS moves to a new IP; refresh must remove the old IP and allow the new one.
	currentIP.Store("192.0.2.20")
	mesh.allowMu.Lock()
	mesh.lastResolve = time.Now().Add(-time.Minute)
	mesh.allowMu.Unlock()

	_, okNew := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP("192.0.2.20"), Port: 1234})
	r.True(okNew)
	_, okOld := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1234})
	r.False(okOld, "stale DNS IP must be removed after refresh")
}

func TestDirectConsensusMeshDroppedCounter(t *testing.T) {
	r := require.New(t)
	mesh := newDirectConsensusMesh("127.0.0.1:0", []string{"192.0.2.1:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) {})
	// Do not start senderLoop so peer channel fills up.
	for i := 0; i < _directMeshSendQueue; i++ {
		r.Zero(mesh.Broadcast([]byte("x")))
	}
	r.Equal(1, mesh.Broadcast([]byte("overflow")))
	r.Equal(uint64(1), mesh.droppedCount.Load())
}

func TestAgentDirectConsensusReplayRelayedOnceAndExpires(t *testing.T) {
	r := require.New(t)
	var validateCalls atomic.Int32
	var dispatchCalls atomic.Int32

	a := NewAgent(
		DefaultConfig,
		1,
		hash.ZeroHash256,
		func(_ proto.Message) (bool, error) {
			validateCalls.Add(1)
			return false, nil
		},
		func(_ context.Context, _ uint32, _ string, _ proto.Message) {
			dispatchCalls.Add(1)
		},
		nil,
	).(*agent)
	now := time.Now()
	cache := newConsensusValidationCache(_directMeshSeenCacheSize, 5*time.Second)
	cache.now = func() time.Time { return now }
	a.directConsensusSeen = cache

	wire := makeConsensusWire(t, 42, "spoofed-peer")

	// Direct mesh receives and validates once.
	a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", wire)
	r.Equal(int32(1), validateCalls.Load())
	r.Equal(int32(1), dispatchCalls.Load())

	// Same wire payload sent 100 times over GossipSub under distinct pubsub IDs:
	// accepted for relay ONCE, ignored 99 times, never double-dispatched.
	accepted := 0
	for i := 0; i < 100; i++ {
		psMsg := &pubsub.Message{Message: &pb.Message{Data: wire, From: []byte(fmt.Sprintf("peer-%d", i))}}
		res := a.validateBroadcast(context.Background(), peer.ID(fmt.Sprintf("peer-%d", i)), psMsg, "self", isConsensusTopicMsgType)
		if res == pubsub.ValidationAccept {
			accepted++
			r.NoError(a.handleBroadcast(context.Background(), peer.ID(fmt.Sprintf("peer-%d", i)), wire))
		} else {
			r.Equal(pubsub.ValidationIgnore, res)
		}
	}
	r.Equal(1, accepted, "replayed payload must be relayed exactly once")
	r.Equal(int32(1), validateCalls.Load())
	r.Equal(int32(1), dispatchCalls.Load())

	// After TTL expiry, the entry is evicted and re-validated (allowing stale-height rejection).
	now = now.Add(6 * time.Second)
	psMsg := &pubsub.Message{Message: &pb.Message{Data: wire, From: []byte("late-peer")}}
	res := a.validateBroadcast(context.Background(), peer.ID("late-peer"), psMsg, "self", isConsensusTopicMsgType)
	r.Equal(pubsub.ValidationAccept, res)
	r.Equal(int32(2), validateCalls.Load())
}

func TestAgentDirectConsensusConcurrentDirectAndGossipRelay(t *testing.T) {
	r := require.New(t)
	var seenMu sync.Mutex
	seenHeights := make(map[uint64]bool)
	var validateCalls atomic.Int32
	var dispatchCalls atomic.Int32

	// Simulate a realistic vote limiter (rejects duplicate heights) plus 5ms validation latency.
	a := NewAgent(
		DefaultConfig,
		1,
		hash.ZeroHash256,
		func(msg proto.Message) (bool, error) {
			validateCalls.Add(1)
			time.Sleep(5 * time.Millisecond)
			cm := msg.(*iotextypes.ConsensusMessage)
			seenMu.Lock()
			dup := seenHeights[cm.Height]
			seenHeights[cm.Height] = true
			seenMu.Unlock()
			if dup {
				return false, scheme.ErrDuplicateConsensusBroadcast
			}
			return false, nil
		},
		func(_ context.Context, _ uint32, _ string, _ proto.Message) {
			dispatchCalls.Add(1)
		},
		nil,
	).(*agent)
	a.directConsensusSeen = newConsensusValidationCache(_directMeshSeenCacheSize, _directMeshValidationTTL)

	const total = 50
	var relayed atomic.Int32
	var wg sync.WaitGroup
	for i := uint64(1); i <= total; i++ {
		wire := makeConsensusWire(t, i, "delegate")
		wg.Add(2)
		go func(raw []byte) {
			defer wg.Done()
			a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", raw)
		}(wire)
		go func(raw []byte) {
			defer wg.Done()
			time.Sleep(1 * time.Millisecond)
			psMsg := &pubsub.Message{Message: &pb.Message{Data: raw, From: []byte("gossip-peer")}}
			if a.validateBroadcast(context.Background(), peer.ID("gossip-peer"), psMsg, "self", isConsensusTopicMsgType) == pubsub.ValidationAccept {
				relayed.Add(1)
				_ = a.handleBroadcast(context.Background(), peer.ID("gossip-peer"), raw)
			}
		}(wire)
	}
	wg.Wait()

	r.Equal(int32(total), relayed.Load(), "every concurrent gossip copy must still be relayed to non-mesh peers")
	r.Equal(int32(total), validateCalls.Load(), "validation must run once per payload hash")
	r.Equal(int32(total), dispatchCalls.Load(), "each payload must be dispatched to consensus exactly once")
}

func TestAgentDirectConsensusSenderIdentityBlockAndPanicRecovery(t *testing.T) {
	r := require.New(t)
	var gotPeerID string
	var dispatchCalls atomic.Int32
	var panicOnce atomic.Bool

	a := NewAgent(
		DefaultConfig,
		1,
		hash.ZeroHash256,
		func(_ proto.Message) (bool, error) {
			if panicOnce.Swap(false) {
				panic("simulated validator panic")
			}
			return false, nil
		},
		func(_ context.Context, _ uint32, peerID string, _ proto.Message) {
			gotPeerID = peerID
			dispatchCalls.Add(1)
		},
		nil,
	).(*agent)
	a.directConsensusSeen = newConsensusValidationCache(_directMeshSeenCacheSize, _directMeshValidationTTL)

	// 1. Spoofed broadcast.PeerId must never be passed downstream.
	wire1 := makeConsensusWire(t, 100, "victim-peer-id")
	a.handleDirectConsensus(context.Background(), "10.0.0.5:55555", wire1)
	r.Equal(int32(1), dispatchCalls.Load())
	r.Equal("direct:10.0.0.5", gotPeerID)

	// 2. Blocked peer identity is rejected before validation or dispatch.
	a.BlockPeer("direct:10.0.0.5")
	wire2 := makeConsensusWire(t, 101, "other-peer")
	a.handleDirectConsensus(context.Background(), "10.0.0.5:55556", wire2)
	r.Equal(int32(1), dispatchCalls.Load())

	// 3. Panic inside validator is recovered without crashing the node.
	panicOnce.Store(true)
	wire3 := makeConsensusWire(t, 102, "other-peer")
	r.NotPanics(func() {
		a.handleDirectConsensus(context.Background(), "10.0.0.6:55557", wire3)
	})
	r.Equal(int32(1), dispatchCalls.Load())
}
