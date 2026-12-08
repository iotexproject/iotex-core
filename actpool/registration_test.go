// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type registrationBarrier struct {
	act     *action.SealedEnvelope
	entered chan struct{}
	release chan struct{}
}

func (b *registrationBarrier) OnAdded(_ context.Context, act *action.SealedEnvelope) {
	if act == b.act {
		close(b.entered)
		<-b.release
	}
}

func (*registrationBarrier) OnRemoved(*action.SealedEnvelope) {}

// Check completed operations against every queue, including non-executable actions.
func requireRegistrationConsistent(t *testing.T, ap *actPool) {
	t.Helper()
	for _, w := range ap.worker {
		w.mu.Lock()
	}
	defer func() {
		for _, w := range ap.worker {
			w.mu.Unlock()
		}
	}()
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	queued := make(map[hash.Hash256]*action.SealedEnvelope)
	var count int
	var gas uint64
	for _, w := range ap.worker {
		for _, account := range w.accountActs.accounts {
			for _, act := range account.actQueue.AllActs() {
				count++
				h, err := act.Hash()
				require.NoError(t, err)
				cached, ok := ap.allActions.Get(h)
				require.True(t, ok)
				require.Same(t, act, cached)
				_, duplicate := queued[h]
				require.False(t, duplicate)
				queued[h] = act
				g, err := act.IntrinsicGas()
				require.NoError(t, err)
				recorded, ok := ap.gasByHash[h]
				require.True(t, ok)
				require.Equal(t, g, recorded)
				gas += g
			}
		}
	}
	require.Equal(t, count, ap.allActions.Count())
	require.Len(t, ap.gasByHash, count)
	require.Equal(t, gas, ap.GetGasSize())
	// All test actions have the same destination and a different sender.
	destinations := ap.accountDesActs.actionsByDestination(identityset.Address(0).String())
	require.Len(t, destinations, count)
	for _, act := range destinations {
		h, err := act.Hash()
		require.NoError(t, err)
		require.Same(t, queued[h], act)
		delete(queued, h)
	}
	require.Empty(t, queued)
}

func TestActPool_RegistrationBeforeCrossShardEviction(t *testing.T) {
	e := newEvEnv(t)
	t.Cleanup(func() { require.NoError(t, e.ap.Stop(e.ctx)) })
	rich := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
	e.chain.set(identityset.Address(e.sender), 0, rich)
	other := -1
	for _, idx := range e.others {
		if e.ap.allocatedWorker(identityset.Address(idx)) != e.ap.allocatedWorker(identityset.Address(e.sender)) {
			other = idx
			break
		}
	}
	require.NotEqual(t, -1, other)

	// A second action must exceed capacity to trigger eviction after registration.
	e.ap.cfg.MaxNumActsPerPool = 1

	// Pause after trackAction, before blob store and destination registration.
	queued := e.tx(e.sender, 2, 1)
	barrier := &registrationBarrier{queued, make(chan struct{}), make(chan struct{})}
	e.ap.AddSubscriber(barrier)
	var release sync.Once
	defer release.Do(func() { close(barrier.release) })
	inserted := make(chan error, 1)
	w := e.ap.worker[e.ap.allocatedWorker(queued.SenderAddress())]
	// Exercise registration directly so only the competing admission evicts.
	go func() {
		inserted <- w.putAction(e.ap.context(e.ctx), queued.SenderAddress().String(), queued, 1, rich)
	}()
	select {
	case <-barrier.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("registration did not reach subscriber")
	}
	if w.mu.TryLock() {
		w.mu.Unlock()
		t.Error("queue is available for eviction before registration completes")
	}

	// A replacement on another shard must wait until registration finishes.
	replaced := make(chan error, 1)
	otherAct := e.tx(other, 1, 10)
	go func() { replaced <- e.ap.enqueue(e.ap.context(e.ctx), otherAct) }()
	select {
	case err := <-replaced:
		t.Errorf("eviction completed during registration: %v", err)
		replaced <- err
	case <-time.After(50 * time.Millisecond):
	}
	release.Do(func() { close(barrier.release) })
	for _, done := range []chan error{inserted, replaced} {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("insertion or eviction did not complete")
		}
	}
	require.False(t, e.inPool(queued))
	require.True(t, e.inPool(otherAct))
	requireRegistrationConsistent(t, e.ap)
}

func TestActPool_ConcurrentRegistrationAndCrossShardEviction(t *testing.T) {
	e := newEvEnv(t)
	t.Cleanup(func() { require.NoError(t, e.ap.Stop(e.ctx)) })
	rich := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
	var senders []int
	shards := make(map[int]bool)
	for idx := 1; idx < identityset.Size(); idx++ {
		shard := e.ap.allocatedWorker(identityset.Address(idx))
		if !shards[shard] {
			shards[shard] = true
			senders = append(senders, idx)
			e.chain.set(identityset.Address(idx), 0, rich)
			require.NoError(t, e.ap.Add(e.ctx, e.tx(idx, 1, int64(idx))))
		}
	}
	require.Greater(t, len(senders), 1)
	// Keep the pool full so concurrent admissions exercise cross-shard eviction.
	e.ap.cfg.MaxNumActsPerPool = uint64(len(senders))
	ctx := e.ap.context(e.ctx)
	for nonce := uint64(2); nonce <= 101; nonce++ {
		start := make(chan struct{})
		done := make(chan error, len(senders))
		for _, idx := range senders {
			act := e.tx(idx, nonce, int64(idx))
			go func() {
				<-start
				done <- e.ap.enqueue(ctx, act)
			}()
		}
		close(start)
		for range senders {
			select {
			case err := <-done:
				if err != nil {
					require.ErrorIs(t, err, action.ErrTxPoolOverflow)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("concurrent insertion and eviction did not complete")
			}
		}
		requireRegistrationConsistent(t, e.ap)
	}
	for _, idx := range senders {
		e.ap.DeleteAction(identityset.Address(idx))
	}
	requireRegistrationConsistent(t, e.ap)
	require.Zero(t, e.ap.allActions.Count())
}
