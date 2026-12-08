// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package gasstation

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

type (
	testConfig struct {
		Genesis    genesis.Genesis
		Chain      blockchain.Config
		ActPool    actpool.Config
		GasStation Config
	}
	testActionGas []struct {
		gasPrice    uint64
		gasConsumed uint64
	}
	testCase struct {
		name           string
		blocks         []testActionGas
		expectGasPrice uint64
	}
)

func TestNewGasStation(t *testing.T) {
	require := require.New(t)
	require.NotNil(NewGasStation(nil, nil, DefaultConfig))
}

func newTestConfig() testConfig {
	cfg := testConfig{
		Genesis:    genesis.TestDefault(),
		Chain:      blockchain.DefaultConfig,
		ActPool:    actpool.DefaultConfig,
		GasStation: DefaultConfig,
	}
	cfg.Genesis.BlockGasLimit = uint64(100000)
	cfg.Genesis.EnableGravityChainVoting = false

	return cfg
}

func TestSuggestGasPriceForUserAction(t *testing.T) {
	ctx := context.Background()
	cfg := newTestConfig()
	registry := protocol.NewRegistry()
	acc := account.NewProtocol(rewarding.DepositGas)
	require.NoError(t, acc.Register(registry))
	rp := rolldpos.NewProtocol(cfg.Genesis.NumCandidateDelegates, cfg.Genesis.NumDelegates, cfg.Genesis.NumSubEpochs)
	require.NoError(t, rp.Register(registry))
	factoryCfg := factory.GenerateConfig(cfg.Chain, cfg.Genesis)
	sf, err := factory.NewStateDB(factoryCfg, db.NewMemKVStore(), factory.RegistryStateDBOption(registry))
	require.NoError(t, err)
	ap, err := actpool.NewActPool(cfg.Genesis, sf, cfg.ActPool)
	require.NoError(t, err)
	store, err := filedao.NewFileDAOInMemForTest()
	require.NoError(t, err)
	blkMemDao := blockdao.NewBlockDAOWithIndexersAndCache(store, []blockdao.BlockIndexer{sf}, 16)
	bc := blockchain.NewBlockchain(
		cfg.Chain,
		cfg.Genesis,
		blkMemDao,
		factory.NewMinter(sf, ap),
		blockchain.BlockValidatorOption(block.NewValidator(
			sf,
			protocol.NewGenericValidator(sf, accountutil.AccountState),
		)),
	)
	ep := execution.NewProtocol(blkMemDao.GetBlockHash, rewarding.DepositGas, func(u uint64) (time.Time, error) { return time.Time{}, nil }, nil)
	require.NoError(t, ep.Register(registry))
	rewardingProtocol := rewarding.NewProtocol(cfg.Genesis.Rewarding)
	require.NoError(t, rewardingProtocol.Register(registry))
	require.NoError(t, bc.Start(ctx))
	defer func() {
		require.NoError(t, bc.Stop(ctx))
	}()

	for i := 0; i < 30; i++ {
		tsf := action.NewTransfer(big.NewInt(100), identityset.Address(27).String(), []byte{})
		elp1 := (&action.EnvelopeBuilder{}).SetAction(tsf).SetNonce(uint64(i) + 1).SetGasLimit(100000).
			SetGasPrice(big.NewInt(1).Mul(big.NewInt(int64(i)+10), big.NewInt(unit.Qev))).Build()
		selp1, err := action.Sign(elp1, identityset.PrivateKey(0))
		require.NoError(t, err)

		require.NoError(t, ap.Add(context.Background(), selp1))

		blk, err := bc.MintNewBlock(testutil.TimestampNow())
		require.NoError(t, err)
		require.Equal(t, 2, len(blk.Actions))
		require.Equal(t, 2, len(blk.Receipts))
		var gasConsumed uint64
		for _, receipt := range blk.Receipts {
			gasConsumed += receipt.GasConsumed
		}
		require.True(t, gasConsumed <= cfg.Genesis.BlockGasLimit)
		require.NoError(t, bc.CommitBlock(blk))
	}
	height := bc.TipHeight()
	fmt.Printf("Open blockchain pass, height = %d\n", height)

	gs := NewGasStation(bc, blkMemDao, cfg.GasStation)
	require.NotNil(t, gs)

	gp, err := gs.SuggestGasPrice()
	require.NoError(t, err)
	// i from 10 to 29,gasprice for 20 to 39,60%*20+20=31
	require.Equal(
		t,
		big.NewInt(1).Mul(big.NewInt(int64(31)), big.NewInt(unit.Qev)).Uint64()*9/10,
		gp,
	)
}

