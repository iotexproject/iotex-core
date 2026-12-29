package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/go-redis/redis/v8"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/cache/ttl"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/go-pkgs/util"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	logfilter "github.com/iotexproject/iotex-core/v2/api/logfilter"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/util/addrutil"
)

func hexStringToNumber(hexStr string) (uint64, error) {
	return strconv.ParseUint(util.Remove0xPrefix(hexStr), 16, 64)
}

// hexOrDecimalToNumber parses a JSON-RPC integer that callers may send either as
// a 0x-prefixed hex quantity ("0xa") or as a bare decimal ("10"). It follows
// go-ethereum's math.HexOrDecimal64 semantics: only the 0x prefix selects hex, so
// a bare "10" keeps meaning ten and is never reinterpreted as sixteen.
func hexOrDecimalToNumber(str string) (uint64, error) {
	// math.ParseUint64 maps "" to 0; reject it so a missing value stays an error.
	if str == "" {
		return 0, errors.Wrapf(errUnkownType, "number: %s", str)
	}
	num, ok := math.ParseUint64(str)
	if !ok {
		return 0, errors.Wrapf(errUnkownType, "number: %s", str)
	}
	return num, nil
}

func ethAddrToIoAddr(ethAddr string) (address.Address, error) {
	if ok := common.IsHexAddress(ethAddr); !ok {
		return nil, errors.Wrapf(errUnkownType, "ethAddr: %s", ethAddr)
	}
	return address.FromHex(ethAddr)
}

func ioAddrToEthAddr(ioAddr string) (string, error) {
	if len(ioAddr) == 0 {
		return "0x0000000000000000000000000000000000000000", nil
	}
	addr, err := addrutil.IoAddrToEvmAddr(ioAddr)
	if err != nil {
		return "", err
	}
	return addr.String(), nil
}

func uint64ToHex(val uint64) string {
	return "0x" + strconv.FormatUint(val, 16)
}

func bigIntToHex(b *big.Int) string {
	if b == nil || b.Sign() == 0 {
		return "0x0"
	}
	return "0x" + b.Text(16)
}

// mapper maps a slice of S to a slice of T
func mapper[S, T any](arr []S, fn func(S) T) []T {
	ret := make([]T, len(arr))
	for i, v := range arr {
		ret[i] = fn(v)
	}
	return ret
}

func intStrToHex(str string) (string, error) {
	amount, ok := new(big.Int).SetString(str, 10)
	if !ok {
		return "", errors.Wrapf(errUnkownType, "int: %s", str)
	}
	return "0x" + fmt.Sprintf("%x", amount), nil
}

func (svr *web3Handler) getBlockWithTransactions(blk *block.Block, receipts []*action.Receipt, isDetailed bool) (*getBlockResult, error) {
	if blk == nil || receipts == nil {
		return nil, errInvalidBlock
	}
	transactions := make([]interface{}, 0)
	for i, selp := range blk.Actions {
		if isDetailed {
			if i >= len(receipts) {
				// defensive guard: skip a detailed transaction that has no
				// corresponding receipt rather than indexing out of bounds.
				// Aligned inputs (len(receipts) == len(actions)) are unaffected.
				h, _ := selp.Hash()
				log.Logger("api").Debug("Skipping transaction due to missing receipt", zap.String("actHash", hex.EncodeToString(h[:])))
				continue
			}
			tx, err := svr.assembleConfirmedTransaction(blk.HashBlock(), selp, receipts[i])
			if err != nil {
				if errors.Cause(err) != errUnsupportedAction {
					h, _ := selp.Hash()
					log.Logger("api").Error("failed to get info from action", zap.Error(err), zap.String("actHash", hex.EncodeToString(h[:])))
				}
				continue
			}
			transactions = append(transactions, tx)
		} else {
			actHash, err := selp.Hash()
			if err != nil {
				return nil, err
			}
			transactions = append(transactions, "0x"+hex.EncodeToString(actHash[:]))
		}
	}
	return &getBlockResult{
		blk:          blk,
		receipts:     receipts,
		transactions: transactions,
	}, nil
}

func (svr *web3Handler) assembleConfirmedTransaction(blkHash hash.Hash256, selp *action.SealedEnvelope, receipt *action.Receipt) (*getTransactionResult, error) {
	// sanity check
	if receipt == nil {
		return nil, errors.New("receipt is empty")
	}
	actHash, err := selp.Hash()
	if err != nil || actHash != receipt.ActionHash {
		return nil, errors.Errorf("the action %s of receipt doesn't match", hex.EncodeToString(actHash[:]))
	}
	return newGetTransactionResult(&blkHash, selp, receipt, svr.coreService.EVMNetworkID())
}

func (svr *web3Handler) assemblePendingTransaction(selp *action.SealedEnvelope) (*getTransactionResult, error) {
	return newGetTransactionResult(nil, selp, nil, svr.coreService.EVMNetworkID())
}

func getRecipientAndContractAddrFromAction(selp *action.SealedEnvelope, receipt *action.Receipt) (*string, *string, error) {
	// recipient is empty when contract is created
	if exec, ok := selp.Action().(*action.Execution); ok && len(exec.Contract()) == 0 {
		addr, err := ioAddrToEthAddr(receipt.ContractAddress)
		if err != nil {
			return nil, nil, err
		}
		return nil, &addr, nil
	}
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return nil, nil, err
	}
	if ethTx.To() == nil {
		return nil, nil, nil
	}
	toTmp := ethTx.To().String()
	return &toTmp, nil, nil
}

func (svr *web3Handler) parseBlockNumber(str string) (uint64, error) {
	switch str {
	case _earliestBlockNumber:
		return 1, nil
	case "", _pendingBlockNumber, _latestBlockNumber, _safeBlockNumber, _finalizedBlockNumber:
		// Roll-DPoS gives deterministic instant finality, so the committed tip is
		// already irreversible: safe and finalized both resolve to the latest block.
		return svr.coreService.TipHeight(), nil
	default:
		return hexStringToNumber(str)
	}
}

// parseBlockRange returns the block range to query logs from. The range is
// empty (to < from) when it ends at block 0, which holds no logs; callers must
// not pass it on as is, since LogsInRange reads a 0 as the tip.
func (svr *web3Handler) parseBlockRange(fromStr string, toStr string) (from uint64, to uint64, err error) {
	if from, err = svr.parseBlockNumber(fromStr); err != nil {
		return
	}
	if to, err = svr.parseBlockNumber(toStr); err != nil {
		return
	}
	// same as geth: reject a range whose end is below its start
	if from > to {
		err = errors.Wrapf(errInvalidFormat, "invalid block range: fromBlock %d > toBlock %d", from, to)
		return
	}
	// logs start at block 1
	if from == 0 {
		from = 1
	}
	return
}

func (svr *web3Handler) ethTxToEnvelope(tx *types.Transaction) (action.Envelope, error) {
	to := ""
	if tx.To() != nil {
		ioAddr, _ := address.FromBytes(tx.To().Bytes())
		to = ioAddr.String()
	}
	elpBuilder := (&action.EnvelopeBuilder{}).SetChainID(svr.coreService.ChainID())
	if to == address.StakingProtocolAddr {
		return elpBuilder.BuildStakingAction(tx)
	}
	if to == address.RewardingProtocol {
		return elpBuilder.BuildRewardingAction(tx)
	}
	isContract, err := svr.checkContractAddr(to)
	if err != nil {
		return nil, err
	}
	if isContract || len(tx.SetCodeAuthorizations()) > 0 {
		return elpBuilder.BuildExecution(tx)
	}
	return elpBuilder.BuildTransfer(tx)
}

