package api

import (
	"context"
	"encoding/hex"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/api/logfilter"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestBlockNumberOrHashEmpty(t *testing.T) {
	svr := &web3Handler{}
	_, _, err := svr.blockNumberOrHashToHeight(rpc.BlockNumberOrHash{})
	require.ErrorIs(t, err, errInvalidBlock)
	in := gjson.Parse(`{}`)
	bn, err := parseBlockNumberOrHash(&in)
	require.NoError(t, err)
	_, _, err = svr.blockNumberOrHashToHeight(bn)
	require.ErrorIs(t, err, errInvalidBlock)
}

func TestGetBlockReceiptsBlockTags(t *testing.T) {
	for _, tag := range []string{"latest", "pending", "safe", "finalized", "0x0", "0x5"} {
		t.Run(tag, func(t *testing.T) {
			core := NewMockCoreService(gomock.NewController(t))
			svr := &web3Handler{coreService: core}
			height := uint64(12)
			switch tag {
			case "0x0":
				height = 0
			case "0x5":
				height = 5
			default:
				core.EXPECT().TipHeight().Return(height)
			}
			blk, receipts := buildBlockWithActions(t, 1)
			core.EXPECT().BlockByHeight(height).Return(&apitypes.BlockWithReceipts{Block: blk, Receipts: receipts}, nil)
			in := gjson.Parse(fmt.Sprintf(`{"params":[%q]}`, tag))
			result, err := svr.getBlockReceipts(&in)
			require.NoError(t, err)
			require.Len(t, result, 1)
		})
	}
}

func TestGetTransactionCountBlockTags(t *testing.T) {
	for _, tag := range []string{"latest", "pending", "safe", "finalized", "0x5", "0x0", ""} {
		t.Run(tag, func(t *testing.T) {
			core := NewMockCoreService(gomock.NewController(t))
			svr := &web3Handler{coreService: core}
			height := uint64(12)
			nonce := uint64(2)
			switch tag {
			case "pending":
				height, nonce = 0, 7
			case "0x5":
				height = 5
			case "0x0":
				height = 0
			}
			switch tag {
			case "pending":
				core.EXPECT().PendingNonce(gomock.Any()).Return(nonce, nil)
			case "0x5", "0x0":
				core.EXPECT().PendingNonceAt(gomock.Any(), gomock.Any(), height).Return(nonce, nil)
			default:
				// latest-like tags read the latest state directly, not the
				// indexer-capped TipHeight
				core.EXPECT().ConfirmedNonce(gomock.Any(), gomock.Any()).Return(nonce, nil)
			}
			params := `"0xDa7e12Ef57c236a06117c5e0d04a228e7181CF36"`
			if tag != "" {
				params += fmt.Sprintf(",%q", tag)
			}
			in := gjson.Parse(`{"params":[` + params + `]}`)
			result, err := svr.getTransactionCount(&in)
			require.NoError(t, err)
			require.Equal(t, uint64ToHex(nonce), result)
		})
	}
}

func TestNewFilterInitialBlock(t *testing.T) {
	for _, from := range []string{"", "latest", "pending", "safe", "finalized"} {
		t.Run(from, func(t *testing.T) {
			core := NewMockCoreService(gomock.NewController(t))
			svr := &web3Handler{coreService: core, cache: newAPICache(time.Minute, "")}
			core.EXPECT().TipHeight().Return(uint64(10)).Times(2)
			id, err := svr.newFilter(&filterObject{FromBlock: from})
			require.NoError(t, err)
			stored, err := loadFilterFromCache(svr.cache, id.(string)[2:])
			require.NoError(t, err)
			require.Equal(t, "0xa", stored.FromBlock)
			core.EXPECT().TipHeight().Return(uint64(13)).AnyTimes()
			core.EXPECT().LogsInRange(gomock.Any(), uint64(10), uint64(13), uint64(0)).Return([]*action.Log{}, []hash.Hash256{}, nil)
			in := gjson.Parse(fmt.Sprintf(`{"params":[%q]}`, id))
			_, err = svr.getFilterChanges(context.Background(), &in)
			require.NoError(t, err)
			stored, err = loadFilterFromCache(svr.cache, id.(string)[2:])
			require.NoError(t, err)
			require.Equal(t, uint64(14), stored.LogHeight)
		})
	}
}

