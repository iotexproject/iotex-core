// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-election/committee"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/poll"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/actsync"
	"github.com/iotexproject/iotex-core/v2/api"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/blockindex"
	"github.com/iotexproject/iotex-core/v2/blocksync"
	"github.com/iotexproject/iotex-core/v2/consensus"
	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/dispatcher"
	"github.com/iotexproject/iotex-core/v2/nodeinfo"
	"github.com/iotexproject/iotex-core/v2/p2p"
	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/server/itx/nodestats"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/systemcontractindex/stakingindex"
)

// maxLiveBlockActions bounds live ingress; historical sync before Vanuatu is exempt.
const maxLiveBlockActions = 10000

const maxConsensusVoteBytes = 4096
const maxConsensusUnknownBytes = 512

const (
	_frameTxHandleActionMaxRetries    = 4
	_frameTxHandleActionRetryDelay    = 50 * time.Millisecond
	_frameTxHandleActionRetryMaxQueue = 256
)

type frameTxRetryItem struct {
	ctx         context.Context
	act         *action.SealedEnvelope
	txHash      hash.Hash256
	attempts    int
	nextAttempt time.Time
}

var (
	// ErrBlockParentUnavailable indicates that sync must commit the parent first.
	ErrBlockParentUnavailable = errors.New("block parent is not available yet")

	// ErrBlockAlreadySeen means this signed header has already passed gossip admission.
	ErrBlockAlreadySeen = errors.New("block broadcast header already seen")

	// ErrConsensusMessageCommitted means a consensus message targets a committed
	// height. Honest late votes do this, so gossip ignores it rather than rejects.
	ErrConsensusMessageCommitted = errors.New("consensus message height already committed")

	// ErrConsensusProposalUnauthenticated means a next-height proposal failed
	// authentication in the gossip validator. It is ignored, not rejected: a
	// lookup failure on this node must not penalize the forwarding peer.
	ErrConsensusProposalUnauthenticated = errors.New("consensus proposal failed authentication")

	_stalledTipMtc = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "iotex_chainservice_stalled_tip_ticks",
			Help: "Consecutive observation ticks with a static tip and changing unvalidated inbound block height; not a restart signal.",
		},
	)
	_blockchainFullnessMtc = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "iotex_blockchain_fullness",
			Help: "Blockchain fullness statistics",
		},
		[]string{"message_type"},
	)
)

func init() {
	prometheus.MustRegister(_blockchainFullnessMtc)
	prometheus.MustRegister(_stalledTipMtc)
}

// ChainService is a blockchain service with all blockchain components.
type ChainService struct {
	lifecycle                lifecycle.Lifecycle
	actpool                  actpool.ActPool
	blocksync                blocksync.BlockSync
	syncBufferSize           uint64
	consensus                consensus.Consensus
	chain                    blockchain.Blockchain
	factory                  factory.Factory
	blockdao                 blockdao.BlockDAO
	p2pAgent                 p2p.Agent
	electionCommittee        committee.Committee
	indexer                  blockindex.Indexer
	bfIndexer                blockindex.BloomFilterIndexer
	candidateIndexer         *poll.CandidateIndexer
	candBucketsIndexer       *staking.CandidatesBucketsIndexer
	contractStakingIndexer   staking.ContractStakingIndexerWithBucketType
	contractStakingIndexerV2 stakingindex.StakingIndexer
	contractStakingIndexerV3 stakingindex.StakingIndexer
	registry                 *protocol.Registry
	nodeInfoManager          *nodeinfo.InfoManager
	apiStats                 *nodestats.APILocalStats
	actionsync               *actsync.ActionSync
	minter                   *factory.Minter
	frameTxAdmission         action.SealedEnvelopeValidator
	frameTxAdmissionMode     evm.FrameTxAdmissionMode
	frameTxAddRetryDelay     time.Duration
	frameRetryMu             sync.Mutex
	frameRetryQueue          map[hash.Hash256]*frameTxRetryItem
	frameRetryWake           chan struct{}
	frameRetryBaseCtx        context.Context
	frameRetryCancel         context.CancelFunc
	frameRetryRunning        bool
	frameRetryStopped        bool
	frameRetryWG             sync.WaitGroup

	lastReceivedBlockHeight uint64
	paused                  atomic.Bool
	lifecycleMu             sync.Mutex
	progressCancel          context.CancelFunc
	progressWG              sync.WaitGroup
	producerKeysMu          sync.Mutex
	broadcastMu             sync.Mutex
	broadcastHeaders        *lru.Cache
}

// Start starts the server
func (cs *ChainService) Start(ctx context.Context) error {
	cs.lifecycleMu.Lock()
	defer cs.lifecycleMu.Unlock()
	if cs.progressCancel != nil {
		return lifecycle.ErrWrongState
	}
	if err := cs.lifecycle.OnStartSequentially(ctx); err != nil {
		return errors.Wrap(err, "failed to start chain service")
	}
	ctx, cs.progressCancel = context.WithCancel(ctx)
	cs.frameRetryMu.Lock()
	cs.frameRetryStopped = false
	cs.frameRetryBaseCtx = ctx
	cs.frameRetryMu.Unlock()
	cs.progressWG.Add(1)
	go func() {
		defer cs.progressWG.Done()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()

		cs.monitorChainProgress(ctx, ticker.C)
	}()
	return nil
}

