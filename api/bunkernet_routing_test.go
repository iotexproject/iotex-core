// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
)

func TestBunkerNetPrecompileWeb3Routing(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const forkHeight = uint64(5)
	g := genesis.TestDefault()
	g.ToBeEnabledBlockHeight = forkHeight
	g.BunkerNetBlockHeight = forkHeight

	t.Run("coreService.checkContract gates on BunkerNet fork height", func(t *testing.T) {
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		core := &coreService{bc: bc}

		precompile := bunkernet.AddrCipherRegistry
		// Fallback context (e.g. bc.Context(ctx) without FeatureCtx) checks TipHeight+1.
		bc.EXPECT().Genesis().Return(g).Times(2)
		bc.EXPECT().TipHeight().Return(forkHeight - 2).Times(1) // next block is forkHeight - 1
		isPre, _, _, _ := core.isBunkerNetActive(context.Background()), false, false, error(nil)
		require.False(isPre, "tip+1 = forkHeight - 1 must not enable BunkerNet")

		bc.EXPECT().TipHeight().Return(forkHeight - 1).Times(1) // next block is forkHeight
		isPost := core.isBunkerNetActive(context.Background())
		require.True(isPost, "tip+1 = forkHeight must enable BunkerNet")

		// Explicit FeatureCtx controls pre/post fork without consulting bc.
		preCtx := protocol.WithFeatureCtx(genesis.WithGenesisContext(
			protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: forkHeight - 1}),
			g,
		))
		require.False(core.isBunkerNetActive(preCtx))

		postCtx := protocol.WithFeatureCtx(genesis.WithGenesisContext(
			protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: forkHeight}),
			g,
		))
		isContract, isStaking, isRewarding, err := core.checkContract(postCtx, &precompile)
		require.NoError(err)
		require.True(isContract)
		require.False(isStaking)
		require.False(isRewarding)
	})

	t.Run("eth_estimateGas routes to execution post-fork and transfer pre-fork", func(t *testing.T) {
		core := NewMockCoreService(ctrl)
		web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
		core.EXPECT().ChainID().Return(genesis.BunkerNetNativeChainID).Times(4)
		core.EXPECT().EVMNetworkID().Return(uint32(genesis.BunkerNetEVMChainID)).Times(4)
		core.EXPECT().Genesis().Return(g).Times(4)

		reqTemplate := func(blkParam string) gjson.Result {
			suffix := ""
			if blkParam != "" {
				suffix = `, "` + blkParam + `"`
			}
			return gjson.Parse(`{"params":[{
				"from":     "0x1111111111111111111111111111111111111111",
				"to":       "` + bunkernet.AddrBountyVault.Hex() + `",
				"gas":      "0x4c4b40",
				"gasPrice": "0xe8d4a51000",
				"value":    "0x0",
				"data":     "0x12345678"
			}` + suffix + `]}`)
		}

		// Explicit tip height 3 -> SimulateExecution runs at block 4 (forkHeight - 1):
		// IsBunkerNet(4) == false -> falls back to Account(IsContract=false) -> non-execution gas.
		core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{IsContract: false}, nil, nil)
		core.EXPECT().EstimateGasForNonExecution(gomock.Any()).Return(uint64(10400), nil)
		preIn := reqTemplate("0x3")
		preGas, err := web3svr.estimateGas(context.Background(), &preIn)
		require.NoError(err)
		require.Equal(uint64ToHex(21000), preGas.(string))

		// Explicit tip height 4 -> SimulateExecution runs at block 5 (forkHeight):
		// IsBunkerNet(5) == true -> routes directly to EstimateExecutionGasConsumptionAt.
		core.EXPECT().EstimateExecutionGasConsumptionAt(gomock.Any(), gomock.Any(), gomock.Any(), uint64(4)).
			Return(uint64(345678), []byte{0x01}, nil)
		postExplicit := reqTemplate("0x4")
		postGas, err := web3svr.estimateGas(context.Background(), &postExplicit)
		require.NoError(err)
		require.Equal(uint64ToHex(345678), postGas.(string))

		// Omitted block / "latest" sentinel (height=0) resolves TipHeight() and gates on TipHeight+1.
		core.EXPECT().TipHeight().Return(forkHeight - 2).Times(1) // Tip=3 -> execHeight=4 (pre-fork)
		core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{IsContract: false}, nil, nil)
		core.EXPECT().EstimateGasForNonExecution(gomock.Any()).Return(uint64(10400), nil)
		preLatest := reqTemplate("latest")
		preLatestGas, err := web3svr.estimateGas(context.Background(), &preLatest)
		require.NoError(err)
		require.Equal(uint64ToHex(21000), preLatestGas.(string))

		core.EXPECT().TipHeight().Return(forkHeight - 1).Times(1) // Tip=4 -> execHeight=5 (post-fork)
		core.EXPECT().EstimateExecutionGasConsumptionAt(gomock.Any(), gomock.Any(), gomock.Any(), uint64(0)).
			Return(uint64(456789), []byte{0x01}, nil)
		postOmitted := reqTemplate("")
		postOmittedGas, err := web3svr.estimateGas(context.Background(), &postOmitted)
		require.NoError(err)
		require.Equal(uint64ToHex(456789), postOmittedGas.(string))

		_ = big.NewInt(0)
		_ = common.Address{}
	})
}
