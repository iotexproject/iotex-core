// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/google/uuid"

	// Force-load the tracer engines to trigger registration
	_ "github.com/ethereum/go-ethereum/eth/tracers/js"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"

	"github.com/pkg/errors"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/go-pkgs/util"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-election/committee"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/poll"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/actpool"
	logfilter "github.com/iotexproject/iotex-core/v2/api/logfilter"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/blockindex"
	"github.com/iotexproject/iotex-core/v2/blocksync"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/gasstation"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/pkg/version"
	"github.com/iotexproject/iotex-core/v2/server/itx/nodestats"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory"
)

const _workerNumbers int = 5
const (
	// defaultTraceTimeout is the amount of time a single transaction can execute
	// by default before being forcefully aborted.
	defaultTraceTimeout = 5 * time.Second
	// maxTraceTimeout caps a caller-supplied trace timeout
	maxTraceTimeout = 30 * time.Second
	// defaultTraceOutputLimit bounds the struct-log output of a single
	// transaction trace when the caller sets no limit
	defaultTraceOutputLimit = 16 << 20
	// maxTraceOutputLimit caps a caller-supplied struct-log limit
	maxTraceOutputLimit = 64 << 20
	// maxBlockTraceOutput bounds the combined output of all transactions in a
	// block trace
	maxBlockTraceOutput = 64 << 20
	// maxConcurrentTraces bounds the number of traces executing at once
	maxConcurrentTraces = 8
)

// traceSlots admits at most maxConcurrentTraces traces at a time. Each trace
// holds up to its output limit in memory, so the per-trace limit alone does not
// bound a node that serves many traces concurrently.
var traceSlots = make(chan struct{}, maxConcurrentTraces)

// acquireTraceSlot reserves a trace slot without waiting, so a caller holding
// every slot cannot queue up further requests behind it. The returned func
// releases the slot.
func acquireTraceSlot() (func(), error) {
	select {
	case traceSlots <- struct{}{}:
		return func() { <-traceSlots }, nil
	default:
		return nil, errTooManyTraces
	}
}

type (
	// CoreService provides api interface for user to interact with blockchain data
	CoreService interface {
		WithHeight(uint64) CoreServiceReaderWithHeight
		// Account returns the metadata of an account
		Account(addr address.Address) (*iotextypes.AccountMeta, *iotextypes.BlockIdentifier, error)
		// ChainMeta returns blockchain metadata
		ChainMeta() (*iotextypes.ChainMeta, string, error)
		// ServerMeta gets the server metadata
		ServerMeta() (packageVersion string, packageCommitID string, gitStatus string, goVersion string, buildTime string)
		// SendBundle is the API to send a bundle to blockchain.
		SendBundle(ctx context.Context, in *iotextypes.Bundle, sender address.Address, id string) (string, error)
		// DeleteBundle deletes a bundle from the bundle pool.
		DeleteBundle(ctx context.Context, uuid string) error
		// SendAction is the API to send an action to blockchain.
		SendAction(ctx context.Context, in *iotextypes.Action) (string, error)
		// ReadContract reads the state in a contract address specified by the slot
		ReadContract(ctx context.Context, callerAddr address.Address, sc action.Envelope) (string, *iotextypes.Receipt, error)
		// ReadState reads state on blockchain
		ReadState(protocolID string, height string, methodName []byte, arguments [][]byte) (*iotexapi.ReadStateResponse, error)
		// SuggestGasPrice suggests gas price
		SuggestGasPrice() (uint64, error)
		// SuggestGasTipCap suggests gas tip cap
		SuggestGasTipCap() (*big.Int, error)
		// FeeHistory returns the fee history
		FeeHistory(ctx context.Context, blocks, lastBlock uint64, rewardPercentiles []float64) (uint64, [][]*big.Int, []*big.Int, []float64, []*big.Int, []float64, error)
		// EstimateGasForAction estimates gas for action
		EstimateGasForAction(ctx context.Context, in *iotextypes.Action) (uint64, error)
		// EpochMeta gets epoch metadata
		EpochMeta(epochNum uint64) (*iotextypes.EpochData, uint64, []*iotexapi.BlockProducerInfo, error)
		// RawBlocks gets raw block data
		RawBlocks(startHeight uint64, count uint64, withReceipts bool, withTransactionLogs bool) ([]*iotexapi.BlockInfo, error)
		// ElectionBuckets returns the native election buckets.
		ElectionBuckets(epochNum uint64) ([]*iotextypes.ElectionBucket, error)
		// ReceiptByActionHash returns receipt by action hash
		ReceiptByActionHash(h hash.Hash256) (*action.Receipt, error)
		// TransactionLogByActionHash returns transaction log by action hash
		TransactionLogByActionHash(actHash string) (*iotextypes.TransactionLog, error)
		// TransactionLogByBlockHeight returns transaction log by block height
		TransactionLogByBlockHeight(blockHeight uint64) (*iotextypes.BlockIdentifier, *iotextypes.TransactionLogs, error)

		// Start starts the API server
		Start(ctx context.Context) error
		// Stop stops the API server
		Stop(ctx context.Context) error
		// Actions returns actions within the range
		Actions(start uint64, count uint64) ([]*iotexapi.ActionInfo, error)
		// TODO: unify the three get action by hash methods: Action, ActionByActionHash, PendingActionByActionHash
		// Action returns action by action hash
		Action(actionHash string, checkPending bool) (*iotexapi.ActionInfo, error)
		// ActionsByAddress returns all actions associated with an address
		ActionsByAddress(addr address.Address, start uint64, count uint64) ([]*iotexapi.ActionInfo, error)
		// ActionByActionHash returns action by action hash
		ActionByActionHash(h hash.Hash256) (*action.SealedEnvelope, *block.Block, uint32, error)
		// PendingActionByActionHash returns action by action hash
		PendingActionByActionHash(h hash.Hash256) (*action.SealedEnvelope, error)
		// ActionsInActPool returns all Transaction Identifiers in the actpool
		ActionsInActPool(actHashes []string) ([]*action.SealedEnvelope, error)
		// BlockByHeightRange returns blocks within the height range
		BlockByHeightRange(uint64, uint64) ([]*apitypes.BlockWithReceipts, error)
		// BlockMetasByIndex returns the metadata of blocks within the height
		// range, holding at most one full block and its receipts in memory at a time
		BlockMetasByIndex(start uint64, count uint64) ([]*iotextypes.BlockMeta, error)
		// RangeQueryLimit returns the maximum number of blocks per range query.
		RangeQueryLimit() uint64
		// BlockByHeight returns the block and its receipt from block height
		BlockByHeight(uint64) (*apitypes.BlockWithReceipts, error)
		// BlockByHash returns the block and its receipt
		BlockByHash(string) (*apitypes.BlockWithReceipts, error)
		// UnconfirmedActionsByAddress returns all unconfirmed actions in actpool associated with an address
		UnconfirmedActionsByAddress(address string, start uint64, count uint64) ([]*iotexapi.ActionInfo, error)
		// EstimateMigrateStakeGasConsumption estimates gas for migrate stake
		EstimateMigrateStakeGasConsumption(context.Context, *action.MigrateStake, address.Address) (uint64, []byte, error)
		// EstimateGasForNonExecution  estimates action gas except execution
		EstimateGasForNonExecution(action.Action) (uint64, error)
		// EstimateExecutionGasConsumption estimates gas consumption for execution action
		EstimateExecutionGasConsumption(ctx context.Context, sc action.Envelope, callerAddr address.Address, opts ...protocol.SimulateOption) (uint64, []byte, error)
		// LogsInBlockByHash filter logs in the block by hash
		LogsInBlockByHash(filter *logfilter.LogFilter, blockHash hash.Hash256) ([]*action.Log, error)
		// LogsInRange filter logs among [start, end] blocks
		LogsInRange(filter *logfilter.LogFilter, start, end, paginationSize uint64) ([]*action.Log, []hash.Hash256, error)
		// Genesis returns the genesis of the chain
		Genesis() genesis.Genesis
		// EVMNetworkID returns the network id of evm
		EVMNetworkID() uint32
		// ChainID returns the chain id of evm
		ChainID() uint32
		// ReadContractStorage reads contract's storage
		ReadContractStorage(ctx context.Context, addr address.Address, key []byte) ([]byte, error)
		// ChainListener returns the instance of Listener
		ChainListener() apitypes.Listener
		// SimulateExecution simulates execution
		SimulateExecution(context.Context, address.Address, action.Envelope) ([]byte, *action.Receipt, error)
		// SyncingProgress returns the syncing status of node
		SyncingProgress() (uint64, uint64, uint64)
		// TipHeight returns the tip of the chain
		TipHeight() uint64
		// PendingNonce returns the pending nonce of an account
		PendingNonce(address.Address) (uint64, error)
		// ReceiveBlock broadcasts the block to api subscribers
		ReceiveBlock(blk *block.Block) error
		// BlockHashByBlockHeight returns block hash by block height
		BlockHashByBlockHeight(blkHeight uint64) (hash.Hash256, error)
		// TraceTransaction returns the trace result of a transaction
		TraceTransaction(ctx context.Context, actHash string, config *tracers.TraceConfig) ([]byte, *action.Receipt, any, error)
		// TraceCall returns the trace result of a call
		TraceCall(ctx context.Context,
			callerAddr address.Address,
			height uint64,
			contractAddress string,
			nonce uint64,
			amount *big.Int,
			gasLimit uint64,
			data []byte,
			config *tracers.TraceConfig) ([]byte, *action.Receipt, any, error)

		// Track tracks the api call
		Track(ctx context.Context, start time.Time, method string, size int64, success bool)
		// BlobSidecarsByHeight returns blob sidecars by height
		BlobSidecarsByHeight(height uint64) ([]*apitypes.BlobSidecarResult, error)
		// TraceBlockByNumber returns the trace result of a block by its height
		TraceBlockByNumber(ctx context.Context, height uint64, config *tracers.TraceConfig) ([][]byte, []*action.Receipt, any, error)
		//  TraceBlockByHash returns the trace result of a block by its hash
		TraceBlockByHash(ctx context.Context, blkHash string, config *tracers.TraceConfig) ([][]byte, []*action.Receipt, any, error)

		// Historical methods
		BalanceAt(ctx context.Context, addr address.Address, height uint64) (string, error)
		// PendingNonceAt returns the next confirmed nonce of an account at a specific height
		PendingNonceAt(ctx context.Context, addr address.Address, height uint64) (uint64, error)
		// ConfirmedNonce returns the next confirmed nonce of an account in the latest state
		ConfirmedNonce(ctx context.Context, addr address.Address) (uint64, error)
		// CodeAt returns the code at a specific address at a specific height
		CodeAt(ctx context.Context, addr address.Address, height uint64) ([]byte, error)
		// ReadContractStorageAt reads contract's storage at a specific height
		ReadContractStorageAt(ctx context.Context, addr address.Address, key []byte, height uint64) ([]byte, error)
		// EstimateMigrateStakeGasConsumptionAt estimates gas for migrate stake at a specific height
		EstimateMigrateStakeGasConsumptionAt(context.Context, *action.MigrateStake, address.Address, uint64) (uint64, []byte, error)
		// EstimateExecutionGasConsumptionAt estimates gas consumption for execution action at a specific height
		EstimateExecutionGasConsumptionAt(ctx context.Context, sc action.Envelope, callerAddr address.Address, height uint64, opts ...protocol.SimulateOption) (uint64, []byte, error)
	}

	// coreService implements the CoreService interface
	coreService struct {
		bc                blockchain.Blockchain
		bs                blocksync.BlockSync
		sf                factory.Factory
		dao               blockdao.BlockDAO
		indexer           blockindex.Indexer
		bfIndexer         blockindex.BloomFilterIndexer
		ap                actpool.ActPool
		gs                *gasstation.GasStation
		broadcastHandler  BroadcastOutbound
		cfg               Config
		archiveSupported  bool
		registry          *protocol.Registry
		chainListener     apitypes.Listener
		electionCommittee committee.Committee
		readCache         *ReadCache
		actionRadio       *ActionRadio
		apiStats          *nodestats.APILocalStats
	}

	// jobDesc provides a struct to get and store logs in core.LogsInRange
	jobDesc struct {
		idx    int
		blkNum uint64
	}
)

// Option is the option to override the api config
type Option func(cfg *coreService)

// BroadcastOutbound sends a broadcast message to the whole network
type BroadcastOutbound func(ctx context.Context, chainID uint32, msg proto.Message) error

// WithBroadcastOutbound is the option to broadcast msg outbound
func WithBroadcastOutbound(broadcastHandler BroadcastOutbound) Option {
	return func(svr *coreService) {
		svr.broadcastHandler = broadcastHandler
	}
}

// WithNativeElection is the option to return native election data through API.
func WithNativeElection(committee committee.Committee) Option {
	return func(svr *coreService) {
		svr.electionCommittee = committee
	}
}

// WithAPIStats is the option to return RPC stats through API.
func WithAPIStats(stats *nodestats.APILocalStats) Option {
	return func(svr *coreService) {
		svr.apiStats = stats
	}
}

// WithArchiveSupport is the option to enable archive support
func WithArchiveSupport() Option {
	return func(svr *coreService) {
		svr.archiveSupported = true
	}
}

type intrinsicGasCalculator interface {
	IntrinsicGas() (uint64, error)
}

var (
	ErrNotFound            = errors.New("not found")
	ErrArchiveNotSupported = errors.New("archive-mode not supported")
)

// newCoreService creates a api server that contains major blockchain components
func newCoreService(
	cfg Config,
	chain blockchain.Blockchain,
	bs blocksync.BlockSync,
	sf factory.Factory,
	dao blockdao.BlockDAO,
	indexer blockindex.Indexer,
	bfIndexer blockindex.BloomFilterIndexer,
	actPool actpool.ActPool,
	registry *protocol.Registry,
	opts ...Option,
) (CoreService, error) {
	if cfg == (Config{}) {
		log.L().Warn("API server is not configured.")
		cfg = DefaultConfig
	}

	if cfg.RangeQueryLimit < uint64(cfg.TpsWindow) {
		return nil, errors.New("range query upper limit cannot be less than tps window")
	}

	core := coreService{
		bc:            chain,
		bs:            bs,
		sf:            sf,
		dao:           dao,
		indexer:       indexer,
		bfIndexer:     bfIndexer,
		ap:            actPool,
		cfg:           cfg,
		registry:      registry,
		chainListener: NewChainListener(cfg.ListenerLimit),
		gs:            gasstation.NewGasStation(chain, dao, cfg.GasStation),
		readCache:     NewReadCache(),
	}

	for _, opt := range opts {
		opt(&core)
	}

	if core.broadcastHandler != nil {
		core.actionRadio = NewActionRadio(core.broadcastHandler, core.bc.ChainID(), WithMessageBatch())
		actPool.AddSubscriber(core.actionRadio)
		bp := core.ap.BundlePool()
		if bp != nil {
			bp.SetBroadcastHandler(func(ctx context.Context, sender address.Address, uuid string, bundle *action.Bundle) {
				if _, fromAPI := GetAPIContext(ctx); !fromAPI {
					return
				}
				if err := core.broadcastHandler(ctx, core.bc.ChainID(), bundle.Proto()); err != nil {
					log.L().Error("failed to broadcast bundle", zap.Error(err), zap.String("uuid", uuid))
				}
			})
		}
	}

	return &core, nil
}

