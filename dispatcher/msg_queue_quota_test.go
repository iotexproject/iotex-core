// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package dispatcher

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

func blockRequestQuota(m *msgQueueMgr, peer string) int {
	m.blockRequestPeers.mu.RLock()
	defer m.blockRequestPeers.mu.RUnlock()
	return m.blockRequestPeers.counts[peer]
}

func blockRequestInflight(m *msgQueueMgr, peer string) (busy bool, parked int) {
	f := &m.blockRequestInflight
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inflight[peer] > 0, len(f.parked[peer])
}

// blockRequestStateEmpty reports whether no peer holds a queue slot, an
// in-flight slot or a parked request.
func blockRequestStateEmpty(m *msgQueueMgr) bool {
	m.blockRequestPeers.mu.RLock()
	queued := len(m.blockRequestPeers.counts)
	m.blockRequestPeers.mu.RUnlock()
	f := &m.blockRequestInflight
	f.mu.Lock()
	defer f.mu.Unlock()
	return queued == 0 && len(f.inflight) == 0 && len(f.parked) == 0
}

func blockRequestFrom(peer string) *message {
	return &message{msgType: iotexrpc.MessageType_BLOCK_REQUEST, peer: peer, msg: &iotexrpc.BlockSync{Start: 1, End: 2}}
}

// gatedHandler is a message handler that blocks until unblock is called, and
// records how many requests of each peer it handled, and how many at once.
type gatedHandler struct {
	entered chan string
	release chan struct{}
	once    sync.Once

	mu        sync.Mutex
	active    map[string]int
	maxActive map[string]int
	served    map[string]int
}

func newGatedHandler() *gatedHandler {
	return &gatedHandler{
		entered:   make(chan string, 64),
		release:   make(chan struct{}),
		active:    map[string]int{},
		maxActive: map[string]int{},
		served:    map[string]int{},
	}
}

func (h *gatedHandler) handle(msg *message) {
	h.mu.Lock()
	h.active[msg.peer]++
	if h.active[msg.peer] > h.maxActive[msg.peer] {
		h.maxActive[msg.peer] = h.active[msg.peer]
	}
	h.mu.Unlock()
	h.entered <- msg.peer
	<-h.release
	h.mu.Lock()
	h.active[msg.peer]--
	h.served[msg.peer]++
	h.mu.Unlock()
}

func (h *gatedHandler) unblock() { h.once.Do(func() { close(h.release) }) }

func (h *gatedHandler) stats(peer string) (served, maxActive int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.served[peer], h.maxActive[peer]
}

func (h *gatedHandler) waitEntered(t *testing.T, peer string) {
	t.Helper()
	select {
	case got := <-h.entered:
		require.Equal(t, peer, got)
	case <-time.After(5 * time.Second):
		t.Fatalf("no request from %s reached a worker", peer)
	}
}

// Two concurrent requests per peer leave two workers available to other peers.
func TestBlockRequestPerPeerInflightCap(t *testing.T) {
	r := require.New(t)

	const limit = 2
	h := newGatedHandler()
	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 8, blockSyncLimit: limit}, h.handle)
	r.NoError(m.Start(context.Background()))
	// Unblock the handlers first, or a failed assertion would hang Stop.
	defer func() {
		h.unblock()
		_ = m.Stop(context.Background())
	}()
	sub := &dummySubscriber{}

	// Two requests reach workers and release their queue slots.
	for range maxInflightPerPeer {
		r.True(m.Queue(blockRequestFrom("staller"), sub))
		h.waitEntered(t, "staller")
	}
	r.Zero(blockRequestQuota(m, "staller"))

	// The rest of a burst is admitted while those requests are in flight,
	// up to the queue limit and no further.
	for range limit {
		r.True(m.Queue(blockRequestFrom("staller"), sub))
	}
	for range 10 {
		r.False(m.Queue(blockRequestFrom("staller"), sub))
	}

	// Idle workers take the burst off the queue, but none of them serves it:
	// the requests are parked at the concurrency limit and keep their slots.
	r.Eventually(func() bool {
		_, parked := blockRequestInflight(m, "staller")
		return parked == limit
	}, 5*time.Second, 5*time.Millisecond)
	r.Empty(m.queues[blockSyncQ])
	r.Empty(h.entered, "a third request of the same peer reached a worker")
	r.Equal(limit, blockRequestQuota(m, "staller"))
	r.False(m.Queue(blockRequestFrom("staller"), sub))

	// The other workers are free for other peers.
	for range maxInflightPerPeer {
		r.True(m.Queue(blockRequestFrom("healthy"), sub))
		h.waitEntered(t, "healthy")
	}

	// Once the handlers return, parked requests are served and slots returned.
	h.unblock()
	r.Eventually(func() bool {
		staller, _ := h.stats("staller")
		honest, _ := h.stats("healthy")
		return staller == limit+maxInflightPerPeer && honest == maxInflightPerPeer && blockRequestStateEmpty(m)
	}, 5*time.Second, 5*time.Millisecond)
	_, maxActive := h.stats("staller")
	r.Equal(maxInflightPerPeer, maxActive)
	r.True(m.Queue(blockRequestFrom("staller"), sub))
}

