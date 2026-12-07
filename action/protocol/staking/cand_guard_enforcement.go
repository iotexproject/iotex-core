// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"encoding/binary"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
)

func candidateID(c *Candidate) (id [20]byte) { copy(id[:], c.GetIdentifier().Bytes()); return }

// candProtocolAuth is package-private authority for deterministic accounting.
// No action payload can construct it. Protected control fields need a root grant.
type candProtocolAuth struct{ fields candguard.CandidateField }

func candidateChanges(a, b *Candidate) candguard.CandidateField {
	var f candguard.CandidateField
	if !address.Equal(a.Owner, b.Owner) {
		f |= candguard.FieldOwner
	}
	if !address.Equal(a.Operator, b.Operator) {
		f |= candguard.FieldOperator
	}
	if !address.Equal(a.Reward, b.Reward) {
		f |= candguard.FieldReward
	}
	if a.Name != b.Name {
		f |= candguard.FieldName
	}
	if !bytes.Equal(a.BLSPubKey, b.BLSPubKey) {
		f |= candguard.FieldBLSPubKey
	}
	if a.SelfStakeBucketIdx != b.SelfStakeBucketIdx {
		f |= candguard.FieldSelfStakeBucket
	}
	if a.DeactivatedAt != b.DeactivatedAt {
		f |= candguard.FieldDeactivatedAt
	}
	if a.RewardAddressUpdated != b.RewardAddressUpdated {
		f |= candguard.FieldRewardAddressUpdated
	}
	if a.VoterRewardOnchainOptIn != b.VoterRewardOnchainOptIn {
		f |= candguard.FieldVoterRewardOnchainOptIn
	}
	if a.Votes.Cmp(b.Votes) != 0 || a.SelfStake.Cmp(b.SelfStake) != 0 {
		f |= candguard.FieldAccounting
	}
	return f
}
func (csm *candSM) checkCandidateWrite(d *Candidate, grant *candguard.Grant, auth candProtocolAuth) error {
	if !csm.candidateGuardEnforced {
		return nil
	}
	old := csm.GetByIdentifier(d.GetIdentifier())
	if old == nil {
		old = csm.GetByOwner(d.Owner)
	}
	if old == nil {
		return nil
	}
	id := candidateID(old)
	g, err := ReadCandidateGuard(csm.StateManager, id)
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil
	}
	if err != nil {
		return err
	}
	if !address.Equal(old.Identifier, d.Identifier) {
		return candguard.ErrCandidateGuarded
	}
	changed := candidateChanges(old, d)
	if changed == 0 {
		return nil
	}
	var buckets []uint64
	if changed&candguard.FieldSelfStakeBucket != 0 && d.SelfStakeBucketIdx != candidateNoSelfStakeBucketIndex {
		buckets = []uint64{d.SelfStakeBucketIdx}
	}
	if grant.Covers(id, &g.Guard, changed, buckets...) {
		return nil
	}
	if changed & ^auth.fields == 0 {
		return nil
	}
	return candguard.ErrCandidateGuarded
}
func (csm *candSM) upsertCandidateAuthorized(d *Candidate, grant *candguard.Grant, auth candProtocolAuth) error {
	if err := csm.checkCandidateWrite(d, grant, auth); err != nil {
		return err
	}
	if err := csm.checkSelfStakeWrite(d); err != nil {
		return err
	}
	trial := csm.candCenter.Clone()
	if err := trial.Upsert(d); err != nil {
		return err
	}
	// Write before publishing to the shared view; callers snapshot both for multi-write operations.
	if _, err := csm.StateManager.PutState(d, protocol.NamespaceOption(_candidateNameSpace), protocol.KeyOption(d.GetIdentifier().Bytes())); err != nil {
		return err
	}
	return csm.candCenter.Upsert(d)
}
func rejectCandidateGuard(ctx context.Context, csm CandidateStateManager, c *Candidate) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA || c == nil {
		return nil
	}
	_, err := ReadCandidateGuard(csm.SR(), candidateID(c))
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil
	}
	if err != nil {
		return err
	}
	return candguard.ErrCandidateGuarded
}
func (p *Protocol) ensureProtectedBucketIndex(ctx context.Context, sm protocol.StateManager) error {
	meta, err := ReadProtectedBucketMeta(sm)
	if err == nil && meta != nil && meta.Version >= 1 {
		return nil
	}
	if err != nil && errors.Cause(err) != state.ErrStateNotExist {
		return err
	}
	entries, err := ListCandidateGuards(sm)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		for _, idx := range entry.Record.ProtectedSelfStakeBuckets {
			if err := PutProtectedBucket(sm, idx, &ProtectedBucketRecord{CandidateID: entry.CandidateID}); err != nil {
				return err
			}
		}
	}
	return PutProtectedBucketMeta(sm, &ProtectedBucketMetaRecord{Version: 1})
}