func (core *coreService) WithHeight(height uint64) CoreServiceReaderWithHeight {
	if !core.archiveSupported && (height == 0 || height == core.TipHeight()) {
		return core
	}
	return newCoreServiceWithHeight(core, height)
}

// Account returns the metadata of an account
func (core *coreService) Account(addr address.Address) (*iotextypes.AccountMeta, *iotextypes.BlockIdentifier, error) {
	ctx, span := tracer.NewSpan(context.Background(), "coreService.Account")
	defer span.End()
	addrStr := addr.String()
	if addrStr == address.RewardingPoolAddr || addrStr == address.StakingBucketPoolAddr {
		return core.getProtocolAccount(ctx, addrStr, "")
	}
	span.AddEvent("accountutil.AccountStateWithHeight")
	ctx = genesis.WithGenesisContext(ctx, core.bc.Genesis())
	state, tipHeight, err := accountutil.AccountStateWithHeight(ctx, core.sf, addr)
	if err != nil {
		return nil, nil, status.Error(codes.NotFound, err.Error())
	}
	span.AddEvent("ap.GetPendingNonce")
	pendingNonce, err := core.ap.GetPendingNonce(addrStr)
	if err != nil {
		return nil, nil, status.Error(codes.Internal, err.Error())
	}
	return core.acccount(ctx, tipHeight, state, pendingNonce, addr)
}

func (core *coreService) BalanceAt(ctx context.Context, addr address.Address, height uint64) (string, error) {
	ctx, span := tracer.NewSpan(context.Background(), "coreService.BalanceAt")
	defer span.End()
	addrStr := addr.String()
	if addrStr == address.RewardingPoolAddr || addrStr == address.StakingBucketPoolAddr ||
		addrStr == address.RewardingProtocol || addrStr == address.StakingProtocolAddr {
		heightStr := ""
		if height > 0 {
			heightStr = strconv.FormatUint(height, 10)
		}
		acc, _, err := core.getProtocolAccount(ctx, addrStr, heightStr)
		if err != nil {
			return "", err
		}
		return acc.Balance, nil
	}

	ctx, ws, err := core.workingSetAt(ctx, height)
	if err != nil {
		return "", err
	}
	defer ws.Close()

	state, err := accountutil.AccountState(ctx, ws, addr)
	if err != nil {
		return "", status.Error(codes.NotFound, err.Error())
	}
	return state.Balance.String(), nil
}

func (core *coreService) CodeAt(ctx context.Context, addr address.Address, height uint64) ([]byte, error) {
	ctx, span := tracer.NewSpan(ctx, "coreService.CodeAt")
	defer span.End()
	addrStr := addr.String()
	if addrStr == address.RewardingPoolAddr || addrStr == address.StakingBucketPoolAddr {
		return nil, nil
	}
	ctx, ws, err := core.workingSetAt(ctx, height)
	if err != nil {
		// workingSetAt returns a nil ws on error (e.g. a historical read on a
		// non-archive node now returns ErrNotSupported); guard the deferred
		// Close against a nil-pointer panic.
		return nil, err
	}
	defer ws.Close()
	state, err := accountutil.AccountState(ctx, ws, addr)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if !state.IsContract() {
		return nil, nil
	}
	code, err := evm.ReadContractCode(ctx, ws, addr)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	return protocol.SerializableBytes(code), nil
}

func (core *coreService) acccount(ctx context.Context, height uint64, state *state.Account, pendingNonce uint64, addr address.Address) (*iotextypes.AccountMeta, *iotextypes.BlockIdentifier, error) {
	if core.indexer == nil {
		return nil, nil, status.Error(codes.NotFound, blockindex.ErrActionIndexNA.Error())
	}
	span := tracer.SpanFromContext(ctx)
	span.AddEvent("indexer.GetActionCount")
	numActions, err := core.indexer.GetActionCountByAddress(hash.BytesToHash160(addr.Bytes()))
	if err != nil {
		return nil, nil, status.Error(codes.NotFound, err.Error())
	}
	// TODO: deprecate nonce field in account meta
	accountMeta := &iotextypes.AccountMeta{
		Address:      addr.String(),
		Balance:      state.Balance.String(),
		PendingNonce: pendingNonce,
		NumActions:   numActions,
		IsContract:   state.IsContract(),
	}
	if state.IsContract() {
		var code protocol.SerializableBytes
		_, err = core.sf.State(&code, protocol.NamespaceOption(evm.CodeKVNameSpace), protocol.KeyOption(state.CodeHash))
		if err != nil {
			return nil, nil, status.Error(codes.NotFound, err.Error())
		}
		accountMeta.ContractByteCode = code
	}
	span.AddEvent("bc.BlockHeaderByHeight")
	header, err := core.bc.BlockHeaderByHeight(height)
	if err != nil {
		return nil, nil, status.Error(codes.NotFound, err.Error())
	}
	hash := header.HashBlock()
	span.AddEvent("coreService.Account.End")
	return accountMeta, &iotextypes.BlockIdentifier{
		Hash:   hex.EncodeToString(hash[:]),
		Height: height,
	}, nil
}

// ChainMeta returns blockchain metadata
func (core *coreService) ChainMeta() (*iotextypes.ChainMeta, string, error) {
	tipHeight := core.bc.TipHeight()
	if tipHeight == 0 {
		return &iotextypes.ChainMeta{
			Epoch:   &iotextypes.EpochData{},
			ChainID: core.bc.ChainID(),
		}, "", nil
	}
	syncStatus := ""
	if core.bs != nil {
		_, _, _, syncStatus = core.bs.SyncStatus()
	}
	chainMeta := &iotextypes.ChainMeta{
		Height:  tipHeight,
		ChainID: core.bc.ChainID(),
	}
	if core.indexer == nil {
		return chainMeta, syncStatus, nil
	}
	totalActions, err := core.indexer.GetTotalActions()
	if err != nil {
		return nil, "", status.Error(codes.Internal, err.Error())
	}
	blockLimit := int64(core.cfg.TpsWindow)
	if blockLimit <= 0 {
		return nil, "", status.Errorf(codes.Internal, "block limit is %d", blockLimit)
	}

	// avoid genesis block
	if int64(tipHeight) < blockLimit {
		blockLimit = int64(tipHeight)
	}
	// Only the action count and the first/last timestamps are needed, so walk
	// the window one block at a time instead of materializing all of it.
	var (
		numActions uint64
		numBlocks  int
		t1, t2     time.Time
	)
	if err := core.forEachBlockInHeightRange(tipHeight-uint64(blockLimit)+1, uint64(blockLimit), func(blkStore *apitypes.BlockWithReceipts) {
		numActions += uint64(len(blkStore.Block.Actions))
		t2 = blkStore.Block.Timestamp()
		if numBlocks == 0 {
			t1 = t2
		}
		numBlocks++
	}); err != nil {
		return nil, "", status.Error(codes.NotFound, err.Error())
	}
	if numBlocks == 0 {
		return nil, "", status.Error(codes.NotFound, "get 0 blocks! not able to calculate aps")
	}

	// duration of time difference in milli-seconds
	// TODO: use config.Genesis.BlockInterval after PR1289 merges
	timeDiff := (t2.Sub(t1) + 10*time.Second) / time.Millisecond
	tps := float32(numActions*1000) / float32(timeDiff)

	chainMeta.NumActions = int64(totalActions)
	chainMeta.Tps = int64(math.Ceil(float64(tps)))
	chainMeta.TpsFloat = tps

	rp := rolldpos.FindProtocol(core.registry)
	if rp != nil {
		epochNum := rp.GetEpochNum(tipHeight)
		epochHeight := rp.GetEpochHeight(epochNum)
		gravityChainStartHeight, err := core.getGravityChainStartHeight(epochHeight)
		if err != nil {
			return nil, "", status.Error(codes.NotFound, err.Error())
		}
		chainMeta.Epoch = &iotextypes.EpochData{
			Num:                     epochNum,
			Height:                  epochHeight,
			GravityChainStartHeight: gravityChainStartHeight,
		}
	}
	return chainMeta, syncStatus, nil
}

// ServerMeta gets the server metadata
func (core *coreService) ServerMeta() (packageVersion string, packageCommitID string, gitStatus string, goVersion string, buildTime string) {
	packageVersion = version.PackageVersion
	packageCommitID = version.PackageCommitID
	gitStatus = version.GitStatus
	goVersion = version.GoVersion
	buildTime = version.BuildTime
	return
}

func (core *coreService) SendBundle(ctx context.Context, in *iotextypes.Bundle, sender address.Address, id string) (string, error) {
	log.T(ctx).Debug("receive send bundle request")
	bp := core.ap.BundlePool()
	if bp == nil {
		return "", status.Error(codes.Unavailable, "bundle pool is not available")
	}
	if in == nil || len(in.Actions) == 0 {
		return "", status.Error(codes.InvalidArgument, "bundle is empty")
	}

	for _, actPb := range in.GetActions() {
		if err := action.ValidateProtoDecimalLengths(actPb); err != nil {
			return "", status.Error(codes.InvalidArgument, fmt.Sprintf("failed to load bundle: %v", err))
		}
	}
	bundle := action.NewBundle()
	if err := bundle.LoadProto(in, (&action.Deserializer{}).SetEvmNetworkID(core.EVMNetworkID())); err != nil {
		return "", status.Error(codes.InvalidArgument, fmt.Sprintf("failed to load bundle: %v", err))
	}
	if id == "" {
		id = uuid.New().String()
	}
	ctx = WithAPIContext(ctx)
	if err := bp.AddBundle(ctx, sender, id, bundle); err != nil {
		return "", status.Error(codes.Internal, fmt.Sprintf("failed to add bundle: %v", err))
	}
	return id, nil
}

// DeleteBundle deletes a bundle from the bundle pool.
func (core *coreService) DeleteBundle(ctx context.Context, id string) error {
	log.T(ctx).Debug("receive delete bundle request")
	if id == "" {
		return status.Error(codes.InvalidArgument, "bundle UUID must not be empty")
	}
	bp := core.ap.BundlePool()
	if bp == nil {
		return status.Error(codes.Unavailable, "bundle pool is not available")
	}
	if err := bp.DeleteBundle(id); err != nil {
		if errors.Is(err, actpool.ErrBundleNotFound) {
			return status.Error(codes.NotFound, err.Error())
		}
		return status.Error(codes.Internal, fmt.Sprintf("failed to delete bundle: %v", err))
	}
	return nil
}

// SendAction is the API to send an action to blockchain.
func (core *coreService) SendAction(ctx context.Context, in *iotextypes.Action) (string, error) {
	log.T(ctx).Debug("receive send action request")
	if err := action.ValidateProtoDecimalLengths(in); err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(core.EVMNetworkID()).ActionToSealedEnvelope(in)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}

	// reject action if chainID is not matched at KamchatkaHeight
	if err := core.validateChainID(in.GetCore().GetChainID()); err != nil {
		return "", err
	}
	// reject action if a replay tx is not whitelisted
	if err := validateReplayDeployer(core.Genesis(), selp); err != nil {
		return "", err
	}

	// Add to local actpool
	ctx = protocol.WithRegistry(ctx, core.registry)
	hash, err := selp.Hash()
	if err != nil {
		return "", err
	}
	l := log.T(ctx).Logger().With(zap.String("actionHash", hex.EncodeToString(hash[:])))
	ctx = WithAPIContext(ctx)
	if err = core.ap.Add(ctx, selp); err != nil {
		txBytes, serErr := proto.Marshal(in)
		if serErr != nil {
			l.Error("Data corruption", zap.Error(serErr))
		} else {
			l.With(zap.String("txBytes", hex.EncodeToString(txBytes))).Debug("Failed to accept action", zap.Error(err))
		}
		st := status.New(codes.Internal, err.Error())
		br := &errdetails.BadRequest{
			FieldViolations: []*errdetails.BadRequest_FieldViolation{
				{
					Field:       "Action rejected",
					Description: action.LoadErrorDescription(err),
				},
			},
		}
		st, err := st.WithDetails(br)
		if err != nil {
			log.T(ctx).Panic("Unexpected error attaching metadata", zap.Error(err))
		}
		return "", st.Err()
	}
	return hex.EncodeToString(hash[:]), nil
}

func (core *coreService) PendingNonce(addr address.Address) (uint64, error) {
	return core.ap.GetPendingNonce(addr.String())
}

// ConfirmedNonce returns the next confirmed nonce of an account in the latest
// state, the state that BalanceAt serves for "latest". It does not go through
// TipHeight, which is capped at the action indexer's height: while the indexer
// lags the state, a non-archive node rejects that height as historical.
func (core *coreService) ConfirmedNonce(ctx context.Context, addr address.Address) (uint64, error) {
	ctx, ws, err := core.workingSetAt(ctx, 0)
	if err != nil {
		return 0, err
	}
	defer ws.Close()
	confirmedState, err := accountutil.AccountState(ctx, ws, addr)
	if err != nil {
		return 0, status.Error(codes.Internal, err.Error())
	}
	if protocol.MustGetFeatureCtx(ctx).UseZeroNonceForFreshAccount {
		return confirmedState.PendingNonceConsideringFreshAccount(), nil
	}
	return confirmedState.PendingNonce(), nil
}

func (core *coreService) PendingNonceAt(ctx context.Context, addr address.Address, height uint64) (uint64, error) {
	ctx, err := core.bc.ContextAtHeight(ctx, height)
	if err != nil {
		return 0, status.Error(codes.Internal, err.Error())
	}
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height}))
	ws, err := core.sf.WorkingSetAtHeight(ctx, height)
	if err != nil {
		return 0, status.Error(codes.Internal, err.Error())
	}
	defer ws.Close()
	confirmedState, err := accountutil.AccountState(ctx, ws, addr)
	if err != nil {
		return 0, status.Error(codes.Internal, err.Error())
	}
	if protocol.MustGetFeatureCtx(ctx).UseZeroNonceForFreshAccount {
		return confirmedState.PendingNonceConsideringFreshAccount(), nil
	}
	return confirmedState.PendingNonce(), nil
}

