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
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func budgetTx(t *testing.T, sender int, nonce uint64, blobs int, fee uint64) *action.SealedEnvelope {
	t.Helper()
	if blobs == 0 {
		act, err := action.SignedTransfer(_addr2, identityset.PrivateKey(sender), nonce,
			big.NewInt(1), nil, 100000, new(big.Int).SetUint64(fee))
		require.NoError(t, err)
		return act
	}
	hashes := make([]common.Hash, blobs)
	for i := range hashes {
		hashes[i][0] = 1
		hashes[i][1] = byte(i)
	}
	tx := action.NewBlobTx(0, nonce, 100000, new(big.Int).SetUint64(fee), new(big.Int).SetUint64(fee), nil,
		action.NewBlobTxData(uint256.NewInt(fee), hashes, nil))
	act, err := action.Sign(action.NewEnvelope(tx, action.NewTransfer(big.NewInt(1), _addr2, nil)),
		identityset.PrivateKey(sender))
	require.NoError(t, err)
	return act
}

func budgetPool(t *testing.T, cap uint64) (*actPool, *atomic.Uint64) {
	t.Helper()
	confirmed := new(atomic.Uint64)
	confirmed.Store(1)
	sf := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(a interface{}, _ ...protocol.StateOption) (uint64, error) {
		acct := a.(*state.Account)
		require.NoError(t, acct.AddBalance(big.NewInt(maxBalance)))
		require.NoError(t, acct.SetPendingNonce(confirmed.Load()))
		return 0, nil
	}).AnyTimes()
	cfg := getActPoolCfg()
	cfg.BlackList = nil
	cfg.MaxNumActsPerPool = 1000
	cfg.MaxGasLimitPerPool = 100000000
	cfg.MaxNumBlobsPerPool = cap
	pool, err := NewActPool(genesis.TestDefault(), sf, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Stop(context.Background())) })
	return pool.(*actPool), confirmed
}

func checkBlobBudget(t *testing.T, ap *actPool, want uint64) {
	t.Helper()
	v := ap.blobValidator
	v.mutex.RLock()
	defer v.mutex.RUnlock()
	require.Equal(t, want, v.totalBlobs)
	var sum uint64
	for _, nonces := range v.blobNoncesPerAcc {
		require.NotEmpty(t, nonces)
		for _, entry := range nonces {
			sum += entry.count
		}
	}
	require.Equal(t, want, sum)
	require.LessOrEqual(t, sum, ap.cfg.MaxNumBlobsPerPool)
}

func TestActPool_GlobalBlobBudget(t *testing.T) {
	ap, _ := budgetPool(t, 13)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		require.NoError(t, ap.Add(ctx, budgetTx(t, i, 1, 6, 1)))
	}
	require.ErrorIs(t, ap.Add(ctx, budgetTx(t, 2, 1, 6, 1)), action.ErrTxPoolOverflow)
	checkBlobBudget(t, ap, 12)
	require.NoError(t, ap.Add(ctx, budgetTx(t, 2, 1, 1, 1)))
	checkBlobBudget(t, ap, 13)
	// Ordinary transactions remain admissible at the blob cap.
	require.NoError(t, ap.Add(ctx, budgetTx(t, 3, 1, 0, 1)))
	ap.DeleteAction(identityset.Address(0))
	checkBlobBudget(t, ap, 7)
	require.NoError(t, ap.Add(ctx, budgetTx(t, 4, 1, 6, 1)))
	checkBlobBudget(t, ap, 13)
}

