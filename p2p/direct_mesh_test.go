// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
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
	"golang.org/x/time/rate"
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

func makeConsensusVoteMsg(height uint64) *iotextypes.ConsensusMessage {
	return &iotextypes.ConsensusMessage{
		Height: height,
		Msg: &iotextypes.ConsensusMessage_Vote{
			Vote: &iotextypes.ConsensusVote{
				BlockHash: make([]byte, 32),
				Topic:     iotextypes.ConsensusVote_LOCK,
			},
		},
	}
}

func makeConsensusProposalMsg(height uint64) *iotextypes.ConsensusMessage {
	return &iotextypes.ConsensusMessage{
		Height: height,
		Msg: &iotextypes.ConsensusMessage_BlockProposal{
			BlockProposal: &iotextypes.BlockProposal{
				Block: &iotextypes.Block{
					Header: &iotextypes.BlockHeader{
						Core: &iotextypes.BlockHeaderCore{
							Height: height,
						},
					},
				},
			},
		},
	}
}

func makeConsensusWire(t *testing.T, height uint64, spoofedPeerID string) []byte {
	t.Helper()
	return marshalConsensusBroadcast(t, makeConsensusVoteMsg(height), spoofedPeerID)
}

func marshalConsensusBroadcast(t *testing.T, cmsg *iotextypes.ConsensusMessage, peerID string) []byte {
	t.Helper()
	body, err := proto.Marshal(cmsg)
	require.NoError(t, err)
	wire, err := proto.Marshal(&iotexrpc.BroadcastMsg{
		ChainId:   1,
		PeerId:    peerID,
		MsgType:   iotexrpc.MessageType_CONSENSUS,
		MsgBody:   body,
		Timestamp: timestamppb.Now(),
	})
	require.NoError(t, err)
	return wire
}

