package endorsement

import (
	"encoding/asn1"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestEndorsement_RejectsNilCoordinateSM2PubKey(t *testing.T) {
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

	var en Endorsement
	require.NotPanics(t, func() {
		err = en.LoadProto(&iotextypes.Endorsement{
			Timestamp: timestamppb.Now(),
			Endorser:  der,
			Signature: make([]byte, 65),
		})
		require.ErrorContains(t, err, "invalid endorser public key")
		require.Nil(t, en.Endorser())
	})
}
