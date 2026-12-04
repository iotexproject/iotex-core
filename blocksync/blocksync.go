// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blocksync

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/nodeinfo"
	"github.com/iotexproject/iotex-core/v2/pkg/fastrand"
	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/routine"
	"github.com/iotexproject/iotex-core/v2/server/itx/nodestats"
)

const (
	defaultRetryCooldown = 30 * time.Second
	// syncRequestDeadlineFactor times ProcessSyncRequestTTL sets the outbound
	// request deadline; synchronous block lookup checks it cooperatively.
	syncRequestDeadlineFactor = 2
	// maxAbandonedSendsPerPeer is the number of block unicasts to one peer
	// stuck in the transport past their deadline at which further sends to
	// that peer are refused. It is checked when a send starts, so sends to one
	// peer that are already running concurrently can each still be abandoned;
	// further sends are refused after the first abandonment.
	maxAbandonedSendsPerPeer = 1
	// maxSendsInTransport is a hard bound on the block unicasts inside the
	// transport at any moment, live and abandoned together, across all peers.
	// A slot is reserved before the send goroutine starts and returned when
	// the transport call returns, so this is also the most goroutines a
	// non-cancellable transport can pin.
	maxSendsInTransport = 64
)

// errSendStalled is returned when a block is not sent because earlier sends are
// still stuck in the transport past their deadline.
var errSendStalled = errors.New("earlier block unicast still in flight past its deadline")

type (
	// Neighbors acquires p2p neighbors in the network
	Neighbors func() ([]peer.AddrInfo, error)
	// UniCastOutbound sends a unicase message to the peer
	UniCastOutbound func(context.Context, peer.AddrInfo, proto.Message) error
	// BlockPeer adds the peer into blacklist in p2p layer
	BlockPeer func(string)
	// TipHeight returns the tip height of blockchain
	TipHeight func() uint64
	// BlockByHeight returns the block of a given height
	BlockByHeight func(uint64) (*block.Block, error)
	// CommitBlock commits a block to blockchain
	CommitBlock func(*block.Block) error

	// BlockSync defines the interface of blocksyncer
	BlockSync interface {
		lifecycle.StartStopper
		nodestats.StatsReporter
		// TargetHeight returns the target height to sync to
		TargetHeight() uint64
		// ProcessSyncRequest processes a block sync request
		ProcessSyncRequest(context.Context, peer.AddrInfo, uint64, uint64) error
		// ProcessBlock processes an incoming block
		ProcessBlock(context.Context, string, *block.Block) error
		// SyncStatus report block sync status
		SyncStatus() (startingHeight uint64, currentHeight uint64, targetHeight uint64, syncSpeedDesc string)
	}

	dummyBlockSync struct{}

	// blockSyncer implements BlockSync interface
	blockSyncer struct {
		cfg       Config
		pendingMu sync.Mutex
		pending   map[string]map[uint64]pendingAllowance
		buf       *blockBuffer

		tipHeightHandler     TipHeight
		blockByHeightHandler BlockByHeight
		commitBlockHandler   CommitBlock
		p2pNeighbor          Neighbors
		unicastOutbound      UniCastOutbound
		blockP2pPeer         BlockPeer
		nodeInfoManager      *nodeinfo.InfoManager

		syncTask      *routine.RecurringTask
		syncStageTask *routine.RecurringTask

		syncStageHeight   uint64
		syncBlockIncrease uint64

		startingHeight uint64 // block number this node started to synchronise from
		// Only the first uncommitted height can need a retry. Heights advance
		// monotonically, so one entry bounds retry state without a per-height map.
		lastRetryHeight uint64
		lastRetryTime   time.Time
		lastTip         uint64
		lastTipTime     time.Time
		targetHeight    uint64 // block number of the highest block header this node has received from peers
		mu              sync.RWMutex

		// Bookkeeping for block unicasts, see sendBlock. sendsInTransport
		// counts every unicast call that has not returned; abandonedSends
		// counts, per peer, those of them whose caller gave up at the deadline.
		sendMu           sync.Mutex
		sendsInTransport int
		abandonedSends   map[string]int
	}

	peerBlock struct {
		pid   string
		block *block.Block
	}
)

