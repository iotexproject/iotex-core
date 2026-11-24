package actpool

import (
	"context"
	"sync"

	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

type blobValidator struct {
	blobCntLimitPerAcc uint64
	blobNoncesPerAcc   map[string]map[uint64]struct{}
	mutex              sync.RWMutex
}

func newBlobValidator(blobCntLimitPerAcc uint64) *blobValidator {
	return &blobValidator{
		blobCntLimitPerAcc: blobCntLimitPerAcc,
		blobNoncesPerAcc:   make(map[string]map[uint64]struct{}),
	}
}

func (v *blobValidator) Validate(ctx context.Context, act *action.SealedEnvelope) error {
	if len(act.BlobHashes()) == 0 {
		return nil
	}
	v.mutex.RLock()
	defer v.mutex.RUnlock()
	// check max number of blob txs per account
	sender := act.SenderAddress().String()
	if _, exists := v.blobNoncesPerAcc[sender][act.Nonce()]; exists {
		return nil
	}
	if uint64(len(v.blobNoncesPerAcc[sender])) >= v.blobCntLimitPerAcc {
		return errors.Wrap(action.ErrNonceTooHigh, "too many blob txs in the queue")
	}
	return nil
}

func (v *blobValidator) OnAdded(ctx context.Context, act *action.SealedEnvelope) {
	if len(act.BlobHashes()) == 0 {
		return
	}
	v.mutex.Lock()
	defer v.mutex.Unlock()
	sender := act.SenderAddress().String()
	if v.blobNoncesPerAcc[sender] == nil {
		v.blobNoncesPerAcc[sender] = make(map[uint64]struct{})
	}
	v.blobNoncesPerAcc[sender][act.Nonce()] = struct{}{}
}

func (v *blobValidator) OnRemoved(act *action.SealedEnvelope) {
	if len(act.BlobHashes()) == 0 {
		return
	}
	v.mutex.Lock()
	defer v.mutex.Unlock()
	sender := act.SenderAddress().String()
	if _, exists := v.blobNoncesPerAcc[sender][act.Nonce()]; !exists {
		log.L().Warn("blob nonce is not tracked", zap.String("sender", sender))
		return
	}
	delete(v.blobNoncesPerAcc[sender], act.Nonce())
	if len(v.blobNoncesPerAcc[sender]) == 0 {
		delete(v.blobNoncesPerAcc, sender)
	}
}
