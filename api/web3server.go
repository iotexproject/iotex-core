package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/go-pkgs/util"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	pollingabi "github.com/iotexproject/iotex-core/v2/action/protocol/poll/ethabi"
	rewardingabi "github.com/iotexproject/iotex-core/v2/action/protocol/rewarding/ethabi"
	rolldposabi "github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos/ethabi"
	stakingabi "github.com/iotexproject/iotex-core/v2/action/protocol/staking/ethabi"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
)

const (
	// maxWeb3JSONDepth bounds nesting before any JSON parsing.
	maxWeb3JSONDepth             = 128
	_metamaskBalanceContractAddr = "io1k8uw2hrlvnfq8s2qpwwc24ws2ru54heenx8chr"
	// _defaultBatchRequestLimit is the default maximum number of items in a batch.
	_defaultBatchRequestLimit = 100 // Maximum number of items in a batch.
	// _maxSubscriptionsPerConnection bounds the eth_subscribe subscriptions one
	// websocket connection may hold at a time
	_maxSubscriptionsPerConnection = 32
)

type (
	// Web3Handler handle JRPC request
	Web3Handler interface {
		HandlePOSTReq(context.Context, io.Reader, apitypes.Web3ResponseWriter) error
	}

	web3Handler struct {
		coreService       CoreService
		cache             apiCache
		batchRequestLimit int
	}
)

type (
	filterObject struct {
		LogHeight  uint64     `json:"logHeight"`
		FilterType string     `json:"filterType"`
		FromBlock  string     `json:"fromBlock,omitempty"`
		ToBlock    string     `json:"toBlock,omitempty"`
		BlockHash  string     `json:"blockHash,omitempty"`
		Address    []string   `json:"address,omitempty"`
		Topics     [][]string `json:"topics,omitempty"`
	}
)

var (
	_web3ServerMtc = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "iotex_web3_api_metrics",
		Help: "web3 api metrics.",
	}, []string{"method"})
	_web3ServerLatency = prometheus.NewSummaryVec(prometheus.SummaryOpts{
		Name:       "iotex_web3_api_latency",
		Help:       "web3 api latency.",
		Objectives: map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.99: 0.001},
	}, []string{"method"})

	errUnkownType         = errors.New("wrong type of params")
	errNullPointer        = errors.New("null pointer")
	errInvalidFormat      = errors.New("invalid format of request")
	errNotImplemented     = errors.New("method not implemented")
	errInvalidFilterID    = errors.New("filter not found")
	errInvalidEvmChainID  = errors.New("invalid EVM chain ID")
	errInvalidBlock       = errors.New("invalid block")
	errUnsupportedAction  = errors.New("the type of action is not supported")
	errMsgBatchTooLarge   = errors.New("batch too large")
	errHTTPNotSupported   = errors.New("http not supported")
	errPanic              = errors.New("panic")
	errSubscribeInBatch   = errors.New("eth_subscribe is not supported in batch requests")
	errTooManySubs        = errors.New("too many subscriptions on this connection")
	errJSTracer           = errors.New("JavaScript tracers are not supported, use a native tracer")
	errTraceOutputLimit   = errors.New("trace output exceeds the limit; set a lower \"limit\", disable stack/storage/memory, or use callTracer")
	errTooManyTraces      = errors.New("too many concurrent traces, retry later")
	errTraceReplayTimeout = errors.New("trace replay of preceding actions timed out")

	_pendingBlockNumber   = "pending"
	_latestBlockNumber    = "latest"
	_earliestBlockNumber  = "earliest"
	_safeBlockNumber      = "safe"
	_finalizedBlockNumber = "finalized"
)

func init() {
	prometheus.MustRegister(_web3ServerMtc)
	prometheus.MustRegister(_web3ServerLatency)
}

// NewWeb3Handler creates a handle to process web3 requests
func NewWeb3Handler(core CoreService, cacheURL string, batchRequestLimit int) Web3Handler {
	return &web3Handler{
		coreService:       core,
		cache:             newAPICache(15*time.Minute, cacheURL),
		batchRequestLimit: batchRequestLimit,
	}
}

// HandlePOSTReq handles web3 request
func (svr *web3Handler) HandlePOSTReq(ctx context.Context, reader io.Reader, writer apitypes.Web3ResponseWriter) (err error) {
	ctx, span := tracer.NewSpan(ctx, "svr.HandlePOSTReq")
	defer span.End()
	web3Reqs, err := parseWeb3Reqs(reader, svr.batchRequestLimit)
	if err != nil {
		err := errors.Wrap(err, "failed to parse web3 requests.")
		span.RecordError(err)
		_, err = writer.Write(&web3Response{err: err})
		return err
	}
	defer func() {
		if r := recover(); r != nil {
			err = errors.Wrapf(errPanic, "recovered from panic: %v, request params: %+v", r, web3Reqs)
			return
		}
		// a response rejected by the budget says nothing about the request,
		// which may be megabytes and would be logged with the error
		if err != nil && !errors.Is(err, apitypes.ErrResponseBudgetExhausted) {
			err = errors.Wrapf(err, "failed to handle web3 requests: %+v", web3Reqs)
		}
	}()
	if !web3Reqs.IsArray() {
		return svr.handleWeb3Req(ctx, &web3Reqs, writer)
	}
	web3ReqArr := web3Reqs.Array()
	batchWriter := apitypes.NewBatchWriter(writer)
	// return the buffered bytes to the response budget on every exit path
	defer batchWriter.Close()
	for i := range web3ReqArr {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := svr.handleWeb3Req(ctx, &web3ReqArr[i], batchWriter); err != nil {
			return err
		}
	}
	return batchWriter.Flush()
}

func web3MethodLabel(method string) string {
	switch method {
	case "eth_accounts", "eth_gasPrice", "eth_maxPriorityFeePerGas",
		"eth_feeHistory", "eth_blobBaseFee", "eth_getBlockByHash",
		"eth_chainId", "eth_blockNumber", "eth_getBalance",
		"eth_getTransactionCount", "eth_call", "eth_getCode",
		"eth_protocolVersion", "web3_clientVersion", "net_version",
		"net_peerCount", "net_listening", "eth_syncing",
		"eth_mining", "eth_hashrate", "eth_getLogs",
		"eth_getBlockTransactionCountByHash", "eth_getBlockByNumber", "eth_estimateGas",
		"eth_sendBundle", "eth_sendRawTransaction", "eth_getTransactionByHash",
		"eth_getTransactionByBlockNumberAndIndex", "eth_getTransactionByBlockHashAndIndex", "eth_getBlockTransactionCountByNumber",
		"eth_getTransactionReceipt", "eth_getBlockReceipts", "eth_getStorageAt",
		"eth_getFilterLogs", "eth_getFilterChanges", "eth_uninstallFilter",
		"eth_newFilter", "eth_newBlockFilter", "eth_subscribe",
		"eth_unsubscribe", "eth_getBlobSidecars", "debug_traceTransaction",
		"debug_traceCall", "debug_traceBlockByNumber", "debug_traceBlockByHash",
		"eth_coinbase", "eth_getUncleCountByBlockHash", "eth_getUncleCountByBlockNumber",
		"eth_sign", "eth_signTransaction", "eth_sendTransaction",
		"eth_getUncleByBlockHashAndIndex", "eth_getUncleByBlockNumberAndIndex", "eth_pendingTransactions",
		"eth_deleteBundle":
		return method
	default:
		return "unknown"
	}
}