func (core *coreService) validateChainID(chainID uint32) error {
	ge := core.bc.Genesis()
	if ge.IsQuebec(core.bc.TipHeight()) && chainID != core.bc.ChainID() {
		return status.Errorf(codes.InvalidArgument, "ChainID does not match, expecting %d, got %d", core.bc.ChainID(), chainID)
	}
	if ge.IsMidway(core.bc.TipHeight()) && chainID != core.bc.ChainID() && chainID != 0 {
		return status.Errorf(codes.InvalidArgument, "ChainID does not match, expecting %d, got %d", core.bc.ChainID(), chainID)
	}
	return nil
}

// ReadContract reads the state in a contract address specified by the slot
func (core *coreService) ReadContract(ctx context.Context, callerAddr address.Address, elp action.Envelope) (string, *iotextypes.Receipt, error) {
	log.Logger("api").Debug("receive read smart contract request")
	if _, ok := elp.Action().(*action.Execution); !ok {
		return "", nil, status.Error(codes.InvalidArgument, "expecting action.Execution")
	}
	tipHeight := core.bc.TipHeight()
	key, err := readContractCacheKey(tipHeight, callerAddr, elp)
	if err != nil {
		return "", nil, status.Error(codes.Internal, err.Error())
	}
	return core.readContract(ctx, key, tipHeight, false, callerAddr, elp)
}

// readContractCacheKey identifies a contract read by everything that can change
// its result: the height, the caller and the whole call (contract, data, value,
// gas, gas price, access list).
func readContractCacheKey(height uint64, callerAddr address.Address, elp action.Envelope) (hash.Hash160, error) {
	call, err := proto.MarshalOptions{Deterministic: true}.Marshal(elp.Proto())
	if err != nil {
		return hash.ZeroHash160, err
	}
	var caller []byte
	if callerAddr != nil {
		caller = callerAddr.Bytes()
	}
	b := make([]byte, 0, 8+1+len(caller)+len(call))
	b = append(b, byteutil.Uint64ToBytesBigEndian(height)...)
	b = append(b, byte(len(caller)))
	b = append(b, caller...)
	b = append(b, call...)
	return hash.Hash160b(b), nil
}

func (core *coreService) readContract(
	ctx context.Context,
	key hash.Hash160,
	height uint64,
	archive bool,
	callerAddr address.Address,
	elp action.Envelope) (string, *iotextypes.Receipt, error) {
	// TODO: either moving readcache into the upper layer or change the storage format
	generation := core.readCache.Generation()
	if d, ok := core.readCache.Get(key); ok {
		res := iotexapi.ReadContractResponse{}
		if err := proto.Unmarshal(d, &res); err == nil {
			return res.Data, res.Receipt, nil
		}
	}
	var (
		g             = core.bc.Genesis()
		blockGasLimit = g.BlockGasLimitByHeight(height + 1)
	)
	if elp.Gas() == 0 || blockGasLimit < elp.Gas() {
		elp.SetGas(blockGasLimit)
	}
	retval, receipt, err := core.simulateExecution(evm.WithSkipGasChargeCtx(ctx), height, archive, callerAddr, elp)
	if err != nil {
		return "", nil, simulationError(err)
	}
	if err := floorDataGasShortfall(g, height+1, elp, receipt); err != nil {
		return "", nil, simulationError(err)
	}
	res := iotexapi.ReadContractResponse{
		Data:    hex.EncodeToString(retval),
		Receipt: receipt.ConvertToReceiptPb(),
	}
	if d, err := proto.Marshal(&res); err == nil && receipt.Status == uint64(iotextypes.ReceiptStatus_Success) && (archive || core.bc.TipHeight() == height) {
		core.readCache.PutIfGeneration(key, d, generation)
	}
	return res.Data, res.Receipt, nil
}

// floorDataGasShortfall returns the error the EVM returned, before
// SettleFloorDataGasShortfall, for a call whose gas limit is below its EIP-7623
// data floor, if receipt is the failed receipt the EVM settles for such a call
// at height from that flag on. The EVM checks the floor before it runs a call
// once Prague (Yap) is active, so under it a failed receipt for a gas limit
// below the floor can only be that one. A contract read keeps reporting it as
// an error: such a call can never be sent (admission and block validation
// refuse it), and callers of eth_call only take a revert for a failure.
func floorDataGasShortfall(g genesis.Genesis, height uint64, elp action.Envelope, receipt *action.Receipt) error {
	if receipt == nil || receipt.Status == uint64(iotextypes.ReceiptStatus_Success) || !g.IsYap(height) {
		return nil
	}
	floor, err := action.FloorDataGas(elp.Data())
	if err != nil || elp.Gas() >= floor {
		return nil
	}
	return errors.Wrapf(action.ErrFloorDataGas, "have %d, want %d", elp.Gas(), floor)
}