// monitorChainProgress reports observations, not proof of a stuck node. Both
// Filter and ReportFullness record unvalidated network input: a peer can change
// that height during a genuine chain halt. Never terminate the process based on
// this signal, or wire its metric directly to an automatic restart policy.
// Warnings are limited to one per observation tick (one minute in production).
func (cs *ChainService) monitorChainProgress(ctx context.Context, ticks <-chan time.Time) {
	_stalledTipMtc.Set(0)

	var lastHeight uint64
	var lastReceivedBlockHeight uint64
	var stalledTicks int
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			if cs.paused.Load() {
				continue
			}
			currentHeight := cs.chain.TipHeight()
			lrbh := atomic.LoadUint64(&cs.lastReceivedBlockHeight)
			if currentHeight == lastHeight && lastReceivedBlockHeight != lrbh {
				stalledTicks++
				_stalledTipMtc.Set(float64(stalledTicks))
				log.L().Warn("Blockchain tip is static while unvalidated inbound block height changes",
					zap.Uint64("tipHeight", currentHeight),
					zap.Uint64("unvalidatedReceivedHeight", lrbh),
					zap.Int("consecutiveTicks", stalledTicks))
			} else {
				stalledTicks = 0
				_stalledTipMtc.Set(0)
			}
			lastHeight = currentHeight
			lastReceivedBlockHeight = lrbh
		}
	}
}

// Stop stops the server
func (cs *ChainService) Stop(ctx context.Context) error {
	cs.lifecycleMu.Lock()
	defer cs.lifecycleMu.Unlock()
	cs.stopFrameTxRetryWorker()
	if cs.progressCancel != nil {
		cs.progressCancel()
		cs.progressWG.Wait()
		cs.progressCancel = nil
	}
	return cs.lifecycle.OnStopSequentially(ctx)
}

func (cs *ChainService) Pause(pause bool) {
	cs.paused.Store(pause)
}

func (cs *ChainService) Filter(messageType iotexrpc.MessageType, msg proto.Message, cap int) bool {
	// Filter out messages that are not relevant to the chain service
	if messageType != iotexrpc.MessageType_BLOCK {
		return true
	}
	blk, ok := msg.(*iotextypes.Block)
	if !ok || blk == nil || blk.Header == nil || blk.Header.Core == nil {
		return false
	}
	tip, err := cs.blockdao.Height()
	if err != nil {
		log.L().Error("failed to get tip height from blockdao", zap.Error(err))
		return true
	}
	if blk.Header.Core.Height >= tip+uint64(cap) {
		return false
	}
	// Record accepted-window heights for observation only. The header remains
	// unvalidated, so this is not evidence of chain progress or node failure.
	if blk.Header.Core.Height > atomic.LoadUint64(&cs.lastReceivedBlockHeight) {
		atomic.StoreUint64(&cs.lastReceivedBlockHeight, blk.Header.Core.Height)
	}
	return true
}

// ReportFullness switch on or off block sync
func (cs *ChainService) ReportFullness(_ context.Context, messageType iotexrpc.MessageType, msg proto.Message, fullness float32) {
	_blockchainFullnessMtc.WithLabelValues(iotexrpc.MessageType_name[int32(messageType)]).Set(float64(fullness))
	switch messageType {
	case iotexrpc.MessageType_BLOCK:
		blk, ok := msg.(*iotextypes.Block)
		if !ok || blk == nil || blk.Header == nil || blk.Header.Core == nil {
			return
		}
		if blk.Header.Core.Height > atomic.LoadUint64(&cs.lastReceivedBlockHeight) {
			atomic.StoreUint64(&cs.lastReceivedBlockHeight, blk.Header.Core.Height)
		}
	}
}

// HandleBundle handles incoming bundle request.
func (cs *ChainService) HandleBundle(ctx context.Context, bundlePb *iotextypes.Bundle) error {
	if bundlePb == nil {
		return errors.New("nil bundle")
	}
	bp := cs.actpool.BundlePool()
	if bp == nil {
		return errors.New("bundle pool is not initialized")
	}
	for _, actPb := range bundlePb.GetActions() {
		if err := action.ValidateProtoDecimalLengths(actPb); err != nil {
			return errors.Wrap(err, "failed to deserialize bundle")
		}
	}
	bundle := action.NewBundle()
	if err := bundle.LoadProto(bundlePb, (&action.Deserializer{}).SetEvmNetworkID(cs.chain.EvmNetworkID())); err != nil {
		log.L().Debug("failed to deserialize bundle", zap.Error(err))
		return errors.Wrap(err, "failed to deserialize bundle")
	}
	zeroAddr, err := address.FromString(address.ZeroAddress)
	if err != nil {
		return err
	}

	return bp.AddBundle(ctx, zeroAddr, uuid.New().String(), bundle)
}

func (cs *ChainService) frameTxRetryDelay() time.Duration {
	if cs.frameTxAddRetryDelay > 0 {
		return cs.frameTxAddRetryDelay
	}
	return _frameTxHandleActionRetryDelay
}

