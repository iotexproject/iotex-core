// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/api/logfilter"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockindex"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestResourceBoundsTracer(t *testing.T) {
	name := "muxTracer"
	_, _, err := parseTracer(context.Background(), nil, &tracers.TraceConfig{Tracer: &name, TracerConfig: json.RawMessage(`{"{setup: function(){while(true){} }}":{}}`)})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Contains(t, err.Error(), "unsupported tracer: muxTracer")
	ctx, cancel := context.WithCancel(tracerCtxForTest())
	tr, cleanup, err := parseTracer(ctx, nil, nil)
	require.NoError(t, err)
	defer cleanup()
	cancel()
	require.Eventually(t, func() bool { _, err := tr.GetResult(); return err != nil }, time.Second, time.Millisecond)
}

func TestResourceBoundsLogFilters(t *testing.T) {
	valid := &iotexapi.LogsFilter{Address: make([]string, _maxFilterAddresses), Topics: make([]*iotexapi.Topics, _maxFilterTopics)}
	for i := range valid.Topics {
		valid.Topics[i] = &iotexapi.Topics{Topic: make([][]byte, _maxFilterSubTopics)}
	}
	require.NoError(t, validateLogsFilter(valid))
	for _, filter := range []*iotexapi.LogsFilter{
		nil,
		{Address: make([]string, _maxFilterAddresses+1)},
		{Address: []string{strings.Repeat("a", 65)}},
		{Topics: make([]*iotexapi.Topics, _maxFilterTopics+1)},
		{Topics: []*iotexapi.Topics{{Topic: make([][]byte, _maxFilterSubTopics+1)}}},
		{Topics: []*iotexapi.Topics{{Topic: [][]byte{make([]byte, 33)}}}},
	} {
		handler := newGRPCHandler(nil) // invalid filters must never reach core or listener
		_, err := handler.GetLogs(context.Background(), &iotexapi.GetLogsRequest{Filter: filter})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Equal(t, codes.InvalidArgument, status.Code(handler.StreamLogs(&iotexapi.StreamLogsRequest{Filter: filter}, nil)))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := (&coreService{}).LogsInRangeWithContext(ctx, nil, 1, 100, 0)
	require.ErrorIs(t, err, context.Canceled)
}

func TestResourceBoundsActPool(t *testing.T) {
	tooMany := make([]string, maxActPoolActions+1)
	_, err := (&coreService{}).ActionsInActPool(tooMany)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = newGRPCHandler(nil).GetActPoolActions(context.Background(), &iotexapi.GetActPoolActionsRequest{ActionHashes: tooMany})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	ctrl := gomock.NewController(t)
	pool := mock_actpool.NewMockActPool(ctrl)
	core := &coreService{ap: pool}
	h := hash.Hash256b([]byte("action"))
	sealed := &action.SealedEnvelope{}
	pool.EXPECT().GetActionByHash(h).Return(sealed, nil).Times(1)
	actions, err := core.ActionsInActPool([]string{hex.EncodeToString(h[:]), hex.EncodeToString(h[:])})
	require.NoError(t, err)
	require.Len(t, actions, 1)
	pool.EXPECT().PendingActionMap().Return(map[string][]*action.SealedEnvelope{"a": make([]*action.SealedEnvelope, 200), "b": make([]*action.SealedEnvelope, 200)})
	actions, err = core.ActionsInActPool(nil)
	require.NoError(t, err)
	require.Len(t, actions, maxActPoolActions)
	server := NewGRPCServer(nil, nil, 1, 1)
	defer server.svr.Stop()
	require.EqualValues(t, maxGRPCSendMsgBytes, reflect.ValueOf(server.svr).Elem().FieldByName("opts").FieldByName("maxSendMessageSize").Int())
}

func TestResourceBoundsReadCache(t *testing.T) {
	cache := NewReadCache()
	key := func(i int) hash.Hash160 { return hash.Hash160b([]byte(strconv.Itoa(i))) }
	value := make([]byte, maxReadCacheEntryBytes)
	cache.Put(key(0), value)
	cache.Put(key(0), []byte{1})
	require.Equal(t, 1, cache.totalBytes)
	cache.PutIfGeneration(key(1), make([]byte, maxReadCacheEntryBytes+1), cache.Generation())
	require.Equal(t, 1, cache.totalBytes)
	for i := 0; i <= maxReadCacheTotalBytes/maxReadCacheEntryBytes; i++ {
		cache.Put(key(i), value)
	}
	require.Equal(t, maxReadCacheTotalBytes, cache.totalBytes)
	_, ok := cache.Get(key(0))
	require.False(t, ok)
	generation := cache.Generation()
	cache.Clear()
	cache.PutIfGeneration(key(0), value, generation)
	require.Zero(t, cache.totalBytes)
	cache.Put(key(0), []byte{1})
	for i := 1; i <= _readCacheCapacity; i++ {
		cache.Put(key(i), []byte{1})
	}
	require.Equal(t, _readCacheCapacity, cache.totalBytes)
	cache.Clear()
	require.Zero(t, cache.totalBytes)
}

type resourceBoundsWeb3 func(context.Context, io.Reader, apitypes.Web3ResponseWriter) error

func (f resourceBoundsWeb3) HandlePOSTReq(ctx context.Context, r io.Reader, w apitypes.Web3ResponseWriter) error {
	return f(ctx, r, w)
}

func TestResourceBoundsWebsocket(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	h := NewWebsocketHandler(nil, resourceBoundsWeb3(func(context.Context, io.Reader, apitypes.Web3ResponseWriter) error {
		calls.Add(1)
		close(entered)
		<-release
		return nil
	}), nil, 1)
	done := make(chan error, 1)
	go func() { done <- h.handleRequest(context.Background(), nil, nil) }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, h.handleRequest(ctx, nil, nil), context.DeadlineExceeded)
	require.EqualValues(t, 1, calls.Load())
	close(release)
	require.NoError(t, <-done)
	require.True(t, h.sem.TryAcquire(1))
	h.sem.Release(1)
	require.True(t, h.connections.TryAcquire(maxWebsocketConnections))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	h.connections.Release(maxWebsocketConnections)
	// A failed upgrade must release its connection slot.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	require.True(t, h.connections.TryAcquire(maxWebsocketConnections))
	h.connections.Release(maxWebsocketConnections)
}