func (svr *web3Handler) handleWeb3Req(ctx context.Context, web3Req *gjson.Result, writer apitypes.Web3ResponseWriter) error {
	var (
		res         interface{}
		err, err1   error
		method      = web3Req.Get("method").Value()
		size        int
		methodLabel = web3MethodLabel(web3Req.Get("method").String())
	)
	defer func(start time.Time) { svr.coreService.Track(ctx, start, methodLabel, int64(size), err == nil) }(time.Now())

	if log.L().Core().Enabled(zap.DebugLevel) {
		log.T(ctx).Debug("handleWeb3Req", zap.String("method", method.(string)), zap.String("requestParams", fmt.Sprintf("%+v", web3Req)))
	}
	_web3ServerMtc.WithLabelValues(methodLabel).Inc()
	_web3ServerMtc.WithLabelValues("requests_total").Inc()
	switch method {
	case "eth_accounts":
		res, err = svr.ethAccounts()
	case "eth_gasPrice":
		res, err = svr.gasPrice()
	case "eth_maxPriorityFeePerGas":
		res, err = svr.maxPriorityFee()
	case "eth_feeHistory":
		res, err = svr.feeHistory(ctx, web3Req)
	case "eth_blobBaseFee":
		res, err = svr.blobBaseFee()
	case "eth_getBlockByHash":
		res, err = svr.getBlockByHash(web3Req)
	case "eth_chainId":
		res, err = svr.getChainID()
	case "eth_blockNumber":
		res, err = svr.getBlockNumber()
	case "eth_getBalance":
		res, err = svr.getBalance(web3Req)
	case "eth_getTransactionCount":
		res, err = svr.getTransactionCount(web3Req)
	case "eth_call":
		res, err = svr.call(ctx, web3Req)
	case "eth_getCode":
		res, err = svr.getCode(web3Req)
	case "eth_protocolVersion":
		res, err = svr.getProtocolVersion()
	case "web3_clientVersion":
		res, err = svr.getNodeInfo()
	case "net_version":
		res, err = svr.getNetworkID()
	case "net_peerCount":
		res, err = svr.getPeerCount()
	case "net_listening":
		res, err = svr.isListening()
	case "eth_syncing":
		res, err = svr.isSyncing()
	case "eth_mining":
		res, err = svr.isMining()
	case "eth_hashrate":
		res, err = svr.getHashrate()
	case "eth_getLogs":
		var filter *filterObject
		filter, err = parseLogRequest(web3Req.Get("params"))
		if err == nil {
			res, err = svr.getLogsWithContext(ctx, filter)
		}
	case "eth_getBlockTransactionCountByHash":
		res, err = svr.getBlockTransactionCountByHash(web3Req)
	case "eth_getBlockByNumber":
		res, err = svr.getBlockByNumber(web3Req)
	case "eth_estimateGas":
		res, err = svr.estimateGas(ctx, web3Req)
	case "eth_sendBundle":
		res, err = svr.sendBundle(ctx, web3Req)
	case "eth_sendRawTransaction":
		res, err = svr.sendRawTransaction(ctx, web3Req)
	case "eth_getTransactionByHash":
		res, err = svr.getTransactionByHash(web3Req)
	case "eth_getTransactionByBlockNumberAndIndex":
		res, err = svr.getTransactionByBlockNumberAndIndex(web3Req)
	case "eth_getTransactionByBlockHashAndIndex":
		res, err = svr.getTransactionByBlockHashAndIndex(web3Req)
	case "eth_getBlockTransactionCountByNumber":
		res, err = svr.getBlockTransactionCountByNumber(web3Req)
	case "eth_getTransactionReceipt":
		res, err = svr.getTransactionReceipt(web3Req)
	case "eth_getBlockReceipts":
		res, err = svr.getBlockReceipts(web3Req)
	case "eth_getStorageAt":
		res, err = svr.getStorageAt(web3Req)
	case "eth_getFilterLogs":
		res, err = svr.getFilterLogs(ctx, web3Req)
	case "eth_getFilterChanges":
		res, err = svr.getFilterChanges(ctx, web3Req)
	case "eth_uninstallFilter":
		res, err = svr.uninstallFilter(web3Req)
	case "eth_newFilter":
		var filter *filterObject
		filter, err = parseLogRequest(web3Req.Get("params"))
		if err == nil {
			res, err = svr.newFilter(filter)
		}
	case "eth_newBlockFilter":
		res, err = svr.newBlockFilter()
	case "eth_subscribe":
		sc, ok := StreamFromContext(ctx)
		if !ok {
			return errHTTPNotSupported
		}
		if _, isBatch := writer.(*apitypes.BatchWriter); isBatch {
			// the batch writer is discarded once the batch response is
			// flushed, so notifications written to it never reach the client
			res, err = nil, errSubscribeInBatch
			break
		}
		res, err = svr.subscribe(sc, web3Req, writer)
	case "eth_unsubscribe":
		sc, ok := StreamFromContext(ctx)
		if !ok {
			// an error for this request only, so the rest of a batch is served
			res, err = nil, errHTTPNotSupported
			break
		}
		res, err = svr.unsubscribe(sc, web3Req)
		if err == nil || errors.Is(err, errListenerNotFound) {
			sc.RemoveListener(web3Req.Get("params.0").String())
		}
	case "eth_getBlobSidecars":
		res, err = svr.getBlobSidecars(web3Req)
	case "debug_traceTransaction":
		res, err = svr.traceTransaction(ctx, web3Req)
	case "debug_traceCall":
		res, err = svr.traceCall(ctx, web3Req)
	case "debug_traceBlockByNumber":
		res, err = svr.traceBlockByNumber(ctx, web3Req)
	case "debug_traceBlockByHash":
		res, err = svr.traceBlockByHash(ctx, web3Req)
	case "eth_coinbase", "eth_getUncleCountByBlockHash", "eth_getUncleCountByBlockNumber",
		"eth_sign", "eth_signTransaction", "eth_sendTransaction", "eth_getUncleByBlockHashAndIndex",
		"eth_getUncleByBlockNumberAndIndex", "eth_pendingTransactions":
		res, err = svr.unimplemented()
	case "eth_deleteBundle":
		// TODO: implement delete bundle
		fallthrough
	default:
		res, err = nil, errors.Wrapf(errors.New("web3 method not found"), "method: %s\n", web3Req.Get("method"))
	}
	if log.Logger("api").Core().Enabled(zap.DebugLevel) {
		if err != nil {
			log.Logger("api").Debug("web3server",
				zap.String("requestParams", fmt.Sprintf("%+v", web3Req)),
				zap.Error(err))
		} else {
			log.Logger("api").Debug("web3Debug", zap.String("response", fmt.Sprintf("%+v", res)))
		}
	}
	var id any
	reqID := web3Req.Get("id")
	switch reqID.Type {
	case gjson.String:
		id = reqID.String()
	case gjson.Number:
		id = reqID.Int()
	default:
		id = 0
		res, err = nil, errors.New("invalid id type")
	}
	size, err1 = writer.Write(&web3Response{
		id:     id,
		result: res,
		err:    err,
	})
	return err1
}

// checkJSONNestingDepth bounds container depth without recursion. JSON syntax is
// validated separately by json.Valid.
func checkJSONNestingDepth(data []byte, maxDepth int) error {
	depth := 0
	inString, escaped := false, false
	for _, c := range data {
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '[', '{':
			depth++
			if depth > maxDepth {
				return errors.Errorf("request json nesting depth exceeds the limit %d", maxDepth)
			}
		case ']', '}':
			depth--
			if depth < 0 {
				return errors.New("request json format is not valid")
			}
		}
	}
	return nil
}