func (cs *ChainService) enqueueFrameTxRetry(ctx context.Context, txHash hash.Hash256, act *action.SealedEnvelope) bool {
	if act == nil || txHash == hash.ZeroHash256 || ctx.Err() != nil {
		return false
	}
	delay := cs.frameTxRetryDelay()
	cs.frameRetryMu.Lock()
	defer cs.frameRetryMu.Unlock()
	if cs.frameRetryStopped {
		return false
	}
	if cs.frameRetryQueue == nil {
		cs.frameRetryQueue = make(map[hash.Hash256]*frameTxRetryItem)
	}
	if cs.frameRetryWake == nil {
		cs.frameRetryWake = make(chan struct{}, 1)
	}
	if _, exists := cs.frameRetryQueue[txHash]; exists {
		return false
	}
	if len(cs.frameRetryQueue) >= _frameTxHandleActionRetryMaxQueue {
		return false
	}
	cs.frameRetryQueue[txHash] = &frameTxRetryItem{
		ctx:         ctx,
		act:         act,
		txHash:      txHash,
		attempts:    0,
		nextAttempt: time.Now().Add(delay),
	}
	if !cs.frameRetryRunning {
		baseCtx := cs.frameRetryBaseCtx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		workerCtx, cancel := context.WithCancel(baseCtx)
		cs.frameRetryCancel = cancel
		cs.frameRetryRunning = true
		cs.frameRetryWG.Add(1)
		go cs.runFrameTxRetryWorker(workerCtx)
	} else {
		select {
		case cs.frameRetryWake <- struct{}{}:
		default:
		}
	}
	return true
}

func (cs *ChainService) stopFrameTxRetryWorker() {
	cs.frameRetryMu.Lock()
	cs.frameRetryStopped = true
	cs.frameRetryBaseCtx = nil
	cancel := cs.frameRetryCancel
	cs.frameRetryCancel = nil
	clear(cs.frameRetryQueue)
	cs.frameRetryMu.Unlock()
	if cancel != nil {
		cancel()
	}
	cs.frameRetryWG.Wait()
}

func (cs *ChainService) runFrameTxRetryWorker(workerCtx context.Context) {
	defer cs.frameRetryWG.Done()
	var timer *time.Timer
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
		}
	}
	defer stopTimer()

	for {
		var (
			due     *frameTxRetryItem
			nextDue time.Time
			wakeCh  chan struct{}
		)
		cs.frameRetryMu.Lock()
		if workerCtx.Err() != nil || cs.frameRetryStopped {
			clear(cs.frameRetryQueue)
			cs.frameRetryRunning = false
			cs.frameRetryCancel = nil
			cs.frameRetryMu.Unlock()
			return
		}
		now := time.Now()
		var earliest *frameTxRetryItem
		for h, item := range cs.frameRetryQueue {
			if item.ctx.Err() != nil {
				delete(cs.frameRetryQueue, h)
				continue
			}
			if earliest == nil || item.nextAttempt.Before(earliest.nextAttempt) {
				earliest = item
			}
		}
		if earliest == nil {
			cs.frameRetryRunning = false
			cs.frameRetryCancel = nil
			cs.frameRetryMu.Unlock()
			return
		}
		if earliest.nextAttempt.After(now) {
			nextDue = earliest.nextAttempt
			wakeCh = cs.frameRetryWake
		} else {
			due = earliest
		}
		cs.frameRetryMu.Unlock()

		if due == nil {
			wait := time.Until(nextDue)
			if wait <= 0 {
				continue
			}
			if timer == nil {
				timer = time.NewTimer(wait)
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(wait)
			}
			select {
			case <-workerCtx.Done():
				continue
			case <-wakeCh:
				continue
			case <-timer.C:
				continue
			}
		}

		addCtx, cancelAdd := context.WithCancel(due.ctx)
		stopLink := context.AfterFunc(workerCtx, cancelAdd)
		addErr := cs.actpool.Add(addCtx, due.act)
		stopLink()
		cancelAdd()

		retryable := errors.Is(addErr, action.ErrFrameTxStateChanged) && workerCtx.Err() == nil && due.ctx.Err() == nil
		delay := cs.frameTxRetryDelay()
		cs.frameRetryMu.Lock()
		cur, exists := cs.frameRetryQueue[due.txHash]
		if exists && cur == due {
			if retryable && due.attempts+1 < _frameTxHandleActionMaxRetries {
				due.attempts++
				due.nextAttempt = time.Now().Add(delay)
			} else {
				delete(cs.frameRetryQueue, due.txHash)
			}
		}
		cs.frameRetryMu.Unlock()
		if addErr != nil && !retryable {
			log.L().Debug(addErr.Error())
		}
	}
}

