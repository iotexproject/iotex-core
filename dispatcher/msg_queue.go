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
	maxInflightPerPeer = 2
	maxQueueBytes      = 64 << 20
	actionQ            = "action"
	blockQ             = "block"
	blockSyncQ         = "blockSync"
	consensusQ         = "consensus"
	miscQ              = "misc"
)

type (
	queueLimit struct {
		counts map[string]int
		limit  int
		mu     sync.RWMutex
	}
	// inflightLimit bounds concurrent handling of each peer's block requests.
	inflightLimit struct {
		mu       sync.Mutex
		inflight map[string]int        // requests being served per peer
		parked   map[string][]*message // dequeued requests waiting for their peer's slot
	}
	msgQueueMgr struct {
		queues               map[string]msgQueue
		bytesMu              sync.Mutex
		pendingBytes         map[msgQueue]int
		blockRequestPeers    queueLimit
		blockRequestInflight inflightLimit
		wg                   sync.WaitGroup
		handleMsg            func(msg *message)
		quit                 chan struct{}
		stopOnce             sync.Once
		queueMu              sync.RWMutex // serializes shutdown with enqueue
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
		queues:               queues,
		pendingBytes:         make(map[msgQueue]int),
		blockRequestPeers:    queueLimit{counts: make(map[string]int), limit: int(cfg.blockSyncLimit), mu: sync.RWMutex{}},
		blockRequestInflight: inflightLimit{inflight: make(map[string]int), parked: make(map[string][]*message)},
		handleMsg:            handler,
		quit:                 make(chan struct{}),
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
	m.stopOnce.Do(func() {
		m.queueMu.Lock()
		close(m.quit)
		m.queueMu.Unlock()
		m.wg.Wait()
		// Enqueue is disabled and all consumers have exited, so retained
		// messages can be drained without racing service or parking.
		for name, queue := range m.queues {
		drainQueue:
			for {
				select {
				case msg := <-queue:
					m.releaseBytes(queue, proto.Size(msg.msg))
					if name == blockSyncQ {
						m.blockRequestPeers.decrement(msg.peer)
					}
				default:
					break drainQueue
				}
			}
		}
		f := &m.blockRequestInflight
		f.mu.Lock()
		defer f.mu.Unlock()
		for peer, requests := range f.parked {
			for _, msg := range requests {
				m.blockRequestPeers.decrement(peer)
				m.releaseBytes(m.queues[blockSyncQ], proto.Size(msg.msg))
			}
			delete(f.parked, peer)
		}
	})
	return nil
}

func (m *msgQueueMgr) consume(q string) {
	defer m.wg.Done()
	for {
		select {
		case msg := <-m.queues[q]:
			if q != blockSyncQ {
				m.releaseBytes(m.queues[q], proto.Size(msg.msg))
			}
			m.handleDequeued(q, msg)
		case <-m.quit:
			log.L().Debug("message handler is terminated.")
			return
		}
	}
}

// handleDequeued handles a message a worker took off queue q.
//
// A BLOCK_REQUEST is subject to two separate per-peer bounds:
//
//   - blockRequestPeers caps how many of a peer's requests may be waiting
//     (blockSyncLimit). The slot is given back as soon as a worker starts
//     serving the request, so an honest peer that sends its sync intervals in a
//     burst gets the next ones admitted while the first is still being served.
//   - blockRequestInflight allows two concurrent requests per peer, leaving
//     two of the four blockSyncQ workers available for other peers.
//
// Requests dequeued at the in-flight limit are parked. They retain both their
// blockRequestPeers reservations and byte accounting until service or shutdown.
func (m *msgQueueMgr) handleDequeued(q string, msg *message) {
	if q != blockSyncQ {
		m.handleMsgOnQueue(q, msg)
		return
	}
	if !m.blockRequestInflight.acquireOrPark(msg) {
		return
	}
	for {
		m.serveBlockRequest(msg)
		select {
		case <-m.quit:
			return
		default:
		}
		if msg = m.blockRequestInflight.resume(msg.peer); msg == nil {
			return
		}
	}
}

// serveBlockRequest runs the handler for a BLOCK_REQUEST whose peer's in-flight
// slot the caller holds. The slot is released by defer, so it is given back
// even when the handler panics, whether or not handleMsgOnQueue recovers it.
func (m *msgQueueMgr) serveBlockRequest(msg *message) {
	defer m.blockRequestInflight.release(msg.peer)
	m.blockRequestPeers.decrement(msg.peer)
	m.releaseBytes(m.queues[blockSyncQ], proto.Size(msg.msg))
	m.handleMsgOnQueue(blockSyncQ, msg)
}

// acquireOrPark takes the in-flight slot of msg's peer and reports true. If the
// peer is at its in-flight limit it parks msg instead and reports false.
func (f *inflightLimit) acquireOrPark(msg *message) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inflight[msg.peer] >= maxInflightPerPeer {
		f.parked[msg.peer] = append(f.parked[msg.peer], msg)
		return false
	}
	f.inflight[msg.peer]++
	return true
}

func (f *inflightLimit) release(peer string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inflight[peer]--
	if f.inflight[peer] == 0 {
		delete(f.inflight, peer)
	}
}

// resume hands the caller the peer's oldest parked request together with the
// in-flight slot, or nil if there is none. It also returns nil when another
// worker took the slot since release: that worker calls resume when it is done,
// so a parked request is never stranded.
func (f *inflightLimit) resume(peer string) *message {
	f.mu.Lock()
	defer f.mu.Unlock()
	parked := f.parked[peer]
	if f.inflight[peer] >= maxInflightPerPeer || len(parked) == 0 {
		return nil
	}
	msg := parked[0]
	if len(parked) == 1 {
		delete(f.parked, peer)
	} else {
		parked[0] = nil
		f.parked[peer] = parked[1:]
	}
	f.inflight[peer]++
	return msg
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
	m.queueMu.RLock()
	defer m.queueMu.RUnlock()
	select {
	case <-m.quit:
		return false
	default:
	}
	var (
		queue    msgQueue
		reserved bool
		queued   bool
	)
	// A block-request slot is reserved below and released when a worker starts
	// serving the request (see handleDequeued). Release the reservation here on
	// every path out of this function that does not enqueue.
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
		if msg.peer == "" {
			return false
		}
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
