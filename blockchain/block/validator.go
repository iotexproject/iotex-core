// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package block

import (
	"context"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

// Validator is the interface of validator
type Validator interface {
	// Validate validates the given block's content
	Validate(ctx context.Context, block *Block) error
}

type validator struct {
	subValidator Validator
	validators   []action.SealedEnvelopeValidator
}

// NewValidator creates a validator with a set of sealed envelope validators
func NewValidator(subsequenceValidator Validator, validators ...action.SealedEnvelopeValidator) Validator {
	return &validator{subValidator: subsequenceValidator, validators: validators}
}

func (v *validator) Validate(ctx context.Context, blk *Block) error {
	actions := blk.Actions
	// Verify transfers, votes, executions, witness, and secrets
	errChan := make(chan error, len(actions))

	v.validateActions(ctx, actions, errChan)
	close(errChan)
	for err := range errChan {
		return errors.Wrap(err, "failed to validate action")
	}

	if v.subValidator != nil {
		return v.subValidator.Validate(ctx, blk)
	}
	return nil
}

func validateActionSafe(
	ctx context.Context,
	sev action.SealedEnvelopeValidator,
	selp *action.SealedEnvelope,
	idx int,
) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.L().Error("recovered from panic while validating action",
				zap.Int("index", idx),
				zap.Any("panic", r),
				zap.ByteString("stack", debug.Stack()),
			)
			err = errors.Errorf("panic validating action %d: %v", idx, r)
		}
	}()
	return sev.Validate(ctx, selp)
}

func (v *validator) validateActions(
	ctx context.Context,
	actions []*action.SealedEnvelope,
	errChan chan error,
) {
	n := len(actions)
	if n == 0 {
		return
	}
	workers := runtime.GOMAXPROCS(0)
	if n <= 4 || workers <= 1 {
		for i, selp := range actions {
			for _, sev := range v.validators {
				if err := validateActionSafe(ctx, sev, selp, i); err != nil {
					errChan <- err
					return
				}
			}
		}
		return
	}
	if workers > n {
		workers = n
	}
	if workers > 16 {
		workers = 16
	}
	var (
		nextIdx atomic.Int64
		stop    atomic.Bool
		wg      sync.WaitGroup
	)
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				if stop.Load() {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= n {
					return
				}
				s := actions[i]
				for _, sev := range v.validators {
					if err := validateActionSafe(ctx, sev, s, i); err != nil {
						stop.Store(true)
						errChan <- err
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}
