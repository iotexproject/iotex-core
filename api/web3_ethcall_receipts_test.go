// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
)

func TestWeb3EthCallNonSuccessReceipts(t *testing.T) {
	tests := []struct {
		name       string
		status     iotextypes.ReceiptStatus
		revertMsg  string
		retHex     string
		wantRet    any
		wantErrMsg string
	}{
		{
			name:       "reverted with message preserves revert data",
			status:     iotextypes.ReceiptStatus_ErrExecutionReverted,
			revertMsg:  "insufficient allowance",
			retHex:     "08c379a0",
			wantRet:    "0x08c379a0",
			wantErrMsg: "execution reverted: insufficient allowance",
		},
		{
			name:       "reverted without message preserves revert data",
			status:     iotextypes.ReceiptStatus_ErrExecutionReverted,
			retHex:     "deadbeef",
			wantRet:    "0xdeadbeef",
			wantErrMsg: "execution reverted",
		},
		{
			name:       "out of gas returns error",
			status:     iotextypes.ReceiptStatus_ErrOutOfGas,
			wantErrMsg: "out of gas",
		},
		{
			name:       "code store out of gas returns error",
			status:     iotextypes.ReceiptStatus_ErrCodeStoreOutOfGas,
			wantErrMsg: "out of gas",
		},
		{
			name:       "depth exceeded returns error",
			status:     iotextypes.ReceiptStatus_ErrDepth,
			wantErrMsg: "max call depth exceeded",
		},
		{
			name:       "invalid jump returns error",
			status:     iotextypes.ReceiptStatus_ErrInvalidJump,
			wantErrMsg: "invalid jump destination",
		},
		{
			name:       "write protection returns error",
			status:     iotextypes.ReceiptStatus_ErrWriteProtection,
			wantErrMsg: "write protection",
		},
		{
			name:       "insufficient balance returns error",
			status:     iotextypes.ReceiptStatus_ErrInsufficientBalance,
			wantErrMsg: "insufficient balance for transfer",
		},
		{
			name:       "generic failure returns error",
			status:     iotextypes.ReceiptStatus_Failure,
			wantErrMsg: "execution error: Failure",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctrl := gomock.NewController(t)
			core := NewMockCoreService(ctrl)
			svr := &web3Handler{coreService: core, batchRequestLimit: _defaultBatchRequestLimit}

			receipt := &iotextypes.Receipt{
				Status:             uint64(tc.status),
				ExecutionRevertMsg: tc.revertMsg,
			}
			core.EXPECT().ReadContract(gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.retHex, receipt, nil).Times(1)

			in := gjson.Parse(`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5","data":"0x1234"}]}`)
			ret, err := svr.call(context.Background(), &in)
			r.Error(err)
			r.Equal(codes.InvalidArgument, status.Code(err))
			r.Contains(err.Error(), tc.wantErrMsg)
			r.Equal(tc.wantRet, ret)
		})
	}
}

