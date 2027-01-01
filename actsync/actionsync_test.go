package actsync

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestActionSyncStartStop(t *testing.T) {
	r := require.New(t)
	as := NewActionSync(DefaultConfig, &Helper{
		P2PNeighbor: func() ([]peer.AddrInfo, error) {
			return nil, nil
		},
		UnicastOutbound: func(context.Context, peer.AddrInfo, proto.Message) error {
			return nil
		},
	})
	// start
	r.False(as.IsReady(), "not be ready before started")
	r.NoError(as.Start(context.Background()))
	r.True(as.IsReady(), "be ready after started")
	// stop
	r.NoError(as.Stop(context.Background()))
	r.False(as.IsReady(), "not be ready after stopped")
}

func TestActionSync(t *testing.T) {
	r := require.New(t)
	neighbors := []peer.AddrInfo{
		{ID: peer.ID("peer1")},
		{ID: peer.ID("peer2")},
		{ID: peer.ID("peer3")},
	}
	count := atomic.Int32{}
	as := NewActionSync(Config{
		Size:     1000,
		Interval: 10 * time.Millisecond,
	}, &Helper{
		P2PNeighbor: func() ([]peer.AddrInfo, error) {
			return neighbors, nil
		},
		UnicastOutbound: func(_ context.Context, p peer.AddrInfo, msg proto.Message) error {
			count.Add(1)
			return nil
		},
	})
	r.NoError(as.Start(context.Background()))
	defer func() {
		r.NoError(as.Stop(context.Background()))
	}()

	t.Run("requestingAction", func(t *testing.T) {
		actHash := hash.BytesToHash256([]byte("test"))
		as.RequestAction(context.Background(), actHash)
		// keep requesting actions until received the action
		testutil.WaitUntil(100*time.Millisecond, time.Second, func() (bool, error) {
			return count.Load() > 1000, nil
		})
		as.ReceiveAction(context.Background(), actHash)
		_, ok := as.actions.Load(actHash)
		r.False(ok, "action should be removed after received")
		// request same action again
		as.RequestAction(context.Background(), actHash)
		as.RequestAction(context.Background(), actHash)
		as.RequestAction(context.Background(), actHash)
		// receive same action again
		as.ReceiveAction(context.Background(), actHash)
		as.ReceiveAction(context.Background(), actHash)
		as.ReceiveAction(context.Background(), actHash)
	})
	t.Run("concurrency", func(t *testing.T) {
		acts := []hash.Hash256{}
		for i := 0; i < 100; i++ {
			acts = append(acts, hash.Hash256b([]byte{byte(i)}))
		}
		// request actions concurrently
		wg := sync.WaitGroup{}
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				for k := 0; k <= 10; k++ {
					idx := i*10 + k
					if idx >= len(acts) {
						break
					}
					as.RequestAction(context.Background(), acts[idx])
				}
			}(i)
		}
		wg.Wait()
		// check actions
		for _, act := range acts {
			_, ok := as.actions.Load(act)
			r.True(ok, "action should be requested")
		}
		// receive actions concurrently
		wg = sync.WaitGroup{}
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				for k := 0; k <= 10; k++ {
					idx := i*10 + k
					if idx >= len(acts) {
						break
					}
					as.ReceiveAction(context.Background(), acts[idx])
				}
			}(i)
		}
		wg.Wait()
		// check actions
		for _, act := range acts {
			_, ok := as.actions.Load(act)
			r.False(ok, "action should be removed after received")
		}
	})
	t.Run("capacityBound", func(t *testing.T) {
		// Forged-hash flood: every request is for a unique hash that never
		// resolves via ReceiveAction. The live map must not grow past cfg.Size.
		const cap = 8
		bs := NewActionSync(Config{
			Size:     cap,
			Interval: time.Hour, // disable trigger churn for the duration of this test
		}, &Helper{
			P2PNeighbor: func() ([]peer.AddrInfo, error) {
				return neighbors, nil
			},
			UnicastOutbound: func(_ context.Context, _ peer.AddrInfo, _ proto.Message) error {
				return nil
			},
		})
		r.NoError(bs.Start(context.Background()))
		defer func() { r.NoError(bs.Stop(context.Background())) }()
		for i := 0; i < cap*4; i++ {
			bs.RequestAction(context.Background(), hash.Hash256b([]byte{0xff, byte(i), byte(i >> 8)}))
		}
		r.Equal(int64(cap), bs.pending.Load(), "pending count must not exceed configured cap")
		stored := 0
		bs.actions.Range(func(_, _ any) bool { stored++; return true })
		r.Equal(cap, stored, "live entries must match the cap")
		// ReceiveAction on a hash we already stored must drop the counter so a new request can land.
		var sample hash.Hash256
		bs.actions.Range(func(k, _ any) bool { sample = k.(hash.Hash256); return false })
		bs.ReceiveAction(context.Background(), sample)
		r.Equal(int64(cap-1), bs.pending.Load(), "ReceiveAction must release the slot")
		bs.RequestAction(context.Background(), hash.Hash256b([]byte("fresh")))
		r.Equal(int64(cap), bs.pending.Load(), "freed slot can be reused")
	})
	t.Run("duplicateRequestDoesNotDoubleCount", func(t *testing.T) {
		// LoadOrStore must observe an existing entry and refund the slot, otherwise a
		// peer that repeats the same forged hash would still grow the counter and
		// eventually wedge the pool at the cap with one real hash.
		bs := NewActionSync(Config{
			Size:     4,
			Interval: time.Hour,
		}, &Helper{
			P2PNeighbor: func() ([]peer.AddrInfo, error) {
				return neighbors, nil
			},
			UnicastOutbound: func(_ context.Context, _ peer.AddrInfo, _ proto.Message) error {
				return nil
			},
		})
		r.NoError(bs.Start(context.Background()))
		defer func() { r.NoError(bs.Stop(context.Background())) }()
		dup := hash.Hash256b([]byte("dup"))
		for i := 0; i < 50; i++ {
			bs.RequestAction(context.Background(), dup)
		}
		r.Equal(int64(1), bs.pending.Load(), "repeated requests for the same hash must collapse to one slot")
		// ReceiveAction on an unknown hash must not decrement.
		bs.ReceiveAction(context.Background(), hash.Hash256b([]byte("missing")))
		r.Equal(int64(1), bs.pending.Load(), "ReceiveAction for an unknown hash must be a no-op for the counter")
		bs.ReceiveAction(context.Background(), dup)
		r.Equal(int64(0), bs.pending.Load())
	})
	t.Run("concurrentFloodRespectsCap", func(t *testing.T) {
		// Under contention the atomic reserve+undo must hold the cap exactly;
		// otherwise a peer can race the check and force the map past the limit.
		const cap = 16
		bs := NewActionSync(Config{
			Size:     cap,
			Interval: time.Hour,
		}, &Helper{
			P2PNeighbor: func() ([]peer.AddrInfo, error) {
				return neighbors, nil
			},
			UnicastOutbound: func(_ context.Context, _ peer.AddrInfo, _ proto.Message) error {
				return nil
			},
		})
		r.NoError(bs.Start(context.Background()))
		defer func() { r.NoError(bs.Stop(context.Background())) }()
		const goroutines = 32
		const perG = 200
		wg := sync.WaitGroup{}
		for g := 0; g < goroutines; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for k := 0; k < perG; k++ {
					bs.RequestAction(context.Background(), hash.Hash256b([]byte{byte(g), byte(k), byte(k >> 8)}))
				}
			}(g)
		}
		wg.Wait()
		r.LessOrEqual(bs.pending.Load(), int64(cap), "pending must never exceed configured cap, even under contention")
		stored := 0
		bs.actions.Range(func(_, _ any) bool { stored++; return true })
		r.LessOrEqual(stored, cap, "live entries must never exceed the cap")
		r.EqualValues(stored, bs.pending.Load(), "counter and map size must agree")
	})
	t.Run("unresolvedRequestsExpire", func(t *testing.T) {
		// Hashes that never resolve must give their slots back after a bounded
		// number of requests, otherwise a burst of hashes that never resolve
		// keeps the pending set full and every later request is refused.
		const cap = 4
		var mu sync.Mutex
		perHash := map[string]int{}
		bs := NewActionSync(Config{
			Size:     cap,
			Interval: 5 * time.Millisecond,
		}, &Helper{
			P2PNeighbor: func() ([]peer.AddrInfo, error) {
				return neighbors, nil
			},
			UnicastOutbound: func(_ context.Context, _ peer.AddrInfo, msg proto.Message) error {
				mu.Lock()
				defer mu.Unlock()
				for _, h := range msg.(*iotexrpc.ActionSync).Hashes {
					perHash[string(h)]++
				}
				return nil
			},
		})
		r.NoError(bs.Start(context.Background()))
		defer func() { r.NoError(bs.Stop(context.Background())) }()
		for i := 0; i < cap; i++ {
			bs.RequestAction(context.Background(), hash.Hash256b([]byte{0xee, byte(i)}))
		}
		r.Equal(int64(cap), bs.pending.Load())
		bs.RequestAction(context.Background(), hash.Hash256b([]byte("refused")))
		r.Equal(int64(cap), bs.pending.Load(), "request beyond the cap is refused while the set is full")

		r.NoError(testutil.WaitUntil(5*time.Millisecond, 5*time.Second, func() (bool, error) {
			return bs.pending.Load() == 0, nil
		}), "unresolved requests must expire")
		stored := 0
		bs.actions.Range(func(_, _ any) bool { stored++; return true })
		r.Zero(stored)
		mu.Lock()
		for _, n := range perHash {
			r.LessOrEqual(n, maxRequestAttempts*batchPeerSize, "each hash is requested a bounded number of times")
		}
		mu.Unlock()

		bs.RequestAction(context.Background(), hash.Hash256b([]byte("fresh")))
		r.Equal(int64(1), bs.pending.Load(), "freed slots can be reused")
	})
	t.Run("requestWhenStopping", func(t *testing.T) {
		count := atomic.Int32{}
		as := NewActionSync(Config{
			Size:     1000,
			Interval: 10 * time.Millisecond,
		}, &Helper{
			P2PNeighbor: func() ([]peer.AddrInfo, error) {
				return neighbors, nil
			},
			UnicastOutbound: func(_ context.Context, p peer.AddrInfo, msg proto.Message) error {
				count.Add(1)
				return nil
			},
		})
		r.NoError(as.Start(context.Background()))
		acts := []hash.Hash256{}
		for i := 0; i < 100; i++ {
			acts = append(acts, hash.Hash256b([]byte{byte(i)}))
		}
		wg := sync.WaitGroup{}
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				for k := 0; k <= 10; k++ {
					idx := i*10 + k
					if idx >= len(acts) {
						break
					}
					as.RequestAction(context.Background(), acts[idx])
				}
			}(i)
		}
		r.NoError(as.Stop(context.Background()))
		wg.Wait()
	})
}

func TestActionSyncRepeatedLifecycle(t *testing.T) {
	as := NewActionSync(DefaultConfig, &Helper{})
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		var wg sync.WaitGroup
		var started atomic.Int32
		for j := 0; j < 8; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if as.Start(ctx) == nil {
					started.Add(1)
				}
			}()
		}
		wg.Wait()
		require.EqualValues(t, 1, started.Load())
		require.NoError(t, as.Stop(ctx))
		require.Error(t, as.Stop(ctx))
	}
}

func TestActionSyncInvalidConfig(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		cfg  Config
	}{
		{name: "zero size", cfg: Config{Size: 0, Interval: time.Second}},
		{name: "negative size", cfg: Config{Size: -5, Interval: time.Second}},
		{name: "zero interval", cfg: Config{Size: 10, Interval: 0}},
		{name: "negative interval", cfg: Config{Size: 10, Interval: -time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var as *ActionSync
			require.NotPanics(t, func() {
				as = NewActionSync(tc.cfg, &Helper{})
			})
			require.Error(t, as.Start(ctx))
			require.False(t, as.IsReady())
		})
	}
}
