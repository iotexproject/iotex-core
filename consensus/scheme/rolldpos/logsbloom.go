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

var (
	// errLogsBloomMismatch is returned, instead of an endorsement, for a
	// proposal whose header logs bloom differs from the one its receipts give
	errLogsBloomMismatch = errors.New("proposal header logs bloom does not match its receipts")
	// errLogsBloomRoundSpent is returned for a proposal dropped unvalidated
	// because a proposal of the round was already refused for its logs bloom
	errLogsBloomRoundSpent = errors.New("a proposal of the round was already refused for its logs bloom")
)

// _maxLogsBloomRefusedKept bounds the blocks refused for their logs bloom that
// stay registered at a height without a proof of lock. Each registration adds
// a block to the endorsement manager (and writes it to the consensus DB), and
// only the round proposer can propose, so one per round is spent at most; the
// bound keeps a height that runs many rounds from piling them up. A refused
// block that is not registered, and that the others still commit, reaches
// this node as the committed block they broadcast, or through block sync.
const _maxLogsBloomRefusedKept = 2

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

// admitAfterLogsBloomRefusal is the entry check for proposals refused for
// their logs bloom. It runs before the proposal is validated or stored.
//
// A block of the height this node already validated, refused and kept is
// known: it is taken in without being validated again (known is true), so
// that a proof of lock that comes with it can still move the lock, and
// replaying it, with whatever proof, costs no execution.
//
// Otherwise the round's budget applies. Only the round proposer can propose,
// so after it had a proposal refused it gets nothing more executed or stored
// in the round: any other block is dropped here. A proposal that a valid proof
// of lock backs is still taken in, so that a block the others bring to a
// quorum can be followed; producing one takes a polka of the delegates, and a
// bad one fails at its first signature.
func (ctx *rollDPoSCtx) admitAfterLogsBloomRefusal(proposal *blockProposal, blkHash []byte) (known bool, err error) {
	if ctx.round.isLogsBloomRefused(blkHash) {
		return true, nil
	}
	if ctx.round.bloomRefused == nil {
		return false, nil
	}
	if ctx.proofOfLockBacked(proposal) {
		return false, nil
	}
	return false, errors.Wrapf(errLogsBloomRoundSpent, "drop proposal %x of round %d", blkHash, ctx.round.Number())
}

// isLogsBloomRefused reports whether this node validated the block, refused it
// for its logs bloom and keeps it registered at this height
func (round *roundCtx) isLogsBloomRefused(blkHash []byte) bool {
	_, ok := round.bloomRefusedBlocks[string(blkHash)]
	return ok && round.Block(blkHash) != nil
}

// proofOfLockBacked reports whether the proposal carries a valid proof of lock
// (a polka, or 2/3 COMMIT) on its block
func (ctx *rollDPoSCtx) proofOfLockBacked(proposal *blockProposal) bool {
	if len(proposal.proofOfLock) == 0 {
		return false
	}
	_, _, err := ctx.verifyProofOfLock(proposal.block, proposal.proofOfLock)
	return err == nil
}

// keepLogsBloomRefused spends the round's budget on a proposal refused for its
// logs bloom, and registers its block so that a quorum on it can be followed:
// within the bound of the height, or whenever a proof of lock backs it
func (ctx *rollDPoSCtx) keepLogsBloomRefused(proposal *blockProposal, blkHash []byte) error {
	round := ctx.round
	round.bloomRefused = blkHash
	if round.Block(blkHash) == nil {
		backed := ctx.proofOfLockBacked(proposal)
		if !backed && round.bloomRefusedKept >= _maxLogsBloomRefusedKept {
			ctx.logger().Debug("not registering the block refused for its logs bloom: the height's bound is reached",
				log.Hex("block", blkHash))
			return nil
		}
		if err := round.AddBlock(proposal.block); err != nil {
			return err
		}
		if !backed {
			round.bloomRefusedKept++
		}
	}
	// registered: a proposal of it is not validated again at this height
	if round.bloomRefusedBlocks == nil {
		round.bloomRefusedBlocks = make(map[string]struct{})
	}
	round.bloomRefusedBlocks[string(blkHash)] = struct{}{}
	return nil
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