func TestWeb3EthCallPopulatesEnvelopeFieldsAndCacheKey(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	core := NewMockCoreService(ctrl)
	svr := &web3Handler{coreService: core, batchRequestLimit: _defaultBatchRequestLimit}

	var captured []action.Envelope
	core.EXPECT().ReadContract(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ address.Address, elp action.Envelope) (string, *iotextypes.Receipt, error) {
			r.NoError(elp.SanityCheck())
			captured = append(captured, elp)
			return "ab", &iotextypes.Receipt{Status: uint64(iotextypes.ReceiptStatus_Success)}, nil
		},
	).Times(5)

	caller := identityset.Address(1)

	// 1. Legacy gasPrice
	in1 := gjson.Parse(`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5","gas":"0x5208","gasPrice":"0x10","data":"0x01"}]}`)
	ret, err := svr.call(context.Background(), &in1)
	r.NoError(err)
	r.Equal("0xab", ret)

	// 2. Legacy with different gasPrice -> distinct cache key
	in2 := gjson.Parse(`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5","gas":"0x5208","gasPrice":"0x20","data":"0x01"}]}`)
	_, err = svr.call(context.Background(), &in2)
	r.NoError(err)

	// 3. EIP-2930 accessList
	in3 := gjson.Parse(`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5","gas":"0x5208","gasPrice":"0x10","accessList":[{"address":"0x0000000000000000000000000000000000000001","storageKeys":["0x0000000000000000000000000000000000000000000000000000000000000002"]}]}]}`)
	_, err = svr.call(context.Background(), &in3)
	r.NoError(err)

	// 4. EIP-1559 dynamic fees (with only maxFeePerGas specified -> tipCap defaults to 0)
	in4 := gjson.Parse(`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5","maxFeePerGas":"0x64","maxPriorityFeePerGas":"0xa"}]}`)
	_, err = svr.call(context.Background(), &in4)
	r.NoError(err)

	// 5. EIP-7702 authorizationList
	in5 := gjson.Parse(`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5","maxFeePerGas":"0x64","maxPriorityFeePerGas":"0xa","authorizationList":[{"chainId":"0x1252","address":"0x0000000000000000000000000000000000000009","nonce":"0x1","yParity":"0x0","r":"0x1","s":"0x2"}]}]}`)
	_, err = svr.call(context.Background(), &in5)
	r.NoError(err)

	r.Len(captured, 5)
	r.Equal(uint32(action.LegacyTxType), captured[0].TxType())
	r.Equal(big.NewInt(0x10), captured[0].GasPrice())
	r.Equal(big.NewInt(0x20), captured[1].GasPrice())
	k0, err := readContractCacheKey(10, caller, captured[0])
	r.NoError(err)
	k1, err := readContractCacheKey(10, caller, captured[1])
	r.NoError(err)
	r.NotEqual(k0, k1)

	r.Equal(uint32(action.AccessListTxType), captured[2].TxType())
	r.Len(captured[2].AccessList(), 1)
	k2, err := readContractCacheKey(10, caller, captured[2])
	r.NoError(err)
	r.NotEqual(k0, k2)

	r.Equal(uint32(action.DynamicFeeTxType), captured[3].TxType())
	r.Equal(big.NewInt(0x64), captured[3].GasFeeCap())
	r.Equal(big.NewInt(0xa), captured[3].GasTipCap())

	r.Equal(uint32(action.SetCodeTxType), captured[4].TxType())
	r.Len(captured[4].SetCodeAuthorizations(), 1)
	r.Equal(common.HexToAddress("0x0000000000000000000000000000000000000009"), captured[4].SetCodeAuthorizations()[0].Address)
}

func TestWeb3EthCallStateOverridesRejected(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	core := NewMockCoreService(ctrl)
	svr := &web3Handler{coreService: core, batchRequestLimit: _defaultBatchRequestLimit}

	// Non-null state override object must return an error without executing ReadContract.
	in := gjson.Parse(`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5"},"latest",{"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5":{"balance":"0x1"}}]}`)
	_, err := svr.call(context.Background(), &in)
	r.Error(err)
	r.Equal(codes.Unimplemented, status.Code(err))
	r.Contains(err.Error(), "state overrides are not supported")

	// Explicit null and empty {} third param are accepted as no-ops.
	core.EXPECT().ReadContract(gomock.Any(), gomock.Any(), gomock.Any()).Return("01", &iotextypes.Receipt{Status: uint64(iotextypes.ReceiptStatus_Success)}, nil).Times(2)
	for _, raw := range []string{
		`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5"},"latest",null]}`,
		`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5"},"latest",{}]}`,
	} {
		inOK := gjson.Parse(raw)
		ret, err := svr.call(context.Background(), &inOK)
		r.NoError(err)
		r.Equal("0x01", ret)
	}
}

func TestWeb3EthCallSetCodeRejectsEmptyTo(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	core := NewMockCoreService(ctrl)
	svr := &web3Handler{coreService: core, batchRequestLimit: _defaultBatchRequestLimit}

	in := gjson.Parse(`{"params":[{"maxFeePerGas":"0x64","authorizationList":[{"chainId":"0x1252","address":"0x0000000000000000000000000000000000000009","nonce":"0x1","yParity":"0x0","r":"0x1","s":"0x2"}]}]}`)
	_, err := svr.call(context.Background(), &in)
	r.ErrorIs(err, action.ErrSetCodeTxCreate)
}