// isNativeProtocolTx reports whether the transaction is addressed to a native
// protocol pseudo-address, i.e. whether ethTxToEnvelope decoded it into a
// protocol action rather than a transfer or an execution.
//
// Those actions carry their own intrinsic gas and are not charged by the EVM,
// so the 21000 floor eth clients expect for a call does not apply to them --
// see estimateGas. The address set is kept identical to the dispatch in
// ethTxToEnvelope and to coreService.checkContract; widening one without the
// others would make eth_estimateGas and eth_sendRawTransaction disagree about
// what an action even is.
func isNativeProtocolTx(tx *types.Transaction) bool {
	if tx.To() == nil {
		return false
	}
	ioAddr, err := address.FromBytes(tx.To().Bytes())
	if err != nil {
		return false
	}
	switch ioAddr.String() {
	case address.StakingProtocolAddr, address.RewardingProtocol:
		return true
	default:
		return false
	}
}

func (svr *web3Handler) checkContractAddr(to string) (bool, error) {
	if to == "" {
		return true, nil
	}
	ioAddr, err := address.FromString(to)
	if err != nil {
		return false, err
	}
	if g := svr.coreService.Genesis(); g.IsBunkerNet(svr.coreService.TipHeight()) && evm.IsBunkerNetPrecompile(common.BytesToAddress(ioAddr.Bytes())) {
		return true, nil
	}
	accountMeta, _, err := svr.coreService.Account(ioAddr)
	if err != nil {
		return false, err
	}
	return accountMeta.IsContract, nil
}

func (svr *web3Handler) getLogsWithFilter(ctx context.Context, from uint64, to uint64, addrs []string, topics [][]string) ([]*getLogsResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	filter, err := newLogFilterFrom(addrs, topics)
	if err != nil {
		return nil, err
	}
	if to < from {
		// empty range, see parseBlockRange
		return []*getLogsResult{}, nil
	}
	var (
		logs   []*action.Log
		hashes []hash.Hash256
	)
	if withCtx, ok := svr.coreService.(interface {
		LogsInRangeWithContext(context.Context, *logfilter.LogFilter, uint64, uint64, uint64) ([]*action.Log, []hash.Hash256, error)
	}); ok {
		logs, hashes, err = withCtx.LogsInRangeWithContext(ctx, filter, from, to, 0)
	} else {
		logs, hashes, err = svr.coreService.LogsInRange(filter, from, to, 0)
	}
	if err != nil {
		return nil, err
	}
	ret := make([]*getLogsResult, 0, len(logs))
	for i := range logs {
		ret = append(ret, &getLogsResult{hashes[i], logs[i]})
	}
	return ret, nil
}

func (svr *web3Handler) getLogsInBlock(blockHashStr string, addrs []string, topics [][]string) ([]*getLogsResult, error) {
	blkHash, err := parseBlockHash(blockHashStr)
	if err != nil {
		return nil, err
	}
	filter, err := newLogFilterFrom(addrs, topics)
	if err != nil {
		return nil, err
	}
	logs, err := svr.coreService.LogsInBlockByHash(filter, blkHash)
	if err != nil {
		return nil, err
	}
	ret := make([]*getLogsResult, 0, len(logs))
	for i := range logs {
		ret = append(ret, &getLogsResult{blkHash, logs[i]})
	}
	return ret, nil
}

func parseBlockHash(str string) (hash.Hash256, error) {
	// HexStringToHash256 pads a short input and truncates a long one, so check
	// the length here
	b, err := hex.DecodeString(util.Remove0xPrefix(str))
	if err != nil {
		return hash.ZeroHash256, errors.Wrapf(errInvalidFormat, "invalid blockHash %s: %v", str, err)
	}
	if len(b) != len(hash.ZeroHash256) {
		return hash.ZeroHash256, errors.Wrapf(errInvalidFormat, "invalid blockHash %s: length %d, expecting %d", str, len(b), len(hash.ZeroHash256))
	}
	return hash.BytesToHash256(b), nil
}

// construct filter topics and addresses
func newLogFilterFrom(addrs []string, topics [][]string) (*logfilter.LogFilter, error) {
	filter := iotexapi.LogsFilter{}
	for _, ethAddr := range addrs {
		ioAddr, err := ethAddrToIoAddr(ethAddr)
		if err != nil {
			return nil, err
		}
		filter.Address = append(filter.Address, ioAddr.String())
	}
	for _, tp := range topics {
		var topic [][]byte
		for _, str := range tp {
			b, err := hexToBytes(str)
			if err != nil {
				return nil, err
			}
			topic = append(topic, b)
		}
		filter.Topics = append(filter.Topics, &iotexapi.Topics{Topic: topic})
	}
	return logfilter.NewLogFilter(&filter), nil
}

func byteToHex(b []byte) string {
	return "0x" + hex.EncodeToString(b)
}

func hexToBytes(str string) ([]byte, error) {
	str = util.Remove0xPrefix(str)
	if len(str)%2 == 1 {
		str = "0" + str
	}
	return hex.DecodeString(str)
}

// Limits on a log filter, as in go-ethereum's eth/filters. A filter is parsed
// from unauthenticated requests and eth_newFilter keeps it in the filter
// cache, so its size has to be bounded before it is stored.
const (
	_maxFilterTopics    = 4    // topic positions: an event log has at most 4 topics
	_maxFilterSubTopics = 1000 // alternatives per topic position
	_maxFilterAddresses = 1000 // contract addresses, bounded like the topic alternatives
	// _maxFilterBlockLen bounds fromBlock/toBlock text: a block tag, or a
	// block number of up to 32 bytes in hex. Numbers are stored normalized.
	_maxFilterBlockLen = 2 + 2*common.HashLength
	// _maxFilterJSONSize bounds a filter kept by eth_newFilter: every topic
	// is stored as 64 hex characters and every address passes IsHexAddress
	// (at most 42 characters), each plus quotes and a comma, and 1KB covers
	// the block numbers, filter type and JSON framing.
	_maxFilterJSONSize = _maxFilterTopics*_maxFilterSubTopics*(2*common.HashLength+3) +
		_maxFilterAddresses*(2+2*common.AddressLength+3) + 1024
)

// parseFilterBlock bounds a fromBlock/toBlock value and rewrites an explicit
// block number in its shortest hex form, so leading zeros are not stored.
// Values that are not block numbers are left for parseBlockNumber to reject.
func parseFilterBlock(str string) (string, error) {
	if len(str) > _maxFilterBlockLen {
		return "", status.Errorf(codes.InvalidArgument, "invalid block number in filter: %d characters, at most %d", len(str), _maxFilterBlockLen)
	}
	switch str {
	case "", _earliestBlockNumber, _pendingBlockNumber, _latestBlockNumber, _safeBlockNumber, _finalizedBlockNumber:
		return str, nil
	}
	if num, err := hexStringToNumber(str); err == nil {
		return uint64ToHex(num), nil
	}
	return str, nil
}