func writeFramed(conn net.Conn, payload []byte) error {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	bufs := net.Buffers{hdr[:], payload}
	_, err := bufs.WriteTo(conn)
	return err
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
		meshes[i] = newDirectConsensusMesh(addrs[i], "", peers, 1<<20, func(_ context.Context, _ string, data []byte) directFrameStatus {
			if string(data) == "vote-payload" {
				received[idx].Add(1)
			}
			return directFrameValid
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
	mesh := newDirectConsensusMesh(listenAddr, "", nil, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	r.Error(mesh.Start(context.Background()))
}

func TestDirectConsensusMeshSkipsSelfExternalHost(t *testing.T) {
	r := require.New(t)
	mesh := newDirectConsensusMesh(
		"0.0.0.0:47000",
		"203.0.113.5",
		[]string{"203.0.113.5:47000", "203.0.113.6:47000"},
		1<<20,
		func(_ context.Context, _ string, _ []byte) directFrameStatus { return directFrameValid },
	)
	r.Len(mesh.peers, 1)
	r.Equal("203.0.113.6:47000", mesh.peers[0].addr)
	r.Equal(_directMeshMaxFrameSize, mesh.maxMsgSize)
}

func TestDirectConsensusMeshAllowlistRejectsUnauthorizedPeer(t *testing.T) {
	r := require.New(t)
	listenAddr := freeTCPAddr(t)
	var received atomic.Int32
	mesh := newDirectConsensusMesh(listenAddr, "", []string{"192.0.2.1:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		received.Add(1)
		return directFrameValid
	})
	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })

	conn, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer conn.Close()

	_ = writeFramed(conn, []byte("unauthorized"))

	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	_, readErr := conn.Read(make([]byte, 1))
	r.Error(readErr)
	var netErr net.Error
	if errors.As(readErr, &netErr) {
		r.False(netErr.Timeout(), "unauthorized peer must be closed immediately, not via timeout")
	}
	time.Sleep(50 * time.Millisecond)
	r.Zero(received.Load())
}

func TestDirectConsensusMeshPerIPCapAndIdleTimeout(t *testing.T) {
	r := require.New(t)
	listenAddr := freeTCPAddr(t)
	mesh := newDirectConsensusMesh(listenAddr, "", []string{"127.0.0.1:1"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	mesh.maxInbound = 10
	mesh.maxPerIP = 2
	mesh.idleReadTimeout = 500 * time.Millisecond
	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })

	c1, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer c1.Close()
	c2, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer c2.Close()

	r.Eventually(func() bool { return mesh.inboundConns.Load() == 2 }, time.Second, 5*time.Millisecond)

	// Third concurrent connection from the same IP is rejected immediately by maxPerIP
	// (must fail with EOF/reset well before idleReadTimeout, not a read timeout).
	start := time.Now()
	c3, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer c3.Close()
	_ = c3.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, readErr := c3.Read(make([]byte, 1))
	r.Error(readErr)
	var netErr net.Error
	if errors.As(readErr, &netErr) {
		r.False(netErr.Timeout(), "excess per-IP connection must be closed immediately, not via timeout")
	}
	r.Less(time.Since(start), 250*time.Millisecond)
	r.Equal(int64(2), mesh.inboundConns.Load())

	// Idle connections are evicted after idleReadTimeout, freeing slots.
	r.Eventually(func() bool { return mesh.inboundConns.Load() == 0 }, 2*time.Second, 10*time.Millisecond)
}

func TestDirectConsensusMeshRateLimitMalformedAndIdleTimer(t *testing.T) {
	r := require.New(t)
	var netErr net.Error

	// 1. Burst of 50 ignored frames is capped by per-connection rate limit before
	// onMessage, and ignored frames must NOT refresh idleReadTimeout.
	listenAddr1 := freeTCPAddr(t)
	var onMsgCalls atomic.Int32
	mesh1 := newDirectConsensusMesh(listenAddr1, "", []string{"127.0.0.1:1"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		onMsgCalls.Add(1)
		return directFrameIgnored
	})
	mesh1.perConnRate = rate.Limit(5)
	mesh1.perConnBurst = 5
	mesh1.idleReadTimeout = 200 * time.Millisecond
	r.NoError(mesh1.Start(context.Background()))
	t.Cleanup(func() { _ = mesh1.Stop() })

	c1, err := net.DialTimeout("tcp", listenAddr1, time.Second)
	r.NoError(err)
	defer c1.Close()
	for i := 0; i < 50; i++ {
		_ = writeFramed(c1, []byte("ignored-vote"))
	}
	// Connection must be evicted after idleReadTimeout despite receiving frames.
	_ = c1.SetReadDeadline(time.Now().Add(time.Second))
	_, err = c1.Read(make([]byte, 1))
	r.Error(err)
	if errors.As(err, &netErr) {
		r.False(netErr.Timeout(), "connection sending only ignored frames must be closed at idleReadTimeout")
	}
	r.LessOrEqual(onMsgCalls.Load(), int32(10), "per-connection rate limit must bound decoding/validation calls")

	// 2. Malformed frame disconnects the peer immediately (well before idleReadTimeout).
	listenAddr2 := freeTCPAddr(t)
	mesh2 := newDirectConsensusMesh(listenAddr2, "", []string{"127.0.0.1:1"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameMalformed
	})
	mesh2.idleReadTimeout = 5 * time.Second
	r.NoError(mesh2.Start(context.Background()))
	t.Cleanup(func() { _ = mesh2.Stop() })

	c2, err := net.DialTimeout("tcp", listenAddr2, time.Second)
	r.NoError(err)
	defer c2.Close()
	start := time.Now()
	r.NoError(writeFramed(c2, []byte("malformed")))
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = c2.Read(make([]byte, 1))
	r.Error(err)
	if errors.As(err, &netErr) {
		r.False(netErr.Timeout(), "malformed frame must disconnect immediately")
	}
	r.Less(time.Since(start), 500*time.Millisecond)
}

func TestDirectConsensusMeshPeerRestartResendsFrame(t *testing.T) {
	r := require.New(t)
	recvAddr := freeTCPAddr(t)
	sendAddr := freeTCPAddr(t)

	var mu sync.Mutex
	var got []string
	startRecv := func() *directConsensusMesh {
		m := newDirectConsensusMesh(recvAddr, "", []string{sendAddr}, 1<<20, func(_ context.Context, _ string, data []byte) directFrameStatus {
			mu.Lock()
			got = append(got, string(data))
			mu.Unlock()
			return directFrameValid
		})
		r.NoError(m.Start(context.Background()))
		return m
	}

	recv1 := startRecv()
	sender := newDirectConsensusMesh(sendAddr, "", []string{recvAddr}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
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

	// Restart receiver on the same address, then send 1..5 immediately.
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

type failWriteConn struct {
	net.Conn
}

func (f *failWriteConn) Write(_ []byte) (int, error) {
	return 0, errors.New("simulated mid-flight write failure")
}

func TestDirectConsensusMeshWriteFailureResendsFrame(t *testing.T) {
	r := require.New(t)
	var dialCount atomic.Int32
	received := make(chan string, 1)

	sender := newDirectConsensusMesh("", "", []string{"127.0.0.1:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	sender.dialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		n := dialCount.Add(1)
		c1, c2 := net.Pipe()
		if n == 1 {
			// Keep server side open so watchOutboundClose does not tear it down
			// before writeFrame runs; Write fails deterministically to exercise resend.
			t.Cleanup(func() { _ = c2.Close() })
			return &failWriteConn{Conn: c1}, nil
		}
		go func() {
			defer c2.Close()
			var hdr [4]byte
			if _, err := io.ReadFull(c2, hdr[:]); err != nil {
				return
			}
			sz := int(binary.BigEndian.Uint32(hdr[:]))
			buf := make([]byte, sz)
			if _, err := io.ReadFull(c2, buf); err != nil {
				return
			}
			received <- string(buf)
		}()
		return c1, nil
	}
	r.NoError(sender.Start(context.Background()))
	t.Cleanup(func() { _ = sender.Stop() })

	r.Eventually(func() bool { return dialCount.Load() == 1 }, time.Second, 5*time.Millisecond)

	sender.Broadcast([]byte("must-arrive"))
	select {
	case msg := <-received:
		r.Equal("must-arrive", msg)
	case <-time.After(2 * time.Second):
		r.Fail("expected frame to arrive via reconnect-and-resend")
	}
	r.Equal(uint64(1), sender.resendCount.Load(), "write failure must trigger exactly one resend")
	r.Equal(int32(2), dialCount.Load(), "resend must redial once")
}

func TestDirectConsensusMeshDNSRefreshRemovesStaleIPs(t *testing.T) {
	r := require.New(t)
	var currentIP atomic.Value
	currentIP.Store("192.0.2.10")
	var lookups atomic.Int32

	listenAddr := freeTCPAddr(t)
	mesh := newDirectConsensusMesh(listenAddr, "", []string{"delegate.example:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	mesh.dnsRefreshInterval = 30 * time.Millisecond
	mesh.lookupHost = func(_ context.Context, _ string) ([]net.IPAddr, error) {
		lookups.Add(1)
		return []net.IPAddr{{IP: net.ParseIP(currentIP.Load().(string))}}, nil
	}
	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })

	_, ok := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1234})
	r.True(ok)

	// Unknown IP checks in accept path must NOT synchronously trigger DNS lookups.
	beforeLookups := lookups.Load()
	_, okUnknown := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP("198.51.100.99"), Port: 1234})
	r.False(okUnknown)
	r.Equal(beforeLookups, lookups.Load())

	// DNS moves to a new IP; background refresh removes old IP and allows new one.
	currentIP.Store("192.0.2.20")
	r.Eventually(func() bool {
		_, okNew := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP("192.0.2.20"), Port: 1234})
		_, okOld := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1234})
		return okNew && !okOld
	}, 2*time.Second, 15*time.Millisecond, "periodic DNS refresh must allow new IP and remove stale IP")
}

