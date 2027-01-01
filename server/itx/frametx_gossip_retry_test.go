// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/p2p"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

var fastTestRetryBackoffs = []time.Duration{
	10 * time.Millisecond,
	20 * time.Millisecond,
	40 * time.Millisecond,
	80 * time.Millisecond,
}

func TestFrameTxGossipRetry_TransientRefusalsRecoverAndRelay(t *testing.T) {
	t.Run("validate error causes", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"state changed", action.ErrFrameTxStateChanged},
			{"pool refusal", chainservice.ErrFrameTxNotAcceptedByPool},
			{"wrapped pool overflow", fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrTxPoolOverflow)},
			{"wrapped replace underpriced", fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrReplaceUnderpriced)},
			{"admission timeout", action.ErrFrameTxAdmissionTimeout},
			{"context deadline", context.DeadlineExceeded},
			{"pool overflow", action.ErrTxPoolOverflow},
			{"replace underpriced", action.ErrReplaceUnderpriced},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := require.New(t)
				var blocked atomic.Bool
				blocked.Store(true)

				var calls atomic.Int32
				v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
				v.retryBackoffs = fastTestRetryBackoffs
				v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
					calls.Add(1)
					if blocked.Load() {
						return 30_000, tc.err
					}
					return 30_000, nil
				}

				var (
					mu        sync.Mutex
					delivered []*iotextypes.Actions
					relayed   []*iotextypes.Actions
					pubSeen   string
				)
				v.deliverLocal = func(pub string, b *iotextypes.Actions) {
					mu.Lock()
					defer mu.Unlock()
					pubSeen = pub
					delivered = append(delivered, b)
				}
				v.relaySubset = func(b *iotextypes.Actions) {
					mu.Lock()
					defer mu.Unlock()
					relayed = append(relayed, b)
				}

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				v.start(ctx)
				defer v.stop()

				pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x71), 0)
				r.True(v.shouldIgnoreWithPublisher("pub-1", "relay-1", pb),
					"initial transient refusal must return ValidationIgnore immediately")

				mu.Lock()
				r.Empty(delivered, "must not deliver while refused")
				r.Empty(relayed, "must not relay while refused")
				mu.Unlock()

				blocked.Store(false)

				r.Eventually(func() bool {
					mu.Lock()
					defer mu.Unlock()
					return len(delivered) == 1 && len(relayed) == 1
				}, 2*time.Second, 5*time.Millisecond)

				mu.Lock()
				r.Equal("pub-1", pubSeen)
				r.Len(delivered[0].GetActions(), 1)
				r.Len(relayed[0].GetActions(), 1)
				r.True(proto.Equal(pb, delivered[0].GetActions()[0]))
				r.True(proto.Equal(pb, relayed[0].GetActions()[0]))
				mu.Unlock()
				r.GreaterOrEqual(calls.Load(), int32(2))
			})
		}
	})

	t.Run("unstable parent version on begin and post check", func(t *testing.T) {
		r := require.New(t)
		var unstable atomic.Bool
		unstable.Store(true)

		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = fastTestRetryBackoffs
		v.getVersion = func() (chainservice.FrameTxBroadcastVersion, error) {
			if unstable.Load() {
				return chainservice.FrameTxBroadcastVersion{}, action.ErrFrameTxStateChanged
			}
			return chainservice.FrameTxBroadcastVersion{ParentHeight: 42}, nil
		}
		v.validateAt = func(*action.SealedEnvelope, chainservice.FrameTxBroadcastVersion) (uint64, error) {
			return 25_000, nil
		}

		var delivered, relayed atomic.Int32
		v.deliverLocal = func(_ string, _ *iotextypes.Actions) { delivered.Add(1) }
		v.relaySubset = func(_ *iotextypes.Actions) { relayed.Add(1) }

		v.start(context.Background())
		defer v.stop()

		pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x72), 0)
		r.True(v.shouldIgnoreWithPublisher("pub-v", "relay-v", pb))
		r.Zero(delivered.Load())
		r.Zero(relayed.Load())

		unstable.Store(false)
		r.Eventually(func() bool {
			return delivered.Load() == 1 && relayed.Load() == 1
		}, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("post check version change retries", func(t *testing.T) {
		r := require.New(t)
		var tip atomic.Uint64
		tip.Store(10)
		var flipOnce atomic.Bool
		flipOnce.Store(true)

		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = fastTestRetryBackoffs
		v.getVersion = func() (chainservice.FrameTxBroadcastVersion, error) {
			return chainservice.FrameTxBroadcastVersion{ParentHeight: tip.Load()}, nil
		}
		v.validateAt = func(*action.SealedEnvelope, chainservice.FrameTxBroadcastVersion) (uint64, error) {
			if flipOnce.CompareAndSwap(true, false) {
				tip.Add(1)
			}
			return 25_000, nil
		}

		var delivered, relayed atomic.Int32
		v.deliverLocal = func(_ string, _ *iotextypes.Actions) { delivered.Add(1) }
		v.relaySubset = func(_ *iotextypes.Actions) { relayed.Add(1) }

		v.start(context.Background())
		defer v.stop()

		pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x73), 0)
		r.True(v.shouldIgnoreWithPublisher("pub-flip", "relay-flip", pb))
		r.Eventually(func() bool {
			return delivered.Load() == 1 && relayed.Load() == 1
		}, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("worker saturation retries once slot frees", func(t *testing.T) {
		r := require.New(t)
		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = fastTestRetryBackoffs
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) { return 25_000, nil }

		var delivered, relayed atomic.Int32
		v.deliverLocal = func(_ string, _ *iotextypes.Actions) { delivered.Add(1) }
		v.relaySubset = func(_ *iotextypes.Actions) { relayed.Add(1) }

		// Fill all concurrent worker slots.
		v.checkedMu.Lock()
		for i := byte(0); i < _frameTxGossipMaxConcurrentChecks; i++ {
			v.inFlight[hash.Hash256{0xee, i}] = true
		}
		v.checkedMu.Unlock()

		v.start(context.Background())
		defer v.stop()

		pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x74), 0)
		r.True(v.shouldIgnoreWithPublisher("pub-sat", "relay-sat", pb))
		r.Zero(delivered.Load())
		r.Zero(relayed.Load())

		// Free the worker slots.
		v.checkedMu.Lock()
		for i := byte(0); i < _frameTxGossipMaxConcurrentChecks; i++ {
			delete(v.inFlight, hash.Hash256{0xee, i})
		}
		v.checkedMu.Unlock()

		r.Eventually(func() bool {
			return delivered.Load() == 1 && relayed.Load() == 1
		}, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("nonce window state change and gas bucket transient refusals recover", func(t *testing.T) {
		r := require.New(t)
		var stateChanged atomic.Bool
		stateChanged.Store(true)

		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = fastTestRetryBackoffs
		v.globalGasLimiter = newGasBucket(0, 200_000, false, time.Now)
		v.checkNonceWindow = func(_ address.Address, _ uint64) error {
			if stateChanged.Load() {
				return action.ErrFrameTxStateChanged
			}
			return nil
		}
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) { return 30_000, nil }

		var delivered, relayed atomic.Int32
		v.deliverLocal = func(_ string, _ *iotextypes.Actions) { delivered.Add(1) }
		v.relaySubset = func(_ *iotextypes.Actions) { relayed.Add(1) }

		v.start(context.Background())
		defer v.stop()

		// First blocked by nonce window state change, then by empty gas bucket, then succeeds.
		pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x75), 5)
		r.True(v.shouldIgnoreWithPublisher("pub-ng", "relay-ng", pb))
		stateChanged.Store(false)
		v.globalGasLimiter.give(200_000)

		r.Eventually(func() bool {
			return delivered.Load() == 1 && relayed.Load() == 1
		}, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("mixed batch strips retryable FrameTx immediately and retries it separately", func(t *testing.T) {
		r := require.New(t)
		var blocked atomic.Bool
		blocked.Store(true)

		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = fastTestRetryBackoffs
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
			if blocked.Load() {
				return 30_000, chainservice.ErrFrameTxNotAcceptedByPool
			}
			return 30_000, nil
		}

		var (
			mu        sync.Mutex
			delivered [][]*iotextypes.Action
			relayed   [][]*iotextypes.Action
		)
		v.deliverLocal = func(_ string, b *iotextypes.Actions) {
			mu.Lock()
			defer mu.Unlock()
			delivered = append(delivered, b.GetActions())
		}
		v.relaySubset = func(b *iotextypes.Actions) {
			mu.Lock()
			defer mu.Unlock()
			relayed = append(relayed, b.GetActions())
		}

		v.start(context.Background())
		defer v.stop()

		tsf, err := action.SignedTransfer(identityset.Address(2).String(), identityset.PrivateKey(1), 1, big.NewInt(10), nil, 10_000, big.NewInt(1))
		r.NoError(err)
		framePB := makeGossipFrameTxPB(t, 1, freshGossipSender(0x76), 0)
		batch := &iotextypes.Actions{Actions: []*iotextypes.Action{tsf.Proto(), framePB}}

		// Polluted batch returns ValidationIgnore while immediately delivering and relaying the transfer.
		r.True(v.shouldIgnoreWithPublisher("pub-mix", "relay-mix", batch))
		mu.Lock()
		r.Len(delivered, 1)
		r.Len(relayed, 1)
		r.Len(delivered[0], 1)
		r.True(proto.Equal(tsf.Proto(), delivered[0][0]))
		r.True(proto.Equal(tsf.Proto(), relayed[0][0]))
		mu.Unlock()

		// Clear refusal: deferred worker delivers and relays ONLY the FrameTx.
		blocked.Store(false)
		r.Eventually(func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(delivered) == 2 && len(relayed) == 2
		}, 2*time.Second, 5*time.Millisecond)

		mu.Lock()
		r.Len(delivered[1], 1)
		r.Len(relayed[1], 1)
		r.True(proto.Equal(framePB, delivered[1][0]))
		r.True(proto.Equal(framePB, relayed[1][0]))
		mu.Unlock()
	})
}