// ReadState reads state on blockchain
func (core *coreService) ReadState(protocolID string, height string, methodName []byte, arguments [][]byte) (*iotexapi.ReadStateResponse, error) {
	p, ok := core.registry.Find(protocolID)
	if !ok {
		return nil, status.Errorf(codes.Internal, "protocol %s isn't registered", protocolID)
	}
	data, readStateHeight, err := core.readState(context.Background(), p, height, methodName, arguments...)
	if err != nil {
		// Preserve codes.NotFound for ErrArchiveNotSupported so released ioctl
		// clients (such as `ioctl node delegate` reading ProbationListByEpoch)
		// continue to treat uncached historical reads as not found.
		if errors.Is(err, ErrArchiveNotSupported) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Error(codes.NotFound, err.Error())
	}
	blkHash, err := core.dao.GetBlockHash(readStateHeight)
	if err != nil {
		if errors.Cause(err) == db.ErrNotExist {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &iotexapi.ReadStateResponse{
		Data: data,
		BlockIdentifier: &iotextypes.BlockIdentifier{
			Height: readStateHeight,
			Hash:   hex.EncodeToString(blkHash[:]),
		},
	}, nil
}

// SuggestGasPrice suggests gas price
func (core *coreService) SuggestGasPrice() (uint64, error) {
	return core.gs.SuggestGasPrice()
}

func (core *coreService) SuggestGasTipCap() (*big.Int, error) {
	sp, err := core.SuggestGasPrice()
	if err != nil {
		return nil, err
	}
	price := big.NewInt(0).SetUint64(sp)
	header, err := core.bc.BlockHeaderByHeight(core.bc.TipHeight())
	if err != nil {
		return nil, err
	}
	if header.BaseFee() == nil {
		// eip-1559 is not enabled yet
		return price, nil
	}
	fee := big.NewInt(0).Sub(price, header.BaseFee())
	minFee := big.NewInt(unit.Qev) // TODO: use a better value
	if fee.Cmp(minFee) < 0 {
		fee = minFee
	}
	return fee, nil
}

// FeeHistory returns the fee history
func (core *coreService) FeeHistory(ctx context.Context, blocks, lastBlock uint64, rewardPercentiles []float64) (uint64, [][]*big.Int, []*big.Int, []float64, []*big.Int, []float64, error) {
	return core.gs.FeeHistory(ctx, blocks, lastBlock, rewardPercentiles)
}

// EstimateGasForAction estimates gas for action
func (core *coreService) EstimateGasForAction(ctx context.Context, in *iotextypes.Action) (uint64, error) {
	if err := action.ValidateProtoDecimalLengths(in); err != nil {
		return 0, status.Error(codes.InvalidArgument, err.Error())
	}
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(core.EVMNetworkID()).ActionToSealedEnvelope(in)
	if err != nil {
		return 0, status.Error(codes.Internal, err.Error())
	}
	// the next block refuses a blob-carrying tx once the blob sunset is
	// active, whatever its payload, so there is no gas to estimate for it
	if selp.HasBlob() && core.blobDisabledForNextBlock(ctx) {
		return 0, status.Error(codes.InvalidArgument, errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled").Error())
	}
	if _, ok := selp.Action().(*action.Execution); !ok {
		gas, err := selp.IntrinsicGas()
		if err != nil {
			return 0, status.Error(codes.Internal, err.Error())
		}
		return gas, nil
	}
	callerAddr := selp.SenderAddress()
	if callerAddr == nil {
		return 0, status.Error(codes.Internal, "failed to get address")
	}
	_, receipt, err := core.SimulateExecution(ctx, callerAddr, selp.Envelope)
	if err != nil {
		return 0, status.Error(codes.Internal, err.Error())
	}
	return receipt.GasConsumed, nil
}

// blobDisabledForNextBlock reports whether the blob sunset is active for the
// block that follows the tip
func (core *coreService) blobDisabledForNextBlock(ctx context.Context) bool {
	ctx = protocol.WithBlockCtx(genesis.WithGenesisContext(ctx, core.bc.Genesis()), protocol.BlockCtx{BlockHeight: core.bc.TipHeight() + 1})
	return protocol.MustGetFeatureCtx(protocol.WithFeatureCtx(ctx)).DisableBlobAndKZG
}

// EpochMeta gets epoch metadata
func (core *coreService) EpochMeta(epochNum uint64) (*iotextypes.EpochData, uint64, []*iotexapi.BlockProducerInfo, error) {
	rp := rolldpos.FindProtocol(core.registry)
	if rp == nil {
		return nil, 0, nil, nil
	}
	if epochNum < 1 {
		return nil, 0, nil, status.Error(codes.InvalidArgument, "epoch number cannot be less than one")
	}
	currentEpoch := rp.GetEpochNum(core.bc.TipHeight())
	if epochNum > currentEpoch {
		return nil, 0, nil, status.Errorf(codes.NotFound, "epoch number %d is larger than current epoch number %d", epochNum, currentEpoch)
	}
	epochHeight := rp.GetEpochHeight(epochNum)
	gravityChainStartHeight, err := core.getGravityChainStartHeight(epochHeight)
	if err != nil {
		return nil, 0, nil, status.Error(codes.NotFound, err.Error())
	}
	epochData := &iotextypes.EpochData{
		Num:                     epochNum,
		Height:                  epochHeight,
		GravityChainStartHeight: gravityChainStartHeight,
	}

	pp := poll.FindProtocol(core.registry)
	if pp == nil {
		return nil, 0, nil, status.Error(codes.Internal, "poll protocol is not registered")
	}

	methodName := []byte("ActiveBlockProducersByEpoch")
	arguments := [][]byte{[]byte(strconv.FormatUint(epochNum, 10))}
	height := strconv.FormatUint(epochHeight, 10)
	if epochNum == currentEpoch || !core.archiveSupported {
		height = ""
	}
	data, readHeight, err := core.readState(context.Background(), pp, height, methodName, arguments...)
	if err == nil && !core.archiveSupported && epochNum < currentEpoch && rp.GetEpochNum(readHeight) != epochNum {
		err = ErrArchiveNotSupported
	}
	if err != nil {
		return nil, 0, nil, status.Error(codes.NotFound, err.Error())
	}

	var activeConsensusBlockProducers state.CandidateList
	if err := activeConsensusBlockProducers.Deserialize(data); err != nil {
		return nil, 0, nil, status.Error(codes.Internal, err.Error())
	}

	numBlks, produce, err := core.getProductivityByEpoch(rp, epochNum, core.bc.TipHeight(), activeConsensusBlockProducers)
	if err != nil {
		return nil, 0, nil, status.Error(codes.NotFound, err.Error())
	}

	methodName = []byte("BlockProducersByEpoch")
	data, readHeight, err = core.readState(context.Background(), pp, height, methodName, arguments...)
	if err == nil && !core.archiveSupported && epochNum < currentEpoch && rp.GetEpochNum(readHeight) != epochNum {
		err = ErrArchiveNotSupported
	}
	if err != nil {
		return nil, 0, nil, status.Error(codes.NotFound, err.Error())
	}

	var BlockProducers state.CandidateList
	if err := BlockProducers.Deserialize(data); err != nil {
		return nil, 0, nil, status.Error(codes.Internal, err.Error())
	}

	var blockProducersInfo []*iotexapi.BlockProducerInfo
	for _, bp := range BlockProducers {
		var active bool
		var blockProduction uint64
		if production, ok := produce[bp.Address]; ok {
			active = true
			blockProduction = production
		}
		blockProducersInfo = append(blockProducersInfo, &iotexapi.BlockProducerInfo{
			Address:    bp.Address,
			Votes:      bp.Votes.String(),
			Active:     active,
			Production: blockProduction,
		})
	}
	return epochData, numBlks, blockProducersInfo, nil
}

const (
	maxLogsPerQuery     = 10000
	maxLogBytesPerQuery = 32 << 20
)

// RawBlocks gets raw block data
func (core *coreService) RawBlocks(startHeight uint64, count uint64, withReceipts bool, withTransactionLogs bool) ([]*iotexapi.BlockInfo, error) {
	if count == 0 || count > core.cfg.RangeQueryLimit {
		return nil, status.Error(codes.InvalidArgument, "range exceeds the limit")
	}

	tipHeight := core.bc.TipHeight()
	if startHeight > tipHeight {
		return nil, status.Error(codes.InvalidArgument, "start height should not exceed tip height")
	}
	var res []*iotexapi.BlockInfo
	var responseBytes int
	for height := startHeight; height <= min(startHeight+count-1, tipHeight); height++ {
		blk, err := core.dao.GetBlockByHeight(height)
		if err != nil {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		var receiptsPb []*iotextypes.Receipt
		if withReceipts && height > 0 {
			receipts, err := core.dao.GetReceipts(height)
			if err != nil {
				return nil, status.Error(codes.NotFound, err.Error())
			}
			for _, receipt := range receipts {
				receiptsPb = append(receiptsPb, receipt.ConvertToReceiptPb())
			}
		}
		var transactionLogs *iotextypes.TransactionLogs
		if withTransactionLogs {
			if transactionLogs, err = core.dao.TransactionLogs(height); err != nil {
				return nil, status.Error(codes.NotFound, err.Error())
			}
		}
		info := &iotexapi.BlockInfo{
			Block:           blk.ConvertToBlockPb(),
			Receipts:        receiptsPb,
			TransactionLogs: transactionLogs,
		}
		// Include the repeated-message framing in GetRawBlocksResponse.
		responseBytes += proto.Size(&iotexapi.GetRawBlocksResponse{Blocks: []*iotexapi.BlockInfo{info}})
		if responseBytes > maxGRPCSendMsgBytes {
			return nil, status.Error(codes.ResourceExhausted, "block response exceeds byte limit; narrow the block range")
		}
		res = append(res, info)
	}
	return res, nil
}

// ChainListener returns the instance of Listener
func (core *coreService) ChainListener() apitypes.Listener {
	return core.chainListener
}

// ElectionBuckets returns the native election buckets.
func (core *coreService) ElectionBuckets(epochNum uint64) ([]*iotextypes.ElectionBucket, error) {
	if core.electionCommittee == nil {
		return nil, status.Error(codes.Unavailable, "Native election no supported")
	}
	buckets, err := core.electionCommittee.NativeBucketsByEpoch(epochNum)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	re := make([]*iotextypes.ElectionBucket, len(buckets))
	for i, b := range buckets {
		startTime := timestamppb.New(b.StartTime())
		re[i] = &iotextypes.ElectionBucket{
			Voter:     b.Voter(),
			Candidate: b.Candidate(),
			Amount:    b.Amount().Bytes(),
			StartTime: startTime,
			Duration:  durationpb.New(b.Duration()),
			Decay:     b.Decay(),
		}
	}
	return re, nil
}

// ReceiptByActionHash returns receipt by action hash
func (core *coreService) ReceiptByActionHash(h hash.Hash256) (*action.Receipt, error) {
	if core.indexer == nil {
		return nil, status.Error(codes.NotFound, blockindex.ErrActionIndexNA.Error())
	}

	actIndex, err := core.indexer.GetActionIndex(h[:])
	if err != nil {
		return nil, errors.Wrap(ErrNotFound, err.Error())
	}

	receipts, err := core.dao.GetReceipts(actIndex.BlockHeight())
	if err != nil {
		return nil, err
	}
	if receipt := filterReceipts(receipts, h); receipt != nil {
		return receipt, nil
	}
	return nil, errors.Wrapf(ErrNotFound, "failed to find receipt for action %x", h)
}

// TransactionLogByActionHash returns transaction log by action hash
func (core *coreService) TransactionLogByActionHash(actHash string) (*iotextypes.TransactionLog, error) {
	if core.indexer == nil {
		return nil, status.Error(codes.Unimplemented, blockindex.ErrActionIndexNA.Error())
	}
	if !core.dao.ContainsTransactionLog() {
		return nil, status.Error(codes.Unimplemented, filedao.ErrNotSupported.Error())
	}

	h, err := hex.DecodeString(actHash)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	actIndex, err := core.indexer.GetActionIndex(h)
	if err != nil {
		if errors.Cause(err) == db.ErrNotExist {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	sysLog, err := core.dao.TransactionLogs(actIndex.BlockHeight())
	if err != nil {
		if errors.Cause(err) == db.ErrNotExist {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	for _, log := range sysLog.Logs {
		if bytes.Equal(h, log.ActionHash) {
			return log, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "transaction log not found for action %s", actHash)
}

// TransactionLogByBlockHeight returns transaction log by block height
func (core *coreService) TransactionLogByBlockHeight(blockHeight uint64) (*iotextypes.BlockIdentifier, *iotextypes.TransactionLogs, error) {
	if !core.dao.ContainsTransactionLog() {
		return nil, nil, status.Error(codes.Unimplemented, filedao.ErrNotSupported.Error())
	}

	tip, err := core.dao.Height()
	if err != nil {
		return nil, nil, status.Error(codes.Internal, err.Error())
	}
	if blockHeight < 1 || blockHeight > tip {
		return nil, nil, status.Errorf(codes.InvalidArgument, "invalid block height = %d", blockHeight)
	}

	h, err := core.dao.GetBlockHash(blockHeight)
	if err != nil {
		if errors.Cause(err) == db.ErrNotExist {
			return nil, nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, nil, status.Error(codes.Internal, err.Error())
	}

	blockIdentifier := &iotextypes.BlockIdentifier{
		Hash:   hex.EncodeToString(h[:]),
		Height: blockHeight,
	}
	sysLog, err := core.dao.TransactionLogs(blockHeight)
	if err != nil {
		if errors.Cause(err) == db.ErrNotExist {
			// should return empty, no transaction happened in block
			return blockIdentifier, nil, nil
		}
		return nil, nil, status.Error(codes.Internal, err.Error())
	}
	return blockIdentifier, sysLog, nil
}

// TipHeight returns the tip height that is fully queryable through the API.
//
// It is the blockchain tip capped by the action-indexer height. A block is
// committed to the block store (which advances the blockchain tip) before its
// actions and receipts are written to the action indexer, and by default that
// indexing happens asynchronously (see chain config EnableAsyncIndexWrite). This
// leaves a brief window in which a block is already the "latest" block yet its
// receipts cannot be resolved by hash, so eth_getTransactionReceipt returns nil
// even though eth_getBlockByNumber("latest") already returns the block (see
// https://github.com/iotexproject/iotex-core/issues/4677).
//
// Capping the reported tip at the indexer height makes a block become "latest"
// only once its actions/receipts are indexed and can be served, so the block and
// its receipts appear atomically to API clients. The action indexer's Height() is
// an in-memory read guarded by the same lock as its writes, so once it reports
// height N the action index for block N is committed. This affects only the
// API's view of the tip; it does not touch consensus, which reads
// blockchain.TipHeight() directly.
func (core *coreService) TipHeight() uint64 {
	tipHeight := core.bc.TipHeight()
	if core.indexer == nil {
		return tipHeight
	}
	indexHeight, err := core.indexer.Height()
	if err != nil {
		// fall back to the blockchain tip if the indexer height is unavailable
		return tipHeight
	}
	if indexHeight < tipHeight {
		return indexHeight
	}
	return tipHeight
}

// Start starts the API server
func (core *coreService) Start(_ context.Context) error {
	if err := core.chainListener.Start(); err != nil {
		return errors.Wrap(err, "failed to start blockchain listener")
	}
	if core.actionRadio != nil {
		if err := core.actionRadio.Start(); err != nil {
			return errors.Wrap(err, "failed to start action radio")
		}
	}
	return nil
}

// Stop stops the API server
func (core *coreService) Stop(_ context.Context) error {
	if core.actionRadio != nil {
		if err := core.actionRadio.Stop(); err != nil {
			return errors.Wrap(err, "failed to stop action radio")
		}
	}
	return core.chainListener.Stop()
}

func (core *coreService) readState(ctx context.Context, p protocol.Protocol, height string, methodName []byte, arguments ...[]byte) ([]byte, uint64, error) {
	generation := core.readCache.Generation()
	tipHeight := core.bc.TipHeight()
	targetHeight := tipHeight
	isHistorical := false
	if height != "" {
		inputHeight, err := strconv.ParseUint(height, 0, 64)
		if err != nil {
			return nil, 0, err
		}
		if inputHeight > tipHeight {
			return nil, 0, status.Errorf(codes.InvalidArgument, "requested height %d exceeds tip height %d", inputHeight, tipHeight)
		}
		if inputHeight < tipHeight {
			isHistorical = true
		}
		targetHeight = inputHeight
	}
	key := ReadKey{
		Name:   p.Name(),
		Height: strconv.FormatUint(targetHeight, 10),
		Method: methodName,
		Args:   arguments,
	}
	if d, ok := core.readCache.Get(key.Hash()); ok {
		return d, targetHeight, nil
	}
	if isHistorical && !core.archiveSupported {
		return nil, 0, ErrArchiveNotSupported
	}

	var err error
	if isHistorical {
		ctx, err = core.bc.ContextAtHeight(ctx, targetHeight)
	} else {
		ctx, err = core.bc.Context(ctx)
	}
	if err != nil {
		return nil, 0, err
	}
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    targetHeight,
		BlockTimeStamp: bcCtx.Tip.Timestamp,
	})
	ctx = genesis.WithGenesisContext(
		protocol.WithRegistry(ctx, core.registry),
		core.bc.Genesis(),
	)
	ctx = protocol.WithFeatureCtx(protocol.WithFeatureWithHeightCtx(ctx))

	if isHistorical {
		// old data, wrap to history state reader
		historySR, err := core.sf.WorkingSetAtHeight(ctx, targetHeight)
		if err != nil {
			return nil, 0, err
		}
		defer historySR.Close()
		d, h, err := p.ReadState(ctx, historySR, methodName, arguments...)
		if err == nil {
			key.Height = strconv.FormatUint(h, 10)
			core.readCache.PutIfGeneration(key.Hash(), d, generation)
		}
		return d, h, err
	}
	// TODO: need to distinguish user error and system error
	d, h, err := p.ReadState(ctx, core.sf, methodName, arguments...)
	if err == nil && core.bc.TipHeight() == tipHeight {
		key.Height = strconv.FormatUint(h, 10)
		core.readCache.PutIfGeneration(key.Hash(), d, generation)
	}
	return d, h, err
}

func (core *coreService) getActionsFromIndex(start, count uint64) ([]*iotexapi.ActionInfo, error) {
	return core.getActionsFromIndexWithContext(context.Background(), start, count)
}

func (core *coreService) getActionsFromIndexWithContext(ctx context.Context, start, count uint64) ([]*iotexapi.ActionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	hashes, err := core.indexer.GetActionHashFromIndex(start, count)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	var actionInfo []*iotexapi.ActionInfo
	var responseBytes int
	for i := range hashes {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		act, err := core.getAction(hash.BytesToHash256(hashes[i]), false)
		if err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		if err := addActionResponseBytes(&responseBytes, act); err != nil {
			return nil, err
		}
		actionInfo = append(actionInfo, act)
	}
	return actionInfo, nil
}

// Actions returns actions within the range
func (core *coreService) Actions(start uint64, count uint64) ([]*iotexapi.ActionInfo, error) {
	return core.actionsWithContext(context.Background(), start, count)
}

func (core *coreService) actionsWithContext(ctx context.Context, start uint64, count uint64) ([]*iotexapi.ActionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if err := core.checkActionIndex(); err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, status.Error(codes.InvalidArgument, "count must be greater than zero")
	}
	if count > core.cfg.RangeQueryLimit {
		return nil, status.Error(codes.InvalidArgument, "range exceeds the limit")
	}

	totalActions, err := core.indexer.GetTotalActions()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if start >= totalActions {
		return nil, status.Error(codes.InvalidArgument, "start exceeds the total actions in the block")
	}
	if totalActions == uint64(0) {
		return []*iotexapi.ActionInfo{}, nil
	}
	if count > totalActions-start {
		count = totalActions - start
	}
	if core.indexer != nil {
		return core.getActionsFromIndexWithContext(ctx, start, count)
	}
	// Finding actions in reverse order saves time for querying most recent actions
	reverseStart := totalActions - (start + count)

	var res []*iotexapi.ActionInfo
	var responseBytes int
	var actsList [][]*iotexapi.ActionInfo
	var hit bool
	for height := core.bc.TipHeight(); height >= 1 && count > 0; height-- {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		blk, err := core.dao.GetBlockByHeight(height)
		if err != nil {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		if !hit && reverseStart >= uint64(len(blk.Actions)) {
			reverseStart -= uint64(len(blk.Actions))
			continue
		}
		// now reverseStart < len(blk.Actions), we are going to fetch actions from this block
		hit = true
		acts, err := core.reverseActionsInBlockWithContext(ctx, blk, reverseStart, count, &responseBytes)
		if err != nil {
			return nil, err
		}
		actsList = append(actsList, acts)
		count -= uint64(len(acts))
		reverseStart = 0
	}
	for i := len(actsList) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		res = append(res, actsList[i]...)
	}
	return res, nil
}

// Action returns action by action hash
func (core *coreService) Action(actionHash string, checkPending bool) (*iotexapi.ActionInfo, error) {
	if err := core.checkActionIndex(); err != nil {
		return nil, err
	}
	actHash, err := hash.HexStringToHash256(actionHash)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	act, err := core.getAction(actHash, checkPending)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return act, nil
}

// ActionsByAddress returns all actions associated with an address
func (core *coreService) ActionsByAddress(addr address.Address, start uint64, count uint64) ([]*iotexapi.ActionInfo, error) {
	return core.actionsByAddressWithContext(context.Background(), addr, start, count)
}

func (core *coreService) actionsByAddressWithContext(ctx context.Context, addr address.Address, start uint64, count uint64) ([]*iotexapi.ActionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if err := core.checkActionIndex(); err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, status.Error(codes.InvalidArgument, "count must be greater than zero")
	}
	if count > core.cfg.RangeQueryLimit {
		return nil, status.Error(codes.InvalidArgument, "range exceeds the limit")
	}

	actions, err := core.indexer.GetActionsByAddress(hash.BytesToHash160(addr.Bytes()), start, count)
	if err != nil {
		if errors.Cause(err) == db.ErrBucketNotExist || errors.Cause(err) == db.ErrNotExist {
			// no actions associated with address, return nil
			return nil, nil
		}
		return nil, status.Error(codes.NotFound, err.Error())
	}

	var res []*iotexapi.ActionInfo
	var responseBytes int
	for i := range actions {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		act, err := core.getAction(hash.BytesToHash256(actions[i]), false)
		if err != nil {
			continue
		}
		if err := addActionResponseBytes(&responseBytes, act); err != nil {
			return nil, err
		}
		res = append(res, act)
	}
	return res, nil
}

// BlockHashByBlockHeight returns block hash by block height
func (core *coreService) BlockHashByBlockHeight(blkHeight uint64) (hash.Hash256, error) {
	return core.dao.GetBlockHash(blkHeight)
}

// ActionByActionHash returns action by action hash
func (core *coreService) ActionByActionHash(h hash.Hash256) (*action.SealedEnvelope, *block.Block, uint32, error) {
	if err := core.checkActionIndex(); err != nil {
		return nil, nil, 0, status.Error(codes.NotFound, blockindex.ErrActionIndexNA.Error())
	}

	actIndex, err := core.indexer.GetActionIndex(h[:])
	if err != nil {
		return nil, nil, 0, errors.Wrap(ErrNotFound, err.Error())
	}
	blk, err := core.dao.GetBlockByHeight(actIndex.BlockHeight())
	if err != nil {
		return nil, nil, 0, errors.Wrap(ErrNotFound, err.Error())
	}
	if actIndex.TxNumber() > 0 {
		return blk.Actions[actIndex.TxNumber()-1], blk, actIndex.TxNumber() - 1, nil
	}
	selp, index, err := blk.ActionByHash(h)
	if err != nil {
		return nil, nil, 0, errors.Wrap(ErrNotFound, err.Error())
	}
	return selp, blk, index, nil
}

// PendingActionByActionHash returns action by action hash
func (core *coreService) PendingActionByActionHash(h hash.Hash256) (*action.SealedEnvelope, error) {
	selp, err := core.ap.GetActionByHash(h)
	if err != nil {
		return nil, errors.Wrap(ErrNotFound, err.Error())
	}
	return selp, nil
}

// UnconfirmedActionsByAddress returns all unconfirmed actions in actpool associated with an address
func (core *coreService) UnconfirmedActionsByAddress(address string, start uint64, count uint64) ([]*iotexapi.ActionInfo, error) {
	return core.unconfirmedActionsByAddressWithContext(context.Background(), address, start, count)
}

func (core *coreService) unconfirmedActionsByAddressWithContext(ctx context.Context, address string, start uint64, count uint64) ([]*iotexapi.ActionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if count == 0 {
		return nil, status.Error(codes.InvalidArgument, "count must be greater than zero")
	}
	if count > core.cfg.RangeQueryLimit {
		return nil, status.Error(codes.InvalidArgument, "range exceeds the limit")
	}

	selps := core.ap.GetUnconfirmedActs(address)
	if len(selps) == 0 {
		return []*iotexapi.ActionInfo{}, nil
	}
	if start >= uint64(len(selps)) {
		return nil, status.Error(codes.InvalidArgument, "start exceeds the limit")
	}

	var res []*iotexapi.ActionInfo
	var responseBytes int
	count = min(count, uint64(len(selps))-start)
	for i := start; i < start+count; i++ {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}

		if act, err := core.actionToApiProto(selps[i]); err == nil {
			if err := addActionResponseBytes(&responseBytes, act); err != nil {
				return nil, err
			}
			res = append(res, act)
		}
	}
	return res, nil
}

// BlockByHash returns the block and its receipt from block hash
func (core *coreService) BlockByHash(blkHash string) (*apitypes.BlockWithReceipts, error) {
	if err := core.checkActionIndex(); err != nil {
		return nil, err
	}
	hash, err := hash.HexStringToHash256(blkHash)
	if err != nil {
		return nil, err
	}
	blk, err := core.dao.GetBlock(hash)
	if err != nil {
		return nil, errors.Wrap(ErrNotFound, err.Error())
	}
	receipts, err := core.dao.GetReceipts(blk.Height())
	if err != nil {
		return nil, errors.Wrap(ErrNotFound, err.Error())
	}
	return &apitypes.BlockWithReceipts{
		Block:    blk,
		Receipts: receipts,
	}, nil
}

// RangeQueryLimit returns the maximum number of blocks per range query.
func (core *coreService) RangeQueryLimit() uint64 {
	return core.cfg.RangeQueryLimit
}

// BlockByHeightRange returns blocks within the height range
//
// Every returned block and its receipts stay in memory together. Callers that
// only need a small per-block summary should use BlockMetasByIndex or
// forEachBlockInHeightRange instead.
func (core *coreService) BlockByHeightRange(start uint64, count uint64) ([]*apitypes.BlockWithReceipts, error) {
	res := make([]*apitypes.BlockWithReceipts, 0)
	if err := core.forEachBlockInHeightRange(start, count, func(blkStore *apitypes.BlockWithReceipts) {
		res = append(res, blkStore)
	}); err != nil {
		return nil, err
	}
	return res, nil
}

// BlockMetasByIndex returns the metadata of blocks within the height range.
//
// It validates and clamps the range exactly like BlockByHeightRange, but loads
// a single block with its receipts at a time and keeps only the derived
// BlockMeta, so peak memory is one block instead of the whole range.
func (core *coreService) BlockMetasByIndex(start uint64, count uint64) ([]*iotextypes.BlockMeta, error) {
	var res []*iotextypes.BlockMeta
	if err := core.forEachBlockInHeightRange(start, count, func(blkStore *apitypes.BlockWithReceipts) {
		res = append(res, generateBlockMeta(blkStore))
	}); err != nil {
		return nil, err
	}
	return res, nil
}

// forEachBlockInHeightRange loads the blocks in [start, start+count), clamped
// to the tip height, one at a time in ascending height order and passes each to
// fn. It keeps no reference to a block once fn returns, so unless fn retains
// it, the block and its receipts are collectable before the next one is loaded.
func (core *coreService) forEachBlockInHeightRange(start uint64, count uint64, fn func(*apitypes.BlockWithReceipts)) error {
	if count == 0 {
		return errors.Wrap(errInvalidFormat, "count must be greater than zero")
	}
	if count > core.cfg.RangeQueryLimit {
		return errors.Wrap(errInvalidFormat, "range exceeds the limit")
	}

	tipHeight := core.bc.TipHeight()
	if start > tipHeight {
		return errors.Wrap(errInvalidFormat, "start height should not exceed tip height")
	}
	for height := start; height <= tipHeight && count > 0; height++ {
		blkStore, err := core.getBlockByHeight(height)
		if err != nil {
			return err
		}
		fn(blkStore)
		count--
	}
	return nil
}

// BlockByHeight returns the block and its receipt from block height
func (core *coreService) BlockByHeight(height uint64) (*apitypes.BlockWithReceipts, error) {
	return core.getBlockByHeight(height)
}

func (core *coreService) getBlockByHeight(height uint64) (*apitypes.BlockWithReceipts, error) {
	if height > core.bc.TipHeight() {
		return nil, ErrNotFound
	}
	blk, err := core.dao.GetBlockByHeight(height)
	if err != nil {
		return nil, errors.Wrap(ErrNotFound, err.Error())
	}
	receipts := []*action.Receipt{}
	if blk.Height() > 0 {
		var err error
		receipts, err = core.dao.GetReceipts(height)
		if err != nil {
			return nil, errors.Wrap(ErrNotFound, err.Error())
		}
	}
	return &apitypes.BlockWithReceipts{
		Block:    blk,
		Receipts: receipts,
	}, nil
}

func (core *coreService) BlobSidecarsByHeight(height uint64) ([]*apitypes.BlobSidecarResult, error) {
	res := make([]*apitypes.BlobSidecarResult, 0)
	blobs, txHashes, err := core.getBlobSidecars(height)
	if err != nil {
		return nil, err
	}
	header, err := core.bc.BlockHeaderByHeight(height)
	if err != nil {
		return nil, err
	}
	blkHash := header.HashBlock()
	blokHashComm := common.BytesToHash(blkHash[:])
	for i, blob := range blobs {
		_, _, index, err := core.ActionByActionHash(txHashes[i])
		if err != nil {
			return nil, err
		}
		res = append(res, &apitypes.BlobSidecarResult{
			BlobSidecar: blob,
			BlockNumber: height,
			BlockHash:   blokHashComm,
			TxIndex:     uint64(index),
			TxHash:      common.BytesToHash(txHashes[i][:]),
		})
	}
	return res, nil
}

func (core *coreService) getBlobSidecars(height uint64) ([]*types.BlobTxSidecar, []hash.Hash256, error) {
	blobs, txHashStr, err := core.dao.GetBlobsByHeight(height)
	switch errors.Cause(err) {
	case nil:
	case db.ErrNotExist:
		return nil, nil, errors.Wrapf(ErrNotFound, "failed to find blobs by height %d", height)
	default:
		return nil, nil, err
	}
	txHashes := make([]hash.Hash256, 0)
	for _, hashStr := range txHashStr {
		txHash, err := hash.HexStringToHash256(hashStr)
		if err != nil {
			return nil, nil, err
		}
		txHashes = append(txHashes, txHash)
	}
	return blobs, txHashes, nil
}

func (core *coreService) getGravityChainStartHeight(epochHeight uint64) (uint64, error) {
	gravityChainStartHeight := epochHeight
	if pp := poll.FindProtocol(core.registry); pp != nil {
		methodName := []byte("GetGravityChainStartHeight")
		arguments := [][]byte{[]byte(strconv.FormatUint(epochHeight, 10))}
		data, _, err := core.readState(context.Background(), pp, "", methodName, arguments...)
		if err != nil {
			return 0, err
		}
		if len(data) == 0 {
			return 0, nil
		}
		if gravityChainStartHeight, err = strconv.ParseUint(string(data), 10, 64); err != nil {
			return 0, err
		}
	}
	return gravityChainStartHeight, nil
}

func senderAddressString(selp *action.SealedEnvelope) string {
	if sender := selp.SenderAddress(); sender != nil {
		return sender.String()
	}
	return ""
}

func actionGasFee(selp *action.SealedEnvelope, receipt *action.Receipt) *big.Int {
	if receipt == nil {
		return big.NewInt(0)
	}
	gasPrice := selp.GasPrice()
	if receipt.EffectiveGasPrice != nil {
		gasPrice = receipt.EffectiveGasPrice
	}
	if gasPrice == nil {
		return big.NewInt(0)
	}
	return new(big.Int).Mul(gasPrice, new(big.Int).SetUint64(receipt.GasConsumed))
}

func (core *coreService) committedAction(selp *action.SealedEnvelope, blkHash hash.Hash256, blkHeight uint64) (*iotexapi.ActionInfo, error) {
	actHash, err := selp.Hash()
	if err != nil {
		return nil, err
	}
	header, err := core.dao.Header(blkHash)
	if err != nil {
		return nil, err
	}
	senderStr := senderAddressString(selp)
	receipts, err := core.dao.GetReceipts(blkHeight)
	if err != nil {
		return nil, err
	}
	receipt := filterReceipts(receipts, actHash)
	if receipt == nil {
		return nil, errors.Wrapf(ErrNotFound, "failed to find receipt for action %x", actHash)
	}

	gas := actionGasFee(selp, receipt)
	return &iotexapi.ActionInfo{
		Action:    selp.Proto(),
		ActHash:   hex.EncodeToString(actHash[:]),
		BlkHash:   hex.EncodeToString(blkHash[:]),
		BlkHeight: header.Height(),
		Sender:    senderStr,
		GasFee:    gas.String(),
		Timestamp: header.BlockHeaderCoreProto().Timestamp,
	}, nil
}

func (core *coreService) actionToApiProto(selp *action.SealedEnvelope) (*iotexapi.ActionInfo, error) {
	actHash, err := selp.Hash()
	if err != nil {
		return nil, err
	}
	if container, ok := selp.Envelope.(action.TxContainer); ok {
		ctx, err := core.bc.Context(context.Background())
		if err != nil {
			return nil, err
		}
		// selp may be the actpool's own object: unfold a copy
		cloned := *selp
		selp = &cloned
		if err := container.Unfold(selp, ctx, core.checkContract); err != nil {
			return nil, err
		}
	}
	return &iotexapi.ActionInfo{
		Action:    selp.Proto(),
		ActHash:   hex.EncodeToString(actHash[:]),
		BlkHash:   hex.EncodeToString(hash.ZeroHash256[:]),
		BlkHeight: 0,
		Sender:    senderAddressString(selp),
		Timestamp: nil,
		Index:     0,
	}, nil
}

func (core *coreService) getAction(actHash hash.Hash256, checkPending bool) (*iotexapi.ActionInfo, error) {
	selp, blk, actIndex, err := core.ActionByActionHash(actHash)
	if err == nil {
		act, err := core.committedAction(selp, blk.HashBlock(), blk.Height())
		if err != nil {
			return nil, err
		}
		act.Index = actIndex
		return act, nil
	}
	// Try to fetch pending action from actpool
	if checkPending {
		selp, err = core.ap.GetActionByHash(actHash)
	}
	if err != nil {
		return nil, err
	}
	return core.actionToApiProto(selp)
}

func (core *coreService) checkContract(ctx context.Context, to *common.Address) (bool, bool, bool, error) {
	if to == nil {
		return true, false, false, nil
	}
	var (
		addr, _ = address.FromBytes(to.Bytes())
		ioAddr  = addr.String()
	)
	if ioAddr == address.StakingProtocolAddr {
		return false, true, false, nil
	}
	if ioAddr == address.RewardingProtocol {
		return false, false, true, nil
	}
	sender, err := accountutil.AccountState(ctx, core.sf, addr)
	if err != nil {
		return false, false, false, errors.Wrapf(err, "failed to get account of %s", to.Hex())
	}
	return sender.IsContract(), false, false, nil
}

func (core *coreService) reverseActionsInBlock(blk *block.Block, reverseStart, count uint64) []*iotexapi.ActionInfo {
	var responseBytes int
	res, _ := core.reverseActionsInBlockWithContext(context.Background(), blk, reverseStart, count, &responseBytes)
	return res
}

func (core *coreService) reverseActionsInBlockWithContext(ctx context.Context, blk *block.Block, reverseStart, count uint64, responseBytes *int) ([]*iotexapi.ActionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	h := blk.HashBlock()
	blkHash := hex.EncodeToString(h[:])
	blkHeight := blk.Height()

	size := uint64(len(blk.Actions))
	if reverseStart >= size || count == 0 {
		return nil, nil
	}
	start := uint64(0)
	if size-reverseStart > count {
		start = size - (reverseStart + count)
	}
	end := size - 1 - reverseStart
	res := make([]*iotexapi.ActionInfo, 0, end-start+1)
	receipts, err := core.dao.GetReceipts(blkHeight)
	if err != nil {
		log.Logger("api").Debug("Skipping action due to failing to get receipt", zap.Error(err))
		return nil, nil
	}
	receiptMap := make(map[hash.Hash256]*action.Receipt, len(receipts))
	for _, receipt := range receipts {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}

		receiptMap[receipt.ActionHash] = receipt
	}
	for idx := start; idx <= end; idx++ {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}

		selp := blk.Actions[idx]
		actHash, err := selp.Hash()
		if err != nil {
			log.Logger("api").Debug("Skipping action due to hash error", zap.Error(err))
			continue
		}
		receipt, ok := receiptMap[actHash]
		if !ok {
			log.Logger("api").With(zap.String("actionHash", hex.EncodeToString(actHash[:]))).Debug("Skipping action due to failing to get receipt")
			continue
		}
		gas := actionGasFee(selp, receipt)
		act := &iotexapi.ActionInfo{
			Action:    selp.Proto(),
			ActHash:   hex.EncodeToString(actHash[:]),
			BlkHash:   blkHash,
			Timestamp: blk.Header.BlockHeaderCoreProto().Timestamp,
			BlkHeight: blkHeight,
			Sender:    senderAddressString(selp),
			GasFee:    gas.String(),
			Index:     uint32(idx),
		}
		if err := addActionResponseBytes(responseBytes, act); err != nil {
			return nil, err
		}
		res = append(res, act)
	}
	return res, nil
}

func (core *coreService) LogsInBlockByHash(filter *logfilter.LogFilter, blockHash hash.Hash256) ([]*action.Log, error) {
	blkHeight, err := core.dao.GetBlockHeight(blockHash)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid block hash")
	}
	return core.logsInBlock(filter, blkHeight)
}

func (core *coreService) logsInBlock(filter *logfilter.LogFilter, blockNumber uint64) ([]*action.Log, error) {
	logBloomFilter, err := core.bfIndexer.BlockFilterByHeight(blockNumber)
	if err != nil {
		return nil, err
	}

	if !filter.ExistInBloomFilterv2(logBloomFilter) {
		return []*action.Log{}, nil
	}

	receipts, err := core.dao.GetReceipts(blockNumber)
	if err != nil {
		return nil, err
	}

	return filter.MatchLogs(receipts), nil
}

// LogsInRange filter logs among [start, end] blocks
func (core *coreService) LogsInRange(filter *logfilter.LogFilter, start, end, paginationSize uint64) ([]*action.Log, []hash.Hash256, error) {
	return core.LogsInRangeWithContext(context.Background(), filter, start, end, paginationSize)
}

// LogsInRangeWithContext stops scanning when the requesting client leaves.
func (core *coreService) LogsInRangeWithContext(ctx context.Context, filter *logfilter.LogFilter, start, end, paginationSize uint64) ([]*action.Log, []hash.Hash256, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	start, end, err := core.correctQueryRange(start, end)
	if err != nil {
		return nil, nil, err
	}
	if end > start+core.cfg.RangeQueryLimit {
		return nil, nil, status.Error(codes.InvalidArgument, "range exceeds the limit")
	}
	// getLogs via range Blooom filter [start, end]
	var blockNumbers []uint64
	if indexer, ok := core.bfIndexer.(interface {
		FilterBlocksInRangeWithContext(context.Context, *logfilter.LogFilter, uint64, uint64, uint64) ([]uint64, error)
	}); ok {
		blockNumbers, err = indexer.FilterBlocksInRangeWithContext(ctx, filter, start, end, paginationSize)
	} else {
		blockNumbers, err = core.bfIndexer.FilterBlocksInRange(filter, start, end, paginationSize)
	}
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	logs := []*action.Log{}
	hashes := []hash.Hash256{}
	if paginationSize > 0 {
		var returnedBytes int
		for _, height := range blockNumbers {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			logsInBlock, err := core.logsInBlock(filter, height)
			if err != nil {
				return nil, nil, err
			}
			blkHash, err := core.dao.GetBlockHash(height)
			if err != nil {
				return nil, nil, err
			}
			for _, entry := range logsInBlock {
				size := proto.Size(entry.ConvertToLogPb())
				if len(logs) >= maxLogsPerQuery || returnedBytes+size > maxLogBytesPerQuery {
					return nil, nil, status.Errorf(codes.InvalidArgument, "query returned more than %d logs or %d bytes; narrow the block range", maxLogsPerQuery, maxLogBytesPerQuery)
				}
				returnedBytes += size
				logs = append(logs, entry)
				hashes = append(hashes, blkHash)
				if uint64(len(logs)) >= paginationSize {
					return logs, hashes, nil
				}
			}
		}
		return logs, hashes, nil
	}
	if len(blockNumbers) == 0 {
		return logs, hashes, nil
	}
	logsInBlk := make([][]*action.Log, len(blockNumbers))
	HashInBlk := make([]hash.Hash256, len(blockNumbers))
	jobs := make(chan jobDesc, len(blockNumbers))
	eg, scanCtx := errgroup.WithContext(ctx)
	for i, v := range blockNumbers {
		jobs <- jobDesc{i, v}
	}
	close(jobs)
	var logCount, logBytes atomic.Int64
	for w := 0; w < _workerNumbers; w++ {
		eg.Go(func() error {
			for {
				select {
				case <-scanCtx.Done():
					return scanCtx.Err()
				default:
					job, ok := <-jobs
					if !ok {
						return nil
					}
					logsInBlock, err := core.logsInBlock(filter, job.blkNum)
					if err != nil {
						return err
					}
					// errgroup records this error before canceling the other workers.
					if logCount.Add(int64(len(logsInBlock))) > maxLogsPerQuery {
						return status.Errorf(codes.InvalidArgument, "query returned more than %d logs or %d bytes; narrow the block range", maxLogsPerQuery, maxLogBytesPerQuery)
					}
					for _, entry := range logsInBlock {
						if logBytes.Add(int64(proto.Size(entry.ConvertToLogPb()))) > maxLogBytesPerQuery {
							return status.Errorf(codes.InvalidArgument, "query returned more than %d logs or %d bytes; narrow the block range", maxLogsPerQuery, maxLogBytesPerQuery)
						}
					}
					blkHash, err := core.dao.GetBlockHash(job.blkNum)
					if err != nil {
						return err
					}
					logsInBlk[job.idx] = logsInBlock
					HashInBlk[job.idx] = blkHash
				}
			}
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, nil, err
	}

	for i := range blockNumbers {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		for _, entry := range logsInBlk[i] {
			logs = append(logs, entry)
			hashes = append(hashes, HashInBlk[i])
		}
	}

	return logs, hashes, nil
}

func (core *coreService) correctQueryRange(start, end uint64) (uint64, uint64, error) {
	bfTipHeight, err := core.bfIndexer.Height()
	if err != nil {
		return 0, 0, err
	}
	if start == 0 {
		start = bfTipHeight
	}
	if end == 0 {
		end = bfTipHeight
	}
	if start > end {
		return 0, 0, errors.New("invalid start or end height")
	}
	if start > bfTipHeight {
		return 0, 0, errors.Errorf("start block %d > tip height %d", start, bfTipHeight)
	}
	if end > bfTipHeight {
		end = bfTipHeight
	}
	return start, end, nil
}

// EstimateGasForNonExecution estimates action gas except execution
func (core *coreService) EstimateGasForNonExecution(actType action.Action) (uint64, error) {
	act, ok := actType.(intrinsicGasCalculator)
	if !ok {
		return 0, errors.Errorf("invalid action type not supported")
	}
	return act.IntrinsicGas()
}

// EstimateMigrateStakeGasConsumption estimates gas consumption for migrate stake action
func (core *coreService) EstimateMigrateStakeGasConsumption(ctx context.Context, ms *action.MigrateStake, caller address.Address) (uint64, []byte, error) {
	return core.estimateMigrateStakeGasConsumptionAt(ctx, ms, caller, core.bc.TipHeight())
}

func (core *coreService) EstimateMigrateStakeGasConsumptionAt(ctx context.Context, ms *action.MigrateStake, caller address.Address, height uint64) (uint64, []byte, error) {
	if height == 0 {
		height = core.bc.TipHeight()
	}
	return core.estimateMigrateStakeGasConsumptionAt(ctx, ms, caller, height)
}

func (core *coreService) estimateMigrateStakeGasConsumptionAt(ctx context.Context, ms *action.MigrateStake, caller address.Address, height uint64) (uint64, []byte, error) {
	g := core.bc.Genesis()
	header, err := core.bc.BlockHeaderByHeight(height)
	if err != nil {
		return 0, nil, err
	}
	zeroAddr, err := address.FromString(address.ZeroAddress)
	if err != nil {
		return 0, nil, err
	}
	ctx, err = core.bc.ContextAtHeight(ctx, height)
	if err != nil {
		return 0, nil, err
	}
	tip := protocol.MustGetBlockchainCtx(ctx).Tip
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    header.Height() + 1,
		BlockTimeStamp: header.Timestamp().Add(g.BlockInterval),
		GasLimit:       g.BlockGasLimitByHeight(header.Height() + 1),
		Producer:       zeroAddr,
		BaseFee:        protocol.CalcBaseFee(g.Blockchain, &tip),
		ExcessBlobGas:  protocol.CalcExcessBlobGasForHeight(g.Blockchain, header.Height()+1, header.ExcessBlobGas(), header.BlobGasUsed()),
	})
	ctx = protocol.WithFeatureCtx(ctx)
	exec, err := staking.FindProtocol(core.registry).ConstructExecution(ctx, ms, 0, 0, new(big.Int), core.sf)
	if err != nil {
		return 0, nil, err
	}
	gas, retval, err := core.EstimateExecutionGasConsumption(ctx, exec, caller, protocol.WithSimulatePreOpt(func(sm protocol.StateManager) error {
		// add amount to the sender account
		sender, err := accountutil.LoadAccount(sm, caller)
		if err != nil {
			return err
		}
		if err = sender.AddBalance(exec.Value()); err != nil {
			return err
		}
		return accountutil.StoreAccount(sm, caller, sender)
	}))
	if err != nil {
		return 0, retval, err
	}
	intrinsicGas, err := ms.IntrinsicGas()
	if err != nil {
		return 0, retval, err
	}
	return gas + intrinsicGas, retval, nil
}

// EstimateExecutionGasConsumption estimates gas consumption for execution action
func (core *coreService) EstimateExecutionGasConsumption(ctx context.Context, elp action.Envelope, callerAddr address.Address, opts ...protocol.SimulateOption) (uint64, []byte, error) {
	return core.estimateExecutionGasConsumptionAt(ctx, elp, callerAddr, 0, opts...)
}

func (core *coreService) EstimateExecutionGasConsumptionAt(ctx context.Context, elp action.Envelope, callerAddr address.Address, height uint64, opts ...protocol.SimulateOption) (uint64, []byte, error) {
	return core.estimateExecutionGasConsumptionAt(ctx, elp, callerAddr, height, opts...)
}

func (core *coreService) estimateExecutionGasConsumptionAt(ctx context.Context, elp action.Envelope, callerAddr address.Address, height uint64, opts ...protocol.SimulateOption) (uint64, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, defaultSimulationTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	var (
		g             = core.bc.Genesis()
		blockGasLimit = g.BlockGasLimitByHeight(core.bc.TipHeight())
	)
	if height != 0 {
		blockGasLimit = g.BlockGasLimitByHeight(height)
	}
	elp.SetGas(blockGasLimit)
	enough, receipt, retval, err := core.isGasLimitEnough(ctx, callerAddr, elp, height, opts...)
	if err != nil {
		return 0, nil, simulationError(err)
	}
	if !enough {
		if receipt.Status == uint64(iotextypes.ReceiptStatus_ErrExecutionReverted) {
			if len(receipt.ExecutionRevertMsg()) > 0 {
				return 0, retval, status.Errorf(codes.InvalidArgument, "execution simulation is reverted due to the reason: %s", receipt.ExecutionRevertMsg())
			}
			return 0, retval, status.Error(codes.InvalidArgument, "execution reverted")
		}
		return 0, retval, status.Error(codes.Internal, fmt.Sprintf("execution simulation failed: status = %d", receipt.Status))
	}
	estimatedGas := receipt.GasConsumed
	elp.SetGas(estimatedGas)
	enough, _, _, err = core.isGasLimitEnough(ctx, callerAddr, elp, height, opts...)
	if err != nil && !isGasTooLowError(err) {
		return 0, nil, status.Error(codes.Internal, err.Error())
	}
	if !enough {
		low, high := estimatedGas, blockGasLimit
		estimatedGas = high
		for low <= high {
			if err := ctx.Err(); err != nil {
				return 0, nil, err
			}
			mid := (low + high) / 2
			elp.SetGas(mid)
			enough, _, _, err = core.isGasLimitEnough(ctx, callerAddr, elp, height, opts...)
			if err != nil && !isGasTooLowError(err) {
				return 0, nil, status.Error(codes.Internal, err.Error())
			}
			if enough {
				estimatedGas = mid
				high = mid - 1
			} else {
				low = mid + 1
			}
		}
	}

	return estimatedGas, nil, nil
}

func (core *coreService) isGasLimitEnough(
	ctx context.Context,
	caller address.Address,
	elp action.Envelope,
	height uint64,
	opts ...protocol.SimulateOption,
) (bool, *action.Receipt, []byte, error) {
	ctx, span := tracer.NewSpan(ctx, "Server.isGasLimitEnough")
	defer span.End()
	var (
		ret     []byte
		receipt *action.Receipt
		err     error
	)
	if height == 0 {
		ret, receipt, err = core.simulateExecution(ctx, core.bc.TipHeight(), true, caller, elp, opts...)
	} else {
		ret, receipt, err = core.simulateExecution(ctx, height, true, caller, elp, opts...)
	}
	if err != nil {
		return false, nil, nil, err
	}
	return receipt.Status == uint64(iotextypes.ReceiptStatus_Success), receipt, ret, nil
}

func (core *coreService) getProductivityByEpoch(
	rp *rolldpos.Protocol,
	epochNum uint64,
	tipHeight uint64,
	abps state.CandidateList,
) (uint64, map[string]uint64, error) {
	num, produce, err := rp.ProductivityByEpoch(epochNum, tipHeight, func(start uint64, end uint64) (map[string]uint64, error) {
		return blockchain.Productivity(core.bc, start, end)
	})
	if err != nil {
		return 0, nil, status.Error(codes.NotFound, err.Error())
	}
	// check if there is any active block producer who didn't prodcue any block
	for _, abp := range abps {
		if _, ok := produce[abp.Address]; !ok {
			produce[abp.Address] = 0
		}
	}
	return num, produce, nil
}

func (core *coreService) checkActionIndex() error {
	if core.indexer == nil {
		return errors.New("no action index")
	}
	return nil
}

func (core *coreService) getProtocolAccount(ctx context.Context, addr, height string) (*iotextypes.AccountMeta, *iotextypes.BlockIdentifier, error) {
	span := tracer.SpanFromContext(ctx)
	defer span.End()
	var (
		balance string
		out     *iotexapi.ReadStateResponse
		err     error
	)
	switch addr {
	case address.RewardingPoolAddr, address.RewardingProtocol:
		if out, err = core.ReadState("rewarding", height, []byte("TotalBalance"), nil); err != nil {
			return nil, nil, err
		}
		val, ok := new(big.Int).SetString(string(out.GetData()), 10)
		if !ok {
			return nil, nil, errors.New("balance convert error")
		}
		balance = val.String()
	case address.StakingBucketPoolAddr, address.StakingProtocolAddr:
		methodName, err := proto.Marshal(&iotexapi.ReadStakingDataMethod{
			Method: iotexapi.ReadStakingDataMethod_TOTAL_STAKING_AMOUNT,
		})
		if err != nil {
			return nil, nil, err
		}
		arg, err := proto.Marshal(&iotexapi.ReadStakingDataRequest{
			Request: &iotexapi.ReadStakingDataRequest_TotalStakingAmount_{
				TotalStakingAmount: &iotexapi.ReadStakingDataRequest_TotalStakingAmount{},
			},
		})
		if err != nil {
			return nil, nil, err
		}
		if out, err = core.ReadState("staking", height, methodName, [][]byte{arg}); err != nil {
			return nil, nil, err
		}
		acc := iotextypes.AccountMeta{}
		if err := proto.Unmarshal(out.GetData(), &acc); err != nil {
			return nil, nil, errors.Wrap(err, "failed to unmarshal account meta")
		}
		balance = acc.GetBalance()
	default:
		return nil, nil, errors.Errorf("invalid address %s", addr)
	}
	return &iotextypes.AccountMeta{
		Address: addr,
		Balance: balance,
	}, out.GetBlockIdentifier(), nil
}

// ActionsInActPool returns all Transaction Identifiers in the actpool
func (core *coreService) ActionsInActPool(actHashes []string) ([]*action.SealedEnvelope, error) {
	if len(actHashes) > maxActPoolActions {
		return nil, status.Error(codes.InvalidArgument, "too many action hashes")
	}
	var ret []*action.SealedEnvelope
	if len(actHashes) == 0 {
		for _, sealeds := range core.ap.PendingActionMap() {
			remaining := maxActPoolActions - len(ret)
			if len(sealeds) > remaining {
				sealeds = sealeds[:remaining]
			}
			ret = append(ret, sealeds...)
			if len(ret) == maxActPoolActions {
				break
			}
		}
		return ret, nil
	}

	seen := make(map[hash.Hash256]struct{}, len(actHashes))
	for _, hashStr := range actHashes {
		hs, err := hash.HexStringToHash256(hashStr)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[hs]; ok {
			continue
		}
		seen[hs] = struct{}{}
		sealed, err := core.ap.GetActionByHash(hs)
		if err != nil {
			return nil, err
		}
		ret = append(ret, sealed)
	}
	return ret, nil
}

// Genesis returns the genesis of the chain
func (core *coreService) Genesis() genesis.Genesis {
	return core.bc.Genesis()
}

// EVMNetworkID returns the network id of evm
func (core *coreService) EVMNetworkID() uint32 {
	return core.bc.EvmNetworkID()
}

// ChainID returns the chain id of evm
func (core *coreService) ChainID() uint32 {
	return core.bc.ChainID()
}

// ReadContractStorage reads contract's storage
func (core *coreService) ReadContractStorage(ctx context.Context, addr address.Address, key []byte) ([]byte, error) {
	ctx, err := core.bc.Context(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	ws, err := core.sf.WorkingSet(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	// on an erigon archive node the working set holds a read-only DB transaction
	defer ws.Close()
	return evm.ReadContractStorage(ctx, ws, addr, key)
}

func (core *coreService) ReadContractStorageAt(ctx context.Context, addr address.Address, key []byte, height uint64) ([]byte, error) {
	ctx, ws, err := core.workingSetAt(ctx, height)
	if err != nil {
		// workingSetAt returns a nil ws on error (e.g. a historical read on a
		// non-archive node now returns ErrNotSupported); guard the deferred
		// Close against a nil-pointer panic.
		return nil, err
	}
	defer ws.Close()
	state, err := accountutil.AccountState(ctx, ws, addr)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if !state.IsContract() {
		return nil, nil
	}
	return evm.ReadContractStorage(ctx, ws, addr, key)
}

func (core *coreService) ReceiveBlock(blk *block.Block) error {
	core.readCache.Clear()
	return core.chainListener.ReceiveBlock(blk)
}

func (core *coreService) SimulateExecution(ctx context.Context, addr address.Address, elp action.Envelope) ([]byte, *action.Receipt, error) {
	var (
		g             = core.bc.Genesis()
		tipHeight     = core.bc.TipHeight()
		blockGasLimit = g.BlockGasLimitByHeight(tipHeight + 1)
	)
	elp.SetGas(blockGasLimit)
	return core.simulateExecution(ctx, tipHeight, false, addr, elp)
}

// SyncingProgress returns the syncing status of node
func (core *coreService) SyncingProgress() (uint64, uint64, uint64) {
	startingHeight, currentHeight, targetHeight, _ := core.bs.SyncStatus()
	return startingHeight, currentHeight, targetHeight
}

// TraceTransaction returns the trace result of transaction
func (core *coreService) TraceTransaction(ctx context.Context, actHash string, config *tracers.TraceConfig) ([]byte, *action.Receipt, any, error) {
	actInfo, err := core.Action(util.Remove0xPrefix(actHash), false)
	if err != nil {
		return nil, nil, nil, err
	}
	act, err := (&action.Deserializer{}).SetEvmNetworkID(core.EVMNetworkID()).ActionToSealedEnvelope(actInfo.Action)
	if err != nil {
		return nil, nil, nil, err
	}
	if _, ok := act.Action().(*action.Execution); !ok {
		return nil, nil, nil, errors.New("the type of action is not supported")
	}
	if actInfo.BlkHeight == 0 {
		return nil, nil, nil, status.Error(codes.InvalidArgument, "tracing genesis block is not supported")
	}
	blk, err := core.dao.GetBlockByHeight(actInfo.BlkHeight)
	if err != nil {
		return nil, nil, nil, err
	}
	// Hold a trace slot before the historical working set is built and the
	// preceding actions are replayed: that replay is the expensive part of the
	// request, so it must count against the same bound as the trace itself.
	// The slot is shared by every transport (HTTP, WS, gRPC) and released when
	// the request ends.
	release, err := acquireTraceSlot()
	if err != nil {
		return nil, nil, nil, err
	}
	defer release()
	preActs := make([]*action.SealedEnvelope, 0)
	hash, err := act.Hash()
	if err != nil {
		return nil, nil, nil, errors.Wrap(err, "failed to hash action")
	}
	for i := range blk.Actions {
		shash, err := blk.Actions[i].Hash()
		if err != nil {
			return nil, nil, nil, errors.Wrap(err, "failed to hash action")
		}
		if bytes.Equal(shash[:], hash[:]) {
			break
		}
		preActs = append(preActs, blk.Actions[i])
	}
	// generate the working set just before the target action
	// Populate bcCtx.Tip from parent block H-1 to match ValidateBlock / MintNewBlock / traceBlock.
	ctx, err = core.bc.ContextAtHeight(ctx, actInfo.BlkHeight-1)
	if err != nil {
		return nil, nil, nil, err
	}
	g := core.bc.Genesis()
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    blk.Height(),
		BlockTimeStamp: blk.Timestamp(),
		GasLimit:       g.BlockGasLimitByHeight(blk.Height()),
		Producer:       blk.PublicKey().Address(),
		BaseFee:        blk.BaseFee(),
		ExcessBlobGas:  blk.ExcessBlobGas(),
		Simulate:       true,
	})
	// a trace replay: bound the scrypt precompile (see evm.WithTraceReplayCtx)
	ctx = evm.WithTraceReplayCtx(ctx)
	ctx = protocol.WithRegistry(ctx, core.registry)
	ctx = protocol.WithFeatureCtx(ctx)
	ws, err := core.replayPrecedingActs(ctx, config, actInfo.BlkHeight, preActs)
	if err != nil {
		return nil, nil, nil, err
	}
	defer ws.Close()
	intrinsicGas, err := act.IntrinsicGas()
	if err != nil {
		return nil, nil, nil, err
	}
	caller, err := resolveTraceCaller(act)
	if err != nil {
		return nil, nil, nil, err
	}
	ctx = protocol.WithActionCtx(
		ctx,
		protocol.ActionCtx{
			Caller:       caller,
			ActionHash:   hash,
			GasPrice:     act.GasPrice(),
			IntrinsicGas: intrinsicGas,
			Nonce:        act.Nonce(),
		},
	)
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	retval, receipt, tracer, err := core.traceTxLocked(ctx, new(tracers.Context), config, func(ctx context.Context) ([]byte, *action.Receipt, error) {
		ctx = evm.WithHelperCtx(ctx, evm.HelperContext{
			GetBlockHash:   bcCtx.GetBlockHash,
			GetBlockTime:   bcCtx.GetBlockTime,
			DepositGasFunc: rewarding.DepositGas,
		})
		tErr := evm.TraceStart(ctx, ws, act.Envelope)
		if tErr != nil {
			log.L().Warn("failed to start trace", zap.Error(tErr))
		}
		retval, receipt, err := evm.ExecuteContract(ctx, ws, act)
		if tErr == nil {
			evm.TraceEnd(ctx, receipt)
		}
		return retval, receipt, err
	})
	return retval, receipt, tracer, err
}

// TraceCall returns the trace result of call
func (core *coreService) TraceCall(ctx context.Context,
	callerAddr address.Address,
	height uint64,
	contractAddress string,
	nonce uint64,
	amount *big.Int,
	gasLimit uint64,
	data []byte,
	config *tracers.TraceConfig) ([]byte, *action.Receipt, any, error) {
	if height == 0 {
		height = core.bc.TipHeight()
	}
	var (
		g             = core.bc.Genesis()
		blockGasLimit = g.BlockGasLimitByHeight(height + 1)
	)
	if gasLimit == 0 {
		gasLimit = blockGasLimit
	}
	ctx, err := core.bc.ContextAtHeight(ctx, height)
	if err != nil {
		return nil, nil, nil, err
	}
	// the tracer setup reads the chain config from the block context, so
	// provide the next block that evm.SimulateExecution runs the call in;
	// otherwise the tracer and the execution can disagree on the fork rules
	// right before a fork
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, traceCallBlockCtx(g, &bcCtx.Tip)))
	elp := (&action.EnvelopeBuilder{}).SetAction(action.NewExecution(contractAddress, amount, data)).
		SetGasLimit(gasLimit).Build()
	return core.traceTx(ctx, new(tracers.Context), config, func(ctx context.Context) ([]byte, *action.Receipt, error) {
		return core.simulateExecution(ctx, height, true, callerAddr, elp)
	})
}

