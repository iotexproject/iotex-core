// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blocksync

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
)

// stallingTransport is a unicast handler that ignores ctx for the peers marked
// as stalled, as a transport that does not honor ctx would. Stalled calls
// return only when release is closed.
type stallingTransport struct {
	mu      sync.Mutex
	stalled map[peer.ID]bool
	calls   map[peer.ID]int
	release chan struct{}
	running atomic.Int32
}

func newStallingTransport(stalled ...peer.ID) *stallingTransport {
	tr := &stallingTransport{
		stalled: map[peer.ID]bool{},
		calls:   map[peer.ID]int{},
		release: make(chan struct{}),
	}
	for _, p := range stalled {
		tr.stalled[p] = true
	}
	return tr
}

func (tr *stallingTransport) unicast(_ context.Context, p peer.AddrInfo, _ proto.Message) error {
	tr.mu.Lock()
	tr.calls[p.ID]++
	stall := tr.stalled[p.ID]
	tr.mu.Unlock()
	if stall {
		tr.running.Add(1)
		defer tr.running.Add(-1)
		<-tr.release
	}
	return nil
}

func (tr *stallingTransport) callsTo(p peer.ID) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.calls[p]
}

func newStallSyncer(t *testing.T, ttl time.Duration, tr *stallingTransport) *blockSyncer {
	return &blockSyncer{
		cfg:              Config{BufferSize: 200, ProcessSyncRequestTTL: ttl},
		tipHeightHandler: func() uint64 { return 1000 },
		blockByHeightHandler: func(h uint64) (*block.Block, error) {
			return blockAtHeight(t, h, 0), nil
		},
		unicastOutbound: tr.unicast,
	}
}

// abandonedSnapshot returns the number of unicasts still inside the transport
// and the abandoned ones among them per peer.
func (bs *blockSyncer) abandonedSnapshot() (int, map[string]int) {
	bs.sendMu.Lock()
	defer bs.sendMu.Unlock()
	perPeer := make(map[string]int, len(bs.abandonedSends))
	for k, v := range bs.abandonedSends {
		perPeer[k] = v
	}
	return bs.sendsInTransport, perPeer
}

// A transport that blocks past ctx must not hold the caller (a blockSyncQ
// worker) past the TTL, must not block requests from other peers, and must not
// grow a goroutine per retry from the stalled peer.
func TestProcessSyncRequestReturnsWhenUnicastIgnoresCtx(t *testing.T) {
	r := require.New(t)

	const ttl = 50 * time.Millisecond
	staller, honest := peer.AddrInfo{ID: "staller"}, peer.AddrInfo{ID: "honest"}
	tr := newStallingTransport(staller.ID)
	bs := newStallSyncer(t, ttl, tr)
	ctx := context.Background()

	// The request is for 20 blocks, but the worker gets back after one TTL.
	start := time.Now()
	err := bs.ProcessSyncRequest(ctx, staller, 1, 20)
	r.ErrorIs(err, context.DeadlineExceeded)
	r.Less(time.Since(start), 5*time.Second, "worker was held far beyond the TTL")
	r.Equal(1, tr.callsTo(staller.ID), "the request must stop at the first stalled send")

	// While that send is stuck, the peer is refused outright: no new unicast,
	// so no new goroutine, however often it asks.
	for range 50 {
		r.ErrorIs(bs.ProcessSyncRequest(ctx, staller, 1, 20), errSendStalled)
	}
	r.Equal(1, tr.callsTo(staller.ID))
	r.EqualValues(1, tr.running.Load())
	total, perPeer := bs.abandonedSnapshot()
	r.Equal(1, total)
	r.Equal(map[string]int{staller.ID.String(): 1}, perPeer)

	// Other peers are served in full meanwhile.
	r.NoError(bs.ProcessSyncRequest(ctx, honest, 1, 20))
	r.Equal(20, tr.callsTo(honest.ID))

	// When the transport finally lets go, the bookkeeping is cleared and the
	// peer can be served again.
	close(tr.release)
	r.Eventually(func() bool {
		total, perPeer := bs.abandonedSnapshot()
		return total == 0 && len(perPeer) == 0
	}, 5*time.Second, 5*time.Millisecond)
	r.NoError(bs.ProcessSyncRequest(ctx, staller, 1, 3))
	r.Equal(4, tr.callsTo(staller.ID))
}