// boundedGJSONArray is a bounded replacement for gjson.Result.Array(), which
// materializes one gjson.Result (~40x the bytes of a minimal element) for every
// element before any length check can run. It returns the same elements as
// Array() when there are at most maxLen of them, and (nil, false) as soon as
// element maxLen+1 is seen, without scanning or allocating for the rest.
func boundedGJSONArray(in gjson.Result, maxLen int) ([]gjson.Result, bool) {
	if maxLen < 0 {
		maxLen = 0
	}
	// same as Array(): null is an empty array, any other non-array value is a
	// one-element array
	if in.Type == gjson.Null {
		return []gjson.Result{}, true
	}
	if !in.IsArray() {
		if maxLen < 1 {
			return nil, false
		}
		return []gjson.Result{in}, true
	}
	var (
		ret = []gjson.Result{}
		ok  = true
	)
	in.ForEach(func(_, value gjson.Result) bool {
		if len(ret) >= maxLen {
			ok = false
			return false
		}
		ret = append(ret, value)
		return true
	})
	if !ok {
		return nil, false
	}
	return ret, true
}

// firstGJSONArrayElement returns what in.Array()[0] would, without expanding
// the rest of the array.
func firstGJSONArrayElement(in gjson.Result) (gjson.Result, bool) {
	if in.Type == gjson.Null {
		return gjson.Result{}, false
	}
	if !in.IsArray() {
		return in, true
	}
	var (
		first gjson.Result
		found bool
	)
	in.ForEach(func(_, value gjson.Result) bool {
		first, found = value, true
		return false
	})
	return first, found
}

func parseWeb3Reqs(reader io.Reader, batchRequestLimit int) (gjson.Result, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return gjson.Result{}, err
	}
	if err := checkJSONNestingDepth(data, maxWeb3JSONDepth); err != nil {
		return gjson.Result{}, err
	}
	if !json.Valid(data) {
		return gjson.Result{}, errors.New("request json format is not valid")
	}
	ret := gjson.Parse(string(data))
	// Count without expanding the array so oversized batches cannot allocate a
	// result slice proportional to the number of requests, and stop at the first
	// request past the limit instead of scanning the rest of the batch.
	if ret.IsArray() {
		count := 0
		ret.ForEach(func(_, _ gjson.Result) bool {
			count++
			return count <= batchRequestLimit
		})
		if count > batchRequestLimit {
			return gjson.Result{}, errors.Wrapf(errMsgBatchTooLarge,
				"batch size exceeds the limit %d", batchRequestLimit)
		}
	}
	// check required field
	for _, req := range ret.Array() {
		id := req.Get("id")
		method := req.Get("method")
		if !id.Exists() || !method.Exists() {
			return gjson.Result{}, errors.New("request field is incomplete")
		}
		if method.Type != gjson.String {
			return gjson.Result{}, errors.New("request method must be a string")
		}
	}
	return ret, nil
}

func (svr *web3Handler) ethAccounts() (interface{}, error) {
	return []string{}, nil
}

func (svr *web3Handler) gasPrice() (interface{}, error) {
	ret, err := svr.coreService.SuggestGasPrice()
	if err != nil {
		return nil, err
	}
	return uint64ToHex(ret), nil
}

func (svr *web3Handler) maxPriorityFee() (interface{}, error) {
	ret, err := svr.coreService.SuggestGasTipCap()
	if err != nil {
		return nil, err
	}
	return uint64ToHex(ret.Uint64()), nil
}

// maxFeeHistoryRewardPercentiles mirrors gasstation.maxFeeHistoryPercentiles,
// which stays the authoritative check.
const maxFeeHistoryRewardPercentiles = 100

func (svr *web3Handler) feeHistory(ctx context.Context, in *gjson.Result) (interface{}, error) {
	blkCnt, newestBlk, rewardPercentiles := in.Get("params.0"), in.Get("params.1"), in.Get("params.2")
	if !blkCnt.Exists() || !newestBlk.Exists() {
		return nil, errInvalidFormat
	}
	// blockCount is a hex quantity per the eth_feeHistory spec (e.g. "0x5"), but
	// this endpoint has always accepted a bare decimal too. Parse both forms with
	// geth's hex-or-decimal rule so "0xa" and "10" alike request ten blocks.
	blocks, err := hexOrDecimalToNumber(blkCnt.String())
	if err != nil {
		return nil, err
	}
	lastBlock, err := svr.parseBlockNumber(newestBlk.String())
	if err != nil {
		return nil, err
	}
	rewardPercents := []float64{}
	if rewardPercentiles.Exists() {
		// bounded here as well as in the gas station, so an oversized array is
		// rejected before it is expanded
		percentiles, ok := boundedGJSONArray(rewardPercentiles, maxFeeHistoryRewardPercentiles)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "reward percentile count must not exceed %d", maxFeeHistoryRewardPercentiles)
		}
		for _, p := range percentiles {
			rewardPercents = append(rewardPercents, p.Float())
		}
	}
	oldest, reward, baseFee, gasRatio, blobBaseFee, blobGasRatio, err := svr.coreService.FeeHistory(ctx, blocks, lastBlock, rewardPercents)
	if err != nil {
		return nil, err
	}

	return &feeHistoryResult{
		OldestBlock:       uint64ToHex(oldest),
		BaseFeePerGas:     mapper(baseFee, bigIntToHex),
		GasUsedRatio:      gasRatio,
		BaseFeePerBlobGas: mapper(blobBaseFee, bigIntToHex),
		BlobGasUsedRatio:  blobGasRatio,
		Reward: mapper(reward, func(a []*big.Int) []string {
			return mapper(a, bigIntToHex)
		}),
	}, nil
}

func (svr *web3Handler) getChainID() (interface{}, error) {
	return uint64ToHex(uint64(svr.coreService.EVMNetworkID())), nil
}

func (svr *web3Handler) blobBaseFee() (interface{}, error) {
	blk, err := svr.coreService.BlockByHeight(svr.coreService.TipHeight())
	if err != nil {
		return nil, err
	}
	return bigIntToHex(protocol.CalcBlobFee(protocol.CalcExcessBlobGasForHeight(svr.coreService.Genesis().Blockchain, blk.Block.Height()+1, blk.Block.ExcessBlobGas(), blk.Block.BlobGasUsed()))), nil
}

func (svr *web3Handler) getBlockNumber() (interface{}, error) {
	return uint64ToHex(svr.coreService.TipHeight()), nil
}

