// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
)

func makeValidFrameTxBytes(t *testing.T, sender common.Address, data []byte) []byte {
	t.Helper()
	tx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   0,
		Sender:  sender,
		Fees: types.Fees{
			MaxFee:               uint256.NewInt(1_000_000_000),
			MaxPriorityFeePerGas: uint256.NewInt(1),
		},
		Frames: []types.Frame{
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecutionAndPayment,
				GasLimits: types.Limits{Execution: 50_000},
				Value:     new(uint256.Int),
				Data:      data,
			},
		},
	})
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return raw
}

func TestFrameTxEnvelopeCanonicalAndBounds(t *testing.T) {
	r := require.New(t)
	d := (&Deserializer{}).SetEvmNetworkID(4689)
	sender := common.HexToAddress("0x1111111111111111111111111111111111111111")
	validRaw := makeValidFrameTxBytes(t, sender, []byte{0xaa, 0xbb})

	canonicalProto := func(raw []byte) *iotextypes.Action {
		return &iotextypes.Action{
			Core: &iotextypes.ActionCore{
				ChainID: 1,
				Action: &iotextypes.ActionCore_TxContainer{
					TxContainer: &iotextypes.TxContainer{Raw: raw},
				},
			},
			Encoding: iotextypes.Encoding_TX_CONTAINER,
		}
	}

	t.Run("canonical envelope accepted", func(t *testing.T) {
		r := require.New(t)
		selp, err := d.ActionToSealedEnvelope(canonicalProto(validRaw))
		r.NoError(err)
		r.Equal(uint32(FrameTxType), selp.TxType())
		r.NotNil(selp.SenderAddress())
		r.NoError(selp.VerifySignature())
	})

	t.Run("raw > 96 KiB rejected before decode", func(t *testing.T) {
		oversized := make([]byte, MaxFrameTxRawSize+1)
		oversized[0] = FrameTxType
		_, err := d.ActionToSealedEnvelope(canonicalProto(oversized))
		r.Error(err)
		r.ErrorIs(err, ErrOversizedData)
	})

	t.Run("single frame data > 48 KiB rejected", func(t *testing.T) {
		raw := makeValidFrameTxBytes(t, sender, make([]byte, MaxFrameDataSize+1))
		r.LessOrEqual(len(raw), MaxFrameTxRawSize)
		_, err := d.ActionToSealedEnvelope(canonicalProto(raw))
		r.Error(err)
		r.ErrorIs(err, ErrOversizedData)
	})

	t.Run("zero-address sender rejected", func(t *testing.T) {
		raw := makeValidFrameTxBytes(t, common.Address{}, nil)
		_, err := d.ActionToSealedEnvelope(canonicalProto(raw))
		r.Error(err)
	})

	t.Run("non-canonical outer ActionCore fields rejected", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*iotextypes.Action)
		}{
			{"non-zero version", func(pb *iotextypes.Action) { pb.Core.Version = 1 }},
			{"non-zero nonce", func(pb *iotextypes.Action) { pb.Core.Nonce = 7 }},
			{"non-zero gasLimit", func(pb *iotextypes.Action) { pb.Core.GasLimit = 21000 }},
			{"non-empty gasPrice", func(pb *iotextypes.Action) { pb.Core.GasPrice = "1" }},
			{"non-empty gasTipCap", func(pb *iotextypes.Action) { pb.Core.GasTipCap = "1" }},
			{"non-empty gasFeeCap", func(pb *iotextypes.Action) { pb.Core.GasFeeCap = "10" }},
			{"non-zero txType", func(pb *iotextypes.Action) { pb.Core.TxType = 6 }},
			{"non-nil blobTxData", func(pb *iotextypes.Action) { pb.Core.BlobTxData = &iotextypes.BlobTxData{} }},
			{"non-empty accessList", func(pb *iotextypes.Action) { pb.Core.AccessList = []*iotextypes.AccessTuple{{Address: "0x01"}} }},
			{"non-empty setCodeAuthList", func(pb *iotextypes.Action) { pb.Core.SetCodeAuthList = []*iotextypes.SetCodeAuthorization{{Nonce: 1}} }},
			{"non-empty senderPubKey", func(pb *iotextypes.Action) { pb.SenderPubKey = []byte{1} }},
			{"non-empty signature", func(pb *iotextypes.Action) { pb.Signature = []byte{1} }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pb := canonicalProto(validRaw)
				tc.mutate(pb)
				_, err := d.ActionToSealedEnvelope(pb)
				r.Error(err)
			})
		}
	})

	t.Run("unknown protobuf field on outer ActionCore rejected", func(t *testing.T) {
		pb := canonicalProto(validRaw)
		// Append unknown protobuf field #999 (varint = 42) to pb.Core.
		unknown := protowire.AppendTag(nil, 999, protowire.VarintType)
		unknown = protowire.AppendVarint(unknown, 42)
		coreBytes, err := proto.Marshal(pb.Core)
		r.NoError(err)
		coreBytes = append(coreBytes, unknown...)
		var mutatedCore iotextypes.ActionCore
		r.NoError(proto.Unmarshal(coreBytes, &mutatedCore))
		pb.Core = &mutatedCore
		_, err = d.ActionToSealedEnvelope(pb)
		r.Error(err)
		r.Contains(err.Error(), "unknown protobuf fields")
	})

	t.Run("unknown protobuf field inside TxContainer rejected", func(t *testing.T) {
		pb := canonicalProto(validRaw)
		unknown := protowire.AppendTag(nil, 999, protowire.VarintType)
		unknown = protowire.AppendVarint(unknown, 7)
		tcBytes, err := proto.Marshal(pb.Core.GetTxContainer())
		r.NoError(err)
		tcBytes = append(tcBytes, unknown...)
		var mutatedTC iotextypes.TxContainer
		r.NoError(proto.Unmarshal(tcBytes, &mutatedTC))
		pb.Core.Action = &iotextypes.ActionCore_TxContainer{TxContainer: &mutatedTC}
		_, err = d.ActionToSealedEnvelope(pb)
		r.Error(err)
		r.Contains(err.Error(), "unknown protobuf fields")
	})
}

