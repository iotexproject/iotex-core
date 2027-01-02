package api

import (
	"context"
	"math/big"
	"strconv"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_factory"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_poll"
)

type accountReadWorkingSet struct {
	protocol.StateManagerWithCloser
	closed bool
}

func (ws *accountReadWorkingSet) State(v interface{}, _ ...protocol.StateOption) (uint64, error) {
	v.(*state.Account).Balance = big.NewInt(25)
	return 11, nil
}
func (ws *accountReadWorkingSet) Close() { ws.closed = true }

func readTestContext(height uint64) context.Context {
	return protocol.WithBlockchainCtx(genesis.WithGenesisContext(context.Background(), genesis.Default), protocol.BlockchainCtx{
		Tip: protocol.TipInfo{Height: height},
	})
}

func TestLatestStateWorkingSet(t *testing.T) {
	for _, method := range []string{"balance", "code", "storage"} {
		t.Run(method, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			sf := mock_factory.NewMockFactory(ctrl)
			core := &coreService{bc: bc, sf: sf}
			ws := &accountReadWorkingSet{}
			bc.EXPECT().Context(gomock.Any()).Return(readTestContext(10), nil)
			sf.EXPECT().WorkingSet(gomock.Any()).Return(ws, nil)
			var err error
			switch method {
			case "balance":
				var balance string
				balance, err = core.BalanceAt(context.Background(), identityset.Address(0), 0)
				require.Equal(t, "25", balance)
			case "code":
				_, err = core.CodeAt(context.Background(), identityset.Address(0), 0)
			case "storage":
				_, err = core.ReadContractStorageAt(context.Background(), identityset.Address(0), make([]byte, 32), 0)
			}
			require.NoError(t, err)
			require.True(t, ws.closed)
		})
	}
}

// ReadContractStorage closes its working set; on an erigon archive node the
// working set holds a read-only DB transaction.
func TestReadContractStorageClosesWorkingSet(t *testing.T) {
	for _, readErr := range []error{nil, errors.New("read failed")} {
		ctrl := gomock.NewController(t)
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		sf := mock_factory.NewMockFactory(ctrl)
		core := &coreService{bc: bc, sf: sf}
		ws := &accountReadWorkingSet{}
		bc.EXPECT().Context(gomock.Any()).Return(readTestContext(10), nil)
		sf.EXPECT().WorkingSet(gomock.Any()).Return(ws, nil)
		patches := gomonkey.ApplyFunc(evm.ReadContractStorage, func(_ context.Context, sm protocol.StateManager, _ address.Address, _ []byte) ([]byte, error) {
			require.Same(t, ws, sm)
			require.False(t, ws.closed, "working set closed before the read")
			return []byte{1}, readErr
		})
		_, err := core.ReadContractStorage(context.Background(), identityset.Address(0), make([]byte, 32))
		patches.Reset()
		require.Equal(t, readErr, err)
		require.True(t, ws.closed)
	}
}

func TestReaderWithHeightClosesWorkingSet(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	sf := mock_factory.NewMockFactory(ctrl)
	core := &coreServiceReaderWithHeight{cs: &coreService{bc: bc, sf: sf}, height: 10}
	ws := &accountReadWorkingSet{}
	bc.EXPECT().Genesis().Return(genesis.Default)
	bc.EXPECT().ContextAtHeight(gomock.Any(), uint64(10)).Return(readTestContext(10), nil)
	sf.EXPECT().WorkingSetAtHeight(gomock.Any(), uint64(10)).DoAndReturn(
		func(ctx context.Context, _ uint64) (protocol.StateManagerWithCloser, error) {
			blkCtx, ok := protocol.GetBlockCtx(ctx)
			require.True(t, ok)
			require.Equal(t, uint64(10), blkCtx.BlockHeight)
			_, ok = protocol.GetBlockchainCtx(ctx)
			require.True(t, ok)
			_, ok = protocol.GetFeatureCtx(ctx)
			require.True(t, ok)
			return ws, nil
		})
	_, _, err := core.stateAndNonce(identityset.Address(0))
	require.NoError(t, err)
	require.True(t, ws.closed)
}