func (svr *web3Handler) getBlockByNumber(in *gjson.Result) (interface{}, error) {
	blkNum, isDetailed := in.Get("params.0"), in.Get("params.1")
	if !blkNum.Exists() || !isDetailed.Exists() {
		return nil, errInvalidFormat
	}
	num, err := svr.parseBlockNumber(blkNum.String())
	if err != nil {
		return nil, err
	}

	blk, err := svr.coreService.BlockByHeight(num)
	if err != nil {
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return svr.getBlockWithTransactions(blk.Block, blk.Receipts, isDetailed.Bool())
}

func (svr *web3Handler) getBalance(in *gjson.Result) (interface{}, error) {
	addr := in.Get("params.0")
	if !addr.Exists() {
		return nil, errInvalidFormat
	}
	ioAddr, err := ethAddrToIoAddr(addr.String())
	if err != nil {
		return nil, err
	}
	bnParam := in.Get("params.1")
	bn, err := parseBlockNumberOrHash(&bnParam)
	if err != nil {
		return nil, err
	}
	height, _, err := svr.blockNumberOrHashToHeight(bn)
	if err != nil {
		return nil, err
	}
	balance, err := svr.coreService.BalanceAt(context.Background(), ioAddr, height)
	if err != nil {
		return nil, err
	}
	return intStrToHex(balance)
}

// getTransactionCount returns the nonce for the given address
func (svr *web3Handler) getTransactionCount(in *gjson.Result) (interface{}, error) {
	addr := in.Get("params.0")
	if !addr.Exists() {
		return nil, errInvalidFormat
	}
	var bn = rpc.LatestBlockNumber
	if bnParam := in.Get("params.1"); bnParam.Exists() {
		if err := bn.UnmarshalJSON([]byte(bnParam.String())); err != nil {
			return nil, errors.Wrapf(err, "failed to unmarshal height %s", bnParam.String())
		}
	}
	ioAddr, err := ethAddrToIoAddr(addr.String())
	if err != nil {
		return nil, err
	}
	height, explicit, err := svr.blockNumberOrHashToHeight(rpc.BlockNumberOrHashWithNumber(bn))
	if err != nil {
		return nil, err
	}
	if bn == rpc.PendingBlockNumber {
		nonce, err := svr.coreService.PendingNonce(ioAddr)
		if err != nil {
			return nil, err
		}
		return uint64ToHex(nonce), nil
	}
	if !explicit {
		nonce, err := svr.coreService.ConfirmedNonce(context.Background(), ioAddr)
		if err != nil {
			return nil, err
		}
		return uint64ToHex(nonce), nil
	}
	pendingNonce, err := svr.coreService.PendingNonceAt(context.Background(), ioAddr, height)
	if err != nil {
		return nil, err
	}
	return uint64ToHex(pendingNonce), nil
}

func (svr *web3Handler) call(ctx context.Context, in *gjson.Result) (interface{}, error) {
	callMsg, err := parseCallObject(in)
	if err != nil {
		return nil, err
	}
	var (
		to   = callMsg.To
		data = callMsg.Data
	)
	height, archive, err := svr.blockNumberOrHashToHeight(callMsg.BlockNumberOrHash)
	if err != nil {
		return nil, err
	}
	heightStr := ""
	if height > 0 {
		heightStr = strconv.FormatUint(height, 10)
	}
	if to == _metamaskBalanceContractAddr {
		return nil, nil
	}
	if to == address.StakingProtocolAddr {
		sctx, err := stakingabi.BuildReadStateRequest(data)
		if err != nil {
			return nil, err
		}
		states, err := svr.coreService.ReadState("staking", heightStr, sctx.Parameters().MethodName, sctx.Parameters().Arguments)
		if err != nil {
			return nil, err
		}
		ret, err := sctx.EncodeToEth(states)
		if err != nil {
			return nil, err
		}
		return "0x" + ret, nil
	}
	if to == address.RewardingProtocol {
		sctx, err := rewardingabi.BuildReadStateRequest(data)
		if err != nil {
			return nil, err
		}
		states, err := svr.coreService.ReadState("rewarding", heightStr, sctx.Parameters().MethodName, sctx.Parameters().Arguments)
		if err != nil {
			return nil, err
		}
		ret, err := sctx.EncodeToEth(states)
		if err != nil {
			return nil, err
		}
		return "0x" + ret, nil
	}
	if to == address.PollProtocol {
		sctx, err := pollingabi.BuildReadStateRequest(data)
		if err != nil {
			return nil, err
		}
		states, err := svr.coreService.ReadState("poll", "", sctx.Parameters().MethodName, sctx.Parameters().Arguments)
		if err != nil {
			return nil, err
		}
		ret, err := sctx.EncodeToEth(states)
		if err != nil {
			return nil, err
		}
		return "0x" + ret, nil
	}
	if to == address.RollDPoSProtocol {
		sctx, err := rolldposabi.BuildReadStateRequest(data)
		if err != nil {
			return nil, err
		}
		states, err := svr.coreService.ReadState("rolldpos", "", sctx.Parameters().MethodName, sctx.Parameters().Arguments)
		if err != nil {
			return nil, err
		}
		ret, err := sctx.EncodeToEth(states)
		if err != nil {
			return nil, err
		}
		return "0x" + ret, nil
	}
	var (
		elp = (&action.EnvelopeBuilder{}).SetAction(action.NewExecution(to, callMsg.Value, data)).
			SetGasLimit(callMsg.Gas).Build()
		ret     string
		receipt *iotextypes.Receipt
	)
	if !archive {
		ret, receipt, err = svr.coreService.ReadContract(ctx, callMsg.From, elp)
	} else {
		ret, receipt, err = svr.coreService.WithHeight(height).ReadContract(ctx, callMsg.From, elp)
	}
	if err != nil {
		return nil, err
	}
	if receipt != nil && receipt.Status == uint64(iotextypes.ReceiptStatus_ErrExecutionReverted) {
		if len(receipt.GetExecutionRevertMsg()) == 0 {
			return "0x" + ret, status.Error(codes.InvalidArgument, "execution reverted")
		}
		return "0x" + ret, status.Error(codes.InvalidArgument, "execution reverted: "+receipt.GetExecutionRevertMsg())
	}
	return "0x" + ret, nil
}

func (svr *web3Handler) estimateGas(ctx context.Context, in *gjson.Result) (interface{}, error) {
	callMsg, err := parseCallObject(in)
	if err != nil {
		return nil, err
	}
	tx, err := callMsg.toUnsignedTx(svr.coreService.EVMNetworkID())
	if err != nil {
		return nil, err
	}
	elp, err := svr.ethTxToEnvelope(tx)
	if err != nil {
		return nil, err
	}

	var (
		estimatedGas uint64
		retval       []byte
		from         = callMsg.From
	)
	height, _, err := svr.blockNumberOrHashToHeight(callMsg.BlockNumberOrHash)
	if err != nil {
		return nil, err
	}

	switch act := elp.Action().(type) {
	case *action.Execution:
		estimatedGas, retval, err = svr.coreService.EstimateExecutionGasConsumptionAt(ctx, elp, from, height)
	case *action.MigrateStake:
		estimatedGas, retval, err = svr.coreService.EstimateMigrateStakeGasConsumptionAt(ctx, act, from, height)
	default:
		estimatedGas, err = svr.coreService.EstimateGasForNonExecution(act)
	}
	if err != nil {
		return "0x" + hex.EncodeToString(retval), err
	}
	// 21000 is the floor eth clients expect for a call that reaches the EVM. A
	// native protocol action never does: it is charged its own intrinsic gas,
	// which for most staking and rewarding actions is below 21000. Applying the
	// floor there reports a number the receipt will never match -- 21000
	// estimated against 10000 actually consumed for setVoterRewardDestination,
	// measured on TestNet -- and wallets read that gap as a failed interaction
	// even though the action succeeded and its view returned the new value.
	if estimatedGas < 21000 && !isNativeProtocolTx(tx) {
		estimatedGas = 21000
	}
	return uint64ToHex(estimatedGas), nil
}

type sendBundleReqest struct {
	txs    []string
	height uint64
	id     string
}

func parseBundleRequest(in *gjson.Result) (*sendBundleReqest, error) {
	var (
		height uint64
		txs    []string
		err    error
		id     string
	)
	txsRaw, blockNumRaw := in.Get("params.0.txs"), in.Get("params.0.blockNumber")

	// Check if both required parameters exist
	if !txsRaw.Exists() || !blockNumRaw.Exists() {
		return nil, errors.Wrapf(errInvalidFormat, "missing required parameters: txs=%s, blockNumber=%s",
			txsRaw.String(), blockNumRaw.String())
	}

	// Parse block number
	if height, err = hexStringToNumber(blockNumRaw.String()); err != nil {
		return nil, errors.Wrap(err, "failed to parse block number")
	}

	// Parse transactions array
	if !txsRaw.IsArray() {
		return nil, errors.Wrapf(errInvalidFormat, "txs parameter must be an array")
	}

	// bounded before the array is expanded; sendBundle rejects an empty bundle
	txsArr, ok := boundedGJSONArray(txsRaw, action.MaxBundleActions)
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "bundle must contain between 1 and %d transactions", action.MaxBundleActions)
	}
	txs = make([]string, 0, len(txsArr))
	for i, txRaw := range txsArr {
		if !txRaw.Exists() || txRaw.String() == "" {
			return nil, errors.Wrapf(errInvalidFormat, "empty transaction at index %d", i)
		}
		txs = append(txs, txRaw.String())
	}

	if uid := in.Get("params.0.replacementUuid"); uid.Exists() && uid.String() != "" {
		id = uid.String()
	}
	if len(id) > 64 {
		return nil, status.Error(codes.InvalidArgument, "replacementUuid exceeds 64 bytes")
	}
	return &sendBundleReqest{
		txs:    txs,
		height: height,
		id:     strings.Clone(id),
	}, nil
}

