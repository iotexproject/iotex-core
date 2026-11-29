// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package endorsement

import (
	"bytes"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestEndorsement_LoadProto_Nil(t *testing.T) {
	r := require.New(t)
	en := &Endorsement{}
	r.NotPanics(func() {
		err := en.LoadProto(nil)
		r.Error(err)
	})
}

func TestEndorsement_LoadProto_RoundTrip(t *testing.T) {
	r := require.New(t)
	priKey := identityset.PrivateKey(0)
	sig := []byte("signature")
	now := time.Now()

	original := NewEndorsement(now, priKey.PublicKey(), sig)
	pb := original.Proto()

	loaded := &Endorsement{}
	r.NoError(loaded.LoadProto(pb))
	r.True(now.Equal(loaded.Timestamp()))
	r.Equal(priKey.PublicKey().HexString(), loaded.Endorser().HexString())
	r.Equal(0, bytes.Compare(sig, loaded.Signature()))
}

func TestEndorsement_LoadProto_InvalidEndorser(t *testing.T) {
	r := require.New(t)
	en := &Endorsement{}
	err := en.LoadProto(&iotextypes.Endorsement{
		// Timestamp left zero is valid (encodes epoch); Endorser bytes are garbage.
		Endorser: []byte{0x01, 0x02, 0x03},
	})
	r.Error(err)
}

func TestVerifyEndorsementNilInputs(t *testing.T) {
	require.False(t, VerifyEndorsement(nil, nil))
	require.False(t, VerifyEndorsement(nil, &Endorsement{}))
	require.False(t, VerifyEndorsement(testDocument{}, nil))
	require.False(t, VerifyEndorsement(testDocument{}, &Endorsement{}))
}

type testDocument struct{}

func (testDocument) Hash() ([]byte, error) { return []byte("document"), nil }

func TestProtoDecoder(t *testing.T) {
	seed := NewEndorsement(time.Unix(10, 20), identityset.PrivateKey(0).PublicKey(), []byte("signature")).Proto()
	var decoder ProtoDecoder
	first, duplicate, err := decoder.Decode(seed)
	require.NoError(t, err)
	require.False(t, duplicate)
	for i := 0; i < 10000; i++ {
		en, duplicate, err := decoder.Decode(proto.Clone(seed).(*iotextypes.Endorsement))
		require.NoError(t, err)
		require.True(t, duplicate)
		require.Same(t, first, en)
	}
	require.Len(t, decoder.seen, 1)
	for _, mutate := range []func(*iotextypes.Endorsement){
		func(pb *iotextypes.Endorsement) { pb.Timestamp.Seconds++ },
		func(pb *iotextypes.Endorsement) { pb.Timestamp.Nanos++ },
		func(pb *iotextypes.Endorsement) { pb.Endorser = identityset.PrivateKey(1).PublicKey().Bytes() },
		func(pb *iotextypes.Endorsement) { pb.Signature = []byte("different") },
	} {
		pb := proto.Clone(seed).(*iotextypes.Endorsement)
		mutate(pb)
		_, duplicate, err := decoder.Decode(pb)
		require.NoError(t, err)
		require.False(t, duplicate)
	}
	for _, pb := range []*iotextypes.Endorsement{nil, {}, {Timestamp: seed.Timestamp, Endorser: []byte("invalid")}} {
		for i := 0; i < 2; i++ {
			_, duplicate, err := decoder.Decode(pb)
			require.Error(t, err)
			require.False(t, duplicate)
		}
	}
}

func TestProtoDecoderPreservesExpiredDuplicate(t *testing.T) {
	old := NewEndorsement(time.Unix(10, 0), identityset.PrivateKey(0).PublicKey(), nil).Proto()
	newer := NewEndorsement(time.Unix(11, 0), identityset.PrivateKey(0).PublicKey(), nil).Proto()
	var decoder ProtoDecoder
	first, skip, err := decoder.Decode(old)
	require.NoError(t, err)
	require.False(t, skip)
	_, skip, err = decoder.Decode(newer)
	require.NoError(t, err)
	require.False(t, skip)
	repeated, skip, err := decoder.Decode(old)
	require.NoError(t, err)
	require.False(t, skip, "validation must still reject the expired endorsement")
	require.Same(t, first, repeated)
}
