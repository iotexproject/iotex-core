package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/go-pkgs/util"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	mock_apitypes "github.com/iotexproject/iotex-core/v2/test/mock/mock_apiresponder"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestParseWeb3Reqs(t *testing.T) {
	const single = `{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`
	for _, depth := range []int{129, 200000} {
		for _, container := range []struct{ name, open, close string }{
			{"array", "[", "]"},
			{"object", `{"a":`, "}"},
		} {
			t.Run(fmt.Sprintf("%s_depth_%d", container.name, depth), func(t *testing.T) {
				payload := strings.Repeat(container.open, depth) + "0" + strings.Repeat(container.close, depth)
				_, err := parseWeb3Reqs(strings.NewReader(payload), _defaultBatchRequestLimit)
				require.ErrorContains(t, err, "nesting depth exceeds")
			})
		}
	}

	for _, value := range []string{
		strings.Repeat("[", 256),
		`escaped quote "` + strings.Repeat("[{]}", 256),
		`escaped backslash \`,
		`backslash and quote \"` + strings.Repeat("[", 256),
	} {
		t.Run("string_literals", func(t *testing.T) {
			encoded, err := json.Marshal(value)
			require.NoError(t, err)
			payload := `{"id":1,"method":"test","params":[` + string(encoded) + `]}`
			result, err := parseWeb3Reqs(strings.NewReader(payload), _defaultBatchRequestLimit)
			require.NoError(t, err)
			require.Equal(t, value, result.Get("params.0").String())
		})
	}

	t.Run("depth_boundary", func(t *testing.T) {
		for _, depth := range []int{127, 128, 129} {
			payload := `{"id":1,"method":"test","params":` + strings.Repeat("[", depth-1) + "0" + strings.Repeat("]", depth-1) + "}"
			_, err := parseWeb3Reqs(strings.NewReader(payload), _defaultBatchRequestLimit)
			if depth <= maxWeb3JSONDepth {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "nesting depth exceeds")
			}
		}
	})

	t.Run("single_and_batch", func(t *testing.T) {
		result, err := parseWeb3Reqs(strings.NewReader(single), 2)
		require.NoError(t, err)
		require.Equal(t, "eth_chainId", result.Get("method").String())
		batch := "[" + single + "," + single + "]"
		result, err = parseWeb3Reqs(strings.NewReader(batch), 2)
		require.NoError(t, err)
		require.Len(t, result.Array(), 2)
		_, err = parseWeb3Reqs(strings.NewReader(batch), 1)
		require.ErrorIs(t, err, errMsgBatchTooLarge)
	})

	t.Run("invalid_json", func(t *testing.T) {
		for _, payload := range []string{`{"id":1,"method":"test",}`, `[{]}`, `"unterminated`, `]`} {
			_, err := parseWeb3Reqs(strings.NewReader(payload), _defaultBatchRequestLimit)
			require.Error(t, err)
		}
	})
}

// allocatedBytes reports the heap bytes allocated while f runs.
func allocatedBytes(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestBoundedGJSONArray(t *testing.T) {
	r := require.New(t)
	list := func(n int) string {
		return "[" + strings.TrimSuffix(strings.Repeat("0,", n), ",") + "]"
	}

	t.Run("matches Array within the bound", func(t *testing.T) {
		for _, raw := range []string{
			`[]`, `[1]`, `[1,"a",[2,3],{"k":4},null]`, ` [ 1 , 2 ] `,
			// non-arrays: Array() wraps a value and treats null/missing as empty
			`null`, `"str"`, `7`, `true`, `{"a":1,"b":2}`, ``,
		} {
			in := gjson.Parse(raw)
			got, ok := boundedGJSONArray(in, 5)
			r.True(ok, raw)
			r.NotNil(got, raw)
			want := in.Array()
			r.Len(got, len(want), raw)
			for i := range want {
				r.Equal(want[i].Type, got[i].Type, raw)
				r.Equal(want[i].Raw, got[i].Raw, raw)
			}
		}
	})

	t.Run("boundary", func(t *testing.T) {
		for _, maxLen := range []int{0, 1, 4, 100} {
			got, ok := boundedGJSONArray(gjson.Parse(list(maxLen)), maxLen)
			r.True(ok, maxLen)
			r.Len(got, maxLen)
			got, ok = boundedGJSONArray(gjson.Parse(list(maxLen+1)), maxLen)
			r.False(ok, maxLen)
			r.Nil(got)
		}
		_, ok := boundedGJSONArray(gjson.Parse(`"str"`), 0)
		r.False(ok)
		_, ok = boundedGJSONArray(gjson.Parse(`[]`), -1)
		r.True(ok)
		_, ok = boundedGJSONArray(gjson.Parse(`[1]`), -1)
		r.False(ok)
	})

	t.Run("stops at maxLen+1", func(t *testing.T) {
		const (
			maxLen = 4
			huge   = 4 << 20 // Array() would need huge * sizeof(gjson.Result)
		)
		var (
			got []gjson.Result
			ok  bool
		)
		in := gjson.Parse(list(huge))
		alloc := allocatedBytes(func() {
			got, ok = boundedGJSONArray(in, maxLen)
		})
		r.False(ok)
		r.Nil(got)
		r.Less(alloc, uint64(1<<20), "must not allocate in proportion to the array")
		r.Greater(uint64(huge)*uint64(unsafe.Sizeof(gjson.Result{})), uint64(100<<20))
	})

	t.Run("first element", func(t *testing.T) {
		for _, raw := range []string{`[]`, `null`, ``, `[{"a":1},2]`, `{"a":1}`, `"str"`, `[null,1]`} {
			in := gjson.Parse(raw)
			got, ok := firstGJSONArrayElement(in)
			arr := in.Array()
			r.Equal(len(arr) > 0, ok, raw)
			if ok {
				r.Equal(arr[0].Type, got.Type, raw)
				r.Equal(arr[0].Raw, got.Raw, raw)
			}
		}
	})
}

// Oversized arrays must be rejected by their limit, not expanded into one
// gjson.Result per element first.
func TestOversizedArraysAreNotMaterialized(t *testing.T) {
	const (
		huge     = 2 << 20 // elements; Array() would allocate well over 100 MiB
		maxAlloc = 4 << 20
	)
	list := func(item string) string {
		return "[" + strings.TrimSuffix(strings.Repeat(item+",", huge), ",") + "]"
	}
	numbers := list("0")
	requireInvalidArgument := func(t *testing.T, err error, msg string) {
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, msg)
	}

	t.Run("parseLogRequest", func(t *testing.T) {
		for name, tc := range map[string]struct{ filter, msg string }{
			"address":    {`{"address":` + numbers + `}`, "too many addresses"},
			"topics":     {`{"topics":` + numbers + `}`, "too many topics"},
			"sub-topics": {`{"topics":[` + numbers + `]}`, "too many sub-topics"},
		} {
			in := gjson.Parse(`[` + tc.filter + `]`)
			var err error
			alloc := allocatedBytes(func() {
				_, err = parseLogRequest(in)
			})
			requireInvalidArgument(t, err, tc.msg)
			require.Less(t, alloc, uint64(maxAlloc), name)
		}
		// only the first param is a filter; the rest are ignored, as before
		in := gjson.Parse(`[{"fromBlock":"0x1"},` + numbers[1:])
		var (
			filter *filterObject
			err    error
		)
		alloc := allocatedBytes(func() {
			filter, err = parseLogRequest(in)
		})
		require.NoError(t, err)
		require.Equal(t, "0x1", filter.FromBlock)
		require.Less(t, alloc, uint64(maxAlloc))
	})

	t.Run("feeHistory", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		// no FeeHistory expectation: the request must not reach the core service
		web3svr := &web3Handler{NewMockCoreService(ctrl), nil, _defaultBatchRequestLimit}
		in := gjson.Parse(`{"params":["0x1","0x1",` + numbers + `]}`)
		var err error
		alloc := allocatedBytes(func() {
			_, err = web3svr.feeHistory(context.Background(), &in)
		})
		requireInvalidArgument(t, err, "reward percentile count must not exceed 100")
		require.Less(t, alloc, uint64(maxAlloc))
	})

	t.Run("feeHistory boundary", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		core := NewMockCoreService(ctrl)
		web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
		percentiles := func(n int) string {
			return "[" + strings.TrimSuffix(strings.Repeat("1,", n), ",") + "]"
		}
		core.EXPECT().FeeHistory(gomock.Any(), uint64(1), uint64(1), gomock.Len(maxFeeHistoryRewardPercentiles)).
			Return(uint64(1), [][]*big.Int{}, []*big.Int{}, []float64{}, []*big.Int{}, []float64{}, nil)
		in := gjson.Parse(`{"params":["0x1","0x1",` + percentiles(maxFeeHistoryRewardPercentiles) + `]}`)
		_, err := web3svr.feeHistory(context.Background(), &in)
		require.NoError(t, err)
		in = gjson.Parse(`{"params":["0x1","0x1",` + percentiles(maxFeeHistoryRewardPercentiles+1) + `]}`)
		_, err = web3svr.feeHistory(context.Background(), &in)
		requireInvalidArgument(t, err, "reward percentile count must not exceed 100")
	})

	t.Run("sendBundle", func(t *testing.T) {
		in := gjson.Parse(`{"params":[{"txs":` + list(`"aa"`) + `,"blockNumber":"0x1"}]}`)
		var err error
		alloc := allocatedBytes(func() {
			// No core service: decoding or submitting would panic instead.
			_, err = (&web3Handler{}).sendBundle(context.Background(), &in)
		})
		requireInvalidArgument(t, err, "bundle must contain between")
		require.Less(t, alloc, uint64(maxAlloc))
	})

	t.Run("parseWeb3Reqs", func(t *testing.T) {
		const req = `{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`
		batch := func(n int) string {
			return "[" + strings.TrimSuffix(strings.Repeat(req+",", n), ",") + "]"
		}
		ret, err := parseWeb3Reqs(strings.NewReader(batch(3)), 3)
		require.NoError(t, err)
		require.Len(t, ret.Array(), 3)
		_, err = parseWeb3Reqs(strings.NewReader(batch(4)), 3)
		require.ErrorIs(t, err, errMsgBatchTooLarge)
		_, err = parseWeb3Reqs(strings.NewReader(numbers), 3)
		require.ErrorIs(t, err, errMsgBatchTooLarge)
	})
}