// However many distinct peers stall, the sends left running in the transport
// stay within maxSendsInTransport, and further requests are refused instead.
func TestAbandonedSendsAreBoundedAcrossPeers(t *testing.T) {
	r := require.New(t)

	ids := make([]peer.ID, maxSendsInTransport+10)
	for i := range ids {
		ids[i] = peer.ID("staller" + strconv.Itoa(i))
	}
	tr := newStallingTransport(ids...)
	defer close(tr.release)
	bs := newStallSyncer(t, 5*time.Millisecond, tr)
	ctx := context.Background()

	// Each new stalling peer costs one stuck send, until the budget is spent.
	for _, id := range ids[:maxSendsInTransport] {
		r.ErrorIs(bs.ProcessSyncRequest(ctx, peer.AddrInfo{ID: id}, 1, 5), context.DeadlineExceeded)
	}
	total, perPeer := bs.abandonedSnapshot()
	r.Equal(maxSendsInTransport, total)
	r.Len(perPeer, maxSendsInTransport)

	// From here on nobody starts a send that could get stuck as well.
	for _, id := range ids[maxSendsInTransport:] {
		r.ErrorIs(bs.ProcessSyncRequest(ctx, peer.AddrInfo{ID: id}, 1, 5), errSendStalled)
		r.Zero(tr.callsTo(id))
	}
	r.EqualValues(maxSendsInTransport, tr.running.Load())
	total, _ = bs.abandonedSnapshot()
	r.Equal(maxSendsInTransport, total)
}

// The transport slot is reserved in the same critical section that checks the
// budget, so callers racing each other cannot start more unicasts than
// maxSendsInTransport between them.
func TestSendSlotsAreReservedAtomically(t *testing.T) {
	r := require.New(t)

	const extra = 20
	ids := make([]peer.ID, maxSendsInTransport+extra)
	for i := range ids {
		ids[i] = peer.ID("racer" + strconv.Itoa(i))
	}
	tr := newStallingTransport(ids...)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(tr.release) }) }
	defer release()
	// A TTL long enough that no send is abandoned: every slot below is held by
	// a live send.
	bs := newStallSyncer(t, time.Minute, tr)

	var (
		start = make(chan struct{})
		errs  = make(chan error, len(ids))
	)
	for _, id := range ids {
		go func() {
			<-start
			errs <- bs.ProcessSyncRequest(context.Background(), peer.AddrInfo{ID: id}, 1, 1)
		}()
	}
	close(start)

	// Exactly the surplus is refused, and promptly; the rest are in the
	// transport, none over the budget.
	for range extra {
		select {
		case err := <-errs:
			r.ErrorIs(err, errSendStalled)
		case <-time.After(5 * time.Second):
			t.Fatal("a send over the budget was not refused")
		}
	}
	r.Eventually(func() bool {
		return tr.running.Load() == maxSendsInTransport
	}, 5*time.Second, 5*time.Millisecond)
	total, perPeer := bs.abandonedSnapshot()
	r.Equal(maxSendsInTransport, total)
	r.Empty(perPeer)

	// The admitted sends complete normally and return their slots.
	release()
	for range maxSendsInTransport {
		select {
		case err := <-errs:
			r.NoError(err)
		case <-time.After(5 * time.Second):
			t.Fatal("an admitted send never returned")
		}
	}
	total, _ = bs.abandonedSnapshot()
	r.Zero(total)
}

