// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"math/big"

	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
)

// CheckFrameTxAcceptable checks a snapshot of local sender and payer rules
// after prefix validation. Add still makes the admission decision, including
// global capacity and changes after this check.
func (ap *actPool) CheckFrameTxAcceptable(ctx context.Context, act *action.SealedEnvelope, payer address.Address, maxCost *big.Int) error {
	if act == nil || act.TxType() != action.FrameTxType {
		return nil
	}
	if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOff {
		return action.ErrFrameTxAdmissionDisabled
	}
	sender := act.SenderAddress()
	if sender == nil || payer == nil || maxCost == nil {
		return errors.Wrap(action.ErrInvalidAct, "missing frame tx admission evaluation")
	}
	actHash, err := act.Hash()
	if err != nil {
		return err
	}
	if _, ok := protocol.GetFeatureCtx(ctx); !ok {
		ctx = ap.context(ctx)
	}
	if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOfficial {
		if !address.Equal(payer, sender) {
			return errors.Wrapf(action.ErrFrameTxPolicyRejected, "official mode requires self-paid sender %s, got payer %s", sender, payer)
		}
		if err := evm.CheckFrameTxAdmissionPolicy(ctx, ap.frameTxAdmissionMode, ap.sf, act); err != nil {
			return err
		}
	}
	if err := ap.checkLocalAdmissionPolicy(ctx, act); err != nil {
		return err
	}
	if err := ap.checkFramePayerPolicy(payer, ap.getBlockHeight(ctx)); err != nil {
		return err
	}
	if !protocol.MustGetFeatureCtx(ctx).EnableHegotaPQ {
		return errors.Wrap(action.ErrInvalidAct, "frame transaction is not enabled")
	}
	worker := ap.worker[ap.allocatedWorker(sender)]
	readConfirmed := worker.getConfirmedState
	if ap.frameTxParent != nil {
		readConfirmed = worker.getFrameConfirmedState
	}
	nonce, senderBalance, err := readConfirmed(ctx, sender)
	if err != nil {
		return err
	}
	if err := checkActionNonce(act.Nonce(), nonce, ap.cfg.MaxNumActsPerAcct); err != nil {
		return err
	}
	payerBalance := senderBalance
	if !address.Equal(payer, sender) {
		acc, err := ap.frameAccountState(ctx, payer)
		if err != nil {
			return err
		}
		payerBalance = acc.Balance
	}
	// Match insertion's worker -> payer lock order, so the queue and its
	// reservations are compared together.
	senderKey := sender.String()
	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if ap.frameTxParent != nil && !worker.frameSlotAtState(senderKey, nonce, senderBalance) {
		return action.ErrFrameTxStateChanged
	}
	replacedHash, gapped, promoted, err := worker.frameQueueCheckLocked(senderKey, act, actHash, nonce)
	if err != nil {
		return err
	}
	if q := worker.accountActs.Account(senderKey); q != nil {
		senderCost := maxCost
		if !address.Equal(payer, sender) {
			senderCost = new(big.Int)
		}
		if err := q.(*actQueue).checkFrameInsertion(act, senderCost); err != nil {
			return err
		}
	}
	ap.gasMu.Lock()
	defer ap.gasMu.Unlock()
	return ap.checkFramePayerLocked(payer.String(), payerBalance, maxCost, replacedHash, gapped, promoted)
}

// CheckFrameTxReplacement checks the current sender slot before prefix execution.
// CheckFrameTxAcceptable checks the slot again once the prefix has completed.
func (ap *actPool) CheckFrameTxReplacement(act *action.SealedEnvelope) error {
	sender := act.SenderAddress()
	if sender == nil || act.TxType() != action.FrameTxType {
		return nil
	}
	if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOff {
		return action.ErrFrameTxAdmissionDisabled
	}
	if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOfficial {
		ethTx, err := act.ToEthTx()
		if err != nil {
			return errors.Wrap(action.ErrFrameTxPolicyRejected, err.Error())
		}
		ftx, ok := ethTx.FrameTxData()
		if !ok {
			return errors.Wrap(action.ErrFrameTxPolicyRejected, "envelope does not contain a frame transaction")
		}
		if err := evm.CheckFrameTxAdmissionPolicyStatic(ap.frameTxAdmissionMode, ftx); err != nil {
			return err
		}
	}
	worker := ap.worker[ap.allocatedWorker(sender)]
	worker.mu.RLock()
	defer worker.mu.RUnlock()
	if q := worker.accountActs.Account(sender.String()); q != nil {
		if prev := q.ActionByNonce(act.Nonce()); prev != nil {
			return checkActionReplacement(prev, act, q.PendingNonce())
		}
	}
	return nil
}

// CheckFrameTxRelayNonceWindow avoids prefix work for far-future transactions.
// A stale nonce is decided by the selected prefix workspace.
func (ap *actPool) CheckFrameTxRelayNonceWindow(sender address.Address, nonce uint64) error {
	if ap.frameTxAdmissionMode == evm.FrameTxAdmissionModeOff {
		return action.ErrFrameTxAdmissionDisabled
	}
	if sender == nil {
		return action.ErrAddress
	}
	worker := ap.worker[ap.allocatedWorker(sender)]
	ctx, err := ap.frameTxContext(context.Background())
	if err != nil {
		return err
	}
	readConfirmed := worker.getConfirmedState
	if ap.frameTxParent != nil {
		readConfirmed = worker.getFrameConfirmedState
	}
	confirmedNonce, _, err := readConfirmed(ctx, sender)
	if err != nil {
		return err
	}
	if nonce >= confirmedNonce && nonce-confirmedNonce >= ap.cfg.MaxNumActsPerAcct {
		return action.ErrNonceTooHigh
	}
	return nil
}
