// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"crypto/rand"
	"strconv"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	yamux "github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"

	"github.com/iotexproject/iotex-core/v2/testutil"
)

// unicastDrops returns the exported drop counters by reason.
func unicastDrops(t *testing.T, c unicastStatsCollector) map[string]float64 {
	out := make(map[string]float64)
	for _, m := range collectMetrics(t, c) {
		l := metricLabels(m)
		require.Len(t, l, 1)
		out[l["reason"]] = m.GetCounter().GetValue()
	}
	return out
}

func TestUnicastStatsCollectorFixedReasons(t *testing.T) {
	r := require.New(t)
	stats := p2p.UnicastStats{
		ReadRejectedGlobal: 1, ReadRejectedPeer: 2, ReadRejectedIP: 3, ReadRejectedSubnet: 4,
		ReadRejectedNoIP: 5, ReadTimeouts: 6, HandlerDropped: 7,
		// gauges are not exported as drop reasons
		ReadsActive: 100, IPBuckets: 100, SubnetBuckets: 100, HandlerQueued: 100,
	}
	c := unicastStatsCollector{stats: func() (p2p.UnicastStats, bool) { return stats, true }}
	r.Equal(map[string]float64{
		"read_global": 1, "read_peer": 2, "read_ip": 3, "read_subnet": 4,
		"read_no_ip": 5, "read_timeout": 6, "handler_dropped": 7,
	}, unicastDrops(t, c))

	// no running agent: nothing exported
	c = unicastStatsCollector{stats: func() (p2p.UnicastStats, bool) { return p2p.UnicastStats{}, false }}
	r.Empty(unicastDrops(t, c))
}

// The exported counters follow the running agent and show go-p2p dropping
// streams before they reach the agent.
func TestUnicastStatsOfRunningAgent(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := unicastStatsCollector{stats: runningHostUnicastStats}

	cfg := DefaultConfig
	cfg.Host = "127.0.0.1"
	cfg.Port = testutil.RandomPort()
	cfg.MasterKey = "unicast-stats"
	a := NewAgent(cfg, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { return false, nil },
		nil, nil).(*agent)
	r.NoError(a.Start(ctx))
	stopped := false
	defer func() {
		if !stopped {
			r.NoError(a.Stop(ctx))
		}
	}()
	drops := unicastDrops(t, c)
	r.Len(drops, len(_unicastDropReasons))
	for reason, v := range drops {
		r.Zero(v, reason)
	}

	// hold more unicast streams open than one peer may have read at once
	// go-p2p registers yamux under its own protocol ID
	sender, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
		libp2p.Muxer("/yamux/2.0.0", yamux.DefaultTransport))
	r.NoError(err)
	defer sender.Close()
	info, err := a.Info()
	r.NoError(err)
	r.NoError(sender.Connect(ctx, info))
	unicastProto := protocol.ID(_unicastTopic + a.topicSuffix)
	var streams []network.Stream
	defer func() {
		for _, s := range streams {
			_ = s.Reset()
		}
	}()
	for i := 0; i < p2p.DefaultUnicastConfig.MaxConcurrentReadsPerPeer+4; i++ {
		s, err := sender.NewStream(ctx, info.ID, unicastProto)
		r.NoError(err)
		// one byte completes protocol negotiation; the read then waits for more
		_, err = s.Write([]byte{0})
		r.NoError(err)
		streams = append(streams, s)
	}
	r.Eventually(func() bool {
		return unicastDrops(t, c)["read_peer"] > 0
	}, 10*time.Second, 50*time.Millisecond)

	r.NoError(a.Stop(ctx))
	stopped = true
	r.Empty(unicastDrops(t, c))
}

// A second agent that fails to start leaves the running agent as the
// metrics source.
func TestUnicastStatsFailedStartKeepsSource(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	newAgent := func(masterKey string, bootstrap ...string) *agent {
		cfg := DefaultConfig
		cfg.Host = "127.0.0.1"
		cfg.Port = testutil.RandomPort()
		cfg.MasterKey = masterKey
		cfg.BootstrapNodes = bootstrap
		return NewAgent(cfg, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { return false, nil },
			nil, nil).(*agent)
	}
	running := newAgent("unicast-stats-running")
	r.NoError(running.Start(ctx))
	defer func() { r.NoError(running.Stop(ctx)) }()
	r.Same(running.host, _unicastStatsHost.Load())

	// a bootnode nobody listens on: Start fails while connecting to it,
	// after the host was created
	_, pub, err := crypto.GenerateEd25519Key(rand.Reader)
	r.NoError(err)
	id, err := peer.IDFromPublicKey(pub)
	r.NoError(err)
	failing := newAgent("unicast-stats-failing",
		"/ip4/127.0.0.1/tcp/"+strconv.Itoa(testutil.RandomPort())+"/p2p/"+id.String())
	startCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	r.Error(failing.Start(startCtx))
	r.Same(running.host, _unicastStatsHost.Load())
	r.Len(unicastDrops(t, unicastStatsCollector{stats: runningHostUnicastStats}), len(_unicastDropReasons))
}