func TestActPool_GlobalBlobBudgetRestart(t *testing.T) {
	ctx := context.Background()
	cfg := StoreConfig{Datadir: t.TempDir()}
	encode := func(act *action.SealedEnvelope) ([]byte, error) {
		return proto.Marshal(act.Proto())
	}
	decode := func(data []byte) (*action.SealedEnvelope, error) {
		pb := new(iotextypes.Action)
		if err := proto.Unmarshal(data, pb); err != nil {
			return nil, err
		}
		return (&action.Deserializer{}).ActionToSealedEnvelope(pb)
	}
	acts := []*action.SealedEnvelope{
		budgetTx(t, 0, 1, 2, 1),
		budgetTx(t, 0, 2, 2, 1),
		budgetTx(t, 0, 3, 2, 1),
	}
	t.Run("persist", func(t *testing.T) {
		ap, _ := budgetPool(t, 6)
		require.NoError(t, WithStore(cfg, encode, decode)(ap))
		require.NoError(t, ap.Start(ctx))
		for _, act := range acts {
			require.NoError(t, ap.Add(ctx, act))
			hash, err := act.Hash()
			require.NoError(t, err)
			_, err = ap.store.Get(hash)
			require.NoError(t, err)
		}
		checkBlobBudget(t, ap, 6)
	}) // budgetPool cleanup stops the pool before the restart.
	t.Run("restart with lower cap", func(t *testing.T) {
		ap, _ := budgetPool(t, 2)
		require.NoError(t, WithStore(cfg, encode, decode)(ap))
		require.NoError(t, ap.Start(ctx))
		checkBlobBudget(t, ap, 2)
		require.EqualValues(t, 1, ap.GetSize())
		for i, act := range acts {
			hash, err := act.Hash()
			require.NoError(t, err)
			loaded, err := ap.GetActionByHash(hash)
			if i == 0 {
				require.NoError(t, err)
				loadedHash, err := loaded.Hash()
				require.NoError(t, err)
				require.Equal(t, hash, loadedHash)
			} else {
				require.ErrorIs(t, err, action.ErrNotFound)
				require.Nil(t, loaded)
			}
		}
	})
}

func TestActPool_GlobalBlobReplacement(t *testing.T) {
	ap, _ := budgetPool(t, 12)
	ctx := context.Background()
	require.NoError(t, ap.Add(ctx, budgetTx(t, 0, 1, 6, 1)))
	require.NoError(t, ap.Add(ctx, budgetTx(t, 1, 1, 6, 1)))
	require.NoError(t, ap.Add(ctx, budgetTx(t, 0, 1, 6, 2)))
	checkBlobBudget(t, ap, 12)
	require.NoError(t, ap.Add(ctx, budgetTx(t, 0, 1, 2, 4)))
	checkBlobBudget(t, ap, 8)
	require.NoError(t, ap.Add(ctx, budgetTx(t, 2, 1, 3, 1)))
	require.ErrorIs(t, ap.Add(ctx, budgetTx(t, 0, 1, 4, 8)), action.ErrTxPoolOverflow)
	checkBlobBudget(t, ap, 11)
	require.NoError(t, ap.Add(ctx, budgetTx(t, 0, 1, 3, 8)))
	checkBlobBudget(t, ap, 12)
	// Failed queue insertion must leave accounting intact.
	require.ErrorIs(t, ap.Add(ctx, budgetTx(t, 0, 1, 1, 9)), action.ErrReplaceUnderpriced)
	require.ErrorIs(t, ap.Add(ctx, budgetTx(t, 0, 1, 0, 16)), action.ErrReplaceUnderpriced)
	checkBlobBudget(t, ap, 12)
	ap.DeleteAction(identityset.Address(2))
	require.NoError(t, ap.Add(ctx, budgetTx(t, 2, 1, 0, 1)))
	require.NoError(t, ap.Add(ctx, budgetTx(t, 2, 1, 3, 2)))
	checkBlobBudget(t, ap, 12)
}

func TestActPool_GlobalBlobReset(t *testing.T) {
	ap, confirmed := budgetPool(t, 12)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		require.NoError(t, ap.Add(ctx, budgetTx(t, i, 1, 6, 1)))
	}
	ap.Reset()
	checkBlobBudget(t, ap, 12) // unconfirmed actions retain their budget
	confirmed.Store(2)
	ap.Reset()
	checkBlobBudget(t, ap, 0)
	require.Empty(t, ap.blobValidator.blobNoncesPerAcc)
	for i := 0; i < 2; i++ {
		require.NoError(t, ap.Add(ctx, budgetTx(t, i, 2, 6, 1)))
	}
	checkBlobBudget(t, ap, 12)
}