func TestGetBlockReceiptsTransferEventsAndCumulativeGasMatchGetTransactionReceipt(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	core := NewMockCoreService(ctrl)
	svr := &web3Handler{coreService: core, batchRequestLimit: _defaultBatchRequestLimit}

	tx1, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), 1, big.NewInt(100), nil, 20000, big.NewInt(1))
	r.NoError(err)
	tx2, err := action.SignedTransfer(identityset.Address(29).String(), identityset.PrivateKey(27), 2, big.NewInt(200), nil, 20000, big.NewInt(1))
	r.NoError(err)
	h1, err := tx1.Hash()
	r.NoError(err)
	h2, err := tx2.Hash()
	r.NoError(err)

	blk, err := block.NewTestingBuilder().
		SetHeight(7).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Unix(1000, 0)).
		AddActions(tx1, tx2).
		SignAndBuild(identityset.PrivateKey(0))
	r.NoError(err)

	r1 := (&action.Receipt{
		Status:      uint64(iotextypes.ReceiptStatus_Success),
		BlockHeight: 7,
		ActionHash:  h1,
		GasConsumed: 10000,
		TxIndex:     0,
	}).AddLogs(&action.Log{
		Address:     identityset.Address(28).String(),
		Data:        []byte{1},
		BlockHeight: 7,
		ActionHash:  h1,
		Index:       0,
		TxIndex:     0,
	}).AddTransactionLogs(&action.TransactionLog{
		Type:      iotextypes.TransactionLogType_NATIVE_TRANSFER,
		Amount:    big.NewInt(100),
		Sender:    identityset.Address(27).String(),
		Recipient: identityset.Address(28).String(),
	})

	r2 := (&action.Receipt{
		Status:      uint64(iotextypes.ReceiptStatus_Success),
		BlockHeight: 7,
		ActionHash:  h2,
		GasConsumed: 15000,
		TxIndex:     1,
	}).AddTransactionLogs(&action.TransactionLog{
		Type:      iotextypes.TransactionLogType_NATIVE_TRANSFER,
		Amount:    big.NewInt(200),
		Sender:    identityset.Address(27).String(),
		Recipient: identityset.Address(29).String(),
	})

	blkWithReceipts := &apitypes.BlockWithReceipts{
		Block:    &blk,
		Receipts: []*action.Receipt{r1, r2},
	}

	core.EXPECT().BlockByHeight(uint64(7)).Return(blkWithReceipts, nil).Times(3)
	core.EXPECT().ActionByActionHash(h1).Return(tx1, &blk, uint32(0), nil).Times(1)
	core.EXPECT().ReceiptByActionHash(h1).Return(r1, nil).Times(1)
	core.EXPECT().ActionByActionHash(h2).Return(tx2, &blk, uint32(1), nil).Times(1)
	core.EXPECT().ReceiptByActionHash(h2).Return(r2, nil).Times(1)
	core.EXPECT().TransactionLogByBlockHeight(uint64(7)).Return(nil, &iotextypes.TransactionLogs{
		Logs: []*iotextypes.TransactionLog{
			{
				ActionHash: h1[:],
				Transactions: []*iotextypes.TransactionLog_Transaction{
					{Type: iotextypes.TransactionLogType_NATIVE_TRANSFER, Amount: "100", Sender: identityset.Address(27).String(), Recipient: identityset.Address(28).String()},
				},
			},
			{
				ActionHash: h2[:],
				Transactions: []*iotextypes.TransactionLog_Transaction{
					{Type: iotextypes.TransactionLogType_NATIVE_TRANSFER, Amount: "200", Sender: identityset.Address(27).String(), Recipient: identityset.Address(29).String()},
				},
			},
		},
	}, nil).Times(2)

	inBlk := gjson.Parse(`{"params":["0x7"]}`)
	blkRes, err := svr.getBlockReceipts(&inBlk)
	r.NoError(err)
	blkReceipts := blkRes.([]*getReceiptResult)
	r.Len(blkReceipts, 2)

	// Verify cumulativeGasUsed prefix sums and transferEvents log indices.
	r.EqualValues(10000, blkReceipts[0].cumulativeGasUsed)
	r.EqualValues(25000, blkReceipts[1].cumulativeGasUsed)
	r.Len(blkReceipts[0].transferEvents, 1)
	r.EqualValues(1, blkReceipts[0].transferEvents[0].Index) // after 1 regular log
	r.Equal(account.ProtocolAddr().String(), blkReceipts[0].transferEvents[0].Address)
	r.Len(blkReceipts[1].transferEvents, 1)
	r.EqualValues(2, blkReceipts[1].transferEvents[0].Index) // after 1 regular log + 1 preceding transfer log

	// Verify JSON output matches getTransactionReceipt byte-for-byte for both transactions.
	for i, h := range []hash.Hash256{h1, h2} {
		inTx := gjson.Parse(`{"params":["0x` + hex.EncodeToString(h[:]) + `"]}`)
		txRes, err := svr.getTransactionReceipt(&inTx)
		r.NoError(err)
		fromBlockJSON, err := json.Marshal(blkReceipts[i])
		r.NoError(err)
		fromTxJSON, err := json.Marshal(txRes)
		r.NoError(err)
		r.JSONEq(string(fromTxJSON), string(fromBlockJSON))
	}
}