func TestFrameTxGossipRetry_PermanentRejectionsNeverEnqueued(t *testing.T) {
	t.Run("permanent and static policy validation outcomes are never queued", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"invalid prefix", action.ErrInvalidAct},
			{"expired", action.ErrFrameTxExpired},
			{"nonce too low", action.ErrNonceTooLow},
			{"nonce too high", action.ErrNonceTooHigh},
			{"underpriced", action.ErrUnderpriced},
			{"blacklisted address", action.ErrAddress},
			{"insufficient funds", action.ErrInsufficientFunds},
			{"gas limit", action.ErrGasLimit},
			{"pool nonce too high", fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrNonceTooHigh)},
			{"pool nonce too low", fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrNonceTooLow)},
			{"pool underpriced min fee", fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrUnderpriced)},
			{"pool blacklisted address", fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrAddress)},
			{"pool insufficient funds", fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrInsufficientFunds)},
			{"pool invalid act", fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrInvalidAct)},
			{"already seen", chainservice.ErrFrameTxAlreadySeen},
			{"existed in pool", action.ErrExistedInPool},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := require.New(t)
				var calls atomic.Int32
				v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
				v.retryBackoffs = fastTestRetryBackoffs
				v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
					calls.Add(1)
					return 30_000, tc.err
				}

				pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x81), 0)
				r.True(v.shouldIgnoreWithPublisher("pub", "relay", pb))
				v.retryMu.Lock()
				r.Empty(v.retryByHash, "non-retryable outcome must not enqueue")
				v.retryMu.Unlock()
				r.Equal(int32(1), calls.Load())
			})
		}
	})

	t.Run("high nonce transactions leave retry queue empty for transient retries", func(t *testing.T) {
		r := require.New(t)
		var transientBlocked atomic.Bool
		transientBlocked.Store(true)

		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = fastTestRetryBackoffs
		v.checkNonceWindow = func(_ address.Address, nonce uint64) error {
			if nonce >= 1000 {
				return action.ErrNonceTooHigh
			}
			return nil
		}
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
			if transientBlocked.Load() {
				return 30_000, action.ErrFrameTxStateChanged
			}
			return 30_000, nil
		}

		var delivered, relayed atomic.Int32
		v.deliverLocal = func(_ string, _ *iotextypes.Actions) { delivered.Add(1) }
		v.relaySubset = func(_ *iotextypes.Actions) { relayed.Add(1) }

		v.start(context.Background())
		defer v.stop()

		// 16 peers x 16 high-nonce transactions (256 total = full retry queue capacity)
		// must leave 0 entries in the retry queue.
		for p := 0; p < 16; p++ {
			peerName := fmt.Sprintf("high-nonce-peer-%02d", p)
			for i := 0; i < 16; i++ {
				pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x88), uint64(1000+p*100+i))
				r.True(v.shouldIgnoreWithPublisher("pub-hn", peerName, pb))
			}
		}
		v.retryMu.Lock()
		r.Empty(v.retryByHash, "ErrNonceTooHigh must not occupy retry queue slots")
		r.Empty(v.retryPerPeer)
		v.retryMu.Unlock()

		// 5 transient-refusal transactions still enqueue and recover 5/5.
		for i := 0; i < 5; i++ {
			pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x89), uint64(i))
			r.True(v.shouldIgnoreWithPublisher("pub-ok", fmt.Sprintf("clean-relay-%d", i), pb))
		}
		transientBlocked.Store(false)
		r.Eventually(func() bool {
			return delivered.Load() == 5 && relayed.Load() == 5
		}, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("duplicate in-flight and recent failing peer refusals are not queued", func(t *testing.T) {
		r := require.New(t)
		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = fastTestRetryBackoffs
		v.globalGasLimiter = newGasBucket(0, 100_000, false, time.Now)
		v.checkNonceWindow = func(_ address.Address, _ uint64) error { return action.ErrNonceTooHigh }

		// 1. Duplicate in-flight hash must not enqueue.
		pbDup := makeGossipFrameTxPB(t, 1, freshGossipSender(0x82), 0)
		selpDup, err := v.deserializer.ActionToSealedEnvelope(pbDup)
		r.NoError(err)
		hDup, err := selpDup.Hash()
		r.NoError(err)
		v.checkedMu.Lock()
		v.inFlight[hDup] = true
		v.checkedMu.Unlock()
		r.True(v.shouldIgnoreWithPublisher("pub", "clean-peer", pbDup))
		v.retryMu.Lock()
		r.Empty(v.retryByHash)
		v.retryMu.Unlock()
		v.checkedMu.Lock()
		delete(v.inFlight, hDup)
		v.checkedMu.Unlock()

		// 2. Recent failing peer hitting nonce-window, gas-bucket, worker saturation, or timeout must not enqueue.
		v.recordPrefixFailure("bad-peer")
		r.True(v.shouldIgnoreWithPublisher("pub", "bad-peer", makeGossipFrameTxPB(t, 1, freshGossipSender(0x83), 0)))
		v.checkNonceWindow = nil
		r.True(v.shouldIgnoreWithPublisher("pub", "bad-peer", makeGossipFrameTxPB(t, 1, freshGossipSender(0x84), 0)))
		v.checkedMu.Lock()
		for i := byte(0); i < _frameTxGossipMaxConcurrentChecks; i++ {
			v.inFlight[hash.Hash256{0xdd, i}] = true
		}
		v.checkedMu.Unlock()
		r.True(v.shouldIgnoreWithPublisher("pub", "bad-peer", makeGossipFrameTxPB(t, 1, freshGossipSender(0x85), 0)))
		v.checkedMu.Lock()
		for i := byte(0); i < _frameTxGossipMaxConcurrentChecks; i++ {
			delete(v.inFlight, hash.Hash256{0xdd, i})
		}
		v.checkedMu.Unlock()
		v.globalGasLimiter = newGasBucket(_frameTxGossipGlobalGasRate, _frameTxGossipGlobalGasBurst, true, time.Now)
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
			return 30_000, action.ErrFrameTxAdmissionTimeout
		}
		r.True(v.shouldIgnoreWithPublisher("pub", "bad-peer", makeGossipFrameTxPB(t, 1, freshGossipSender(0x8a), 0)))

		v.retryMu.Lock()
		r.Empty(v.retryByHash, "recent failing peer must not populate retry queue")
		v.retryMu.Unlock()
	})

	t.Run("bounded retry attempts stop after schedule exhausted", func(t *testing.T) {
		r := require.New(t)
		var calls atomic.Int32
		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = []time.Duration{
			5 * time.Millisecond,
			5 * time.Millisecond,
			5 * time.Millisecond,
			5 * time.Millisecond,
		}
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
			calls.Add(1)
			return 25_000, action.ErrFrameTxStateChanged
		}
		var delivered atomic.Int32
		v.deliverLocal = func(_ string, _ *iotextypes.Actions) { delivered.Add(1) }

		v.start(context.Background())
		defer v.stop()

		pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x86), 0)
		r.True(v.shouldIgnoreWithPublisher("pub", "relay", pb))

		r.Eventually(func() bool {
			v.retryMu.Lock()
			defer v.retryMu.Unlock()
			return len(v.retryByHash) == 0 && calls.Load() == 5
		}, 2*time.Second, 5*time.Millisecond)
		// Allow one extra tick to ensure no further attempts occur.
		time.Sleep(30 * time.Millisecond)
		r.Equal(int32(5), calls.Load(), "1 initial attempt + 4 retries")
		r.Zero(delivered.Load())
	})

	t.Run("OnAdded cancels pending retry before execution", func(t *testing.T) {
		r := require.New(t)
		var calls atomic.Int32
		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = []time.Duration{200 * time.Millisecond}
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
			calls.Add(1)
			return 25_000, action.ErrFrameTxStateChanged
		}

		v.start(context.Background())
		defer v.stop()

		pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x87), 0)
		r.True(v.shouldIgnoreWithPublisher("pub", "relay", pb))
		v.retryMu.Lock()
		r.Len(v.retryByHash, 1)
		v.retryMu.Unlock()

		selp, err := v.deserializer.ActionToSealedEnvelope(pb)
		r.NoError(err)
		v.OnAdded(context.Background(), selp)

		v.retryMu.Lock()
		r.Empty(v.retryByHash)
		r.Empty(v.retryPerPeer)
		v.retryMu.Unlock()
		r.Equal(int32(1), calls.Load())
	})
}

