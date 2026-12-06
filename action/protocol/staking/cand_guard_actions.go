// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"encoding/binary"
	"strconv"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/state"
)

func (p *Protocol) validateBindCandidateGuard(ctx context.Context, elp action.Envelope) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		return errors.Wrap(action.ErrInvalidAct, "candidate guard is disabled")
	}
	return checkGuardEnvelope(elp)
}

func (p *Protocol) validateGuardedCandidateOp(ctx context.Context, elp action.Envelope, act *action.GuardedCandidateOp) error {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if !featureCtx.EnableQConStageA {
		return errors.Wrap(action.ErrInvalidAct, "candidate guard is disabled")
	}
	if err := checkGuardEnvelope(elp); err != nil {
		return err
	}
	op := act.Guard()
	if op.Op == candguard.OpUpdateProfile {
		if op.Name != "" && !action.IsValidCandidateName(op.Name) {
			return action.ErrInvalidCanName
		}
		if len(op.BLSPubKey) > 0 && featureCtx.EnableQConPure {
			return errors.Wrap(action.ErrInvalidAct, "BLS pubkey is disabled in QConPure")
		}
	}
	return nil
}

func (p *Protocol) validateSubmitEpochCheckpoint(ctx context.Context, elp action.Envelope) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		return errors.Wrap(action.ErrInvalidAct, "epoch checkpoint is disabled")
	}
	return checkGuardEnvelope(elp)
}

func (p *Protocol) handleSubmitEpochCheckpoint(ctx context.Context, act *action.SubmitEpochCheckpoint, csm CandidateStateManager) ([]*action.Log, error) {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		return nil, errors.Wrap(action.ErrInvalidAct, "epoch checkpoint is disabled")
	}
	cp := act.Checkpoint()
	raw, err := cp.MarshalBinary()
	if err != nil || cp.EpochNum == 0 || cp.TerminalHeight == 0 {
		return nil, &handleError{
			err:           errors.Wrap(candguard.ErrGuardScope, "invalid epoch finality checkpoint"),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardScope,
		}
	}
	existing, err := ReadEpochCheckpoint(csm.SR(), cp.EpochNum)
	switch {
	case err == nil:
		if bytes.Equal(existing.Checkpoint, raw) {
			return nil, nil
		}
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "conflicting checkpoint for epoch %d", cp.EpochNum),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	case errors.Cause(err) != state.ErrStateNotExist:
		return nil, err
	}
	rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx))
	if rp == nil {
		return nil, errors.New("missing epoch protocol")
	}
	startHeight := rp.GetEpochHeight(cp.EpochNum)
	endHeight := rp.GetEpochLastBlockHeight(cp.EpochNum)
	if cp.TerminalHeight != endHeight {
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "terminal height %d != epoch %d end height %d", cp.TerminalHeight, cp.EpochNum, endHeight),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	}
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if cp.TerminalHeight >= blkCtx.BlockHeight {
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "epoch %d terminal height %d is not finalized at height %d", cp.EpochNum, cp.TerminalHeight, blkCtx.BlockHeight),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	}
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	if bcCtx.GetBlockHash == nil {
		return nil, errors.New("block hash lookup is unavailable")
	}
	termHash, err := bcCtx.GetBlockHash(cp.TerminalHeight)
	if err != nil {
		return nil, err
	}
	if [32]byte(termHash) != cp.TerminalBlockHash {
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "terminal block hash mismatch for height %d", cp.TerminalHeight),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	}
	committee, err := p.epochCommitteeSnapshot(ctx, csm, cp.EpochNum, startHeight, endHeight)
	if err != nil {
		return nil, err
	}
	if err := qcon.VerifyEpochFinalityCheckpoint(qconDomain(ctx), committee, cp); err != nil {
		return nil, &handleError{
			err:           errors.Wrap(candguard.ErrGuardSignature, err.Error()),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardSignature,
		}
	}
	if err := PutEpochCheckpoint(csm.SM(), cp.EpochNum, &StoredEpochCheckpoint{StoredEpochCheckpoint: candguard.StoredEpochCheckpoint{Checkpoint: raw}}); err != nil {
		return nil, err
	}
	return p.epochCheckpointEvent(ctx, cp), nil
}