func TestResourceBoundsSimulationAndBatchCancellation(t *testing.T) {
	ctx, cleanup := simulationContext(context.Background())
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	require.WithinDuration(t, time.Now().Add(defaultSimulationTimeout), deadline, time.Second)
	require.NotNil(t, evm.GetTraceCanceller(ctx))
	cleanup()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := (&coreService{}).simulateExecution(ctx, 0, false, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = (&coreService{}).estimateExecutionGasConsumptionAt(ctx, nil, nil, 0)
	require.ErrorIs(t, err, context.Canceled)
	handler := &web3Handler{batchRequestLimit: 2}
	err = handler.HandlePOSTReq(ctx, strings.NewReader(`[{"method":"eth_blockNumber","id":1}]`), nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestResourceBoundsSimulationDeadline(t *testing.T) {
	for _, tracing := range []bool{false, true} {
		name := "simulation"
		if tracing {
			name = "tracing"
		}
		t.Run(name, func(t *testing.T) {
			parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if tracing {
				parent = evm.WithTraceCanceller(parent, evm.NewTraceCanceller())
			}
			started := time.Now()
			ctx, cleanup := simulationContext(parent)
			defer cleanup()
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			if tracing {
				parentDeadline, _ := parent.Deadline()
				require.Equal(t, parentDeadline, deadline)
				require.Same(t, parent, ctx)
				cleanup()
				require.NoError(t, parent.Err())
			} else {
				require.WithinRange(t, deadline, started.Add(defaultSimulationTimeout), time.Now().Add(defaultSimulationTimeout))
				require.NotNil(t, evm.GetTraceCanceller(ctx))
			}
		})
	}
}

func TestResourceBoundsFailedReadNotCached(t *testing.T) {
	for _, receiptStatus := range []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_Success, iotextypes.ReceiptStatus_ErrExecutionReverted} {
		ctrl := gomock.NewController(t)
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		cache := NewReadCache()
		core := &coreService{bc: bc, readCache: cache}
		bc.EXPECT().Genesis().Return(genesis.Default).AnyTimes()
		calls := 0
		patch := gomonkey.NewPatches().ApplyPrivateMethod(core, "simulateExecution", func(context.Context, uint64, bool, address.Address, action.Envelope, ...protocol.SimulateOption) ([]byte, *action.Receipt, error) {
			calls++
			return []byte{1}, &action.Receipt{Status: uint64(receiptStatus)}, nil
		})
		execution := action.NewExecution(identityset.Address(1).String(), big.NewInt(0), nil)
		elp := (&action.EnvelopeBuilder{}).SetAction(execution).Build()
		for range 2 {
			_, _, err := core.readContract(context.Background(), hash.Hash160{}, 1, true, identityset.Address(0), elp)
			require.NoError(t, err)
		}
		patch.Reset()
		if receiptStatus == iotextypes.ReceiptStatus_Success {
			require.Equal(t, 1, calls)
		} else {
			require.Equal(t, 2, calls)
		}
	}
}

func TestResourceBoundsGasSearchCancellation(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	core := &coreService{bc: bc}
	bc.EXPECT().Genesis().Return(genesis.Default)
	bc.EXPECT().TipHeight().Return(uint64(1))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	patch := gomonkey.NewPatches().ApplyPrivateMethod(core, "isGasLimitEnough", func(context.Context, address.Address, action.Envelope, uint64, ...protocol.SimulateOption) (bool, *action.Receipt, []byte, error) {
		calls++
		if calls == 2 {
			cancel()
		}
		return calls == 1, &action.Receipt{Status: 1, GasConsumed: 100}, nil, nil
	})
	defer patch.Reset()
	elp := (&action.EnvelopeBuilder{}).SetAction(action.NewExecution(identityset.Address(1).String(), big.NewInt(0), nil)).Build()
	_, _, err := core.estimateExecutionGasConsumptionAt(ctx, elp, identityset.Address(0), 0)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, calls, "binary search must stop before another simulation")
}

func TestResourceBoundsLogScanCancellation(t *testing.T) {
	ctrl := gomock.NewController(t)
	index := mock_blockindex.NewMockBloomFilterIndexer(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	core := &coreService{bfIndexer: index, dao: dao, cfg: Config{RangeQueryLimit: 1000}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	index.EXPECT().Height().Return(uint64(1000), nil)
	blocks := make([]uint64, 1000)
	for i := range blocks {
		blocks[i] = uint64(i + 1)
	}
	index.EXPECT().FilterBlocksInRange(gomock.Any(), uint64(1), uint64(1000), uint64(0)).Return(blocks, nil)
	dao.EXPECT().GetBlockHash(gomock.Any()).Return(hash.Hash256{}, nil).AnyTimes()
	var scanned atomic.Int32
	patch := gomonkey.NewPatches().ApplyPrivateMethod(core, "logsInBlock", func(*logfilter.LogFilter, uint64) ([]*action.Log, error) {
		scanned.Add(1)
		cancel()
		return nil, nil
	})
	defer patch.Reset()
	_, _, err := logsInRangeWithContext(ctx, core, logfilter.NewLogFilter(&iotexapi.LogsFilter{}), 1, 1000, 0)
	require.ErrorIs(t, err, context.Canceled)
	require.LessOrEqual(t, scanned.Load(), int32(_workerNumbers))
}

func TestResourceBoundsBatchStopsBetweenItems(t *testing.T) {
	handler := &web3Handler{batchRequestLimit: 2}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	patch := gomonkey.NewPatches().ApplyPrivateMethod(handler, "handleWeb3Req", func(context.Context, *gjson.Result, apitypes.Web3ResponseWriter) error {
		calls++
		cancel()
		return nil
	})
	defer patch.Reset()
	err := handler.HandlePOSTReq(ctx, strings.NewReader(`[{"method":"eth_blockNumber","id":1},{"method":"eth_blockNumber","id":2}]`), nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
}

// Exercise the watchdog against opcode execution: cancellation must stop the
// EVM even when the contract itself never checks the request context.
func TestResourceBoundsSimulationAbortsEVM(t *testing.T) {
	ctrl := gomock.NewController(t)
	sm := mock_chainmanager.NewMockStateManager(ctrl)
	sm.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), state.ErrStateNotExist).AnyTimes()
	sm.EXPECT().PutState(gomock.Any(), gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().DelState(gomock.Any()).Return(uint64(0), nil).AnyTimes()
	sm.EXPECT().Snapshot().Return(1).AnyTimes()
	sm.EXPECT().Revert(gomock.Any()).Return(nil).AnyTimes()
	gasLimit := uint64(1_000_000_000)
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(0)).SetGasLimit(gasLimit).
		SetAction(action.NewExecution("", big.NewInt(0), []byte{0x5b, 0x60, 0x00, 0x56})).Build()
	ctx := protocol.WithActionCtx(context.Background(), protocol.ActionCtx{Caller: identityset.Address(27)})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{Producer: identityset.Address(27), GasLimit: gasLimit})
	ctx = genesis.WithGenesisContext(ctx, genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{ChainID: 1, EvmNetworkID: 100})
	ctx = evm.WithHelperCtx(ctx, evm.HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		GetBlockTime: func(uint64) (time.Time, error) { return time.Time{}, nil },
		DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
			return nil, nil
		},
	})
	canceller := evm.NewTraceCanceller()
	ctx = evm.WithTraceCanceller(ctx, canceller)
	parent, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	ctx, cleanup := simulationContext(parent)
	defer cleanup()
	require.Same(t, canceller, evm.GetTraceCanceller(ctx))
	deadline, _ := ctx.Deadline()
	parentDeadline, _ := parent.Deadline()
	require.Equal(t, parentDeadline, deadline, "preserve shorter caller deadlines")
	started := time.Now()
	_, receipt, err := evm.ExecuteContract(ctx, sm, elp)
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.Less(t, time.Since(started), 2*time.Second)
	require.Less(t, receipt.GasConsumed, gasLimit)
}