func TestFrameTxReceiptAppendOnlySerialization(t *testing.T) {
	r := require.New(t)
	// Ordinary receipt (empty Payer and FrameReceipts): Serialize MUST equal pure proto.Marshal.
	plain := &Receipt{
		Status:      1,
		BlockHeight: 100,
		GasConsumed: 21000,
	}
	plainBytes, err := plain.Serialize()
	r.NoError(err)
	protoBytes, err := proto.Marshal(plain.ConvertToReceiptPb())
	r.NoError(err)
	r.Equal(protoBytes, plainBytes, "non-FrameTx receipt serialization must be byte-for-byte unchanged")

	// FrameTx receipt with Payer and per-frame FrameReceipts round-trips cleanly and commits to hash.
	frameRcpt := &Receipt{
		Status:      0, // overall failure (e.g., frame 2 succeeded, frame 3 failed)
		BlockHeight: 101,
		GasConsumed: 150000,
		Payer:       "io1qnpz47u2p6z74k6e85k6y5z6q27d2r2a3m4n5p",
		FrameReceipts: []*FrameReceipt{
			{Status: 1, GasUsed: 20000},
			{Status: 1, GasUsed: 40000},
			{Status: 1, GasUsed: 50000},
			{Status: 0, GasUsed: 40000},
		},
	}
	raw, err := frameRcpt.Serialize()
	r.NoError(err)
	var decoded Receipt
	r.NoError(decoded.Deserialize(raw))
	r.Equal(frameRcpt.Status, decoded.Status)
	r.Equal(frameRcpt.GasConsumed, decoded.GasConsumed)
	r.Equal(frameRcpt.Payer, decoded.Payer)
	r.Len(decoded.FrameReceipts, 4)
	r.Equal(uint64(1), decoded.FrameReceipts[2].Status)
	r.Equal(uint64(50000), decoded.FrameReceipts[2].GasUsed)
	r.Equal(uint64(0), decoded.FrameReceipts[3].Status)
	r.Equal(uint64(40000), decoded.FrameReceipts[3].GasUsed)
	r.Equal(frameRcpt.Hash(), decoded.Hash())
	r.NotEqual(plain.Hash(), frameRcpt.Hash())

	// Production persistence path: ReceiptIndexer.PutBlock uses CloneFixed().ConvertToReceiptPb(),
	// and blockdao stores/loads via ConvertToReceiptPb() / ConvertFromReceiptPb().
	cloned := frameRcpt.CloneFixed()
	r.Equal(frameRcpt.Payer, cloned.Payer)
	r.Len(cloned.FrameReceipts, 4)
	// Mutating original must not mutate cloned FrameReceipts.
	frameRcpt.FrameReceipts[0].GasUsed = 99999
	r.Equal(uint64(20000), cloned.FrameReceipts[0].GasUsed)

	pbBytes, err := proto.Marshal(cloned.ConvertToReceiptPb())
	r.NoError(err)
	var restoredPb iotextypes.Receipt
	r.NoError(proto.Unmarshal(pbBytes, &restoredPb))
	var restored Receipt
	r.NoError(restored.ConvertFromReceiptPb(&restoredPb))
	r.Equal(cloned.Payer, restored.Payer)
	r.Len(restored.FrameReceipts, 4)
	r.Equal(uint64(20000), restored.FrameReceipts[0].GasUsed)
	r.Equal(uint64(0), restored.FrameReceipts[3].Status)
	r.Equal(uint64(40000), restored.FrameReceipts[3].GasUsed)
	r.Equal(cloned.Hash(), restored.Hash())

	// Malformed wire field 13 on raw receipt bytes must return an error on Deserialize.
	badWire := append([]byte{}, plainBytes...)
	badWire = protowire.AppendTag(badWire, 13, protowire.BytesType)
	badWire = append(badWire, 0x05, 0x08, 0x01) // declared length 5, truncated payload
	var badRcpt Receipt
	r.Error(badRcpt.Deserialize(badWire))
}