func TestFrameTxGossipRetry_CapsAndCleanStop(t *testing.T) {
	r := require.New(t)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.retryBackoffs = []time.Duration{time.Hour}
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		return 25_000, action.ErrFrameTxStateChanged
	}

	// Deduplication by txHash across multiple peers.
	dupPB := makeGossipFrameTxPB(t, 1, freshGossipSender(0x90), 0)
	r.True(v.shouldIgnoreWithPublisher("pub-1", "peer-dup-a", dupPB))
	r.True(v.shouldIgnoreWithPublisher("pub-2", "peer-dup-b", dupPB))
	v.retryMu.Lock()
	r.Len(v.retryByHash, 1)
	r.Equal(1, v.retryPerPeer["peer-dup-a"])
	r.Equal(0, v.retryPerPeer["peer-dup-b"])
	v.retryMu.Unlock()

	// Per-peer cap bounds a single flooding peer without filling the global queue.
	for i := 0; i < _frameTxGossipRetryMaxPerPeer+20; i++ {
		pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x91), uint64(i))
		r.True(v.shouldIgnoreWithPublisher("pub-flood", "flood-peer", pb))
	}
	v.retryMu.Lock()
	r.Equal(_frameTxGossipRetryMaxPerPeer, v.retryPerPeer["flood-peer"])
	r.Equal(1+_frameTxGossipRetryMaxPerPeer, len(v.retryByHash))
	v.retryMu.Unlock()

	// Global cap bounds memory across many peers.
	for p := 0; p < 30; p++ {
		peerName := fmt.Sprintf("peer-cap-%02d", p)
		for i := 0; i < _frameTxGossipRetryMaxPerPeer; i++ {
			pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x92), uint64(p*100+i))
			r.True(v.shouldIgnoreWithPublisher("pub-many", peerName, pb))
		}
	}
	v.retryMu.Lock()
	r.Equal(_frameTxGossipRetryMaxEntries, len(v.retryByHash))
	v.retryMu.Unlock()

	// Start and stop worker cleanly and idempotently.
	v.start(context.Background())
	v.start(context.Background()) // idempotent second start
	v.stop()
	v.stop() // idempotent second stop
}