func TestSuggestGasPriceForSystemAction(t *testing.T) {
	ctx := context.Background()
	cfg := newTestConfig()
	registry := protocol.NewRegistry()
	acc := account.NewProtocol(rewarding.DepositGas)
	require.NoError(t, acc.Register(registry))
	rp := rolldpos.NewProtocol(cfg.Genesis.NumCandidateDelegates, cfg.Genesis.NumDelegates, cfg.Genesis.NumSubEpochs)
	require.NoError(t, rp.Register(registry))
	factoryCfg := factory.GenerateConfig(cfg.Chain, cfg.Genesis)
	sf, err := factory.NewStateDB(factoryCfg, db.NewMemKVStore(), factory.RegistryStateDBOption(registry))
	require.NoError(t, err)
	ap, err := actpool.NewActPool(cfg.Genesis, sf, cfg.ActPool)
	require.NoError(t, err)
	store, err := filedao.NewFileDAOInMemForTest()
	require.NoError(t, err)
	blkMemDao := blockdao.NewBlockDAOWithIndexersAndCache(store, []blockdao.BlockIndexer{sf}, 16)
	bc := blockchain.NewBlockchain(
		cfg.Chain,
		cfg.Genesis,
		blkMemDao,
		factory.NewMinter(sf, ap),
		blockchain.BlockValidatorOption(block.NewValidator(
			sf,
			protocol.NewGenericValidator(sf, accountutil.AccountState),
		)),
	)
	ep := execution.NewProtocol(blkMemDao.GetBlockHash, rewarding.DepositGas, func(u uint64) (time.Time, error) { return time.Time{}, nil }, nil)
	require.NoError(t, ep.Register(registry))
	rewardingProtocol := rewarding.NewProtocol(cfg.Genesis.Rewarding)
	require.NoError(t, rewardingProtocol.Register(registry))
	require.NoError(t, bc.Start(ctx))
	defer func() {
		require.NoError(t, bc.Stop(ctx))
	}()

	for i := 0; i < 30; i++ {
		blk, err := bc.MintNewBlock(testutil.TimestampNow())
		require.NoError(t, err)
		require.Equal(t, 1, len(blk.Actions))
		require.Equal(t, 1, len(blk.Receipts))
		var gasConsumed uint64
		for _, receipt := range blk.Receipts {
			gasConsumed += receipt.GasConsumed
		}
		require.True(t, gasConsumed <= cfg.Genesis.BlockGasLimit)
		require.NoError(t, bc.CommitBlock(blk))
	}
	height := bc.TipHeight()
	fmt.Printf("Open blockchain pass, height = %d\n", height)

	gs := NewGasStation(bc, blkMemDao, cfg.GasStation)
	require.NotNil(t, gs)

	gp, err := gs.SuggestGasPrice()
	fmt.Println(gp)
	require.NoError(t, err)
	// i from 10 to 29,gasprice for 20 to 39,60%*20+20=31
	require.Equal(t, gs.cfg.DefaultGas, gp)
}

