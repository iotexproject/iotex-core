package block

import (
	"encoding/asn1"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestHeader_RejectsNilCoordinateSM2PubKey(t *testing.T) {
	type algID struct {
		Algorithm asn1.ObjectIdentifier
	}
	type spki struct {
		Algo      algID
		BitString asn1.BitString
	}
	der, err := asn1.Marshal(spki{
		Algo:      algID{Algorithm: asn1.ObjectIdentifier{1, 2, 840, 10045, 2, 1}},
		BitString: asn1.BitString{Bytes: []byte{0x04}, BitLength: 8},
	})
	require.NoError(t, err)

	var h Header
	require.NotPanics(t, func() {
		err = h.LoadFromBlockHeaderProto(&iotextypes.BlockHeader{
			Core: &iotextypes.BlockHeaderCore{
				Version:   1,
				Height:    1,
				Timestamp: timestamppb.Now(),
			},
			ProducerPubkey: der,
			Signature:      make([]byte, 65),
		})
		require.ErrorContains(t, err, "invalid producer public key")
	})
}