// The request as a whole is cut off after syncRequestDeadlineFactor * TTL,
// even when every block is sent inside the per-block TTL.
func TestProcessSyncRequestWholeRequestDeadline(t *testing.T) {
	r := require.New(t)

	const (
		ttl      = 100 * time.Millisecond
		perBlock = 40 * time.Millisecond // comfortably inside the TTL
		blocks   = 200
	)
	var calls atomic.Int32
	bs := &blockSyncer{
		cfg:              Config{BufferSize: blocks, ProcessSyncRequestTTL: ttl},
		tipHeightHandler: func() uint64 { return 1000 },
		blockByHeightHandler: func(h uint64) (*block.Block, error) {
			return blockAtHeight(t, h, 0), nil
		},
		unicastOutbound: func(ctx context.Context, _ peer.AddrInfo, _ proto.Message) error {
			calls.Add(1)
			select {
			case <-time.After(perBlock):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	p := peer.AddrInfo{ID: "trickler"}

	// Unbounded, the range would take blocks * perBlock = 8s.
	start := time.Now()
	err := bs.ProcessSyncRequest(context.Background(), p, 1, blocks)
	elapsed := time.Since(start)
	r.ErrorIs(err, context.DeadlineExceeded)
	r.GreaterOrEqual(elapsed, syncRequestDeadlineFactor*ttl, "request was cut off before its deadline")
	r.Less(elapsed, 3*time.Second, "worker was held far beyond the whole-request deadline")
	// Some blocks went out before the cut-off, but only what fits the deadline.
	sent := calls.Load()
	r.Positive(sent)
	r.LessOrEqual(int64(sent), int64(syncRequestDeadlineFactor*ttl/perBlock)+1)

	// The cut-off leaves nothing behind and does not penalize the peer: a
	// request that fits the deadline is served in full.
	r.Eventually(func() bool {
		total, perPeer := bs.abandonedSnapshot()
		return total == 0 && len(perPeer) == 0
	}, 5*time.Second, 5*time.Millisecond)
	calls.Store(0)
	r.NoError(bs.ProcessSyncRequest(context.Background(), p, 1, 2))
	r.EqualValues(2, calls.Load())
}

// The whole-request deadline also covers the time spent between sends, so a
// request whose deadline has passed stops before reading the next block.
func TestProcessSyncRequestStopsReadingBlocksAfterDeadline(t *testing.T) {
	r := require.New(t)

	const ttl = 20 * time.Millisecond
	var reads, sends atomic.Int32
	bs := &blockSyncer{
		cfg:              Config{BufferSize: 200, ProcessSyncRequestTTL: ttl},
		tipHeightHandler: func() uint64 { return 1000 },
		blockByHeightHandler: func(h uint64) (*block.Block, error) {
			reads.Add(1)
			// A synchronous block lookup uses up the request deadline.
			time.Sleep(syncRequestDeadlineFactor*ttl + 10*time.Millisecond)
			return nil, nil // Expiry must be checked before protobuf conversion.
		},
		unicastOutbound: func(ctx context.Context, _ peer.AddrInfo, _ proto.Message) error {
			sends.Add(1)
			return ctx.Err()
		},
	}
	err := bs.ProcessSyncRequest(context.Background(), peer.AddrInfo{ID: "p"}, 1, 50)
	r.ErrorIs(err, context.DeadlineExceeded)
	r.EqualValues(1, reads.Load())
	r.Zero(sends.Load())
	total, perPeer := bs.abandonedSnapshot()
	r.Zero(total)
	r.Empty(perPeer)
}

// A unicast that honors ctx reports the deadline itself and leaves nothing
// behind, so the peer is not penalized afterwards.
func TestSendBlockCtxAwareTransportIsNotAbandoned(t *testing.T) {
	r := require.New(t)

	var calls atomic.Int32
	bs := &blockSyncer{
		cfg:              Config{BufferSize: 200, ProcessSyncRequestTTL: 20 * time.Millisecond},
		tipHeightHandler: func() uint64 { return 1000 },
		blockByHeightHandler: func(h uint64) (*block.Block, error) {
			return blockAtHeight(t, h, 0), nil
		},
		unicastOutbound: func(ctx context.Context, _ peer.AddrInfo, _ proto.Message) error {
			calls.Add(1)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	p := peer.AddrInfo{ID: "slow"}
	for range 3 {
		r.ErrorIs(bs.ProcessSyncRequest(context.Background(), p, 1, 5), context.DeadlineExceeded)
		r.Eventually(func() bool {
			total, _ := bs.abandonedSnapshot()
			return total == 0
		}, 5*time.Second, time.Millisecond)
	}
	r.EqualValues(3, calls.Load())
}

// The unicast now runs off the worker goroutine, outside the dispatcher's
// recover. A panic in the transport must come back as an error, not crash.
func TestSendBlockRecoversTransportPanic(t *testing.T) {
	r := require.New(t)

	bs := &blockSyncer{
		cfg:              Config{BufferSize: 200, ProcessSyncRequestTTL: time.Second},
		tipHeightHandler: func() uint64 { return 1000 },
		blockByHeightHandler: func(h uint64) (*block.Block, error) {
			return blockAtHeight(t, h, 0), nil
		},
		unicastOutbound: func(context.Context, peer.AddrInfo, proto.Message) error {
			panic("transport blew up")
		},
	}
	err := bs.ProcessSyncRequest(context.Background(), peer.AddrInfo{ID: "p"}, 1, 5)
	r.ErrorContains(err, "transport blew up")
	total, perPeer := bs.abandonedSnapshot()
	r.Zero(total)
	r.Empty(perPeer)
}