// HandleAction handles incoming action request.
func (cs *ChainService) HandleAction(ctx context.Context, actPb *iotextypes.Action) error {
	if err := action.ValidateProtoDecimalLengths(actPb); err != nil {
		return err
	}
	act, err := (&action.Deserializer{}).SetEvmNetworkID(cs.chain.EvmNetworkID()).ActionToSealedEnvelope(actPb)
	if err != nil {
		return err
	}
	ctx = protocol.WithRegistry(ctx, cs.registry)
	addErr := cs.actpool.Add(ctx, act)
	// TODO: only update action sync for blob action
	actHash, err := act.Hash()
	if err != nil {
		return err
	}
	if act.TxType() == action.FrameTxType && errors.Is(addErr, action.ErrFrameTxStateChanged) {
		if !cs.enqueueFrameTxRetry(ctx, actHash, act) {
			log.L().Debug(addErr.Error())
		}
	} else if addErr != nil {
		log.L().Debug(addErr.Error())
	}
	if cs.actionsync != nil {
		cs.actionsync.ReceiveAction(ctx, actHash)
	}
	return nil
}

// HandleActionHash handles incoming action hash request.
func (cs *ChainService) HandleActionHash(ctx context.Context, actHash hash.Hash256, from string) error {
	_, err := cs.actpool.GetActionByHash(actHash)
	if err == nil { // action already in pool
		return nil
	}
	if !errors.Is(err, action.ErrNotFound) {
		return err
	}
	cs.actionsync.RequestAction(ctx, actHash)
	return nil
}

func (cs *ChainService) HandleActionRequest(ctx context.Context, peer peer.AddrInfo, actHash hash.Hash256) error {
	act, err := cs.actpool.GetActionByHash(actHash)
	if err != nil {
		if errors.Is(err, action.ErrNotFound) {
			return nil
		}
		return err
	}
	return cs.p2pAgent.UnicastOutbound(ctx, peer, act.Proto())
}

// HandleBlock handles incoming block request.
func (cs *ChainService) HandleBlock(ctx context.Context, peer string, pbBlock *iotextypes.Block) error {
	// Sync responses may arrive ahead of their parents. Eligibility and footer
	// quorum are checked at commit against the correct parent state.
	var header block.Header
	if err := header.LoadFromBlockHeaderProto(pbBlock.GetHeader()); err != nil {
		// Header decoder errors (e.g. timestamppb.CheckValid) can echo retained
		// unknown fields into the error text; return a fixed category instead.
		return errors.New("failed to deserialize block header")
	}
	tip := cs.chain.TipHeight()
	if header.Height() <= tip {
		return errors.New("block height already committed")
	}
	if !header.VerifySignature() {
		return errors.New("invalid block signature")
	}
	if header.Height()-tip > cs.blockSyncWindow() {
		if dispatcher.IsBlockBroadcast(ctx) {
			if o, ok := cs.blocksync.(interface{ ObserveHeight(uint64) }); ok {
				o.ObserveHeight(header.Height())
			}
		}
		return errors.New("block height outside sync window")
	}
	if len(pbBlock.GetBody().GetActions()) > maxLiveBlockActions {
		g := cs.chain.Genesis()
		if g.IsVanuatu(header.Height()) {
			return errors.New("too many live block actions")
		}
	}
	if !dispatcher.IsBlockBroadcast(ctx) {
		matcher, ok := cs.blocksync.(interface{ MatchesPendingRequest(string, uint64) bool })
		if !ok || !matcher.MatchesPendingRequest(peer, header.Height()) {
			return errors.New("unsolicited unicast block")
		}
	}
	blk, err := block.NewDeserializer(cs.chain.EvmNetworkID()).FromBlockProto(pbBlock)
	if err != nil {
		delivery := "unicast"
		if dispatcher.IsBlockBroadcast(ctx) {
			delivery = "broadcast"
		}
		// Decoder errors can contain untrusted payload bytes. Neither log nor
		// wrap them, even with truncation.
		const category = "failed to deserialize block"
		log.L().Debug(category, zap.String("peer", peer), zap.Uint64("height", header.Height()), zap.String("delivery", delivery))
		return errors.New(category)
	}
	ctx, err = cs.chain.Context(ctx)
	if err != nil {
		return err
	}
	return cs.blocksync.ProcessBlock(ctx, peer, blk)
}

// blockSyncWindow also supports directly constructed services in tests.
func (cs *ChainService) blockSyncWindow() uint64 {
	if cs.syncBufferSize != 0 {
		return cs.syncBufferSize
	}
	return blocksync.DefaultConfig.BufferSize
}

// HandleSyncRequest handles incoming sync request.
func (cs *ChainService) HandleSyncRequest(ctx context.Context, peer peer.AddrInfo, sync *iotexrpc.BlockSync) error {
	return cs.blocksync.ProcessSyncRequest(ctx, peer, sync.Start, sync.End)
}

// HandleConsensusMsg handles incoming consensus message.
func (cs *ChainService) HandleConsensusMsg(msg *iotextypes.ConsensusMessage) error {
	return cs.consensus.HandleConsensusMsg(msg)
}

// HandleNodeInfo handles nodeinfo message.
func (cs *ChainService) HandleNodeInfo(ctx context.Context, peer string, msg *iotextypes.NodeInfo) error {
	cs.nodeInfoManager.HandleNodeInfo(ctx, peer, msg)
	return nil
}