func TestStateWorkingSetExplicitHeight(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	sf := mock_factory.NewMockFactory(ctrl)
	core := &coreService{bc: bc, sf: sf}
	bc.EXPECT().ContextAtHeight(gomock.Any(), uint64(10)).Return(readTestContext(10), nil)
	sf.EXPECT().WorkingSetAtHeight(gomock.Any(), uint64(10)).Return(nil, factory.ErrNotSupported)
	_, err := core.BalanceAt(context.Background(), identityset.Address(0), 10)
	require.ErrorContains(t, err, factory.ErrNotSupported.Error())
}

func TestEpochMetaStateReader(t *testing.T) {
	for _, test := range []struct {
		name    string
		epoch   uint64
		archive bool
	}{{"current", 2, false}, {"current archive", 2, true}, {"previous", 1, false}, {"previous archive", 1, true}} {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			sf := mock_factory.NewMockFactory(ctrl)
			pp := mock_poll.NewMockProtocol(ctrl)
			registry := protocol.NewRegistry()
			rp := rolldpos.NewProtocol(2, 2, 1)
			require.NoError(t, rp.Register(registry))
			require.NoError(t, registry.Register("poll", pp))
			core := &coreService{bc: bc, sf: sf, registry: registry, archiveSupported: test.archive, readCache: NewReadCache()}
			bc.EXPECT().TipHeight().Return(uint64(4)).AnyTimes()
			bc.EXPECT().Context(gomock.Any()).Return(readTestContext(4), nil).AnyTimes()
			bc.EXPECT().Genesis().Return(genesis.Default).AnyTimes()
			pp.EXPECT().Name().Return("poll").AnyTimes()
			pp.EXPECT().ReadState(gomock.Any(), sf, []byte("GetGravityChainStartHeight"), gomock.Any()).Return([]byte("1"), uint64(4), nil)
			var reader protocol.StateReader = sf
			if test.archive && test.epoch == 1 {
				bc.EXPECT().ContextAtHeight(gomock.Any(), uint64(1)).Return(readTestContext(1), nil).Times(2)
				ws := &mockWS{}
				sf.EXPECT().WorkingSetAtHeight(gomock.Any(), uint64(1)).Return(ws, nil).Times(2)
				reader = ws
			}
			candidates := state.CandidateList{}
			data, err := candidates.Serialize()
			require.NoError(t, err)
			for _, method := range []string{"ActiveBlockProducersByEpoch", "BlockProducersByEpoch"} {
				pp.EXPECT().ReadState(gomock.Any(), reader, []byte(method), []byte(strconv.FormatUint(test.epoch, 10))).Return(data, rp.GetEpochHeight(test.epoch), nil)
			}
			blk, _ := buildBlockWithActions(t, 0)
			bc.EXPECT().BlockHeaderByHeight(gomock.Any()).Return(&blk.Header, nil).Times(2)
			meta, count, producers, err := core.EpochMeta(test.epoch)
			require.NoError(t, err)
			require.Equal(t, test.epoch, meta.Num)
			require.Equal(t, uint64(2), count)
			require.Empty(t, producers)
		})
	}
}

