package actpool

import (
	"context"
	"sync"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
)

type blobEntry struct {
	count uint64
	hash  hash.Hash256
}

type blobValidator struct {
	blobCntLimitPerAcc  uint64
	blobCntLimitPerPool uint64
	totalBlobs          uint64
	blobNoncesPerAcc    map[string]map[uint64]blobEntry
	// admissionMu spans final validation, queue insertion and OnAdded.
	// mutex also protects accounting from concurrent removal callbacks.
	admissionMu sync.Mutex
	mutex       sync.RWMutex
}

func newBlobValidator(blobCntLimitPerAcc, blobCntLimitPerPool uint64) *blobValidator {
	return &blobValidator{
		blobCntLimitPerAcc:  blobCntLimitPerAcc,
		blobCntLimitPerPool: blobCntLimitPerPool,
		blobNoncesPerAcc:    make(map[string]map[uint64]blobEntry),
	}
}

func (v *blobValidator) Validate(ctx context.Context, act *action.SealedEnvelope) error {
	if fCtx, ok := protocol.GetFeatureCtx(ctx); ok && fCtx.DisableBlobAndKZG && act.HasBlob() {
		return errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled")
	}
	count := uint64(len(act.BlobHashes()))
	if count == 0 {
		return nil
	}
	v.mutex.RLock()
	defer v.mutex.RUnlock()
	sender := act.SenderAddress().String()
	old, exists := v.blobNoncesPerAcc[sender][act.Nonce()]
	if !exists && uint64(len(v.blobNoncesPerAcc[sender])) >= v.blobCntLimitPerAcc {
		return errors.Wrap(action.ErrNonceTooHigh, "too many blob txs in the queue")
	}
	// Subtract first to avoid overflow when the configured limit is large.
	if count > v.blobCntLimitPerPool-(v.totalBlobs-old.count) {
		return errors.Wrap(action.ErrTxPoolOverflow, "too many blobs in the pool")
	}
	return nil
}

func (v *blobValidator) OnAdded(ctx context.Context, act *action.SealedEnvelope) {
	v.mutex.Lock()
	defer v.mutex.Unlock()
	sender := act.SenderAddress().String()
	v.remove(sender, act.Nonce())
	count := uint64(len(act.BlobHashes()))
	if count == 0 {
		return
	}
	if v.blobNoncesPerAcc[sender] == nil {
		v.blobNoncesPerAcc[sender] = make(map[uint64]blobEntry)
	}
	h, _ := act.Hash() // admission has already checked the hash
	v.blobNoncesPerAcc[sender][act.Nonce()] = blobEntry{count: count, hash: h}
	v.totalBlobs += count
}

func (v *blobValidator) OnRemoved(act *action.SealedEnvelope) {
	v.mutex.Lock()
	defer v.mutex.Unlock()
	sender := act.SenderAddress().String()
	h, err := act.Hash()
	if err != nil {
		return
	}
	// Eviction and DeleteAction may notify after another transaction with
	// this sender and nonce was admitted. Only remove the matching entry.
	if entry, ok := v.blobNoncesPerAcc[sender][act.Nonce()]; ok && entry.hash == h {
		v.remove(sender, act.Nonce())
	}
}

// remove requires mutex to be held.
func (v *blobValidator) remove(sender string, nonce uint64) {
	v.totalBlobs -= v.blobNoncesPerAcc[sender][nonce].count
	delete(v.blobNoncesPerAcc[sender], nonce)
	if len(v.blobNoncesPerAcc[sender]) == 0 {
		delete(v.blobNoncesPerAcc, sender)
	}
}