func TestDirectConsensusMeshDroppedCounter(t *testing.T) {
	r := require.New(t)
	mesh := newDirectConsensusMesh("127.0.0.1:0", "", []string{"192.0.2.1:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	// Do not start senderLoop so peer channel fills up.
	for i := 0; i < _directMeshSendQueue; i++ {
		r.Zero(mesh.Broadcast([]byte("x")))
	}
	r.Equal(1, mesh.Broadcast([]byte("overflow")))
	r.Equal(uint64(1), mesh.droppedCount.Load())

	// Dial failure in senderLoop also increments droppedCount.
	unreachable := newDirectConsensusMesh("", "", []string{"127.0.0.1:1"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	r.NoError(unreachable.Start(context.Background()))
	t.Cleanup(func() { _ = unreachable.Stop() })
	unreachable.Broadcast([]byte("drop-on-dial-fail"))
	r.Eventually(func() bool {
		return unreachable.droppedCount.Load() >= 1
	}, 3*time.Second, 10*time.Millisecond)
}

func TestAgentBroadcastOutboundVotesOnlyOverDirectMesh(t *testing.T) {
	r := require.New(t)
	peerAddr := freeTCPAddr(t)
	localAddr := freeTCPAddr(t)

	var directMu sync.Mutex
	var directReceived []*iotextypes.ConsensusMessage
	peerMesh := newDirectConsensusMesh(peerAddr, "", []string{localAddr}, 1<<20, func(_ context.Context, _ string, data []byte) directFrameStatus {
		var b iotexrpc.BroadcastMsg
		if err := proto.Unmarshal(data, &b); err != nil {
			return directFrameMalformed
		}
		var cm iotextypes.ConsensusMessage
		if err := proto.Unmarshal(b.MsgBody, &cm); err != nil {
			return directFrameMalformed
		}
		directMu.Lock()
		directReceived = append(directReceived, &cm)
		directMu.Unlock()
		return directFrameValid
	})
	r.NoError(peerMesh.Start(context.Background()))
	t.Cleanup(func() { _ = peerMesh.Stop() })

	cfg := DefaultConfig
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.DirectConsensusListen = localAddr
	cfg.DirectConsensusPeers = []string{peerAddr}

	a := NewAgent(
		cfg,
		1,
		hash.ZeroHash256,
		func(_ proto.Message) (bool, error) { return false, nil },
		func(_ context.Context, _ uint32, _ string, _ proto.Message) {},
		nil,
	)
	r.NoError(a.Start(context.Background()))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })

	time.Sleep(150 * time.Millisecond)

	// 1. Block proposal MUST stay on GossipSub and NEVER traverse the direct mesh.
	proposal := makeConsensusProposalMsg(10)
	r.NoError(a.BroadcastOutbound(context.Background(), proposal))
	time.Sleep(100 * time.Millisecond)
	directMu.Lock()
	r.Empty(directReceived, "block proposals must never be sent over the direct mesh")
	directMu.Unlock()

	// 2. Consensus vote MUST route over the direct mesh (and also enqueue to GossipSub).
	vote := makeConsensusVoteMsg(10)
	r.NoError(a.BroadcastOutbound(context.Background(), vote))
	r.Eventually(func() bool {
		directMu.Lock()
		defer directMu.Unlock()
		return len(directReceived) == 1
	}, 2*time.Second, 5*time.Millisecond)

	directMu.Lock()
	r.NotNil(directReceived[0].GetVote(), "direct mesh must carry consensus votes")
	r.Equal(uint64(10), directReceived[0].GetHeight())
	directMu.Unlock()
}

func TestAgentDirectConsensusRejectsBlockProposal(t *testing.T) {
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
	a.directConsensusSeen = newConsensusValidationCache(_directMeshSeenCacheSize, _directMeshValidationTTL)

	proposalWire := marshalConsensusBroadcast(t, makeConsensusProposalMsg(77), "delegate")
	status := a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", proposalWire)
	r.Equal(directFrameMalformed, status, "non-vote consensus message on direct mesh must be rejected as malformed")
	r.Zero(validateCalls.Load())
	r.Zero(dispatchCalls.Load())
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
	r.Equal(directFrameValid, a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", wire))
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
	r.Equal(directFrameValid, a.handleDirectConsensus(context.Background(), "10.0.0.5:55555", wire1))
	r.Equal(int32(1), dispatchCalls.Load())
	r.Equal("direct:10.0.0.5", gotPeerID)

	// 2. Blocked peer identity is rejected before validation or dispatch.
	a.BlockPeer("direct:10.0.0.5")
	wire2 := makeConsensusWire(t, 101, "other-peer")
	r.Equal(directFrameMalformed, a.handleDirectConsensus(context.Background(), "10.0.0.5:55556", wire2))
	r.Equal(int32(1), dispatchCalls.Load())

	// 3. Panic inside validator is recovered without crashing the node.
	panicOnce.Store(true)
	wire3 := makeConsensusWire(t, 102, "other-peer")
	r.NotPanics(func() {
		r.Equal(directFrameIgnored, a.handleDirectConsensus(context.Background(), "10.0.0.6:55557", wire3))
	})
	r.Equal(int32(1), dispatchCalls.Load())
}

func TestDirectConsensusRewrappedEnvelopeStillRelaysOnGossipSub(t *testing.T) {
	r := require.New(t)
	var validateCalls atomic.Int32
	var dispatchCalls atomic.Int32

	a := NewAgent(
		DefaultConfig,
		1,
		hash.ZeroHash256,
		func(_ proto.Message) (bool, error) {
			if validateCalls.Add(1) > 1 {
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

	vote := makeConsensusVoteMsg(55)
	// Direct mesh receives the vote wrapped in envelope #1 (PeerId="rewrapper", ts=now).
	directWire := marshalConsensusBroadcast(t, vote, "rewrapper")
	r.Equal(directFrameValid, a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", directWire))
	r.Equal(int32(1), validateCalls.Load())
	r.Equal(int32(1), dispatchCalls.Load())

	// Genuine GossipSub copy arrives wrapped in envelope #2 (different PeerId + Timestamp).
	// Because directConsensusSeen keys on the canonical inner vote, it hits the cached
	// entry, relays once on GossipSub, and does NOT double-dispatch or re-validate.
	time.Sleep(2 * time.Millisecond)
	gossipWire := marshalConsensusBroadcast(t, vote, "honest-delegate")
	r.NotEqual(directWire, gossipWire)

	psMsg := &pubsub.Message{Message: &pb.Message{Data: gossipWire, From: []byte("honest-delegate")}}
	r.Equal(pubsub.ValidationAccept, a.validateBroadcast(context.Background(), peer.ID("honest-delegate"), psMsg, "self", isConsensusTopicMsgType))
	r.NoError(a.handleBroadcast(context.Background(), peer.ID("honest-delegate"), gossipWire))
	r.Equal(int32(1), validateCalls.Load())
	r.Equal(int32(1), dispatchCalls.Load())

	// A second GossipSub copy under a third envelope is ignored (relayed at most once).
	gossipWire2 := marshalConsensusBroadcast(t, vote, "other-peer")
	psMsg2 := &pubsub.Message{Message: &pb.Message{Data: gossipWire2, From: []byte("other-peer")}}
	r.Equal(pubsub.ValidationIgnore, a.validateBroadcast(context.Background(), peer.ID("other-peer"), psMsg2, "self", isConsensusTopicMsgType))
}

func TestDirectConsensusMeshSkipsLocalInterfaceIPOnWildcardBind(t *testing.T) {
	r := require.New(t)
	mesh := newDirectConsensusMesh(
		"0.0.0.0:47000",
		"",
		[]string{"127.0.0.1:47000", "127.0.0.1:47001", "203.0.113.9:47000"},
		1<<20,
		func(_ context.Context, _ string, _ []byte) directFrameStatus { return directFrameValid },
	)
	got := make([]string, 0, len(mesh.peers))
	for _, p := range mesh.peers {
		got = append(got, p.addr)
	}
	r.NotContains(got, "127.0.0.1:47000", "wildcard bind must skip local loopback IP on the same listen port")
	r.Contains(got, "127.0.0.1:47001", "different port on loopback must remain dialable")
	r.Contains(got, "203.0.113.9:47000")
}

func TestDirectConsensusVoteResendAfterTTLAccepted(t *testing.T) {
	r := require.New(t)
	now := time.Unix(1_700_000_000, 0)

	var validateCalls atomic.Int32
	var dispatchCalls atomic.Int32
	var downstreamAccepted atomic.Bool

	a := NewAgent(
		DefaultConfig,
		1,
		hash.ZeroHash256,
		func(_ proto.Message) (bool, error) {
			validateCalls.Add(1)
			return false, nil
		},
		func(_ context.Context, _ uint32, _ string, _ proto.Message) {
			// Simulate consensus rejecting the first delivery (e.g. COMMIT
			// arrived before its block) and accepting the subsequent resend.
			if dispatchCalls.Add(1) >= 2 {
				downstreamAccepted.Store(true)
			}
		},
		nil,
	).(*agent)
	cache := newConsensusValidationCache(_directMeshSeenCacheSize, _directMeshValidationTTL)
	cache.now = func() time.Time { return now }
	a.directConsensusSeen = cache
	r.Equal(2*time.Second, _directMeshValidationTTL)

	vote := makeConsensusVoteMsg(77)
	wire1 := marshalConsensusBroadcast(t, vote, "delegate-a")

	// First delivery via direct mesh + first GossipSub relay succeed.
	r.Equal(directFrameValid, a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", wire1))
	psMsg1 := &pubsub.Message{Message: &pb.Message{Data: wire1, From: []byte("delegate-a")}}
	r.Equal(pubsub.ValidationAccept, a.validateBroadcast(context.Background(), peer.ID("delegate-a"), psMsg1, "self", isConsensusTopicMsgType))
	r.NoError(a.handleBroadcast(context.Background(), peer.ID("delegate-a"), wire1))
	r.Equal(int32(1), validateCalls.Load())
	r.Equal(int32(1), dispatchCalls.Load())
	r.False(downstreamAccepted.Load())

	// Immediate replay within the 2-second window is suppressed for both delivery and relay.
	now = now.Add(time.Second)
	wire2 := marshalConsensusBroadcast(t, vote, "delegate-a")
	r.Equal(directFrameValid, a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", wire2))
	psMsg2 := &pubsub.Message{Message: &pb.Message{Data: wire2, From: []byte("delegate-a")}}
	r.Equal(pubsub.ValidationIgnore, a.validateBroadcast(context.Background(), peer.ID("delegate-a"), psMsg2, "self", isConsensusTopicMsgType))
	r.Equal(int32(1), dispatchCalls.Load())

	// After the 2-second window elapses, an intentional consensus resend is
	// re-validated, delivered downstream, and relayed on GossipSub.
	now = now.Add(2 * time.Second)
	wire3 := marshalConsensusBroadcast(t, vote, "delegate-a")
	r.Equal(directFrameValid, a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", wire3))
	psMsg3 := &pubsub.Message{Message: &pb.Message{Data: wire3, From: []byte("delegate-a")}}
	r.Equal(pubsub.ValidationAccept, a.validateBroadcast(context.Background(), peer.ID("delegate-a"), psMsg3, "self", isConsensusTopicMsgType))
	r.Equal(int32(2), validateCalls.Load())
	r.Equal(int32(2), dispatchCalls.Load())
	r.True(downstreamAccepted.Load())
}

func TestDirectConsensusSizeCheckBeforeSharedCache(t *testing.T) {
	r := require.New(t)
	var validateCalls atomic.Int32
	a := NewAgent(
		DefaultConfig,
		1,
		hash.ZeroHash256,
		func(_ proto.Message) (bool, error) {
			validateCalls.Add(1)
			return false, nil
		},
		func(_ context.Context, _ uint32, _ string, _ proto.Message) {},
		nil,
	).(*agent)
	a.directConsensusSeen = newConsensusValidationCache(_directMeshSeenCacheSize, _directMeshValidationTTL)

	// Cache a clean vote as valid first.
	cleanVote := makeConsensusVoteMsg(88)
	cleanWire := marshalConsensusBroadcast(t, cleanVote, "delegate-a")
	r.Equal(directFrameValid, a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", cleanWire))
	r.Equal(int32(1), validateCalls.Load())

	// Construct a copy of the exact same signed vote padded with oversized unknown
	// fields (> maxDirectConsensusUnknownBytes) and verify both ingress paths
	// reject it BEFORE hitting the shared valid cache entry.
	paddedVote := makeConsensusVoteMsg(88)
	paddedBody, err := proto.Marshal(paddedVote)
	r.NoError(err)
	// Append an unknown length-delimited field #99 of 600 bytes (> 512).
	// Encode field 99 wire tag using varint: (99<<3)|2 = 794 -> [0x9a, 0x06], len 600 -> [0xd8, 0x04].
	paddedBody = append(paddedBody, 0x9a, 0x06, 0xd8, 0x04)
	paddedBody = append(paddedBody, make([]byte, 600)...)
	paddedWire, err := proto.Marshal(&iotexrpc.BroadcastMsg{
		ChainId:   1,
		PeerId:    "delegate-a",
		MsgType:   iotexrpc.MessageType_CONSENSUS,
		MsgBody:   paddedBody,
		Timestamp: timestamppb.Now(),
	})
	r.NoError(err)

	r.Equal(directFrameMalformed, a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", paddedWire))
	psMsg := &pubsub.Message{Message: &pb.Message{Data: paddedWire, From: []byte("delegate-a")}}
	r.Equal(pubsub.ValidationReject, a.validateBroadcast(context.Background(), peer.ID("delegate-a"), psMsg, "self", isConsensusTopicMsgType))
	r.Equal(int32(1), validateCalls.Load())
}

func TestDirectConsensusMeshWildcardSkipsHostnameAliases(t *testing.T) {
	r := require.New(t)

	// Static localhost alias on same listen port is skipped immediately; different port is kept.
	mesh := newDirectConsensusMesh(
		"0.0.0.0:47000",
		"",
		[]string{"localhost:47000", "LOCALHOST.:47000", "localhost:47001", "self.delegate.example:47000", "203.0.113.9:47000"},
		1<<20,
		func(_ context.Context, _ string, _ []byte) directFrameStatus { return directFrameValid },
	)
	got := make([]string, 0, len(mesh.peers))
	for _, p := range mesh.peers {
		got = append(got, p.addr)
	}
	r.NotContains(got, "localhost:47000")
	r.NotContains(got, "LOCALHOST.:47000")
	r.Contains(got, "localhost:47001")
	r.Contains(got, "203.0.113.9:47000")

	// DNS name resolving to a local interface IP on the same listen port must
	// not be dialed by senderLoop and must not add local IP to allowedIPs.
	var dialedSelf atomic.Int32
	dnsMesh := newDirectConsensusMesh(
		"0.0.0.0:47000",
		"",
		[]string{"self.delegate.example:47000"},
		1<<20,
		func(_ context.Context, _ string, _ []byte) directFrameStatus { return directFrameValid },
	)
	dnsMesh.listenAddr = "" // avoid binding 0.0.0.0:47000 in test while preserving listenPort/localIPs
	dnsMesh.lookupHost = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "self.delegate.example" {
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
		return nil, errors.New("unknown")
	}
	dnsMesh.dialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr == "self.delegate.example:47000" {
			dialedSelf.Add(1)
		}
		return nil, errors.New("unexpected dial")
	}
	r.NoError(dnsMesh.Start(context.Background()))
	t.Cleanup(func() { _ = dnsMesh.Stop() })

	r.True(dnsMesh.isPeerSelfAddr("self.delegate.example:47000"))
	_, allowed := dnsMesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12345})
	r.False(allowed, "local interface IP from self hostname alias must not be allowlisted")
	r.Zero(dialedSelf.Load(), "self hostname alias must not be dialed")
}

func TestDirectConsensusMeshClosesInboundOnDNSRotationAndBlock(t *testing.T) {
	r := require.New(t)
	var currentIP atomic.Value
	currentIP.Store("127.0.0.1")
	var blocked atomic.Bool

	listenAddr := freeTCPAddr(t)
	mesh := newDirectConsensusMesh(listenAddr, "", []string{"delegate.example:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	mesh.dnsRefreshInterval = 25 * time.Millisecond
	mesh.lookupHost = func(_ context.Context, _ string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP(currentIP.Load().(string))}}, nil
	}
	mesh.isPeerBlocked = func(_ string) bool {
		return blocked.Load()
	}
	// Prevent outbound senderLoop from dialing delegate.example:47000.
	mesh.dialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, errors.New("dial disabled in test")
	}
	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })

	// 1. Active inbound connection is closed when DNS rotates away from 127.0.0.1.
	conn1, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer conn1.Close()
	r.Eventually(func() bool { return mesh.inboundConns.Load() == 1 }, time.Second, 10*time.Millisecond)

	currentIP.Store("192.0.2.99")
	r.Eventually(func() bool { return mesh.inboundConns.Load() == 0 }, 2*time.Second, 15*time.Millisecond,
		"active inbound connection must close when allowlist rotates away")

	// 2. Rotate back to 127.0.0.1, connect, then block the peer and verify active conn closes.
	currentIP.Store("127.0.0.1")
	r.Eventually(func() bool {
		_, ok := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234})
		return ok
	}, 2*time.Second, 15*time.Millisecond)

	conn2, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer conn2.Close()
	r.Eventually(func() bool { return mesh.inboundConns.Load() == 1 }, time.Second, 10*time.Millisecond)

	blocked.Store(true)
	mesh.closeDisallowedConns()
	r.Eventually(func() bool { return mesh.inboundConns.Load() == 0 }, time.Second, 10*time.Millisecond,
		"active inbound connection must close when peer is blocked")

	// 3. New inbound connection from a blocked peer is rejected at acceptLoop.
	conn3, err := net.DialTimeout("tcp", listenAddr, time.Second)
	if err == nil {
		defer conn3.Close()
		_ = conn3.SetReadDeadline(time.Now().Add(time.Second))
		var b [1]byte
		_, readErr := conn3.Read(b[:])
		r.Error(readErr, "blocked peer must be closed immediately by acceptLoop")
	}
	r.Zero(mesh.inboundConns.Load())
}

type fakeRemoteAddrConn struct {
	net.Conn
	remote net.Addr
}

func (f *fakeRemoteAddrConn) RemoteAddr() net.Addr { return f.remote }

func TestDirectConsensusMeshOutboundReconnectsOnDNSRotation(t *testing.T) {
	r := require.New(t)
	var currentIP atomic.Value
	currentIP.Store("192.0.2.10")
	var dialIPs []string
	var dialMu sync.Mutex
	var dialCount atomic.Int32

	mesh := newDirectConsensusMesh("", "", []string{"delegate.example:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	mesh.dnsRefreshInterval = 25 * time.Millisecond
	mesh.lookupHost = func(_ context.Context, _ string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP(currentIP.Load().(string))}}, nil
	}
	mesh.dialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		ip := currentIP.Load().(string)
		dialMu.Lock()
		dialIPs = append(dialIPs, ip)
		dialMu.Unlock()
		dialCount.Add(1)
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c2.Close() })
		return &fakeRemoteAddrConn{
			Conn:   c1,
			remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: 47000},
		}, nil
	}
	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })

	r.Eventually(func() bool { return dialCount.Load() >= 1 }, time.Second, 10*time.Millisecond)

	// Rotate DNS to 192.0.2.20; senderLoop must close the stale 192.0.2.10 conn and dial 192.0.2.20.
	currentIP.Store("192.0.2.20")
	r.Eventually(func() bool {
		dialMu.Lock()
		defer dialMu.Unlock()
		for _, ip := range dialIPs {
			if ip == "192.0.2.20" {
				return true
			}
		}
		return false
	}, 2*time.Second, 20*time.Millisecond, "senderLoop must reconnect when DNS resolves to a new IP")
}