// HandleNodeInfoRequest handles request node info message
func (cs *ChainService) HandleNodeInfoRequest(ctx context.Context, peer peer.AddrInfo, msg *iotextypes.NodeInfoRequest) error {
	return cs.nodeInfoManager.HandleNodeInfoRequest(ctx, peer)
}

// ChainID returns ChainID.
func (cs *ChainService) ChainID() uint32 { return cs.chain.ChainID() }

// Blockchain returns the Blockchain
func (cs *ChainService) Blockchain() blockchain.Blockchain {
	return cs.chain
}

// StateFactory returns the state factory
func (cs *ChainService) StateFactory() factory.Factory {
	return cs.factory
}

// BlockDAO returns the blockdao
func (cs *ChainService) BlockDAO() blockdao.BlockDAO {
	return cs.blockdao
}

// ActionPool returns the Action pool
func (cs *ChainService) ActionPool() actpool.ActPool {
	return cs.actpool
}

// Consensus returns the consensus instance
func (cs *ChainService) Consensus() consensus.Consensus {
	return cs.consensus
}

// UpdateProducerKeys refreshes consensus and node-info producer keys without restarting the process.
func (cs *ChainService) UpdateProducerKeys(keys []crypto.PrivateKey) error {
	cs.producerKeysMu.Lock()
	defer cs.producerKeysMu.Unlock()
	updater, ok := cs.consensus.(interface {
		UpdateProducerKeys([]crypto.PrivateKey) error
	})
	if !ok {
		return errors.Errorf("consensus %T does not support producer key updates", cs.consensus)
	}
	if err := updater.UpdateProducerKeys(keys); err != nil {
		return err
	}
	cs.nodeInfoManager.UpdateProducerKeys(keys)
	return nil
}

// BlockSync returns the block syncer
func (cs *ChainService) BlockSync() blocksync.BlockSync {
	return cs.blocksync
}

// NodeInfoManager returns the delegate manager
func (cs *ChainService) NodeInfoManager() *nodeinfo.InfoManager {
	return cs.nodeInfoManager
}

// Registry returns a pointer to the registry
func (cs *ChainService) Registry() *protocol.Registry { return cs.registry }

// NewAPIServer creates a new api server
func (cs *ChainService) NewAPIServer(cfg api.Config, archive bool) (*api.ServerV2, error) {
	if cfg.GRPCPort == 0 && cfg.HTTPPort == 0 {
		return nil, nil
	}
	p2pAgent := cs.p2pAgent
	apiServerOptions := []api.Option{
		api.WithBroadcastOutbound(func(ctx context.Context, chainID uint32, msg proto.Message) error {
			return p2pAgent.BroadcastOutbound(ctx, msg)
		}),
		api.WithNativeElection(cs.electionCommittee),
		api.WithAPIStats(cs.apiStats),
	}
	if archive {
		apiServerOptions = append(apiServerOptions, api.WithArchiveSupport())
	}

	svr, err := api.NewServerV2(
		cfg,
		cs.chain,
		cs.blocksync,
		cs.factory,
		cs.blockdao,
		cs.indexer,
		cs.bfIndexer,
		cs.actpool,
		cs.registry,
		nil,
		apiServerOptions...,
	)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create API server")
	}

	return svr, nil
}

// ValidateConsensusBroadcast applies the cheap live-ingress limits to consensus
// gossip before it is queued or relayed. RollDPoS repeats them at dequeue, but
// without this check every mesh peer would relay and queue an oversized or
// stale proposal.
func (cs *ChainService) ValidateConsensusBroadcast(msg *iotextypes.ConsensusMessage) error {
	if msg == nil || (msg.GetBlockProposal() == nil && msg.GetVote() == nil) {
		return ErrConsensusProposalUnauthenticated
	}
	unknownBytes := len(msg.ProtoReflect().GetUnknown())
	if en := msg.GetEndorsement(); en != nil {
		unknownBytes += len(en.ProtoReflect().GetUnknown())
		if ts := en.GetTimestamp(); ts != nil {
			unknownBytes += len(ts.ProtoReflect().GetUnknown())
		}
	}
	if vote := msg.GetVote(); vote != nil {
		unknownBytes += len(vote.ProtoReflect().GetUnknown())
	}
	if unknownBytes > maxConsensusUnknownBytes {
		return ErrConsensusProposalUnauthenticated
	}
	tip := cs.chain.TipHeight()
	if msg.GetHeight() > tip && msg.GetHeight()-tip > 2 {
		return ErrConsensusProposalUnauthenticated
	}
	if vote := msg.GetVote(); vote != nil {
		if proto.Size(msg) > maxConsensusVoteBytes || (len(vote.GetBlockHash()) != 0 && len(vote.GetBlockHash()) != 32) {
			return ErrConsensusProposalUnauthenticated
		}
	}
	if msg.GetHeight() <= tip {
		return ErrConsensusMessageCommitted
	}
	if len(msg.GetBlockProposal().GetBlock().GetBody().GetActions()) > maxLiveBlockActions {
		return errors.New("too many live block actions")
	}
	var validator interface {
		ValidateProposalBroadcast(*iotextypes.ConsensusMessage) error
	}
	if ic, ok := cs.consensus.(*consensus.IotxConsensus); ok {
		validator, _ = ic.Scheme().(interface {
			ValidateProposalBroadcast(*iotextypes.ConsensusMessage) error
		})
	} else {
		validator, _ = cs.consensus.(interface {
			ValidateProposalBroadcast(*iotextypes.ConsensusMessage) error
		})
	}
	if validator != nil {
		if err := validator.ValidateProposalBroadcast(msg); err != nil {
			if errors.Is(err, scheme.ErrDuplicateConsensusBroadcast) {
				return err
			}
			return errors.Wrap(ErrConsensusProposalUnauthenticated, err.Error())
		}
	}
	return nil
}

