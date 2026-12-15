// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blocksync

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
)

func TestPendingRequestMatching(t *testing.T) {
	h := newSyncHarness(t, 10)
	pid := peer.ID("honest-server").String()
	// Consume inside send to prove registration precedes even immediate replies.
	h.bs.unicastOutbound = func(_ context.Context, p peer.AddrInfo, _ proto.Message) error {
		require.Equal(t, pid, p.ID.String())
		require.False(t, h.bs.MatchesPendingRequest("other", 14))
		for _, height := range []uint64{14, 12, 13, 11} {
			require.True(t, h.bs.MatchesPendingRequest(pid, height))
			require.False(t, h.bs.MatchesPendingRequest(pid, height))
		}
		require.False(t, h.bs.MatchesPendingRequest(pid, 15))
		return nil
	}
	h.bs.requestBlock(context.Background(), 11, 14, 1)
	// A real retry grants a fresh allowance, including out-of-order responses.
	h.bs.requestBlock(context.Background(), 11, 14, 1)
}

func TestPendingExpiryAndBounds(t *testing.T) {
	bs := &blockSyncer{cfg: Config{Interval: time.Minute}}
	now := time.Now()
	require.True(t, bs.recordPendingRequest("expired", 1, 3, now.Add(-4*time.Minute)))
	require.False(t, bs.MatchesPendingRequest("expired", 2))
	require.True(t, bs.recordPendingRequest("live", 1, 3, now))
	require.WithinDuration(t, now.Add(3*time.Minute), bs.pending["live"][1].expiry, time.Millisecond)
	require.NotContains(t, bs.pending, "expired")
	require.False(t, bs.recordPendingRequest("large", 0, ^uint64(0), now))
	bs = &blockSyncer{}
	for i := 0; i < maxPendingBlocks/maxPendingPerPeer; i++ {
		require.True(t, bs.recordPendingRequest(fmt.Sprint(i), 1, maxPendingPerPeer, now))
	}
	require.False(t, bs.recordPendingRequest("overflow", 1, 1, now))
	require.False(t, bs.recordPendingRequest("0", maxPendingPerPeer+1, maxPendingPerPeer+1, now))
	require.True(t, bs.recordPendingRequest("0", 1, 1, now)) // retry at capacity
	require.True(t, bs.recordPendingRequest("next", 1, 1, now.Add(2*time.Minute)))
	require.Len(t, bs.pending, 1)
}

// Exercise the request and serving paths together, using the exact AddrInfo ID
// string that dispatcher.HandleTell supplies. A missing response is retried;
// later heights arrive first and must still commit once their parent arrives.
func TestPendingMultiNodeCatchup(t *testing.T) {
	h := newSyncHarness(t, 10)
	blocks := map[uint64]*block.Block{}
	for height := uint64(11); height <= 14; height++ {
		blocks[height] = h.authentic(t, height)
	}
	var responses []*iotextypes.Block
	server := &blockSyncer{
		cfg:                  DefaultConfig,
		tipHeightHandler:     func() uint64 { return 14 },
		blockByHeightHandler: func(height uint64) (*block.Block, error) { return blocks[height], nil },
		unicastOutbound: func(_ context.Context, _ peer.AddrInfo, msg proto.Message) error {
			responses = append(responses, msg.(*iotextypes.Block))
			return nil
		},
	}
	h.bs.unicastOutbound = func(ctx context.Context, _ peer.AddrInfo, msg proto.Message) error {
		req := msg.(*iotexrpc.BlockSync)
		return server.ProcessSyncRequest(ctx, peer.AddrInfo{ID: "requester"}, req.Start, req.End)
	}
	pid := peer.ID("honest-server").String()
	h.bs.requestBlock(context.Background(), 11, 14, 1)
	require.Len(t, responses, 4)
	for i := len(responses) - 1; i >= 1; i-- {
		pb := responses[i]
		height := pb.GetHeader().GetCore().GetHeight()
		require.True(t, h.bs.MatchesPendingRequest(pid, height))
		require.NoError(t, h.bs.ProcessBlock(context.Background(), pid, blocks[height]))
		require.False(t, h.bs.MatchesPendingRequest(pid, height))
	}
	require.Equal(t, uint64(10), h.chain.tip)
	responses = nil
	h.bs.requestBlock(context.Background(), 11, 11, 1)
	require.Len(t, responses, 1)
	require.True(t, h.bs.MatchesPendingRequest(pid, 11))
	require.NoError(t, h.bs.ProcessBlock(context.Background(), pid, blocks[11]))
	require.Equal(t, uint64(14), h.chain.tip)
}

func TestPendingOverlappingRequests(t *testing.T) {
	bs := &blockSyncer{}
	now := time.Now()
	require.True(t, bs.recordPendingRequest("peer", 1, 2, now))
	require.True(t, bs.recordPendingRequest("peer", 2, 3, now))
	require.Equal(t, now.Add(90*time.Second), bs.pending["peer"][2].expiry)
	require.True(t, bs.MatchesPendingRequest("peer", 2))
	require.True(t, bs.MatchesPendingRequest("peer", 2))
	require.False(t, bs.MatchesPendingRequest("peer", 2))
	require.True(t, bs.MatchesPendingRequest("peer", 1))
	require.True(t, bs.MatchesPendingRequest("peer", 3))
	require.Empty(t, bs.pending)
}

func TestPendingAllowanceCap(t *testing.T) {
	bs := &blockSyncer{}
	for i := 0; i < maxPendingResponses+1; i++ {
		require.True(t, bs.recordPendingRequest("peer", 1, 1, time.Now()))
	}
	for i := 0; i < maxPendingResponses; i++ {
		require.True(t, bs.MatchesPendingRequest("peer", 1))
	}
	require.False(t, bs.MatchesPendingRequest("peer", 1))
}