func TestActPool_GlobalBlobConcurrentWorkers(t *testing.T) {
	ap, _ := budgetPool(t, 25)
	ctx := ap.context(context.Background())
	// Bypass the advisory caller check: every job has already passed it.
	// Release distinct sender shards together at the actual admission point.
	acts := make([]*action.SealedEnvelope, 24)
	shards := make(map[int]struct{})
	for i := range acts {
		acts[i] = budgetTx(t, i, 1, 6, 1)
		shards[ap.allocatedWorker(acts[i].SenderAddress())] = struct{}{}
	}
	require.Greater(t, len(shards), 1)
	for round := 0; round < 10; round++ {
		start := make(chan struct{})
		errs := make(chan error, len(acts))
		var wg sync.WaitGroup
		for _, act := range acts {
			wg.Add(1)
			go func(act *action.SealedEnvelope) {
				defer wg.Done()
				<-start
				errs <- ap.enqueue(ctx, act)
			}(act)
		}
		close(start)
		wg.Wait()
		close(errs)
		accepted := 0
		for err := range errs {
			if err == nil {
				accepted++
			} else {
				require.ErrorIs(t, err, action.ErrTxPoolOverflow)
			}
		}
		require.Equal(t, 4, accepted)
		checkBlobBudget(t, ap, 24)
		for _, act := range acts {
			ap.DeleteAction(act.SenderAddress())
		}
		checkBlobBudget(t, ap, 0)
	}
}

func TestBlobValidator_ReplacementCallbacks(t *testing.T) {
	v := newBlobValidator(16, 12)
	ctx := context.Background()
	old := budgetTx(t, 0, 1, 6, 1)
	replacement := budgetTx(t, 0, 1, 3, 2)
	v.OnAdded(ctx, old)
	v.OnAdded(ctx, replacement)
	v.OnRemoved(old) // delayed removal must not erase the replacement
	require.EqualValues(t, 3, v.totalBlobs)
	plain := budgetTx(t, 0, 1, 0, 4)
	v.OnAdded(ctx, plain) // account even for callers allowing blob -> non-blob
	require.Zero(t, v.totalBlobs)
	require.Empty(t, v.blobNoncesPerAcc)
	v.OnRemoved(replacement)
	v.OnRemoved(plain)
	require.Zero(t, v.totalBlobs)
}

func TestActPool_GlobalBlobDefault(t *testing.T) {
	ap, _ := budgetPool(t, 0)
	require.EqualValues(t, 256, DefaultConfig.MaxNumBlobsPerPool)
	require.Equal(t, DefaultConfig.MaxNumBlobsPerPool, ap.cfg.MaxNumBlobsPerPool)
	require.Equal(t, ap.cfg.MaxNumBlobsPerPool, ap.blobValidator.blobCntLimitPerPool)
}

func TestActPool_GlobalBlobEviction(t *testing.T) {
	ap, _ := budgetPool(t, 12)
	ap.cfg.MaxNumActsPerPool = 1
	ctx := context.Background()
	require.NoError(t, ap.Add(ctx, budgetTx(t, 0, 1, 6, 1)))
	require.NoError(t, ap.Add(ctx, budgetTx(t, 1, 1, 6, 2)))
	require.EqualValues(t, 1, ap.GetSize())
	checkBlobBudget(t, ap, 6)
	require.NoError(t, ap.Add(ctx, budgetTx(t, 2, 1, 6, 4)))
	require.EqualValues(t, 1, ap.GetSize())
	checkBlobBudget(t, ap, 6)
	ap.DeleteAction(identityset.Address(2))
	checkBlobBudget(t, ap, 0)
}
