// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
)

// TestStateDBCachedWorkingSetMatchesBody mints block B = [a, b, c], which
// leaves B's working set in the cache under B's header hash, and then hands
// the factory a block B' with B's header and a different body. A cached
// working set is reused only for the body it was computed from.
func TestStateDBCachedWorkingSetMatchesBody(t *testing.T) {
	bodies := []struct {
		name   string
		mutate func(t *testing.T, acts []*action.SealedEnvelope) []*action.SealedEnvelope
	}{
		{
			// shares B's tx root as well
			name: "duplicate trailing action",
			mutate: func(_ *testing.T, acts []*action.SealedEnvelope) []*action.SealedEnvelope {
				return append(acts, acts[len(acts)-1])
			},
		},
		{
			name: "missing action",
			mutate: func(_ *testing.T, acts []*action.SealedEnvelope) []*action.SealedEnvelope {
				return acts[:len(acts)-1]
			},
		},
		{
			name: "reordered actions",
			mutate: func(_ *testing.T, acts []*action.SealedEnvelope) []*action.SealedEnvelope {
				acts[0], acts[1] = acts[1], acts[0]
				return acts
			},
		},
	}
	// setup mints B on a fresh factory and returns it with a twin of another body
	setup := func(t *testing.T, mutate func(*testing.T, []*action.SealedEnvelope) []*action.SealedEnvelope) (*stateDB, *block.Block, *block.Block, func(*block.Block) error, func(*block.Block) error) {
		require := require.New(t)
		cfg := gasFieldTestConfig(1)
		f, ctx := newGasFieldTestFactory(t, cfg)
		sdb := f.(*stateDB)
		ap := mock_actpool.NewMockActPool(gomock.NewController(t))
		ap.EXPECT().BundlePool().Return(nil).Times(1)
		ap.EXPECT().PendingActionMap().Return(map[string][]*action.SealedEnvelope{
			identityset.Address(28).String(): {
				makeGasFieldTransferAction(t, 0),
				makeGasFieldTransferAction(t, 1),
				makeGasFieldTransferAction(t, 2),
			},
		}).Times(1)
		blk, err := f.Mint(ctx, ap, identityset.PrivateKey(27))
		require.NoError(err)
		require.Len(blk.Actions, 3)
		cachedWs, cached := sdb.workingsets.Get(blk.HashBlock())
		require.True(cached, "minting must leave the working set in the cache")
		// the honest block is served from the cache, not by falling back to
		// validating it from scratch
		matched, err := workingSetMatchesBlock(cachedWs.(*workingSet), blk)
		require.NoError(err)
		require.True(matched, "the minted block must match its own cached working set")

		twin := *blk
		twin.Receipts = nil
		twin.Actions = mutate(t, append([]*action.SealedEnvelope{}, blk.Actions...))
		require.Equal(blk.HashBlock(), twin.HashBlock(), "the other body must hit the cache entry of the minted block")
		validate := func(b *block.Block) error { return f.Validate(ctx, b) }
		putBlock := func(b *block.Block) error { return f.PutBlock(ctx, b) }
		return sdb, blk, &twin, validate, putBlock
	}
	requireUncommitted := func(t *testing.T, sdb *stateDB, blk *block.Block) {
		h, err := sdb.Height()
		require.NoError(t, err)
		require.Zero(t, h, "the other body must not be committed")
		_, cached := sdb.workingsets.Get(blk.HashBlock())
		require.True(t, cached, "the working set of the minted block must stay cached")
	}

	for _, m := range bodies {
		t.Run(m.name, func(t *testing.T) {
			t.Run("Validate", func(t *testing.T) {
				sdb, blk, twin, validate, putBlock := setup(t, m.mutate)
				require.Error(t, validate(twin))
				require.Nil(t, twin.Receipts, "receipts of the cached working set must not be attached")
				requireUncommitted(t, sdb, blk)
				// the minted block is unaffected and still served from the cache
				require.NoError(t, validate(blk))
				require.NoError(t, putBlock(blk))
			})
			t.Run("PutBlock", func(t *testing.T) {
				sdb, blk, twin, _, putBlock := setup(t, m.mutate)
				require.Error(t, putBlock(twin))
				requireUncommitted(t, sdb, blk)
				require.NoError(t, putBlock(blk))
				h, err := sdb.Height()
				require.NoError(t, err)
				require.EqualValues(t, 1, h)
			})
			t.Run("PutBlock skipping validation", func(t *testing.T) {
				sdb, blk, twin, _, putBlock := setup(t, m.mutate)
				// a mismatched body is validated in full even when PutBlock
				// is configured to trust its input
				sdb.skipBlockValidationOnPut = true
				require.Error(t, putBlock(twin))
				requireUncommitted(t, sdb, blk)
				require.NoError(t, putBlock(blk))
			})
		})
	}

	// A body holding an action that cannot be hashed makes the body check
	// itself fail. That says nothing about the minted block, so its working
	// set must stay cached and still be the one that commits it.
	t.Run("unhashable action", func(t *testing.T) {
		// the action count is kept, so the body check gets as far as hashing
		swapInUnhashable := func(t *testing.T, acts []*action.SealedEnvelope) []*action.SealedEnvelope {
			acts[len(acts)-1] = makeUnhashableAction(t)
			return acts
		}
		t.Run("Validate", func(t *testing.T) {
			sdb, blk, twin, validate, putBlock := setup(t, swapInUnhashable)
			honestWs, _ := sdb.workingsets.Get(blk.HashBlock())
			require.Error(t, validate(twin))
			requireUncommitted(t, sdb, blk)
			cachedWs, _ := sdb.workingsets.Get(blk.HashBlock())
			require.Same(t, honestWs, cachedWs)
			require.NoError(t, validate(blk))
			require.NoError(t, putBlock(blk))
		})
		t.Run("PutBlock", func(t *testing.T) {
			sdb, blk, twin, _, putBlock := setup(t, swapInUnhashable)
			honestWs, _ := sdb.workingsets.Get(blk.HashBlock())
			_, matchErr := workingSetMatchesBlock(honestWs.(*workingSet), twin)
			require.Error(t, matchErr, "the body check must fail rather than report a mismatch")
			// skipping validation leaves the cached working set as the only
			// way the minted block can commit below
			sdb.skipBlockValidationOnPut = true
			require.EqualError(t, putBlock(twin), matchErr.Error())
			requireUncommitted(t, sdb, blk)
			cachedWs, _ := sdb.workingsets.Get(blk.HashBlock())
			require.Same(t, honestWs, cachedWs, "the working set of the minted block must not be replaced")

			require.NoError(t, putBlock(blk))
			h, err := sdb.Height()
			require.NoError(t, err)
			require.EqualValues(t, 1, h)
			_, cached := sdb.workingsets.Get(blk.HashBlock())
			require.False(t, cached, "a committed working set leaves the cache")
		})
	})
}

