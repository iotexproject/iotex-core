// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"google.golang.org/protobuf/proto"
)

type blockProposal struct {
	block         *block.Block
	proofOfLock   []*endorsement.Endorsement
	pqProofOfLock []qcon.EndorsementV2
	round         uint32
	polRound      uint32
	hasPol        bool
}

func newBlockProposal(blk *block.Block, pol []*endorsement.Endorsement) *blockProposal {
	return &blockProposal{
		block:       blk,
		proofOfLock: pol,
	}
}

func newBlockProposalWithQCon(
	blk *block.Block,
	pol []*endorsement.Endorsement,
	pqPol []qcon.EndorsementV2,
	round, polRound uint32,
	hasPol bool,
) *blockProposal {
	return &blockProposal{
		block:         blk,
		proofOfLock:   pol,
		pqProofOfLock: append([]qcon.EndorsementV2(nil), pqPol...),
		round:         round,
		polRound:      polRound,
		hasPol:        hasPol,
	}
}

func (bp *blockProposal) Height() uint64 {
	return bp.block.Height()
}

func (bp *blockProposal) Proto() (*iotextypes.BlockProposal, error) {
	bPb := bp.block.ConvertToBlockPb()
	endorsements := []*iotextypes.Endorsement{}
	for _, en := range bp.proofOfLock {
		endorsements = append(endorsements, en.Proto())
	}
	var pqEndorsements [][]byte
	if len(bp.pqProofOfLock) > 0 {
		pqEndorsements = make([][]byte, 0, len(bp.pqProofOfLock))
		for _, pq := range bp.pqProofOfLock {
			raw, err := pq.MarshalBinary()
			if err != nil {
				return nil, err
			}
			pqEndorsements = append(pqEndorsements, raw)
		}
	}
	return &iotextypes.BlockProposal{
		Block:          bPb,
		Endorsements:   endorsements,
		PqEndorsements: pqEndorsements,
		Round:          bp.round,
		PolRound:       bp.polRound,
		HasPol:         bp.hasPol,
	}, nil
}

func (bp *blockProposal) Hash() ([]byte, error) {
	msg, err := bp.Proto()
	if err != nil {
		return nil, err
	}
	h := hash.Hash256b(byteutil.Must(proto.Marshal(msg)))

	return h[:], nil
}

func (bp *blockProposal) ProposerAddress() string {
	return bp.block.ProducerAddress()
}

func (bp *blockProposal) LoadProto(msg *iotextypes.BlockProposal, deserializer *block.Deserializer) error {
	blk, err := deserializer.FromBlockProto(msg.Block)
	if err != nil {
		return err
	}
	bp.block = blk
	bp.proofOfLock = []*endorsement.Endorsement{}
	for _, ePb := range msg.Endorsements {
		en := &endorsement.Endorsement{}
		if err := en.LoadProto(ePb); err != nil {
			return err
		}
		bp.proofOfLock = append(bp.proofOfLock, en)
	}
	bp.pqProofOfLock = nil
	if pqRaw := msg.GetPqEndorsements(); len(pqRaw) > 0 {
		bp.pqProofOfLock = make([]qcon.EndorsementV2, 0, len(pqRaw))
		for _, raw := range pqRaw {
			var pq qcon.EndorsementV2
			if err := pq.UnmarshalBinary(raw); err != nil {
				return err
			}
			bp.pqProofOfLock = append(bp.pqProofOfLock, pq)
		}
	}
	bp.round = msg.GetRound()
	bp.polRound = msg.GetPolRound()
	bp.hasPol = msg.GetHasPol()
	return nil
}
