// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"context"

	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/state"
)

// ErrCandidateTransferGuarded is returned for an ownership transfer that would
// release a candidate's self-stake bucket outside the exit queue.
var ErrCandidateTransferGuarded = errors.New("candidate ownership transfer is not allowed while the self-stake bucket is bound or an exit is pending")

// ErrCandidateTransferStaleOwner is returned for an ownership transfer by an
// address that stopped owning the candidate earlier in the same block.
var ErrCandidateTransferStaleOwner = errors.New("candidate ownership transfer by an owner replaced earlier in the block")

// WithCandidateTransferGuardHeight turns on the ownership-transfer guard from
// height h on. 0 leaves it off.
func WithCandidateTransferGuardHeight(h uint64) Option {
	return func(p *Protocol) {
		p.candidateTransferGuardHeight = h
	}
}

// CandidateTransferGuardHeight returns the height the ownership-transfer guard
// starts at, 0 if it is off.
func (p *Protocol) CandidateTransferGuardHeight() uint64 {
	return p.candidateTransferGuardHeight
}

// validateCandidateTransferOwnershipState refuses, from the guard height on, a
// CandidateTransferOwnership whose handler would clear the candidate's own
// self-stake bucket, or that comes while an exit is pending.
//
// It sits in Validate rather than in the handler so that it does not change
// the execution of any accepted action: the actpool refuses the transfer at
// admission, a producer leaves it out at mint, and block validation rejects a
// block that carries it. Rejecting at block validation narrows block validity,
// so this is a soft fork. The height keeps committed blocks valid on resync;
// it must lie above every block already committed when nodes start enforcing.
//
// The checks read the same candidate view, recipient state and endorsement
// state that the handler reads for the same action, and refuse only a transfer
// the handler would carry out; one it would fail keeps its failure receipt.
// They also refuse a transfer by an owner replaced earlier in the same block,
// which the handler would apply to a stale copy of the candidate.
// They apply only with the corrected validation order (Vanuatu), where each
// action is validated right before it runs: the legacy order validates the
// whole block against its starting state, which can differ from what the
// handler later sees.
func (p *Protocol) validateCandidateTransferOwnershipState(ctx context.Context, act *action.CandidateTransferOwnership, sr protocol.StateReader) error {
	if p.candidateTransferGuardHeight == 0 || sr == nil {
		return nil
	}
	blkCtx, ok := protocol.GetBlockCtx(ctx)
	if !ok || blkCtx.BlockHeight < p.candidateTransferGuardHeight {
		return nil
	}
	actCtx, ok := protocol.GetActionCtx(ctx)
	if !ok || actCtx.Caller == nil {
		return nil
	}
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if !featureCtx.CorrectValidationOrder {
		return nil
	}
	csr, err := ConstructBaseView(sr)
	if err != nil {
		return errors.Wrap(err, "failed to read the candidate view")
	}
	cand := csr.GetCandidateByOwner(actCtx.Caller)
	if cand == nil {
		// The handler fails it with a receipt.
		return nil
	}
	if !transferRecipientAccepted(ctx, csr, cand, actCtx.Caller, act.NewOwner()) {
		return nil
	}
	// The lookup by owner falls back to the candidate list as of the start of
	// the block; the latest state, looked up by identifier, tells whether the
	// caller still owns the candidate. Mint holds candidate actions back after
	// an owner change in the same block.
	if latest := csr.GetByIdentifier(cand.GetIdentifier()); latest == nil || !address.Equal(latest.Owner, actCtx.Caller) {
		return errors.Wrap(action.ErrInvalidAct, ErrCandidateTransferStaleOwner.Error())
	}
	if !featureCtx.NoCandidateExitQueue && cand.DeactivatedAt != 0 {
		return errors.Wrap(action.ErrInvalidAct, ErrCandidateTransferGuarded.Error())
	}
	if !cand.isSelfStakeBucketSettled() {
		return nil
	}
	if _, err := csr.NativeBucket(cand.SelfStakeBucketIdx); err != nil {
		if errors.Is(err, state.ErrStateNotExist) {
			// Already withdrawn: nothing is released.
			return nil
		}
		return errors.Wrapf(err, "failed to get self-stake bucket %d", cand.SelfStakeBucketIdx)
	}
	esr := NewEndorsementStateReader(sr)
	height, err := esr.Height()
	if err != nil {
		return errors.Wrap(err, "failed to get height")
	}
	status, err := esr.Status(featureCtx, cand.SelfStakeBucketIdx, height)
	if err != nil {
		return errors.Wrap(err, "failed to get endorsement status")
	}
	if status == EndorseExpired {
		// The handler would turn the bucket into a plain vote bucket.
		return errors.Wrap(action.ErrInvalidAct, ErrCandidateTransferGuarded.Error())
	}
	return nil
}

// transferRecipientAccepted mirrors the recipient checks of
// validateCandidateTransferOwnership without writing state: it reports whether
// the handler would go on to transfer cand from caller to newOwner.
func transferRecipientAccepted(ctx context.Context, csr CandidateStateReader, cand *Candidate, caller, newOwner address.Address) bool {
	if newOwner == nil || address.Equal(newOwner, caller) {
		return false
	}
	// The handler creates a missing account, which is never a contract.
	acc, err := accountutil.AccountState(ctx, csr.SR(), newOwner)
	if err != nil || acc.IsContract() {
		return false
	}
	if csr.GetCandidateByOwner(newOwner) != nil {
		return false
	}
	if c := csr.GetByIdentifier(newOwner); c != nil && !c.Equal(cand) {
		return false
	}
	return true
}
