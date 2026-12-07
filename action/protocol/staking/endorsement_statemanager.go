package staking

import (
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
)

type (
	// EndorsementStateManager defines the interface of endorsement state manager
	EndorsementStateManager struct {
		protocol.StateManager
		*EndorsementStateReader
		// guardEnforced refuses endorsements of guarded buckets (IIP-65 §3).
		guardEnforced          bool
		candidateGuardEnforced bool
	}
	// EndorsementStateReader defines the interface of endorsement state reader
	EndorsementStateReader struct {
		protocol.StateReader
	}
)

// NewEndorsementStateManager creates a new endorsement state manager
func NewEndorsementStateManager(sm protocol.StateManager) *EndorsementStateManager {
	return &EndorsementStateManager{
		StateManager:           sm,
		EndorsementStateReader: NewEndorsementStateReader(sm),
	}
}

// enforceBucketGuard makes Put refuse guarded buckets when on is true, which
// it is from the QSB fork on.
func (esm *EndorsementStateManager) enforceBucketGuard(on bool) *EndorsementStateManager {
	esm.guardEnforced = on
	return esm
}

// Put puts the endorsement of a bucket under legacy authority.
func (esm *EndorsementStateManager) Put(bucketIndex uint64, endorse *Endorsement) error {
	return esm.PutWithAuth(bucketIndex, endorse, legacyAuth)
}

// PutWithAuth puts the endorsement of a bucket, permitting a verified
// GuardedBucketOp grant for OpEndorse or OpIntentToRevoke even when an
// endorsed third-party bucket is guarded or in ProtectedSelfStakeBuckets.
func (esm *EndorsementStateManager) PutWithAuth(bucketIndex uint64, endorse *Endorsement, auth bucketAuth) error {
	var (
		hasEndorseGrant bool
		grantOp         bucketguard.Op
	)
	g, gerr := getBucketGuard(esm.StateManager, bucketIndex)
	if gerr != nil {
		return gerr
	}
	if auth.grant != nil && auth.grant.Covers(bucketIndex, g) {
		grantOp = auth.grant.Op()
		if grantOp == bucketguard.OpEndorse || grantOp == bucketguard.OpIntentToRevoke {
			hasEndorseGrant = true
		}
	}
	if !hasEndorseGrant || grantOp == bucketguard.OpEndorse {
		if err := esm.checkCandidateGuard(bucketIndex); err != nil {
			return err
		}
	}
	if esm.guardEnforced && !hasEndorseGrant {
		if err := guardReceiptError(bucketguard.RejectIfGuarded(g)); err != nil {
			return err
		}
	}
	_, err := esm.PutState(endorse, protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(endorsementKey(bucketIndex)))
	return err
}

// Delete deletes the endorsement of a bucket under legacy authority.
func (esm *EndorsementStateManager) Delete(bucketIndex uint64) error {
	return esm.DeleteWithAuth(bucketIndex, legacyAuth)
}

// DeleteWithAuth deletes the endorsement of a bucket, permitting a verified
// GuardedBucketOp grant for OpRevoke after any candidate protection has been checked/cleared.
func (esm *EndorsementStateManager) DeleteWithAuth(bucketIndex uint64, auth bucketAuth) error {
	hasRevokeGrant := false
	if auth.grant != nil {
		g, err := getBucketGuard(esm.StateManager, bucketIndex)
		if err != nil {
			return err
		}
		if auth.grant.Covers(bucketIndex, g) && auth.grant.Op() == bucketguard.OpRevoke {
			hasRevokeGrant = true
		}
	}
	if !hasRevokeGrant {
		if err := esm.checkCandidateGuard(bucketIndex); err != nil {
			return err
		}
	}
	_, err := esm.DelState(protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(endorsementKey(bucketIndex)), protocol.ObjectOption(&Endorsement{}))
	return err
}

// NewEndorsementStateReader creates a new endorsement state reader
func NewEndorsementStateReader(sr protocol.StateReader) *EndorsementStateReader {
	return &EndorsementStateReader{StateReader: sr}
}

// Get gets the endorsement of a bucket
func (esr *EndorsementStateReader) Get(bucketIndex uint64) (*Endorsement, error) {
	value := Endorsement{}
	if _, err := esr.State(&value, protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(endorsementKey(bucketIndex))); err != nil {
		return nil, err
	}
	return &value, nil
}

// Status returns the status of the endorsement of a bucket at a certain height
// If the endorsement does not exist, it returns EndorseExpired
func (esr *EndorsementStateReader) Status(ctx protocol.FeatureCtx, bucketIndex, height uint64) (EndorsementStatus, error) {
	var status EndorsementStatus
	endorse, err := esr.Get(bucketIndex)
	switch errors.Cause(err) {
	case nil:
		if ctx.EnforceLegacyEndorsement {
			status = endorse.LegacyStatus(height)
		} else {
			status = endorse.Status(height)
		}
	case state.ErrStateNotExist:
		status = EndorseExpired
		err = nil
	default:
	}
	return status, err
}

func endorsementKey(bucketIndex uint64) []byte {
	key := []byte{_endorsement}
	return append(key, byteutil.Uint64ToBytesBigEndian(bucketIndex)...)
}

func (esm *EndorsementStateManager) enforceCandidateGuard(on bool) *EndorsementStateManager {
	esm.candidateGuardEnforced = on
	return esm
}
func (esm *EndorsementStateManager) checkCandidateGuard(index uint64) error {
	if !esm.candidateGuardEnforced {
		return nil
	}
	entry, err := protectedCandidateBucket(esm.StateManager, index)
	if err != nil {
		return err
	}
	if entry != nil {
		return candguard.ErrCandidateGuarded
	}
	return nil
}
