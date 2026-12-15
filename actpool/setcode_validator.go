// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"

	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
)

// setCodeRejectValidator refuses EIP-7702 SetCode (type-4) transactions at
// admission.
//
// It is deliberately admission-only and MUST be registered as a private
// validator (WithPrivateValidator), never via AddActionEnvelopeValidators: the
// latter also run in actPool.Validate, which block validation and the bundle
// pool reach. Block validation must keep accepting the type-4 transactions
// already committed on mainnet, so a resyncing node replays them unchanged.
// As a private validator it runs only on actPool.Add and leaves committed
// history untouched.
//
// The check is on selp.TxType(), which folds a raw web3 TX_CONTAINER to its
// inner Ethereum type, so a container-wrapped submission is caught too.
type setCodeRejectValidator struct{}

// NewSetCodeRejectValidator returns the admission-only EIP-7702 validator.
func NewSetCodeRejectValidator() action.SealedEnvelopeValidator {
	return setCodeRejectValidator{}
}

func (setCodeRejectValidator) Validate(_ context.Context, selp *action.SealedEnvelope) error {
	if selp.TxType() == action.SetCodeTxType {
		return errors.Wrap(action.ErrInvalidAct, "EIP-7702 SetCode (type-4) transactions are temporarily rejected at admission")
	}
	return nil
}