func newPeerBlock(pid string, blk *block.Block) *peerBlock {
	return &peerBlock{
		pid:   pid,
		block: blk,
	}
}

// NewDummyBlockSyncer creates a dummy BlockSync
func NewDummyBlockSyncer() BlockSync {
	return &dummyBlockSync{}
}

func (*dummyBlockSync) Start(context.Context) error {
	return nil
}

func (*dummyBlockSync) Stop(context.Context) error {
	return nil
}

func (*dummyBlockSync) TargetHeight() uint64 {
	return 0
}

func (*dummyBlockSync) ProcessSyncRequest(context.Context, peer.AddrInfo, uint64, uint64) error {
	return nil
}

func (*dummyBlockSync) ProcessBlock(context.Context, string, *block.Block) error {
	return nil
}

func (*dummyBlockSync) SyncStatus() (uint64, uint64, uint64, string) {
	return 0, 0, 0, ""
}

func (*dummyBlockSync) BuildReport() string {
	return ""
}

// NewBlockSyncer returns a new block syncer instance
func NewBlockSyncer(
	cfg Config,
	tipHeightHandler TipHeight,
	blockByHeightHandler BlockByHeight,
	commitBlockHandler CommitBlock,
	p2pNeighbor Neighbors,
	uniCastHandler UniCastOutbound,
	blockP2pPeer BlockPeer,
	nodeInfoManager *nodeinfo.InfoManager,
) (BlockSync, error) {
	if cfg.RepeatDecayStep <= 0 {
		return nil, errors.New("RepeatDecayStep must be greater than zero")
	}
	bs := &blockSyncer{
		cfg:                  cfg,
		lastTipTime:          time.Time{},
		buf:                  newBlockBuffer(cfg.BufferSize, cfg.IntervalSize),
		tipHeightHandler:     tipHeightHandler,
		blockByHeightHandler: blockByHeightHandler,
		commitBlockHandler:   commitBlockHandler,
		p2pNeighbor:          p2pNeighbor,
		unicastOutbound:      uniCastHandler,
		blockP2pPeer:         blockP2pPeer,
		targetHeight:         0,
		nodeInfoManager:      nodeInfoManager,
	}
	if bs.cfg.Interval != 0 {
		bs.syncTask = routine.NewRecurringTask(bs.sync, bs.cfg.Interval)
		bs.syncStageTask = routine.NewRecurringTask(bs.syncStageChecker, bs.cfg.Interval)
	}
	atomic.StoreUint64(&bs.syncBlockIncrease, 0)
	return bs, nil
}

// commitBlocks commits the first candidate that is accepted. It reports whether
// one was committed, and whether any candidate failed to commit for a reason
// other than the node being paused or its remote block store lagging.
//
// A failed candidate's peer is blocked only when peerAttributable says the
// failure proves the peer served a bad block. Every other failure is logged and
// the peer is left alone: Pop returns every candidate buffered at the height,
// so one local fault (full disk, I/O error, corrupted index, a node on older
// rules) would otherwise block every peer that served the height.
func (bs *blockSyncer) commitBlocks(blks []*peerBlock) (committed bool, rejected bool) {
	for _, blk := range blks {
		if blk == nil {
			continue
		}
		err := bs.commitBlockHandler(blk.block)
		switch cause := errors.Cause(err); {
		case cause == nil:
			if blk.block.Height() > bs.lastTip {
				bs.lastTip = blk.block.Height()
				bs.lastTipTime = blk.block.Timestamp()
			}
			return true, rejected
		case cause == blockdao.ErrRemoteHeightTooLow:
			log.L().Info("remote height too low", zap.Uint64("height", blk.block.Height()))
		case cause == blockchain.ErrPaused:
			log.L().Info("blockchain is paused, skip committing block", zap.Uint64("height", blk.block.Height()))
		case peerAttributable(cause):
			rejected = true
			bs.blockP2pPeer(blk.pid)
			log.L().Warn("blocked peer that served an invalid block", zap.Error(err), zap.Uint64("height", blk.block.Height()), zap.String("peer", blk.pid))
		default:
			// Not provably the peer's fault: never punish from here.
			rejected = true
			log.L().Error("failed to commit block", zap.Error(err), zap.Uint64("height", blk.block.Height()), zap.String("peer", blk.pid))
		}
	}
	return false, rejected
}