func TestFrameTxGossipRetry_SlotReservedWhileInProgress(t *testing.T) {
	r := require.New(t)
	targetSender := freshGossipSender(0x95)
	targetPB := makeGossipFrameTxPB(t, 1, targetSender, 0)

	var (
		targetCalls   atomic.Int32
		allowTarget   atomic.Bool
		retryStarted  = make(chan struct{})
		releaseRetry  = make(chan struct{})
		startedClosed sync.Once
	)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.retryBackoffs = []time.Duration{
		15 * time.Millisecond,
		15 * time.Millisecond,
		30 * time.Millisecond,
		60 * time.Millisecond,
	}
	v.validateWithGas = func(selp *action.SealedEnvelope) (uint64, error) {
		if selp.Nonce() == 0 {
			call := targetCalls.Add(1)
			if call == 2 {
				startedClosed.Do(func() { close(retryStarted) })
				<-releaseRetry
			}
			if !allowTarget.Load() {
				return 25_000, action.ErrFrameTxStateChanged
			}
			return 25_000, nil
		}
		return 25_000, action.ErrFrameTxStateChanged
	}

	var delivered, relayed atomic.Int32
	v.deliverLocal = func(_ string, _ *iotextypes.Actions) { delivered.Add(1) }
	v.relaySubset = func(_ *iotextypes.Actions) { relayed.Add(1) }

	v.start(context.Background())
	defer v.stop()

	// Enqueue the target FrameTx.
	r.True(v.shouldIgnoreWithPublisher("pub-target", "target-peer", targetPB))
	selp, err := v.deserializer.ActionToSealedEnvelope(targetPB)
	r.NoError(err)
	targetHash, err := selp.Hash()
	r.NoError(err)

	// Wait until the retry worker is actively checking the target entry.
	select {
	case <-retryStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("retry check did not start")
	}

	// While the check is in progress, the entry remains reserved in retryByHash.
	v.retryMu.Lock()
	entry, ok := v.retryByHash[targetHash]
	r.True(ok, "in-progress entry must stay reserved in retryByHash")
	r.True(entry.inProgress)
	r.Equal(1, v.retryPerPeer["target-peer"])
	v.retryMu.Unlock()

	// Saturate all remaining global retry slots from other peers while target is in progress.
	for p := 0; p < 20; p++ {
		peerName := fmt.Sprintf("fill-peer-%02d", p)
		for i := 0; i < _frameTxGossipRetryMaxPerPeer; i++ {
			otherPB := makeGossipFrameTxPB(t, 1, freshGossipSender(0x96), uint64(1+p*100+i))
			r.True(v.shouldIgnoreWithPublisher("pub-other", peerName, otherPB))
		}
	}
	v.retryMu.Lock()
	r.Equal(_frameTxGossipRetryMaxEntries, len(v.retryByHash))
	_, stillReserved := v.retryByHash[targetHash]
	r.True(stillReserved, "concurrent entries must not displace the in-progress slot")
	v.retryMu.Unlock()

	// Complete the in-progress retry with another transient refusal so it must reschedule in place.
	close(releaseRetry)
	r.Eventually(func() bool {
		v.retryMu.Lock()
		defer v.retryMu.Unlock()
		cur, exists := v.retryByHash[targetHash]
		return exists && !cur.inProgress && cur.attempts >= 1
	}, 2*time.Second, 5*time.Millisecond, "in-progress entry must reschedule without losing its slot")

	// Clear the transient refusal: the preserved slot must validate, deliver, and relay.
	allowTarget.Store(true)
	r.Eventually(func() bool {
		return delivered.Load() == 1 && relayed.Load() == 1
	}, 2*time.Second, 5*time.Millisecond)
}