func TestGetWeb3Reqs(t *testing.T) {
	require := require.New(t)
	testData := []struct {
		testName  string
		req       *http.Request
		hasHeader bool
		hasError  bool
	}{
		{
			testName:  "EmptyData",
			req:       httptest.NewRequest(http.MethodPost, "http://url.com", strings.NewReader("")),
			hasHeader: true,
			hasError:  true,
		},
		{
			testName:  "InvalidHttpMethod",
			req:       httptest.NewRequest(http.MethodPut, "http://url.com", strings.NewReader("")),
			hasHeader: false,
			hasError:  true,
		},
		{
			testName:  "MissingIdField",
			req:       httptest.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`{"jsonrpc":"2.0","method":"web3_clientVersion"}`)),
			hasHeader: true,
			hasError:  true,
		},
		{
			testName:  "MissingMethodField",
			req:       httptest.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`{"jsonrpc":"2.0","id":67}`)),
			hasHeader: true,
			hasError:  true,
		},
		{
			testName:  "MissingParamsField",
			req:       httptest.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`{"jsonrpc":"2.0","method":"web3_clientVersion","id":67}`)),
			hasHeader: true,
			hasError:  false,
		},
		{
			testName:  "Valid",
			req:       httptest.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`{"jsonrpc":"2.0","method":"web3_clientVersion","params":[],"id":67}`)),
			hasHeader: true,
			hasError:  false,
		},
	}

	for _, test := range testData {
		t.Run(test.testName, func(t *testing.T) {
			if test.hasHeader {
				test.req.Header.Set("Content-Type", "application/json")
			}
			_, err := parseWeb3Reqs(test.req.Body, _defaultBatchRequestLimit)
			if test.hasError {
				require.Error(err)
			} else {
				require.NoError(err)
			}
		})
	}
}

func TestHandlePost(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	core.EXPECT().Track(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return().AnyTimes()
	svr := newHTTPHandler(NewWeb3Handler(core, "", _defaultBatchRequestLimit), 10)
	getServerResp := func(svr *hTTPHandler, req *http.Request) *httptest.ResponseRecorder {
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		svr.ServeHTTP(resp, req)
		return resp
	}

	// web3 req without params
	request2, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`{"jsonrpc":"2.0","method":"eth_getBalance","id":67}`))
	response2 := getServerResp(svr, request2)
	bodyBytes2, _ := io.ReadAll(response2.Body)
	require.Contains(string(bodyBytes2), "invalid format")

	// missing web3 method
	request3, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`{"jsonrpc":"2.0","method":"web3_foo","params":[],"id":67}`))
	response3 := getServerResp(svr, request3)
	bodyBytes3, _ := io.ReadAll(response3.Body)
	require.Contains(string(bodyBytes3), "method not found")

	// single web3 req
	request4, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`{"jsonrpc":"2.0","method":"eth_mining","params":[],"id":67}`))
	response4 := getServerResp(svr, request4)
	bodyBytes4, _ := io.ReadAll(response4.Body)
	require.Contains(string(bodyBytes4), "result")

	// multiple web3 req
	request5, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`[{"jsonrpc":"2.0","method":"eth_mining","params":[],"id":1}, {"jsonrpc":"2.0","method":"net_peerCount","params":[],"id":2}]`))
	response5 := getServerResp(svr, request5)
	bodyBytes5, _ := io.ReadAll(response5.Body)
	require.True(gjson.Valid(string(bodyBytes5)))
	require.Equal(2, len(gjson.Parse(string(bodyBytes5)).Array()))

	// multiple web3 req with big batch
	maxResponseSize := apitypes.MaxResponseSize
	defer func() { apitypes.MaxResponseSize = maxResponseSize }()
	apitypes.MaxResponseSize = 1024 // fake max response size
	request8, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`[`+strings.Repeat(`{"jsonrpc":"2.0","method":"eth_mining","params":[],"id":1},`, 90)+`{"jsonrpc":"2.0","method":"net_peerCount","params":[],"id":2}]`))
	response8 := getServerResp(svr, request8)
	bodyBytes8, _ := io.ReadAll(response8.Body)
	require.Equal(len(bodyBytes8), 0)

	// multiple web3 req2
	request6, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`[{"jsonrpc":"2.0","method":"eth_mining","params":[],"id":1}]`))
	response6 := getServerResp(svr, request6)
	bodyBytes6, _ := io.ReadAll(response6.Body)
	require.True(gjson.Valid(string(bodyBytes6)))
	require.Equal(1, len(gjson.Parse(string(bodyBytes6)).Array()))

	// web3 req without params
	request7, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`{"jsonrpc":"2.0","method":"web3_clientVersion","id":67}`))
	core.EXPECT().ServerMeta().Return("mock str1", "mock str2", "mock str3", "mock str4", "mock str5")
	response7 := getServerResp(svr, request7)
	bodyBytes7, _ := io.ReadAll(response7.Body)
	require.Contains(string(bodyBytes7), "result")

	// multiple web3 req with big batch
	apitypes.MaxResponseSize = maxResponseSize
	request9, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(`[`+strings.Repeat(`{"jsonrpc":"2.0","method":"eth_mining","params":[],"id":1},`, 102)+`{"jsonrpc":"2.0","method":"net_peerCount","params":[],"id":2}]`))
	response9 := getServerResp(svr, request9)
	bodyBytes9, _ := io.ReadAll(response9.Body)
	require.True(gjson.Valid(string(bodyBytes9)))
	require.Contains(string(bodyBytes9), errMsgBatchTooLarge.Error())
}

func TestGasPrice(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().SuggestGasPrice().Return(uint64(1), nil)
	ret, err := web3svr.gasPrice()
	require.NoError(err)
	require.Equal("0x1", ret.(string))

	core.EXPECT().SuggestGasPrice().Return(uint64(0), errors.New("mock gas price error"))
	_, err = web3svr.gasPrice()
	require.Equal("mock gas price error", err.Error())
}

func TestGetChainID(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().EVMNetworkID().Return(uint32(1))
	ret, err := web3svr.getChainID()
	require.NoError(err)
	require.Equal("0x1", ret.(string))
}

func TestGetBlockNumber(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().TipHeight().Return(uint64(1))
	ret, err := web3svr.getBlockNumber()
	require.NoError(err)
	require.Equal("0x1", ret.(string))
}

func TestGetBlockByNumber(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	tsf, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsfhash, err := tsf.Hash()
	require.NoError(err)
	receipts := []*action.Receipt{
		{BlockHeight: 1, ActionHash: tsfhash},
		{BlockHeight: 2, ActionHash: tsfhash},
	}
	blk, err := block.NewTestingBuilder().
		SetHeight(1).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Now()).
		SetReceipts(receipts).
		AddActions(tsf).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(err)
	core.EXPECT().BlockByHeight(gomock.Any()).Return(&apitypes.BlockWithReceipts{
		Block:    &blk,
		Receipts: receipts,
	}, nil)
	core.EXPECT().EVMNetworkID().Return(uint32(0))

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.getBlockByNumber(&inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("nil params", func(t *testing.T) {
		in := gjson.Parse(`{"params":["1", true]}`)
		ret, err := web3svr.getBlockByNumber(&in)
		require.NoError(err)
		rlt, ok := ret.(*getBlockResult)
		require.True(ok)
		require.Equal(blk.Header, rlt.blk.Header)
		require.Equal(receipts, rlt.blk.Receipts)
		require.Len(rlt.transactions, 1)
		tsrlt, ok := rlt.transactions[0].(*getTransactionResult)
		require.True(ok)
		require.Equal(receipts[0], tsrlt.receipt)
	})
}

func TestGetBalance(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	balance := "111111111111111111"
	core.EXPECT().BalanceAt(gomock.Any(), gomock.Any(), gomock.Any()).Return(balance, nil)

	in := gjson.Parse(`{"params":["0xDa7e12Ef57c236a06117c5e0d04a228e7181CF36", "0x1"]}`)
	ret, err := web3svr.getBalance(&in)
	require.NoError(err)
	ans, ok := new(big.Int).SetString(balance, 10)
	require.True(ok)
	require.Equal("0x"+fmt.Sprintf("%x", ans), ret.(string))
}