func parseLogRequest(in gjson.Result) (*filterObject, error) {
	if !in.Exists() {
		return nil, errInvalidFormat
	}
	var logReq filterObject
	// only the first param is used; no array below is expanded before its
	// length is bounded
	if req, ok := firstGJSONArrayElement(in); ok {
		var err error
		if logReq.FromBlock, err = parseFilterBlock(req.Get("fromBlock").String()); err != nil {
			return nil, err
		}
		if logReq.ToBlock, err = parseFilterBlock(req.Get("toBlock").String()); err != nil {
			return nil, err
		}
		logReq.BlockHash = req.Get("blockHash").String()
		// same as geth's FilterCriteria: blockHash selects a single block, so it
		// cannot be combined with a block range
		if logReq.BlockHash != "" {
			if logReq.FromBlock != "" || logReq.ToBlock != "" {
				return nil, errors.Wrap(errInvalidFormat, "blockHash cannot be combined with fromBlock or toBlock")
			}
			if _, err := parseBlockHash(logReq.BlockHash); err != nil {
				return nil, err
			}
		}
		addrs, ok := boundedGJSONArray(req.Get("address"), _maxFilterAddresses)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "too many addresses in filter: more than %d", _maxFilterAddresses)
		}
		for _, addr := range addrs {
			logReq.Address = append(logReq.Address, addr.String())
		}
		positions, ok := boundedGJSONArray(req.Get("topics"), _maxFilterTopics)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "too many topics in filter: more than %d", _maxFilterTopics)
		}
		for _, topics := range positions {
			var topicArr []string
			if topics.IsArray() {
				subs, ok := boundedGJSONArray(topics, _maxFilterSubTopics)
				if !ok {
					return nil, status.Errorf(codes.InvalidArgument, "too many sub-topics in filter: more than %d", _maxFilterSubTopics)
				}
				for _, topic := range subs {
					if topic.Type == gjson.Null {
						// kept as before: an empty alternative that matches no topic
						topicArr = append(topicArr, "")
						continue
					}
					str, err := parseFilterTopic(topic)
					if err != nil {
						return nil, err
					}
					topicArr = append(topicArr, str)
				}
			} else if str := topics.String(); str != "" {
				str, err := parseFilterTopic(topics)
				if err != nil {
					return nil, err
				}
				topicArr = append(topicArr, str)
			}
			logReq.Topics = append(logReq.Topics, topicArr)
		}
	}
	return &logReq, nil
}

// parseFilterTopic returns the topic without the 0x prefix. A log topic is
// always a 32-byte hash and is matched by exact bytes, so any other length can
// never match a log.
func parseFilterTopic(topic gjson.Result) (string, error) {
	if topic.Type != gjson.String {
		return "", status.Errorf(codes.InvalidArgument, "invalid topic in filter: got %s, expected a hex string", topic.Type)
	}
	str := util.Remove0xPrefix(topic.Str)
	if len(str) != 2*common.HashLength {
		return "", status.Errorf(codes.InvalidArgument, "invalid topic in filter: hex has %d characters, expected %d", len(str), 2*common.HashLength)
	}
	if _, err := hex.DecodeString(str); err != nil {
		return "", status.Errorf(codes.InvalidArgument, "invalid topic in filter: %v", err)
	}
	return str, nil
}

type callMsg struct {
	From              address.Address              // the sender of the 'transaction'
	To                string                       // the destination contract (empty for contract creation)
	Gas               uint64                       // if 0, the call executes with near-infinite gas
	GasPrice          *big.Int                     // wei <-> gas exchange ratio
	GasFeeCap         *big.Int                     // EIP-1559 fee cap per gas.
	GasTipCap         *big.Int                     // EIP-1559 tip per gas.
	Value             *big.Int                     // amount of wei sent along with the call
	Data              []byte                       // input data, usually an ABI-encoded contract method invocation
	AccessList        types.AccessList             // EIP-2930 access list.
	AuthorizationList []types.SetCodeAuthorization // EIP-7702 set code authorization list.
	BlockNumberOrHash rpc.BlockNumberOrHash        // EIP-1898
}

func parseCallObject(in *gjson.Result) (*callMsg, error) {
	var (
		from      address.Address
		to        string
		gasLimit  uint64
		gasPrice  *big.Int = big.NewInt(0)
		gasTipCap *big.Int
		gasFeeCap *big.Int
		value     *big.Int = big.NewInt(0)
		data      []byte
		acl       types.AccessList
		auths     []types.SetCodeAuthorization
		bn        = rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
		err       error
	)
	fromStr := in.Get("params.0.from").String()
	if fromStr == "" {
		fromStr = "0x0000000000000000000000000000000000000000"
	}
	if from, err = ethAddrToIoAddr(fromStr); err != nil {
		return nil, err
	}

	toStr := in.Get("params.0.to").String()
	if toStr != "" {
		ioAddr, err := ethAddrToIoAddr(toStr)
		if err != nil {
			return nil, err
		}
		to = ioAddr.String()
	}

	gasStr := in.Get("params.0.gas").String()
	if gasStr != "" {
		if gasLimit, err = hexStringToNumber(gasStr); err != nil {
			return nil, err
		}
	}

	gasPriceStr := in.Get("params.0.gasPrice").String()
	if gasPriceStr != "" {
		var ok bool
		if gasPrice, ok = new(big.Int).SetString(util.Remove0xPrefix(gasPriceStr), 16); !ok {
			return nil, errors.Wrapf(errUnkownType, "gasPrice: %s", gasPriceStr)
		}
	}

	if gasTipCapStr := in.Get("params.0.maxPriorityFeePerGas").String(); gasTipCapStr != "" {
		var ok bool
		if gasTipCap, ok = new(big.Int).SetString(util.Remove0xPrefix(gasTipCapStr), 16); !ok {
			return nil, errors.Wrapf(errUnkownType, "gasTipCap: %s", gasTipCapStr)
		}
	}

	if gasFeeCapStr := in.Get("params.0.maxFeePerGas").String(); gasFeeCapStr != "" {
		var ok bool
		if gasFeeCap, ok = new(big.Int).SetString(util.Remove0xPrefix(gasFeeCapStr), 16); !ok {
			return nil, errors.Wrapf(errUnkownType, "gasFeeCap: %s", gasFeeCapStr)
		}
	}

	valStr := in.Get("params.0.value").String()
	if valStr != "" {
		var ok bool
		if value, ok = new(big.Int).SetString(util.Remove0xPrefix(valStr), 16); !ok {
			return nil, errors.Wrapf(errUnkownType, "value: %s", valStr)
		}
	}

	if input := in.Get("params.0.input"); input.Exists() {
		data = common.FromHex(input.String())
	} else {
		data = common.FromHex(in.Get("params.0.data").String())
	}

	if accessList := in.Get("params.0.accessList"); accessList.Exists() {
		acl = types.AccessList{}
		log.L().Debug("raw acl", zap.String("accessList", accessList.Raw))
		if err := json.Unmarshal([]byte(accessList.Raw), &acl); err != nil {
			return nil, errors.Wrapf(err, "failed to unmarshal access list %s", accessList.Raw)
		}
	}
	if authList := in.Get("params.0.authorizationList"); authList.Exists() {
		if err := json.Unmarshal([]byte(authList.Raw), &auths); err != nil {
			return nil, errors.Wrapf(err, "failed to unmarshal authorization list %s", authList.Raw)
		}
	}
	if bnParam := in.Get("params.1"); bnParam.Exists() {
		if err = bn.UnmarshalJSON([]byte(bnParam.Raw)); err != nil {
			return nil, errors.Wrapf(err, "failed to unmarshal height %s", bnParam.String())
		}
	}
	return &callMsg{
		From:              from,
		To:                to,
		Gas:               gasLimit,
		GasPrice:          gasPrice,
		GasFeeCap:         gasFeeCap,
		GasTipCap:         gasTipCap,
		Value:             value,
		Data:              data,
		AccessList:        acl,
		AuthorizationList: auths,
		BlockNumberOrHash: bn,
	}, nil
}

