// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"encoding/binary"
	"net"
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
)

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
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

func TestDirectConsensusMeshAllowlistRejectsUnauthorizedPeer(t *testing.T) {
	r := require.New(t)
	listenAddr := freeTCPAddr(t)
	var received atomic.Int32
	// Configure an allowlist containing only 192.0.2.1 (TEST-NET-1), not 127.0.0.1.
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

	// Server must close unauthorized inbound socket without delivering payload.
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1)
	_, readErr := conn.Read(buf)
	r.Error(readErr)
	time.Sleep(50 * time.Millisecond)
	r.Zero(received.Load())
}

func TestDirectConsensusMeshInboundCap(t *testing.T) {
	r := require.New(t)
	listenAddr := freeTCPAddr(t)
	mesh := newDirectConsensusMesh(listenAddr, []string{"127.0.0.1:1"}, 1<<20, func(_ context.Context, _ string, _ []byte) {})
	mesh.maxInbound = 2
	r.NoError(mesh.Start(context.Background()))
	t.Cleanup(func() { _ = mesh.Stop() })

	c1, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer c1.Close()
	c2, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer c2.Close()

	r.Eventually(func() bool { return mesh.inboundConns.Load() == 2 }, time.Second, 5*time.Millisecond)

	// Third concurrent connection must be closed immediately by the cap.
	c3, err := net.DialTimeout("tcp", listenAddr, time.Second)
	r.NoError(err)
	defer c3.Close()
	_ = c3.SetReadDeadline(time.Now().Add(time.Second))
	_, readErr := c3.Read(make([]byte, 1))
	r.Error(readErr)
	r.LessOrEqual(mesh.inboundConns.Load(), int64(2))
}

func TestAgentDirectConsensusDedupAndFastPath(t *testing.T) {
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
	a.directConsensusSeen = newDirectSeenCache(_directMeshSeenCacheSize)

	cmsg := &iotextypes.ConsensusMessage{Height: 42}
	body, err := proto.Marshal(cmsg)
	r.NoError(err)
	wire, err := proto.Marshal(&iotexrpc.BroadcastMsg{
		ChainId:   1,
		PeerId:    "delegate-1",
		MsgType:   iotexrpc.MessageType_CONSENSUS,
		MsgBody:   body,
		Timestamp: timestamppb.Now(),
	})
	r.NoError(err)

	// 1. Direct mesh wins the race: validated and dispatched once.
	a.handleDirectConsensus(context.Background(), "10.0.0.1:47000", wire)
	r.Equal(int32(1), validateCalls.Load())
	r.Equal(int32(1), dispatchCalls.Load())

	// 2. GossipSub delivers the exact same wire payload later:
	//    validateBroadcast returns ValidationAccept without re-validating,
	//    and handleBroadcast skips duplicate dispatch.
	psMsg := &pubsub.Message{Message: &pb.Message{Data: wire, From: []byte("peer-1")}}
	res := a.validateBroadcast(context.Background(), peer.ID("peer-1"), psMsg, "self", isConsensusTopicMsgType)
	r.Equal(pubsub.ValidationAccept, res)
	r.Equal(int32(1), validateCalls.Load())

	r.NoError(a.handleBroadcast(context.Background(), peer.ID("peer-1"), wire))
	r.Equal(int32(1), dispatchCalls.Load())

	// 3. Reverse order (GossipSub first, then direct mesh): also dispatched once.
	cmsg2 := &iotextypes.ConsensusMessage{Height: 43}
	body2, err := proto.Marshal(cmsg2)
	r.NoError(err)
	wire2, err := proto.Marshal(&iotexrpc.BroadcastMsg{
		ChainId:   1,
		PeerId:    "delegate-2",
		MsgType:   iotexrpc.MessageType_CONSENSUS,
		MsgBody:   body2,
		Timestamp: timestamppb.Now(),
	})
	r.NoError(err)

	r.NoError(a.handleBroadcast(context.Background(), peer.ID("peer-2"), wire2))
	r.Equal(int32(2), dispatchCalls.Load())
	a.handleDirectConsensus(context.Background(), "10.0.0.2:47000", wire2)
	r.Equal(int32(2), dispatchCalls.Load())
	r.Equal(int32(1), validateCalls.Load())
}