func TestFrameTxGossipRetry_AlternatePeerFallbackOnGasQuota(t *testing.T) {
	t.Run("fallback when primary peer gas quota stays exhausted", func(t *testing.T) {
		r := require.New(t)
		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = fastTestRetryBackoffs

		// Exhaust peer-a's gas bucket permanently (0 tokens, 0 rate) while peer-b has full quota.
		v.peerGasMu.Lock()
		v.peerGasLimiters.Add("peer-a", newGasBucket(0, _frameTxGossipPeerGasBurst, false, v.now))
		v.peerGasMu.Unlock()

		var stateBlocked atomic.Bool
		stateBlocked.Store(true)
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
			if stateBlocked.Load() {
				return 30_000, action.ErrFrameTxStateChanged
			}
			return 30_000, nil
		}

		var delivered, relayed atomic.Int32
		v.deliverLocal = func(_ string, _ *iotextypes.Actions) { delivered.Add(1) }
		v.relaySubset = func(_ *iotextypes.Actions) { relayed.Add(1) }

		pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x97), 0)
		selp, err := v.deserializer.ActionToSealedEnvelope(pb)
		r.NoError(err)
		txHash, err := selp.Hash()
		r.NoError(err)

		// Peer A relays first and enters the retry queue due to its exhausted gas quota.
		r.True(v.shouldIgnoreWithPublisher("pub-origin", "peer-a", pb))
		// Peer B, Peer C, and Peer D also relay the same tx while transiently blocked;
		// up to _frameTxGossipRetryMaxAltPeers distinct alternates are recorded without extra slots.
		r.True(v.shouldIgnoreWithPublisher("pub-origin", "peer-b", pb))
		r.True(v.shouldIgnoreWithPublisher("pub-origin", "peer-b", pb)) // duplicate ignored
		r.True(v.shouldIgnoreWithPublisher("pub-origin", "peer-c", pb))
		r.True(v.shouldIgnoreWithPublisher("pub-origin", "peer-d", pb)) // past alt peer cap

		v.retryMu.Lock()
		r.Len(v.retryByHash, 1)
		r.Equal(1, v.retryPerPeer["peer-a"])
		r.Equal(0, v.retryPerPeer["peer-b"])
		entry := v.retryByHash[txHash]
		r.NotNil(entry)
		r.Equal([]string{"peer-b", "peer-c"}, entry.altPeers)
		v.retryMu.Unlock()

		// Clear transient validation refusal while peer-a still has 0 gas quota.
		// Start retry worker: peer-a hits gas quota, worker immediately falls back to peer-b and succeeds.
		stateBlocked.Store(false)
		v.start(context.Background())
		defer v.stop()

		r.Eventually(func() bool {
			return delivered.Load() == 1 && relayed.Load() == 1
		}, 2*time.Second, 5*time.Millisecond)

		v.retryMu.Lock()
		r.Empty(v.retryByHash)
		r.Empty(v.retryPerPeer)
		v.retryMu.Unlock()
	})

	t.Run("records alternate peer arriving while retry is in progress", func(t *testing.T) {
		r := require.New(t)
		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.retryBackoffs = fastTestRetryBackoffs

		var (
			calls         atomic.Int32
			inCheck       = make(chan struct{})
			releaseCheck  = make(chan struct{})
			inCheckClosed sync.Once
		)
		v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
			switch calls.Add(1) {
			case 1:
				return 30_000, action.ErrFrameTxStateChanged
			case 2:
				inCheckClosed.Do(func() { close(inCheck) })
				<-releaseCheck
				return 30_000, action.ErrFrameTxStateChanged
			default:
				return 30_000, nil
			}
		}

		var delivered, relayed atomic.Int32
		v.deliverLocal = func(_ string, _ *iotextypes.Actions) { delivered.Add(1) }
		v.relaySubset = func(_ *iotextypes.Actions) { relayed.Add(1) }

		v.start(context.Background())
		defer v.stop()

		pb := makeGossipFrameTxPB(t, 1, freshGossipSender(0x98), 0)
		selp, err := v.deserializer.ActionToSealedEnvelope(pb)
		r.NoError(err)
		txHash, err := selp.Hash()
		r.NoError(err)

		r.True(v.shouldIgnoreWithPublisher("pub-inprog", "peer-a", pb))

		select {
		case <-inCheck:
		case <-time.After(2 * time.Second):
			t.Fatal("in-progress check did not start")
		}

		// Peer B relays the same tx while Peer A's retry is in progress (inFlight busy).
		r.True(v.shouldIgnoreWithPublisher("pub-inprog", "peer-b", pb))

		v.retryMu.Lock()
		entry := v.retryByHash[txHash]
		r.NotNil(entry)
		r.Equal([]string{"peer-b"}, entry.altPeers)
		v.retryMu.Unlock()

		// Exhaust peer-a's gas quota before releasing the in-progress check so only peer-b can succeed.
		v.peerGasMu.Lock()
		v.peerGasLimiters.Add("peer-a", newGasBucket(0, _frameTxGossipPeerGasBurst, false, v.now))
		v.peerGasMu.Unlock()
		close(releaseCheck)

		r.Eventually(func() bool {
			return delivered.Load() == 1 && relayed.Load() == 1
		}, 2*time.Second, 5*time.Millisecond)
	})
}

