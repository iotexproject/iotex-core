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
	"time"

	"github.com/stretchr/testify/require"
)

// These tests are meant for go test -race.

type signed struct {
	idx uint32
	msg []byte
	sig []byte
}

// TestConcurrentSignNoLeafReuse runs many goroutines signing until the
// tree is exhausted, each through its own copy of the key (by value, or a
// pointer to a value copy): every leaf is used exactly once, each goroutine
// sees strictly increasing leaves, every signature verifies, the standby
// signal fires once, and signing then fails closed for everyone.
func TestConcurrentSignNoLeafReuse(t *testing.T) {
	const h, standby, workers = 7, 100, 16
	p := testParams(h, standby)
	var standbyCalls atomic.Int32
	fired := make(chan struct{}, workers)
	k := newTestKey(t, p, nil, &Options{OnStandbyThreshold: func() {
		standbyCalls.Add(1)
		fired <- struct{}{}
	}})
	pub := k.PublicKey()

	results := make([][]signed, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := range workers {
		kc := *k // every goroutine signs through its own copy
		var signer interface{ Sign([]byte) ([]byte, error) } = kc
		if g%2 == 1 {
			signer = &kc
		}
		wg.Go(func() {
			<-start
			for i := 0; ; i++ {
				msg := fmt.Appendf(nil, "worker %d message %d", g, i)
				sig, err := signer.Sign(msg)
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
	<-fired
	require.EqualValues(t, 1, standbyCalls.Load())
	require.True(t, k.StandbyThresholdReached())
	require.True(t, k.Exhausted())
	_, err := k.Sign(nil)
	require.ErrorIs(t, err, ErrLeavesExhausted)
}

// TestKeyCopiesShareState signs alternately through the original key, a
// value copy, a pointer to that copy and a copied pointer: they share one
// leaf counter, so leaves are never repeated. Closing one copy destroys the
// key for all of them, and none can read the wiped memory.
func TestKeyCopiesShareState(t *testing.T) {
	p := testParams(6, 50)
	k := newTestKey(t, p, nil, nil)
	v := *k
	pv := &v
	kk := k
	signers := []func([]byte) ([]byte, error){k.Sign, v.Sign, pv.Sign, kk.Sign}
	for i := range 40 {
		msg := fmt.Appendf(nil, "message %d", i)
		sig, err := signers[i%len(signers)](msg)
		require.NoError(t, err)
		require.EqualValues(t, i, binary.BigEndian.Uint32(sig), "leaves continue across copies")
		require.NoError(t, p.verify(k.PublicKey(), msg, sig))
	}
	require.Equal(t, k.PublicKey(), v.PublicKey())

	require.NoError(t, v.Close())
	for i, sign := range signers {
		sig, err := sign([]byte("after close"))
		require.ErrorIs(t, err, ErrKeyDestroyed, "copy %d", i)
		require.Nil(t, sig)
	}
	require.Nil(t, k.st().sec)
	require.False(t, kk.MemoryLocked())
	require.EqualValues(t, 40, nextLeaf(k), "no leaf reserved after close")

	// The zero handle is a destroyed key, not a panic.
	var zero PrivateKey
	_, err := zero.Sign(nil)
	require.ErrorIs(t, err, ErrKeyDestroyed)
	require.Nil(t, zero.PublicKey())
	require.False(t, zero.Exhausted())
	zero.Zeroize()
	require.NoError(t, zero.Close())
}

// TestRetireStopsConcurrentSignatures holds one signature (leaf 0) after
// its self-check, just before release, while a second signature (leaf 1)
// fails its self-check and retires the key. The held signature must then
// not be released, no new leaf may be reserved, and the key is zeroized.
func TestRetireStopsConcurrentSignatures(t *testing.T) {
	p := testParams(4, 10)
	k := newTestKey(t, p, seq72(), nil)
	s := k.st()
	// Leaf 0's stored node is in leaf 1's authentication path only.
	s.sec.tree.b[0] ^= 1
	held, release := make(chan struct{}), make(chan struct{})
	s.testHookBeforeRelease = func(idx uint64) {
		if idx == 0 {
			close(held)
			<-release
		}
	}
	type result struct {
		sig []byte
		err error
	}
	sign := func(msg string) <-chan result {
		ch := make(chan result, 1)
		go func() {
			sig, err := k.Sign([]byte(msg))
			ch <- result{sig, err}
		}()
		return ch
	}
	a := sign("a")
	<-held // leaf 0 is signed and self-checked; its call holds the read lock
	b := sign("b")
	require.Eventually(t, func() bool { return s.state.Load()&stateRetired != 0 },
		10*time.Second, time.Millisecond, "leaf 1 retires the key")
	close(release)

	ra := <-a
	require.ErrorIs(t, ra.err, ErrKeyRetired, "a held signature is not released after retirement")
	require.Nil(t, ra.sig)
	rb := <-b
	require.ErrorIs(t, rb.err, ErrSelfCheckFailed)
	require.Nil(t, rb.sig)
	rc := <-sign("c")
	require.ErrorIs(t, rc.err, ErrKeyRetired)
	require.EqualValues(t, 2, nextLeaf(k), "no leaf reserved after retirement")
	require.Nil(t, s.sec, "the retired key is zeroized")
}

// TestZeroizeWaitsForInFlightSign starts Zeroize while a signature holds
// the read lock (held by a barrier just before release). Zeroize must wait
// for it, that signature must come out valid, and every later Sign fails.
func TestZeroizeWaitsForInFlightSign(t *testing.T) {
	p := testParams(5, 20)
	k := newTestKey(t, p, nil, nil)
	pub := k.PublicKey()
	s := k.st()
	held, release := make(chan struct{}), make(chan struct{})
	s.testHookBeforeRelease = func(idx uint64) {
		if idx == 3 {
			close(held)
			<-release
		}
	}
	for range 3 {
		_, err := k.Sign([]byte("warm-up"))
		require.NoError(t, err)
	}
	type result struct {
		sig []byte
		err error
	}
	inFlight := make(chan result, 1)
	go func() {
		sig, err := k.Sign([]byte("in flight"))
		inFlight <- result{sig, err}
	}()
	<-held

	zeroized := make(chan struct{})
	go func() {
		k.Zeroize()
		close(zeroized)
	}()
	select {
	case <-zeroized:
		t.Fatal("Zeroize did not wait for the in-flight signature")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	r := <-inFlight
	require.NoError(t, r.err)
	require.EqualValues(t, 3, binary.BigEndian.Uint32(r.sig))
	require.NoError(t, p.verify(pub, []byte("in flight"), r.sig))
	<-zeroized
	require.Nil(t, s.sec)
	_, err := k.Sign([]byte("after"))
	require.ErrorIs(t, err, ErrKeyDestroyed)
	require.EqualValues(t, 4, nextLeaf(k))
}

// TestZeroizeDuringSign zeroizes the key while goroutines are signing.
// Each Sign either completes with a valid signature (made before the wipe)
// or fails; none is computed from wiped memory, and no leaf is used twice.
func TestZeroizeDuringSign(t *testing.T) {
	for round := range 5 {
		p := testParams(9, 400)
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
						if !errors.Is(err, ErrKeyDestroyed) && !errors.Is(err, ErrLeavesExhausted) {
							t.Errorf("unexpected error: %v", err)
						}
						stopOnce.Do(func() { close(wipe) })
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

		require.Nil(t, k.st().sec)
		seen := make(map[uint32]bool)
		for _, s := range ok {
			require.False(t, seen[s.idx], "leaf %d used twice", s.idx)
			seen[s.idx] = true
			require.NoError(t, p.verify(pub, s.msg, s.sig), "signature from leaf %d", s.idx)
		}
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
	require.Nil(t, k.st().sec)
}
