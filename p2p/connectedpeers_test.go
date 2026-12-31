// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

func TestConnectedPeerFirstSeen(t *testing.T) {
	first := peer.AddrInfo{ID: peer.ID("relay-a")}
	second := peer.AddrInfo{ID: peer.ID("relay-b")}
	third := peer.AddrInfo{ID: peer.ID("relay-c")}
	since := make(map[string]time.Time)
	start := time.Unix(1_800_000_000, 0)
	nextPoll := start.Add(_connectedPeerPollInterval)

	updatePeerFirstSeen(since, []peer.AddrInfo{first, second}, 2, start)
	require.Equal(t, map[string]time.Time{first.ID.String(): start, second.ID.String(): start}, since)
	updatePeerFirstSeen(since, []peer.AddrInfo{third, second, first}, 2, nextPoll)
	require.Equal(t, map[string]time.Time{first.ID.String(): start, second.ID.String(): start}, since)
	updatePeerFirstSeen(since, []peer.AddrInfo{third, second}, 2, nextPoll)
	require.Equal(t, map[string]time.Time{third.ID.String(): nextPoll, second.ID.String(): start}, since)
	updatePeerFirstSeen(since, []peer.AddrInfo{first}, 2, nextPoll.Add(_connectedPeerPollInterval))
	require.Equal(t, map[string]time.Time{first.ID.String(): nextPoll.Add(_connectedPeerPollInterval)}, since)
	updatePeerFirstSeen(since, nil, 2, nextPoll)
	require.Empty(t, since)
}