// traceCallBlockCtx returns the block a TraceCall runs in: the block after
// tip, with the height, timestamp, base fee and excess blob gas that
// evm.SimulateExecution gives it.
func traceCallBlockCtx(g genesis.Genesis, tip *protocol.TipInfo) protocol.BlockCtx {
	return protocol.BlockCtx{
		BlockHeight:    tip.Height + 1,
		BlockTimeStamp: tip.Timestamp.Add(g.BlockInterval),
		BaseFee:        protocol.CalcBaseFee(g.Blockchain, tip),
		ExcessBlobGas:  protocol.CalcExcessBlobGasForHeight(g.Blockchain, tip.Height+1, tip.ExcessBlobGas, tip.BlobGasUsed),
	}
}

func (core *coreService) TraceBlockByNumber(ctx context.Context, height uint64, config *tracers.TraceConfig) ([][]byte, []*action.Receipt, any, error) {
	blk, err := core.dao.GetBlockByHeight(height)
	if err != nil {
		return nil, nil, nil, err
	}
	return core.traceBlock(ctx, blk, config)
}

func (core *coreService) TraceBlockByHash(ctx context.Context, blkHash string, config *tracers.TraceConfig) ([][]byte, []*action.Receipt, any, error) {
	h, err := hash.HexStringToHash256(util.Remove0xPrefix(blkHash))
	if err != nil {
		return nil, nil, nil, err
	}
	blk, err := core.dao.GetBlock(h)
	if err != nil {
		return nil, nil, nil, err
	}
	return core.traceBlock(ctx, blk, config)
}

