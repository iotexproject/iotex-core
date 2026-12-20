// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockindex

import (
	"context"
	"crypto/rand"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestBlockIndexer_PQTxResolvedAndDiskReplay(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	ctx := genesis.WithGenesisContext(context.Background(), g)

	idx, err := NewIndexer(db.NewMemKVStore(), g.Hash())
	r.NoError(err)
	r.NoError(idx.Start(ctx))
	defer func() { r.NoError(idx.Stop(ctx)) }()

	sender := identityset.Address(28)
	recipient := identityset.Address(29)
	toEth := common.BytesToAddress(recipient.Bytes())

	pub, priv, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, rand.Reader)
	r.NoError(err)

	makePQEnvelope := func(nonce uint64, resolve bool) (*action.SealedEnvelope, hash.Hash256) {
		pqTx := &action.PQTx{
			ChainID:       4689,
			Nonce:         nonce,
			GasTipCap:     big.NewInt(1),
			GasFeeCap:     big.NewInt(1_000_000_000_000),
			GasLimit:      100_000,
			To:            &toEth,
			Value:         big.NewInt(123),
			PQAlgorithmID: pqcrypto.AlgMLDSA65,
			PQPublicKey:   pub,
		}
		r.NoError(pqTx.SignPQ(priv, nil))
		selp, err := action.NewPQSealedEnvelope(1, 4689, pqTx)
		r.NoError(err)
		r.Nil(selp.SrcPubkey())
		if resolve {
			selp.SetPQSender(sender)
		}
		h, err := selp.Hash()
		r.NoError(err)
		return selp, h
	}

	// Block 1: live commit path where workingSet already resolved PQ sender.
	selpLive, hLive := makePQEnvelope(0, true)
	blk1, err := block.NewTestingBuilder().
		SetHeight(1).
		SetPrevBlockHash(g.Hash()).
		SetTimeStamp(testutil.TimestampNow()).
		AddActions(selpLive).
		SignAndBuild(identityset.PrivateKey(27))
	r.NoError(err)
	r.NoError(idx.PutBlock(ctx, &blk1))

	ai1, err := idx.GetActionIndex(hLive[:])
	r.NoError(err)
	r.Equal(uint64(1), ai1.BlockHeight())
	r.Equal(uint32(1), ai1.TxNumber())
	senderCnt, err := idx.GetActionCountByAddress(hash.BytesToHash160(sender.Bytes()))
	r.NoError(err)
	r.Equal(uint64(1), senderCnt)
	recipCnt, err := idx.GetActionCountByAddress(hash.BytesToHash160(recipient.Bytes()))
	r.NoError(err)
	r.Equal(uint64(1), recipCnt)

	// Block 2: disk-replayed PQ envelope round-tripped through protobuf with
	// SenderAddress()==nil must NOT panic and still indexes action hash + recipient.
	selpWire, hReplay := makePQEnvelope(1, true)
	selpReplay, err := (&action.Deserializer{}).SetEvmNetworkID(4689).ActionToSealedEnvelope(selpWire.Proto())
	r.NoError(err)
	r.Nil(selpReplay.SenderAddress())
	blk2, err := block.NewTestingBuilder().
		SetHeight(2).
		SetPrevBlockHash(blk1.HashBlock()).
		SetTimeStamp(testutil.TimestampNow()).
		AddActions(selpReplay).
		SignAndBuild(identityset.PrivateKey(27))
	r.NoError(err)
	r.NoError(idx.PutBlock(ctx, &blk2))

	ai2, err := idx.GetActionIndex(hReplay[:])
	r.NoError(err)
	r.Equal(uint64(2), ai2.BlockHeight())
	recipCnt2, err := idx.GetActionCountByAddress(hash.BytesToHash160(recipient.Bytes()))
	r.NoError(err)
	r.Equal(uint64(2), recipCnt2)
}