func parseBlockNumberOrHash(in *gjson.Result) (rpc.BlockNumberOrHash, error) {
	if !in.Exists() {
		return rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber), nil
	}
	var height rpc.BlockNumberOrHash
	if err := height.UnmarshalJSON([]byte(in.Raw)); err != nil {
		return height, err
	}
	return height, nil
}

func (svr *web3Handler) blockNumberOrHashToHeight(bn rpc.BlockNumberOrHash) (uint64, bool, error) {
	if bn.BlockHash != nil {
		bh := (*bn.BlockHash).String()
		blk, err := svr.coreService.BlockByHash(util.Remove0xPrefix(bh))
		if err != nil {
			return 0, false, errors.Wrapf(err, "failed to get block height by hash %s", bh)
		}
		return uint64(blk.Block.Height()), true, nil
	}

	if bn.BlockNumber == nil {
		return 0, false, errInvalidBlock
	}

	switch *bn.BlockNumber {
	case rpc.SafeBlockNumber, rpc.FinalizedBlockNumber, rpc.LatestBlockNumber, rpc.PendingBlockNumber:
		return 0, false, nil
	case rpc.EarliestBlockNumber:
		return 1, true, nil
	default:
		return uint64(*bn.BlockNumber), true, nil
	}
}

func (call *callMsg) toUnsignedTx(chainID uint32) (*types.Transaction, error) {
	var (
		tx     *types.Transaction
		toAddr *common.Address
	)
	if len(call.To) != 0 {
		addr, err := addrutil.IoAddrToEvmAddr(call.To)
		if err != nil {
			return nil, err
		}
		toAddr = &addr
	}
	switch {
	case len(call.AuthorizationList) > 0:
		if toAddr == nil {
			return nil, errors.Wrap(action.ErrSetCodeTxCreate, "contract creation with SetCodeTx is not supported")
		}
		value := new(uint256.Int)
		if call.Value != nil {
			var overflow bool
			if value, overflow = uint256.FromBig(call.Value); overflow {
				return nil, errors.New("value overflows uint256")
			}
		}
		tx = types.NewTx(&types.SetCodeTx{
			ChainID:    uint256.NewInt(uint64(chainID)),
			Gas:        call.Gas,
			To:         *toAddr,
			Value:      value,
			Data:       call.Data,
			AccessList: call.AccessList,
			AuthList:   call.AuthorizationList,
		})
	case call.GasFeeCap != nil || call.GasTipCap != nil:
		tx = types.NewTx(&types.DynamicFeeTx{
			ChainID:    big.NewInt(int64(chainID)),
			GasTipCap:  big.NewInt(0),
			GasFeeCap:  big.NewInt(0),
			Gas:        call.Gas,
			To:         toAddr,
			Value:      call.Value,
			Data:       call.Data,
			AccessList: call.AccessList,
		})
	case call.AccessList != nil:
		tx = types.NewTx(&types.AccessListTx{
			ChainID:    big.NewInt(int64(chainID)),
			GasPrice:   big.NewInt(0),
			Gas:        call.Gas,
			To:         toAddr,
			Value:      call.Value,
			Data:       call.Data,
			AccessList: call.AccessList,
		})
	default:
		tx = types.NewTx(&types.LegacyTx{
			GasPrice: big.NewInt(0),
			Gas:      call.Gas,
			To:       toAddr,
			Value:    call.Value,
			Data:     call.Data,
		})
	}
	return tx, nil
}

func (svr *web3Handler) getLogQueryRange(fromStr, toStr string, logHeight uint64) (from uint64, to uint64, hasNewLogs bool, err error) {
	if from, to, err = svr.parseBlockRange(fromStr, toStr); err != nil {
		return
	}
	switch {
	case logHeight < from:
		hasNewLogs = true
		return
	case logHeight > to:
		hasNewLogs = false
		return
	default:
		from = logHeight
		hasNewLogs = true
		return
	}
}

// filterLocks bound lock storage while serializing operations on each filter ID.
var filterLocks [256]sync.Mutex

func lockFilter(filterID string) func() {
	h := hash.Hash256b([]byte(filterID))
	mu := &filterLocks[h[0]]
	mu.Lock()
	return mu.Unlock
}

func loadFilterFromCache(c apiCache, filterID string) (filterObject, error) {
	dataStr, isFound := c.Get(filterID)
	if !isFound {
		return filterObject{}, errInvalidFilterID
	}
	var filterObj filterObject
	if err := json.Unmarshal([]byte(dataStr), &filterObj); err != nil {
		return filterObject{}, err
	}
	return filterObj, nil
}

func newAPICache(expireTime time.Duration, remoteURL string) apiCache {
	redisClient := redis.NewClient(&redis.Options{
		Addr:     remoteURL,
		Password: "", // no password set
		DB:       0,  // use default DB
	})
	if redisClient.Ping(context.Background()).Err() != nil {
		log.L().Info("local cache is used as API cache")
		filterCache, _ := ttl.NewCache(ttl.AutoExpireOption(expireTime))
		return newFilterCache(&localCache{ttlCache: filterCache}, expireTime)
	}
	log.L().Info("remote cache is used as API cache")
	return newFilterCache(&remoteCache{
		redisCache: redisClient,
		expireTime: expireTime,
	}, expireTime)
}

const (
	maxFilterCacheSize       = 4096
	maxFilterCacheTotalBytes = 32 << 20
)

type filterCacheEntry struct {
	expires time.Time
	size    int
}

type filterCache struct {
	mu    sync.Mutex
	cache apiCache
	// expires tracks per-node capacity, including when Redis is shared across nodes.
	expires    map[string]filterCacheEntry
	expireTime time.Duration
	totalBytes int
}

func newFilterCache(cache apiCache, expireTime time.Duration) *filterCache {
	return &filterCache{cache: cache, expires: make(map[string]filterCacheEntry), expireTime: expireTime}
}