func TestSuggestGasPrice_GasConsumed(t *testing.T) {
	cases := []testCase{
		{
			name: "gas consumed > maxGas/2",
			blocks: []testActionGas{
				{{uint64(unit.Qev) * 2, 100000000}},
				{{uint64(unit.Qev) * 2, 100000000}},
				{{uint64(unit.Qev) * 2, 100000000}},
				{{uint64(unit.Qev) * 2, 100000000}},
				{{uint64(unit.Qev) * 2, 100000000}},
				{{uint64(unit.Qev) * 2, 200000000}},
			},
			expectGasPrice: 2200000000000,
		},
		{
			name: "gas consumed < maxGas/5",
			blocks: []testActionGas{
				{{uint64(unit.Qev) * 2, 1000000}},
				{{uint64(unit.Qev) * 2, 1000000}},
				{{uint64(unit.Qev) * 2, 1000000}},
				{{uint64(unit.Qev) * 2, 1000000}},
				{{uint64(unit.Qev) * 2, 1000000}},
				{{uint64(unit.Qev) * 2, 2000000}},
			},
			expectGasPrice: 1800000000000,
		},
		{
			name: "gas consumed between maxGas/5 - maxGas/2",
			blocks: []testActionGas{
				{{uint64(unit.Qev) * 2, 10000000}},
				{{uint64(unit.Qev) * 2, 10000000}},
				{{uint64(unit.Qev) * 2, 10000000}},
				{{uint64(unit.Qev) * 2, 10000000}},
				{{uint64(unit.Qev) * 2, 10000000}},
				{{uint64(unit.Qev) * 2, 5000000}},
			},
			expectGasPrice: 2000000000000,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := require.New(t)
			blocks := prepareBlocks(r, c.blocks)
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			dao := mock_blockdao.NewMockBlockDAO(ctrl)
			gs := NewGasStation(bc, dao, DefaultConfig)
			bc.EXPECT().TipHeight().Return(uint64(len(blocks) - 1)).Times(1)
			bc.EXPECT().Genesis().Return(genesis.TestDefault()).Times(1)
			dao.EXPECT().GetBlockByHeight(gomock.Any()).DoAndReturn(
				func(height uint64) (*block.Block, error) {
					return blocks[height], nil
				},
			).AnyTimes()
			gp, err := gs.SuggestGasPrice()
			r.NoError(err)
			r.Equal(c.expectGasPrice, gp)
		})
	}
}

func prepareBlocks(r *require.Assertions, cases []testActionGas) map[uint64]*block.Block {
	blocks := map[uint64]*block.Block{}
	for i := range cases {
		actions := []*action.SealedEnvelope{}
		receipts := []*action.Receipt{}
		for _, gas := range cases[i] {
			seale, err := action.SignedTransfer(identityset.Address(1).String(), identityset.PrivateKey(1), 1, big.NewInt(0), []byte{}, 1000, big.NewInt(int64(gas.gasPrice)))
			r.NoError(err)
			actions = append(actions, seale)
			receipts = append(receipts, &action.Receipt{GasConsumed: gas.gasConsumed})
		}
		blocks[uint64(i)] = &block.Block{
			Body:     block.Body{Actions: actions},
			Receipts: receipts,
		}
	}
	return blocks
}

