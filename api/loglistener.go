package api

import (
	"slices"
	"sync"

	"github.com/iotexproject/go-pkgs/bloom"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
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
// gRPC and WebSocket subscribers, including during filtering. Committed blocks
// must not be mutated; replacing the cache slot leaves queued logs intact.
var _streamLogs streamLogsCache

type streamLogsCache struct {
	mu      sync.Mutex
	blk     *block.Block
	blkHash hash.Hash256
	index   *blockLogIndex
}

type streamLog struct {
	pb  *iotextypes.Log
	log *action.Log
}

func (c *streamLogsCache) get(blk *block.Block) ([]streamLog, hash.Hash256) {
	index, blkHash := c.getIndex(blk)
	return index.entries, blkHash
}

func (c *streamLogsCache) getIndex(blk *block.Block) (*blockLogIndex, hash.Hash256) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blk != blk {
		var logs []streamLog
		blkHash := blk.HashBlock()
		for _, receipt := range blk.Receipts {
			for _, log := range receipt.Logs() {
				pb := log.ConvertToLogPb()
				pb.BlkHash = blkHash[:]
				logs = append(logs, streamLog{pb: pb, log: log})
			}
		}
		c.index = newBlockLogIndex(logs)
		c.blkHash = blkHash
		c.blk = blk
	}
	return c.index, c.blkHash
}

// blockLogIndex is immutable and built once per block. Posting lists are in
// receipt/log order. Topic slots also index prefix length: even wildcard slots
// require that the log contain that many topics.
type blockLogIndex struct {
	entries   []streamLog
	byAddr    map[string][]int
	byTopic   []map[string][]int
	withTopic [][]int
}

func newBlockLogIndex(entries []streamLog) *blockLogIndex {
	idx := &blockLogIndex{entries: entries, byAddr: make(map[string][]int)}
	for i, entry := range entries {
		idx.byAddr[entry.pb.ContractAddress] = append(idx.byAddr[entry.pb.ContractAddress], i)
		for slot, topic := range entry.pb.Topics {
			if slot == len(idx.byTopic) {
				idx.byTopic = append(idx.byTopic, make(map[string][]int))
				idx.withTopic = append(idx.withTopic, nil)
			}
			key := string(topic)
			idx.byTopic[slot][key] = append(idx.byTopic[slot][key], i)
			idx.withTopic[slot] = append(idx.withTopic[slot], i)
		}
	}
	return idx
}

// matchIndices returns at most limit matches, or shared=true for an
// unconstrained filter. Alternatives within one constraint form a union; only
// the smallest constraint's posting lists undergo exact matching.
func (idx *blockLogIndex) matchIndices(filter *logfilter.LogFilter, limit int) (matches []int, shared bool) {
	addresses, topics := filter.Constraints()
	if len(addresses) == 0 && len(topics) == 0 {
		return nil, len(idx.entries) > 0
	}
	var candidates [][]int
	smallest := len(idx.entries) + 1
	choose := func(lists [][]int, size int) {
		if size < smallest {
			candidates, smallest = lists, size
		}
	}
	if len(addresses) > 0 {
		lists := make([][]int, 0, len(addresses))
		seen := make(map[string]bool, len(addresses))
		size := 0
		for _, addr := range addresses {
			if seen[addr] {
				continue
			}
			seen[addr] = true
			if list := idx.byAddr[addr]; len(list) > 0 {
				lists = append(lists, list)
				size += len(list)
			}
		}
		if size == 0 {
			return nil, false
		}
		choose(lists, size)
	}
	if len(topics) > 0 {
		if len(topics) > len(idx.byTopic) {
			return nil, false
		}
		list := idx.withTopic[len(topics)-1]
		choose([][]int{list}, len(list))
	}
	for slot, alternatives := range topics {
		if alternatives == nil || len(alternatives.Topic) == 0 {
			continue
		}
		lists := make([][]int, 0, len(alternatives.Topic))
		seen := make(map[string]bool, len(alternatives.Topic))
		size := 0
		for _, topic := range alternatives.Topic {
			key := string(topic)
			if seen[key] {
				continue
			}
			seen[key] = true
			if list := idx.byTopic[slot][key]; len(list) > 0 {
				lists = append(lists, list)
				size += len(list)
			}
		}
		if size == 0 {
			return nil, false
		}
		choose(lists, size)
	}
	for _, list := range candidates {
		for _, i := range list {
			if filter.MatchesLog(idx.entries[i].pb) {
				matches = append(matches, i)
				if len(matches) == limit {
					return matches, false
				}
			}
		}
	}
	// Alternative posting lists are disjoint but may interleave.
	slices.Sort(matches)
	return matches, false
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
	entries, _ := _streamLogs.get(blk)
	for _, e := range entries {
		if !ll.logFilter.MatchesLog(e.pb) {
			continue
		}
		msgs = append(msgs, &iotexapi.StreamLogsResponse{Log: e.pb})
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

// web3LogBlock shares dense blocks and owns a small slice for sparse matches.
// Per-log responses are created by the subscriber's writer.
type web3LogBlock struct {
	id      string
	blkHash hash.Hash256
	logs    []streamLog
	matched bool
}

func newWeb3LogListener(filter *logfilter.LogFilter, handler streamHandler) *web3LogListener {
	ll := &web3LogListener{logFilter: filter}
	// No messages can be queued until construction returns, so sender is set
	// before the writer can invoke this closure.
	ll.sender = newStreamSender("web3Logs", func(in interface{}) (int, error) {
		b, ok := in.(*web3LogBlock)
		if !ok {
			return handler(in)
		}
		for _, entry := range b.logs {
			select {
			case <-ll.sender.closed:
				return 0, nil
			default:
			}
			if !b.matched && !filter.MatchesLog(entry.pb) {
				continue
			}
			if _, err := handler(&streamResponse{
				id:     b.id,
				result: &getLogsResult{blockHash: b.blkHash, log: entry.log},
			}); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}, make(chan error, 1))
	return ll
}

// Respond uses the block index to queue sparse matches or a shared dense block.
// Dense blocks are filtered lazily on the writer goroutine.
func (ll *web3LogListener) Respond(id string, blk *block.Block) error {
	index, blkHash := _streamLogs.getIndex(blk)
	const sparseLimit = 64
	matches, shared := index.matchIndices(ll.logFilter, sparseLimit+1)
	if !shared && len(matches) == 0 {
		return nil
	}
	payload := &web3LogBlock{id: id, blkHash: blkHash, logs: index.entries}
	if !shared && len(matches) <= sparseLimit && len(matches)*2 < len(index.entries) {
		payload.logs = make([]streamLog, len(matches))
		for i, match := range matches {
			payload.logs[i] = index.entries[match]
		}
		payload.matched = true
	}
	return ll.sender.enqueue(payload)
}

// Exit ends the subscription
func (ll *web3LogListener) Exit() {
	ll.sender.fail(nil)
}
