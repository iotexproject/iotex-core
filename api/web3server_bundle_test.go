package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestSendBundleRejectsLengthBeforeDecode(t *testing.T) {
	for _, n := range []int{0, action.MaxBundleActions + 1} {
		txs := make([]string, n)
		for i := range txs {
			txs[i] = "invalid-transaction"
		}
		raw, err := json.Marshal(map[string]interface{}{"params": []interface{}{map[string]interface{}{"txs": txs, "blockNumber": "0x1"}}})
		require.NoError(t, err)
		req := gjson.ParseBytes(raw)
		// No core service: decoding or submitting would fail instead of this count error.
		result, err := (&web3Handler{}).sendBundle(context.Background(), &req)
		require.Nil(t, result)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Contains(t, err.Error(), "bundle must contain between")
	}
}

func TestSendBundleAnonymousSignerDoesNotConsumeQuota(t *testing.T) {
	bp := actpool.NewBundlePool(genesis.Default)
	core := NewMockCoreService(gomock.NewController(t))
	core.EXPECT().EVMNetworkID().Return(uint32(1)).AnyTimes()
	core.EXPECT().ChainID().Return(uint32(1)).AnyTimes()
	core.EXPECT().Genesis().Return(genesis.Default).AnyTimes()
	core.EXPECT().TipHeight().Return(uint64(0)).AnyTimes()
	core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{}, nil, nil).AnyTimes()
	core.EXPECT().SendBundle(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, pb *iotextypes.Bundle, sender address.Address, id string) (string, error) {
			require.Equal(t, address.ZeroAddress, sender.String())
			b := action.NewBundle()
			if err := b.LoadProto(pb, (&action.Deserializer{}).SetEvmNetworkID(1)); err != nil {
				return "", err
			}
			return id, bp.AddBundle(ctx, sender, id, b)
		}).AnyTimes()
	handler := &web3Handler{coreService: core}
	submit := func(signer, n int) error {
		key, err := ethcrypto.ToECDSA(identityset.PrivateKey(signer).Bytes())
		require.NoError(t, err)
		tx, err := types.SignTx(types.NewTransaction(uint64(n), common.Address{1}, big.NewInt(1), 21000, big.NewInt(1), nil), types.NewEIP155Signer(big.NewInt(1)), key)
		require.NoError(t, err)
		encoded, err := tx.MarshalBinary()
		require.NoError(t, err)
		raw, err := json.Marshal(map[string]interface{}{"params": []interface{}{map[string]interface{}{
			"txs": []string{hex.EncodeToString(encoded)}, "blockNumber": fmt.Sprintf("0x%x", n), "replacementUuid": fmt.Sprintf("%d-%d", signer, n),
		}}})
		require.NoError(t, err)
		req := gjson.ParseBytes(raw)
		_, err = handler.sendBundle(context.Background(), &req)
		return err
	}
	for n := 1; n <= 16; n++ {
		require.NoError(t, submit(2, n))
	}
	require.NoError(t, submit(2, 17))
	for signer := 3; signer < 23; signer++ {
		require.NoError(t, submit(signer, signer))
	}
	require.Equal(t, 37, bp.Size())
}
