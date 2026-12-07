// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func newGasAccountingPool(t *testing.T, cfg Config) (*actPool, context.Context) {
	ctrl := gomock.NewController(t)
	r := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(acct interface{}, opts ...protocol.StateOption) (uint64, error) {
		a := acct.(*state.Account)
		r.NoError(a.AddBalance(new(big.Int).Lsh(big.NewInt(1), 100)))
		return 0, nil
	}).AnyTimes()
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	Ap, err := NewActPool(genesis.TestDefault(), sf, cfg)
	r.NoError(err)
	ap := Ap.(*actPool)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })
	return ap, genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
}

// A TX_CONTAINER is counted by its calldata at admission and by its native
// payload once unfolded. Unfolding the pooled object in place (as the mint
// and API paths used to do) must not leave gas behind after removal.
func TestActPool_GasSizeAfterInPlaceUnfold(t *testing.T) {
	r := require.New(t)
	ap, ctx := newGasAccountingPool(t, getActPoolCfg())

	container, _ := buildFoldedAndUnfoldedDeposit(t)
	foldedGas, err := container.IntrinsicGas()
	r.NoError(err)
	r.NoError(ap.Add(ctx, container))
	r.Equal(foldedGas, ap.GetGasSize())

	h, err := container.Hash()
	r.NoError(err)
	pooled, err := ap.GetActionByHash(h)
	r.NoError(err)
	to := common.BytesToAddress(address.StakingProtocolAddrHash[:])
	checker := func(_ context.Context, dst *common.Address) (bool, bool, bool, error) {
		return false, dst != nil && *dst == to, false, nil
	}
	r.NoError(pooled.Envelope.(action.TxContainer).Unfold(pooled, ctx, checker))
	unfoldedGas, err := pooled.IntrinsicGas()
	r.NoError(err)
	r.NotEqual(foldedGas, unfoldedGas, "test needs a container whose gas changes on unfold")

	ap.DeleteAction(pooled.SenderAddress())
	r.Zero(ap.GetSize())
	r.Zero(ap.GetGasSize())
}

// A gas counter that disagrees with the pool content must not turn one Add
// into draining the whole pool.
func TestActPool_SkewedGasCounterDoesNotDrainPool(t *testing.T) {
	r := require.New(t)
	const n = 5
	cfg := getActPoolCfg()
	cfg.MaxGasLimitPerPool = 100 * 10000
	ap, ctx := newGasAccountingPool(t, cfg)

	for i := 0; i < n; i++ {
		tsf, err := action.SignedTransfer(_addr1, identityset.PrivateKey(i), 1, big.NewInt(1), nil, 100000, big.NewInt(int64(10+i)))
		r.NoError(err)
		r.NoError(ap.Add(ctx, tsf))
	}
	r.EqualValues(n, ap.GetSize())

	// Simulate drift: the counter claims more gas than the pool can hold.
	atomic.AddUint64(&ap.gasInPool, ap.GetGasCapacity())

	fresh, err := action.SignedTransfer(_addr1, identityset.PrivateKey(n), 1, big.NewInt(1), nil, 100000, big.NewInt(1000))
	r.NoError(err)
	r.NoError(ap.Add(ctx, fresh))
	h, err := fresh.Hash()
	r.NoError(err)
	_, err = ap.GetActionByHash(h)
	r.NoError(err, "the new action must stay in the pool")
	// at most the room taken by the new action is made
	r.EqualValues(n, ap.GetSize())
}

// Concurrent Add, eviction and removal keep the gas counter equal to the sum
// of the gas of the actions held in the queues.
func TestActPool_GasSizeConsistentUnderConcurrency(t *testing.T) {
	r := require.New(t)
	const (
		senders  = 8
		perSendr = 8
	)
	cfg := getActPoolCfg()
	cfg.MaxNumActsPerPool = senders * perSendr / 2
	ap, ctx := newGasAccountingPool(t, cfg)

	var wg sync.WaitGroup
	for s := 0; s < senders; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			for n := uint64(1); n <= perSendr; n++ {
				tsf, err := action.SignedTransfer(_addr1, identityset.PrivateKey(s), n, big.NewInt(1), []byte{byte(s)}, 100000, big.NewInt(int64(1+s)))
				if err != nil {
					panic(err)
				}
				_ = ap.Add(ctx, tsf)
			}
		}(s)
	}
	// Reset and PendingActionMap run from one goroutine: they are not safe
	// to run concurrently with each other (accountPool.Range re-heapifies
	// under the worker read lock), which is outside this test.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for s := 0; s < senders; s += 3 {
			ap.DeleteAction(identityset.Address(s))
			ap.Reset()
			_ = ap.PendingActionMap()
		}
	}()
	wg.Wait()

	requirePoolConsistent(t, ap)
	r.LessOrEqual(ap.GetSize(), ap.GetCapacity())
}

