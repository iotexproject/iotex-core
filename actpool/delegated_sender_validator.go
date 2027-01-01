// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"bytes"
	"context"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/state"
)

// _emptyCodeHash is the code hash an account keeps once its code is removed.
// It must stay equal to _emptyCodeHash in state/factory/workingset.go.
var _emptyCodeHash = hash.Hash256b(nil)

// delegatedSenderRejectValidator refuses, at admission, an action whose sender
// currently has code, i.e. an EIP-7702 delegation.
//
// Mint holds such an action back from every block it drafts without running
// it (mintHoldBackReason in state/factory/workingset.go, reason
// "delegated_sender") and keeps it in the pool until ActionExpiry. This
// validator applies the same condition as the mint, on the confirmed state,
// so an action the local producer will not include does not take pool space
// in the first place.
//
// It is deliberately admission-only and MUST be registered as a private
// validator (WithPrivateValidator), never via AddActionEnvelopeValidators:
// those also run in actPool.Validate, which block validation and the bundle
// pool reach. Blocks that include an action from a delegated sender are
// valid, and rejecting one there would be a consensus change.
//
// Register it only on a node whose mint applies this hold-back; where the
// mint includes these actions it is not needed.
//
// It judges the confirmed state at the time of the Add. Actions that are
// already in the pool when their sender becomes delegated are not removed by
// it.
type delegatedSenderRejectValidator struct {
	sr protocol.StateReader
}

// NewDelegatedSenderRejectValidator returns the admission-only validator that
// rejects actions from senders with code.
func NewDelegatedSenderRejectValidator(sr protocol.StateReader) action.SealedEnvelopeValidator {
	return &delegatedSenderRejectValidator{sr: sr}
}

func (v *delegatedSenderRejectValidator) Validate(_ context.Context, selp *action.SealedEnvelope) error {
	// EIP-8141 FrameTx natively executes from accounts carrying code (such as
	// EIP-7851 0xef0101 permanent PQ delegations). Pre-fork FrameTx is already
	// rejected by GenericValidator.
	if selp.TxType() == action.FrameTxType {
		return nil
	}
	sender := selp.SenderAddress()
	if sender == nil {
		// same as the mint; the other validators reject it
		return nil
	}
	// The state is read directly rather than through accountutil.AccountState:
	// only the code hash is needed, and an account that does not exist has none.
	acc := &state.Account{}
	_, err := v.sr.State(acc, protocol.LegacyKeyOption(hash.BytesToHash160(sender.Bytes())))
	switch errors.Cause(err) {
	case nil:
	case state.ErrStateNotExist:
		return nil
	default:
		// cannot tell: the mint leaves the action out in this case as well
		return errors.Wrapf(err, "failed to read the state of sender %s", sender.String())
	}
	if len(acc.CodeHash) > 0 && !bytes.Equal(acc.CodeHash, _emptyCodeHash[:]) {
		_actpoolMtc.WithLabelValues("delegatedSender").Inc()
		var code protocol.SerializableBytes
		if _, cerr := v.sr.State(&code, protocol.NamespaceOption(state.CodeKVNameSpace), protocol.KeyOption(acc.CodeHash[:])); cerr == nil &&
			len(code) == 23 && bytes.HasPrefix(code, []byte{0xef, 0x01, 0x01}) {
			return errors.Wrapf(action.ErrInvalidAct, "sender %s has 0xef0101 permanent delegation lock; non-frame transactions from permanently locked accounts are rejected at admission", sender.String())
		}
		return errors.Wrapf(action.ErrInvalidAct, "sender %s has code (EIP-7702 delegation); actions from delegated accounts are temporarily rejected at admission", sender.String())
	}
	return nil
}
