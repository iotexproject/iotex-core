package p2p

import (
	"context"
	"testing"
	"time"

	gop2p "github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func TestAgent_BlockPeerAndUnicastRateLimit(t *testing.T) {
	cfg := DefaultConfig
	cfg.EnableRateLimit = true
	cfg.RateLimit = gop2p.RateLimitConfig{
		GlobalUnicastAvg:   4,
		GlobalUnicastBurst: 8,
	}
	a := NewAgent(cfg, 1, hash.ZeroHash256, nil, nil, nil).(*agent)

	_, pub, err := crypto.GenerateKeyPair(crypto.Ed25519, -1)
	require.NoError(t, err)
	pid, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)
	pidStr := pid.String()

	_, pub2, err := crypto.GenerateKeyPair(crypto.Ed25519, -1)
	require.NoError(t, err)
	pid2, err := peer.IDFromPublicKey(pub2)
	require.NoError(t, err)
	pid2Str := pid2.String()

	// Per-peer quota (burst=2 = GlobalUnicastBurst/4) throttles peer 1 BEFORE
	// exhausting the shared global burst (8), so honest peer 2 is not starved.
	require.True(t, a.allowUnicastPeer(pidStr))
	require.True(t, a.allowUnicastPeer(pidStr))
	require.False(t, a.allowUnicastPeer(pidStr))
	require.False(t, a.allowUnicastPeer(pidStr))
	require.True(t, a.allowUnicastPeer(pid2Str))
	require.True(t, a.allowUnicastPeer(pid2Str))

	// BlockPeer marks peer blocked with TTL and expires cleanly.
	require.False(t, a.isPeerBlocked(pidStr))
	a.BlockPeer(pidStr)
	require.True(t, a.isPeerBlocked(pidStr))

	a.blockedPeers[pidStr] = time.Now().Add(-time.Second)
	require.False(t, a.isPeerBlocked(pidStr))
}

func TestAgent_UnicastSmallGlobalRateLimit(t *testing.T) {
	cfg := DefaultConfig
	cfg.EnableRateLimit = true
	cfg.RateLimit = gop2p.RateLimitConfig{
		GlobalUnicastAvg:   2,
		GlobalUnicastBurst: 3,
	}
	a := NewAgent(cfg, 1, hash.ZeroHash256, nil, nil, nil).(*agent)
	require.True(t, a.allowUnicastPeer("peer"))
	value, ok := a.unicastPeerLimiters.Get("peer")
	require.True(t, ok)
	limiter := value.(*rate.Limiter)
	require.Equal(t, rate.Limit(1), limiter.Limit())
	require.Equal(t, 1, limiter.Burst())
}

func TestAgent_BlockPeerAtCapacityBlocksHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	host, err := gop2p.NewHost(ctx, gop2p.HostName("127.0.0.1"), gop2p.Port(0), gop2p.MasterKey("block-host-key"), gop2p.SecureIO())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, host.Close()) })
	remote, err := gop2p.NewHost(ctx, gop2p.HostName("127.0.0.1"), gop2p.Port(0), gop2p.MasterKey("block-remote-key"), gop2p.SecureIO())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	require.NoError(t, host.Connect(ctx, remote.Info()))
	require.Len(t, host.ConnectedPeers(), 1)

	a := &agent{host: host, blockedPeers: make(map[string]time.Time)}
	activeBans := make(map[string]time.Time)
	for i := 0; i < _blockedPeerCacheSize; i++ {
		pid := ingressPeer(t).String()
		expiry := time.Now().Add(time.Hour)
		a.blockedPeers[pid] = expiry
		activeBans[pid] = expiry
	}
	a.BlockPeer(remote.Info().ID.String())
	require.Equal(t, activeBans, a.blockedPeers)
	require.NotContains(t, a.blockedPeers, remote.Info().ID.String())
	require.Empty(t, host.ConnectedPeers(), "host must still block the peer when the ban cache is full")
}