// ValidateBlockBroadcast authenticates gossip before body decoding. Its parent
// eligibility and replay checks are separate from outstanding unicast requests.
func (cs *ChainService) ValidateBlockBroadcast(pbBlock *iotextypes.Block) error {
	var header block.Header
	if err := header.LoadFromBlockHeaderProto(pbBlock.GetHeader()); err != nil {
		// Header decoder errors (e.g. timestamppb.CheckValid) can echo retained
		// unknown fields into the error text; return a fixed category instead.
		return errors.New("failed to deserialize block header")
	}
	tip := cs.chain.TipHeight()
	if header.Height() <= tip {
		return errors.New("block height already committed")
	}
	if len(pbBlock.GetBody().GetActions()) > maxLiveBlockActions {
		return errors.New("too many live block actions")
	}
	// Bound the decimal fields of a gossiped body before it is relayed or
	// queued; the body is checked against the tx root only when it is decoded.
	// Live blocks only: no historical block is decoded through gossip
	// admission, and a rejected broadcast leaves the header's slot free and
	// the block to sync.
	for _, act := range pbBlock.GetBody().GetActions() {
		if err := action.ValidateProtoDecimalLengths(act); err != nil {
			return err
		}
	}
	if !header.VerifySignature() {
		return errors.New("invalid block signature")
	}
	// Observe before the dispatcher queue filter can drop a distant block.
	// NOOP/non-RollDPoS nodes have no header validator to supply this hint.
	if header.Height()-tip > cs.blockSyncWindow() {
		if o, ok := cs.blocksync.(interface{ ObserveHeight(uint64) }); ok {
			o.ObserveHeight(header.Height())
		}
		return ErrBlockParentUnavailable
	}
	var validator interface{ ValidateBlockHeader(*block.Header) error }
	if ic, ok := cs.consensus.(*consensus.IotxConsensus); ok {
		validator, _ = ic.Scheme().(interface{ ValidateBlockHeader(*block.Header) error })
	} else {
		validator, _ = cs.consensus.(interface{ ValidateBlockHeader(*block.Header) error })
	}
	if validator != nil {
		if header.Height() > tip+1 {
			// The body is not decoded, but the signed height still tells sync
			// how far behind this node is.
			if o, ok := cs.blocksync.(interface{ ObserveHeight(uint64) }); ok {
				o.ObserveHeight(header.Height())
			}
			return ErrBlockParentUnavailable
		}
		if err := validator.ValidateBlockHeader(&header); err != nil {
			return err
		}
	}
	// Reserve atomically before the dispatcher can decode the body. A peer
	// cannot repeatedly spend decoding work using an eligible signed header.
	// Unicast sync bypasses this cache, including recovery of a genuine body
	// after an invalid broadcast. Only authenticated headers occupy entries.
	cs.broadcastMu.Lock()
	defer cs.broadcastMu.Unlock()
	if cs.broadcastHeaders == nil {
		cs.broadcastHeaders, _ = lru.New(256)
	}
	key := struct {
		Height uint64
		Hash   hash.Hash256
	}{header.Height(), header.HashBlock()}
	if _, ok := cs.broadcastHeaders.Get(key); ok {
		return ErrBlockAlreadySeen
	}
	cs.broadcastHeaders.Add(key, struct{}{})
	return nil
}

// ErrFrameTxNotAcceptedByPool is returned by ValidateFrameTxBroadcastWithGas
// when the local actpool's relay policy declines a FrameTx. Pool policy and
// pending transactions can differ across nodes, so this does not debit a peer.
var ErrFrameTxNotAcceptedByPool = errors.New("frame tx would not be accepted by the local pool")

// ErrFrameTxAlreadySeen signals that a gossiped FrameTx is already present in
// actpool and should be ignored rather than re-relayed.
var ErrFrameTxAlreadySeen = errors.New("frame tx already in pool")

// nextBlockBaseFee computes the EIP-1559 base fee for the block following the
// current chain tip using the same CalcBaseFee rule as block minting.
func (cs *ChainService) nextBlockBaseFee() *big.Int {
	if cs == nil || cs.chain == nil {
		return nil
	}
	g := cs.chain.Genesis()
	tipHeight := cs.chain.TipHeight()
	if tipHeight+1 < g.VanuatuBlockHeight {
		return nil
	}
	if tipHeight+1 == g.VanuatuBlockHeight {
		return new(big.Int).SetUint64(action.InitialBaseFee)
	}
	if hdr, err := cs.chain.BlockHeaderByHeight(tipHeight); err == nil && hdr != nil && hdr.BaseFee() != nil {
		return protocol.CalcBaseFee(g.Blockchain, &protocol.TipInfo{
			Height:  tipHeight,
			GasUsed: hdr.GasUsed(),
			BaseFee: hdr.BaseFee(),
		})
	}
	return new(big.Int).SetUint64(action.InitialBaseFee)
}