func protectedCandidateBucket(sr protocol.StateReader, index uint64) (*CandidateGuardEntry, error) {
	if rec, err := ReadProtectedBucket(sr, index); err == nil && rec != nil {
		g, gerr := ReadCandidateGuard(sr, rec.CandidateID)
		if gerr == nil && g != nil {
			for _, i := range g.ProtectedSelfStakeBuckets {
				if i == index {
					return &CandidateGuardEntry{CandidateID: rec.CandidateID, Record: *g}, nil
				}
			}
		} else if errors.Cause(gerr) != state.ErrStateNotExist {
			return nil, gerr
		}
	} else if err != nil && errors.Cause(err) != state.ErrStateNotExist {
		return nil, err
	}
	if meta, err := ReadProtectedBucketMeta(sr); err == nil && meta != nil && meta.Version >= 1 {
		return nil, nil
	} else if err != nil && errors.Cause(err) != state.ErrStateNotExist {
		return nil, err
	}
	entries, err := ListCandidateGuards(sr)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		for _, i := range entry.Record.ProtectedSelfStakeBuckets {
			if i == index {
				return &entry, nil
			}
		}
	}
	return nil, nil
}
func (csm *candSM) checkCandidateBucketWrite(index uint64, prior, next *VoteBucket, auth bucketAuth) error {
	if !csm.candidateGuardEnforced || auth.protocolCandRelease {
		return nil
	}
	e, err := protectedCandidateBucket(csm.StateManager, index)
	if err != nil || e == nil {
		return err
	}
	if next != nil && prior != nil && changedFields(prior, next)&^fieldStakedAmount == 0 &&
		(next.StakedAmount.Cmp(prior.StakedAmount) >= 0 || (auth.protocolSlash && next.StakedAmount.Cmp(prior.StakedAmount) <= 0 && next.StakedAmount.Sign() >= 0)) {
		return nil
	}
	return candguard.ErrCandidateGuarded
}

func upsertCandidateAccounting(csm CandidateStateManager, c *Candidate) error {
	if concrete, ok := csm.(*candSM); ok && concrete.candidateGuardEnforced {
		_, err := ReadCandidateGuard(csm.SR(), candidateID(c))
		if errors.Cause(err) == state.ErrStateNotExist {
			return csm.Upsert(c)
		}
		if err != nil {
			return err
		}
		return concrete.upsertCandidateAuthorized(c, nil, candProtocolAuth{fields: candguard.FieldAccounting})
	}
	return csm.Upsert(c)
}