func (svr *web3Handler) sendBundle(ctx context.Context, in *gjson.Result) (interface{}, error) {
	req, err := parseBundleRequest(in)
	if err != nil {
		return nil, err
	}
	if len(req.txs) == 0 || len(req.txs) > action.MaxBundleActions {
		return nil, status.Errorf(codes.InvalidArgument, "bundle must contain between 1 and %d transactions", action.MaxBundleActions)
	}
	bundle := iotextypes.Bundle{
		TargetBlockNumber: req.height,
	}
	for _, txRaw := range req.txs {
		act, err := svr.decodeEthTx(txRaw)
		if err != nil {
			return nil, err
		}
		bundle.Actions = append(bundle.Actions, act)
	}
	addr, _ := address.FromString(address.ZeroAddress)
	h, err := svr.coreService.SendBundle(ctx, &bundle, addr, req.id)
	if err != nil {
		return nil, err
	}
	return &sendBundleResult{
		BundleHash: h,
	}, nil
}

func (svr *web3Handler) decodeEthTx(hexedRaw string) (*iotextypes.Action, error) {
	var (
		cs       = svr.coreService
		tx       *types.Transaction
		encoding iotextypes.Encoding
		sig      []byte
		pubkey   crypto.PublicKey
		err      error
		req      *iotextypes.Action
	)
	if rawBytes, hexErr := hex.DecodeString(util.Remove0xPrefix(hexedRaw)); hexErr == nil && len(rawBytes) > 0 && rawBytes[0] == action.PQTxType {
		g := cs.Genesis()
		if !g.IsToBeEnabled(cs.TipHeight() + 1) {
			return nil, action.ErrPQTxDisabled
		}
		pqTx, err := action.DecodePQTx(rawBytes)
		if err != nil {
			return nil, err
		}
		if pqTx.ChainID != uint64(cs.EVMNetworkID()) {
			return nil, errors.Wrapf(errInvalidEvmChainID, "expect chainID = %d, got %d", cs.EVMNetworkID(), pqTx.ChainID)
		}
		if err := pqTx.VerifyStateless(uint64(cs.EVMNetworkID())); err != nil {
			return nil, err
		}
		return &iotextypes.Action{
			Core: &iotextypes.ActionCore{
				ChainID: cs.ChainID(),
				Action: &iotextypes.ActionCore_TxContainer{
					TxContainer: &iotextypes.TxContainer{Raw: rawBytes},
				},
			},
			Encoding: iotextypes.Encoding_TX_CONTAINER,
		}, nil
	}
	tx, err = action.DecodeEtherTx(hexedRaw)
	if err != nil {
		return nil, err
	}
	if tx.Protected() && tx.ChainId().Uint64() != uint64(cs.EVMNetworkID()) {
		return nil, errors.Wrapf(errInvalidEvmChainID, "expect chainID = %d, got %d", cs.EVMNetworkID(), tx.ChainId().Uint64())
	}
	encoding, sig, pubkey, err = action.ExtractTypeSigPubkey(tx)
	if err != nil {
		return nil, err
	}
	if g := cs.Genesis(); g.IsVanuatu(cs.TipHeight()) {
		elp, err := action.StakingRewardingTxToEnvelope(svr.coreService.ChainID(), tx)
		if err != nil {
			return nil, err
		}
		if elp != nil {
			req = &iotextypes.Action{
				Core:         elp.Proto(),
				SenderPubKey: pubkey.Bytes(),
				Signature:    sig,
				Encoding:     encoding,
			}
		} else {
			// tx is not staking or rewarding
			actCore, err := action.EthRawToContainer(svr.coreService.ChainID(), hexedRaw)
			if err != nil {
				return nil, err
			}
			req = &iotextypes.Action{
				Core:         actCore,
				SenderPubKey: pubkey.Bytes(),
				Signature:    sig,
				Encoding:     iotextypes.Encoding_TX_CONTAINER,
			}
		}
	} else {
		elp, err := svr.ethTxToEnvelope(tx)
		if err != nil {
			return nil, err
		}
		req = &iotextypes.Action{
			Core:         elp.Proto(),
			SenderPubKey: pubkey.Bytes(),
			Signature:    sig,
			Encoding:     encoding,
		}
	}
	return req, nil
}

func (svr *web3Handler) sendRawTransaction(ctx context.Context, in *gjson.Result) (interface{}, error) {
	dataStr := in.Get("params.0")
	if !dataStr.Exists() {
		return nil, errInvalidFormat
	}
	var (
		cs = svr.coreService
	)
	req, err := svr.decodeEthTx(dataStr.String())
	if err != nil {
		return nil, err
	}
	actionHash, err := cs.SendAction(ctx, req)
	if err != nil {
		return nil, err
	}
	return "0x" + actionHash, nil
}

func (svr *web3Handler) getCode(in *gjson.Result) (interface{}, error) {
	addr := in.Get("params.0")
	if !addr.Exists() {
		return nil, errInvalidFormat
	}
	ioAddr, err := ethAddrToIoAddr(addr.String())
	if err != nil {
		return nil, err
	}
	bnParam := in.Get("params.1")
	bn, err := parseBlockNumberOrHash(&bnParam)
	if err != nil {
		return nil, err
	}
	height, _, err := svr.blockNumberOrHashToHeight(bn)
	if err != nil {
		return nil, err
	}
	code, err := svr.coreService.CodeAt(context.Background(), ioAddr, height)
	if err != nil {
		return nil, err
	}
	return "0x" + hex.EncodeToString(code), nil
}

func (svr *web3Handler) getNodeInfo() (interface{}, error) {
	packageVersion, _, _, goVersion, _ := svr.coreService.ServerMeta()
	return packageVersion + "/" + goVersion, nil
}

func (svr *web3Handler) getNetworkID() (interface{}, error) {
	return strconv.Itoa(int(svr.coreService.EVMNetworkID())), nil
}

func (svr *web3Handler) getPeerCount() (interface{}, error) {
	return "0x64", nil
}

func (svr *web3Handler) isListening() (interface{}, error) {
	return true, nil
}

func (svr *web3Handler) getProtocolVersion() (interface{}, error) {
	return "64", nil
}

func (svr *web3Handler) isSyncing() (interface{}, error) {
	start, curr, highest := svr.coreService.SyncingProgress()
	if curr >= highest {
		return false, nil
	}
	return &getSyncingResult{
		StartingBlock: uint64ToHex(start),
		CurrentBlock:  uint64ToHex(curr),
		HighestBlock:  uint64ToHex(highest),
	}, nil
}

func (svr *web3Handler) isMining() (interface{}, error) {
	return false, nil
}

func (svr *web3Handler) getHashrate() (interface{}, error) {
	return "0x500000", nil
}

