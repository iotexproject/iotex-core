// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"google.golang.org/protobuf/proto"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestNewBlockProposal(t *testing.T) {
	require := require.New(t)
	bp := newBlockProposal(nil, nil)
	require.NotNil(bp)
	require.Panics(func() { bp.Height() }, "block is nil")
	require.Panics(func() { bp.Proto() }, "block is nil")
	require.Panics(func() { bp.Hash() }, "block is nil")
	require.Panics(func() { bp.ProposerAddress() }, "block is nil")
	b := getBlock(t)
	bp2 := newBlockProposal(&b, nil)
	require.NotNil(bp2)
	require.Equal(uint64(123), bp2.Height())
	require.Equal(identityset.Address(0).String(), bp2.ProposerAddress())

	h, err := bp2.Hash()
	require.NoError(err)
	require.Equal(32, len(h))

	pro, err := bp2.Proto()
	require.NoError(err)

	bp3 := newBlockProposal(nil, nil)
	require.NoError(bp3.LoadProto(pro, block.NewDeserializer(0)))
	pro3, err := bp3.Proto()
	require.NoError(err)
	require.EqualValues(pro, pro3)
}
func getBlock(t *testing.T) block.Block {
	require := require.New(t)
	ts := &timestamppb.Timestamp{Seconds: 10, Nanos: 10}
	hcore := &iotextypes.BlockHeaderCore{
		Version:          1,
		Height:           123,
		Timestamp:        ts,
		PrevBlockHash:    []byte(""),
		TxRoot:           []byte(""),
		DeltaStateDigest: []byte(""),
		ReceiptRoot:      []byte(""),
	}
	header := block.Header{}
	require.NoError(header.LoadFromBlockHeaderProto(&iotextypes.BlockHeader{Core: hcore, ProducerPubkey: identityset.PrivateKey(0).PublicKey().Bytes()}))

	b := block.Block{Header: header}
	return b
}

func TestProposalLoadProtoDuplicateEndorsements(t *testing.T) {
	blk := getBlock(t)
	original := newBlockProposal(&blk, nil)
	en := endorsement.NewEndorsement(time.Unix(10, 20), identityset.PrivateKey(0).PublicKey(), []byte("signature"))
	for i := 0; i < 10000; i++ {
		original.proofOfLock = append(original.proofOfLock, en)
	}
	pb, err := original.Proto()
	require.NoError(t, err)
	// Model unmarshaled wire entries, which have distinct pointers.
	for i, en := range pb.Endorsements {
		pb.Endorsements[i] = proto.Clone(en).(*iotextypes.Endorsement)
	}
	var decoded blockProposal
	require.NoError(t, decoded.LoadProto(pb, block.NewDeserializer(0)))
	require.Len(t, decoded.proofOfLock, 1)
	for _, en := range decoded.wireProofOfLock {
		require.Same(t, decoded.proofOfLock[0], en)
	}
	want, err := original.Hash()
	require.NoError(t, err)
	got, err := decoded.Hash()
	require.NoError(t, err)
	require.Equal(t, want, got)
	roundTrip, err := decoded.Proto()
	require.NoError(t, err)
	require.True(t, proto.Equal(pb, roundTrip))
	// A distinct malformed entry cannot be hidden by the duplicate cache.
	pb.Endorsements = append(pb.Endorsements, &iotextypes.Endorsement{Timestamp: en.Proto().Timestamp, Endorser: []byte("invalid")})
	require.Error(t, decoded.LoadProto(pb, block.NewDeserializer(0)))
}

func TestProposalPreservesExpiredDuplicate(t *testing.T) {
	blk := getBlock(t)
	old := endorsement.NewEndorsement(time.Unix(10, 0), identityset.PrivateKey(0).PublicKey(), nil)
	newer := endorsement.NewEndorsement(time.Unix(11, 0), identityset.PrivateKey(0).PublicKey(), nil)
	bp := newBlockProposal(&blk, []*endorsement.Endorsement{old, newer, old})
	pb, err := bp.Proto()
	require.NoError(t, err)
	var decoded blockProposal
	require.NoError(t, decoded.LoadProto(pb, block.NewDeserializer(0)))
	require.Len(t, decoded.proofOfLock, 3, "retain the expired duplicate for consensus validation")
	require.Same(t, decoded.proofOfLock[0], decoded.proofOfLock[2])
}
