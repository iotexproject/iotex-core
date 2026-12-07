// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package block

import (
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/go-pkgs/bloom"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
	"math/big"
	"testing"
	"time"
)

func TestBlockFinalizeOnce(t *testing.T) {
	var b Block
	ts := time.Unix(1, 0)
	require.NoError(t, b.Finalize(nil, ts))
	require.Error(t, b.Finalize(nil, ts.Add(time.Second)))
	require.Equal(t, ts, b.CommitTime())
	en := endorsement.NewEndorsement(ts, identityset.PrivateKey(0).PublicKey(), nil)
	input := []*endorsement.Endorsement{en}
	b = Block{}
	require.NoError(t, b.Finalize(input, ts))
	input[0] = nil
	require.Same(t, en, b.Endorsements()[0])
	output := b.Endorsements()
	output[0] = nil
	require.Same(t, en, b.Endorsements()[0])
}

func TestBlockSidecarLengths(t *testing.T) {
	for _, tc := range []struct {
		hashes   []string
		sidecars []*types.BlobTxSidecar
	}{
		{hashes: []string{"00"}}, {sidecars: []*types.BlobTxSidecar{{}}},
	} {
		_, err := (&Block{}).WithBlobSidecars(tc.sidecars, tc.hashes, nil)
		require.Error(t, err)
	}
}

func TestHeaderCopies(t *testing.T) {
	h := getHeader(true)
	h.blockSig = []byte{1, 2}
	filter, err := bloom.NewBloomFilterLegacy(2048, 3)
	require.NoError(t, err)
	filter.Add([]byte("entry"))
	h.logsBloom = filter
	before := h.HashHeader()
	pb := h.Proto()
	for _, field := range [][]byte{pb.Signature, pb.Core.PrevBlockHash, pb.Core.TxRoot, pb.Core.DeltaStateDigest, pb.Core.ReceiptRoot, pb.Core.LogsBloom, pb.Core.BaseFee} {
		field[0] ^= 1
	}
	require.Equal(t, before, h.HashHeader())
	h.LogsBloomfilter().Bytes()[0] ^= 1
	require.Equal(t, before, h.HashHeader())
}

func TestHeaderLoadReuse(t *testing.T) {
	h := getHeader(true)
	h.logsBloom, _ = bloom.NewBloomFilterLegacy(2048, 3)
	pb := getHeader(false).Proto()
	pb.Core.PrevBlockHash = []byte{1}
	pb.Core.TxRoot = nil
	pb.Core.DeltaStateDigest = nil
	pb.Core.ReceiptRoot = nil
	require.NoError(t, h.LoadFromBlockHeaderProto(pb))
	require.Nil(t, h.BaseFee())
	require.Nil(t, h.LogsBloomfilter())
	require.Equal(t, hash.Hash256{1}, h.PrevHash())
	require.Equal(t, hash.ZeroHash256, h.TxRoot())
	require.Equal(t, hash.ZeroHash256, h.DeltaStateDigest())
	require.Equal(t, hash.ZeroHash256, h.ReceiptRoot())
	before := h.HashHeader()
	pb.Core.BaseFee = big.NewInt(100).Bytes()
	pb.ProducerPubkey = nil
	require.Error(t, h.LoadFromBlockHeaderProto(pb))
	require.Equal(t, before, h.HashHeader())
}

func TestFooterLoadReuse(t *testing.T) {
	f := makeFooter()
	pb := &iotextypes.BlockFooter{Timestamp: timestamppb.New(time.Unix(1, 0))}
	require.NoError(t, f.ConvertFromBlockFooterPb(pb))
	require.Empty(t, f.Endorsements())
	before := f.Proto()
	pb.Timestamp = timestamppb.New(time.Unix(2, 0))
	pb.Endorsements = []*iotextypes.Endorsement{{}}
	require.Error(t, f.ConvertFromBlockFooterPb(pb))
	require.Equal(t, before, f.Proto())
	require.NoError(t, f.ConvertFromBlockFooterPb(nil))
	require.Equal(t, Footer{}, *f)
}