func (svr *web3Handler) getBlockTransactionCountByHash(in *gjson.Result) (interface{}, error) {
	txHash := in.Get("params.0")
	if !txHash.Exists() {
		return nil, errInvalidFormat
	}
	blk, err := svr.coreService.BlockByHash(util.Remove0xPrefix(txHash.String()))
	if err != nil {
		return nil, errors.Wrap(err, "the block is not found")
	}
	return uint64ToHex(uint64(len(blk.Block.Actions))), nil
}

func (svr *web3Handler) getBlockByHash(in *gjson.Result) (interface{}, error) {
	blkHash, isDetailed := in.Get("params.0"), in.Get("params.1")
	if !blkHash.Exists() || !isDetailed.Exists() {
		return nil, errInvalidFormat
	}
	blk, err := svr.coreService.BlockByHash(util.Remove0xPrefix(blkHash.String()))
	if err != nil {
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return svr.getBlockWithTransactions(blk.Block, blk.Receipts, isDetailed.Bool())
}

func (svr *web3Handler) getTransactionByHash(in *gjson.Result) (interface{}, error) {
	txHash := in.Get("params.0")
	if !txHash.Exists() {
		return nil, errInvalidFormat
	}
	actHash, err := hash.HexStringToHash256(util.Remove0xPrefix(txHash.String()))
	if err != nil {
		return nil, err
	}

	selp, blk, _, err := svr.coreService.ActionByActionHash(actHash)
	if err == nil {
		receipt, err := svr.coreService.ReceiptByActionHash(actHash)
		if err == nil {
			return svr.assembleConfirmedTransaction(blk.HashBlock(), selp, receipt)
		}
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	if errors.Cause(err) == ErrNotFound {
		selp, err = svr.coreService.PendingActionByActionHash(actHash)
		if err == nil {
			return svr.assemblePendingTransaction(selp)
		}
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return nil, err
}

func (svr *web3Handler) getLogs(filter *filterObject) (interface{}, error) {
	return svr.getLogsWithContext(context.Background(), filter)
}

func (svr *web3Handler) getLogsWithContext(ctx context.Context, filter *filterObject) (interface{}, error) {
	if filter.BlockHash != "" {
		// parseLogRequest has rejected blockHash combined with fromBlock/toBlock
		return svr.getLogsInBlock(filter.BlockHash, filter.Address, filter.Topics)
	}
	from, to, err := svr.parseBlockRange(filter.FromBlock, filter.ToBlock)
	if err != nil {
		return nil, err
	}
	return svr.getLogsWithFilter(ctx, from, to, filter.Address, filter.Topics)
}

// TODO: improve the performance of this function
func (svr *web3Handler) getTransactionReceipt(in *gjson.Result) (interface{}, error) {
	// parse action hash from request
	actHashStr := in.Get("params.0")
	if !actHashStr.Exists() {
		return nil, errInvalidFormat
	}
	actHash, err := hash.HexStringToHash256(util.Remove0xPrefix(actHashStr.String()))
	if err != nil {
		return nil, errors.Wrapf(errUnkownType, "actHash: %s", actHashStr.String())
	}

	// acquire action receipt by action hash
	selp, blk, _, err := svr.coreService.ActionByActionHash(actHash)
	if err != nil {
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	var txType uint
	if selp.PQTx() != nil {
		txType = uint(action.PQTxType)
	} else {
		tx, err := selp.ToEthTx()
		if err != nil {
			return nil, err
		}
		txType = uint(tx.Type())
	}
	receipt, err := svr.coreService.ReceiptByActionHash(actHash)
	if err != nil {
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	to, contractAddr, err := getRecipientAndContractAddrFromAction(selp, receipt)
	if err != nil {
		return nil, err
	}

	_, tlogs, err := svr.coreService.TransactionLogByBlockHeight(blk.Height())
	if err != nil {
		return nil, err
	}
	txLogMap := make(map[hash.Hash256][]*action.TransactionLog)
	for _, tlog := range tlogs.GetLogs() {
		logs := make([]*action.TransactionLog, 0, len(tlog.Transactions))
		for _, tx := range tlog.Transactions {
			amount, ok := big.NewInt(0).SetString(tx.Amount, 10)
			if !ok {
				return nil, errors.Wrapf(errUnkownType, "failed to convert amount %s to big.Int", tx.Amount)
			}
			logs = append(logs, &action.TransactionLog{
				Type:      tx.Type,
				Amount:    amount,
				Sender:    tx.Sender,
				Recipient: tx.Recipient,
			})
		}
		txLogMap[hash.Hash256(tlog.ActionHash)] = logs
	}

	blkWithReceipt, err := svr.coreService.BlockByHeight(blk.Height())
	if err != nil {
		return nil, errors.Wrapf(errInvalidBlock, "failed to get block by height %d", blk.Height())
	}
	var logIndex uint32
	for _, r := range blkWithReceipt.Receipts {
		logIndex += uint32(len(r.Logs()))
		if r.TxIndex < receipt.TxIndex {
			logIndex += uint32(len(txLogMap[r.ActionHash]))
		}
	}
	transferLogs, err := receipt.TransferLogs(account.ProtocolAddr().String(), logIndex)
	if err != nil {
		return nil, err
	}

	// acquire logsBloom from blockMeta
	var logsBloomStr string
	if logsBloom := blk.LogsBloomfilter(); logsBloom != nil {
		logsBloomStr = hex.EncodeToString(logsBloom.Bytes())
	}
	return &getReceiptResult{
		blockHash:       blk.HashBlock(),
		from:            selp.SenderAddress(),
		to:              to,
		contractAddress: contractAddr,
		logsBloom:       logsBloomStr,
		receipt:         receipt,
		txType:          txType,
		transferEvents:  transferLogs,
	}, nil

}

func (svr *web3Handler) getBlockReceipts(in *gjson.Result) (interface{}, error) {
	// parse block parameter from request
	blkParam := in.Get("params.0")
	if !blkParam.Exists() {
		return nil, errInvalidFormat
	}
	bn, err := parseBlockNumberOrHash(&blkParam)
	if err != nil {
		return nil, err
	}
	height, explicit, err := svr.blockNumberOrHashToHeight(bn)
	if err != nil {
		return nil, err
	}

	if !explicit {
		height = svr.coreService.TipHeight()
	}

	blk, err := svr.coreService.BlockByHeight(height)
	if err != nil {
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}

	// Build receipt array for all transactions in the block
	receipts := make([]*getReceiptResult, 0, len(blk.Block.Actions))
	blockHash := blk.Block.HashBlock()

	// Get logs bloom filter
	var logsBloomStr string
	if logsBloom := blk.Block.LogsBloomfilter(); logsBloom != nil {
		logsBloomStr = hex.EncodeToString(logsBloom.Bytes())
	}

	// A block whose stored receipts do not line up with its actions cannot be
	// answered correctly; report it instead of indexing past the receipts or
	// returning a list that silently misses some of them.
	if len(blk.Receipts) != len(blk.Block.Actions) {
		return nil, errors.Wrapf(errInvalidBlock, "block %d has %d receipts for %d actions", height, len(blk.Receipts), len(blk.Block.Actions))
	}

	// Process each transaction in the block
	for i, selp := range blk.Block.Actions {
		receipt := blk.Receipts[i]

		var txType uint
		if selp.PQTx() != nil {
			txType = uint(action.PQTxType)
		} else {
			// Convert action to ethereum transaction to get type
			tx, err := selp.ToEthTx()
			if err != nil {
				if errors.Is(err, errUnsupportedAction) || errors.Is(err, action.ErrInvalidAct) {
					txHash, _ := selp.Hash()
					log.Logger("api").Debug("getBlockReceipts: unsupported action type",
						zap.String("action", fmt.Sprintf("%T", selp.Action())),
						log.Hex("actionHash", txHash[:]),
						zap.Int("index", i))
					continue // Skip unsupported actions
				}
				return nil, err
			}
			txType = uint(tx.Type())
		}

		// Get recipient and contract address
		to, contractAddr, err := getRecipientAndContractAddrFromAction(selp, receipt)
		if err != nil {
			return nil, err
		}

		// Create receipt result
		receiptResult := &getReceiptResult{
			blockHash:       blockHash,
			from:            selp.SenderAddress(),
			to:              to,
			contractAddress: contractAddr,
			logsBloom:       logsBloomStr,
			receipt:         receipt,
			txType:          txType,
		}

		receipts = append(receipts, receiptResult)
	}

	return receipts, nil
}

func (svr *web3Handler) getBlockTransactionCountByNumber(in *gjson.Result) (interface{}, error) {
	blkNum := in.Get("params.0")
	if !blkNum.Exists() {
		return nil, errInvalidFormat
	}
	num, err := svr.parseBlockNumber(blkNum.String())
	if err != nil {
		return nil, err
	}
	blk, err := svr.coreService.BlockByHeight(num)
	if err != nil {
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return uint64ToHex(uint64(len(blk.Block.Actions))), nil
}

func (svr *web3Handler) getTransactionByBlockHashAndIndex(in *gjson.Result) (interface{}, error) {
	blkHashStr, idxStr := in.Get("params.0"), in.Get("params.1")
	if !blkHashStr.Exists() || !idxStr.Exists() {
		return nil, errInvalidFormat
	}
	idx, err := hexStringToNumber(idxStr.String())
	if err != nil {
		return nil, err
	}
	blkHashHex := util.Remove0xPrefix(blkHashStr.String())
	blk, err := svr.coreService.BlockByHash(blkHashHex)
	if err != nil {
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	if blk == nil || blk.Block == nil || idx >= uint64(len(blk.Receipts)) || idx >= uint64(len(blk.Block.Actions)) {
		return nil, nil
	}
	blkHash, err := hash.HexStringToHash256(blkHashHex)
	if err != nil {
		return nil, err
	}
	return svr.assembleConfirmedTransaction(blkHash, blk.Block.Actions[idx], blk.Receipts[idx])
}

func (svr *web3Handler) getTransactionByBlockNumberAndIndex(in *gjson.Result) (interface{}, error) {
	blkNum, idxStr := in.Get("params.0"), in.Get("params.1")
	if !blkNum.Exists() || !idxStr.Exists() {
		return nil, errInvalidFormat
	}
	num, err := svr.parseBlockNumber(blkNum.String())
	if err != nil {
		return nil, err
	}
	idx, err := hexStringToNumber(idxStr.String())
	if err != nil {
		return nil, err
	}
	blk, err := svr.coreService.BlockByHeight(num)
	if err != nil {
		if errors.Cause(err) == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	if blk == nil || blk.Block == nil || idx >= uint64(len(blk.Receipts)) || idx >= uint64(len(blk.Block.Actions)) {
		return nil, nil
	}
	return svr.assembleConfirmedTransaction(blk.Block.HashBlock(), blk.Block.Actions[idx], blk.Receipts[idx])
}

func (svr *web3Handler) getStorageAt(in *gjson.Result) (interface{}, error) {
	ethAddr, storagePos := in.Get("params.0"), in.Get("params.1")
	if !ethAddr.Exists() || !storagePos.Exists() {
		return nil, errInvalidFormat
	}
	bnParam := in.Get("params.2")
	bn, err := parseBlockNumberOrHash(&bnParam)
	if err != nil {
		return nil, err
	}
	height, _, err := svr.blockNumberOrHashToHeight(bn)
	if err != nil {
		return nil, err
	}
	contractAddr, err := address.FromHex(ethAddr.String())
	if err != nil {
		return nil, err
	}
	pos, err := hexToBytes(storagePos.String())
	if err != nil {
		return nil, err
	}
	val, err := svr.coreService.ReadContractStorageAt(context.Background(), contractAddr, pos, height)
	if err != nil {
		return nil, err
	}
	return "0x" + hex.EncodeToString(val), nil
}

func (svr *web3Handler) newFilter(filter *filterObject) (interface{}, error) {
	//check the validity of filter before caching
	if filter == nil {
		return nil, errNullPointer
	}
	from, err := svr.parseBlockNumber(filter.FromBlock)
	if err != nil {
		return nil, errors.Wrapf(errUnkownType, "from: %s", filter.FromBlock)
	}
	if _, err := svr.parseBlockNumber(filter.ToBlock); err != nil {
		return nil, errors.Wrapf(errUnkownType, "to: %s", filter.ToBlock)
	}
	for _, ethAddr := range filter.Address {
		if _, err := ethAddrToIoAddr(ethAddr); err != nil {
			return nil, err
		}
	}
	for _, tp := range filter.Topics {
		for _, str := range tp {
			if _, err := hexToBytes(str); err != nil {
				return nil, err
			}
		}
	}

	// cache filter and return a random filter id
	switch filter.FromBlock {
	case "", _latestBlockNumber, _pendingBlockNumber, _safeBlockNumber, _finalizedBlockNumber:
		filter.FromBlock = uint64ToHex(from)
	}
	filter.FilterType = "log"
	objInByte, _ := json.Marshal(*filter)
	// backstop for the per-field limits in parseLogRequest: the filter is
	// kept in the filter cache
	if len(objInByte) > _maxFilterJSONSize {
		return nil, status.Errorf(codes.InvalidArgument, "filter too large: %d bytes, at most %d", len(objInByte), _maxFilterJSONSize)
	}
	return svr.installFilter(objInByte)
}

func (svr *web3Handler) newBlockFilter() (interface{}, error) {
	filterObj := filterObject{
		FilterType: "block",
		LogHeight:  svr.coreService.TipHeight(),
	}
	objInByte, _ := json.Marshal(filterObj)
	return svr.installFilter(objInByte)
}

// installFilter stores the filter under a newly generated random id, so that
// every installed filter has its own id and cursor
func (svr *web3Handler) installFilter(objInByte []byte) (interface{}, error) {
	filterID, err := newFilterID()
	if err != nil {
		return nil, err
	}
	if err := svr.cache.Set(filterID, objInByte); err != nil {
		return nil, err
	}
	return "0x" + filterID, nil
}

func newFilterID() (string, error) {
	var id [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", errors.Wrap(err, "failed to generate filter id")
	}
	return hex.EncodeToString(id[:]), nil
}

func (svr *web3Handler) uninstallFilter(in *gjson.Result) (interface{}, error) {
	id := in.Get("params.0")
	if !id.Exists() {
		return nil, errInvalidFormat
	}
	filterID := util.Remove0xPrefix(id.String())
	defer lockFilter(filterID)()
	return svr.cache.Del(filterID), nil
}

func (svr *web3Handler) getFilterChanges(ctx context.Context, in *gjson.Result) (interface{}, error) {
	id := in.Get("params.0")
	if !id.Exists() {
		return nil, errInvalidFormat
	}
	filterID := util.Remove0xPrefix(id.String())
	defer lockFilter(filterID)()
	filterObj, err := loadFilterFromCache(svr.cache, filterID)
	if err != nil {
		return nil, err
	}
	var (
		ret          interface{}
		newLogHeight uint64
		tipHeight    = svr.coreService.TipHeight()
	)
	switch filterObj.FilterType {
	case "log":
		if filterObj.BlockHash != "" {
			// the filter selects a single existing block, so its logs are
			// returned on the first poll only; LogHeight is 0 until then
			if filterObj.LogHeight != 0 {
				return []*getLogsResult{}, nil
			}
			logs, err := svr.getLogsInBlock(filterObj.BlockHash, filterObj.Address, filterObj.Topics)
			if err != nil {
				return nil, err
			}
			ret, newLogHeight = logs, tipHeight+1
			break
		}
		if filterObj.LogHeight > tipHeight {
			return []*getLogsResult{}, nil
		}
		from, to, hasNewLogs, err := svr.getLogQueryRange(filterObj.FromBlock, filterObj.ToBlock, filterObj.LogHeight)
		if err != nil {
			return nil, err
		}
		if !hasNewLogs {
			return []*getLogsResult{}, nil
		}
		to = min(to, tipHeight)
		logs, err := svr.getLogsWithFilter(ctx, from, to, filterObj.Address, filterObj.Topics)
		if err != nil {
			return nil, err
		}
		ret, newLogHeight = logs, to+1
	case "block":
		if filterObj.LogHeight > tipHeight {
			return []string{}, nil
		}
		queryCount := min(tipHeight-filterObj.LogHeight+1, svr.coreService.RangeQueryLimit())
		hashArr := make([]string, 0)
		for offset := uint64(0); offset < queryCount; offset++ {
			blkHash, err := svr.coreService.BlockHashByBlockHeight(filterObj.LogHeight + offset)
			if err != nil {
				return nil, err
			}
			hashArr = append(hashArr, "0x"+hex.EncodeToString(blkHash[:]))
		}
		ret, newLogHeight = hashArr, filterObj.LogHeight+queryCount
	default:
		return nil, errors.Wrapf(errUnkownType, "filterType: %s", filterObj.FilterType)
	}

	// update the logHeight of filter cache
	filterObj.LogHeight = newLogHeight
	objInByte, _ := json.Marshal(filterObj)
	if err = svr.cache.Set(filterID, objInByte); err != nil {
		return nil, err
	}
	return ret, nil
}

func (svr *web3Handler) getFilterLogs(ctx context.Context, in *gjson.Result) (interface{}, error) {
	id := in.Get("params.0")
	if !id.Exists() {
		return nil, errInvalidFormat
	}
	filterID := util.Remove0xPrefix(id.String())
	defer lockFilter(filterID)()
	filterObj, err := loadFilterFromCache(svr.cache, filterID)
	if err != nil {
		return nil, err
	}
	if filterObj.FilterType != "log" {
		return nil, errInvalidFilterID
	}
	return svr.getLogsWithContext(ctx, &filterObj)
}

func (svr *web3Handler) subscribe(ctx *StreamContext, in *gjson.Result, writer apitypes.Web3ResponseWriter) (interface{}, error) {
	subscription := in.Get("params.0")
	if !subscription.Exists() {
		return nil, errInvalidFormat
	}
	if ctx.ListenerCount() >= _maxSubscriptionsPerConnection {
		return nil, errTooManySubs
	}
	switch subscription.String() {
	case "newHeads":
		return svr.streamBlocks(ctx, writer)
	case "logs":
		filter, err := parseLogRequest(in.Get("params.1"))
		if err != nil {
			return nil, err
		}
		return svr.streamLogs(ctx, filter, writer)
	default:
		return nil, errInvalidFormat
	}
}

func (svr *web3Handler) streamBlocks(ctx *StreamContext, writer apitypes.Web3ResponseWriter) (interface{}, error) {
	chainListener := svr.coreService.ChainListener()
	listener := newWeb3BlockListener(writer.Write)
	streamID, err := chainListener.AddResponder(listener)
	if err != nil {
		listener.Exit()
		return nil, err
	}
	ctx.addListener(streamID, listener.sender.closed, func() {
		_, _ = chainListener.RemoveResponder(streamID)
	})
	return streamID, nil
}

func (svr *web3Handler) streamLogs(ctx *StreamContext, filterObj *filterObject, writer apitypes.Web3ResponseWriter) (interface{}, error) {
	filter, err := newLogFilterFrom(filterObj.Address, filterObj.Topics)
	if err != nil {
		return nil, err
	}
	chainListener := svr.coreService.ChainListener()
	listener := newWeb3LogListener(filter, writer.Write)
	streamID, err := chainListener.AddResponder(listener)
	if err != nil {
		listener.Exit()
		return nil, err
	}
	ctx.addListener(streamID, listener.sender.closed, func() {
		_, _ = chainListener.RemoveResponder(streamID)
	})
	return streamID, nil
}

func (svr *web3Handler) unsubscribe(sc *StreamContext, in *gjson.Result) (interface{}, error) {
	id := in.Get("params.0")
	if !id.Exists() {
		return nil, errInvalidFormat
	}
	// Only the connection that subscribed may cancel the subscription; to any
	// other, it does not exist.
	if !sc.HasListener(id.String()) {
		return false, errListenerNotFound
	}
	chainListener := svr.coreService.ChainListener()
	return chainListener.RemoveResponder(id.String())
}

func (svr *web3Handler) getBlobSidecars(in *gjson.Result) (interface{}, error) {
	blkNum := in.Get("params.0")
	if !blkNum.Exists() {
		return nil, errInvalidFormat
	}
	num, err := svr.parseBlockNumber(blkNum.String())
	if err != nil {
		return nil, err
	}
	res, err := svr.coreService.BlobSidecarsByHeight(num)
	switch errors.Cause(err) {
	case nil:
		return res, nil
	case ErrNotFound:
		return nil, nil
	default:
		return nil, err
	}
}

func (svr *web3Handler) traceTransaction(ctx context.Context, in *gjson.Result) (interface{}, error) {
	actHash, options := in.Get("params.0"), in.Get("params.1")
	if !actHash.Exists() {
		return nil, errInvalidFormat
	}
	cfg := parseTracerConfig(&options)
	_, _, tracer, err := svr.coreService.TraceTransaction(ctx, actHash.String(), cfg)
	if err != nil {
		return nil, err
	}
	return tracer.(*tracers.Tracer).GetResult()
}

func (svr *web3Handler) traceCall(ctx context.Context, in *gjson.Result) (interface{}, error) {
	var (
		err     error
		callMsg *callMsg
	)
	options := in.Get("params.2")
	callMsg, err = parseCallObject(in)
	if err != nil {
		return nil, err
	}
	tracerCfg := parseTracerConfig(&options)
	height, _, err := svr.blockNumberOrHashToHeight(callMsg.BlockNumberOrHash)
	if err != nil {
		return nil, err
	}

	_, _, tracer, err := svr.coreService.TraceCall(ctx, callMsg.From, height, callMsg.To, 0, callMsg.Value, callMsg.Gas, callMsg.Data, tracerCfg)
	if err != nil {
		return nil, err
	}
	return tracer.(*tracers.Tracer).GetResult()
}

func (svr *web3Handler) traceBlockByNumber(ctx context.Context, in *gjson.Result) (any, error) {
	blkParam, tracerParam := in.Get("params.0"), in.Get("params.1")
	blkNum, err := parseBlockNumberOrHash(&blkParam)
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse block number")
	}
	height, explicit, err := svr.blockNumberOrHashToHeight(blkNum)
	if err != nil {
		return nil, err
	}
	if !explicit {
		height = svr.coreService.TipHeight()
	}
	tracer := parseTracerConfig(&tracerParam)
	_, _, results, err := svr.coreService.TraceBlockByNumber(ctx, height, tracer)
	return results, err
}

func (svr *web3Handler) traceBlockByHash(ctx context.Context, in *gjson.Result) (any, error) {
	blkParam, tracerParam := in.Get("params.0"), in.Get("params.1")
	tracer := parseTracerConfig(&tracerParam)
	_, _, results, err := svr.coreService.TraceBlockByHash(ctx, blkParam.String(), tracer)
	return results, err
}

func (svr *web3Handler) unimplemented() (interface{}, error) {
	return nil, errNotImplemented
}
