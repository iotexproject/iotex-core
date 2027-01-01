// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package block

import (
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
)

func TestBlockDeserializer(t *testing.T) {
	r := require.New(t)
	bd := Deserializer{}
	blk, err := bd.FromBlockProto(&_pbBlock)
	r.NoError(err)
	body, err := bd.fromBodyProto(_pbBlock.Body)
	r.NoError(err)
	r.Equal(body, blk.Body)

	txHash, err := blk.CalculateTxRoot()
	r.NoError(err)
	blk.Header.txRoot = txHash
	blk.Header.receiptRoot = hash.Hash256b(([]byte)("test"))
	raw, err := blk.Serialize()
	r.NoError(err)

	newblk, err := (&Deserializer{}).DeserializeBlock(raw)
	r.NoError(err)
	r.Equal(blk, newblk)
	r.Equal(_pbBlock.Body.Actions[0].Core.ChainID, blk.Actions[0].ChainID())
	r.Equal(_pbBlock.Body.Actions[1].Core.ChainID, blk.Actions[1].ChainID())
}

func TestBlockStoreDeserializer(t *testing.T) {
	require := require.New(t)
	store, err := makeStore()
	require.NoError(err)

	storeProto := store.ToProto()

	require.NotNil(storeProto)

	bd := Deserializer{}
	store1, err := bd.BlockFromBlockStoreProto(storeProto)
	require.NoError(err)

	require.Equal(store1.height, store.Block.height)
	require.Equal(store1.Header.prevBlockHash, store.Block.Header.prevBlockHash)
	require.Equal(store1.Header.blockSig, store.Block.Header.blockSig)
}

func TestBlockDeserializerNilBody(t *testing.T) {
	r := require.New(t)
	bd := Deserializer{}

	pbBlock := proto.Clone(&_pbBlock).(*iotextypes.Block)
	pbBlock.Body = nil
	_, err := bd.FromBlockProto(pbBlock)
	r.ErrorContains(err, "block body is nil")

	raw, err := proto.Marshal(pbBlock)
	r.NoError(err)
	_, err = bd.DeserializeBlock(raw)
	r.ErrorContains(err, "block body is nil")

	_, err = bd.BlockFromBlockStoreProto(&iotextypes.BlockStore{})
	r.Error(err)
	_, err = bd.ReceiptsFromBlockStoreProto(&iotextypes.BlockStore{})
	r.NoError(err)

	// an empty body must still round-trip as a non-nil body
	pbBlock.Body = &iotextypes.BlockBody{}
	raw, err = proto.Marshal(pbBlock)
	r.NoError(err)
	decoded := &iotextypes.Block{}
	r.NoError(proto.Unmarshal(raw, decoded))
	r.NotNil(decoded.GetBody())
	blk, err := bd.FromBlockProto(decoded)
	r.NoError(err)
	r.Empty(blk.Actions)
}

func TestHistoricalBlockDecodeHasNoActionCountCap(t *testing.T) {
	bd := &Deserializer{}
	for _, n := range []int{10000, 10001} {
		pb := proto.Clone(&_pbBlock).(*iotextypes.Block)
		pb.Body.Actions = make([]*iotextypes.Action, n)
		for i := range pb.Body.Actions {
			pb.Body.Actions[i] = _pbBlock.Body.Actions[0]
		}
		_, err := bd.FromBlockProto(pb)
		require.NoError(t, err)
		raw, err := proto.Marshal(pb.Body)
		require.NoError(t, err)
		_, err = bd.DeserializeBody(raw)
		require.NoError(t, err)
	}
}

func TestBlockDuplicateFooterEndorsements(t *testing.T) {
	for _, n := range []int{256, 257, 1024, 10000} {
		pb := proto.Clone(&_pbBlock).(*iotextypes.Block)
		pb.Footer = makeFooter().Proto()
		seed := pb.Footer.Endorsements[0]
		pb.Footer.Endorsements = make([]*iotextypes.Endorsement, n)
		for i := range pb.Footer.Endorsements {
			pb.Footer.Endorsements[i] = proto.Clone(seed).(*iotextypes.Endorsement)
		}
		bd := &Deserializer{}
		blk, err := bd.FromBlockProto(pb)
		require.NoError(t, err)
		require.Len(t, blk.Endorsements(), n)
		var footer Footer
		require.NoError(t, footer.ConvertFromBlockFooterPb(pb.Footer))
		require.Len(t, footer.Endorsements(), n)
		wantFooter, err := proto.Marshal(pb.Footer)
		require.NoError(t, err)
		gotFooter, err := footer.Serialize()
		require.NoError(t, err)
		require.Equal(t, wantFooter, gotFooter)
		require.Same(t, footer.endorsements[0], footer.endorsements[n-1])
		txRoot, err := blk.CalculateTxRoot()
		require.NoError(t, err)
		blk.Header.txRoot = txRoot
		raw, err := blk.Serialize()
		require.NoError(t, err)
		blk, err = bd.DeserializeBlock(raw)
		require.NoError(t, err)
		require.Len(t, blk.Endorsements(), n)
	}
}

