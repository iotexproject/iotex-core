// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/chainservice"
)

var budgetTestAddrSeq atomic.Uint64

func freshGossipSender(tag byte) common.Address {
	var a common.Address
	a[0] = tag
	n := budgetTestAddrSeq.Add(1)
	for i := 0; i < 8; i++ {
		a[19-i] = byte(n >> (8 * i))
	}
	return a
}

type frozenClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *frozenClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *frozenClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// TestFrameTxGossipReservationSettlesOnEveryPath: each check reserves its
// declared prefix gas from the peer and the global budget, and every way it
// ends settles that reservation exactly once.
func TestFrameTxGossipReservationSettlesOnEveryPath(t *testing.T) {
	const declared = uint64(400_000)
	for _, tc := range []struct {
		name    string
		gas     uint64
		err     error
		blocked bool
		charged uint64
	}{
		{"valid", 250_000, nil, false, 250_000},
		{"valid, below the floor", 300, nil, false, _frameTxGossipMinPrefixGas},
		{"invalid", 120_000, action.ErrInvalidAct, false, 120_000},
		{"already in pool", 0, chainservice.ErrFrameTxAlreadySeen, false, _frameTxGossipMinPrefixGas},
		{"pool over quota", 90_000, action.ErrTxPoolOverflow, false, 90_000},
		{"expired keeps the reservation", 0, action.ErrFrameTxExpired, false, declared},
		{"timeout keeps the reservation", 0, action.ErrFrameTxAdmissionTimeout, false, declared},
		{"failure gate closed", 0, nil, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clk := &frozenClock{t: time.Unix(1_800_000_000, 0)}
			v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
			v.now = clk.now
			v.globalGasLimiter = newGasBucket(_frameTxGossipGlobalGasRate, _frameTxGossipGlobalGasBurst, true, clk.now)
			var calls atomic.Int32
			v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
				calls.Add(1)
				return tc.gas, tc.err
			}
			if tc.blocked {
				for i := 0; i < _frameTxGossipPeerFailBurst; i++ {
					v.recordPrefixFailure("relay")
				}
			}
			v.shouldIgnore("relay", makeCustomGossipFrameTxPB(t, 1, freshGossipSender(0x51), 0, declared, 1_000_000_000, 1_000, nil))
			r.Equal(float64(_frameTxGossipPeerGasBurst-tc.charged), v.getPeerGasLimiter("relay").Tokens())
			r.Equal(float64(_frameTxGossipGlobalGasBurst-tc.charged), v.globalGasLimiter.Tokens())
			if tc.blocked {
				r.Zero(calls.Load())
			}
		})
	}
}

// TestFrameTxGossipReservationBoundsConcurrentChecks: concurrent checks from
// one peer cannot run more prefix gas than its budget allows, because each
// reserves its declared gas before it starts.
func TestFrameTxGossipReservationBoundsConcurrentChecks(t *testing.T) {
	r := require.New(t)
	const declared, actual = gossipTestMaxPrefixGas, uint64(650_000)
	var checks atomic.Int64
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		checks.Add(1)
		time.Sleep(50 * time.Millisecond)
		return actual, nil
	}
	const dur = time.Second
	var wg sync.WaitGroup
	start := time.Now()
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Since(start) < dur {
				v.shouldIgnore("one-peer", makeCustomGossipFrameTxPB(t, 1, freshGossipSender(0x52), 0, declared, 1_000_000_000, 1_000, nil))
			}
		}()
	}
	wg.Wait()
	el := time.Since(start)
	budget := float64(_frameTxGossipPeerGasBurst) + el.Seconds()*_frameTxGossipPeerGasRate
	ran := float64(checks.Load()) * float64(actual)
	t.Logf("one peer, 16 concurrent senders, %v: %d checks, %.1fM gas run, peer budget %.1fM, ratio %.2f",
		el, checks.Load(), ran/1e6, budget/1e6, ran/budget)
	r.LessOrEqual(ran, budget*1.05)
}

// pid is the peer ID string a forwarding peer named name has, as libp2p
// prints it.
func pid(name string) string { return peer.ID(name).String() }

// TestFrameTxGossipGuaranteedBudgetNeverWorse: right after a restart no peer
// has been connected long enough for a guaranteed budget; the outcome of
// every check is then the same as with no guaranteed budgets at all.
func TestFrameTxGossipGuaranteedBudgetNeverWorse(t *testing.T) {
	r := require.New(t)
	run := func(tracker bool) []bool {
		clk := &frozenClock{t: time.Unix(1_800_000_000, 0)}
		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.now = clk.now
		v.globalGasLimiter = newGasBucket(_frameTxGossipGlobalGasRate, _frameTxGossipGlobalGasBurst, true, clk.now)
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) { return 300_000, nil }
		if tracker {
			v.peerConns.update(map[string]time.Time{
				pid("p0"): clk.now(), pid("p1"): clk.now(), pid("p2"): clk.now(),
			})
		}
		var out []bool
		for i := 0; i < 200; i++ {
			out = append(out, !v.shouldIgnore(pid(fmt.Sprintf("p%d", i%3)), makeCustomGossipFrameTxPB(t, 1, freshGossipSender(0x53), 0, gossipTestMaxPrefixGas, 1_000_000_000, 1_000, nil)))
			clk.add(10 * time.Millisecond)
		}
		return out
	}
	with, without := run(true), run(false)
	r.Equal(without, with)
	n := 0
	for _, ok := range with {
		if ok {
			n++
		}
	}
	t.Logf("restart: %d/200 accepted with and without the tracker", n)
}

func TestFrameTxGossipConnectedPeerBudget(t *testing.T) {
	r := require.New(t)
	clk := &frozenClock{t: time.Unix(1_800_000_000, 0)}
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.now = clk.now
	v.globalGasLimiter = newGasBucket(0, 0, false, clk.now)
	relay := pid("relay")
	tr := &v.peerConns
	tr.update(map[string]time.Time{relay: clk.now()})
	clk.add(_frameTxGossipGuaranteedMinAge - time.Nanosecond)
	r.Nil(v.reserveGas(relay, 700_000))
	clk.add(time.Nanosecond)
	r.Nil(v.reserveGas(pid("publisher"), 700_000))
	r.NotNil(v.reserveGas(relay, _frameTxGossipGuaranteedGasBurst))
	r.Nil(v.reserveGas(relay, 1))

	v.globalFailLimiter = rate.NewLimiter(0, 1)
	r.True(v.globalFailLimiter.Allow())
	r.True(v.canRunPrefixCheck(relay))
	r.False(v.canRunPrefixCheck(pid("publisher")))
	v.recordPrefixFailure(relay)
	r.False(v.canRunPrefixCheck(relay))

	tr.update(nil)
	r.Empty(tr.peers)
	tr.update(map[string]time.Time{relay: clk.now()})
	r.Nil(v.reserveGas(relay, 1))
	clk.add(_frameTxGossipGuaranteedMinAge)
	r.NotNil(v.reserveGas(relay, _frameTxGossipGuaranteedGasBurst))
}
