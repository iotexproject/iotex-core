// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package v4

import (
	"encoding/hex"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestBucketGuardStateContext(t *testing.T) {
	r := require.New(t)
	r.Equal("af7df262", hex.EncodeToString(_bucketGuardMethod.ID))
	r.Equal(crypto.Keccak256([]byte("bucketGuardCoSigner(uint64)"))[:4], _bucketGuardCoSignerMethod.ID)

	data, err := _bucketGuardMethod.Inputs.Pack(uint64(42))
	r.NoError(err)
	sc, err := BuildReadStateRequest(append(append([]byte{}, _bucketGuardMethod.ID...), data...))
	r.NoError(err)

	var m iotexapi.ReadStakingDataMethod
	r.NoError(proto.Unmarshal(sc.Parameters().MethodName, &m))
	r.Equal(iotexapi.ReadStakingDataMethod_BUCKET_GUARD, m.GetMethod())
	var req iotexapi.ReadStakingDataRequest
	r.NoError(proto.Unmarshal(sc.Parameters().Arguments[0], &req))
	r.EqualValues(42, req.GetBucketGuard().GetIndex())

	decode := func(g *iotextypes.BucketGuard) []interface{} {
		raw, err := proto.Marshal(g)
		r.NoError(err)
		out, err := sc.EncodeToEth(&iotexapi.ReadStateResponse{Data: raw})
		r.NoError(err)
		b, err := hex.DecodeString(out)
		r.NoError(err)
		vals, err := _bucketGuardMethod.Outputs.Unpack(b)
		r.NoError(err)
		return vals
	}
	pk := []byte{1, 2, 3}
	r.Equal([]interface{}{true, uint32(0x12), pk, uint64(2), uint64(5), uint64(100)},
		decode(&iotextypes.BucketGuard{AlgID: 0x12, PublicKey: pk, Generation: 2, Nonce: 5, BoundHeight: 100, FirstBoundHeight: 80}))
	r.Equal([]interface{}{false, uint32(0), []byte{}, uint64(3), uint64(9), uint64(0)},
		decode(&iotextypes.BucketGuard{Generation: 3, Nonce: 9}), "tombstone")
	r.Equal([]interface{}{false, uint32(0), []byte{}, uint64(0), uint64(0), uint64(0)},
		decode(&iotextypes.BucketGuard{}), "no record")
}

func TestBucketGuardCoSignerStateContext(t *testing.T) {
	r := require.New(t)
	data, err := _bucketGuardCoSignerMethod.Inputs.Pack(uint64(7))
	r.NoError(err)
	sc, err := BuildReadStateRequest(append(append([]byte{}, _bucketGuardCoSignerMethod.ID...), data...))
	r.NoError(err)

	decodeAt := func(queryHeight uint64, g *iotextypes.BucketGuard) []interface{} {
		raw, err := proto.Marshal(g)
		r.NoError(err)
		out, err := sc.EncodeToEth(&iotexapi.ReadStateResponse{
			Data:            raw,
			BlockIdentifier: &iotextypes.BlockIdentifier{Height: queryHeight},
		})
		r.NoError(err)
		b, err := hex.DecodeString(out)
		r.NoError(err)
		vals, err := _bucketGuardCoSignerMethod.Outputs.Unpack(b)
		r.NoError(err)
		return vals
	}
	pk := []byte{1, 2, 3}
	coPK := []byte{4, 5, 6}
	rec := &iotextypes.BucketGuard{
		AlgID:                0x12,
		PublicKey:            pk,
		Generation:           1,
		BoundHeight:          50,
		FirstBoundHeight:     50,
		CoSignerAlgID:        0x12,
		CoSignerPubKey:       coPK,
		CoSignerExpiryHeight: 200,
	}
	r.Equal([]interface{}{true, uint32(0x12), coPK, uint64(200)},
		decodeAt(199, rec), "active before expiry height")
	r.Equal([]interface{}{false, uint32(0x12), coPK, uint64(200)},
		decodeAt(200, rec), "passively expired at queryHeight == coSignerExpiryHeight")
	r.Equal([]interface{}{false, uint32(0), []byte{}, uint64(0)},
		decodeAt(100, &iotextypes.BucketGuard{AlgID: 0x12, PublicKey: pk}), "Scenario 1 without co-signer")
	r.Equal([]interface{}{false, uint32(0), []byte{}, uint64(0)},
		decodeAt(100, &iotextypes.BucketGuard{}), "no record")
}