// peerAttributable reports whether a commit failure proves that the peer
// served a bad block, so that blocking it is justified. It is a whitelist on
// purpose: a cause belongs here only if a valid block can never produce it on
// a healthy, up-to-date node, whatever the node's local state. Anything else,
// including every cause nobody has listed yet, must not block the peer.
//
// The commit path validates the footer first (a majority of the delegates must
// endorse the block hash, which covers the whole header), so any later failure
// is on a header the delegates agreed on. Such a failure either means the body
// does not match that header, which is the serving peer's doing, or that this
// node's state or rules disagree with the delegates, which is not.
//
// Deliberately left out:
//   - blockchain.ErrInvalidBlock (wrong prev hash): the endorsed block links to
//     a different parent than our tip, i.e. our chain or index has diverged.
//   - block.ErrDeltaStateMismatch, block.ErrReceiptRootMismatch,
//     block.ErrGasUsedMismatch, block.ErrBlobGasUsedMismatch,
//     blockchain.ErrActionNonce, blockchain.ErrBalance and
//     blockchain.ErrInsufficientGas: they come from executing the block on
//     local state, so corrupted state or a node on older rules reports them for
//     a valid block.
//   - the block signature check: it has no sentinel, and the endorsements
//     already cover the signed header, so it can only fail on a majority-endorsed
//     block when this node hashes the header differently (older binary).
//   - footer errors (endorsements, delegate set): they depend on the delegate
//     set this node derives from its own state.
func peerAttributable(cause error) bool {
	switch cause {
	case block.ErrTxRootMismatch:
		// The actions do not hash to the tx root of the endorsed header: the body
		// was altered or mis-assembled by whoever served it. It only depends on
		// the block's own bytes, never on local state.
		return true
	default:
		return false
	}
}

func (bs *blockSyncer) flushInfo() (time.Time, uint64) {
	bs.mu.Lock()
	defer bs.mu.Unlock()

	return bs.lastTipTime, bs.targetHeight
}

func (bs *blockSyncer) sync() {
	updateTime, targetHeight := bs.flushInfo()
	if updateTime.Add(bs.cfg.Interval).After(time.Now()) {
		return
	}
	intervals := bs.buf.GetBlocksIntervalsToSync(bs.tipHeightHandler(), targetHeight)
	// no sync
	if len(intervals) == 0 {
		return
	}
	// start syncing
	startingHeight := bs.tipHeightHandler()
	bs.mu.Lock()
	bs.startingHeight = startingHeight
	bs.mu.Unlock()
	log.L().Info("block sync intervals.",
		zap.Any("intervals", intervals),
		zap.Uint64("targetHeight", targetHeight))
	for i, interval := range intervals {
		bs.requestBlock(context.Background(), interval.Start, interval.End, bs.cfg.MaxRepeat-i/bs.cfg.RepeatDecayStep)
	}
}

