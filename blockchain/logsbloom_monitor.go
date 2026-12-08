package blockchain

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

var (
	_logsBloomMismatchMtc = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "iotex_block_logs_bloom_mismatch_total",
		Help: "Committed blocks whose header logs bloom differs from the one re-derived from this node's receipts.",
	})
	// mismatches come at most at the block rate; the limiter keeps a run of
	// them from filling the log
	_logsBloomMismatchLog = rate.Sometimes{Interval: 10 * time.Second}
)

func init() {
	prometheus.MustRegister(_logsBloomMismatchMtc)
}

// monitorLogsBloom re-derives the logs bloom of a block that has just been
// committed from this node's receipts, the way block production does, and
// reports a header that differs. It is observation only: a mismatch never
// fails or delays the commit, and nothing here can panic into the commit path.
func monitorLogsBloom(g *genesis.Blockchain, blk *block.Block) (matched bool) {
	matched = true
	defer func() {
		if r := recover(); r != nil {
			log.L().Error("panic while checking the logs bloom of a committed block", zap.Any("panic", r))
			matched = true
		}
	}()
	if blk == nil {
		return
	}
	if blk.Receipts == nil && len(blk.Actions) > 0 {
		// receipts were not produced on this node (no state factory indexing
		// the block): nothing trustworthy to compare with
		return
	}
	if blk.Header.LogsBloomMatches(block.CalculateLogsBloom(g, blk.Height(), blk.Receipts)) {
		return
	}
	matched = false
	_logsBloomMismatchMtc.Inc()
	_logsBloomMismatchLog.Do(func() {
		var producer string
		if pk := blk.PublicKey(); pk != nil {
			if addr := pk.Address(); addr != nil {
				producer = addr.String()
			}
		}
		h := blk.HashBlock()
		log.L().Error("committed block carries a logs bloom that does not match its receipts",
			zap.Uint64("height", blk.Height()),
			log.Hex("hash", h[:]),
			zap.String("producer", producer),
			zap.Int("receipts", len(blk.Receipts)))
	})
	return
}