func TestFeeHistoryOrderingAndCache(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	g := genesis.TestDefault()
	bc.EXPECT().Genesis().Return(g).AnyTimes()
	gs := NewGasStation(bc, dao, DefaultConfig)
	blocks := make(map[uint64]*block.Block)
	for height := uint64(1); height <= 3; height++ {
		blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(height).
			SetGasUsed(height * 100).SetBaseFee(new(big.Int).SetUint64(height)).
			SetBlobGasUsed(height * 131072).SetExcessBlobGas(height * 10000000).
			SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		blocks[height] = &blk
		dao.EXPECT().GetBlockByHeight(height).Return(&blk, nil).AnyTimes()
		receipts := []*action.Receipt{
			(&action.Receipt{GasConsumed: 90}).AddTransactionLogs(&action.TransactionLog{Type: iotextypes.TransactionLogType_PRIORITY_FEE, Amount: new(big.Int).SetUint64(180 * height)}),
			(&action.Receipt{GasConsumed: 10}).AddTransactionLogs(&action.TransactionLog{Type: iotextypes.TransactionLogType_PRIORITY_FEE, Amount: new(big.Int).SetUint64(100 * height)}),
			{GasConsumed: 0},
		}
		dao.EXPECT().GetReceipts(height).Return(receipts, nil).Times(1)
	}
	for pass := 0; pass < 3; pass++ {
		oldest, rewards, baseFees, ratios, blobFees, blobRatios, err := gs.FeeHistory(context.Background(), 3, 3, []float64{0, 50, 90, 100})
		require.NoError(t, err)
		require.EqualValues(t, 1, oldest)
		for i := 0; i < 3; i++ {
			require.Equal(t, big.NewInt(int64(i+1)), baseFees[i])
			require.Equal(t, float64((i+1)*100)/float64(g.BlockGasLimitByHeight(uint64(i+1))), ratios[i])
			require.Equal(t, protocol.CalcBlobFee(blocks[uint64(i+1)].ExcessBlobGas()), blobFees[i])
			require.Equal(t, float64((i+1)*131072)/float64(action.MaxBlobGasPerBlock), blobRatios[i])
			require.Equal(t, []*big.Int{big.NewInt(int64(2 * (i + 1))), big.NewInt(int64(2 * (i + 1))), big.NewInt(int64(2 * (i + 1))), big.NewInt(int64(10 * (i + 1)))}, rewards[i])
		}
		require.Len(t, baseFees, 4)
		last := blocks[3]
		require.Equal(t, protocol.CalcBaseFee(g.Blockchain, &protocol.TipInfo{Height: 3, GasUsed: last.GasUsed(), BaseFee: last.BaseFee()}), baseFees[3])
		require.Equal(t, protocol.CalcBlobFee(protocol.CalcExcessBlobGas(last.ExcessBlobGas(), last.BlobGasUsed())), blobFees[3])
		for _, fee := range baseFees {
			if fee != nil {
				fee.SetInt64(999)
			}
		}
		for _, fee := range blobFees {
			fee.SetInt64(999)
		}
		for _, row := range rewards {
			for _, fee := range row {
				fee.SetInt64(999)
			}
		}
	}
}

func TestFeesPercentilesEmpty(t *testing.T) {
	require.Equal(t, []*big.Int{big.NewInt(0), big.NewInt(0)}, feesPercentiles(nil, []float64{0, 100}))
}

func TestFeeHistoryPercentileLimit(t *testing.T) {
	for _, count := range []int{100, 101} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			dao := mock_blockdao.NewMockBlockDAO(ctrl)
			gs := NewGasStation(bc, dao, DefaultConfig)
			percentiles := make([]float64, count)
			for i := range percentiles {
				percentiles[i] = float64(i)
			}
			if count == 100 {
				bc.EXPECT().Genesis().Return(genesis.TestDefault())
				dao.EXPECT().GetBlockByHeight(uint64(1)).Return(&block.Block{}, nil)
				dao.EXPECT().GetReceipts(uint64(1)).Return(nil, nil)
			}
			_, rewards, _, _, _, _, err := gs.FeeHistory(context.Background(), 1, 1, percentiles)
			if count > 100 {
				require.Equal(t, codes.InvalidArgument, status.Code(err))
				require.Equal(t, "reward percentile count must not exceed 100", status.Convert(err).Message())
				return
			}
			require.NoError(t, err)
			require.Len(t, rewards, 1)
			require.Len(t, rewards[0], count)
		})
	}
}

func TestFeesPercentilesAscending(t *testing.T) {
	fees := []gasReward{
		{tip: big.NewInt(2), gas: 10},
		{tip: big.NewInt(5), gas: 20},
		{tip: big.NewInt(9), gas: 30},
		{tip: big.NewInt(15), gas: 40},
	}
	percentiles := []float64{0, 10, 11, 30, 31, 60, 61, 99, 100}
	want := []*big.Int{
		big.NewInt(2), big.NewInt(2), big.NewInt(5), big.NewInt(5),
		big.NewInt(9), big.NewInt(9), big.NewInt(15), big.NewInt(15), big.NewInt(15),
	}
	require.Equal(t, want, feesPercentiles(fees, percentiles))
}

