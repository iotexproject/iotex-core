// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/routine"
)

const _connectedPeerPollInterval = 5 * time.Second

// WithConnectedPeerObserver reports the first observation time of each peer
// still in ConnectedPeers. Consume the read-only map synchronously. Keys use
// the same peer ID string as the direct forwarding peer in broadcast validation.
func WithConnectedPeerObserver(observer func(map[string]time.Time)) Option {
	return func(a *agent) {
		a.connectedPeerObserver = observer
	}
}

func (p *agent) startConnectedPeerObserver(ctx context.Context) error {
	if p.connectedPeerObserver == nil {
		return nil
	}
	limit := p.cfg.MaxPeers
	if limit <= 0 {
		limit = DefaultConfig.MaxPeers
	}
	firstSeen := make(map[string]time.Time)
	refresh := func() {
		peers, err := p.ConnectedPeers()
		if err != nil {
			log.L().Debug("failed to read connected peers", zap.Error(err))
			clear(firstSeen)
		} else {
			updatePeerFirstSeen(firstSeen, peers, limit, time.Now())
		}
		p.connectedPeerObserver(firstSeen)
	}
	refresh()
	task := routine.NewRecurringTask(refresh, _connectedPeerPollInterval)
	if err := task.Start(ctx); err != nil {
		p.connectedPeerObserver(nil)
		return err
	}
	p.connectedPeerTask = task
	return nil
}

// ConnectedPeers excludes bootstrap and blocked peers in go-p2p v0.3.9.
// A disconnect and reconnect between polls can retain its observed age.
// A newly visible connection starts aging at the next poll (up to one
// polling interval late), and absent peers lose their record then.
func updatePeerFirstSeen(firstSeen map[string]time.Time, peers []peer.AddrInfo, limit int, now time.Time) {
	retained := make(map[string]struct{}, len(firstSeen))
	for _, info := range peers {
		id := info.ID.String()
		if _, ok := firstSeen[id]; ok {
			retained[id] = struct{}{}
		}
	}
	for id := range firstSeen {
		if _, ok := retained[id]; !ok {
			delete(firstSeen, id)
		}
	}
	for _, info := range peers {
		if len(firstSeen) >= limit {
			break
		}
		id := info.ID.String()
		if _, ok := firstSeen[id]; !ok {
			firstSeen[id] = now
		}
	}
}
