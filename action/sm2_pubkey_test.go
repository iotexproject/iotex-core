package action

import (
	"encoding/asn1"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
)

func malformedSM2DER(t *testing.T) []byte {
	t.Helper()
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
	return der
}

func TestSealedEnvelope_RejectsNilCoordinateSM2PubKey(t *testing.T) {
	der := malformedSM2DER(t)
	pbAct := &iotextypes.Action{
		Core: &iotextypes.ActionCore{
			Version:  1,
			Nonce:    1,
			GasLimit: 21000,
			GasPrice: "1000000000000",
			Action: &iotextypes.ActionCore_Transfer{
				Transfer: &iotextypes.Transfer{
					Amount:    "1",
					Recipient: "io1qyqsyqcyq5narhppdgcpjcqplr4apfuugfc5p4",
				},
			},
		},
		SenderPubKey: der,
		Signature:    make([]byte, 65),
		Encoding:     iotextypes.Encoding_IOTEX_PROTOBUF,
	}

	require.NotPanics(t, func() {
		_, err := (&Deserializer{}).SetEvmNetworkID(4689).ActionToSealedEnvelope(pbAct)
		require.ErrorIs(t, err, ErrInvalidSender)
	})

	pbAct.Encoding = iotextypes.Encoding_ETHEREUM_EIP155
	require.NotPanics(t, func() {
		_, err := (&Deserializer{}).SetEvmNetworkID(4689).ActionToSealedEnvelope(pbAct)
		require.ErrorIs(t, err, ErrInvalidSender)
	})
}