func TestReadStateCacheDuringCommit(t *testing.T) {
	for _, invalidate := range []bool{false, true} {
		t.Run(strconv.FormatBool(invalidate), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			sf := mock_factory.NewMockFactory(ctrl)
			pp := mock_poll.NewMockProtocol(ctrl)
			cache := NewReadCache()
			core := &coreService{bc: bc, sf: sf, registry: protocol.NewRegistry(), readCache: cache}
			tip := uint64(10)
			bc.EXPECT().TipHeight().DoAndReturn(func() uint64 { return tip }).AnyTimes()
			bc.EXPECT().Context(gomock.Any()).Return(readTestContext(10), nil)
			bc.EXPECT().Genesis().Return(genesis.Default)
			pp.EXPECT().Name().Return("poll")
			pp.EXPECT().ReadState(gomock.Any(), sf, []byte("method")).DoAndReturn(
				func(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
					tip = 11
					if invalidate {
						cache.Clear()
					}
					return []byte("value"), uint64(10), nil
				})
			data, height, err := core.readState(context.Background(), pp, "", []byte("method"))
			require.NoError(t, err)
			require.Equal(t, []byte("value"), data)
			require.Equal(t, uint64(10), height)
			key := ReadKey{Name: "poll", Height: "10", Method: []byte("method")}
			_, ok := cache.Get(key.Hash())
			require.False(t, ok)
		})
	}
}

func TestReadContractCacheDuringCommit(t *testing.T) {
	for _, phase := range []string{"unchanged", "before execution", "during execution", "cache clear"} {
		t.Run(phase, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			sf := mock_factory.NewMockFactory(ctrl)
			cache := NewReadCache()
			core := &coreService{bc: bc, sf: sf, readCache: cache}
			tip := uint64(10)
			bc.EXPECT().TipHeight().DoAndReturn(func() uint64 { return tip }).AnyTimes()
			bc.EXPECT().Genesis().DoAndReturn(func() genesis.Genesis {
				if phase == "before execution" {
					tip = 11
				}
				return genesis.Default
			}).AnyTimes()
			bc.EXPECT().Context(gomock.Any()).DoAndReturn(func(context.Context) (context.Context, error) { return readTestContext(tip), nil })
			ws := &accountReadWorkingSet{}
			sf.EXPECT().WorkingSet(gomock.Any()).Return(ws, nil)
			patches := gomonkey.ApplyFunc(evm.SimulateExecution, func(_ context.Context, _ protocol.StateManager, _ address.Address, _ action.TxDataForSimulation, _ ...protocol.SimulateOption) ([]byte, *action.Receipt, error) {
				if phase == "cache clear" {
					cache.Clear()
				} else if phase != "unchanged" {
					tip = 11
				}
				return []byte{1}, &action.Receipt{Status: 1}, nil
			})
			defer patches.Reset()
			execution := action.NewExecution(identityset.Address(1).String(), big.NewInt(0), nil)
			elp := (&action.EnvelopeBuilder{}).SetAction(execution).Build()
			// the read sets gas and nonce on the envelope: take the key first
			key, err := readContractCacheKey(10, identityset.Address(0), elp)
			require.NoError(t, err)
			result, _, err := core.ReadContract(context.Background(), identityset.Address(0), elp)
			require.NoError(t, err)
			require.Equal(t, "01", result)
			_, ok := cache.Get(key)
			require.Equal(t, phase == "unchanged", ok)
			require.True(t, ws.closed)
		})
	}
}

// "latest" is served from the latest working set, never from a height: the
// API tip is capped at the indexer height, which a non-archive node rejects as
// historical while the indexer lags the state.
func TestConfirmedNonceReadsLatestState(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	sf := mock_factory.NewMockFactory(ctrl)
	core := &coreService{bc: bc, sf: sf}
	ws := &accountReadWorkingSet{}
	bc.EXPECT().Context(gomock.Any()).Return(readTestContext(10), nil)
	sf.EXPECT().WorkingSet(gomock.Any()).Return(ws, nil)
	nonce, err := core.ConfirmedNonce(context.Background(), identityset.Address(0))
	require.NoError(t, err)
	require.Equal(t, uint64(1), nonce)
	require.True(t, ws.closed)
}

