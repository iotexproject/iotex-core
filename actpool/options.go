// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"errors"
	"math/big"
	"time"

	"github.com/facebookgo/clock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
)

// ActQueueOption is the option for actQueue.
type ActQueueOption interface {
	SetActQueueOption(*actQueue)
}

type clockOption struct{ c clock.Clock }

// WithClock returns an option to overwrite clock.
func WithClock(c clock.Clock) interface{ ActQueueOption } {
	return &clockOption{c}
}

func (o *clockOption) SetActQueueOption(aq *actQueue) { aq.clock = o.c }

type ttlOption struct{ ttl time.Duration }

// WithTimeOut returns an option to overwrite time out setting.
func WithTimeOut(ttl time.Duration) interface{ ActQueueOption } {
	return &ttlOption{ttl}
}

func (o *ttlOption) SetActQueueOption(aq *actQueue) { aq.ttl = o.ttl }

// WithBundlePool is the option to set bundle pool.
func WithBundlePool(bp *BundlePool) func(*actPool) error {
	return func(ap *actPool) error {
		if bp == nil {
			return errors.New("bundle pool cannot be nil")
		}
		ap.bundlePool = bp
		return nil
	}
}

// WithPrivateValidator adds a validator that runs on the Add path only.
//
// Private validators are deliberately excluded from actPool.Validate, which
// block validation reaches via the bundle pool. Anything whose rejection would
// change a block's validity -- rather than merely keeping an action out of this
// node's pool -- belongs here rather than in AddActionEnvelopeValidators.
func WithPrivateValidator(v action.SealedEnvelopeValidator) func(*actPool) error {
	return func(ap *actPool) error {
		if v == nil {
			return errors.New("private validator cannot be nil")
		}
		if fe, ok := v.(frameTxAdmissionEvaluator); ok {
			ap.frameEval = fe
			return nil
		}
		ap.privateValidators = append(ap.privateValidators, v)
		return nil
	}
}

// WithAdmissionValidator adds a private validator (see WithPrivateValidator)
// that also checks every action of a bundle submitted to the bundle pool.
// Like a private validator it is not part of actPool.Validate.
func WithAdmissionValidator(v action.SealedEnvelopeValidator) func(*actPool) error {
	return func(ap *actPool) error {
		if v == nil {
			return errors.New("admission validator cannot be nil")
		}
		if fe, ok := v.(frameTxAdmissionEvaluator); ok {
			ap.frameEval = fe
			return nil
		}
		ap.privateValidators = append(ap.privateValidators, v)
		ap.bundleValidators = append(ap.bundleValidators, v)
		return nil
	}
}

// WithBaseFeeFunc supplies the next block's EIP-1559 base fee to actpool
// admission, validation, and Reset rechecks.
func WithBaseFeeFunc(fn func() *big.Int) func(*actPool) error {
	return func(ap *actPool) error {
		ap.nextBaseFee = fn
		return nil
	}
}

// WithFrameTxParent supplies the observed parent for local admission,
// pool revalidation and mint replay.
func WithFrameTxParent(parent func() (protocol.TipInfo, error)) func(*actPool) error {
	return func(ap *actPool) error {
		ap.frameTxParent = parent
		return nil
	}
}

// WithStore is the option to set store encode and decode functions.
func WithStore(cfg StoreConfig, encode encodeAction, decode decodeAction) func(*actPool) error {
	return func(a *actPool) error {
		if encode == nil || decode == nil {
			return errors.New("encode and decode functions must be provided")
		}
		store, err := newActionStore(actionStoreConfig{
			Datadir: cfg.Datadir,
		}, encode, decode)
		if err != nil {
			return err
		}
		a.store = store
		return nil
	}
}
