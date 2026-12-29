// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"bytes"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func TestGuardSerializeRoundTripAndCompatibility(t *testing.T) {
	pk := bytes.Repeat([]byte{0x11}, 48)
	coPk := bytes.Repeat([]byte{0x22}, 48)

	for _, tc := range []struct {
		name string
		g    Guard
	}{
		{
			"scenario-1",
			Guard{AlgID: alg, PublicKey: pk, Generation: 1, Nonce: 3, BoundHeight: 100, FirstBoundHeight: 100},
		},
		{
			"scenario-2-cosigner",
			Guard{
				AlgID: alg, PublicKey: pk, Generation: 2, Nonce: 4, BoundHeight: 200, FirstBoundHeight: 100,
				CoSignerAlgID: alg, CoSignerPubKey: coPk, CoSignerExpiryHeight: 5000,
			},
		},
		{
			"tombstone",
			Guard{Generation: 3, Nonce: 5, BoundHeight: 300},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := tc.g.Serialize()
			require.NoError(t, err)

			var got Guard
			require.NoError(t, got.Deserialize(raw))
			require.Equal(t, tc.g, got)

			// Verify wire compatibility with iotextypes.BucketGuard.
			var pb iotextypes.BucketGuard
			require.NoError(t, proto.Unmarshal(raw, &pb))
			require.Equal(t, tc.g.AlgID, pb.GetAlgID())
			require.Equal(t, tc.g.PublicKey, pb.GetPublicKey())
			require.Equal(t, tc.g.Generation, pb.GetGeneration())
			require.Equal(t, tc.g.Nonce, pb.GetNonce())
			require.Equal(t, tc.g.BoundHeight, pb.GetBoundHeight())
			require.Equal(t, tc.g.FirstBoundHeight, pb.GetFirstBoundHeight())
			require.Equal(t, tc.g.CoSignerAlgID, pb.GetCoSignerAlgID())
			require.Equal(t, tc.g.CoSignerPubKey, pb.GetCoSignerPubKey())
			require.Equal(t, tc.g.CoSignerExpiryHeight, pb.GetCoSignerExpiryHeight())
		})
	}
}

func TestGuardReadNormalizationFirstBoundHeight(t *testing.T) {
	// Simulate a pre-Draft-7 record stored without field 6 (firstBoundHeight == 0, boundHeight == 77).
	pk := bytes.Repeat([]byte{0xaa}, 48)
	legacy := Guard{AlgID: alg, PublicKey: pk, Generation: 1, Nonce: 2, BoundHeight: 77}
	raw, err := legacy.Serialize()
	require.NoError(t, err)

	var decoded Guard
	require.NoError(t, decoded.Deserialize(raw))
	require.Equal(t, uint64(77), decoded.FirstBoundHeight, "must normalize FirstBoundHeight to BoundHeight")

	// Tombstone retains FirstBoundHeight == 0.
	tomb := Guard{Generation: 2, Nonce: 3, BoundHeight: 88}
	rawTomb, err := tomb.Serialize()
	require.NoError(t, err)
	var decodedTomb Guard
	require.NoError(t, decodedTomb.Deserialize(rawTomb))
	require.Zero(t, decodedTomb.FirstBoundHeight)
}

func TestGuardRejectsNonCanonicalAndInvalidRecords(t *testing.T) {
	pk := bytes.Repeat([]byte{0x11}, 48)
	valid, err := (&Guard{AlgID: alg, PublicKey: pk, Generation: 1, BoundHeight: 10, FirstBoundHeight: 10}).Serialize()
	require.NoError(t, err)

	// Unknown field 10.
	withUnknown := append(bytes.Clone(valid), protowire.AppendVarint(protowire.AppendTag(nil, 10, protowire.VarintType), 1)...)
	require.Error(t, new(Guard).Deserialize(withUnknown))

	// Explicit default varint (field 4 = 0).
	withZero := append(bytes.Clone(valid), 4<<3, 0)
	require.Error(t, new(Guard).Deserialize(withZero))

	// Tombstone with non-zero FirstBoundHeight or co-signer fields.
	_, err = (&Guard{Generation: 1, FirstBoundHeight: 10}).Serialize()
	require.Error(t, err)
	_, err = (&Guard{Generation: 1, CoSignerAlgID: alg, CoSignerPubKey: pk, CoSignerExpiryHeight: 100}).Serialize()
	require.Error(t, err)

	// Co-signer key equal to primary key.
	_, err = (&Guard{
		AlgID: alg, PublicKey: pk, Generation: 1, BoundHeight: 10, FirstBoundHeight: 10,
		CoSignerAlgID: alg, CoSignerPubKey: pk, CoSignerExpiryHeight: 100,
	}).Serialize()
	require.Error(t, err)

	// Unadmitted algorithm (0x0002 ML-DSA-65 or 0x0022 SLH-DSA-SHAKE-192s).
	_, err = (&Guard{AlgID: 0x0022, PublicKey: pk, Generation: 1}).Serialize()
	require.Error(t, err)
}