func TestTraceCallShortTimeoutAbortsEVM(t *testing.T) {
	core, _, _, _, cleanup := setupTestCoreService()
	defer cleanup()
	tracerName, timeout := "callTracer", "5ms"
	// Use a KECCAK256-4KiB loop (JUMPDEST; PUSH2 0x1000; PUSH1 0; SHA3; POP; PUSH1 0; JUMP)
	// so non-race builds on fast CPUs reliably hit the 5ms trace timeout before exhausting gas.
	loopCode := []byte{0x5b, 0x61, 0x10, 0x00, 0x60, 0x00, 0x20, 0x50, 0x60, 0x00, 0x56}
	started := time.Now()
	_, receipt, tracer, err := core.TraceCall(context.Background(), identityset.Address(29), 0,
		"", 0, big.NewInt(0), 1_000_000_000, loopCode,
		&tracers.TraceConfig{Tracer: &tracerName, Timeout: &timeout})
	require.NoError(t, err)
	require.Less(t, time.Since(started), 2*time.Second)
	require.NotNil(t, receipt)
	require.Less(t, receipt.GasConsumed, uint64(1_000_000_000))
	_, err = tracer.(*tracers.Tracer).GetResult()
	require.ErrorContains(t, err, "execution timeout")
}

type cancellingBloomIndexer struct {
	*mock_blockindex.MockBloomFilterIndexer
	cancel  context.CancelFunc
	entered bool
}