func TestBlockFilterPagination(t *testing.T) {
	core := NewMockCoreService(gomock.NewController(t))
	svr := &web3Handler{coreService: core, cache: newAPICache(time.Minute, "")}
	require.NoError(t, svr.cache.Set("1234", []byte(`{"filterType":"block","logHeight":2}`)))
	core.EXPECT().TipHeight().Return(uint64(8)).AnyTimes()
	core.EXPECT().RangeQueryLimit().Return(uint64(3)).Times(3)
	in := gjson.Parse(`{"params":["0x1234"]}`)
	for _, page := range []struct{ start, count uint64 }{{2, 3}, {5, 3}, {8, 1}} {
		expected := make([]string, page.count)
		for i := range expected {
			blk, err := block.NewTestingBuilder().SetHeight(page.start + uint64(i)).SignAndBuild(identityset.PrivateKey(0))
			require.NoError(t, err)
			h := blk.HashBlock()
			core.EXPECT().BlockHashByBlockHeight(page.start+uint64(i)).Return(h, nil)
			expected[i] = "0x" + hex.EncodeToString(h[:])
		}

		result, err := svr.getFilterChanges(context.Background(), &in)
		require.NoError(t, err)
		require.Equal(t, expected, result)
	}
	result, err := svr.getFilterChanges(context.Background(), &in)
	require.NoError(t, err)
	require.Empty(t, result)
	stored, err := loadFilterFromCache(svr.cache, "1234")
	require.NoError(t, err)
	require.Equal(t, uint64(9), stored.LogHeight)
}

func TestFilterConcurrentOperations(t *testing.T) {
	for _, operation := range []string{"poll", "uninstall"} {
		t.Run(operation, func(t *testing.T) {
			core := NewMockCoreService(gomock.NewController(t))
			svr := &web3Handler{coreService: core, cache: newAPICache(time.Minute, "")}
			require.NoError(t, svr.cache.Set("1234", []byte(`{"filterType":"log","fromBlock":"0x1"}`)))
			core.EXPECT().TipHeight().Return(uint64(3)).AnyTimes()
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			core.EXPECT().LogsInRange(gomock.Any(), uint64(1), uint64(3), uint64(0)).DoAndReturn(
				func(*logfilter.LogFilter, uint64, uint64, uint64) ([]*action.Log, []hash.Hash256, error) {
					if calls.Add(1) == 1 {
						close(entered)
						<-release
					}
					return []*action.Log{}, []hash.Hash256{}, nil
				}).AnyTimes()
			in := gjson.Parse(`{"params":["0x1234"]}`)
			first := make(chan error, 1)
			go func() { _, err := svr.getFilterChanges(context.Background(), &in); first <- err }()
			<-entered
			second := make(chan error, 1)
			started := make(chan struct{})
			go func() {
				close(started)
				var err error
				if operation == "poll" {
					_, err = svr.getFilterChanges(context.Background(), &in)
				} else {
					_, err = svr.uninstallFilter(&in)
				}
				second <- err
			}()
			<-started
			select {
			case err := <-second:
				close(release)
				<-first
				t.Fatalf("operation completed before poll: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			close(release)
			require.NoError(t, <-first)
			require.NoError(t, <-second)
			require.Equal(t, int32(1), calls.Load())
			stored, err := loadFilterFromCache(svr.cache, "1234")
			if operation == "poll" {
				require.NoError(t, err)
				require.Equal(t, uint64(4), stored.LogHeight)
			} else {
				require.ErrorIs(t, err, errInvalidFilterID)
				_, err = svr.getFilterChanges(context.Background(), &in)
				require.ErrorIs(t, err, errInvalidFilterID)
			}
		})
	}
}

func TestLogFilterUpperBlockBound(t *testing.T) {
	core := NewMockCoreService(gomock.NewController(t))
	svr := &web3Handler{coreService: core, cache: newAPICache(time.Minute, "")}
	require.NoError(t, svr.cache.Set("1234", []byte(`{"filterType":"log","fromBlock":"0x1","toBlock":"0x64","logHeight":1}`)))
	core.EXPECT().TipHeight().Return(uint64(5))
	core.EXPECT().LogsInRange(gomock.Any(), uint64(1), uint64(5), uint64(0)).Return([]*action.Log{}, []hash.Hash256{}, nil)
	in := gjson.Parse(`{"params":["0x1234"]}`)
	_, err := svr.getFilterChanges(context.Background(), &in)
	require.NoError(t, err)
	stored, err := loadFilterFromCache(svr.cache, "1234")
	require.NoError(t, err)
	require.Equal(t, uint64(6), stored.LogHeight)
}

// TestGetBlockReceiptsMisalignedReceipts checks that a block whose receipts do
// not line up with its actions returns an error instead of panicking on an
// out-of-range receipt index.
func TestGetBlockReceiptsMisalignedReceipts(t *testing.T) {
	core := NewMockCoreService(gomock.NewController(t))
	svr := &web3Handler{coreService: core}
	blk, receipts := buildBlockWithActions(t, 2)
	require.Len(t, receipts, 2)
	core.EXPECT().BlockByHeight(uint64(5)).Return(&apitypes.BlockWithReceipts{Block: blk, Receipts: receipts[:1]}, nil)
	in := gjson.Parse(`{"params":["0x5"]}`)
	var err error
	require.NotPanics(t, func() { _, err = svr.getBlockReceipts(&in) })
	require.ErrorIs(t, err, errInvalidBlock)
}
