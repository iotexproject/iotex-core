// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"sync"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

const (
	// Bound queued block groups; the gRPC log backlog budget includes in-flight logs.
	streamSendQueueSize        = 16
	maxQueuedLogsPerSubscriber = 1024
	streamSendTimeout          = 5 * time.Second
)

// errSlowStreamConsumer is returned to the chain listener so it evicts the
// subscription; the RPC handler turns it into a ResourceExhausted status.
var errSlowStreamConsumer = errors.New("stream consumer too slow, dropping subscription")

// streamSender decouples Responder.Respond from the actual stream write.
//
// Respond runs on the single goroutine that fans every committed block out to
// every subscriber, and that goroutine is what blockchain.commitBlock waits on
// while CommitBlock holds the chain write lock. A gRPC stream write, by
// contrast, can block for as long as the peer is not reading: HTTP/2 flow
// control has no deadline and keepalive does not help, because the peer's
// transport answers PINGs whether or not the application reads. Writing to the
// stream directly from Respond would therefore couple block commitment to the
// slowest stream consumer.
//
// So Respond only enqueues, and never blocks: a bounded queue is drained by one
// goroutine per subscription. A blocked write now costs exactly that one
// goroutine, which unblocks when the RPC handler returns and the stream is torn
// down. Overflow drops the subscription rather than slowing the fan-out.
type streamSender struct {
	kind    string
	handle  streamHandler
	errChan chan error
	queue   chan []interface{}
	closed  chan struct{}
	once    sync.Once
	mu      sync.Mutex
	pending int
	done    chan struct{}
}

func newStreamSender(kind string, handle streamHandler, errChan chan error) *streamSender {
	s := &streamSender{
		kind:    kind,
		handle:  handle,
		errChan: errChan,
		queue:   make(chan []interface{}, streamSendQueueSize),
		closed:  make(chan struct{}),
		done:    make(chan struct{}),
	}
	go s.run()
	return s
}

// enqueue hands one block's worth of messages to the writer goroutine as a
// single queue slot. It never blocks: if the queue is full the subscription is
// terminated and the error is returned so the caller evicts this responder.
//
// gRPC log subscriptions also have an item budget when logs are already pending.
// An empty sender accepts one block of any size so a large block alone cannot
// evict a healthy reader. WebSocket log groups hold one shared block reference,
// so the block-group cap bounds their backlog without per-log allocations.
func (s *streamSender) enqueue(msgs ...interface{}) error {
	if len(msgs) == 0 {
		return nil
	}
	s.mu.Lock()
	select {
	case <-s.closed:
		s.mu.Unlock()
		return errSlowStreamConsumer
	default:
	}
	if s.kind != "logs" || s.pending == 0 || s.pending+len(msgs) <= maxQueuedLogsPerSubscriber {
		select {
		case s.queue <- msgs:
			s.pending += len(msgs)
			s.mu.Unlock()
			return nil
		default:
		}
	}
	s.mu.Unlock()
	apiStreamDropMtc.WithLabelValues(s.kind).Inc()
	s.fail(errSlowStreamConsumer)
	return errSlowStreamConsumer
}

func (s *streamSender) run() {
	defer func() {
		s.mu.Lock()
		s.pending = 0
		s.mu.Unlock()
		close(s.done)
	}()
	for {
		select {
		case <-s.closed:
			return
		case group := <-s.queue:
			for i, msg := range group {
				select {
				case <-s.closed:
					return
				default:
				}
				// Returning the RPC handler tears down HTTP/2 and unblocks Send. Do not
				// spawn a new send goroutine on timeout: each subscriber has one writer.
				var timer *time.Timer
				if s.kind == "blocks" || s.kind == "logs" {
					timer = time.AfterFunc(streamSendTimeout, func() { s.fail(errSlowStreamConsumer) })
				}
				_, err := s.handle(msg)
				if timer != nil {
					timer.Stop()
				}
				group[i] = nil
				s.mu.Lock()
				s.pending--
				s.mu.Unlock()
				if err != nil {
					log.L().Info("error writing to stream", zap.String("stream", s.kind), zap.Error(err))
					s.fail(err)
					return
				}
			}
		}
	}
}

// fail ends the subscription exactly once and reports err to the RPC handler.
// The send is non-blocking and errChan is never closed, so neither Exit nor a
// write error can deadlock a caller that is holding the chain listener lock.
func (s *streamSender) fail(err error) {
	s.once.Do(func() {
		s.mu.Lock()
		close(s.closed)
		// Release queued references immediately, even while Send is blocked.
	drain:
		for {
			select {
			case group := <-s.queue:
				s.pending -= len(group)
			default:
				break drain
			}
		}
		s.mu.Unlock()
		select {
		case s.errChan <- err:
		default:
		}
	})
}