func (bs *blockSyncer) requestBlock(ctx context.Context, start uint64, end uint64, repeat int) {
	if end < start {
		return
	}
	// Large configured intervals progress in bounded chunks on successive ticks.
	if end-start >= maxPendingPerPeer {
		end = start + maxPendingPerPeer - 1
	}
	peers, err := bs.p2pNeighbor()
	if err != nil {
		log.L().Error("failed to get neighbours", zap.Error(err))
		return
	}
	if len(peers) == 0 {
		log.L().Error("no peers")
		return
	}
	if repeat < 2 {
		repeat = 2
	}
	if repeat > len(peers) {
		repeat = len(peers)
	}
	for i := 0; i < repeat; i++ {
		var peer *peer.AddrInfo
		for j := 0; j < 10; j++ {
			peer = &peers[fastrand.Uint32n(uint32(len(peers)))]
			if bs.nodeInfoManager.MayHaveBlock(peer.ID.String(), start) {
				break
			}
		}
		if peer == nil {
			continue
		}
		// Register before sending: a response can arrive before Unicast returns.
		// Failed sends retain only a bounded, expiring allowance; a transport
		// error does not prove that the remote peer did not receive the request.
		if !bs.recordPendingRequest(peer.ID.String(), start, end, time.Now()) {
			continue
		}
		if err := bs.unicastOutbound(
			ctx,
			*peer,
			&iotexrpc.BlockSync{Start: start, End: end},
		); err != nil {
			log.L().Error("failed to request blocks", zap.Error(err), zap.String("peer", peer.ID.String()), zap.Uint64("start", start), zap.Uint64("end", end))
		}
	}
}

// ObserveHeight records the height of an authenticated broadcast header that
// cannot be processed yet because its parent is missing. Without it a lagging
// node learns the network height only from its own sync responses, and catches
// up a single interval per sync tick. The hint is clamped to the buffer window,
// the same bound processBlock applies to a block that is too far ahead.
func (bs *blockSyncer) ObserveHeight(height uint64) {
	if limit := bs.tipHeightHandler() + bs.cfg.BufferSize; height > limit {
		height = limit
	}
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if height > bs.targetHeight {
		bs.targetHeight = height
	}
}

func (bs *blockSyncer) TargetHeight() uint64 {
	bs.mu.RLock()
	defer bs.mu.RUnlock()
	return bs.targetHeight
}

// Start starts a block syncer
func (bs *blockSyncer) Start(ctx context.Context) error {
	log.L().Debug("Starting block syncer.")
	if bs.syncTask != nil {
		if err := bs.syncTask.Start(ctx); err != nil {
			return err
		}
	}
	if bs.syncStageTask != nil {
		return bs.syncStageTask.Start(ctx)
	}
	return nil
}

