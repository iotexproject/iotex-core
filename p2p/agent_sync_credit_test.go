// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/testingpb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/testutil"
)

// zeroRefillAgent returns an agent whose unicast limiters never refill, with
// the default per-peer burst (125) and global burst (500).
func zeroRefillAgent(t *testing.T, peers ...peer.ID) (*agent, *atomic.Int64) {
	t.Helper()
	cfg := DefaultConfig
	cfg.EnableRateLimit = true
	var calls atomic.Int64
	a := NewAgent(cfg, 1, hash.ZeroHash256, nil, nil, func(context.Context, uint32, peer.AddrInfo, proto.Message) { calls.Add(1) }).(*agent)
	globalBurst := p2p.DefaultRatelimitConfig.GlobalUnicastBurst
	a.unicastGlobalLimiter = rate.NewLimiter(0, globalBurst)
	for _, pid := range peers {
		a.unicastPeerLimiters.Add(pid.String(), rate.NewLimiter(0, globalBurst/4))
	}
	return a, &calls
}

func testUnicastData(t *testing.T) []byte {
	t.Helper()
	body, err := proto.Marshal(&testingpb.TestPayload{MsgBody: []byte("blk")})
	require.NoError(t, err)
	data, err := proto.Marshal(&iotexrpc.UnicastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_TEST, MsgBody: body, Timestamp: timestamppb.Now()})
	require.NoError(t, err)
	return data
}

func TestSyncCreditCoversRequestedBlocks(t *testing.T) {
	data := testUnicastData(t)

	t.Run("a mainnet sync round from one peer is not dropped", func(t *testing.T) {
		r := require.New(t)
		// Mainnet blockSync.bufferSize is 400: one round can ask a single
		// peer for 400 heights, well past the per-peer burst of 125.
		pid := ingressPeer(t)
		a, calls := zeroRefillAgent(t, pid)
		a.grantSyncCredit(pid.String(), 1001, 1400)
		for i := 0; i < 400; i++ {
			r.NoError(a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: pid}, data), "response %d", i)
		}
		r.EqualValues(400, calls.Load())
		// Credits do not touch the shared budgets.
		r.Equal(float64(p2p.DefaultRatelimitConfig.GlobalUnicastBurst), a.unicastGlobalLimiter.Tokens())
		// Once the credits are used, the peer is limited as before.
		for i := 0; i < 125; i++ {
			r.NoError(a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: pid}, data))
		}
		r.ErrorContains(a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: pid}, data), "rate limit exceeded")
	})

	t.Run("several peers answering one round stay within the global burst", func(t *testing.T) {
		r := require.New(t)
		// Each interval goes to two or three peers, so one mainnet round
		// draws about 860 responses in total, more than the global burst.
		peers := []peer.ID{ingressPeer(t), ingressPeer(t), ingressPeer(t)}
		a, calls := zeroRefillAgent(t, peers...)
		for _, pid := range peers {
			a.grantSyncCredit(pid.String(), 1, 300)
		}
		for i := 0; i < 300; i++ {
			for _, pid := range peers {
				r.NoError(a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: pid}, data))
			}
		}
		r.EqualValues(900, calls.Load())
	})

	t.Run("unsolicited traffic is still limited", func(t *testing.T) {
		r := require.New(t)
		asked, other := ingressPeer(t), ingressPeer(t)
		a, calls := zeroRefillAgent(t, asked, other)
		a.grantSyncCredit(asked.String(), 1, 400)
		for i := 0; i < 125; i++ {
			r.NoError(a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: other}, data))
		}
		r.ErrorContains(a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: other}, data), "rate limit exceeded")
		r.EqualValues(125, calls.Load())
	})

	t.Run("a blocked peer cannot spend credits", func(t *testing.T) {
		r := require.New(t)
		pid := ingressPeer(t)
		a, calls := zeroRefillAgent(t, pid)
		a.grantSyncCredit(pid.String(), 1, 10)
		a.BlockPeer(pid.String())
		r.ErrorContains(a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: pid}, data), "is blocked")
		r.Zero(calls.Load())
	})

	t.Run("credits are capped and expire", func(t *testing.T) {
		r := require.New(t)
		pid := ingressPeer(t).String()
		a, _ := zeroRefillAgent(t)
		a.grantSyncCredit(pid, 0, ^uint64(0))
		a.grantSyncCredit(pid, 0, 100)
		val, ok := a.syncCredits.Get(pid)
		r.True(ok)
		r.EqualValues(_maxSyncCreditsPerPeer, val.(syncCredit).remaining)

		a.grantSyncCredit(pid, 5, 4) // empty range
		a.syncCredits.Add(pid, syncCredit{remaining: 3, expiry: time.Now().Add(-time.Second)})
		r.False(a.takeSyncCredit(pid))
		_, ok = a.syncCredits.Get(pid)
		r.False(ok)

		// A new grant after expiry starts from zero, not from the stale count.
		a.syncCredits.Add(pid, syncCredit{remaining: 3, expiry: time.Now().Add(-time.Second)})
		a.grantSyncCredit(pid, 1, 2)
		r.True(a.takeSyncCredit(pid))
		r.True(a.takeSyncCredit(pid))
		r.False(a.takeSyncCredit(pid))
	})
}