func (c *filterCache) Set(key string, data []byte) error {
	if len(data) > maxFilterCacheTotalBytes {
		return errors.Errorf("filter too large: %d bytes, at most %d", len(data), maxFilterCacheTotalBytes)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for key, entry := range c.expires {
		if !now.Before(entry.expires) {
			c.cache.Del(key)
			c.removeEntry(key)
		}
	}
	// Remove the old value before making room for its replacement.
	if _, exists := c.expires[key]; exists {
		c.cache.Del(key)
		c.removeEntry(key)
	}
	if len(c.expires) >= maxFilterCacheSize || c.totalBytes+len(data) > maxFilterCacheTotalBytes {
		type candidate struct {
			key     string
			expires time.Time
		}
		candidates := make([]candidate, 0, len(c.expires))
		for k, entry := range c.expires {
			candidates = append(candidates, candidate{key: k, expires: entry.expires})
		}
		slices.SortFunc(candidates, func(a, b candidate) int {
			if a.expires.Before(b.expires) {
				return -1
			}
			if a.expires.After(b.expires) {
				return 1
			}
			return 0
		})
		for _, cand := range candidates {
			if len(c.expires) < maxFilterCacheSize && c.totalBytes+len(data) <= maxFilterCacheTotalBytes {
				break
			}
			c.cache.Del(cand.key)
			c.removeEntry(cand.key)
		}
	}
	if err := c.cache.Set(key, data); err != nil {
		return err
	}
	c.expires[key] = filterCacheEntry{expires: time.Now().Add(c.expireTime), size: len(data)}
	c.totalBytes += len(data)
	return nil
}

// removeEntry requires c.mu. Missing entries have already been accounted for.
func (c *filterCache) removeEntry(key string) {
	if entry, exists := c.expires[key]; exists {
		c.totalBytes -= entry.size
		delete(c.expires, key)
	}
}

func (c *filterCache) Del(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	deleted := c.cache.Del(key)
	// The backend may have already expired the value.
	c.removeEntry(key)
	return deleted
}

func (c *filterCache) Get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, exists := c.expires[key]; exists && !time.Now().Before(entry.expires) {
		c.cache.Del(key)
		c.removeEntry(key)
		return nil, false
	}
	data, found := c.cache.Get(key)
	if !found {
		c.removeEntry(key)
	}
	return data, found
}

type apiCache interface {
	Set(key string, data []byte) error
	Del(key string) bool
	Get(key string) ([]byte, bool)
}

type localCache struct {
	ttlCache *ttl.Cache
}

func (c *localCache) Set(key string, data []byte) error {
	if c.ttlCache == nil {
		return errNullPointer
	}
	c.ttlCache.Set(key, data)
	return nil
}

func (c *localCache) Del(key string) bool {
	if c.ttlCache == nil {
		return false
	}
	return c.ttlCache.Delete(key)
}

func (c *localCache) Get(key string) ([]byte, bool) {
	if c.ttlCache == nil {
		return nil, false
	}
	val, exist := c.ttlCache.Get(key)
	if !exist {
		return nil, false
	}
	ret, ok := val.([]byte)
	return ret, ok
}

type remoteCache struct {
	redisCache *redis.Client
	expireTime time.Duration
}

func (c *remoteCache) Set(key string, data []byte) error {
	if c.redisCache == nil {
		return errNullPointer
	}
	return c.redisCache.Set(context.Background(), key, data, c.expireTime).Err()
}

func (c *remoteCache) Del(key string) bool {
	if c.redisCache == nil {
		return false
	}
	err := c.redisCache.Unlink(context.Background(), key).Err()
	return err == nil
}

func (c *remoteCache) Get(key string) ([]byte, bool) {
	if c.redisCache == nil {
		return nil, false
	}
	ret, err := c.redisCache.Get(context.Background(), key).Bytes()
	if err == redis.Nil {
		return nil, false
	} else if err != nil {
		return nil, false
	}
	c.redisCache.Expire(context.Background(), key, c.expireTime)
	return ret, true
}

// fromLoggerStructLogs converts logger.StructLog to apitypes.StructLog
func fromLoggerStructLogs(logs []logger.StructLog) []apitypes.StructLog {
	ret := make([]apitypes.StructLog, len(logs))
	for index, log := range logs {
		ret[index] = apitypes.StructLog{
			Pc:            log.Pc,
			Op:            apitypes.StructLogVmOpCode(log.Op),
			Gas:           math.HexOrDecimal64(log.Gas),
			GasCost:       math.HexOrDecimal64(log.GasCost),
			Memory:        log.Memory,
			MemorySize:    log.MemorySize,
			Stack:         log.Stack,
			ReturnData:    log.ReturnData,
			Storage:       log.Storage,
			Depth:         log.Depth,
			RefundCounter: log.RefundCounter,
			OpName:        log.OpName(),
			ErrorString:   log.ErrorString(),
		}
	}
	return ret
}

func newGetTransactionResult(
	blkHash *hash.Hash256,
	selp *action.SealedEnvelope,
	receipt *action.Receipt,
	evmChainID uint32,
) (*getTransactionResult, error) {
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return nil, err
	}
	var to *string
	if ethTx.To() != nil {
		tmp := ethTx.To().String()
		to = &tmp
	}
	var (
		tx *types.Transaction
	)
	if _, ok := selp.Envelope.(action.TxContainer); ok {
		tx = ethTx
	} else {
		signer, err := action.NewEthSigner(iotextypes.Encoding(selp.Encoding()), evmChainID)
		if err != nil {
			return nil, err
		}
		tx, err = action.RawTxToSignedTx(ethTx, signer, selp.Signature())
		if err != nil {
			return nil, err
		}
	}
	return &getTransactionResult{
		blockHash: blkHash,
		to:        to,
		ethTx:     tx,
		receipt:   receipt,
		pubkey:    selp.SrcPubkey(),
	}, nil
}

func parseTracerConfig(options *gjson.Result) *tracers.TraceConfig {
	var (
		enableMemory, disableStack, disableStorage, enableReturnData bool
		limit                                                        int
		tracerJs, tracerTimeout                                      *string
		tracerConfig                                                 json.RawMessage
	)
	if options.Exists() {
		enableMemory = options.Get("enableMemory").Bool()
		disableStack = options.Get("disableStack").Bool()
		disableStorage = options.Get("disableStorage").Bool()
		enableReturnData = options.Get("enableReturnData").Bool()
		limit = int(options.Get("limit").Int())
		trace := options.Get("tracer")
		if trace.Exists() {
			tracerJs = new(string)
			*tracerJs = trace.String()
		}
		traceTimeout := options.Get("timeout")
		if traceTimeout.Exists() {
			tracerTimeout = new(string)
			*tracerTimeout = traceTimeout.String()
		}
		if options.Get("tracerConfig").Exists() {
			tracerConfig = json.RawMessage(options.Get("tracerConfig").Raw)
		}
	}
	cfg := &tracers.TraceConfig{
		Tracer:  tracerJs,
		Timeout: tracerTimeout,
		Config: &logger.Config{
			EnableMemory:     enableMemory,
			DisableStack:     disableStack,
			DisableStorage:   disableStorage,
			EnableReturnData: enableReturnData,
			Limit:            limit,
		},
		TracerConfig: tracerConfig,
	}
	return cfg
}

// serializeStopAndResult returns t with its Stop and GetResult serialized
// against each other.
//
// The timeout watchdog armed by parseTracer calls Stop from its own goroutine
// while the goroutine running the trace calls GetResult. geth's StructLogger
// stores the interruption reason on a plain field -- Stop writes l.reason and
// only then flips the atomic l.interrupt, and GetResult reads l.reason without
// consulting that atomic -- so the two overlap without a happens-before edge.
// Holding a mutex across both calls supplies it. Hooks are passed through
// untouched: they run on the tracing goroutine and coordinate through
// l.interrupt, which is already atomic.
func serializeStopAndResult(t *tracers.Tracer) *tracers.Tracer {
	var (
		mu        sync.Mutex
		getResult = t.GetResult
		stop      = t.Stop
	)
	guarded := &tracers.Tracer{Hooks: t.Hooks}
	if getResult != nil {
		guarded.GetResult = func() (json.RawMessage, error) {
			mu.Lock()
			defer mu.Unlock()
			return getResult()
		}
	}
	if stop != nil {
		guarded.Stop = func(err error) {
			mu.Lock()
			defer mu.Unlock()
			stop(err)
		}
	}
	return guarded
}

