package rolldpos

import (
	"time"

	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

// errLogsBloomMismatch is returned, instead of an endorsement, for a proposal
// whose header logs bloom differs from the one its receipts give
var errLogsBloomMismatch = errors.New("proposal header logs bloom does not match its receipts")

var (
	_logsBloomRefusedMtc = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "iotex_consensus_logs_bloom_refused_total",
		Help: "Proposals this node refused to endorse because their header logs bloom does not match their receipts.",
	})
	_logsBloomRefusedLog = rate.Sometimes{Interval: 10 * time.Second}
)

func init() {
	prometheus.MustRegister(_logsBloomRefusedMtc)
}

// WithLogsBloomCheck sets whether this node withholds its PROPOSAL endorsement
// from a proposal whose header logs bloom differs from the bloom block
// production derives from the receipts this node computed for it. g supplies
// the Aleutian height that gates the bloom, the same one block production uses.
// It is node-local endorsement policy, not a block validity rule: validation,
// commit and block sync are unchanged, so the fleet cannot split at any
// adoption rate.
func WithLogsBloomCheck(enabled bool, g genesis.Blockchain) Option {
	return func(ctx *rollDPoSCtx) {
		ctx.checkLogsBloom = enabled
		ctx.bloomGenesis = g
	}
}

// verifyProposalLogsBloom compares the header logs bloom of a proposal that
// passed ValidateBlock with the one derived from the receipts ValidateBlock
// left on it. Without receipts to compare with it does not refuse: an honest
// proposal must never be refused.
func (ctx *rollDPoSCtx) verifyProposalLogsBloom(blk *block.Block) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.L().Error("panic while checking the logs bloom of a proposal", zap.Any("panic", r))
			err = nil
		}
	}()
	if blk.Receipts == nil && len(blk.Actions) > 0 {
		ctx.logger().Warn("no receipts to check the logs bloom of the proposal against", zap.Uint64("height", blk.Height()))
		return nil
	}
	if blk.Header.LogsBloomMatches(block.CalculateLogsBloom(&ctx.bloomGenesis, blk.Height(), blk.Receipts)) {
		return nil
	}
	return errLogsBloomMismatch
}

func (ctx *rollDPoSCtx) logLogsBloomRefusal(blk *block.Block, blkHash []byte) {
	_logsBloomRefusedMtc.Inc()
	_logsBloomRefusedLog.Do(func() {
		var producer string
		if pk := blk.PublicKey(); pk != nil {
			if addr := pk.Address(); addr != nil {
				producer = addr.String()
			}
		}
		ctx.loggerWithStats().Warn("refuse to endorse a proposal whose logs bloom does not match its receipts",
			zap.Uint64("height", blk.Height()),
			log.Hex("block", blkHash),
			zap.String("producer", producer))
	})
}