func TestParallelBodyDecodeDeterministicError(t *testing.T) {
	r := require.New(t)
	bd := &Deserializer{}

	pb := proto.Clone(&_pbBlock).(*iotextypes.Block)
	pb.Body.Actions = make([]*iotextypes.Action, 64)
	for i := range pb.Body.Actions {
		pb.Body.Actions[i] = _pbBlock.Body.Actions[0]
	}
	// Put two distinct failures at index 5 (short signature) and index 40 (nil action).
	badSig := proto.Clone(_pbBlock.Body.Actions[0]).(*iotextypes.Action)
	badSig.Signature = []byte{1, 2, 3}
	pb.Body.Actions[5] = badSig
	pb.Body.Actions[40] = nil

	for iter := 0; iter < 50; iter++ {
		_, err := bd.FromBlockProto(pb)
		r.Error(err)
		r.ErrorContains(err, "invalid signature length = 3")
	}
}

func TestParallelBodyDecodeRecoversPanic(t *testing.T) {
	r := require.New(t)
	bd := &Deserializer{}
	core, logs := observer.New(zapcore.ErrorLevel)
	defer zap.ReplaceGlobals(zap.New(core))()

	makeBody := func(n int) *iotextypes.BlockBody {
		acts := make([]*iotextypes.Action, n)
		for i := range acts {
			a := proto.Clone(_pbBlock.Body.Actions[0]).(*iotextypes.Action)
			a.Core.Nonce = uint64(i)
			acts[i] = a
		}
		return &iotextypes.BlockBody{Actions: acts}
	}

	// 1. Panic inside a parallel worker goroutine returns an error and logs stack at Error level.
	body := makeBody(32)
	_, err := bd.fromBodyProtoWith(body, func(deser *action.Deserializer, actPb *iotextypes.Action) (*action.SealedEnvelope, error) {
		if actPb.GetCore().GetNonce() == 20 {
			panic("boom-20")
		}
		return deser.ActionToSealedEnvelope(actPb)
	})
	r.Error(err)
	r.ErrorContains(err, "panic deserializing action 20: boom-20")
	entries := logs.TakeAll()
	r.Len(entries, 1)
	r.Equal(zapcore.ErrorLevel, entries[0].Level)
	ctxMap := entries[0].ContextMap()
	r.Equal(int64(20), ctxMap["index"])
	r.Equal("boom-20", ctxMap["panic"])
	r.Contains(ctxMap["stack"], "decodeActionSafe")

	// 2. Earlier error (index 5) wins deterministically over later panic (index 20).
	for iter := 0; iter < 50; iter++ {
		_, err = bd.fromBodyProtoWith(body, func(deser *action.Deserializer, actPb *iotextypes.Action) (*action.SealedEnvelope, error) {
			switch actPb.GetCore().GetNonce() {
			case 5:
				return nil, errors.New("early-err-5")
			case 20:
				panic("late-panic-20")
			default:
				return deser.ActionToSealedEnvelope(actPb)
			}
		})
		r.Error(err)
		r.ErrorContains(err, "early-err-5")
	}

	// 3. Earlier panic (index 5) wins deterministically over later error (index 20).
	for iter := 0; iter < 50; iter++ {
		_, err = bd.fromBodyProtoWith(body, func(deser *action.Deserializer, actPb *iotextypes.Action) (*action.SealedEnvelope, error) {
			switch actPb.GetCore().GetNonce() {
			case 5:
				panic("early-panic-5")
			case 20:
				return nil, errors.New("late-err-20")
			default:
				return deser.ActionToSealedEnvelope(actPb)
			}
		})
		r.Error(err)
		r.ErrorContains(err, "panic deserializing action 5: early-panic-5")
	}
}