func TestFeeHistoryLastBlockZero(t *testing.T) {
	for _, blocks := range []uint64{0, 1, 1024, math.MaxUint64} {
		t.Run(fmt.Sprint(blocks), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			dao := mock_blockdao.NewMockBlockDAO(ctrl)
			gs := NewGasStation(bc, dao, DefaultConfig)
			oldest, rewards, baseFees, ratios, blobFees, blobRatios, err := gs.FeeHistory(context.Background(), blocks, 0, []float64{0, 100})
			require.NoError(t, err)
			require.Zero(t, oldest)
			require.Nil(t, rewards)
			require.Nil(t, baseFees)
			require.Nil(t, ratios)
			require.Nil(t, blobFees)
			require.Nil(t, blobRatios)
		})
	}
}

func TestSuggestGasPriceReceiptsAndRange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		price *big.Int
		gas   uint64
		want  uint64
	}{
		{"receipt load", big.NewInt(100), 100, 110},
		{"price range", new(big.Int).Lsh(big.NewInt(1), 64), 100, math.MaxUint64},
		{"adjustment range", new(big.Int).SetUint64(math.MaxUint64), 100, math.MaxUint64},
		{"adjustment before saturation", new(big.Int).Lsh(big.NewInt(1), 64), 1, 16602069666338596455},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			dao := mock_blockdao.NewMockBlockDAO(ctrl)
			g := genesis.TestDefault()
			g.BlockGasLimit = 100
			bc.EXPECT().Genesis().Return(g)
			bc.EXPECT().TipHeight().Return(uint64(1))
			act, err := action.SignedTransfer(identityset.Address(1).String(), identityset.PrivateKey(0), 1, big.NewInt(0), nil, 100, tc.price)
			require.NoError(t, err)
			blk := &block.Block{Body: block.Body{Actions: []*action.SealedEnvelope{act}}}
			dao.EXPECT().GetBlockByHeight(uint64(1)).Return(blk, nil)
			dao.EXPECT().GetReceipts(uint64(1)).Return([]*action.Receipt{{GasConsumed: tc.gas}}, nil)
			cfg := DefaultConfig
			cfg.DefaultGas = 1
			price, err := NewGasStation(bc, dao, cfg).SuggestGasPrice()
			require.NoError(t, err)
			require.Equal(t, tc.want, price)
		})
	}
}

func TestFeeHistoryBlobSunset(t *testing.T) {
	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 2
	g.ToBeEnabledBlockHeight = 6
	for _, tip := range []uint64{4, 5} {
		t.Run(fmt.Sprint(tip), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			dao := mock_blockdao.NewMockBlockDAO(ctrl)
			blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(tip).
				SetBaseFee(big.NewInt(action.InitialBaseFee)).SetBlobGasUsed(action.MaxBlobGasPerBlock).
				SetExcessBlobGas(10000000).SignAndBuild(identityset.PrivateKey(0))
			require.NoError(t, err)
			bc.EXPECT().Genesis().Return(g).AnyTimes()
			bc.EXPECT().TipHeight().Return(tip).AnyTimes()
			dao.EXPECT().GetBlockByHeight(tip).Return(&blk, nil).AnyTimes()
			gs := NewGasStation(bc, dao, DefaultConfig)
			// Exercise both a cache miss and a cache hit at the fork boundary.
			for i := 0; i < 2; i++ {
				_, _, _, _, fees, _, err := gs.FeeHistory(context.Background(), 1, tip, nil)
				require.NoError(t, err)
				require.Len(t, fees, 2)
				require.Equal(t, protocol.CalcBlobFee(10000000), fees[0])
				if tip == 5 {
					require.Equal(t, big.NewInt(1), fees[1])
				} else {
					require.Equal(t, protocol.CalcBlobFee(protocol.CalcExcessBlobGas(10000000, action.MaxBlobGasPerBlock)), fees[1])
				}
			}
		})
	}
}