// PutState also protects callers using the shared manager's direct state API.
func (csm *candSM) PutState(v interface{}, opts ...protocol.StateOption) (uint64, error) {
	if !csm.candidateGuardEnforced {
		return csm.StateManager.PutState(v, opts...)
	}
	cfg, err := protocol.CreateStateConfig(opts...)
	if err != nil {
		return 0, err
	}
	if c, ok := v.(*Candidate); ok {
		if cfg.Namespace != _candidateNameSpace || !bytes.Equal(cfg.Key, c.GetIdentifier().Bytes()) {
			return 0, candguard.ErrGuardScope
		}
		if err := csm.checkCandidateWrite(c, nil, candProtocolAuth{}); err != nil {
			return 0, err
		}
	}
	if cfg.Namespace == _stakingNameSpace && len(cfg.Key) == 1 && cfg.Key[0] == _emergencyElectionFreeze {
		return 0, candguard.ErrCandidateGuarded
	}
	if cfg.Namespace == _stakingNameSpace && len(cfg.Key) == 9 {
		index := binary.BigEndian.Uint64(cfg.Key[1:])
		switch cfg.Key[0] {
		case _bucket:
			if next, ok := v.(*VoteBucket); ok {
				prior, err := csm.NativeBucket(index)
				if err != nil && errors.Cause(err) != state.ErrStateNotExist {
					return 0, err
				}
				if err := csm.checkCandidateBucketWrite(index, prior, next, legacyAuth); err != nil {
					return 0, err
				}
			}
		case _endorsement:
			entry, err := protectedCandidateBucket(csm.StateManager, index)
			if err != nil {
				return 0, err
			}
			if entry != nil {
				return 0, candguard.ErrCandidateGuarded
			}
		}
	}
	return csm.StateManager.PutState(v, opts...)
}

// DelState protects direct deletions through the shared mutation layer.
func (csm *candSM) DelState(opts ...protocol.StateOption) (uint64, error) {
	if !csm.candidateGuardEnforced {
		return csm.StateManager.DelState(opts...)
	}
	cfg, err := protocol.CreateStateConfig(opts...)
	if err != nil {
		return 0, err
	}
	if cfg.Namespace == _candidateNameSpace && len(cfg.Key) == 20 {
		id, err := address.FromBytes(cfg.Key)
		if err != nil {
			return 0, err
		}
		if err := csm.rejectCandidateMutation(csm.GetByIdentifier(id)); err != nil {
			return 0, err
		}
	}
	if cfg.Namespace == _stakingNameSpace && len(cfg.Key) == 1 && cfg.Key[0] == _emergencyElectionFreeze {
		return 0, candguard.ErrCandidateGuarded
	}
	if cfg.Namespace == _stakingNameSpace && len(cfg.Key) == 9 && (cfg.Key[0] == _bucket || cfg.Key[0] == _endorsement) {
		entry, err := protectedCandidateBucket(csm.StateManager, binary.BigEndian.Uint64(cfg.Key[1:]))
		if err != nil {
			return 0, err
		}
		if entry != nil {
			return 0, candguard.ErrCandidateGuarded
		}
	}
	return csm.StateManager.DelState(opts...)
}

func upsertCandidateSchedule(csm CandidateStateManager, c *Candidate) error {
	if concrete, ok := csm.(*candSM); ok && concrete.candidateGuardEnforced {
		return concrete.upsertCandidateAuthorized(c, nil, candProtocolAuth{fields: candguard.FieldDeactivatedAt})
	}
	return csm.Upsert(c)
}

func (csm *candSM) rejectCandidateMutation(c *Candidate) error {
	if !csm.candidateGuardEnforced || c == nil {
		return nil
	}
	_, err := ReadCandidateGuard(csm.StateManager, candidateID(c))
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil
	}
	if err != nil {
		return err
	}
	return candguard.ErrCandidateGuarded
}

// Candidate-specific status codes are not allocated by IIP-66. Until the
// integration assigns them, use the existing generic failure status; never
// classify deterministic guard rejection as a backend failure.
func candidateGuardReceiptError(err error) error {
	for _, entry := range []struct {
		target error
		status iotextypes.ReceiptStatus
	}{
		{candguard.ErrCandidateGuarded, iotextypes.ReceiptStatus_Failure},
		{candguard.ErrCandidateNotGuarded, iotextypes.ReceiptStatus_Failure},
		{candguard.ErrDuplicateCandidatePQKey, iotextypes.ReceiptStatus_Failure},
		{candguard.ErrGuardMismatch, iotextypes.ReceiptStatus_ErrGuardMismatch},
		{candguard.ErrGuardSignature, iotextypes.ReceiptStatus_ErrGuardSignature},
		{candguard.ErrGuardScope, iotextypes.ReceiptStatus_ErrGuardScope},
	} {
		if errors.Is(err, entry.target) {
			return &handleError{err: err, failureStatus: entry.status}
		}
	}
	return err
}
