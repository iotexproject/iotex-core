// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// These tests are meant for go test -race.

type signed struct {
	idx uint32
	msg []byte
	sig []byte
}

// TestConcurrentSignNoLeafReuse runs many goroutines signing until the
// tree is exhausted: every leaf is used exactly once, each goroutine sees
// strictly increasing leaves, every signature verifies, the standby signal
// fires once, and signing then fails closed for everyone.
func TestConcurrentSignNoLeafReuse(t *testing.T) {
	const h, standby, workers = 7, 100, 16
	p := testParams(h, standby)
	var standbyCalls atomic.Int32
	k := newTestKey(t, p, nil, &Options{OnStandbyThreshold: func() { standbyCalls.Add(1) }})
	pub := k.PublicKey()

	results := make([][]signed, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := range workers {
		wg.Go(func() {
			<-start
			for i := 0; ; i++ {
				msg := fmt.Appendf(nil, "worker %d message %d", g, i)
				sig, err := k.Sign(msg)
				if err != nil {
					if !errors.Is(err, ErrLeavesExhausted) {
						t.Errorf("worker %d: %v", g, err)
					}
					return
				}
				results[g] = append(results[g], signed{binary.BigEndian.Uint32(sig), msg, sig})
			}
		})
	}
	close(start)
	wg.Wait()

	seen := make(map[uint32]bool)
	for g, rs := range results {
		for i, r := range rs {
			require.False(t, seen[r.idx], "leaf %d used twice", r.idx)
			seen[r.idx] = true
			if i > 0 {
				require.Greater(t, r.idx, rs[i-1].idx, "worker %d leaves not increasing", g)
			}
			require.NoError(t, p.verify(pub, r.msg, r.sig))
		}
	}
	require.Len(t, seen, 1<<h, "every leaf used exactly once")
	require.EqualValues(t, 1, standbyCalls.Load())
	require.True(t, k.StandbyThresholdReached())
	require.True(t, k.Exhausted())
	_, err := k.Sign(nil)
	require.ErrorIs(t, err, ErrLeavesExhausted)
}

// TestZeroizeDuringSign zeroizes the key while goroutines are signing.
// Each Sign either completes with a valid signature (made before the wipe)
// or fails with ErrKeyDestroyed; none is computed from wiped memory, and
// no leaf is used twice.
func TestZeroizeDuringSign(t *testing.T) {
	for round := range 5 {
		p := testParams(8, 200)
		k := newTestKey(t, p, nil, nil)
		pub := k.PublicKey()
		const workers = 8
		var (
			wg       sync.WaitGroup
			mu       sync.Mutex
			ok       []signed
			signedN  atomic.Int32
			stopOnce sync.Once
		)
		wipe := make(chan struct{})
		for g := range workers {
			wg.Go(func() {
				for i := 0; ; i++ {
					msg := fmt.Appendf(nil, "round %d worker %d message %d", round, g, i)
					sig, err := k.Sign(msg)
					if err != nil {
						if !errors.Is(err, ErrKeyDestroyed) {
							t.Errorf("unexpected error: %v", err)
						}
						return
					}
					mu.Lock()
					ok = append(ok, signed{binary.BigEndian.Uint32(sig), msg, sig})
					mu.Unlock()
					if signedN.Add(1) == int32(10+round*7) {
						stopOnce.Do(func() { close(wipe) })
					}
				}
			})
		}
		<-wipe
		k.Zeroize()
		wg.Wait()

		require.Nil(t, k.sec)
		seen := make(map[uint32]bool)
		for _, s := range ok {
			require.False(t, seen[s.idx], "leaf %d used twice", s.idx)
			seen[s.idx] = true
			require.NoError(t, p.verify(pub, s.msg, s.sig), "signature from leaf %d", s.idx)
		}
		require.Less(t, len(ok), 1<<8, "zeroize stopped signing")
		_, err := k.Sign(nil)
		require.ErrorIs(t, err, ErrKeyDestroyed)
	}
}

// TestCloseConcurrent calls Close, Zeroize, MemoryLocked and the state
// queries from many goroutines at once.
func TestCloseConcurrent(t *testing.T) {
	p := testParams(4, 10)
	k := newTestKey(t, p, nil, nil)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			switch i % 4 {
			case 0:
				_ = k.Close()
			case 1:
				k.Zeroize()
			case 2:
				_ = k.MemoryLocked()
				_ = k.StandbyThresholdReached()
				_ = k.Exhausted()
			default:
				_, err := k.Sign(nil)
				if err != nil && !errors.Is(err, ErrKeyDestroyed) {
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
	wg.Wait()
	require.Nil(t, k.sec)
}