// TestFrameTxGossipRetry_MultiNodeGossipSubFreshSeqno verifies across real
// libp2p GossipSub p2p.Agent hosts that after an initial ValidationIgnore on a
// transient local refusal, the deferred retry worker's relaySubset outbound
// broadcast stamps a fresh GossipSub message ID so downstream peers accept and
// deliver the FrameTx.
func TestFrameTxGossipRetry_MultiNodeGossipSubFreshSeqno(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()

	const (
		chainID      = uint32(1)
		evmNetworkID = uint32(4689)
	)
	genesisHash := hash.Hash256b([]byte("frametx-gossip-retry-multinode-test"))

	type gossipNode struct {
		agent          p2p.Agent
		validator      *frameTxGossipValidator
		blockFrameTx   atomic.Bool
		refusedFrameTx atomic.Int32
		mu             sync.Mutex
		delivered      []*iotextypes.Action
		transfersSeen  atomic.Int32
	}

	makeNode := func(bootstraps []string, masterKey string) *gossipNode {
		n := &gossipNode{}
		n.validator = newFrameTxGossipValidator(chainID, evmNetworkID, func(*action.SealedEnvelope) error { return nil })
		n.validator.retryBackoffs = []time.Duration{
			25 * time.Millisecond,
			50 * time.Millisecond,
			100 * time.Millisecond,
			200 * time.Millisecond,
		}
		n.validator.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
			if n.blockFrameTx.Load() {
				n.refusedFrameTx.Add(1)
				return 30_000, action.ErrFrameTxStateChanged
			}
			return 30_000, nil
		}
		recordDelivery := func(acts []*iotextypes.Action) {
			for _, act := range acts {
				if act.GetEncoding() == iotextypes.Encoding_TX_CONTAINER {
					n.mu.Lock()
					n.delivered = append(n.delivered, act)
					n.mu.Unlock()
					if selp, err := n.validator.deserializer.ActionToSealedEnvelope(act); err == nil {
						n.validator.OnAdded(context.Background(), selp)
					}
				} else {
					n.transfersSeen.Add(1)
				}
			}
		}
		n.validator.deliverLocal = func(_ string, batch *iotextypes.Actions) {
			recordDelivery(batch.GetActions())
		}
		n.validator.relaySubset = func(batch *iotextypes.Actions) {
			if len(batch.GetActions()) == 0 || n.agent == nil {
				return
			}
			go func() {
				_ = n.agent.BroadcastOutbound(context.Background(), batch)
			}()
		}

		validateInbound := func(publisher, forwardingPeer string, msg proto.Message) (bool, error) {
			if n.validator.shouldIgnoreWithPublisher(publisher, forwardingPeer, msg) {
				return true, nil
			}
			return false, nil
		}
		handleBroadcast := func(_ context.Context, _ uint32, _ string, msg proto.Message) {
			switch pb := msg.(type) {
			case *iotextypes.Action:
				recordDelivery([]*iotextypes.Action{pb})
			case *iotextypes.Actions:
				filtered := n.validator.filterDeliveredBatch(pb)
				recordDelivery(filtered.GetActions())
			}
		}

		n.agent = p2p.NewAgent(
			p2p.Config{
				Host:              "127.0.0.1",
				Port:              testutil.RandomPort(),
				BootstrapNodes:    bootstraps,
				ReconnectInterval: 150 * time.Second,
				MaxPeers:          10,
				MaxMessageSize:    p2p.DefaultConfig.MaxMessageSize,
				RpcMsgCacheSize:   1024,
				RpcDedupCacheSize: 4096,
				MasterKey:         masterKey,
			},
			chainID,
			genesisHash,
			func(msg proto.Message) (bool, error) { return validateInbound("", "", msg) },
			handleBroadcast,
			func(context.Context, uint32, peer.AddrInfo, proto.Message) {},
			p2p.WithForwardingPeerBroadcastValidator(validateInbound),
		)
		return n
	}

	// Build a 3-node GossipSub mesh where A connects to both B and C, and C also
	// connects to B: both B and C observe A's original broadcast and return
	// ValidationIgnore. Only B runs the deferred retry worker, so C can only
	// receive the FrameTx if B's relaySubset stamps a fresh GossipSub message ID.
	nodeB := makeNode(nil, "retry-test-node-b")
	r.NoError(nodeB.agent.Start(ctx))
	defer func() { _ = nodeB.agent.Stop(ctx) }()
	nodeB.validator.start(ctx)
	defer nodeB.validator.stop()

	bAddrs, err := nodeB.agent.Self()
	r.NoError(err)
	r.NotEmpty(bAddrs)
	bAddr := bAddrs[0].String()

	nodeC := makeNode([]string{bAddr}, "retry-test-node-c")
	r.NoError(nodeC.agent.Start(ctx))
	defer func() { _ = nodeC.agent.Stop(ctx) }()
	// Intentionally do not start nodeC's retry worker so delivery to nodeC must
	// arrive via nodeB's fresh outbound GossipSub relay.

	cAddrs, err := nodeC.agent.Self()
	r.NoError(err)
	r.NotEmpty(cAddrs)
	cAddr := cAddrs[0].String()

	nodeA := makeNode([]string{bAddr, cAddr}, "retry-test-node-a")
	r.NoError(nodeA.agent.Start(ctx))
	defer func() { _ = nodeA.agent.Stop(ctx) }()

	// Wait until GossipSub topic mesh between A, B, and C is grafted by sending a
	// lightweight ordinary transfer probe until both B and C observe it.
	var probeNonce uint64 = 1
	r.Eventually(func() bool {
		tsf, err := action.SignedTransfer(
			identityset.Address(2).String(),
			identityset.PrivateKey(1),
			probeNonce,
			big.NewInt(1),
			nil,
			10_000,
			big.NewInt(1),
		)
		if err != nil {
			return false
		}
		probeNonce++
		_ = nodeA.agent.BroadcastOutbound(ctx, tsf.Proto())
		return nodeC.transfersSeen.Load() > 0 && nodeB.transfersSeen.Load() > 0
	}, 15*time.Second, 200*time.Millisecond, "GossipSub mesh did not propagate probe transfer")

	// Simulate a simultaneous transient refusal on both B and C when A publishes a FrameTx.
	nodeB.blockFrameTx.Store(true)
	nodeC.blockFrameTx.Store(true)

	framePB := makeGossipFrameTxPB(t, chainID, common.HexToAddress("0x000000000000000000000000000000000000f001"), 7)
	r.NoError(nodeA.agent.BroadcastOutbound(ctx, framePB))

	// Wait until BOTH B and C have observed and returned ValidationIgnore for A's original broadcast.
	r.Eventually(func() bool {
		return nodeB.refusedFrameTx.Load() >= 1 && nodeC.refusedFrameTx.Load() >= 1
	}, 5*time.Second, 10*time.Millisecond, "nodeB and nodeC did not both observe initial FrameTx refusal")

	nodeB.mu.Lock()
	r.Empty(nodeB.delivered, "nodeB must not deliver FrameTx while refused")
	nodeB.mu.Unlock()
	nodeC.mu.Lock()
	r.Empty(nodeC.delivered, "nodeC must not deliver FrameTx while refused")
	nodeC.mu.Unlock()

	// Clear transient refusal: nodeB's retry worker must deliver locally AND
	// publish a fresh outbound GossipSub message accepted by downstream nodeC.
	nodeB.blockFrameTx.Store(false)
	nodeC.blockFrameTx.Store(false)

	r.Eventually(func() bool {
		nodeB.mu.Lock()
		bCount := len(nodeB.delivered)
		nodeB.mu.Unlock()
		nodeC.mu.Lock()
		cCount := len(nodeC.delivered)
		nodeC.mu.Unlock()
		return bCount >= 1 && cCount >= 1
	}, 5*time.Second, 20*time.Millisecond, "deferred retry did not deliver and relay FrameTx across GossipSub")

	nodeB.mu.Lock()
	r.True(proto.Equal(framePB, nodeB.delivered[0]))
	nodeB.mu.Unlock()
	nodeC.mu.Lock()
	r.True(proto.Equal(framePB, nodeC.delivered[0]))
	nodeC.mu.Unlock()
}