// Stop stops a block syncer
func (bs *blockSyncer) Stop(ctx context.Context) error {
	log.L().Debug("Stopping block syncer.")
	if bs.syncStageTask != nil {
		if err := bs.syncStageTask.Stop(ctx); err != nil {
			return err
		}
	}
	if bs.syncTask != nil {
		if err := bs.syncTask.Stop(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (bs *blockSyncer) ProcessBlock(ctx context.Context, peer string, blk *block.Block) error {
	if blk == nil {
		return errors.New("block is nil")
	}

	if height := bs.processBlock(peer, blk); height > 0 {
		// Retry promptly after all candidates fail; processBlock throttles each height.
		log.L().Info("re-requesting height whose buffered candidates all failed", zap.Uint64("height", height))
		bs.requestBlock(ctx, height, height, bs.cfg.MaxRepeat)
	}
	return nil
}

// processBlock buffers blk and commits as far as the buffer allows. It returns
// a height that has to be re-requested, or 0.
func (bs *blockSyncer) processBlock(peer string, blk *block.Block) uint64 {
	tip := bs.tipHeightHandler()
	added, targetHeight := bs.buf.AddBlock(tip, newPeerBlock(peer, blk))
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if targetHeight > bs.targetHeight {
		bs.targetHeight = targetHeight
	}
	if !added {
		return 0
	}
	var (
		syncedHeight = tip
		retry        uint64
	)
	for {
		next := syncedHeight + 1
		blks, _ := bs.buf.Pop(next)
		committed, rejected := bs.commitBlocks(blks)
		if !committed {
			if rejected {
				now := time.Now()
				cooldown := bs.cfg.Interval
				if cooldown <= 0 {
					cooldown = defaultRetryCooldown
				}
				if bs.lastRetryHeight != next || !now.Before(bs.lastRetryTime.Add(cooldown)) {
					bs.lastRetryHeight, bs.lastRetryTime = next, now
					retry = next
				}
			}
			break
		}
		syncedHeight++
	}
	log.L().Debug("flush blocks", zap.Uint64("start", tip), zap.Uint64("end", syncedHeight))
	return retry
}

func (bs *blockSyncer) ProcessSyncRequest(ctx context.Context, peer peer.AddrInfo, start uint64, end uint64) error {
	tip := bs.tipHeightHandler()
	if end > tip {
		log.L().Debug(
			"Do not have requested blocks",
			zap.Uint64("start", start),
			zap.Uint64("end", end),
			zap.Uint64("tipHeight", tip),
		)
		end = tip
	}
	if start > end {
		return nil
	}
	// Bound the egress a single request can force. GetBlocksIntervalsToSync
	// never asks for more than the sync window, so an honest requester is
	// unaffected; without the bound one small request makes this node read and
	// unicast the entire chain while holding a blockSync worker.
	if window := bs.cfg.BufferSize; window > 0 && end-start >= window {
		end = start + window - 1
		log.L().Debug(
			"Clamping sync request range",
			zap.Uint64("start", start),
			zap.Uint64("end", end),
			zap.Uint64("window", window),
		)
	}
	// Bound outbound service time for a single request, on top of the
	// per-block timeout in sendBlock. Block lookup is synchronous; its deadline
	// is checked cooperatively before outbound send. A requester cut off here
	// has received a prefix of the range and asks for the rest on its next sync
	// round.
	reqCtx, cancel := context.WithTimeout(ctx, syncRequestDeadlineFactor*bs.cfg.ProcessSyncRequestTTL)
	defer cancel()
	// TODO: send back multiple blocks in one shot
	for i := start; i <= end; i++ {
		if err := reqCtx.Err(); err != nil {
			return errors.Wrapf(err, "sync request from peer %s cut off at height %d of [%d, %d]",
				peer.ID, i, start, end)
		}
		// TODO: fetch block from buffer
		blk, err := bs.blockByHeightHandler(i)
		if err != nil {
			return err
		}
		if err := reqCtx.Err(); err != nil {
			return errors.Wrap(err, "sync request expired during block lookup")
		}
		if err := bs.sendBlock(reqCtx, peer, blk); err != nil {
			return err
		}
	}
	return nil
}

// sendBlock unicasts one block. The timeout is scoped to this call rather than
// deferred inside the caller's loop, where cancel funcs and their timers would
// accumulate for the whole requested range.
//
// The unicast runs on its own goroutine so that the caller, a blockSyncQ
// worker, is released when the timeout expires even if the transport does not
// honor ctx. Such a send is abandoned, not cancelled: its goroutine lives until
// the transport returns. admitSend therefore reserves a slot for every send
// before its goroutine is started, which bounds the goroutines inside the
// transport, and refuses a peer that still has an abandoned send outstanding.
func (bs *blockSyncer) sendBlock(ctx context.Context, peer peer.AddrInfo, blk *block.Block) error {
	pid := peer.ID.String()
	msg := blk.ConvertToBlockPb()
	// Nothing between this reservation and the goroutine below may fail: the
	// goroutine is what returns the slot.
	if err := bs.admitSend(pid); err != nil {
		return err
	}
	syncCtx, cancel := context.WithTimeout(ctx, bs.cfg.ProcessSyncRequestTTL)
	defer cancel()

	// Buffered so the goroutine never blocks on a caller that has given up.
	done := make(chan error, 1)
	var finished, abandoned bool // guarded by bs.sendMu
	go func() {
		var err error
		defer func() {
			// A panic here would otherwise escape the worker's recover in the
			// dispatcher and take the process down.
			if r := recover(); r != nil {
				err = errors.Errorf("panic while unicasting block: %v", r)
			}
			bs.sendMu.Lock()
			finished = true
			bs.sendsInTransport--
			if abandoned {
				if n := bs.abandonedSends[pid] - 1; n > 0 {
					bs.abandonedSends[pid] = n
				} else {
					delete(bs.abandonedSends, pid)
				}
			}
			bs.sendMu.Unlock()
			done <- err
		}()
		err = bs.unicastOutbound(syncCtx, peer, msg)
	}()

	select {
	case err := <-done:
		return err
	case <-syncCtx.Done():
	}
	bs.sendMu.Lock()
	if finished {
		// The send returned as the deadline fired; report its own result.
		bs.sendMu.Unlock()
		return <-done
	}
	abandoned = true
	if bs.abandonedSends == nil {
		bs.abandonedSends = make(map[string]int)
	}
	bs.abandonedSends[pid]++
	inTransport := bs.sendsInTransport
	bs.sendMu.Unlock()
	log.L().Warn("abandoned a block unicast that outlived its deadline",
		zap.String("peer", pid), zap.Uint64("height", blk.Height()),
		zap.Int("sendsInTransport", inTransport))
	return errors.Wrap(syncCtx.Err(), "block unicast did not return before its deadline")
}

// admitSend reserves a transport slot for one send to pid, or refuses it: the
// peer already has a send stuck past its deadline, or the node-wide budget is
// spent. Check and reservation happen under one lock, so concurrent callers
// cannot overshoot maxSendsInTransport. The slot is returned by the send
// goroutine in sendBlock.
func (bs *blockSyncer) admitSend(pid string) error {
	bs.sendMu.Lock()
	defer bs.sendMu.Unlock()
	if bs.abandonedSends[pid] >= maxAbandonedSendsPerPeer {
		return errors.Wrapf(errSendStalled, "peer %s", pid)
	}
	if bs.sendsInTransport >= maxSendsInTransport {
		return errors.Wrap(errSendStalled, "too many block unicasts in the transport")
	}
	bs.sendsInTransport++
	return nil
}

func (bs *blockSyncer) syncStageChecker() {
	tipHeight := bs.tipHeightHandler()
	bs.mu.Lock()
	defer bs.mu.Unlock()
	atomic.StoreUint64(&bs.syncBlockIncrease, tipHeight-bs.syncStageHeight)
	bs.syncStageHeight = tipHeight
}

func (bs *blockSyncer) SyncStatus() (uint64, uint64, uint64, string) {
	var syncSpeedDesc string
	syncBlockIncrease := atomic.LoadUint64(&bs.syncBlockIncrease)
	switch {
	case syncBlockIncrease == 1:
		syncSpeedDesc = "synced to blockchain tip"
	case bs.cfg.Interval == 0:
		syncSpeedDesc = "no sync task"
	default:
		syncSpeedDesc = fmt.Sprintf("sync in progress at %.1f blocks/sec", float64(syncBlockIncrease)/bs.cfg.Interval.Seconds())
	}
	bs.mu.RLock()
	startingHeight, targetHeight := bs.startingHeight, bs.targetHeight
	bs.mu.RUnlock()
	return startingHeight, bs.tipHeightHandler(), targetHeight, syncSpeedDesc
}

// BuildReport builds a report of block syncer
func (bs *blockSyncer) BuildReport() string {
	startingHeight, tipHeight, targetHeight, syncSpeedDesc := bs.SyncStatus()
	return fmt.Sprintf(
		"BlockSync startingHeight: %d, tipHeight: %d, targetHeight: %d, %s",
		startingHeight,
		tipHeight,
		targetHeight,
		syncSpeedDesc,
	)
}