// FrameTxBroadcastVersion identifies one observed parent and its pool reset.
type FrameTxBroadcastVersion struct {
	ParentHash     hash.Hash256
	ParentHeight   uint64
	PoolGeneration uint64
}

func (cs *ChainService) frameTxParent() (protocol.TipInfo, error) {
	if cs == nil || cs.chain == nil || cs.blockdao == nil || cs.factory == nil {
		return protocol.TipInfo{}, action.ErrFrameTxStateChanged
	}
	height, err := cs.factory.Height()
	if err != nil {
		return protocol.TipInfo{}, action.ErrFrameTxStateChanged
	}
	parent := protocol.TipInfo{Height: height}
	if height == 0 {
		g := cs.chain.Genesis()
		parent.Hash, parent.Timestamp = g.Hash(), time.Unix(g.Timestamp, 0)
	} else {
		hdr, err := cs.blockdao.HeaderByHeight(height)
		if err != nil || hdr == nil || hdr.Height() != height {
			return protocol.TipInfo{}, action.ErrFrameTxStateChanged
		}
		tipHash, err := cs.blockdao.GetBlockHash(height)
		if err != nil || tipHash != hdr.HashBlock() {
			return protocol.TipInfo{}, action.ErrFrameTxStateChanged
		}
		parent.Hash, parent.Timestamp = tipHash, hdr.Timestamp()
		parent.BaseFee, parent.GasUsed = hdr.BaseFee(), hdr.GasUsed()
	}

	// Check both sides after reading the header. Neither observation
	// participates in block storage, state commit or indexer recovery.
	tip, tipErr := cs.blockdao.Height()
	stateHeight, stateErr := cs.factory.Height()
	if tipErr != nil || stateErr != nil || tip != height || stateHeight != height {
		return protocol.TipInfo{}, action.ErrFrameTxStateChanged
	}
	return parent, nil
}

func (cs *ChainService) frameTxBroadcastVersion(parent protocol.TipInfo) (FrameTxBroadcastVersion, error) {
	version := FrameTxBroadcastVersion{ParentHash: parent.Hash, ParentHeight: parent.Height}
	stable := true
	if pool, ok := cs.actpool.(interface{ FrameTxRelayPoolVersion() (uint64, bool) }); ok {
		version.PoolGeneration, stable = pool.FrameTxRelayPoolVersion()
	}
	if !stable {
		return FrameTxBroadcastVersion{}, action.ErrFrameTxStateChanged
	}
	return version, nil
}

// FrameTxBroadcastState supplies the exact version a relay check may cache.
func (cs *ChainService) FrameTxBroadcastState() (FrameTxBroadcastVersion, error) {
	if cs != nil && cs.frameTxAdmission == nil {
		if cs.blockdao == nil {
			return FrameTxBroadcastVersion{}, nil
		}
		height, err := cs.blockdao.Height()
		if err != nil {
			return FrameTxBroadcastVersion{}, nil
		}
		parentHash, _ := cs.blockdao.GetBlockHash(height)
		return FrameTxBroadcastVersion{ParentHeight: height, ParentHash: parentHash}, nil
	}
	parent, err := cs.frameTxParent()
	if err != nil {
		return FrameTxBroadcastVersion{}, err
	}
	return cs.frameTxBroadcastVersion(parent)
}

func (cs *ChainService) frameTxMode() evm.FrameTxAdmissionMode {
	if cs == nil {
		return evm.FrameTxAdmissionModeAll
	}
	if cs.frameTxAdmissionMode != "" {
		return cs.frameTxAdmissionMode
	}
	if pool, ok := cs.actpool.(interface {
		FrameTxAdmissionMode() evm.FrameTxAdmissionMode
	}); ok {
		return pool.FrameTxAdmissionMode()
	}
	if val, ok := cs.frameTxAdmission.(interface {
		FrameTxAdmissionMode() evm.FrameTxAdmissionMode
	}); ok {
		return val.FrameTxAdmissionMode()
	}
	return evm.FrameTxAdmissionModeAll
}

// ValidateFrameTxBroadcast runs the admission checks on a stable parent.
func (cs *ChainService) ValidateFrameTxBroadcast(selp *action.SealedEnvelope) error {
	_, err := cs.ValidateFrameTxBroadcastWithGas(selp)
	return err
}

// ValidateFrameTxBroadcastWithGas returns metered prefix work and the relay decision.
func (cs *ChainService) ValidateFrameTxBroadcastWithGas(selp *action.SealedEnvelope) (uint64, error) {
	if selp == nil || selp.TxType() != action.FrameTxType || cs == nil {
		return 0, nil
	}
	if cs.frameTxMode() == evm.FrameTxAdmissionModeOff {
		return 0, action.ErrFrameTxAdmissionDisabled
	}
	if cs.frameTxAdmission == nil || cs.chain == nil {
		return 0, nil
	}
	version, err := cs.FrameTxBroadcastState()
	if err != nil {
		return 0, err
	}
	return cs.ValidateFrameTxBroadcastAt(selp, version)
}