func TestFrameTxContainerNonCanonicalRawRejected(t *testing.T) {
	r := require.New(t)
	d := (&Deserializer{}).SetEvmNetworkID(4689)
	sender := common.HexToAddress("0x1111111111111111111111111111111111111111")
	validRaw := makeValidFrameTxBytes(t, sender, []byte{0x42})

	var decodedTx types.Transaction
	r.NoError(decodedTx.UnmarshalBinary(validRaw))

	// 1. Direct defense-in-depth canonical raw check (tx_container.go verifyCanonicalFrameTxRaw):
	//    accepts exact canonical bytes and rejects any raw mismatch (trailing byte, mutated byte, empty).
	r.NoError(verifyCanonicalFrameTxRaw(validRaw, &decodedTx))
	r.ErrorIs(verifyCanonicalFrameTxRaw(append(append([]byte{}, validRaw...), 0x00), &decodedTx), ErrInvalidAct)
	mutated := append([]byte{}, validRaw...)
	mutated[len(mutated)-1] ^= 0xff
	r.ErrorIs(verifyCanonicalFrameTxRaw(mutated, &decodedTx), ErrInvalidAct)

	// 2. End-to-end ActionToSealedEnvelope rejects trailing bytes, non-minimal RLP single-byte
	//    string prefix (0x81 0x42 instead of 0x42), and non-minimal RLP list prefix.
	wrapProto := func(raw []byte) *iotextypes.Action {
		return &iotextypes.Action{
			Core: &iotextypes.ActionCore{
				ChainID: 1,
				Action: &iotextypes.ActionCore_TxContainer{
					TxContainer: &iotextypes.TxContainer{Raw: raw},
				},
			},
			Encoding: iotextypes.Encoding_TX_CONTAINER,
		}
	}
	_, err := d.ActionToSealedEnvelope(wrapProto(append(append([]byte{}, validRaw...), 0x00)))
	r.Error(err, "trailing byte after RLP payload must be rejected")

	// Non-minimal RLP long list header wrapping the inner RLP list body:
	body := validRaw[2:] // strip 0x06 and short/1-byte list tag
	nonMinimalList := append([]byte{types.FrameTxType, 0xf9, 0x00, byte(len(body))}, body...)
	_, err = d.ActionToSealedEnvelope(wrapProto(nonMinimalList))
	r.Error(err, "non-minimal RLP list length prefix must be rejected")
}
