// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestWeb3_DecodeEthTxAndMarshal_Type05PQTx(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const (
		forkHeight = uint64(10)
		chainID    = uint32(1)
		evmChainID = uint32(4689)
	)
	g := genesis.TestDefault()
	g.ToBeEnabledBlockHeight = forkHeight

	pub, priv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	to := common.HexToAddress("0x2222222222222222222222222222222222222222")
	pqTx := &action.PQTx{
		ChainID:       uint64(evmChainID),
		Nonce:         3,
		GasTipCap:     big.NewInt(100),
		GasFeeCap:     big.NewInt(2_000_000_000_000),
		GasLimit:      100_000,
		To:            &to,
		Value:         big.NewInt(999),
		PQAlgorithmID: pqcrypto.AlgSLHDSASHA2192s,
		PQPublicKey:   pub,
	}
	r.NoError(pqTx.SignPQ(priv, nil))
	raw, err := pqTx.Encode()
	r.NoError(err)
	rawHex := "0x" + hex.EncodeToString(raw)

	core := NewMockCoreService(ctrl)
	svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	// 1. Pre-fork (tip = 8, next block = 9 < forkHeight): MUST reject with ErrPQTxDisabled.
	core.EXPECT().Genesis().Return(g)
	core.EXPECT().TipHeight().Return(forkHeight - 2)
	_, err = svr.decodeEthTx(rawHex)
	r.ErrorIs(err, action.ErrPQTxDisabled)

	// 2. Post-fork (tip = 9, next block = 10 == forkHeight): MUST decode to TX_CONTAINER.
	core.EXPECT().Genesis().Return(g)
	core.EXPECT().TipHeight().Return(forkHeight - 1)
	core.EXPECT().EVMNetworkID().Return(evmChainID).Times(2)
	core.EXPECT().ChainID().Return(chainID)
	actProto, err := svr.decodeEthTx(rawHex)
	r.NoError(err)
	r.Equal(iotextypes.Encoding_TX_CONTAINER, actProto.Encoding)
	r.Equal(raw, actProto.GetCore().GetTxContainer().GetRaw())

	// 3. Wrong EVM chain ID MUST fail with errInvalidEvmChainID.
	core.EXPECT().Genesis().Return(g)
	core.EXPECT().TipHeight().Return(forkHeight)
	core.EXPECT().EVMNetworkID().Return(uint32(4690)).Times(2)
	_, err = svr.decodeEthTx(rawHex)
	r.ErrorIs(err, errInvalidEvmChainID)

	// 4. Deserialized envelope marshals cleanly in getTransactionResult & getReceiptResult.
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(evmChainID).ActionToSealedEnvelope(actProto)
	r.NoError(err)
	sender := identityset.Address(28)
	selp.SetPQSender(sender)
	txHash, err := selp.Hash()
	r.NoError(err)
	blkHash := hash.Hash256b([]byte("pq-block"))
	rcpt := &action.Receipt{
		Status:            uint64(iotextypes.ReceiptStatus_Success),
		BlockHeight:       forkHeight,
		ActionHash:        txHash,
		GasConsumed:       21_000,
		TxIndex:           0,
		EffectiveGasPrice: big.NewInt(1_000_000_000_000),
	}

	txRes, err := newGetTransactionResult(&blkHash, selp, rcpt, evmChainID)
	r.NoError(err)
	marshaled, err := json.Marshal(txRes)
	r.NoError(err)
	var decoded map[string]any
	r.NoError(json.Unmarshal(marshaled, &decoded))
	r.Equal("0x5", decoded["type"])
	r.Equal("0x12", decoded["pqAlgorithmId"])
	r.Equal(sender.Hex(), decoded["from"])
	r.Equal(to.String(), decoded["to"])
	r.Equal("0x3", decoded["nonce"])
	r.Equal("0x"+hex.EncodeToString(txHash[:]), decoded["hash"])

	rcptRes := &getReceiptResult{
		blockHash: blkHash,
		from:      sender,
		to:        txRes.to,
		receipt:   rcpt,
		txType:    uint(action.PQTxType),
	}
	rcptJSON, err := json.Marshal(rcptRes)
	r.NoError(err)
	var decodedRcpt map[string]any
	r.NoError(json.Unmarshal(rcptJSON, &decodedRcpt))
	r.Equal("0x5", decodedRcpt["type"])
	r.Equal(sender.Hex(), decodedRcpt["from"])
}
