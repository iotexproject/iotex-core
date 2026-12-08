// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blocksync

import "time"

const (
	maxPendingPerPeer   = 4096
	maxPendingBlocks    = 65536
	maxPendingResponses = 2
)

type pendingAllowance struct {
	expiry    time.Time
	remaining uint8
}

// recordPendingRequest bounds both peer count and height count independently of
// remote input. On capacity exhaustion, skip sending and retry after expiry.
func (bs *blockSyncer) recordPendingRequest(peer string, start, end uint64, now time.Time) bool {
	bs.pendingMu.Lock()
	defer bs.pendingMu.Unlock()
	if end < start || end-start >= maxPendingPerPeer {
		return false
	}
	total := 0
	for pid, heights := range bs.pending {
		for height, allowance := range heights {
			if !now.Before(allowance.expiry) {
				delete(heights, height)
			}
		}
		if len(heights) == 0 {
			delete(bs.pending, pid)
		}
		total += len(heights)
	}
	heights := bs.pending[peer]
	added := 0
	for h := start; ; h++ {
		if _, ok := heights[h]; !ok {
			added++
		}
		if h == end {
			break
		}
	}
	if len(heights)+added > maxPendingPerPeer || total+added > maxPendingBlocks {
		return false
	}
	if bs.pending == nil {
		bs.pending = make(map[string]map[uint64]pendingAllowance)
	}
	if heights == nil {
		heights = make(map[uint64]pendingAllowance)
		bs.pending[peer] = heights
	}
	ttl := max(90*time.Second, 3*bs.cfg.Interval)
	for h := start; ; h++ {
		// A locally initiated retry permits one more response per height, up to
		// the cap, without discarding an outstanding response allowance.
		allowance := heights[h]
		allowance.expiry = now.Add(ttl)
		allowance.remaining = min(allowance.remaining+1, maxPendingResponses)
		heights[h] = allowance
		if h == end {
			break
		}
	}
	return true
}

// MatchesPendingRequest atomically consumes one response allowance. Responses may
// arrive in any order. Only a new outbound request renews a consumed allowance.
// This optional interface lets test/custom syncers explicitly opt into unicast;
// chainservice fails closed when it is absent (including a nil syncer).
func (bs *blockSyncer) MatchesPendingRequest(peer string, height uint64) bool {
	bs.pendingMu.Lock()
	defer bs.pendingMu.Unlock()
	heights := bs.pending[peer]
	allowance, ok := heights[height]
	valid := ok && time.Now().Before(allowance.expiry) && allowance.remaining > 0
	if valid && allowance.remaining > 1 {
		allowance.remaining--
		heights[height] = allowance
	} else {
		delete(heights, height)
		if len(heights) == 0 {
			delete(bs.pending, peer)
		}
	}
	return valid
}