func (index *cancellingBloomIndexer) FilterBlocksInRangeWithContext(ctx context.Context, _ *logfilter.LogFilter, _, _, _ uint64) ([]uint64, error) {
	index.entered = true
	index.cancel()
	return nil, ctx.Err()
}

func TestFilterPollingCancelsBloomScan(t *testing.T) {
	for _, method := range []string{"eth_getFilterLogs", "eth_getFilterChanges"} {
		t.Run(method, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			index := &cancellingBloomIndexer{MockBloomFilterIndexer: mock_blockindex.NewMockBloomFilterIndexer(ctrl), cancel: cancel}
			index.EXPECT().Height().Return(uint64(10), nil)
			bc := mock_blockchain.NewMockBlockchain(ctrl)
			bc.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
			core := &coreService{bc: bc, bfIndexer: index, cfg: Config{RangeQueryLimit: 100}}
			handler := &web3Handler{coreService: core, cache: newAPICache(time.Minute, "")}
			id, err := handler.newFilter(&filterObject{FromBlock: "0x1", ToBlock: "0xa"})
			require.NoError(t, err)
			before, err := loadFilterFromCache(handler.cache, id.(string)[2:])
			require.NoError(t, err)
			in := gjson.Parse(`{"params":["` + id.(string) + `"]}`)
			if method == "eth_getFilterLogs" {
				_, err = handler.getFilterLogs(ctx, &in)
			} else {
				_, err = handler.getFilterChanges(ctx, &in)
			}
			require.True(t, index.entered)
			require.ErrorIs(t, err, context.Canceled)
			after, err := loadFilterFromCache(handler.cache, id.(string)[2:])
			require.NoError(t, err)
			require.Equal(t, before.LogHeight, after.LogHeight)
		})
	}
}

func TestLogRangeCumulativeBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    int
		dataSize int
	}{
		{"count", maxLogsPerQuery/2 + 1, 0},
		{"bytes", 1, maxLogBytesPerQuery/2 + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			index := mock_blockindex.NewMockBloomFilterIndexer(ctrl)
			dao := mock_blockdao.NewMockBlockDAO(ctrl)
			core := &coreService{bfIndexer: index, dao: dao, cfg: Config{RangeQueryLimit: 1000}}
			blocks := make([]uint64, 1000)
			for i := range blocks {
				blocks[i] = uint64(i + 1)
			}
			index.EXPECT().Height().Return(uint64(1000), nil)
			index.EXPECT().FilterBlocksInRange(gomock.Any(), uint64(1), uint64(1000), uint64(0)).Return(blocks, nil)
			index.EXPECT().BlockFilterByHeight(gomock.Any()).Return(nil, nil).AnyTimes()
			receipt := &action.Receipt{}
			for i := 0; i < tc.count; i++ {
				receipt.AddLogs(&action.Log{Data: make([]byte, tc.dataSize)})
			}
			var scanned atomic.Int32
			dao.EXPECT().GetReceipts(gomock.Any()).DoAndReturn(func(uint64) ([]*action.Receipt, error) {
				scanned.Add(1)
				return []*action.Receipt{receipt}, nil
			}).AnyTimes()
			dao.EXPECT().GetBlockHash(gomock.Any()).Return(hash.Hash256{}, nil).AnyTimes()
			logs, hashes, err := core.LogsInRangeWithContext(context.Background(), logfilter.NewLogFilter(&iotexapi.LogsFilter{}), 1, 1000, 0)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.Contains(t, err.Error(), "narrow the block range")
			require.Nil(t, logs)
			require.Nil(t, hashes)
			require.LessOrEqual(t, scanned.Load(), int32(2+_workerNumbers))
		})
	}
}

func TestBlockRangeCumulativeBudget(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	core := &coreService{bc: bc, dao: dao, cfg: Config{RangeQueryLimit: 100}}
	bc.EXPECT().TipHeight().Return(uint64(100)).AnyTimes()
	blk, err := block.NewTestingBuilder().SetHeight(1).SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	receipt := (&action.Receipt{}).AddLogs(&action.Log{Data: make([]byte, maxGRPCSendMsgBytes/2)})
	// Each block fits alone; two exceed the cumulative limit. No third DAO read is allowed.
	for _, height := range []uint64{1, 2} {
		dao.EXPECT().GetBlockByHeight(height).Return(&blk, nil)
		dao.EXPECT().GetReceipts(height).Return([]*action.Receipt{receipt}, nil)
	}
	result, err := core.RawBlocks(1, 100, true, false)
	require.Nil(t, result)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
}

