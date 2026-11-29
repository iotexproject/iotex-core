package dispatcher

import (
	"context"
	"runtime/debug"
	"sync"

	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

var _ lifecycle.Stopper = (*msgQueueMgr)(nil)

const (
	maxQueueBytes = 64 << 20
	actionQ       = "action"
	blockQ        = "block"
	blockSyncQ    = "blockSync"
	consensusQ    = "consensus"
	miscQ         = "misc"
)

type (
	queueLimit struct {
		counts map[string]int
		limit  int
		mu     sync.RWMutex
	}
	msgQueueMgr struct {
		queues            map[string]msgQueue
		bytesMu           sync.Mutex
		pendingBytes      map[msgQueue]int
		blockRequestPeers queueLimit
		wg                sync.WaitGroup
		handleMsg         func(msg *message)
		quit              chan struct{}
		stopOnce          sync.Once
	}
	msgQueue       chan *message
	msgQueueConfig struct {
		actionChanSize uint
		blockChanSize  uint
		blockSyncSize  uint
		blockSyncLimit uint
		consensusSize  uint
		miscSize       uint
	}
)

func (q *queueLimit) increment(peer string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.counts[peer] >= q.limit {
		return false
	}
	q.counts[peer]++
	return true
}

func (q *queueLimit) decrement(peer string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := q.counts[peer]
	if n <= 0 {
		delete(q.counts, peer)
		return
	}
	if n--; n == 0 {
		// drop the key rather than keep a zero: otherwise the map retains an
		// entry for every peer that ever sent a block request.
		delete(q.counts, peer)
		return
	}
	q.counts[peer] = n
}

func newMsgQueueMgr(cfg msgQueueConfig, handler func(msg *message)) *msgQueueMgr {
	queues := make(map[string]msgQueue)
	queues[actionQ] = make(chan *message, cfg.actionChanSize)
	queues[blockQ] = make(chan *message, cfg.blockChanSize)
	queues[blockSyncQ] = make(chan *message, cfg.blockSyncSize)
	queues[consensusQ] = make(chan *message, cfg.consensusSize)
	queues[miscQ] = make(chan *message, cfg.miscSize)
	return &msgQueueMgr{
		queues:            queues,
		pendingBytes:      make(map[msgQueue]int),
		blockRequestPeers: queueLimit{counts: make(map[string]int), limit: int(cfg.blockSyncLimit), mu: sync.RWMutex{}},
		handleMsg:         handler,
		quit:              make(chan struct{}),
	}
}

func (m *msgQueueMgr) Start(ctx context.Context) error {
	for i := 0; i <= 4; i++ {
		m.wg.Add(1)
		go m.consume(actionQ)
	}

	m.wg.Add(1)
	go m.consume(blockQ)

	for i := 0; i <= 2; i++ {
		m.wg.Add(1)
		go m.consume(blockSyncQ)
	}
	m.wg.Add(1)
	go m.consume(blockSyncQ)

	m.wg.Add(1)
	go m.consume(consensusQ)

	m.wg.Add(1)
	go m.consume(miscQ)
	return nil
}

func (m *msgQueueMgr) Stop(context.Context) error {
	m.stopOnce.Do(func() { close(m.quit) })
	m.wg.Wait()
	return nil
}

func (m *msgQueueMgr) consume(q string) {
	defer m.wg.Done()
	for {
		select {
		case msg := <-m.queues[q]:
			m.releaseBytes(m.queues[q], proto.Size(msg.msg))
			if q == blockSyncQ {
				m.blockRequestPeers.decrement(msg.peer)
			}
			m.handleMsgOnQueue(q, msg)
		case <-m.quit:
			log.L().Debug("message handler is terminated.")
			return
		}
	}
}

// recoverableQ lists the queues whose handlers do not mutate committed chain
// state. A panic there is confined to the message that caused it, so the worker
// can log it and move on instead of taking the process down.
//
// blockQ is deliberately absent: ChainService.HandleBlock runs
// blocksync.ProcessBlock, which calls commitBlocks inline on the worker while
// holding bs.mu. A panic raised there may be a deliberate unrecoverable-state
// signal (see FeatureCtx.PanicUnrecoverableError) and unwinding it would
// release bs.mu over half-applied state, so blockQ keeps today's fail-stop
// behaviour.
//
// blockSyncQ is recoverable: it serves a peer's BLOCK_REQUEST via
// ChainService.HandleSyncRequest -> blocksync.ProcessSyncRequest, which is
// read-only -- it reads stored blocks and unicasts them to the peer, never
// taking bs.mu and never committing. A panic there leaves no half-applied
// state behind, so recovering drops only that request.
var recoverableQ = map[string]bool{
	actionQ:    true,
	blockSyncQ: true,
	consensusQ: true,
	miscQ:      true,
}

// handleMsgOnQueue runs the message handler, with a panic boundary on the
// queues where recovering is safe. A malformed inbound message then costs the
// message, not the node.
func (m *msgQueueMgr) handleMsgOnQueue(q string, msg *message) {
	if recoverableQ[q] {
		defer func() {
			if r := recover(); r != nil {
				msgPanicMtc.WithLabelValues(q, msg.msgType.String()).Inc()
				log.L().Error("recovered from a panic while handling an inbound message",
					zap.String("queue", q),
					zap.String("msgType", msg.msgType.String()),
					zap.String("peer", msg.peer),
					zap.Any("panic", r),
					zap.ByteString("stack", debug.Stack()),
				)
			}
		}()
	}
	m.handleMsg(msg)
}

func (m *msgQueueMgr) Queue(msg *message, subscriber Subscriber) bool {
	var (
		queue    msgQueue
		reserved bool
		queued   bool
	)
	// A block-request slot is reserved below and released only by a successful
	// dequeue in consume(). Every path out of this function that does not
	// enqueue must therefore release it here -- otherwise a peer whose requests
	// are dropped (a full queue, a subscriber filter) leaks a slot per drop and
	// is locked out of block sync for good after blockSyncLimit drops.
	defer func() {
		if reserved && !queued {
			m.blockRequestPeers.decrement(msg.peer)
		}
	}()
	switch msg.msgType {
	case iotexrpc.MessageType_ACTION, iotexrpc.MessageType_ACTIONS, iotexrpc.MessageType_ACTION_HASH, iotexrpc.MessageType_ACTION_REQUEST:
		queue = m.queues[actionQ]
	case iotexrpc.MessageType_BLOCK:
		queue = m.queues[blockQ]
	case iotexrpc.MessageType_BLOCK_REQUEST:
		if !m.blockRequestPeers.increment(msg.peer) {
			log.L().Warn("Peer has reached the block sync request limit.", zap.String("peer", msg.peer), zap.Int("limit", m.blockRequestPeers.limit))
			return false
		}
		reserved = true
		queue = m.queues[blockSyncQ]
	case iotexrpc.MessageType_CONSENSUS:
		queue = m.queues[consensusQ]
	default:
		queue = m.queues[miscQ]
	}
	if !subscriber.Filter(msg.msgType, msg.msg, cap(queue)) {
		log.L().Debug("Message filtered by subscriber.", zap.Uint32("chainID", msg.chainID), zap.String("msgType", msg.msgType.String()))
		return false
	}
	size := proto.Size(msg.msg)
	m.bytesMu.Lock()
	if size > maxQueueBytes-m.pendingBytes[queue] {
		m.bytesMu.Unlock()
		return false
	}
	m.pendingBytes[queue] += size
	m.bytesMu.Unlock()
	select {
	case queue <- msg:
		queued = true
	default:
		m.releaseBytes(queue, size)
		log.L().Warn("Queue is full.", zap.Any("msgType", msg.msgType))
		return false
	}
	subscriber.ReportFullness(msg.ctx, msg.msgType, msg.msg, float32(len(queue))/float32(cap(queue)))
	return true
}

func (m *msgQueueMgr) releaseBytes(q msgQueue, size int) {
	m.bytesMu.Lock()
	defer m.bytesMu.Unlock()
	m.pendingBytes[q] -= size
}
