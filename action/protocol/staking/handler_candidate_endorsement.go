package staking

import (
	"context"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
)

const (
	handleCandidateEndorsement       = "candidateEndorsement"
	handleCandidateEndorsementWithOp = "candidateEndorsementWithOp"
)

func (p *Protocol) handleCandidateEndorsement(ctx context.Context, act *action.CandidateEndorsement, csm CandidateStateManager) (*receiptLog, []*action.TransactionLog, error) {
	actCtx := protocol.MustGetActionCtx(ctx)
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	var log *receiptLog
	if featureCtx.EnforceLegacyEndorsement {
		log = newReceiptLogLegacy(p.addr.String(), handleCandidateEndorsement, featureCtx.NewStakingReceiptFormat)
	} else {
		log = newReceiptLogLegacy(p.addr.String(), handleCandidateEndorsementWithOp, featureCtx.NewStakingReceiptFormat)
	}

	bucket, rErr := p.fetchBucket(csm, act.BucketIndex())
	if rErr != nil {
		return log, nil, rErr
	}
	// a guarded bucket must never receive an endorsement record (IIP §3)
	if err := p.rejectGuardedBucket(ctx, csm, act.BucketIndex()); err != nil {
		return log, nil, err
	}
	cand := csm.GetByIdentifier(bucket.Candidate)
	if cand == nil {
		return log, nil, errCandNotExist
	}
	if featureCtx.EnforceLegacyEndorsement {
		log.AddTopics(byteutil.Uint64ToBytesBigEndian(bucket.Index), bucket.Candidate.Bytes(), []byte{byteutil.BoolToByte(act.Op() == action.CandidateEndorsementOpEndorse)})
	} else {
		log.AddTopics(byteutil.Uint64ToBytesBigEndian(bucket.Index), bucket.Candidate.Bytes(), byteutil.Uint32ToBytesBigEndian(uint32(act.Op())))
	}

	esm := NewEndorsementStateManager(csm.SM()).enforceBucketGuard(featureCtx.EnableBucketGuard).enforceCandidateGuard(featureCtx.EnableQConStageA)
	expireHeight := uint64(0)
	switch act.Op() {
	case action.CandidateEndorsementOpEndorse:
		// handle endorsement
		if err := p.validateEndorsement(ctx, csm, esm, actCtx.Caller, bucket, cand); err != nil {
			return log, nil, err
		}
		expireHeight = uint64(endorsementNotExpireHeight)
	case action.CandidateEndorsementOpIntentToRevoke:
		// handle withdrawal
		if err := p.validateIntentToRevokeEndorsement(ctx, esm, actCtx.Caller, bucket); err != nil {
			return log, nil, err
		}
		// expire immediately if the bucket is not used to activate
		expireHeight = protocol.MustGetBlockCtx(ctx).BlockHeight
		// otherwise, expire after waiting period
		selfStake, err := isSelfStakeBucket(featureCtx, csm, bucket)
		if err != nil {
			return log, nil, err
		}
		if selfStake {
			expireHeight += p.config.EndorsementWithdrawWaitingBlocks
		}
	case action.CandidateEndorsementOpRevoke:
		if err := p.validateRevokeEndorsement(ctx, esm, actCtx.Caller, bucket); err != nil {
			return log, nil, err
		}
		// clear self-stake if the endorse bucket is in used
		if cand.SelfStakeBucketIdx == bucket.Index {
			isThirdParty := !address.Equal(bucket.Owner, cand.Owner)
			if !featureCtx.NoCandidateExitQueue {
				if cand.DeactivatedAt == 0 {
					topics, eventData, err := action.PackCandidateDeactivationRequestedEvent(cand.GetIdentifier())
					if err != nil {
						return log, nil, err
					}
					// overwrite the event
					log.AddEvent(topics, eventData)
					if isThirdParty && featureCtx.EnableQConStageA {
						return log, nil, csmErrorToHandleError(cand.GetIdentifier().String(), requestThirdPartyCandidateDeactivation(csm, cand))
					}
					return log, nil, csm.requestDeactivation(cand.Owner)
				}
				if isThirdParty && featureCtx.EnableQConStageA {
					if err := p.completeThirdPartyEndorsementDeactivationWithHeight(csm, cand, bucket, protocol.MustGetBlockCtx(ctx).BlockHeight, true); err != nil {
						return log, nil, csmErrorToHandleError(cand.GetIdentifier().String(), err)
					}
				} else if err := csm.deactivate(cand, bucket, protocol.MustGetBlockCtx(ctx).BlockHeight, p.calculateVoteWeight); err != nil {
					return log, nil, csmErrorToHandleError(cand.GetIdentifier().String(), err)
				}
			} else {
				if isThirdParty && featureCtx.EnableQConStageA {
					if err := p.completeThirdPartyEndorsementDeactivationWithHeight(csm, cand, bucket, protocol.MustGetBlockCtx(ctx).BlockHeight, false); err != nil {
						return log, nil, csmErrorToHandleError(cand.GetIdentifier().String(), err)
					}
				} else {
					// TODO: Check that the bucket is ready for dequeue
					if err := p.clearCandidateSelfStake(bucket, cand); err != nil {
						return log, nil, errors.Wrap(err, "failed to clear candidate self-stake")
					}
					if err := csm.Upsert(cand); err != nil {
						return log, nil, csmErrorToHandleError(actCtx.Caller.String(), err)
					}
				}
			}
		}
		if err := esm.Delete(bucket.Index); err != nil {
			return log, nil, errors.Wrapf(err, "failed to delete endorsement with bucket index %d", bucket.Index)
		}
		return log, nil, nil
	default:
		// The op comes from the action, so an out-of-range value is an invalid
		// action rather than a broken internal invariant. Settle it as a
		// failure receipt that charges gas and spends the nonce, like the
		// default branch of handleCandidateDeactivate, instead of returning an
		// error that would discard the draft block being minted.
		return log, nil, &handleError{
			err:           errors.New("invalid operation"),
			failureStatus: iotextypes.ReceiptStatus_Failure,
		}
	}
	// update endorsement state
	if err := esm.Put(bucket.Index, &Endorsement{
		ExpireHeight: expireHeight,
	}); err != nil {
		return log, nil, errors.Wrapf(err, "failed to put endorsement with bucket index %d", bucket.Index)
	}
	return log, nil, nil
}