// Track tracks the api call
func (core *coreService) Track(ctx context.Context, start time.Time, method string, size int64, success bool) {
	if core.apiStats == nil {
		return
	}
	elapsed := time.Since(start)
	core.apiStats.ReportCall(nodestats.APIReport{
		Method:       method,
		HandlingTime: elapsed,
		Success:      success,
	}, size)
	_web3ServerLatency.WithLabelValues(method).Observe(float64(elapsed.Milliseconds()))
}

// replayPrecedingActs builds the working set just before a traced transaction
// by replaying the actions ahead of it in its block. The whole replay shares
// one trace timeout (see traceTimeout): when it passes, the in-flight EVM is
// aborted, EVMs created afterwards abort at once, and the request fails. An
// aborted replay never yields a working set, since going on would trace
// against a state the chain never had.
func (core *coreService) replayPrecedingActs(ctx context.Context, config *tracers.TraceConfig, height uint64, preActs []*action.SealedEnvelope) (protocol.StateManagerWithCloser, error) {
	timeout, err := traceTimeout(config)
	if err != nil {
		return nil, err
	}
	canceller := evm.NewTraceCanceller()
	// Derived from the request, so a client that goes away stops the replay too.
	watch, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	stopWatch := context.AfterFunc(watch, canceller.Cancel)
	defer stopWatch()
	ws, err := core.sf.WorkingSetAtTransaction(evm.WithTraceCanceller(ctx, canceller), height, preActs...)
	if watch.Err() != nil {
		if err == nil {
			ws.Close()
		}
		if ctx.Err() != nil {
			return nil, errors.Wrapf(ctx.Err(), "replaying %d preceding actions", len(preActs))
		}
		return nil, errors.Wrapf(errTraceReplayTimeout, "replaying %d preceding actions, limit %s", len(preActs), timeout)
	}
	return ws, err
}