func (p *Protocol) epochCommitteeSnapshot(ctx context.Context, csm CandidateStateManager, epochNum, startHeight, endHeight uint64) (*qcon.CommitteeSnapshot, error) {
	pollProto, ok := protocol.MustGetRegistry(ctx).Find("poll")
	if !ok {
		return nil, errors.New("missing poll protocol")
	}
	data, _, err := pollProto.ReadState(ctx, csm.SR(), []byte("ActiveBlockProducersByEpoch"), []byte(strconv.FormatUint(epochNum, 10)))
	if err != nil {
		return nil, err
	}
	var cands state.CandidateList
	if err := cands.Deserialize(data); err != nil {
		return nil, err
	}
	if len(cands) != 24 {
		return nil, &handleError{
			err:           errors.Wrapf(candguard.ErrGuardMismatch, "epoch %d active delegate count %d != 24", epochNum, len(cands)),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardMismatch,
		}
	}
	snap := &qcon.CommitteeSnapshot{
		Epoch:       epochNum,
		StartHeight: startHeight,
		EndHeight:   endHeight,
		Members:     make([]qcon.CommitteeMember, 0, len(cands)),
	}
	for _, cand := range cands {
		var sc *Candidate
		if cand.Identity != "" {
			idAddr, err := address.FromString(cand.Identity)
			if err != nil {
				return nil, err
			}
			sc = csm.GetByIdentifier(idAddr)
		}
		if sc == nil && cand.Address != "" {
			opAddr, err := address.FromString(cand.Address)
			if err != nil {
				return nil, err
			}
			if sc = csm.GetByIdentifier(opAddr); sc == nil {
				sc = csm.GetByOperator(opAddr)
			}
		}
		if sc == nil {
			return nil, errCandNotExist
		}
		cid := candidateID(sc)
		g, err := ReadCandidateGuard(csm.SR(), cid)
		if errors.Cause(err) == state.ErrStateNotExist {
			return nil, &handleError{
				err:           errors.Wrapf(candguard.ErrCandidateNotGuarded, "delegate %s is not guarded", sc.GetIdentifier().String()),
				failureStatus: iotextypes.ReceiptStatus_Failure,
			}
		}
		if err != nil {
			return nil, err
		}
		snap.Members = append(snap.Members, qcon.CommitteeMember{
			CandidateID:          cid,
			OperatorAddr:         rawAddress(sc.Operator),
			RewardAddr:           rawAddress(sc.Reward),
			RewardAddressUpdated: sc.RewardAddressUpdated,
			Guard:                &g.Guard,
		})
	}
	if err := snap.Validate(); err != nil {
		return nil, &handleError{
			err:           errors.Wrap(candguard.ErrGuardScope, err.Error()),
			failureStatus: iotextypes.ReceiptStatus_ErrGuardScope,
		}
	}
	return snap, nil
}

// EpochCheckpointSubmitted(uint64,uint64,bytes32,bytes32,bytes32,uint32)
func (p *Protocol) epochCheckpointEvent(ctx context.Context, cp *qcon.EpochFinalityCheckpoint) []*action.Log {
	sig := crypto.Keccak256([]byte("EpochCheckpointSubmitted(uint64,uint64,bytes32,bytes32,bytes32,uint32)"))
	var epochTopic hash.Hash256
	binary.BigEndian.PutUint64(epochTopic[24:], cp.EpochNum)

	var data []byte
	termWord := make([]byte, 32)
	binary.BigEndian.PutUint64(termWord[24:], cp.TerminalHeight)
	data = append(data, termWord...)
	data = append(data, cp.EpochStateCommitment[:]...)
	data = append(data, cp.NextEpochCommitteeRoot[:]...)
	signerWord := make([]byte, 32)
	binary.BigEndian.PutUint32(signerWord[28:], uint32(len(cp.Signers)))
	data = append(data, signerWord...)

	r := newReceiptLog(p.addr.String())
	r.AddEvent(action.Topics{hash.BytesToHash256(sig), epochTopic, hash.BytesToHash256(cp.TerminalBlockHash[:])}, data)
	return r.Build(ctx, nil)
}