func TestConfirmedNonceAtGenesis(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	sf := mock_factory.NewMockFactory(ctrl)
	core := &coreService{bc: bc, sf: sf}
	ws := &accountReadWorkingSet{}
	bc.EXPECT().ContextAtHeight(gomock.Any(), uint64(0)).Return(readTestContext(0), nil)
	sf.EXPECT().WorkingSetAtHeight(gomock.Any(), uint64(0)).Return(ws, nil)
	nonce, err := core.PendingNonceAt(context.Background(), identityset.Address(0), 0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), nonce)
	require.True(t, ws.closed)
}

func TestEpochMetaStateHeight(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	sf := mock_factory.NewMockFactory(ctrl)
	pp := mock_poll.NewMockProtocol(ctrl)
	registry := protocol.NewRegistry()
	rp := rolldpos.NewProtocol(2, 2, 1)
	require.NoError(t, rp.Register(registry))
	require.NoError(t, registry.Register("poll", pp))
	core := &coreService{bc: bc, sf: sf, registry: registry, readCache: NewReadCache()}
	bc.EXPECT().TipHeight().Return(uint64(4)).AnyTimes()
	bc.EXPECT().Context(gomock.Any()).Return(readTestContext(4), nil).AnyTimes()
	bc.EXPECT().Genesis().Return(genesis.Default).AnyTimes()
	pp.EXPECT().Name().Return("poll").AnyTimes()
	pp.EXPECT().ReadState(gomock.Any(), sf, []byte("GetGravityChainStartHeight"), gomock.Any()).Return([]byte("1"), uint64(4), nil)
	pp.EXPECT().ReadState(gomock.Any(), sf, []byte("ActiveBlockProducersByEpoch"), []byte("1")).Return([]byte{}, uint64(4), nil)
	_, _, _, err := core.EpochMeta(1)
	require.ErrorContains(t, err, ErrArchiveNotSupported.Error())
}

func TestReadStateCachedHistoricalHeightOnNonArchiveNode(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	pp := mock_poll.NewMockProtocol(ctrl)
	registry := protocol.NewRegistry()
	require.NoError(t, registry.Register("poll", pp))

	cache := NewReadCache()
	core := &coreService{
		bc:               bc,
		dao:              dao,
		registry:         registry,
		archiveSupported: false,
		readCache:        cache,
	}

	// Populate readCache for a historical epoch-start height (height=5 < tip=10),
	// mirroring how GetEpochMeta populates ActiveBlockProducersByEpoch before
	// ioctl node delegate reads ProbationListByEpoch and ActiveBlockProducersByEpoch.
	cachedKey := ReadKey{
		Name:   "poll",
		Height: "5",
		Method: []byte("ActiveBlockProducersByEpoch"),
		Args:   [][]byte{[]byte("2")},
	}
	cache.Put(cachedKey.Hash(), []byte("cached-producers"))

	bc.EXPECT().TipHeight().Return(uint64(10)).Times(3)
	pp.EXPECT().Name().Return("poll").Times(2)
	dao.EXPECT().GetBlockHash(uint64(5)).Return(hash.ZeroHash256, nil)

	// 1. Uncached ProbationListByEpoch at epoch start height returns codes.NotFound
	// with ErrArchiveNotSupported's message so released ioctl skips probation data.
	_, err := core.ReadState("poll", "5", []byte("ProbationListByEpoch"), [][]byte{[]byte("2")})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.ErrorContains(t, err, ErrArchiveNotSupported.Error())

	// 2. Cached ActiveBlockProducersByEpoch at epoch start height succeeds.
	resp, err := core.ReadState("poll", "5", []byte("ActiveBlockProducersByEpoch"), [][]byte{[]byte("2")})
	require.NoError(t, err)
	require.Equal(t, []byte("cached-producers"), resp.Data)
	require.Equal(t, uint64(5), resp.BlockIdentifier.Height)

	// 3. Future height (tip + 1) still returns codes.InvalidArgument.
	_, err = core.ReadState("poll", "11", []byte("ActiveBlockProducersByEpoch"), [][]byte{[]byte("3")})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