// traceTx traces one simulated execution under a trace slot.
func (core *coreService) traceTx(ctx context.Context, txctx *tracers.Context, config *tracers.TraceConfig, simulateFn func(ctx context.Context) ([]byte, *action.Receipt, error)) ([]byte, *action.Receipt, any, error) {
	release, err := acquireTraceSlot()
	if err != nil {
		return nil, nil, nil, err
	}
	defer release()
	return core.traceTxLocked(ctx, txctx, config, simulateFn)
}

// traceTxLocked is traceTx for a caller that already holds a trace slot.
func (core *coreService) traceTxLocked(ctx context.Context, txctx *tracers.Context, config *tracers.TraceConfig, simulateFn func(ctx context.Context) ([]byte, *action.Receipt, error)) ([]byte, *action.Receipt, any, error) {
	ctx, tracer, cleanup, err := core.traceContext(ctx, txctx, config)
	if err != nil {
		return nil, nil, nil, err
	}
	// cleanup disarms the tracer timeout watchdog; it must run after the trace
	// has executed so the deadline is enforced during simulateFn.
	defer cleanup()
	retval, receipt, err := simulateFn(ctx)
	if err != nil {
		return retval, receipt, nil, err
	}
	// Materialize the result while the slot is held: GetResult can allocate
	// another full copy of the trace. Return only the cached result so callers
	// cannot marshal again outside the slot or retain the logger via its hooks.
	result, resultErr := tracer.GetResult()
	// Native hook budgets count retained data; JSON encoding can expand it.
	if len(result) > maxTraceOutputLimit {
		result, resultErr = nil, errTraceOutputLimit
	}
	return retval, receipt, &tracers.Tracer{
		GetResult: func() (json.RawMessage, error) { return result, resultErr },
	}, nil
}