// ValidateFrameTxBroadcastAt checks one version and makes any intervening
// parent or pool Reset change retryable, including on rejected transactions.
func (cs *ChainService) ValidateFrameTxBroadcastAt(selp *action.SealedEnvelope, expected FrameTxBroadcastVersion) (gas uint64, resultErr error) {
	if selp == nil || selp.TxType() != action.FrameTxType || cs == nil {
		return 0, nil
	}
	mode := cs.frameTxMode()
	if mode == evm.FrameTxAdmissionModeOff {
		return 0, action.ErrFrameTxAdmissionDisabled
	}
	if mode == evm.FrameTxAdmissionModeOfficial {
		ethTx, err := selp.ToEthTx()
		if err != nil {
			return 0, errors.Wrap(action.ErrFrameTxPolicyRejected, err.Error())
		}
		ftx, ok := ethTx.FrameTxData()
		if !ok {
			return 0, errors.Wrap(action.ErrFrameTxPolicyRejected, "envelope does not contain a frame transaction")
		}
		if err := evm.CheckFrameTxAdmissionPolicyStatic(mode, ftx); err != nil {
			return 0, err
		}
	}
	if cs.frameTxAdmission == nil || cs.chain == nil {
		return 0, nil
	}
	parent, err := cs.frameTxParent()
	if err != nil {
		return 0, err
	}
	actual, err := cs.frameTxBroadcastVersion(parent)
	if err != nil || actual != expected {
		return 0, action.ErrFrameTxStateChanged
	}
	defer func() {
		if errors.Is(resultErr, action.ErrFrameTxAdmissionDisabled) {
			return
		}
		current, err := cs.FrameTxBroadcastState()
		if err != nil || current != expected {
			resultErr = action.ErrFrameTxStateChanged
		}
	}()

	if cs.actpool != nil {
		if h, err := selp.Hash(); err == nil {
			if _, err := cs.actpool.GetActionByHash(h); err == nil {
				return 0, ErrFrameTxAlreadySeen
			}
		}
		if pool, ok := cs.actpool.(interface {
			CheckFrameTxReplacement(*action.SealedEnvelope) error
		}); ok {
			if err := pool.CheckFrameTxReplacement(selp); err != nil {
				if errors.Is(err, action.ErrFrameTxAdmissionDisabled) || errors.Is(err, action.ErrFrameTxPolicyRejected) {
					return 0, err
				}
				return 0, fmt.Errorf("%w: %w", ErrFrameTxNotAcceptedByPool, err)
			}
		}
	}

	g := cs.chain.Genesis()
	ctx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		protocol.WithBlockchainCtx(
			genesis.WithGenesisContext(context.Background(), g),
			protocol.BlockchainCtx{
				Tip:          parent,
				ChainID:      cs.chain.ChainID(),
				EvmNetworkID: cs.chain.EvmNetworkID(),
			},
		),
		protocol.BlockCtx{BlockHeight: parent.Height + 1},
	))
	if mode == evm.FrameTxAdmissionModeOfficial && cs.factory != nil {
		evalHandlesOfficial := false
		if modeAware, ok := cs.frameTxAdmission.(interface {
			FrameTxAdmissionMode() evm.FrameTxAdmissionMode
		}); ok && modeAware.FrameTxAdmissionMode() == evm.FrameTxAdmissionModeOfficial {
			evalHandlesOfficial = true
		}
		if !evalHandlesOfficial {
			if err := evm.CheckFrameTxAdmissionPolicy(ctx, mode, cs.factory, selp); err != nil {
				return 0, err
			}
		}
	}
	if vr, ok := cs.frameTxAdmission.(interface {
		ValidateForRelay(context.Context, *action.SealedEnvelope) (uint64, address.Address, *big.Int, error)
	}); ok {
		gas, payer, cost, err := vr.ValidateForRelay(ctx, selp)
		if err != nil {
			return gas, err
		}
		if pc, ok := cs.actpool.(interface {
			CheckFrameTxAcceptable(context.Context, *action.SealedEnvelope, address.Address, *big.Int) error
		}); ok {
			if perr := pc.CheckFrameTxAcceptable(ctx, selp, payer, cost); perr != nil {
				if errors.Is(perr, action.ErrExistedInPool) {
					return gas, ErrFrameTxAlreadySeen
				}
				if errors.Is(perr, action.ErrFrameTxStateChanged) ||
					errors.Is(perr, action.ErrFrameTxAdmissionDisabled) ||
					errors.Is(perr, action.ErrFrameTxPolicyRejected) {
					return gas, perr
				}
				return gas, fmt.Errorf("%w: %w", ErrFrameTxNotAcceptedByPool, perr)
			}
		}
		return gas, nil
	}
	if vg, ok := cs.frameTxAdmission.(interface {
		ValidateWithGas(context.Context, *action.SealedEnvelope) (uint64, error)
	}); ok {
		return vg.ValidateWithGas(ctx, selp)
	}
	return 0, cs.frameTxAdmission.Validate(ctx, selp)
}