// traceTimeout returns the timeout for a single transaction trace, which applies
// to all tracer types: the caller's value, capped at maxTraceTimeout.
func traceTimeout(config *tracers.TraceConfig) (time.Duration, error) {
	if config == nil || config.Timeout == nil {
		return defaultTraceTimeout, nil
	}
	timeout, err := time.ParseDuration(*config.Timeout)
	if err != nil {
		return 0, err
	}
	if timeout > maxTraceTimeout {
		timeout = maxTraceTimeout
	}
	return timeout, nil
}

// structLogLimit returns the output limit for a struct logger: the caller's
// value, defaulted when unset and capped at maxTraceOutputLimit. geth reads a
// zero limit as unlimited, and every opcode appends a JSON entry to a buffer
// held until GetResult, so an unset limit lets one call retain output in
// proportion to the gas it is given.
func structLogLimit(cfg *logger.Config) int {
	if cfg == nil || cfg.Limit <= 0 {
		return defaultTraceOutputLimit
	}
	return min(cfg.Limit, maxTraceOutputLimit)
}

// minStructLogEntry is a lower bound on the size of one JSON-encoded struct-log
// entry: {"pc":0,"op":"LT","gas":0,"gasCost":0,"depth":1} is 49 bytes.
const minStructLogEntry = 48

// newStructLogTracer returns a struct logger whose output is bounded by
// structLogLimit. GetResult reports errTraceOutputLimit instead of returning a
// trace the limit has truncated, which would read as complete.
//
// The logger stops recording at the limit but the EVM keeps running, so the
// trace is also aborted early: once more opcodes have been recorded than can
// fit in the limit at minStructLogEntry bytes each, the result is certain to
// exceed it, and abort is called to stop the tracer and the EVM.
func newStructLogTracer(cfg *logger.Config, abort func(error)) *tracers.Tracer {
	var c logger.Config
	if cfg != nil {
		c = *cfg
	}
	limit := structLogLimit(cfg)
	c.Limit = limit
	loger := logger.NewStructLogger(&c)
	hooks := loger.Hooks()
	var (
		// hooks run on the goroutine executing the EVM, so no synchronization
		// is needed
		steps      int
		inSysCall  bool
		aborted    bool
		onOpcode   = hooks.OnOpcode
		onOpcodeV2 = hooks.OnOpcodeV2
		sysStart   = hooks.OnSystemCallStartV2
		sysEnd     = hooks.OnSystemCallEnd
	)
	recordStep := func() {
		// the logger does not record opcodes run inside a system call
		if inSysCall || aborted {
			return
		}
		if steps++; steps > limit/minStructLogEntry {
			aborted = true
			abort(errors.Wrapf(errTraceOutputLimit, "limit %d bytes", limit))
		}
	}
	if onOpcode != nil {
		hooks.OnOpcode = func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
			onOpcode(pc, op, gas, cost, scope, rData, depth, err)
			recordStep()
		}
	}
	if onOpcodeV2 != nil {
		hooks.OnOpcodeV2 = func(pc uint64, op byte, gas tracing.Gas, cost tracing.OpCost, scope tracing.OpContext, rData []byte, depth int, err error) {
			onOpcodeV2(pc, op, gas, cost, scope, rData, depth, err)
			recordStep()
		}
	}
	hooks.OnSystemCallStartV2 = func(env *tracing.VMContext) {
		inSysCall = true
		sysStart(env)
	}
	hooks.OnSystemCallEnd = func() {
		inSysCall = false
		sysEnd()
	}
	return &tracers.Tracer{
		Hooks: hooks,
		GetResult: func() (json.RawMessage, error) {
			res, err := loger.GetResult()
			if err != nil {
				return nil, err
			}
			if len(res) > limit {
				return nil, errors.Wrapf(errTraceOutputLimit, "limit %d bytes", limit)
			}
			return res, nil
		},
		Stop: loger.Stop,
	}
}

// budgetTraceState charges state fetched by native tracers (not EVM state
// execution). In particular, prestateTracer retains reads rather than changes.
type budgetTraceState struct {
	tracing.StateDB
	charge func(int) bool
	// code is the last bytecode charged per account. It is set only when
	// the tracer keeps that bytecode anyway (prestate diffMode with code).
	code map[common.Address][]byte
}

func (s budgetTraceState) GetBalance(addr common.Address) *uint256.Int {
	s.charge(64)
	return s.StateDB.GetBalance(addr)
}

func (s budgetTraceState) GetNonce(addr common.Address) uint64 {
	s.charge(64)
	return s.StateDB.GetNonce(addr)
}

func (s budgetTraceState) GetCode(addr common.Address) []byte {
	code := s.StateDB.GetCode(addr)
	// Always charge fetched bytecode: even when prestateTracer sets disableCode,
	// Erigon's state object retains loaded code in memory. Charge each account's
	// code once: prestateTracer's diffMode re-reads every account's code at tx
	// end and keeps a second copy only when the code changed.
	cost := 2 * len(code)
	if prev, ok := s.code[addr]; ok && bytes.Equal(prev, code) {
		cost = 0
	}
	if !s.charge(cost) {
		return nil
	}
	if s.code != nil {
		s.code[addr] = code
	}
	return code
}

func (s budgetTraceState) GetState(addr common.Address, slot common.Hash) common.Hash {
	s.charge(64)
	return s.StateDB.GetState(addr, slot)
}