func TestGetTransactionCount(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().PendingNonceAt(gomock.Any(), gomock.Any(), gomock.Any()).Return(uint64(2), nil)

	inNil := gjson.Parse(`{"params":[]}`)
	_, err := web3svr.getTransactionCount(&inNil)
	require.EqualError(err, errInvalidFormat.Error())

	in := gjson.Parse(`{"params":["0xDa7e12Ef57c236a06117c5e0d04a228e7181CF36", "0x1"]}`)
	ret, err := web3svr.getTransactionCount(&in)
	require.NoError(err)
	require.Equal("0x2", ret.(string))
}

func TestCall(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	t.Run("to is StakingProtocol addr", func(t *testing.T) {
		meta := &iotextypes.AccountMeta{
			Address: "io000000000000000000000000stakingprotocol",
			Balance: "100000000000000000000",
		}
		metaBytes, _ := proto.Marshal(meta)
		core.EXPECT().ReadState(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&iotexapi.ReadStateResponse{
			Data: metaBytes,
		}, nil)
		in := gjson.Parse(`{"params":[{
			"from":     "",
			"to":       "0x04C22AfaE6a03438b8FED74cb1Cf441168DF3F12",
			"gas":      "0x4e20",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x1",
			"data":     "d201114a"
		   }, "0x1"]}`)
		ret, err := web3svr.call(context.Background(), &in)
		require.NoError(err)
		require.Equal("0x0000000000000000000000000000000000000000000000056bc75e2d63100000", ret.(string))
	})

	t.Run("to is RewardingProtocol addr", func(t *testing.T) {
		amount := big.NewInt(10000)
		core.EXPECT().ReadState(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&iotexapi.ReadStateResponse{
			Data: []byte(amount.String()),
		}, nil)
		in := gjson.Parse(`{"params":[{
			"from":     "",
			"to":       "0xA576C141e5659137ddDa4223d209d4744b2106BE",
			"gas":      "0x4e20",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x1",
			"data":     "ad7a672f"
		   }, "0x1"]}`)
		ret, err := web3svr.call(context.Background(), &in)
		require.NoError(err)
		require.Equal("0x0000000000000000000000000000000000000000000000000000000000002710", ret.(string))
	})

	t.Run("to is contract addr", func(t *testing.T) {
		coreWithHeight := NewMockCoreServiceReaderWithHeight(ctrl)
		core.EXPECT().WithHeight(gomock.Any()).Return(coreWithHeight).Times(1)
		coreWithHeight.EXPECT().ReadContract(gomock.Any(), gomock.Any(), gomock.Any()).Return("111111", nil, nil)
		in := gjson.Parse(`{"params":[{
			"from":     "",
			"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
			"gas":      "0x4e20",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x1",
			"data":     "0x1"
		   }, "0x1"]}`)
		ret, err := web3svr.call(context.Background(), &in)
		require.NoError(err)
		require.Equal("0x111111", ret.(string))
	})

	t.Run("revert call", func(t *testing.T) {
		receipt := &iotextypes.Receipt{
			Status:             uint64(iotextypes.ReceiptStatus_ErrExecutionReverted),
			BlkHeight:          0,
			ActHash:            nil,
			GasConsumed:        0,
			ContractAddress:    "",
			Logs:               nil,
			ExecutionRevertMsg: "revert call",
			TxIndex:            0,
		}
		coreWithHeight := NewMockCoreServiceReaderWithHeight(ctrl)
		core.EXPECT().WithHeight(gomock.Any()).Return(coreWithHeight).Times(1)
		coreWithHeight.EXPECT().ReadContract(gomock.Any(), gomock.Any(), gomock.Any()).Return("", receipt, nil)
		in := gjson.Parse(`{"params":[{
			"from":     "",
			"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
			"gas":      "0x4e20",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x1",
			"data":     "0x1"
		   }, "0x1"]}`)
		_, err := web3svr.call(context.Background(), &in)
		require.EqualError(err, "rpc error: code = InvalidArgument desc = execution reverted: "+receipt.GetExecutionRevertMsg())
	})
}

func TestEstimateGas(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().ChainID().Return(uint32(1)).Times(2)
	core.EXPECT().EVMNetworkID().Return(uint32(0)).Times(2)

	t.Run("estimate execution", func(t *testing.T) {
		core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{IsContract: true}, nil, nil)
		core.EXPECT().EstimateExecutionGasConsumptionAt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(uint64(11000), nil, nil)

		in := gjson.Parse(`{"params":[{
			"from":     "",
			"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
			"gas":      "0x4e20",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x1",
			"data":     "0x6d4ce63c"
		   }, "0x1"]}`)
		ret, err := web3svr.estimateGas(context.Background(), &in)
		require.NoError(err)
		require.Equal(uint64ToHex(uint64(21000)), ret.(string))
	})

	t.Run("estimate nonexecution", func(t *testing.T) {
		core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{IsContract: false}, nil, nil)
		core.EXPECT().EstimateGasForNonExecution(gomock.Any()).Return(uint64(36000), nil)

		in := gjson.Parse(`{"params":[{
			"from":     "",
			"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
			"gas":      "0x4e20",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x1",
			"data":     "0x1123123c"
		   }, "0x1"]}`)
		ret, err := web3svr.estimateGas(context.Background(), &in)
		require.NoError(err)
		require.Equal(uint64ToHex(uint64(36000)), ret.(string))
	})

	t.Run("reject locked 0xef0101 account post-Atlantic", func(t *testing.T) {
		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 10
		lockedCode := append([]byte{0xef, 0x01, 0x01}, make([]byte, 20)...)
		core.EXPECT().ChainID().Return(uint32(1)).Times(2)
		core.EXPECT().EVMNetworkID().Return(uint32(0)).Times(2)
		core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{IsContract: false}, nil, nil).Times(2)
		core.EXPECT().Genesis().Return(g).Times(2)
		core.EXPECT().TipHeight().Return(uint64(10)).Times(1)
		core.EXPECT().CodeAt(gomock.Any(), gomock.Any(), uint64(0)).Return(lockedCode, nil).Times(1)

		inPost := gjson.Parse(`{"params":[{
			"from":     "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
			"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
			"gas":      "0x5208",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x1"
		   }, "latest"]}`)
		_, err := web3svr.estimateGas(context.Background(), &inPost)
		require.Error(err)
		require.ErrorContains(err, "0xef0101")

		// Pre-Atlantic height (0x9 < 10) is not blocked.
		core.EXPECT().EstimateGasForNonExecution(gomock.Any()).Return(uint64(21000), nil).Times(1)
		inPre := gjson.Parse(`{"params":[{
			"from":     "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
			"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
			"gas":      "0x5208",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x1"
		   }, "0x9"]}`)
		ret, err := web3svr.estimateGas(context.Background(), &inPre)
		require.NoError(err)
		require.Equal(uint64ToHex(uint64(21000)), ret.(string))
	})
}

func TestSendRawTransaction(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().Genesis().Return(genesis.TestDefault())
	core.EXPECT().TipHeight().Return(uint64(0))
	core.EXPECT().EVMNetworkID().Return(uint32(1))
	core.EXPECT().ChainID().Return(uint32(1))
	core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{IsContract: true}, nil, nil)
	core.EXPECT().SendAction(gomock.Any(), gomock.Any()).Return("111111111111111", nil)

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.sendRawTransaction(context.Background(), &inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("send tx", func(t *testing.T) {
		in := gjson.Parse(`{"params":["f8600180830186a09412745fec82b585f239c01090882eb40702c32b04808025a0b0e1aab5b64d744ae01fc9f1c3e9919844a799e90c23129d611f7efe6aec8a29a0195e28d22d9b280e00d501ff63525bb76f5c87b8646c89d5d9c5485edcb1b498"]}`)
		ret, err := web3svr.sendRawTransaction(context.Background(), &in)
		require.NoError(err)
		require.Equal("0x111111111111111", ret.(string))
	})
}