func (core *coreService) traceContext(ctx context.Context, txctx *tracers.Context, config *tracers.TraceConfig) (context.Context, *tracers.Tracer, context.CancelFunc, error) {
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	ctx = evm.WithHelperCtx(ctx, evm.HelperContext{
		GetBlockHash:   bcCtx.GetBlockHash,
		GetBlockTime:   bcCtx.GetBlockTime,
		DepositGasFunc: rewarding.DepositGas,
	})
	// executeInEVM registers each EVM it creates with this canceller, letting
	// parseTracer's timeout watchdog abort opcode execution
	ctx = evm.WithTraceCanceller(ctx, evm.NewTraceCanceller())
	tracer, cleanup, err := parseTracer(ctx, txctx, config)
	if err != nil {
		return nil, nil, nil, err
	}
	ctx = protocol.WithVMConfigCtx(ctx, vm.Config{
		Tracer:    tracer.Hooks,
		NoBaseFee: true,
	})
	return ctx, tracer, cleanup, nil
}

// errSimulationAmountOutOfRange is returned for an API simulation whose value
// or gas price is out of range; simulationError reports it as InvalidArgument.
var errSimulationAmountOutOfRange = errors.New("simulation amount out of range")

// simulationError converts a simulation error to a gRPC status: an input out
// of range is the caller's error, anything else stays Internal as before.
func simulationError(err error) error {
	if errors.Is(err, errSimulationAmountOutOfRange) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return status.Error(codes.Internal, err.Error())
}

// maxUint256 is the largest amount the EVM's uint256 conversions accept.
var maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// checkSimulationAmounts refuses API simulation inputs that the EVM converts
// to uint256 without a check: a value outside [0, 2^256), or a gas price
// whose product with the envelope's gas limit is outside [0, 2^256). The
// effective price never exceeds gasPrice or maxFeePerGas, and the gas the EVM
// charges or refunds never exceeds the gas limit. Transactions that enter the
// pool or a block are checked by their own SanityCheck; API calls build
// envelopes straight from request fields.
func checkSimulationAmounts(elp action.Envelope) error {
	if v := elp.Value(); v != nil && (v.Sign() < 0 || v.Cmp(maxUint256) > 0) {
		return errors.Wrapf(errSimulationAmountOutOfRange, "value (sign %d, %d bits)", v.Sign(), v.BitLen())
	}
	gas := new(big.Int).SetUint64(elp.Gas())
	for _, p := range []struct {
		name  string
		value *big.Int
	}{
		{"gasPrice", elp.GasPrice()},
		{"maxFeePerGas", elp.GasFeeCap()},
		{"maxPriorityFeePerGas", elp.GasTipCap()},
	} {
		if p.value == nil {
			continue
		}
		if p.value.Sign() < 0 || p.value.Cmp(maxUint256) > 0 {
			return errors.Wrapf(errSimulationAmountOutOfRange, "%s (sign %d, %d bits)", p.name, p.value.Sign(), p.value.BitLen())
		}
		if fee := new(big.Int).Mul(gas, p.value); fee.Cmp(maxUint256) > 0 {
			return errors.Wrapf(errSimulationAmountOutOfRange, "gas %d * %s (%d bits)", elp.Gas(), p.name, fee.BitLen())
		}
	}
	return nil
}

func (core *coreService) simulateExecution(
	ctx context.Context,
	height uint64,
	archive bool,
	addr address.Address,
	elp action.Envelope,
	opts ...protocol.SimulateOption) ([]byte, *action.Receipt, error) {
	ctx, cleanup := simulationContext(ctx)
	defer cleanup()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := checkSimulationAmounts(elp); err != nil {
		return nil, nil, err
	}
	var (
		err error
		ws  protocol.StateManagerWithCloser
	)
	if archive {
		ctx, err = core.bc.ContextAtHeight(ctx, height)
		if err != nil {
			return nil, nil, status.Error(codes.Internal, err.Error())
		}
		bcCtx := protocol.MustGetBlockchainCtx(ctx)
		ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    bcCtx.Tip.Height,
			BlockTimeStamp: bcCtx.Tip.Timestamp,
		}))
		ws, err = core.sf.WorkingSetAtHeight(ctx, height)
	} else {
		ctx, err = core.bc.Context(ctx)
		if err != nil {
			return nil, nil, status.Error(codes.Internal, err.Error())
		}
		bcCtx := protocol.MustGetBlockchainCtx(ctx)
		ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    bcCtx.Tip.Height,
			BlockTimeStamp: bcCtx.Tip.Timestamp,
		}))
		ws, err = core.sf.WorkingSet(ctx)
	}
	if err != nil {
		return nil, nil, status.Error(codes.Internal, err.Error())
	}
	defer ws.Close()
	state, err := accountutil.AccountState(ctx, ws, addr)
	if err != nil {
		return nil, nil, status.Error(codes.InvalidArgument, err.Error())
	}
	var pendingNonce uint64
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	if protocol.MustGetFeatureCtx(ctx).UseZeroNonceForFreshAccount {
		pendingNonce = state.PendingNonceConsideringFreshAccount()
	} else {
		pendingNonce = state.PendingNonce()
	}
	elp.SetNonce(pendingNonce)
	ctx = evm.WithHelperCtx(ctx, evm.HelperContext{
		GetBlockHash:   bcCtx.GetBlockHash,
		GetBlockTime:   bcCtx.GetBlockTime,
		DepositGasFunc: rewarding.DepositGas,
	})
	// an API call: bound the scrypt precompile (see evm.WithAPISimulationCtx)
	ret, receipt, err := evm.SimulateExecution(evm.WithAPISimulationCtx(ctx), ws, addr, elp, opts...)
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	return ret, receipt, err
}

func (core *coreService) workingSetAt(ctx context.Context, height uint64) (context.Context, protocol.StateManagerWithCloser, error) {
	var err error
	if height == 0 {
		ctx, err = core.bc.Context(ctx)
	} else {
		ctx, err = core.bc.ContextAtHeight(ctx, height)
	}
	if err != nil {
		return ctx, nil, status.Error(codes.Internal, err.Error())
	}
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    bcCtx.Tip.Height,
		BlockTimeStamp: bcCtx.Tip.Timestamp,
	}))
	var ws protocol.StateManagerWithCloser
	if height == 0 {
		ws, err = core.sf.WorkingSet(ctx)
	} else {
		ws, err = core.sf.WorkingSetAtHeight(ctx, height)
	}
	if err != nil {
		return ctx, nil, status.Error(codes.Internal, err.Error())
	}
	return ctx, ws, nil
}

func (core *coreService) traceBlock(ctx context.Context, blk *block.Block, config *tracers.TraceConfig) ([][]byte, []*action.Receipt, any, error) {
	if blk == nil {
		return nil, nil, nil, status.Error(codes.InvalidArgument, "block is nil")
	}
	if blk.Height() == 0 {
		return nil, nil, nil, status.Error(codes.InvalidArgument, "tracing genesis block is not supported")
	}
	if blk.PublicKey() == nil {
		return nil, nil, nil, status.Error(codes.InvalidArgument, "block public key is nil")
	}
	release, err := acquireTraceSlot()
	if err != nil {
		return nil, nil, nil, err
	}
	defer release()
	// Populate bcCtx.Tip from parent block H-1 to match ValidateBlock / MintNewBlock
	// (EIP-2935 block hash, EIP-4844 blob gas price, IIP-59 settlement seed).
	ctx, err = core.bc.ContextAtHeight(ctx, blk.Height()-1)
	if err != nil {
		return nil, nil, nil, err
	}
	g := core.bc.Genesis()
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    blk.Height(),
		BlockTimeStamp: blk.Timestamp(),
		GasLimit:       g.BlockGasLimitByHeight(blk.Height()),
		Producer:       blk.PublicKey().Address(),
		BaseFee:        blk.BaseFee(),
		ExcessBlobGas:  blk.ExcessBlobGas(),
		Simulate:       true,
	})
	// a trace replay: bound the scrypt precompile (see evm.WithTraceReplayCtx)
	ctx = evm.WithTraceReplayCtx(ctx)
	ctx = protocol.WithRegistry(ctx, core.registry)
	ctx = protocol.WithFeatureCtx(ctx)
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	ctx = evm.WithHelperCtx(ctx, evm.HelperContext{
		GetBlockHash:   bcCtx.GetBlockHash,
		GetBlockTime:   bcCtx.GetBlockTime,
		DepositGasFunc: rewarding.DepositGas,
	})
	retvals := make([][]byte, 0)
	receipts := make([]*action.Receipt, 0)
	results := make([]*blockTraceResult, 0)
	// Every transaction in the block must be traced with a fresh tracer, exactly
	// like geth's traceBlock (which calls DefaultDirectory.New per tx). Sharing a
	// single tracer across the whole block leaks state between transactions:
	// prestateTracer accumulates touched accounts and callTracer never resets its
	// callstack, dropping later txs with "incorrect number of top-level calls".
	//
	// The block is processed in a single pass over a working set that must carry
	// state forward from one tx to the next, so we cannot simply re-invoke the
	// tracing entrypoint per tx. Instead we wire a stable *tracing.Hooks into the
	// EVM (via VMConfigCtx) and swap in a freshly instantiated tracer's hooks
	// between transactions. CaptureTx (invoked once per traced user tx, after its
	// hooks have fired) collects the current tracer's result and then rearms a new
	// tracer for the next tx.
	//
	// Each per-tx tracer arms its own timeout watchdog (see parseTracer), so the
	// trace timeout is enforced per transaction, like geth. Rearming disarms the
	// previous transaction's watchdog; the deferred cleanup disarms the last one
	// after the block trace has executed (WorkingSetAtTransaction below).
	// executeInEVM registers each EVM it creates with this canceller; a fired
	// per-tx watchdog aborts the in-flight EVM (and any created afterwards),
	// and traceErr below fails the whole request
	canceller := evm.NewTraceCanceller()
	ctx = evm.WithTraceCanceller(ctx, canceller)
	sharedHooks := new(tracing.Hooks)
	var (
		curTracer  *tracers.Tracer
		curCleanup context.CancelFunc
	)
	newTracer := func() error {
		if curCleanup != nil {
			curCleanup()
		}
		t, cleanup, err := parseTracer(ctx, new(tracers.Context), config)
		if err != nil {
			return err
		}
		curTracer = t
		curCleanup = cleanup
		if t.Hooks != nil {
			*sharedHooks = *t.Hooks
		} else {
			*sharedHooks = tracing.Hooks{}
		}
		return nil
	}
	if err := newTracer(); err != nil {
		return nil, nil, nil, err
	}
	defer func() { curCleanup() }()
	ctx = protocol.WithVMConfigCtx(ctx, vm.Config{
		Tracer:    sharedHooks,
		NoBaseFee: true,
	})
	// traceErr captures a tracer failure (e.g. the timeout watchdog stopping the
	// tracer, which makes GetResult return "execution timeout"). CaptureTx runs
	// synchronously in the execution goroutine, so no extra synchronization is
	// needed. We surface it as the RPC error instead of silently returning
	// partial/empty results.
	//
	// Each per-tx result is bounded by the tracer's own limit, but a block holds
	// as many transactions as its gas limit allows, so the results are also
	// bounded together: once their combined size passes maxBlockTraceOutput the
	// remaining execution is aborted and the request fails.
	var (
		traceErr    error
		outputBytes int
	)
	ctx = evm.WithTracerCtx(ctx, evm.TracerContext{
		CaptureTx: func(retval []byte, receipt *action.Receipt) {
			if traceErr != nil {
				// the request has already failed; keep no further results
				if err := newTracer(); err != nil {
					log.L().Error("failed to create tracer for next transaction", zap.Error(err))
				}
				return
			}
			res, err := curTracer.GetResult()
			if err == nil {
				if outputBytes += len(res); outputBytes > maxBlockTraceOutput {
					err = errors.Wrapf(errTraceOutputLimit, "block limit %d bytes", maxBlockTraceOutput)
					canceller.Cancel()
					results, retvals, receipts = nil, nil, nil
				}
			}
			if err != nil {
				if traceErr == nil {
					traceErr = err
				}
				log.L().Error("failed to get tracer result", zap.Error(err))
			} else {
				results = append(results, &blockTraceResult{
					TxHash: receipt.ActionHash,
					Result: res,
				})
				retvals = append(retvals, retval)
				receipts = append(receipts, receipt)
			}
			// rearm a fresh tracer for the next transaction in the block
			if err := newTracer(); err != nil {
				log.L().Error("failed to create tracer for next transaction", zap.Error(err))
			}
		},
	})
	ws, err := core.sf.WorkingSetAtTransaction(ctx, blk.Height(), blk.Actions...)
	if err == nil {
		defer ws.Close()
	}
	// a tracer failure aborts the remaining execution, which may surface as a
	// working-set error; report the tracer failure, which is the cause
	if traceErr != nil {
		return nil, nil, nil, traceErr
	}
	if err != nil {
		return nil, nil, nil, err
	}

	return retvals, receipts, results, nil
}

func validateReplayDeployer(g genesis.Genesis, selp *action.SealedEnvelope) error {
	deployer := selp.SenderAddress()
	if !selp.Protected() && (deployer == nil || !g.IsDeployerWhitelisted(deployer)) {
		if deployer == nil {
			return status.Error(codes.InvalidArgument, "replay deployer missing")
		}
		return status.Errorf(codes.InvalidArgument, "replay deployer %v not whitelisted", deployer.Hex())
	}
	return nil
}

func resolveTraceCaller(act *action.SealedEnvelope) (address.Address, error) {
	caller := act.SenderAddress()
	if caller == nil {
		return nil, status.Error(codes.Internal, "failed to resolve transaction sender")
	}
	return caller, nil
}

func filterReceipts(receipts []*action.Receipt, actHash hash.Hash256) *action.Receipt {
	for _, r := range receipts {
		if r.ActionHash == actHash {
			return r
		}
	}
	return nil
}

// isGasTooLowError reports the failures that mean the gas limit handed to a
// simulation was too small, which during a binary search is a signal to try a
// larger one rather than an error to report. ErrIntrinsicGas belongs here for
// the same reason the other two do: the run never started.
func isGasTooLowError(err error) bool {
	return errors.Is(err, action.ErrInsufficientFunds) ||
		errors.Is(err, action.ErrFloorDataGas) ||
		errors.Is(err, action.ErrIntrinsicGas)
}

const defaultSimulationTimeout = 5 * time.Second

// simulationContext bounds API execution and aborts EVM opcode processing.
func simulationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if canceller := evm.GetTraceCanceller(ctx); canceller != nil {
		// Tracing has its own watchdog; preserve its caller's deadline.
		stop := context.AfterFunc(ctx, canceller.Cancel)
		return ctx, func() { stop() }
	}
	ctx, cancel := context.WithTimeout(ctx, defaultSimulationTimeout)
	canceller := evm.NewTraceCanceller()
	ctx = evm.WithTraceCanceller(ctx, canceller)
	done := make(chan struct{})
	go func() { defer close(done); <-ctx.Done(); canceller.Cancel() }()
	return ctx, func() { cancel(); <-done }
}
