// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"sync"
	"time"
)

const (
	// _frameTxGossipGuaranteedGasRate and _frameTxGossipGuaranteedGasBurst
	// size the gas budget each long-connected peer keeps for itself once the
	// shared global budget is used up. The burst holds four of the costliest
	// prefixes the admission caps allow (700k), the rate about one per second
	// or a dozen ordinary ones. The extra prefix work this allows is at most
	// _frameTxGossipGuaranteedGasRate times the number of tracked peers.
	_frameTxGossipGuaranteedGasRate  = 1_000_000
	_frameTxGossipGuaranteedGasBurst = 3_000_000
	// _frameTxGossipGuaranteedMinAge is how long a peer must have been in the
	// connected set before it gets a guaranteed budget, so a peer cannot get
	// one by reconnecting under a new ID.
	_frameTxGossipGuaranteedMinAge = 60 * time.Second
)

// gasBucket is a token bucket counted in gas from which a reservation can be
// given back.
type gasBucket struct {
	mu     sync.Mutex
	tokens float64
	rate   float64
	burst  float64
	last   time.Time
	now    func() time.Time
}

func newGasBucket(rate, burst float64, full bool, now func() time.Time) *gasBucket {
	b := &gasBucket{rate: rate, burst: burst, now: now, last: now()}
	if full {
		b.tokens = burst
	}
	return b
}

func (b *gasBucket) refillLocked() {
	now := b.now()
	if el := now.Sub(b.last); el > 0 {
		b.tokens += el.Seconds() * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
	}
	b.last = now
}

// take removes n tokens if that many are available.
func (b *gasBucket) take(n uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked()
	if b.tokens < float64(n) {
		return false
	}
	b.tokens -= float64(n)
	return true
}

// give returns n tokens, up to the burst.
func (b *gasBucket) give(n uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked()
	b.tokens += float64(n)
	if b.tokens > b.burst {
		b.tokens = b.burst
	}
}

// Tokens reports the tokens available now.
func (b *gasBucket) Tokens() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked()
	return b.tokens
}

// gasReservation is gas taken from several buckets ahead of a check. It is
// settled exactly once with the gas the check is charged; the difference
// goes back to every bucket it came from.
type gasReservation struct {
	amount  uint64
	buckets []*gasBucket
	settled bool
}

func (r *gasReservation) settle(charge uint64) {
	if r == nil || r.settled {
		return
	}
	r.settled = true
	if charge >= r.amount {
		return
	}
	for _, b := range r.buckets {
		b.give(r.amount - charge)
	}
}

// connectedPeerBudgets mirrors the bounded set observed by the P2P agent.
// Missing peers and peers with a new first observation lose their old bucket.
type connectedPeerBudgets struct {
	mu    sync.Mutex
	peers map[string]connectedPeerBudget
	now   func() time.Time
}

type connectedPeerBudget struct {
	since time.Time
	gas   *gasBucket
}

func (b *connectedPeerBudgets) update(firstSeen map[string]time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, p := range b.peers {
		if since, ok := firstSeen[id]; !ok || !p.since.Equal(since) {
			delete(b.peers, id)
		}
	}
	for id, since := range firstSeen {
		if _, ok := b.peers[id]; !ok {
			gas := newGasBucket(_frameTxGossipGuaranteedGasRate, _frameTxGossipGuaranteedGasBurst, false, b.now)
			gas.last = since
			b.peers[id] = connectedPeerBudget{since: since, gas: gas}
		}
	}
}

func (b *connectedPeerBudgets) guaranteedBudget(id string) *gasBucket {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.peers[id]
	if !ok || b.now().Sub(p.since) < _frameTxGossipGuaranteedMinAge {
		return nil
	}
	return p.gas
}