func TestGetCode(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	code := "608060405234801561001057600080fd5b50610150806100206contractbytecode"
	data, _ := hex.DecodeString(code)
	core.EXPECT().CodeAt(gomock.Any(), gomock.Any(), gomock.Any()).Return(data, nil)

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.getCode(&inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("get code", func(t *testing.T) {
		in := gjson.Parse(`{"params":["0x7c13866F9253DEf79e20034eDD011e1d69E67fe5"]}`)
		ret, err := web3svr.getCode(&in)
		require.NoError(err)
		require.Contains(code, util.Remove0xPrefix(ret.(string)))
	})
}

func TestGetNodeInfo(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().ServerMeta().Return("111", "", "", "222", "")
	ret, err := web3svr.getNodeInfo()
	require.NoError(err)
	require.Equal("111/222", ret.(string))
}

func TestGetNetworkID(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().EVMNetworkID().Return(uint32(123))
	ret, err := web3svr.getNetworkID()
	require.NoError(err)
	require.Equal("123", ret.(string))
}

func TestIsSyncing(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().SyncingProgress().Return(uint64(1), uint64(2), uint64(3))
	ret, err := web3svr.isSyncing()
	require.NoError(err)
	rlt, ok := ret.(*getSyncingResult)
	require.True(ok)
	require.Equal("0x1", rlt.StartingBlock)
	require.Equal("0x2", rlt.CurrentBlock)
	require.Equal("0x3", rlt.HighestBlock)
}

func TestGetBlockTransactionCountByHash(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	tsf, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	blk, err := block.NewTestingBuilder().
		SetHeight(1).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Now()).
		AddActions(tsf).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(err)
	core.EXPECT().BlockByHash(gomock.Any()).Return(&apitypes.BlockWithReceipts{
		Block: &blk,
	}, nil)

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.getBlockTransactionCountByHash(&inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("get block", func(t *testing.T) {
		blkHash := blk.HashBlock()
		in := gjson.Parse(fmt.Sprintf(`{"params":["0x%s", true]}`, hex.EncodeToString(blkHash[:])))
		ret, err := web3svr.getBlockTransactionCountByHash(&in)
		require.NoError(err)
		require.Equal("0x1", ret.(string))
	})
}

func TestGetBlockByHash(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	tsf, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsfhash, err := tsf.Hash()
	require.NoError(err)
	receipts := []*action.Receipt{
		{BlockHeight: 1, ActionHash: tsfhash},
		{BlockHeight: 2, ActionHash: tsfhash},
	}
	blk, err := block.NewTestingBuilder().
		SetHeight(1).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Now()).
		SetReceipts(receipts).
		AddActions(tsf).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(err)
	core.EXPECT().BlockByHash(gomock.Any()).Return(&apitypes.BlockWithReceipts{
		Block:    &blk,
		Receipts: receipts,
	}, nil)
	core.EXPECT().EVMNetworkID().Return(uint32(0))

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.getBlockByHash(&inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("get block", func(t *testing.T) {
		blkHash := blk.HashBlock()
		in := gjson.Parse(fmt.Sprintf(`{"params":["0x%s", true]}`, hex.EncodeToString(blkHash[:])))
		ret, err := web3svr.getBlockByHash(&in)
		require.NoError(err)
		rlt, ok := ret.(*getBlockResult)
		require.True(ok)
		require.Equal(blk.Header, rlt.blk.Header)
		require.Equal(receipts, rlt.blk.Receipts)
		require.Len(rlt.transactions, 1)
		tsrlt, ok := rlt.transactions[0].(*getTransactionResult)
		require.True(ok)
		require.Equal(receipts[0], tsrlt.receipt)
	})
}

func TestGetTransactionByHash(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	selp, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	txHash, err := selp.Hash()
	require.NoError(err)
	receipt := &action.Receipt{
		Status:          1,
		BlockHeight:     1,
		ActionHash:      txHash,
		GasConsumed:     1,
		ContractAddress: "test",
		TxIndex:         1,
	}
	blk, err := block.NewTestingBuilder().
		SetHeight(1).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Now()).
		AddActions(selp).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(err)
	core.EXPECT().ActionByActionHash(gomock.Any()).Return(selp, &blk, uint32(0), nil)
	core.EXPECT().ReceiptByActionHash(gomock.Any()).Return(receipt, nil)
	core.EXPECT().EVMNetworkID().Return(uint32(0))

	inNil := gjson.Parse(`{"params":[]}`)
	ret, err := web3svr.getTransactionByHash(&inNil)
	require.EqualError(err, errInvalidFormat.Error())

	in := gjson.Parse(fmt.Sprintf(`{"params":["0x%s", true]}`, hex.EncodeToString(txHash[:])))
	ret, err = web3svr.getTransactionByHash(&in)
	require.NoError(err)
	rlt, ok := ret.(*getTransactionResult)
	require.True(ok)
	require.Equal(receipt, rlt.receipt)

	// get pending transaction
	core.EXPECT().ActionByActionHash(gomock.Any()).Return(nil, nil, uint32(0), ErrNotFound)
	core.EXPECT().PendingActionByActionHash(gomock.Any()).Return(selp, nil)
	core.EXPECT().EVMNetworkID().Return(uint32(0))
	ret, err = web3svr.getTransactionByHash(&in)
	require.NoError(err)
	rlt, ok = ret.(*getTransactionResult)
	require.True(ok)
	require.Nil(rlt.blockHash)
	require.Nil(rlt.receipt)

	// get pending contract deploy transaction
	selp, err = action.SignedExecution("", identityset.PrivateKey(27), 1, big.NewInt(1), 10000, big.NewInt(0), []byte("test"))
	require.NoError(err)
	txHash, err = selp.Hash()
	require.NoError(err)
	core.EXPECT().ActionByActionHash(gomock.Any()).Return(nil, nil, uint32(0), ErrNotFound)
	core.EXPECT().PendingActionByActionHash(gomock.Any()).Return(selp, nil)
	core.EXPECT().EVMNetworkID().Return(uint32(0))
	ret, err = web3svr.getTransactionByHash(&in)
	require.NoError(err)
	rlt, ok = ret.(*getTransactionResult)
	require.True(ok)
	require.Nil(rlt.blockHash)
	require.Nil(rlt.receipt)
	require.Nil(rlt.to)
}

func TestGetLogs(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	logs := []*action.Log{
		{
			Address:     "_topic1",
			BlockHeight: 1,
			Topics: []hash.Hash256{
				hash.Hash256b([]byte("_topic1")),
				hash.Hash256b([]byte("_topic11")),
			},
		},
		{
			Address:     "_topic2",
			BlockHeight: 2,
			Topics: []hash.Hash256{
				hash.Hash256b([]byte("_topic2")),
				hash.Hash256b([]byte("_topic22")),
			},
		},
	}
	blkHash1 := hash.Hash256b([]byte("_block1"))
	blkHash2 := hash.Hash256b([]byte("_block2"))
	hashes := []hash.Hash256{
		blkHash1,
		blkHash2,
	}
	core.EXPECT().LogsInRange(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(logs, hashes, nil)

	ret, err := web3svr.getLogs(&filterObject{
		FromBlock: "1",
		ToBlock:   "2",
		Address:   []string{"0x0000000000000000000000000000000000000001", "0x0000000000000000000000000000000000000002"},
		Topics:    [][]string{{byteToHex([]byte("_topic1")), byteToHex([]byte("_topic2")), byteToHex([]byte("_topic3"))}, {byteToHex([]byte("_topic4"))}},
	})
	require.NoError(err)
	rlt, ok := ret.([]*getLogsResult)
	require.True(ok)
	require.Len(rlt, 2)
	require.Equal("_topic1", rlt[0].log.Address)
	require.Equal(blkHash1, rlt[0].blockHash)
	require.Equal("_topic2", rlt[1].log.Address)
	require.Equal(blkHash2, rlt[1].blockHash)
}

func TestGetTransactionReceipt(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	selp, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	txHash, err := selp.Hash()
	require.NoError(err)
	receipt := &action.Receipt{
		Status:          1,
		BlockHeight:     1,
		ActionHash:      txHash,
		GasConsumed:     1,
		ContractAddress: "test",
		TxIndex:         1,
	}
	blk, err := block.NewTestingBuilder().
		SetHeight(1).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Now()).
		AddActions(selp).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(err)
	core.EXPECT().ActionByActionHash(gomock.Any()).Return(selp, &blk, uint32(0), nil)
	core.EXPECT().ReceiptByActionHash(gomock.Any()).Return(receipt, nil)
	core.EXPECT().TransactionLogByBlockHeight(gomock.Any()).Return(nil, nil, nil)
	core.EXPECT().BlockByHeight(gomock.Any()).Return(&apitypes.BlockWithReceipts{}, nil)

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.getTransactionReceipt(&inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("get tx", func(t *testing.T) {
		in := gjson.Parse(fmt.Sprintf(`{"params":["0x%s", true]}`, hex.EncodeToString(txHash[:])))
		ret, err := web3svr.getTransactionReceipt(&in)
		require.NoError(err)
		rlt, ok := ret.(*getReceiptResult)
		require.True(ok)
		require.Equal(receipt, rlt.receipt)
		require.Equal("", rlt.logsBloom)
		require.Nil(blk.Header.LogsBloomfilter())
	})
}

func TestGetBlockTransactionCountByNumber(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	tsf, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	blk, err := block.NewTestingBuilder().
		SetHeight(1).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Now()).
		AddActions(tsf, tsf).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(err)
	core.EXPECT().BlockByHeight(gomock.Any()).Return(&apitypes.BlockWithReceipts{
		Block: &blk,
	}, nil)

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.getBlockTransactionCountByNumber(&inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("get block", func(t *testing.T) {
		in := gjson.Parse(`{"params":["0x1"]}`)
		ret, err := web3svr.getBlockTransactionCountByNumber(&in)
		require.NoError(err)
		require.Equal("0x2", ret.(string))
	})
}

func TestGetTransactionByBlockHashAndIndex(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	tsf, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsfhash, err := tsf.Hash()
	require.NoError(err)
	blk, err := block.NewTestingBuilder().
		SetHeight(1).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Now()).
		AddActions(tsf).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(err)
	receipts := []*action.Receipt{
		{BlockHeight: 1, ActionHash: tsfhash},
		{BlockHeight: 2, ActionHash: tsfhash},
	}
	core.EXPECT().BlockByHash(gomock.Any()).Return(&apitypes.BlockWithReceipts{
		Block:    &blk,
		Receipts: receipts,
	}, nil)
	core.EXPECT().EVMNetworkID().Return(uint32(0))

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.getTransactionByBlockHashAndIndex(&inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("get tx", func(t *testing.T) {
		blkHash := blk.HashBlock()
		in := gjson.Parse(fmt.Sprintf(`{"params":["0x%s", "0"]}`, hex.EncodeToString(blkHash[:])))
		ret, err := web3svr.getTransactionByBlockHashAndIndex(&in)
		require.NoError(err)
		rlt, ok := ret.(*getTransactionResult)
		require.True(ok)
		require.Equal(receipts[0], rlt.receipt)
		require.Equal(blkHash, *rlt.blockHash)
	})
}

func TestGetTransactionByBlockNumberAndIndex(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	tsf, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsfhash, err := tsf.Hash()
	require.NoError(err)
	blk, err := block.NewTestingBuilder().
		SetHeight(1).
		SetVersion(111).
		SetPrevBlockHash(hash.ZeroHash256).
		SetTimeStamp(time.Now()).
		AddActions(tsf).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(err)
	receipts := []*action.Receipt{
		{BlockHeight: 1, ActionHash: tsfhash},
		{BlockHeight: 2, ActionHash: tsfhash},
	}
	core.EXPECT().BlockByHeight(gomock.Any()).Return(&apitypes.BlockWithReceipts{
		Block:    &blk,
		Receipts: receipts,
	}, nil)
	core.EXPECT().EVMNetworkID().Return(uint32(0))

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.getTransactionByBlockNumberAndIndex(&inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("get tx", func(t *testing.T) {
		in := gjson.Parse(`{"params":["0x1", "0"]}`)
		ret, err := web3svr.getTransactionByBlockNumberAndIndex(&in)
		require.NoError(err)
		rlt, ok := ret.(*getTransactionResult)
		require.True(ok)
		require.Equal(receipts[0], rlt.receipt)
		require.Equal(blk.HashBlock(), *rlt.blockHash)
	})
}

func TestGetStorageAt(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	val := []byte("test")
	core.EXPECT().ReadContractStorageAt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(val, nil)

	in := gjson.Parse(`{"params":["0x123456789abc", "0"]}`)
	ret, err := web3svr.getStorageAt(&in)
	require.NoError(err)
	require.Equal("0x"+hex.EncodeToString(val), ret.(string))
}

func TestNewfilter(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, newAPICache(1*time.Second, ""), _defaultBatchRequestLimit}

	ret, err := web3svr.newFilter(&filterObject{
		FromBlock: "1",
		ToBlock:   "2",
		Address:   []string{"0x0000000000000000000000000000000000000001", "0x0000000000000000000000000000000000000002"},
		Topics:    [][]string{{byteToHex([]byte("_topic1")), byteToHex([]byte("_topic2")), byteToHex([]byte("_topic3"))}, {byteToHex([]byte("_topic4"))}},
	})
	require.NoError(err)
	id := ret.(string)
	require.Len(id, 66)
	filterObj, err := loadFilterFromCache(web3svr.cache, id[2:])
	require.NoError(err)
	require.Equal("log", filterObj.FilterType)
	require.Equal("1", filterObj.FromBlock)
	require.Equal("2", filterObj.ToBlock)
	require.Len(filterObj.Address, 2)
	require.Len(filterObj.Topics, 2)
}

func TestNewBlockFilter(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, newAPICache(1*time.Second, ""), _defaultBatchRequestLimit}
	core.EXPECT().TipHeight().Return(uint64(123))

	ret, err := web3svr.newBlockFilter()
	require.NoError(err)
	id := ret.(string)
	require.Len(id, 66)
	filterObj, err := loadFilterFromCache(web3svr.cache, id[2:])
	require.NoError(err)
	require.Equal("block", filterObj.FilterType)
	require.Equal(uint64(123), filterObj.LogHeight)
}

