// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestBlobTxSunsetInFlightAdmission covers a blob that passes admission
// against the last pre-sunset block, while the block before it is committed
// and Reset evicts blobs at the fork before the queue worker inserts it. The
// worker has to check the gate again under its lock, against the block that
// follows the tip by then, instead of trusting the context captured at Add.
func TestBlobTxSunsetInFlightAdmission(t *testing.T) {
	r := require.New(t)
	c := newBlobSunsetChain(t)
	ap := c.newPool(t, blobSunsetStoreOption(t))
	t.Cleanup(func() { r.NoError(ap.Stop(context.Background())) })
	sk, other := identityset.PrivateKey(1), identityset.PrivateKey(3)
	sender, otherSender := sk.PublicKey().Address().String(), other.PublicKey().Address().String()

	// the tip is at fork-2, so admission validates against fork-1
	r.Equal(c.g.ToBeEnabledBlockHeight-1, c.height+1)
	staleCtx := ap.context(context.Background())
	handle := func(ctx context.Context, act *action.SealedEnvelope) error {
		return ap.worker[ap.allocatedWorker(act.SenderAddress())].Handle(workerJob{ctx: ctx, act: act})
	}

	// before the fork a blob validated against fork-1 is inserted
	early := signSunsetBlob(t, other, 1)
	r.NoError(ap.validate(staleCtx, early))
	r.NoError(handle(staleCtx, early))
	r.Equal([]uint64{1}, unconfirmedNonces(ap, otherSender))

	// validated against fork-1 as well ...
	blob := signSunsetBlob(t, sk, 1)
	r.NoError(ap.validate(staleCtx, blob))
	// ... but fork-1 is committed and Reset evicts blobs before the worker
	// gets to it
	c.height++
	ap.Reset()
	r.Empty(ap.GetUnconfirmedActs(otherSender))
	r.ErrorIs(handle(staleCtx, blob), action.ErrInvalidAct)
	r.Empty(ap.GetUnconfirmedActs(sender))
	r.Zero(ap.GetSize())
	r.Zero(ap.GetGasSize())
	r.Empty(ap.store.lookup)
	r.Zero(ap.blobValidator.totalBlobs)
	h, err := blob.Hash()
	r.NoError(err)
	_, err = ap.GetActionByHash(h)
	r.ErrorIs(err, action.ErrNotFound)
	// the nonce the blob would have taken stays free
	pending, err := ap.GetPendingNonce(sender)
	r.NoError(err)
	r.Equal(uint64(1), pending)

	// a plain action admitted with the same stale context still goes in
	r.NoError(handle(staleCtx, signSunsetTransfer(t, sk, 1)))
	r.Equal([]uint64{1}, unconfirmedNonces(ap, sender))
}

// TestBlobTxSunsetGetActionByHashFromStore covers a blob left in the store
// after the sunset, e.g. by a delete that failed when Reset evicted it: the
// lookup must not serve it, as it does not under rejectBlobTx.
func TestBlobTxSunsetGetActionByHashFromStore(t *testing.T) {
	r := require.New(t)
	c := newBlobSunsetChain(t)
	ap := c.newPool(t, blobSunsetStoreOption(t))
	t.Cleanup(func() { r.NoError(ap.Stop(context.Background())) })
	sk := identityset.PrivateKey(1)
	blob, plain := signSunsetBlob(t, sk, 1), signSunsetTransfer(t, sk, 1)
	blobHash, err := blob.Hash()
	r.NoError(err)
	plainHash, err := plain.Hash()
	r.NoError(err)
	// in the store only, as a failed eviction leaves it
	r.NoError(ap.store.Put(blob))
	r.NoError(ap.store.Put(plain))
	_, inPool := ap.allActions.Get(blobHash)
	r.False(inPool)

	for _, tc := range []struct {
		name   string
		height uint64 // the next block is height+1
		served bool
	}{
		{"fork-1", c.g.ToBeEnabledBlockHeight - 2, true},
		{"fork", c.g.ToBeEnabledBlockHeight - 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.height = tc.height
			got, err := ap.GetActionByHash(blobHash)
			if tc.served {
				require.NoError(t, err)
				require.True(t, got.HasBlob())
			} else {
				require.ErrorIs(t, err, action.ErrNotFound)
			}
			// a non-blob action in the store is unaffected
			got, err = ap.GetActionByHash(plainHash)
			require.NoError(t, err)
			require.False(t, got.HasBlob())
		})
	}
}