func TestRpcTransactionMarshalSetCodeTx(t *testing.T) {
	r := require.New(t)
	to := common.BigToAddress(big.NewInt(2))
	toStr := to.String()
	auth := types.SetCodeAuthorization{
		ChainID: *uint256.NewInt(4690),
		Address: common.BigToAddress(big.NewInt(9)),
		Nonce:   3,
		V:       1,
		R:       *uint256.NewInt(11),
		S:       *uint256.NewInt(22),
	}
	raw := types.NewTx(&types.SetCodeTx{
		ChainID:   uint256.NewInt(4690),
		Nonce:     1,
		Value:     uint256.NewInt(10),
		Gas:       50000,
		GasTipCap: uint256.NewInt(20),
		GasFeeCap: uint256.NewInt(30),
		Data:      []byte{0xaa, 0xbb},
		To:        to,
		AccessList: types.AccessList{
			{Address: common.BigToAddress(big.NewInt(1)), StorageKeys: []common.Hash{common.BigToHash(big.NewInt(1))}},
		},
		AuthList: []types.SetCodeAuthorization{auth},
	})
	signer, err := action.NewEthSigner(iotextypes.Encoding_ETHEREUM_EIP155, 4690)
	r.NoError(err)
	tx, err := types.SignTx(raw, signer, identityset.PrivateKey(1).EcdsaPrivateKey().(*ecdsa.PrivateKey))
	r.NoError(err)

	receipt := &action.Receipt{
		Status:            1,
		BlockHeight:       16,
		ActionHash:        _testTxHash,
		GasConsumed:       40000,
		TxIndex:           1,
		EffectiveGasPrice: big.NewInt(25),
	}

	rawJSON, err := json.Marshal(&getTransactionResult{
		blockHash: &_testBlkHash,
		to:        &toStr,
		ethTx:     tx,
		receipt:   receipt,
		pubkey:    _testPubKey,
	})
	r.NoError(err)

	var decoded map[string]any
	r.NoError(json.Unmarshal(rawJSON, &decoded))
	r.Equal("0x4", decoded["type"])
	r.Equal("0x1252", decoded["chainId"])
	r.Equal("0x1e", decoded["maxFeePerGas"])
	r.Equal("0x14", decoded["maxPriorityFeePerGas"])
	r.Equal("0x19", decoded["gasPrice"])
	r.Contains(decoded, "yParity")
	r.Len(decoded["accessList"], 1)
	r.Len(decoded["authorizationList"], 1)
	authOut := decoded["authorizationList"].([]any)[0].(map[string]any)
	r.Equal("0x1252", authOut["chainId"])
	r.Equal(auth.Address.Hex(), common.HexToAddress(authOut["address"].(string)).Hex())
	r.Equal("0x3", authOut["nonce"])

	// Nil EffectiveGasPrice must not panic when marshaling.
	receiptNilPrice := &action.Receipt{
		Status:      1,
		BlockHeight: 16,
		ActionHash:  _testTxHash,
		GasConsumed: 40000,
		TxIndex:     1,
	}
	r.NotPanics(func() {
		_, err = json.Marshal(&getTransactionResult{
			blockHash: &_testBlkHash,
			to:        &toStr,
			ethTx:     tx,
			receipt:   receiptNilPrice,
			pubkey:    _testPubKey,
		})
	})
	r.NoError(err)
}