// Many peers bursting at once stay within the concurrency limit, and their
// requests are served.
func TestBlockRequestBurstsFromManyPeersAreAllServed(t *testing.T) {
	r := require.New(t)

	const limit = 2
	peers := []string{"p0", "p1", "p2", "p3", "p4", "p5", "p6", "p7"}
	h := newGatedHandler()
	h.unblock()
	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 64, blockSyncLimit: limit}, h.handle)
	sub := &dummySubscriber{}

	// Queue every burst before the workers start, so they contend for real.
	for _, p := range peers {
		for range limit {
			r.True(m.Queue(blockRequestFrom(p), sub))
		}
		r.False(m.Queue(blockRequestFrom(p), sub))
	}
	r.NoError(m.Start(context.Background()))
	defer func() { _ = m.Stop(context.Background()) }()

	r.Eventually(func() bool {
		for _, p := range peers {
			if served, _ := h.stats(p); served != limit {
				return false
			}
		}
		return blockRequestStateEmpty(m)
	}, 5*time.Second, 5*time.Millisecond)
	for _, p := range peers {
		_, maxActive := h.stats(p)
		r.LessOrEqual(maxActive, maxInflightPerPeer, "peer %s exceeded the limit", p)
	}
}

// A handler panic must give the in-flight slot back and must not strand the
// requests parked behind it.
func TestBlockRequestInflightReleasedOnPanic(t *testing.T) {
	r := require.New(t)

	const limit = 2
	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 8, blockSyncLimit: limit}, nil)
	var (
		calls     int
		heldBusy  []bool
		heldQuota []int
		second    *message
	)
	m.handleMsg = func(msg *message) {
		calls++
		busy, _ := blockRequestInflight(m, msg.peer)
		heldBusy = append(heldBusy, busy)
		heldQuota = append(heldQuota, blockRequestQuota(m, msg.peer))
		if second != nil {
			// Another worker dequeues the peer's next request while this one
			// is in flight: it is parked and that worker moves on.
			next := second
			second = nil
			m.handleDequeued(blockSyncQ, next)
			_, parked := blockRequestInflight(m, msg.peer)
			r.Equal(1, parked)
		}
		panic("handler blew up")
	}
	sub := &dummySubscriber{}

	// Far more panicking requests than the limit, two at a time; each pair is
	// handled inline the way workers would after dequeuing it.
	for range limit * 5 {
		r.True(m.Queue(blockRequestFrom("peer1"), sub))
		r.True(m.Queue(blockRequestFrom("peer1"), sub))
		first := <-m.queues[blockSyncQ]
		second = <-m.queues[blockSyncQ]
		calls, heldBusy, heldQuota = 0, nil, nil

		// Hold one slot to exercise parking behind the second active request.
		r.True(m.blockRequestInflight.acquireOrPark(blockRequestFrom("peer1")))
		r.NotPanics(func() { m.handleDequeued(blockSyncQ, first) })
		m.blockRequestInflight.release("peer1")
		r.Equal(2, calls, "the parked request must be served after the panic")
		r.Equal([]bool{true, true}, heldBusy, "in-flight slot must be held while the handler runs")
		// The first request's queue slot is free while it is served; the
		// second one's is still taken until its own turn.
		r.Equal([]int{1, 0}, heldQuota)
		r.True(blockRequestStateEmpty(m), "slots must be released after a panic")
	}
}