func TestFilterIDUnique(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, newAPICache(1*time.Second, ""), _defaultBatchRequestLimit}
	core.EXPECT().TipHeight().Return(uint64(123)).Times(2)

	newFilter := func() string {
		ret, err := web3svr.newFilter(&filterObject{FromBlock: "1", ToBlock: "2"})
		require.NoError(err)
		return ret.(string)
	}
	newBlockFilter := func() string {
		ret, err := web3svr.newBlockFilter()
		require.NoError(err)
		return ret.(string)
	}
	// identical filters must get distinct ids, so they do not share a cursor
	for _, create := range []func() string{newFilter, newBlockFilter} {
		id1, id2 := create(), create()
		require.NotEqual(id1, id2)
		for _, id := range []string{id1, id2} {
			require.Len(id, 66)
			_, err := hex.DecodeString(id[2:])
			require.NoError(err)
		}
		// removing one filter does not affect the other
		in := gjson.Parse(fmt.Sprintf(`{"params":["%s"]}`, id1))
		ret, err := web3svr.uninstallFilter(&in)
		require.NoError(err)
		require.True(ret.(bool))
		_, err = loadFilterFromCache(web3svr.cache, id2[2:])
		require.NoError(err)
	}
}

func TestUninstallFilter(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, newAPICache(1*time.Second, ""), _defaultBatchRequestLimit}

	require.NoError(web3svr.cache.Set("123456789abc", []byte("test")))

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.uninstallFilter(&inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("uninstall filter", func(t *testing.T) {
		in := gjson.Parse(`{"params":["0x123456789abc"]}`)
		ret, err := web3svr.uninstallFilter(&in)
		require.NoError(err)
		require.True(ret.(bool))
	})
}

func TestGetFilterChanges(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, newAPICache(1*time.Second, ""), _defaultBatchRequestLimit}
	core.EXPECT().TipHeight().Return(uint64(2)).Times(3)

	t.Run("log filterType", func(t *testing.T) {
		logs := []*action.Log{
			{
				Address:     "_topic1",
				BlockHeight: 1,
				Topics: []hash.Hash256{
					hash.Hash256b([]byte("_topic1")),
					hash.Hash256b([]byte("_topic11")),
				},
			},
			{
				Address:     "_topic2",
				BlockHeight: 2,
				Topics: []hash.Hash256{
					hash.Hash256b([]byte("_topic2")),
					hash.Hash256b([]byte("_topic22")),
				},
			},
		}
		blkHash1 := hash.Hash256b([]byte("_block1"))
		blkHash2 := hash.Hash256b([]byte("_block2"))
		hashes := []hash.Hash256{
			blkHash1,
			blkHash2,
		}
		core.EXPECT().LogsInRange(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(logs, hashes, nil)

		require.NoError(web3svr.cache.Set("123456789abc", []byte(`{"logHeight":0,"filterType":"log","fromBlock":"0x1"}`)))
		in := gjson.Parse(`{"params":["0x123456789abc"]}`)
		ret, err := web3svr.getFilterChanges(context.Background(), &in)
		require.NoError(err)
		rlt, ok := ret.([]*getLogsResult)
		require.True(ok)
		require.Len(rlt, 2)
		require.Equal("_topic1", rlt[0].log.Address)
		require.Equal(blkHash1, rlt[0].blockHash)
		require.Equal("_topic2", rlt[1].log.Address)
		require.Equal(blkHash2, rlt[1].blockHash)
	})

	t.Run("block filterType", func(t *testing.T) {
		tsf, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		blk, err := block.NewTestingBuilder().
			SetHeight(1).
			SetVersion(111).
			SetPrevBlockHash(hash.ZeroHash256).
			SetTimeStamp(time.Now()).
			AddActions(tsf).
			SignAndBuild(identityset.PrivateKey(0))
		require.NoError(err)
		core.EXPECT().RangeQueryLimit().Return(uint64(1))
		core.EXPECT().BlockHashByBlockHeight(uint64(0)).Return(blk.HashBlock(), nil)

		require.NoError(web3svr.cache.Set("123456789abc", []byte(`{"logHeight":0,"filterType":"block","fromBlock":"0x1"}`)))
		in := gjson.Parse(`{"params":["0x123456789abc"]}`)
		ret, err := web3svr.getFilterChanges(context.Background(), &in)
		require.NoError(err)
		rlt, ok := ret.([]string)
		require.True(ok)
		require.Len(rlt, 1)
		blkHash := blk.HashBlock()
		require.Equal("0x"+hex.EncodeToString(blkHash[:]), rlt[0])
	})
}