// wrapNativeTracerWithBudget bounds cumulative data passed to retaining hooks.
// Hooks execute serially on the EVM goroutine, like newStructLogTracer. Charge
// before forwarding so the event that exceeds the budget is never retained.
// Preserve hook presence, particularly OnOpcode, to avoid adding per-step work.
func wrapNativeTracerWithBudget(t *tracers.Tracer, tracerName string, config json.RawMessage, limit int, abort func(error)) *tracers.Tracer {
	if tracerName == "noopTracer" {
		return t
	}
	// Decode only options recognized by the selected tracer so a mistyped
	// unrelated field (e.g. disableCode:"x" on callTracer) cannot drop valid
	// accounting flags and diverge from the inner tracer's behavior.
	// Only callTracer honors onlyTopCall/withLog in pinned geth; flatCallTracer
	// retains nested calls regardless of onlyTopCall.
	isCall := tracerName == "callTracer"
	is4byte := tracerName == "4byteTracer"
	isERC7562 := tracerName == "erc7562Tracer"
	var onlyTopCall, withLog, disableCode, diffMode bool
	stackTopItemsSize := 3
	if isCall {
		var callOpts struct {
			OnlyTopCall bool `json:"onlyTopCall"`
			WithLog     bool `json:"withLog"`
		}
		if len(config) > 0 {
			_ = json.Unmarshal(config, &callOpts)
		}
		onlyTopCall = callOpts.OnlyTopCall
		withLog = callOpts.WithLog
	} else if tracerName == "prestateTracer" {
		var prestateOpts struct {
			DisableCode bool `json:"disableCode"`
			DiffMode    bool `json:"diffMode"`
		}
		if len(config) > 0 {
			_ = json.Unmarshal(config, &prestateOpts)
		}
		disableCode = prestateOpts.DisableCode
		diffMode = prestateOpts.DiffMode
	} else if isERC7562 {
		var erc7562Opts struct {
			StackTopItemsSize int `json:"stackTopItemsSize"`
		}
		if len(config) > 0 {
			_ = json.Unmarshal(config, &erc7562Opts)
		}
		if erc7562Opts.StackTopItemsSize > 0 {
			stackTopItemsSize = erc7562Opts.StackTopItemsSize
		}
	}

	wrapped := *t
	hooks := *t.Hooks
	wrapped.Hooks = &hooks
	used, currentDepth, aborted := 0, 0, false
	// topExit is the amount charged for the top-level exit so far. Both geth and
	// evm.TraceEnd report it, and the tracer keeps only the latest output.
	topExit := 0
	// fourByteKey mirrors 4byteTracer's map key; repeated keys only bump a counter.
	type fourByteKey struct {
		selector [4]byte
		size     int
	}
	fourByteSeen := map[fourByteKey]struct{}{}
	charge := func(n int) bool {
		if aborted {
			return false
		}
		if n > limit-used {
			aborted = true
			abort(errTraceOutputLimit)
			return false
		}
		used += n
		return true
	}
	if hook := hooks.OnTxStart; hook != nil {
		hooks.OnTxStart = func(env *tracing.VMContext, tx *types.Transaction, from common.Address) {
			tracerEnv := *env
			state := budgetTraceState{StateDB: env.StateDB, charge: charge}
			if diffMode && !disableCode {
				state.code = map[common.Address][]byte{}
			}
			tracerEnv.StateDB = state
			hook(&tracerEnv, tx, from)
		}
	}
	if hook := hooks.OnTxEnd; hook != nil {
		hooks.OnTxEnd = func(receipt *types.Receipt, err error) {
			if !aborted {
				hook(receipt, err)
			}
		}
	}
	if hook := hooks.OnTxEndV2; hook != nil {
		hooks.OnTxEndV2 = func(receipt *types.Receipt, usage *tracing.TxGasUsage, err error) {
			if !aborted {
				hook(receipt, usage, err)
			}
		}
	}
	chargeEnter := func(depth int, typ byte, input []byte) bool {
		currentDepth = depth
		cost := 256 + depth*16 + 2*len(input)
		if is4byte {
			// 4byteTracer retains one counter per call-type (selector, size)
			// key; precompile calls are dropped by the tracer, and charging
			// them is a bounded overestimate. A new key costs a slot in the
			// tracer's map[string]int, its key string and a slot in
			// fourByteSeen; maps can be twice as large as their entries.
			cost = 0
			if op := vm.OpCode(typ); len(input) >= 4 &&
				(op == vm.CALL || op == vm.CALLCODE || op == vm.DELEGATECALL || op == vm.STATICCALL) {
				key := fourByteKey{[4]byte(input[:4]), len(input) - 4}
				if _, ok := fourByteSeen[key]; !ok {
					if !charge(128) {
						return false
					}
					fourByteSeen[key] = struct{}{}
				}
			}
		} else if isCall && onlyTopCall && depth != 0 {
			cost = 0
		} else if tracerName == "prestateTracer" {
			// Prestate retains accounts and slots, not call input.
			cost = 256 + depth*16
		} else if isERC7562 {
			// erc7562Tracer allocates a callFrameWithOpcodes struct, six per-frame
			// maps (Reads, Writes, TransientReads, TransientWrites, UsedOpcodes,
			// ContractSize), parent Calls slice growth, and JSON marshaling overhead.
			cost = 4096 + depth*64 + 4*len(input)
		}
		return charge(cost)
	}
	if hook := hooks.OnEnter; hook != nil {
		hooks.OnEnter = func(depth int, typ byte, from, to common.Address, input []byte, gas uint64, value *big.Int) {
			if chargeEnter(depth, typ, input) {
				hook(depth, typ, from, to, input, gas, value)
			}
		}
	}
	if hook := hooks.OnEnterV2; hook != nil {
		hooks.OnEnterV2 = func(depth int, typ byte, from, to common.Address, input []byte, gas tracing.Gas, value *big.Int) {
			if chargeEnter(depth, typ, input) {
				hook(depth, typ, from, to, input, gas, value)
			}
		}
	}
	chargeExit := func(depth int, output []byte) bool {
		if depth > 0 {
			currentDepth = depth - 1
		} else {
			currentDepth = 0
		}
		cost := 2 * len(output)
		if isERC7562 {
			cost = 4 * len(output)
		}
		if is4byte || (isCall && onlyTopCall && depth != 0) {
			cost = 0
		}
		if depth == 0 {
			// The top-level output replaces the previous one: charge only growth.
			full := cost
			cost = max(full-topExit, 0)
			topExit = max(topExit, full)
		}
		return charge(cost)
	}
	if hook := hooks.OnExit; hook != nil {
		hooks.OnExit = func(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
			if chargeExit(depth, output) {
				hook(depth, output, gasUsed, err, reverted)
			}
		}
	}
	if hook := hooks.OnExitV2; hook != nil {
		hooks.OnExitV2 = func(depth int, output []byte, gasLeft tracing.Gas, err error, reverted bool) {
			if chargeExit(depth, output) {
				hook(depth, output, gasLeft, err, reverted)
			}
		}
	}
	if hook := hooks.OnLog; hook != nil {
		hooks.OnLog = func(log *types.Log) {
			cost := 64 + 2*len(log.Data) + len(log.Topics)*66
			if is4byte || (isCall && (!withLog || (onlyTopCall && currentDepth > 0))) {
				cost = 0
			}
			if charge(cost) {
				hook(log)
			}
		}
	}
	if hook := hooks.OnCodeChange; hook != nil {
		hooks.OnCodeChange = func(addr common.Address, prevHash common.Hash, prev []byte, hash common.Hash, code []byte) {
			if charge(0) && (disableCode || charge(2*len(code))) {
				hook(addr, prevHash, prev, hash, code)
			}
		}
	}
	if hook := hooks.OnCodeChangeV2; hook != nil {
		hooks.OnCodeChangeV2 = func(addr common.Address, prevHash common.Hash, prev []byte, hash common.Hash, code []byte, reason tracing.CodeChangeReason) {
			if charge(0) && (disableCode || charge(2*len(code))) {
				hook(addr, prevHash, prev, hash, code, reason)
			}
		}
	}
	if hook := hooks.OnStorageChange; hook != nil {
		hooks.OnStorageChange = func(addr common.Address, slot, prev, next common.Hash) {
			if charge(64) {
				hook(addr, slot, prev, next)
			}
		}
	}
	if hook := hooks.OnBalanceChange; hook != nil {
		hooks.OnBalanceChange = func(addr common.Address, prev, next *big.Int, reason tracing.BalanceChangeReason) {
			if charge(64) {
				hook(addr, prev, next, reason)
			}
		}
	}
	if hook := hooks.OnNonceChange; hook != nil {
		hooks.OnNonceChange = func(addr common.Address, prev, next uint64) {
			if charge(64) {
				hook(addr, prev, next)
			}
		}
	}
	if hook := hooks.OnNonceChangeV2; hook != nil {
		hooks.OnNonceChangeV2 = func(addr common.Address, prev, next uint64, reason tracing.NonceChangeReason) {
			if charge(64) {
				hook(addr, prev, next, reason)
			}
		}
	}
	// Bound per-opcode retaining hooks (notably keccak256PreimageTracer and
	// erc7562Tracer introduced in go-ethereum v1.17+, which retain unbounded
	// KECCAK256 preimages / slot accesses in OnOpcodeV2).
	chargeOpcode := func(op byte, scope tracing.OpContext) bool {
		if aborted {
			return false
		}
		if tracerName == "prestateTracer" {
			// prestateTracer's OnOpcodeV2 only touches state via budgetTraceState
			// and change hooks already accounted for above.
			return true
		}
		opcode := vm.OpCode(op)
		if opcode == vm.KECCAK256 {
			// Both keccak256PreimageTracer and erc7562Tracer copy memory[offset:offset+length]
			// into a retained Go map/slice on KECCAK256 (even before the EVM charges
			// memory-expansion gas) and later hex-encode and JSON-marshal all unique
			// preimages with buffer doubling (~8x-12x raw length plus per-entry map
			// bucket and key overhead). Charge BEFORE forwarding so a memory-bomb
			// preimage is aborted before allocation.
			const (
				keccakEntryOverhead = 512
				keccakByteFactor    = 12
			)
			cost := keccakEntryOverhead
			if scope != nil {
				sd := scope.StackData()
				if len(sd) >= 2 {
					length := sd[len(sd)-2]
					if !length.IsUint64() {
						return charge(limit + 1)
					}
					l := length.Uint64()
					if l > uint64(limit-keccakEntryOverhead)/keccakByteFactor {
						return charge(limit + 1)
					}
					cost += keccakByteFactor * int(l)
				}
			}
			return charge(cost)
		}
		if tracerName == "keccak256PreimageTracer" {
			// keccak256PreimageTracer ignores all non-KECCAK256 opcodes.
			return true
		}
		baseStepCost := 16
		if isERC7562 {
			if stackTopItemsSize > 16 {
				return charge(limit + 1)
			}
			baseStepCost = 64 + max(0, stackTopItemsSize-3)*64
		}
		switch opcode {
		case vm.SLOAD, vm.SSTORE, vm.TLOAD, vm.TSTORE,
			vm.EXTCODESIZE, vm.EXTCODECOPY, vm.EXTCODEHASH, vm.BALANCE,
			vm.CALL, vm.CALLCODE, vm.DELEGATECALL, vm.STATICCALL:
			if isERC7562 {
				return charge(512 + baseStepCost)
			}
			return charge(128)
		default:
			return charge(baseStepCost)
		}
	}
	if hook := hooks.OnOpcode; hook != nil {
		hooks.OnOpcode = func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
			if chargeOpcode(op, scope) {
				hook(pc, op, gas, cost, scope, rData, depth, err)
			}
		}
	}
	if hook := hooks.OnOpcodeV2; hook != nil {
		hooks.OnOpcodeV2 = func(pc uint64, op byte, gas tracing.Gas, cost tracing.OpCost, scope tracing.OpContext, rData []byte, depth int, err error) {
			if chargeOpcode(op, scope) {
				hook(pc, op, gas, cost, scope, rData, depth, err)
			}
		}
	}
	// Skipped enter/exit hooks can leave an incomplete frame stack. Never ask
	// the inner tracer to marshal that stack after a budget abort.
	wrapped.GetResult = func() (json.RawMessage, error) {
		if aborted {
			return nil, errTraceOutputLimit
		}
		return t.GetResult()
	}
	return &wrapped
}