// Only blockSyncQ messages are limited per peer; handling anything else must
// not touch a peer's block-request quota or in-flight slot.
func TestOtherQueuesLeaveBlockRequestQuotaAlone(t *testing.T) {
	r := require.New(t)

	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 8, blockSyncLimit: 2}, func(*message) {})
	r.True(m.Queue(blockRequestFrom("peer1"), &dummySubscriber{}))

	for _, q := range []string{actionQ, blockQ, consensusQ, miscQ} {
		m.handleDequeued(q, &message{msgType: iotexrpc.MessageType_ACTION, peer: "peer1"})
	}
	r.Equal(1, blockRequestQuota(m, "peer1"))
	busy, parked := blockRequestInflight(m, "peer1")
	r.False(busy)
	r.Zero(parked)
}

func TestBlockRequestStopDrainsRetainedRequests(t *testing.T) {
	r := require.New(t)
	h := newGatedHandler()
	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 8, blockSyncLimit: 4}, h.handle)
	r.NoError(m.Start(context.Background()))
	defer func() { h.unblock(); _ = m.Stop(context.Background()) }()
	sub := &dummySubscriber{}
	for range maxInflightPerPeer {
		r.True(m.Queue(blockRequestFrom("peer1"), sub))
		h.waitEntered(t, "peer1")
	}
	for range 4 {
		r.True(m.Queue(blockRequestFrom("peer1"), sub))
	}
	r.Eventually(func() bool { _, parked := blockRequestInflight(m, "peer1"); return parked == 4 }, 5*time.Second, time.Millisecond)
	m.bytesMu.Lock()
	retained := m.pendingBytes[m.queues[blockSyncQ]]
	m.bytesMu.Unlock()
	r.Equal(4*proto.Size(blockRequestFrom("peer1").msg), retained)
	// Enqueue concurrently with shutdown to exercise ingress synchronization.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			m.Queue(blockRequestFrom("peer2"), sub)
		}
	}()
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = m.Stop(context.Background()) }()
	<-m.quit
	r.False(m.Queue(blockRequestFrom("peer1"), sub))
	h.unblock()
	<-done
	<-stopped
	r.True(blockRequestStateEmpty(m))
	for _, queue := range m.queues {
		r.Empty(queue)
		r.Zero(m.pendingBytes[queue])
	}
	r.NoError(m.Stop(context.Background()))
}

func TestBlockRequestRejectsEmptyPeer(t *testing.T) {
	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 8, blockSyncLimit: 2}, func(*message) {})
	require.False(t, m.Queue(blockRequestFrom(""), &dummySubscriber{}))
	require.True(t, blockRequestStateEmpty(m))
	require.Empty(t, m.pendingBytes)
}

func TestParkedBlockRequestsRetainByteBudget(t *testing.T) {
	r := require.New(t)
	h := newGatedHandler()
	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 8, blockSyncLimit: 4}, h.handle)
	r.NoError(m.Start(context.Background()))
	defer func() { h.unblock(); _ = m.Stop(context.Background()) }()
	sub := &dummySubscriber{}
	for range maxInflightPerPeer {
		r.True(m.Queue(blockRequestFrom("peer1"), sub))
		h.waitEntered(t, "peer1")
	}
	msg := blockRequestFrom("peer1")
	msg.msg = &anypb.Any{Value: make([]byte, maxQueueBytes/2)}
	r.True(m.Queue(msg, sub))
	r.Eventually(func() bool { _, parked := blockRequestInflight(m, "peer1"); return parked == 1 }, 5*time.Second, time.Millisecond)
	r.False(m.Queue(msg, sub), "parked bytes count toward the queue budget")
	r.Equal(1, blockRequestQuota(m, "peer1"), "byte-budget rejection releases the peer reservation")
	h.unblock()
	r.Eventually(func() bool { served, _ := h.stats("peer1"); return served == 3 && blockRequestStateEmpty(m) }, 5*time.Second, time.Millisecond)
	r.True(m.Queue(msg, sub), "service releases parked bytes")
}

func TestStopDrainsQueuesBeforeStart(t *testing.T) {
	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 8, blockSyncLimit: 4}, func(*message) {})
	require.True(t, m.Queue(blockRequestFrom("peer1"), &dummySubscriber{}))
	require.NoError(t, m.Stop(context.Background()))
	require.True(t, blockRequestStateEmpty(m))
	require.Empty(t, m.queues[blockSyncQ])
	require.Zero(t, m.pendingBytes[m.queues[blockSyncQ]])
}