func TestActionInfoGasFeeUsesEffectiveGasPrice(t *testing.T) {
	r := require.New(t)

	// Build a DynamicFeeTx action with GasFeeCap = 100, GasTipCap = 10.
	tsf := action.NewTransfer(big.NewInt(1), identityset.Address(28).String(), nil)
	elp := (&action.EnvelopeBuilder{}).
		SetTxType(action.DynamicFeeTxType).
		SetNonce(1).
		SetGasLimit(50000).
		SetDynamicGas(big.NewInt(100), big.NewInt(10)).
		SetAction(tsf).
		Build()
	selp, err := action.Sign(elp, identityset.PrivateKey(27))
	r.NoError(err)
	actHash, err := selp.Hash()
	r.NoError(err)

	blk, err := block.NewTestingBuilder().
		SetHeight(5).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Unix(2000, 0)).
		AddActions(selp).
		SignAndBuild(identityset.PrivateKey(0))
	r.NoError(err)

	t.Run("uses EffectiveGasPrice when positive", func(t *testing.T) {
		receipt := &action.Receipt{
			Status:            uint64(iotextypes.ReceiptStatus_Success),
			BlockHeight:       5,
			ActionHash:        actHash,
			GasConsumed:       21000,
			EffectiveGasPrice: big.NewInt(30),
		}
		// 1. actionsInBlock
		infos, err := actionsInBlock(context.Background(), &blk, []*action.Receipt{receipt}, 0, 1)
		r.NoError(err)
		r.Len(infos, 1)
		r.Equal("630000", infos[0].GasFee)

		// 2. committedAction & 3. reverseActionsInBlockWithContext
		ctrl := gomock.NewController(t)
		dao := mock_blockdao.NewMockBlockDAO(ctrl)
		dao.EXPECT().Header(blk.HashBlock()).Return(&blk.Header, nil).Times(1)
		dao.EXPECT().GetReceipts(uint64(5)).Return([]*action.Receipt{receipt}, nil).Times(2)
		core := &coreService{dao: dao}

		info, err := core.committedAction(selp, blk.HashBlock(), 5)
		r.NoError(err)
		r.Equal("630000", info.GasFee)

		var respBytes int
		revInfos, err := core.reverseActionsInBlockWithContext(context.Background(), &blk, 0, 1, &respBytes)
		r.NoError(err)
		r.Len(revInfos, 1)
		r.Equal("630000", revInfos[0].GasFee)
	})

	t.Run("honors explicit zero EffectiveGasPrice", func(t *testing.T) {
		receipt := &action.Receipt{
			Status:            uint64(iotextypes.ReceiptStatus_Success),
			BlockHeight:       5,
			ActionHash:        actHash,
			GasConsumed:       21000,
			EffectiveGasPrice: big.NewInt(0),
		}
		infos, err := actionsInBlock(context.Background(), &blk, []*action.Receipt{receipt}, 0, 1)
		r.NoError(err)
		r.Len(infos, 1)
		r.Equal("0", infos[0].GasFee)
	})

	t.Run("falls back to selp.GasPrice when EffectiveGasPrice is nil", func(t *testing.T) {
		receipt := &action.Receipt{
			Status:            uint64(iotextypes.ReceiptStatus_Success),
			BlockHeight:       5,
			ActionHash:        actHash,
			GasConsumed:       21000,
			EffectiveGasPrice: nil,
		}
		infos, err := actionsInBlock(context.Background(), &blk, []*action.Receipt{receipt}, 0, 1)
		r.NoError(err)
		r.Len(infos, 1)
		r.Equal("2100000", infos[0].GasFee) // 100 * 21000
	})
}
