// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"time"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
)

// EndorsedConsensusMessage is an endorsement on document
type EndorsedConsensusMessage struct {
	height          uint64
	round           uint32
	message         endorsement.Document
	endorsement     *endorsement.Endorsement
	pqEndorsement   *qcon.EndorsementV2
	epochCheckpoint *qcon.EpochFinalityCheckpoint
}

// NewEndorsedConsensusMessage creates an EndorsedConsensusMessage for an consensus vote
func NewEndorsedConsensusMessage(
	height uint64,
	message endorsement.Document,
	endorsement *endorsement.Endorsement,
) *EndorsedConsensusMessage {
	return &EndorsedConsensusMessage{
		height:      height,
		message:     message,
		endorsement: endorsement,
	}
}

// NewEndorsedConsensusMessageWithQCon creates an EndorsedConsensusMessage with IIP-66 PQ metadata.
func NewEndorsedConsensusMessageWithQCon(
	height uint64,
	round uint32,
	message endorsement.Document,
	en *endorsement.Endorsement,
	pqEn *qcon.EndorsementV2,
) *EndorsedConsensusMessage {
	var pqCopy *qcon.EndorsementV2
	if pqEn != nil {
		v := *pqEn
		pqCopy = &v
	}
	return &EndorsedConsensusMessage{
		height:        height,
		round:         round,
		message:       message,
		endorsement:   en,
		pqEndorsement: pqCopy,
	}
}

// Document returns the endorsed consensus message
func (ecm *EndorsedConsensusMessage) Document() endorsement.Document {
	return ecm.message
}

// Endorsement returns the endorsement
func (ecm *EndorsedConsensusMessage) Endorsement() *endorsement.Endorsement {
	return ecm.endorsement
}

// Height returns the height of this message
func (ecm *EndorsedConsensusMessage) Height() uint64 {
	return ecm.height
}

// Round returns the round of this message
func (ecm *EndorsedConsensusMessage) Round() uint32 {
	return ecm.round
}

// PQEndorsement returns a copy of the IIP-66 PQ endorsement, or nil.
func (ecm *EndorsedConsensusMessage) PQEndorsement() *qcon.EndorsementV2 {
	if ecm.pqEndorsement == nil {
		return nil
	}
	cp := *ecm.pqEndorsement
	return &cp
}

// EpochCheckpoint returns a copy of the optional epoch finality checkpoint, or nil.
func (ecm *EndorsedConsensusMessage) EpochCheckpoint() *qcon.EpochFinalityCheckpoint {
	if ecm.epochCheckpoint == nil {
		return nil
	}
	cp := *ecm.epochCheckpoint
	cp.Signers = append([]qcon.EpochFinalSigner(nil), ecm.epochCheckpoint.Signers...)
	return &cp
}

// SetEpochCheckpoint attaches an optional epoch finality checkpoint to the message.
func (ecm *EndorsedConsensusMessage) SetEpochCheckpoint(cp *qcon.EpochFinalityCheckpoint) {
	if cp == nil {
		ecm.epochCheckpoint = nil
		return
	}
	v := *cp
	v.Signers = append([]qcon.EpochFinalSigner(nil), cp.Signers...)
	ecm.epochCheckpoint = &v
}

// Timestamp returns the endorsement timestamp from the classical or PQ endorsement.
func (ecm *EndorsedConsensusMessage) Timestamp() time.Time {
	if ecm.endorsement != nil {
		return ecm.endorsement.Timestamp()
	}
	if ecm.pqEndorsement != nil {
		return time.Unix(0, int64(ecm.pqEndorsement.TimestampNano)).UTC()
	}
	return time.Time{}
}

// Proto converts an endorsement to endorse proto
func (ecm *EndorsedConsensusMessage) Proto() (*iotextypes.ConsensusMessage, error) {
	cmsg := &iotextypes.ConsensusMessage{
		Height: ecm.height,
		Round:  ecm.round,
	}
	if ecm.endorsement != nil {
		cmsg.Endorsement = ecm.endorsement.Proto()
	}
	if ecm.pqEndorsement != nil {
		raw, err := ecm.pqEndorsement.MarshalBinary()
		if err != nil {
			return nil, err
		}
		cmsg.PqEndorsement = raw
	}
	if ecm.epochCheckpoint != nil {
		raw, err := ecm.epochCheckpoint.MarshalBinary()
		if err != nil {
			return nil, err
		}
		cmsg.EpochCheckpoint = raw
	}
	switch message := ecm.message.(type) {
	case *ConsensusVote:
		mbp, err := message.Proto()
		if err != nil {
			return nil, err
		}
		cmsg.Msg = &iotextypes.ConsensusMessage_Vote{Vote: mbp}
	case *blockProposal:
		mbp, err := message.Proto()
		if err != nil {
			return nil, err
		}
		cmsg.Msg = &iotextypes.ConsensusMessage_BlockProposal{BlockProposal: mbp}
	default:
		return nil, errors.New("unknown consensus message type")
	}

	return cmsg, nil
}

// LoadProto creates an endorsement message from protobuf message
func (ecm *EndorsedConsensusMessage) LoadProto(msg *iotextypes.ConsensusMessage, deserializer *block.Deserializer) error {
	switch {
	case msg.GetVote() != nil:
		vote := &ConsensusVote{}
		if err := vote.LoadProto(msg.GetVote()); err != nil {
			return err
		}
		ecm.message = vote
	case msg.GetBlockProposal() != nil:
		proposal := &blockProposal{}
		if err := proposal.LoadProto(msg.GetBlockProposal(), deserializer); err != nil {
			return err
		}
		ecm.message = proposal
	default:
		return errors.New("unknown message")
	}
	ecm.height = msg.Height
	ecm.round = msg.GetRound()
	ecm.endorsement = nil
	ecm.pqEndorsement = nil
	ecm.epochCheckpoint = nil

	if len(msg.GetPqEndorsement()) > 0 {
		pq := &qcon.EndorsementV2{}
		if err := pq.UnmarshalBinary(msg.GetPqEndorsement()); err != nil {
			return err
		}
		ecm.pqEndorsement = pq
	}
	if len(msg.GetEpochCheckpoint()) > 0 {
		cp := &qcon.EpochFinalityCheckpoint{}
		if err := cp.UnmarshalBinary(msg.GetEpochCheckpoint()); err != nil {
			return err
		}
		ecm.epochCheckpoint = cp
	}
	if msg.GetEndorsement() != nil {
		ecm.endorsement = &endorsement.Endorsement{}
		if err := ecm.endorsement.LoadProto(msg.GetEndorsement()); err != nil {
			return err
		}
	} else if ecm.pqEndorsement == nil {
		return errors.New("nil endorsement")
	}

	return nil
}
