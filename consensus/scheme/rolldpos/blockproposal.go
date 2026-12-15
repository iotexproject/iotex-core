// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"github.com/pkg/errors"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"google.golang.org/protobuf/proto"
)

type blockProposal struct {
	block       *block.Block
	proofOfLock []*endorsement.Endorsement
	// wireProofOfLock preserves multiplicity/order for the signed proposal hash.
	// Duplicates share a decoded endorsement but remain visible to structural checks.
	wireProofOfLock []*endorsement.Endorsement
}

// validateProposalFooter requires proposals to leave finalization to consensus.
// Proof-of-lock endorsements belong to blockProposal.proofOfLock, not the footer.
func validateProposalFooter(blk *block.Block) error {
	if len(blk.Endorsements()) > 0 || !blk.CommitTime().IsZero() {
		return errors.New("block proposal must have an empty footer")
	}
	return nil
}

func newBlockProposal(blk *block.Block, pol []*endorsement.Endorsement) *blockProposal {
	return &blockProposal{
		block:       blk,
		proofOfLock: pol,
	}
}

func (bp *blockProposal) Height() uint64 {
	return bp.block.Height()
}

func (bp *blockProposal) Proto() (*iotextypes.BlockProposal, error) {
	bPb := bp.block.ConvertToBlockPb()
	endorsements := []*iotextypes.Endorsement{}
	pol := bp.proofOfLock
	if bp.wireProofOfLock != nil {
		pol = bp.wireProofOfLock
	}
	normalized := make(map[*endorsement.Endorsement]*iotextypes.Endorsement)
	for _, en := range pol {
		pb, ok := normalized[en]
		if !ok {
			pb = en.Proto()
			normalized[en] = pb
		}
		endorsements = append(endorsements, pb)
	}
	return &iotextypes.BlockProposal{
		Block:        bPb,
		Endorsements: endorsements,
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
	// Keep decoding compatible with historical proposals. Live proof verification
	// checks distinct endorsements before verifying any signatures.
	blk, err := deserializer.FromBlockProto(msg.GetBlock())
	if err != nil {
		return err
	}
	bp.block = blk
	bp.proofOfLock = []*endorsement.Endorsement{}
	bp.wireProofOfLock = make([]*endorsement.Endorsement, 0, len(msg.Endorsements))
	var decoder endorsement.ProtoDecoder
	seen := make(map[string]struct{})
	newest := make(map[string]*endorsement.Endorsement)
	for _, ePb := range msg.Endorsements {
		en, duplicate, err := decoder.Decode(ePb)
		if err != nil {
			return err
		}
		bp.wireProofOfLock = append(bp.wireProofOfLock, en)
		if !duplicate {
			// Compare decoded keys: the 64- and 65-byte encodings identify
			// the same signer. Preserve wire multiplicity for the signed hash.
			canonical, err := proto.Marshal(en.Proto())
			if err != nil {
				return err
			}
			key := string(canonical)
			signer := en.Endorser().HexString()
			latest := newest[signer]
			// Preserve an expired duplicate after a newer endorsement, just
			// as ProtoDecoder does, so historical validation still rejects it.
			if _, exists := seen[key]; !exists || (latest != nil && latest.Timestamp().After(en.Timestamp())) {
				seen[key] = struct{}{}
				bp.proofOfLock = append(bp.proofOfLock, en)
			}
			if latest == nil || en.Timestamp().After(latest.Timestamp()) {
				newest[signer] = en
			}
		}
	}
	return nil
}
