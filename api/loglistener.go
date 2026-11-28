package api

import (
	"sync"

	"github.com/iotexproject/go-pkgs/bloom"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/api/logfilter"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
)

// _receiptsBloom holds the logs bloom of the latest block handed to the log
// listeners, derived from the block's receipts.
//
// The listeners pre-filter on a bloom derived from the receipts they match
// against rather than on the header bloom: a bloom has no false negatives, so
// pre-filtering on it never drops a matching log. The chain listener hands the same block to
// every subscriber in turn, so the single slot derives the bloom once per
// block, not once per subscriber.
//
// It is block.ReceiptsLogsBloom, the derivation of block production without
// its Aleutian gate, on purpose: the pre-filter only needs a bloom without
// false negatives over the receipts it matches, which this is at any height.
// Before Aleutian a header carries no bloom and the listeners matched every
// block in full; a derived bloom there only skips blocks that cannot match.
var _receiptsBloom receiptsBloomCache

type receiptsBloomCache struct {
	mu  sync.Mutex
	blk *block.Block
	bf  bloom.BloomFilter
}

func (c *receiptsBloomCache) get(blk *block.Block) bloom.BloomFilter {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blk != blk {
		c.bf = block.ReceiptsLogsBloom(blk.Receipts)
		c.blk = blk
	}
	return c.bf
}

// _streamLogs shares the latest block's immutable log protobufs across all
// gRPC subscribers, including during filtering. Committed blocks must not be
// mutated, and replacing the cache slot leaves queued logs intact.
var _streamLogs streamLogsCache

type streamLogsCache struct {
	mu   sync.Mutex
	blk  *block.Block
	logs []*iotextypes.Log
}

func (c *streamLogsCache) get(blk *block.Block) []*iotextypes.Log {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blk != blk {
		var logs []*iotextypes.Log
		blkHash := blk.HashBlock()
		for _, receipt := range blk.Receipts {
			for _, log := range receipt.Logs() {
				pb := log.ConvertToLogPb()
				pb.BlkHash = blkHash[:]
				logs = append(logs, pb)
			}
		}
		c.logs = logs
		c.blk = blk
	}
	return c.logs
}

type gRPCLogListener struct {
	logFilter *logfilter.LogFilter
	sender    *streamSender
}

// NewGRPCLogListener returns a new log listener
func NewGRPCLogListener(in *logfilter.LogFilter, handler streamHandler, errChan chan error) apitypes.Responder {
	return &gRPCLogListener{
		logFilter: in,
		sender:    newStreamSender("logs", handler, errChan),
	}
}

// Respond to new block. Matching logs are queued, not written inline; see
// streamSender for why the write must not happen on this goroutine.
func (ll *gRPCLogListener) Respond(_ string, blk *block.Block) error {
	if !ll.logFilter.ExistInBloomFilter(_receiptsBloom.get(blk)) {
		return nil
	}
	// Protobuf log items (including their data) are shared across subscribers.
	// The sender enforces the item budget only when a backlog already exists.
	var msgs []interface{}
	for _, e := range _streamLogs.get(blk) {
		if !ll.logFilter.MatchesLog(e) {
			continue
		}
		msgs = append(msgs, &iotexapi.StreamLogsResponse{Log: e})
	}
	return ll.sender.enqueue(msgs...)
}

// Exit ends the subscription and releases the RPC handler
func (ll *gRPCLogListener) Exit() {
	ll.sender.fail(nil)
}

type web3LogListener struct {
	logFilter *logfilter.LogFilter
	sender    *streamSender
}

// NewWeb3LogListener returns a new websocket block listener
func NewWeb3LogListener(filter *logfilter.LogFilter, handler streamHandler) apitypes.Responder {
	return newWeb3LogListener(filter, handler)
}

func newWeb3LogListener(filter *logfilter.LogFilter, handler streamHandler) *web3LogListener {
	return &web3LogListener{
		logFilter: filter,
		// nobody waits on a websocket subscription's outcome: a failed write
		// ends the subscription and the next Respond evicts it
		sender: newStreamSender("web3Logs", handler, make(chan error, 1)),
	}
}

// Respond to new block. Matching logs are queued as one group, not written
// inline; see streamSender.
func (ll *web3LogListener) Respond(id string, blk *block.Block) error {
	if !ll.logFilter.ExistInBloomFilter(_receiptsBloom.get(blk)) {
		return nil
	}
	blkHash := blk.HashBlock()
	logs := ll.logFilter.MatchLogs(blk.Receipts)
	if len(logs) == 0 {
		return nil
	}
	msgs := make([]interface{}, 0, len(logs))
	for _, e := range logs {
		msgs = append(msgs, &streamResponse{
			id: id,
			result: &getLogsResult{
				blockHash: blkHash,
				log:       e,
			},
		})
	}
	return ll.sender.enqueue(msgs...)
}

// Exit ends the subscription
func (ll *web3LogListener) Exit() {
	ll.sender.fail(nil)
}