func TestGetFilterLogs(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, newAPICache(1*time.Second, ""), _defaultBatchRequestLimit}

	logs := []*action.Log{
		{
			Address:     "_topic1",
			BlockHeight: 1,
			Topics: []hash.Hash256{
				hash.Hash256b([]byte("_topic1")),
				hash.Hash256b([]byte("_topic11")),
			},
		},
		{
			Address:     "_topic2",
			BlockHeight: 2,
			Topics: []hash.Hash256{
				hash.Hash256b([]byte("_topic2")),
				hash.Hash256b([]byte("_topic22")),
			},
		},
	}
	blkHash1 := hash.Hash256b([]byte("_block1"))
	blkHash2 := hash.Hash256b([]byte("_block2"))
	hashes := []hash.Hash256{
		blkHash1,
		blkHash2,
	}
	core.EXPECT().TipHeight().Return(uint64(2))
	core.EXPECT().LogsInRange(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(logs, hashes, nil)

	require.NoError(web3svr.cache.Set("123456789abc", []byte(`{"logHeight":0,"filterType":"log","fromBlock":"0x1"}`)))

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.getFilterLogs(context.Background(), &inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("get filter log", func(t *testing.T) {
		in := gjson.Parse(`{"params":["0x123456789abc"]}`)
		ret, err := web3svr.getFilterLogs(context.Background(), &in)
		require.NoError(err)
		rlt, ok := ret.([]*getLogsResult)
		require.True(ok)
		require.Len(rlt, 2)
		require.Equal("_topic1", rlt[0].log.Address)
		require.Equal(blkHash1, rlt[0].blockHash)
		require.Equal("_topic2", rlt[1].log.Address)
		require.Equal(blkHash2, rlt[1].blockHash)
	})
}

func TestSubscribe(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	listener := mock_apitypes.NewMockListener(ctrl)
	listener.EXPECT().AddResponder(gomock.Any()).Return("streamid_1", nil).Times(3)
	core.EXPECT().ChainListener().Return(listener).Times(3)
	writer := mock_apitypes.NewMockWeb3ResponseWriter(ctrl)

	t.Run("newHeads subscription", func(t *testing.T) {
		in := gjson.Parse(`{"params":["newHeads"]}`)
		sc, _ := StreamFromContext(WithStreamContext(context.Background()))
		ret, err := web3svr.subscribe(sc, &in, writer)
		require.NoError(err)
		require.Equal("streamid_1", ret.(string))
	})

	t.Run("logs subscription", func(t *testing.T) {
		in := gjson.Parse(`{"params":["logs",{"fromBlock":"1","fromBlock":"2","address":["0x0000000000000000000000000000000000000001"],"topics":[["0x000000000000000000000000000000000000000000000000005f746f70696331"]]}]}`)
		sc, _ := StreamFromContext(WithStreamContext(context.Background()))
		ret, err := web3svr.subscribe(sc, &in, writer)
		require.NoError(err)
		require.Equal("streamid_1", ret.(string))
	})

	t.Run("logs topic not array", func(t *testing.T) {
		in := gjson.Parse(`{"params":["logs",{"fromBlock":"1","fromBlock":"2","address":["0x0000000000000000000000000000000000000001"],"topics":["0x000000000000000000000000000000000000000000000000005f746f70696331"]}]}`)
		sc, _ := StreamFromContext(WithStreamContext(context.Background()))
		ret, err := web3svr.subscribe(sc, &in, writer)
		require.NoError(err)
		require.Equal("streamid_1", ret.(string))
	})

	t.Run("logs filter over limit", func(t *testing.T) {
		in := gjson.Parse(`{"params":["logs",{"topics":[null,null,null,null,null]}]}`)
		sc, _ := StreamFromContext(WithStreamContext(context.Background()))
		_, err := web3svr.subscribe(sc, &in, writer)
		require.Equal(codes.InvalidArgument, status.Code(err))
	})

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		sc, _ := StreamFromContext(WithStreamContext(context.Background()))
		_, err := web3svr.subscribe(sc, &inNil, writer)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("nil logs", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":["logs"]}`)
		sc, _ := StreamFromContext(WithStreamContext(context.Background()))
		_, err := web3svr.subscribe(sc, &inNil, writer)
		require.EqualError(err, errInvalidFormat.Error())
	})
}

