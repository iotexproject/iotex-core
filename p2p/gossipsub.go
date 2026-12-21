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
const (
	// _maxGossipSubDegree caps D, Dlo, Dhi, Dout and Dlazy. Every broadcast is
	// pushed in full to about D mesh peers (up to Dhi before the heartbeat
	// prunes), so the outbound bytes of each message grow linearly with it. 32
	// is 2.7x the default Dhi of 12 and above the default MaxPeers of 30, past
	// which a mesh cannot fill anyway.
	_maxGossipSubDegree = 32
	// A heartbeat drives mesh repair and IHAVE emission. Peers can fetch a
	// missed message with IWANT for 5 heartbeats (3 of which are advertised),
	// so 250ms keeps that window above 1s for WAN round trips and runs the
	// heartbeat at most 4 times per second. 10s keeps mesh repair within 4
	// blocks at a 2.5s block interval.
	_minGossipSubHeartbeat = 250 * time.Millisecond
	_maxGossipSubHeartbeat = 10 * time.Second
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