// parseTracer builds the tracer described by config and arms a timeout watchdog
// that stops the tracer once the deadline expires. The watchdog covers every
// tracer type (default struct logger, configured struct logger and named
// native tracers), since all of them perform per-opcode work that must be
// bounded. JS tracers are refused.
//
// The returned cleanup func MUST be called by the caller *after* the trace has
// finished executing: it disarms the watchdog goroutine (so it does not leak and
// does not fire on a fast trace). Because the watchdog must outlive parseTracer's
// own return, cleanup cannot be deferred here — ownership is handed to the caller
// that actually runs the EVM.
func parseTracer(ctx context.Context, txctx *tracers.Context, config *tracers.TraceConfig) (*tracers.Tracer, context.CancelFunc, error) {
	var (
		tracer       *tracers.Tracer
		evmCanceller = evm.GetTraceCanceller(ctx)
	)
	// abort stops the tracer and the EVM it traces. tracer is reassigned below
	// before any hook runs, so abort always stops the final, serialized tracer.
	abort := func(err error) {
		tracer.Stop(err)
		// stopping the tracer only stops result collection; also abort the
		// EVM(s) so the execution doesn't keep burning CPU until gas exhaustion
		// (geth pairs tracer.Stop with EVM.Cancel the same way)
		if evmCanceller != nil {
			evmCanceller.Cancel()
		}
	}
	switch {
	case config == nil:
		tracer = newStructLogTracer(nil, abort)
	case config.Tracer != nil:
		// a JS tracer runs caller-supplied code while it is being constructed,
		// before the timeout below is armed; only native tracers are served
		// muxTracer can construct nested JS tracers before the watchdog is armed.
		if *config.Tracer == "muxTracer" {
			return nil, nil, status.Error(codes.InvalidArgument, "unsupported tracer: muxTracer")
		}
		if tracers.DefaultDirectory.IsJS(*config.Tracer) {
			return nil, nil, errJSTracer
		}
		cc, err := evm.NewChainConfig(ctx)
		if err != nil {
			return nil, nil, err
		}
		t, err := tracers.DefaultDirectory.New(*config.Tracer, txctx, config.TracerConfig, cc)
		if err != nil {
			return nil, nil, err
		}
		tracer = wrapNativeTracerWithBudget(t, *config.Tracer, config.TracerConfig, maxTraceOutputLimit, abort)
	default:
		tracer = newStructLogTracer(config.Config, abort)
	}

	// The watchdog below calls Stop concurrently with the caller's GetResult,
	// so hand back a tracer that serializes the two.
	tracer = serializeStopAndResult(tracer)

	timeout, err := traceTimeout(config)
	if err != nil {
		return nil, nil, err
	}
	// Arm a watchdog that stops the tracer if the trace runs past the deadline.
	// cleanup (context cancel) is returned to the caller and is invoked once
	// execution completes: on a fast trace this cancels the context so the
	// goroutine wakes with context.Canceled and exits without stopping the
	// tracer; on a slow trace the deadline fires first, the goroutine stops the
	// tracer, then cleanup is a no-op. Stopping the tracer makes GetResult
	// return the "execution timeout" error, which the caller surfaces as the RPC
	// error.
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	go func() {
		<-deadlineCtx.Done()
		if errors.Is(deadlineCtx.Err(), context.DeadlineExceeded) {
			abort(errors.New("execution timeout"))
		} else if ctx.Err() != nil {
			abort(ctx.Err())
		}
	}()
	return tracer, cancel, nil
}