func TestLogRangePaginationBudget(t *testing.T) {
	ctrl := gomock.NewController(t)
	index := mock_blockindex.NewMockBloomFilterIndexer(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	core := &coreService{bfIndexer: index, dao: dao, cfg: Config{RangeQueryLimit: 1000}}
	blocks := make([]uint64, 200)
	for i := range blocks {
		blocks[i] = uint64(i + 1)
	}
	index.EXPECT().Height().Return(uint64(200), nil)
	index.EXPECT().FilterBlocksInRange(gomock.Any(), uint64(1), uint64(200), uint64(100)).Return(blocks, nil)
	// Only block 1 may be scanned, even though the full range has 20,000 logs.
	index.EXPECT().BlockFilterByHeight(uint64(1)).Return(nil, nil)
	receipt := &action.Receipt{}
	for i := 0; i < 100; i++ {
		receipt.AddLogs(&action.Log{BlockHeight: 1, Index: uint32(i)})
	}
	dao.EXPECT().GetReceipts(uint64(1)).Return([]*action.Receipt{receipt}, nil)
	dao.EXPECT().GetBlockHash(uint64(1)).Return(hash.Hash256{1}, nil)
	logs, hashes, err := core.LogsInRangeWithContext(context.Background(), logfilter.NewLogFilter(&iotexapi.LogsFilter{}), 1, 200, 100)
	require.NoError(t, err)
	require.Len(t, logs, 100)
	require.Len(t, hashes, 100)
	for i, entry := range logs {
		require.Equal(t, uint64(1), entry.BlockHeight)
		require.Equal(t, uint32(i), entry.Index)
		require.Equal(t, hash.Hash256{1}, hashes[i])
	}
}

func TestBlockRangeMetadataIgnoresRawByteBudget(t *testing.T) {
	ctrl := gomock.NewController(t)
	bc := mock_blockchain.NewMockBlockchain(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	core := &coreService{bc: bc, dao: dao, cfg: Config{RangeQueryLimit: 100}}
	bc.EXPECT().TipHeight().Return(uint64(2)).Times(3)
	blk, err := block.NewTestingBuilder().SetHeight(1).SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	receipt := (&action.Receipt{}).AddLogs(&action.Log{Data: make([]byte, maxGRPCSendMsgBytes/2)})
	for _, height := range []uint64{1, 2} {
		dao.EXPECT().GetBlockByHeight(height).Return(&blk, nil)
		dao.EXPECT().GetReceipts(height).Return([]*action.Receipt{receipt}, nil)
	}
	result, err := core.BlockByHeightRange(1, 2)
	require.NoError(t, err)
	require.Len(t, result, 2)
}

func TestLogRangePaginationByteBudget(t *testing.T) {
	ctrl := gomock.NewController(t)
	index := mock_blockindex.NewMockBloomFilterIndexer(ctrl)
	dao := mock_blockdao.NewMockBlockDAO(ctrl)
	core := &coreService{bfIndexer: index, dao: dao, cfg: Config{RangeQueryLimit: 1000}}
	index.EXPECT().Height().Return(uint64(2), nil)
	index.EXPECT().FilterBlocksInRange(gomock.Any(), uint64(1), uint64(2), uint64(3)).Return([]uint64{1, 2}, nil)
	index.EXPECT().BlockFilterByHeight(uint64(1)).Return(nil, nil)
	receipt := (&action.Receipt{}).AddLogs(
		&action.Log{Data: make([]byte, maxLogBytesPerQuery/2)},
		&action.Log{Data: make([]byte, maxLogBytesPerQuery/2)},
		&action.Log{},
	)
	dao.EXPECT().GetReceipts(uint64(1)).Return([]*action.Receipt{receipt}, nil)
	dao.EXPECT().GetBlockHash(uint64(1)).Return(hash.Hash256{1}, nil)
	logs, hashes, err := core.LogsInRangeWithContext(context.Background(), logfilter.NewLogFilter(&iotexapi.LogsFilter{}), 1, 2, 3)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, logs)
	require.Nil(t, hashes)
}