func TestDirectConsensusMeshBlockedDNSPeerDoesNotDial(t *testing.T) {
	r := require.New(t)
	var dialCount atomic.Int32
	const blockedIP = "192.0.2.55"

	mesh := newDirectConsensusMesh("", "", []string{"blocked.delegate.example:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	mesh.lookupHost = func(_ context.Context, _ string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP(blockedIP)}}, nil
	}
	mesh.isPeerBlocked = func(remoteAddr string) bool {
		host, _, err := net.SplitHostPort(remoteAddr)
		if err != nil {
			host = remoteAddr
		}
		return host == blockedIP
	}
	mesh.dialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		dialCount.Add(1)
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c2.Close() })
		return &fakeRemoteAddrConn{
			Conn:   c1,
			remote: &net.TCPAddr{IP: net.ParseIP(blockedIP), Port: 47000},
		}, nil
	}

	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })

	// Broadcast frames and wait past a retry tick; senderLoop must skip dialing completely.
	mesh.Broadcast([]byte("vote-1"))
	mesh.Broadcast([]byte("vote-2"))
	time.Sleep(_directMeshRetryInterval + 150*time.Millisecond)
	r.Zero(dialCount.Load(), "blocked DNS peer must not be dialed")
}

func TestDirectConsensusMeshStartupDNSOutageRecoversWithoutWaitingRefresh(t *testing.T) {
	r := require.New(t)
	var dnsReady atomic.Bool
	const recoveredIP = "192.0.2.77"
	received := make(chan string, 1)

	mesh := newDirectConsensusMesh("", "", []string{"flaky.delegate.example:47000"}, 1<<20, func(_ context.Context, _ string, _ []byte) directFrameStatus {
		return directFrameValid
	})
	// Keep the periodic refresh interval long (30s) so recovery must come from
	// on-demand resolution inside isOutboundConnAllowed, not the background ticker.
	mesh.dnsRefreshInterval = _directMeshDNSRefreshInterval
	mesh.lookupHost = func(_ context.Context, _ string) ([]net.IPAddr, error) {
		if !dnsReady.Load() {
			return nil, errors.New("temporary DNS outage")
		}
		return []net.IPAddr{{IP: net.ParseIP(recoveredIP)}}, nil
	}
	mesh.dialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		if !dnsReady.Load() {
			return nil, errors.New("dial failed during DNS outage")
		}
		c1, c2 := net.Pipe()
		go func() {
			defer c2.Close()
			var hdr [4]byte
			if _, err := io.ReadFull(c2, hdr[:]); err != nil {
				return
			}
			sz := int(binary.BigEndian.Uint32(hdr[:]))
			buf := make([]byte, sz)
			if _, err := io.ReadFull(c2, buf); err != nil {
				return
			}
			received <- string(buf)
		}()
		return &fakeRemoteAddrConn{
			Conn:   c1,
			remote: &net.TCPAddr{IP: net.ParseIP(recoveredIP), Port: 47000},
		}, nil
	}

	// Start while DNS is down: hostAllowedIPs has no entry for flaky.delegate.example.
	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })
	_, allowedBefore := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP(recoveredIP), Port: 47000})
	r.False(allowedBefore)

	// DNS recovers; broadcasting a vote must dial, refresh hostAllowedIPs on demand,
	// keep the connection open, and deliver the frame well before the 30s ticker.
	dnsReady.Store(true)
	mesh.Broadcast([]byte("recovered-vote"))

	select {
	case msg := <-received:
		r.Equal("recovered-vote", msg)
	case <-time.After(3 * time.Second):
		r.Fail("expected outbound connection to succeed immediately after startup DNS outage recovered")
	}
	_, allowedAfter := mesh.isAllowedRemote(&net.TCPAddr{IP: net.ParseIP(recoveredIP), Port: 47000})
	r.True(allowedAfter)
}