func TestSubscribeInBatch(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	core.EXPECT().Track(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return().AnyTimes()
	core.EXPECT().ChainListener().Times(0)
	web3svr := NewWeb3Handler(core, "", _defaultBatchRequestLimit)

	var out []byte
	writer := apitypes.NewResponseWriter(func(resp interface{}) (int, error) {
		var err error
		out, err = json.Marshal(resp)
		return len(out), err
	})
	ctx := WithStreamContext(context.Background())
	req := `[{"jsonrpc":"2.0","method":"eth_subscribe","params":["newHeads"],"id":1},` +
		`{"jsonrpc":"2.0","method":"eth_subscribe","params":["logs",{}],"id":2}]`
	require.NoError(web3svr.HandlePOSTReq(ctx, strings.NewReader(req), writer))
	resps := gjson.ParseBytes(out).Array()
	require.Len(resps, 2)
	for _, resp := range resps {
		require.False(resp.Get("result").Exists())
		require.Contains(resp.Get("error.message").String(), errSubscribeInBatch.Error())
	}
	sc, _ := StreamFromContext(ctx)
	require.Empty(sc.ListenerIDs())
}

func TestUnsubscribe(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	listener := mock_apitypes.NewMockListener(ctrl)
	listener.EXPECT().RemoveResponder(gomock.Any()).Return(true, nil)
	core.EXPECT().ChainListener().Return(listener)

	sc, _ := StreamFromContext(WithStreamContext(context.Background()))
	sc.AddListener("0x123456789abc")

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.unsubscribe(sc, &inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("unsubscribe", func(t *testing.T) {
		in := gjson.Parse(`{"params":["0x123456789abc"]}`)
		ret, err := web3svr.unsubscribe(sc, &in)
		require.NoError(err)
		require.True(ret.(bool))
	})
}

func TestLocalAPICache(t *testing.T) {
	require := require.New(t)
	testKey, testData := strconv.Itoa(rand.Int()), []byte(strconv.Itoa(rand.Int()))
	cacheLocal := newAPICache(1*time.Second, "")
	_, exist := cacheLocal.Get(testKey)
	require.False(exist)
	err := cacheLocal.Set(testKey, testData)
	require.NoError(err)
	data, _ := cacheLocal.Get(testKey)
	require.Equal(testData, data)
	cacheLocal.Del(testKey)
	_, exist = cacheLocal.Get(testKey)
	require.False(exist)
}

func TestDebugTraceTransaction(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	ctx := context.Background()
	tsf, err := action.SignedExecution(identityset.Address(29).String(),
		identityset.PrivateKey(29), 1, big.NewInt(0), testutil.TestGasLimit,
		big.NewInt(testutil.TestGasPriceInt64), []byte{})
	require.NoError(err)
	tsfhash, err := tsf.Hash()
	require.NoError(err)
	receipt := &action.Receipt{Status: 1, BlockHeight: 1, ActionHash: tsfhash, GasConsumed: 100000, Output: []byte{0x01}}
	structLogger := &logger.StructLogger{}
	ethTx, err := tsf.ToEthTx()
	require.NoError(err)
	structLogger.OnTxStart(&tracing.VMContext{}, ethTx, common.BytesToAddress(tsf.SenderAddress().Bytes()))
	structLogger.OnExit(0, receipt.Output, tracing.Gas{}, nil, false)
	structLogger.OnTxEnd(evm.ToEthReceipt(receipt), nil, nil)
	tracer := &tracers.Tracer{
		Hooks:     structLogger.Hooks(),
		GetResult: structLogger.GetResult,
		Stop:      structLogger.Stop,
	}

	core.EXPECT().TraceTransaction(ctx, gomock.Any(), gomock.Any()).AnyTimes().Return(receipt.Output, receipt, tracer, nil)

	t.Run("nil params", func(t *testing.T) {
		inNil := gjson.Parse(`{"params":[]}`)
		_, err := web3svr.traceTransaction(ctx, &inNil)
		require.EqualError(err, errInvalidFormat.Error())
	})

	t.Run("trace tx", func(t *testing.T) {
		in := gjson.Parse(`{"params":["` + hex.EncodeToString(tsfhash[:]) + `"]}`)
		ret, err := web3svr.traceTransaction(ctx, &in)
		require.NoError(err)
		rlt := &debugTraceTransactionResult{}
		require.NoError(json.Unmarshal(ret.(json.RawMessage), rlt))
		require.Equal("0x01", rlt.ReturnValue)
		require.False(rlt.Failed)
		require.Equal(uint64(100000), rlt.Gas)
		require.Empty(rlt.Revert)
		require.Equal(0, len(rlt.StructLogs))
	})
}

func TestDebugTraceCall(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	ctx := context.Background()
	tsf, err := action.SignedExecution(identityset.Address(29).String(),
		identityset.PrivateKey(29), 1, big.NewInt(0), testutil.TestGasLimit,
		big.NewInt(testutil.TestGasPriceInt64), []byte{})
	require.NoError(err)
	tsfhash, err := tsf.Hash()
	require.NoError(err)
	receipt := &action.Receipt{Status: 1, BlockHeight: 1, ActionHash: tsfhash, GasConsumed: 100000, Output: []byte{0x01}}
	structLogger := &logger.StructLogger{}
	ethTx, err := tsf.ToEthTx()
	require.NoError(err)
	structLogger.OnTxStart(&tracing.VMContext{}, ethTx, common.BytesToAddress(tsf.SenderAddress().Bytes()))
	structLogger.OnExit(0, receipt.Output, tracing.Gas{}, nil, false)
	structLogger.OnTxEnd(evm.ToEthReceipt(receipt), nil, nil)
	tracer := &tracers.Tracer{
		Hooks:     structLogger.Hooks(),
		GetResult: structLogger.GetResult,
		Stop:      structLogger.Stop,
	}

	core.EXPECT().TraceCall(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return(receipt.Output, receipt, tracer, nil)

	in := gjson.Parse(`{"method":"debug_traceCall","params":[{"from":null,"to":"0x6b175474e89094c44da98b954eedeac495271d0f","data":"0x70a082310000000000000000000000006E0d01A76C3Cf4288372a29124A26D4353EE51BE"}],"id":1,"jsonrpc":"2.0"}`)
	ret, err := web3svr.traceCall(ctx, &in)
	require.NoError(err)
	rlt := &debugTraceTransactionResult{}
	require.NoError(json.Unmarshal(ret.(json.RawMessage), rlt))
	require.Equal("0x01", rlt.ReturnValue)
	require.False(rlt.Failed)
	require.Equal(uint64(100000), rlt.Gas)
	require.Empty(rlt.Revert)
	require.Equal(0, len(rlt.StructLogs))
}

func TestResponseIDMatchTypeWithRequest(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	core.EXPECT().TipHeight().Return(uint64(1)).AnyTimes()
	core.EXPECT().Track(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return().AnyTimes()
	svr := newHTTPHandler(NewWeb3Handler(core, "", _defaultBatchRequestLimit), 10)
	getServerResp := func(svr *hTTPHandler, req *http.Request) *httptest.ResponseRecorder {
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		svr.ServeHTTP(resp, req)
		return resp
	}
	tests := []struct {
		req string
		sub string
	}{
		{`{"jsonrpc":"2.0","method":"eth_blockNumber","id":1}`, `"id":1`},
		{`{"jsonrpc":"2.0","method":"eth_blockNumber","id":"1"}`, `"id":"1"`},
		{`{"jsonrpc":"2.0","method":"eth_blockNumber","id":"0x32"}`, `"id":"0x32"`},
		{`{"jsonrpc":"2.0","method":"eth_blockNumber","id":[]}`, `error`},
		{`{"jsonrpc":"2.0","method":"eth_blockNumber","id":[1]}`, `error`},
		{`{"jsonrpc":"2.0","method":"eth_blockNumber","id":0x32}`, `error`},
		{`{"jsonrpc":"2.0","method":"eth_blockNumber","id":{1}}`, `error`},
	}
	for _, tt := range tests {
		request, _ := http.NewRequest(http.MethodPost, "http://url.com", strings.NewReader(tt.req))
		response := getServerResp(svr, request)
		bodyBytes, _ := io.ReadAll(response.Body)
		require.Contains(string(bodyBytes), tt.sub)
	}
}

func TestFeeHistory(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	// a JSON number, a bare decimal string and a hex quantity all ask for 10 blocks
	for _, blkCnt := range []string{`10`, `"10"`, `"0xa"`} {
		core.EXPECT().TipHeight().Return(uint64(100))
		core.EXPECT().FeeHistory(gomock.Any(), uint64(10), uint64(100), []float64{25, 75}).
			Return(uint64(91), [][]*big.Int{}, []*big.Int{}, []float64{}, []*big.Int{}, []float64{}, nil)
		in := gjson.Parse(fmt.Sprintf(`{"params":[%s, "latest", [25,75]]}`, blkCnt))
		ret, err := web3svr.feeHistory(context.Background(), &in)
		require.NoError(err, blkCnt)
		require.Equal(uint64ToHex(91), ret.(*feeHistoryResult).OldestBlock, blkCnt)
	}

	// malformed or overflowing block counts are rejected before reaching the core service
	for _, blkCnt := range []string{`"0x"`, `"-1"`, `"latest"`, `"0x10000000000000000"`, `18446744073709551616`} {
		in := gjson.Parse(fmt.Sprintf(`{"params":[%s, "latest", [25,75]]}`, blkCnt))
		_, err := web3svr.feeHistory(context.Background(), &in)
		require.ErrorIs(err, errUnkownType, blkCnt)
	}

	// a missing blockCount is still a format error
	in := gjson.Parse(`{"params":[]}`)
	_, err := web3svr.feeHistory(context.Background(), &in)
	require.ErrorIs(err, errInvalidFormat)
}

// TestEstimateGasNativeProtocolActionSkipsFloor pins the difference between an
// action charged by the EVM and one charged its own intrinsic gas.
//
// Every native staking action has a base intrinsic gas of 10000, so the 21000
// call floor overstates every one of them. Measured on TestNet across eight
// submissions: 21000 estimated against 10000 consumed, every time. MetaMask
// reads that gap as a failed interaction, so the action shows up as failed in
// the wallet while the chain reports success.
func TestEstimateGasNativeProtocolActionSkipsFloor(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	core.EXPECT().ChainID().Return(uint32(1)).AnyTimes()
	core.EXPECT().EVMNetworkID().Return(uint32(0)).AnyTimes()

	t.Run("staking protocol action reports its intrinsic gas", func(t *testing.T) {
		// candidateActivate(uint64) against the staking protocol pseudo-address.
		// No Account() lookup: ethTxToEnvelope dispatches on the address before
		// it ever asks whether the target holds code.
		core.EXPECT().EstimateGasForNonExecution(gomock.Any()).Return(uint64(10000), nil)

		in := gjson.Parse(`{"params":[{
			"from":     "",
			"to":       "0x04C22AfaE6a03438b8FED74cb1Cf441168DF3F12",
			"gas":      "0x4e20",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x0",
			"data":     "0xef68b1a4000000000000000000000000000000000000000000000000000000000000002f"
		   }, "0x1"]}`)
		ret, err := web3svr.estimateGas(context.Background(), &in)
		require.NoError(err)
		require.Equal(uint64ToHex(uint64(10000)), ret.(string),
			"a native action's intrinsic gas is authoritative; the 21000 call floor does not apply")
	})

	t.Run("plain transfer keeps the 21000 floor", func(t *testing.T) {
		// TransferBaseIntrinsicGas is also 10000, so this is the case the floor
		// exists for. Eth tooling expects 21000 for a bare transfer and this
		// change must not disturb it.
		core.EXPECT().Account(gomock.Any()).Return(&iotextypes.AccountMeta{IsContract: false}, nil, nil)
		core.EXPECT().EstimateGasForNonExecution(gomock.Any()).Return(uint64(10000), nil)

		in := gjson.Parse(`{"params":[{
			"from":     "",
			"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
			"gas":      "0x4e20",
			"gasPrice": "0xe8d4a51000",
			"value":    "0x1",
			"data":     ""
		   }, "0x1"]}`)
		ret, err := web3svr.estimateGas(context.Background(), &in)
		require.NoError(err)
		require.Equal(uint64ToHex(uint64(21000)), ret.(string))
	})
}

func TestGetLogsByBlockHashAndEarliestStart(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, newAPICache(1*time.Second, ""), _defaultBatchRequestLimit}
	blkHash := hash.Hash256b([]byte("_block1"))
	blkHashStr := "0x" + hex.EncodeToString(blkHash[:])
	logs := []*action.Log{{Address: "_topic1", BlockHeight: 1}}

	t.Run("blockHash", func(t *testing.T) {
		require := require.New(t)
		core.EXPECT().LogsInBlockByHash(gomock.Any(), blkHash).Return(logs, nil).Times(1)
		ret, err := web3svr.getLogs(&filterObject{BlockHash: blkHashStr})
		require.NoError(err)
		rlt, ok := ret.([]*getLogsResult)
		require.True(ok)
		require.Len(rlt, 1)
		require.Equal(blkHash, rlt[0].blockHash)
		require.Equal("_topic1", rlt[0].log.Address)
	})

	t.Run("parse blockHash", func(t *testing.T) {
		require := require.New(t)
		req, err := parseLogRequest(gjson.Parse(fmt.Sprintf(`[{"blockHash":"%s"}]`, blkHashStr)))
		require.NoError(err)
		require.Equal(blkHashStr, req.BlockHash)
	})

	t.Run("parse blockHash with range", func(t *testing.T) {
		require := require.New(t)
		for _, rng := range []string{`"fromBlock":"0x1"`, `"toBlock":"latest"`} {
			_, err := parseLogRequest(gjson.Parse(fmt.Sprintf(`[{"blockHash":"%s",%s}]`, blkHashStr, rng)))
			require.ErrorIs(err, errInvalidFormat)
		}
	})

	t.Run("parse invalid blockHash", func(t *testing.T) {
		require := require.New(t)
		for _, h := range []string{"0xabc", "0xab", blkHashStr + "00", "0x00" + blkHashStr[2:]} {
			_, err := parseLogRequest(gjson.Parse(fmt.Sprintf(`[{"blockHash":"%s"}]`, h)))
			require.ErrorIs(err, errInvalidFormat, h)
		}
	})

	t.Run("eth_getFilterLogs with blockHash", func(t *testing.T) {
		require := require.New(t)
		filter, err := parseLogRequest(gjson.Parse(fmt.Sprintf(`[{"blockHash":"%s"}]`, blkHashStr)))
		require.NoError(err)
		core.EXPECT().TipHeight().Return(uint64(2)).AnyTimes()
		id, err := web3svr.newFilter(filter)
		require.NoError(err)
		core.EXPECT().LogsInBlockByHash(gomock.Any(), blkHash).Return(logs, nil).Times(1)
		in := gjson.Parse(fmt.Sprintf(`{"params":["%s"]}`, id))
		ret, err := web3svr.getFilterLogs(context.Background(), &in)
		require.NoError(err)
		rlt, ok := ret.([]*getLogsResult)
		require.True(ok)
		require.Len(rlt, 1)
		require.Equal(blkHash, rlt[0].blockHash)
	})

	t.Run("eth_getFilterChanges with blockHash", func(t *testing.T) {
		require := require.New(t)
		filter, err := parseLogRequest(gjson.Parse(fmt.Sprintf(`[{"blockHash":"%s"}]`, blkHashStr)))
		require.NoError(err)
		core.EXPECT().TipHeight().Return(uint64(2)).AnyTimes()
		id, err := web3svr.newFilter(filter)
		require.NoError(err)
		in := gjson.Parse(fmt.Sprintf(`{"params":["%s"]}`, id))
		// the first poll returns the logs of the given block, not of the tip
		core.EXPECT().LogsInBlockByHash(gomock.Any(), blkHash).Return(logs, nil).Times(1)
		ret, err := web3svr.getFilterChanges(context.Background(), &in)
		require.NoError(err)
		rlt, ok := ret.([]*getLogsResult)
		require.True(ok)
		require.Len(rlt, 1)
		require.Equal(blkHash, rlt[0].blockHash)
		// later polls return nothing new
		ret, err = web3svr.getFilterChanges(context.Background(), &in)
		require.NoError(err)
		require.Empty(ret)
	})

	t.Run("fromBlock 0x0 starts at the first block", func(t *testing.T) {
		require := require.New(t)
		core.EXPECT().LogsInRange(gomock.Any(), uint64(1), uint64(16), gomock.Any()).Return(nil, nil, nil).Times(1)
		_, err := web3svr.getLogs(&filterObject{FromBlock: "0x0", ToBlock: "0x10"})
		require.NoError(err)
	})

	t.Run("toBlock 0x0 is block 0", func(t *testing.T) {
		require := require.New(t)
		// LogsInRange is not called: it would read the end 0 as the tip
		ret, err := web3svr.getLogs(&filterObject{FromBlock: "0x0", ToBlock: "0x0"})
		require.NoError(err)
		require.Empty(ret)
	})

	t.Run("fromBlock > toBlock", func(t *testing.T) {
		require := require.New(t)
		core.EXPECT().TipHeight().Return(uint64(2)).AnyTimes()
		for _, rng := range [][2]string{{"0x5", "0x0"}, {"0x5", "0x4"}, {"0x5", "latest"}} {
			_, err := web3svr.getLogs(&filterObject{FromBlock: rng[0], ToBlock: rng[1]})
			require.ErrorIs(err, errInvalidFormat)
		}
	})
}

func TestWeb3MalformedParams(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	t.Run("non-string method", func(t *testing.T) {
		require := require.New(t)
		for _, req := range []string{
			`{"jsonrpc":"2.0","id":1,"method":1}`,
			`{"jsonrpc":"2.0","id":1,"method":null}`,
			`[{"jsonrpc":"2.0","id":1,"method":{"a":1}}]`,
		} {
			_, err := parseWeb3Reqs(strings.NewReader(req), _defaultBatchRequestLimit)
			require.Error(err, req)
		}
		_, err := parseWeb3Reqs(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`), _defaultBatchRequestLimit)
		require.NoError(err)
	})

	t.Run("block lookup error", func(t *testing.T) {
		require := require.New(t)
		lookupErr := errors.New("index unavailable")
		core.EXPECT().BlockByHash(gomock.Any()).Return(nil, lookupErr)
		in := gjson.Parse(`{"params":["0x0000000000000000000000000000000000000000000000000000000000000001", "0"]}`)
		_, err := web3svr.getTransactionByBlockHashAndIndex(&in)
		require.ErrorIs(err, lookupErr)

		core.EXPECT().TipHeight().Return(uint64(10)).AnyTimes()
		core.EXPECT().BlockByHeight(gomock.Any()).Return(nil, lookupErr)
		in = gjson.Parse(`{"params":["0x1", "0"]}`)
		_, err = web3svr.getTransactionByBlockNumberAndIndex(&in)
		require.ErrorIs(err, lookupErr)
	})

	t.Run("set code call value out of range", func(t *testing.T) {
		require := require.New(t)
		call := &callMsg{
			To:                identityset.Address(1).String(),
			Value:             new(big.Int).Lsh(big.NewInt(1), 256),
			AuthorizationList: []types.SetCodeAuthorization{{}},
		}
		_, err := call.toUnsignedTx(4689)
		require.Error(err)
	})
}

func TestSubscribeLimitPerConnection(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	cl := NewChainListener(1000)
	core.EXPECT().ChainListener().Return(cl).AnyTimes()
	core.EXPECT().Track(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	ctx := WithStreamContext(context.Background())
	var lastResp []byte
	writer := apitypes.NewResponseWriter(func(resp interface{}) (int, error) {
		lastResp, _ = json.Marshal(resp)
		return 0, nil
	})
	call := func(body string) string {
		require.NoError(web3svr.HandlePOSTReq(ctx, strings.NewReader(body), writer))
		return string(lastResp)
	}
	subscribe := `{"jsonrpc":"2.0","id":1,"method":"eth_subscribe","params":["newHeads"]}`

	var ids []string
	for i := 0; i < _maxSubscriptionsPerConnection; i++ {
		resp := call(subscribe)
		id := gjson.Get(resp, "result").String()
		require.NotEmpty(id, resp)
		ids = append(ids, id)
	}
	resp := call(subscribe)
	require.Contains(resp, errTooManySubs.Error())

	// unsubscribing frees a slot on this connection
	resp = call(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"eth_unsubscribe","params":["%s"]}`, ids[0]))
	require.True(gjson.Get(resp, "result").Bool(), resp)
	resp = call(subscribe)
	require.NotEmpty(gjson.Get(resp, "result").String(), resp)

	// the limit is per connection
	ctx = WithStreamContext(context.Background())
	resp = call(subscribe)
	require.NotEmpty(gjson.Get(resp, "result").String(), resp)
	for _, id := range append(ids, gjson.Get(resp, "result").String()) {
		_, _ = cl.RemoveResponder(id)
	}
}

func TestDroppedSubscriptionsFreeConnectionSlots(t *testing.T) {
	for _, kind := range []string{"newHeads", "logs"} {
		t.Run(kind, func(t *testing.T) {
			r := require.New(t)
			core := NewMockCoreService(gomock.NewController(t))
			cl := NewChainListener(1000)
			defer cl.Stop()
			core.EXPECT().ChainListener().Return(cl).AnyTimes()
			svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
			ctx, _ := StreamFromContext(WithStreamContext(context.Background()))
			writer := apitypes.NewResponseWriter(func(interface{}) (int, error) {
				return 0, errors.New("write failed")
			})
			request := gjson.Parse(fmt.Sprintf(`{"params":["%s",{}]}`, kind))
			var senders []*streamSender
			for range _maxSubscriptionsPerConnection {
				id, err := svr.subscribe(ctx, &request, writer)
				r.NoError(err)
				responder, ok := cl.(*chainListener).streamMap.Get(id)
				r.True(ok)
				switch listener := responder.(type) {
				case *web3BlockListener:
					senders = append(senders, listener.sender)
				case *web3LogListener:
					senders = append(senders, listener.sender)
				}
			}
			_, err := svr.subscribe(ctx, &request, writer)
			r.ErrorIs(err, errTooManySubs)
			// Fail asynchronously, without requiring another block to arrive.
			for _, sender := range senders {
				r.NoError(sender.enqueue(&streamResponse{}))
				select {
				case <-sender.closed:
				case <-time.After(time.Second):
					t.Fatal("sender did not report the write failure")
				}
			}
			r.Zero(ctx.ListenerCount())
			r.Empty(ctx.ListenerIDs())
			r.Zero(cl.(*chainListener).streamMap.Count(), "pruning must also evict stopped responders")
			_, err = svr.subscribe(ctx, &request, writer)
			r.NoError(err, "dropped subscriptions must not exhaust the connection permanently")
		})
	}
}

func TestBlobBaseFeeSunset(t *testing.T) {
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 6
	for _, tip := range []uint64{4, 5} {
		t.Run(fmt.Sprint(tip), func(t *testing.T) {
			core := NewMockCoreService(gomock.NewController(t))
			blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(tip).
				SetBlobGasUsed(action.MaxBlobGasPerBlock).SetExcessBlobGas(10000000).SignAndBuild(identityset.PrivateKey(0))
			require.NoError(t, err)
			core.EXPECT().TipHeight().Return(tip)
			core.EXPECT().Genesis().Return(g)
			core.EXPECT().BlockByHeight(tip).Return(&apitypes.BlockWithReceipts{Block: &blk}, nil)
			svr := &web3Handler{coreService: core}
			fee, err := svr.blobBaseFee()
			require.NoError(t, err)
			if tip == 5 {
				require.Equal(t, "0x1", fee)
			} else {
				require.Equal(t, bigIntToHex(protocol.CalcBlobFee(protocol.CalcExcessBlobGas(10000000, action.MaxBlobGasPerBlock))), fee)
				require.NotEqual(t, "0x1", fee)
			}
		})
	}
}

func TestParseBundleRequestUUID(t *testing.T) {
	for _, n := range []int{64, 65} {
		in := gjson.Parse(fmt.Sprintf(`{"params":[{"txs":["0x00"],"blockNumber":"0x1","replacementUuid":"%s"}]}`, strings.Repeat("x", n)))
		req, err := parseBundleRequest(&in)
		if n > 64 {
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		} else {
			require.NoError(t, err)
			require.Len(t, req.id, n)
		}
	}
	in := gjson.Parse(`{"params":[{"txs":["` + strings.Repeat("a", 4<<20) + `"],"blockNumber":"0x1","replacementUuid":"id"}]}`)
	original := in.Get("params.0.replacementUuid").String()
	req, err := parseBundleRequest(&in)
	require.NoError(t, err)
	require.Equal(t, "id", req.id)
	require.False(t, unsafe.StringData(original) == unsafe.StringData(req.id))
}