// makeUnhashableAction returns a signed action whose Hash fails, by giving it
// an encoding no hashing rule exists for.
func makeUnhashableAction(t *testing.T) *action.SealedEnvelope {
	act := makeGasFieldTransferAction(t, 3)
	encoding := reflect.ValueOf(act).Elem().FieldByName("encoding")
	require.True(t, encoding.IsValid())
	reflect.NewAt(encoding.Type(), unsafe.Pointer(encoding.UnsafeAddr())).Elem().SetInt(-1)
	_, err := act.Hash()
	require.Error(t, err)
	return act
}

func TestWorkingSetMatchesBlock(t *testing.T) {
	require := require.New(t)
	acts := []*action.SealedEnvelope{
		makeGasFieldTransferAction(t, 0),
		makeGasFieldTransferAction(t, 1),
		makeGasFieldTransferAction(t, 2),
	}
	receipts := make([]*action.Receipt, 0, len(acts))
	for _, act := range acts {
		h, err := act.Hash()
		require.NoError(err)
		receipts = append(receipts, &action.Receipt{ActionHash: h})
	}
	ws := newWorkingSet(1, nil, &lifecycleTestStore{}, nil)
	ws.receipts = receipts
	blockOf := func(acts ...*action.SealedEnvelope) *block.Block {
		return &block.Block{Body: block.Body{Actions: acts}}
	}

	_, err := workingSetMatchesBlock(ws, blockOf(acts...))
	require.Error(err, "an unfinalized working set has no receipts to compare")
	ws.finalized = true

	for _, c := range []struct {
		name    string
		acts    []*action.SealedEnvelope
		matched bool
	}{
		{"same actions", acts, true},
		{"duplicate trailing action", append(append([]*action.SealedEnvelope{}, acts...), acts[2]), false},
		{"missing action", acts[:2], false},
		{"reordered actions", []*action.SealedEnvelope{acts[1], acts[0], acts[2]}, false},
		{"no actions", nil, false},
	} {
		matched, err := workingSetMatchesBlock(ws, blockOf(c.acts...))
		require.NoError(err, c.name)
		require.Equal(c.matched, matched, c.name)
	}
}