func (p *Protocol) validateEndorsement(ctx context.Context, csm CandidateStateManager, esm *EndorsementStateManager, caller address.Address, bucket *VoteBucket, cand *Candidate) ReceiptError {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if err := validateBucketOwner(bucket, caller); err != nil {
		return err
	}
	if err := validateBucketMinAmount(bucket, p.config.RegistrationConsts.MinSelfStake); err != nil {
		return err
	}
	if err := validateBucketStake(bucket, true); err != nil {
		return err
	}
	if err := validateBucketCandidate(bucket, cand.GetIdentifier()); err != nil {
		return err
	}
	if err := validateBucketSelfStake(featureCtx, csm, bucket, false); err != nil {
		return err
	}
	return validateBucketWithoutEndorsement(ctx, esm, bucket, protocol.MustGetBlockCtx(ctx).BlockHeight)
}

func (p *Protocol) validateIntentToRevokeEndorsement(ctx context.Context, esm *EndorsementStateManager, caller address.Address, bucket *VoteBucket) ReceiptError {
	if err := validateBucketOwner(bucket, caller); err != nil {
		return err
	}
	return validateBucketEndorsementWithdrawal(ctx, esm, bucket, protocol.MustGetBlockCtx(ctx).BlockHeight)
}

func (p *Protocol) validateRevokeEndorsement(ctx context.Context, esm *EndorsementStateManager, caller address.Address, bucket *VoteBucket) ReceiptError {
	if err := validateBucketOwner(bucket, caller); err != nil {
		return err
	}
	status, err := esm.Status(protocol.MustGetFeatureCtx(ctx), bucket.Index, protocol.MustGetBlockCtx(ctx).BlockHeight)
	if err != nil {
		return &handleError{
			err:           err,
			failureStatus: iotextypes.ReceiptStatus_ErrUnknown,
		}
	}
	if status != UnEndorsing {
		return &handleError{
			err:           errors.Errorf("bucket is not ready to revoke endorsement"),
			failureStatus: iotextypes.ReceiptStatus_ErrInvalidBucketType,
		}
	}
	return nil
}