// TestBlockSyncRequestGrantsCredit sends a real BlockSync request between two
// agents and has the peer answer with 400 messages at once: every answer
// arrives. Without the credit the default per-peer burst drops about 275.
func TestBlockSyncRequestGrantsCredit(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	const answers = 400

	bootnode, err := p2p.NewHost(ctx, p2p.DHTProtocolID(2), p2p.Port(testutil.RandomPort()), p2p.SecureIO(), p2p.MasterKey("bootnode"))
	r.NoError(err)
	defer func() { _ = bootnode.Close() }()
	newCfg := func(key string) Config {
		cfg := DefaultConfig
		cfg.Host = "127.0.0.1"
		cfg.Port = testutil.RandomPort()
		cfg.BootstrapNodes = []string{bootnode.Addresses()[0].String()}
		cfg.MasterKey = key
		cfg.EnableRateLimit = true
		return cfg
	}
	accept := func(proto.Message) (bool, error) { return false, nil }
	noBroadcast := func(context.Context, uint32, string, proto.Message) {}

	var got atomic.Int64
	requester := NewAgent(newCfg("requester"), 2, hash.ZeroHash256, accept, noBroadcast,
		func(_ context.Context, _ uint32, _ peer.AddrInfo, msg proto.Message) {
			if _, ok := msg.(*testingpb.TestPayload); ok {
				got.Add(1)
			}
		})
	var server Agent
	server = NewAgent(newCfg("server"), 2, hash.ZeroHash256, accept, noBroadcast,
		func(_ context.Context, _ uint32, from peer.AddrInfo, msg proto.Message) {
			if _, ok := msg.(*iotexrpc.BlockSync); !ok {
				return
			}
			go func() {
				for i := 0; i < answers; i++ {
					_ = server.UnicastOutbound(ctx, from, &testingpb.TestPayload{MsgBody: []byte{byte(i)}})
				}
			}()
		})
	r.NoError(requester.Start(ctx))
	defer func() { _ = requester.Stop(ctx) }()
	r.NoError(server.Start(ctx))
	defer func() { _ = server.Stop(ctx) }()

	serverInfo, err := server.Info()
	r.NoError(err)
	r.NoError(testutil.WaitUntil(100*time.Millisecond, 20*time.Second, func() (bool, error) {
		neighbors, err := requester.ConnectedPeers()
		if err != nil {
			return false, err
		}
		for _, n := range neighbors {
			if n.ID == serverInfo.ID {
				return true, nil
			}
		}
		return false, nil
	}))
	r.NoError(requester.UnicastOutbound(ctx, serverInfo, &iotexrpc.BlockSync{Start: 1, End: answers}))
	r.NoError(testutil.WaitUntil(100*time.Millisecond, 30*time.Second, func() (bool, error) {
		return got.Load() == answers, nil
	}), "received %d of %d answers", got.Load(), answers)
}
