// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"time"

	"github.com/pkg/errors"
)

// Bounds on the GossipSub overrides in Config.GossipSub. go-p2p checks that
// the combination is a valid mesh; these bound what an operator may ask for.
// History is fixed at the go-libp2p-pubsub v0.18.0 defaults: HistoryLength=5
// and HistoryGossip=3 heartbeats.
const (
	// _maxGossipSubDegree caps D, Dlo, Dhi, Dout and Dlazy.
	//
	// Every new message is pushed in full to every mesh peer, so the
	// bandwidth of a broadcast scales with the mesh size. Neither Dhi nor
	// maxPeers is a hard limit on that: the heartbeat prunes a mesh above Dhi
	// back to D, but between heartbeats GRAFTs from peers this node dialed
	// are accepted even at Dhi, and maxPeers is only the discovery target
	// (connections are bounded by the connection manager, 500 by default).
	// The cap therefore bounds the steady-state fan-out, not every transient.
	//
	// 16 is a fan-out budget for ordinary tuning, 2.7x the default D and
	// 1.33x the default Dhi. It does not make IDONTWANT traffic bounded or
	// safe, and this layer cannot make it so: go-libp2p-pubsub v0.18.0 sends
	// an IDONTWANT for every message above IDontWantMessageThreshold (1 KiB)
	// to the current mesh before validating the message, so its size depends
	// on the message ID that the remote publisher chose (From + Seqno, of no
	// fixed length) and on the mesh size, which can transiently exceed Dhi.
	// For this node's own Ed25519 messages an ID is 46 bytes, and
	// 16 x 46 = 736 stays below the threshold as libp2p advises.
	_maxGossipSubDegree = 16
	// The heartbeat sets how long full messages stay in the message cache
	// (HistoryLength x heartbeat, with no byte limit), how long a peer can
	// fetch a message with IWANT after its last IHAVE (2 heartbeats), and
	// how often the per-peer IHAVE and IDONTWANT quotas reset.
	//
	// The bounds come from nominal budgets, counted in heartbeat ticks: at
	// 500ms the IWANT window is about 1s and the quota reset rate at most
	// doubles; at 2s the cache holds about 10s of traffic, at most double the
	// default 5s, and the heartbeat that repairs the mesh runs within one
	// 2.5s block interval. They are not guarantees: event-loop scheduling,
	// available peers and retransmission delays are not accounted for, and
	// neither bound has been validated on a WAN.
	_minGossipSubHeartbeat = 500 * time.Millisecond
	_maxGossipSubHeartbeat = 2 * time.Second
)

// ValidateGossipSub checks the GossipSub overrides of cfg. Unset fields keep
// the defaults and are not checked here.
func ValidateGossipSub(cfg Config) error {
	p := cfg.GossipSub
	for _, f := range []struct {
		name string
		v    *int
		min  int
	}{
		{"d", p.D, 1},
		{"dlo", p.Dlo, 1},
		{"dhi", p.Dhi, 1},
		{"dout", p.Dout, 0},
		{"dlazy", p.Dlazy, 1},
	} {
		if f.v != nil && (*f.v < f.min || *f.v > _maxGossipSubDegree) {
			return errors.Errorf("network.gossipSub.%s=%d is out of range [%d, %d]", f.name, *f.v, f.min, _maxGossipSubDegree)
		}
	}
	if h := p.HeartbeatInterval; h != nil && (*h < _minGossipSubHeartbeat || *h > _maxGossipSubHeartbeat) {
		return errors.Errorf("network.gossipSub.heartbeatInterval=%s is out of range [%s, %s]", *h, _minGossipSubHeartbeat, _maxGossipSubHeartbeat)
	}
	if err := p.Validate(); err != nil {
		return errors.Wrap(err, "invalid network.gossipSub")
	}
	return nil
}