func (p *Protocol) clearCandidateSelfStake(bucket *VoteBucket, cand *Candidate) error {
	if cand.SelfStakeBucketIdx != bucket.Index {
		return errors.New("self-stake bucket index mismatch")
	}
	prevWeight := p.calculateVoteWeight(bucket, true)
	newWeight := p.calculateVoteWeight(bucket, false)
	if err := cand.SubVote(prevWeight); err != nil {
		return errors.Wrapf(err, "failed to subtract vote weight for bucket index %d", bucket.Index)
	}
	if err := cand.AddVote(newWeight); err != nil {
		return errors.Wrapf(err, "failed to add vote weight for bucket index %d", bucket.Index)
	}
	cand.SelfStakeBucketIdx = candidateNoSelfStakeBucketIndex
	cand.SelfStake.SetInt64(0)
	return nil
}

func requestThirdPartyCandidateDeactivation(csm CandidateStateManager, cand *Candidate) error {
	if cand == nil {
		return errors.Wrapf(errCandNotExist, "invalid candidate")
	}
	if cand.DeactivatedAt != 0 {
		return ErrExitAlreadyRequested
	}
	cand.DeactivatedAt = candidateExitRequested
	if concrete, ok := csm.(*candSM); ok && concrete.candidateGuardEnforced {
		_, err := ReadCandidateGuard(csm.SR(), candidateID(cand))
		if err == nil {
			return concrete.upsertCandidateAuthorized(cand, nil, candProtocolAuth{fields: candguard.FieldDeactivatedAt})
		}
		if errors.Cause(err) != state.ErrStateNotExist {
			return err
		}
	}
	return csm.Upsert(cand)
}

func (p *Protocol) completeThirdPartyEndorsementDeactivation(csm CandidateStateManager, cand *Candidate, bucket *VoteBucket, withExitQueue bool) error {
	return p.completeThirdPartyEndorsementDeactivationWithHeight(csm, cand, bucket, 0, withExitQueue)
}

func (p *Protocol) completeThirdPartyEndorsementDeactivationWithHeight(csm CandidateStateManager, cand *Candidate, bucket *VoteBucket, height uint64, withExitQueue bool) error {
	if cand == nil {
		return errors.Wrapf(errCandNotExist, "invalid candidate")
	}
	if bucket == nil {
		return errors.Wrapf(ErrNoSelfStakeBucket, "invalid bucket")
	}
	if cand.SelfStakeBucketIdx != bucket.Index {
		return errors.New("self-stake bucket index mismatch")
	}
	if withExitQueue {
		switch {
		case cand.DeactivatedAt == 0:
			return ErrExitNotRequested
		case cand.DeactivatedAt == candidateExitRequested:
			return ErrExitNotScheduled
		case height != 0 && cand.DeactivatedAt > height:
			return ErrExitNotReady
		}
	}
	if err := p.clearCandidateSelfStake(bucket, cand); err != nil {
		return err
	}
	fields := candguard.FieldSelfStakeBucket | candguard.FieldAccounting
	if withExitQueue {
		cand.DeactivatedAt = 0
		fields |= candguard.FieldDeactivatedAt
	}
	if concrete, ok := csm.(*candSM); ok && concrete.candidateGuardEnforced {
		_, err := ReadCandidateGuard(csm.SR(), candidateID(cand))
		if err == nil {
			return concrete.upsertCandidateAuthorized(cand, nil, candProtocolAuth{fields: fields})
		}
		if errors.Cause(err) != state.ErrStateNotExist {
			return err
		}
	}
	return csm.Upsert(cand)
}