// requirePoolConsistent checks that the queues, allActions, gasByHash and
// gasInPool describe the same set of actions.
func requirePoolConsistent(t *testing.T, ap *actPool) {
	t.Helper()
	r := require.New(t)
	var (
		cnt uint64
		gas uint64
	)
	// same lock order as the pool: worker locks, then gasMu
	for _, w := range ap.worker {
		w.mu.RLock()
		defer w.mu.RUnlock()
	}
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	for _, w := range ap.worker {
		for _, item := range w.accountActs.accounts {
			for _, act := range item.actQueue.AllActs() {
				h, err := act.Hash()
				r.NoError(err)
				g, err := act.IntrinsicGas()
				r.NoError(err)
				recorded, ok := ap.gasByHash[h]
				r.True(ok, "queued action %x has no gas record", h)
				r.Equal(g, recorded)
				indexed, ok := ap.allActions.Get(h)
				r.True(ok, "queued action %x is not indexed", h)
				r.Same(act, indexed)
				cnt++
				gas += g
			}
		}
	}
	r.EqualValues(cnt, len(ap.gasByHash))
	r.EqualValues(cnt, ap.allActions.Count())
	r.Equal(gas, atomic.LoadUint64(&ap.gasInPool))
}

// An eviction takes its victim out of the queue under the worker locks and
// untracks it after releasing them. A resubmitted copy of the victim must not
// slip into the queue in between and then lose its records to the stale
// removal.
func TestActPool_StaleEvictionDoesNotDropResubmittedAction(t *testing.T) {
	r := require.New(t)
	ap, ctx := newGasAccountingPool(t, getActPoolCfg())
	act, err := action.SignedTransfer(_addr1, identityset.PrivateKey(1), 1, big.NewInt(1), nil, 100000, big.NewInt(1))
	r.NoError(err)
	r.NoError(ap.Add(ctx, act))

	victim := ap.popLowestPriorityAcrossWorkers()
	r.Same(act, victim)
	// a duplicate that passed the early dedup reaches the sender's worker
	dup := *act
	w := ap.worker[ap.allocatedWorker(act.SenderAddress())]
	r.ErrorIs(w.Handle(workerJob{ctx: ap.context(ctx), act: &dup}), action.ErrExistedInPool)
	_, tracked := ap.removeInvalidAct(victim)
	r.True(tracked)

	queued, _ := w.AllActions(act.SenderAddress())
	r.Empty(queued)
	r.Zero(ap.GetSize())
	r.Zero(ap.GetGasSize())
	requirePoolConsistent(t, ap)

	// once the removal has finished, the action can be added again
	r.NoError(ap.Add(ctx, &dup))
	r.EqualValues(1, ap.GetSize())
	requirePoolConsistent(t, ap)
}

// Duplicate submissions of one action race with evictions that pick it as the
// victim; the records must end up matching the queues.
func TestActPool_DuplicateAddsRaceEviction(t *testing.T) {
	r := require.New(t)
	cfg := getActPoolCfg()
	cfg.MaxNumActsPerPool = 4
	ap, ctx := newGasAccountingPool(t, cfg)

	// the lowest fee, so it is always the eviction victim
	victim, err := action.SignedTransfer(_addr1, identityset.PrivateKey(1), 1, big.NewInt(1), nil, 100000, big.NewInt(1))
	r.NoError(err)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				dup := *victim
				_ = ap.Add(ctx, &dup)
			}
		}()
	}
	for s := 2; s < 6; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			for n := uint64(1); n <= 10; n++ {
				tsf, err := action.SignedTransfer(_addr1, identityset.PrivateKey(s), n, big.NewInt(1), nil, 100000, big.NewInt(int64(100+n)))
				if err != nil {
					panic(err)
				}
				_ = ap.Add(ctx, tsf)
			}
		}(s)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			if act := ap.popLowestPriorityAcrossWorkers(); act != nil {
				ap.removeInvalidAct(act)
			}
		}
	}()
	wg.Wait()

	requirePoolConsistent(t, ap)
	r.LessOrEqual(ap.GetSize(), ap.GetCapacity())
}
