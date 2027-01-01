// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/facebookgo/clock"
	fsm "github.com/iotexproject/go-fsm"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"slices"

	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

var (
	_timeSlotMtc = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "iotex_consensus_round",
			Help: "Consensus round",
		},
		[]string{},
	)

	_blockIntervalMtc = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "iotex_consensus_block_interval",
			Help: "Consensus block interval",
		},
		[]string{},
	)

	_consensusDurationMtc = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "iotex_consensus_elapse_time",
			Help: "Consensus elapse time.",
		},
		[]string{},
	)

	_consensusHeightMtc = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "iotex_consensus_height",
			Help: "Consensus height",
		},
		[]string{},
	)
)

func init() {
	prometheus.MustRegister(_timeSlotMtc)
	prometheus.MustRegister(_blockIntervalMtc)
	prometheus.MustRegister(_consensusDurationMtc)
	prometheus.MustRegister(_consensusHeightMtc)
}

type (
	// NodesSelectionByEpochFunc defines a function to select nodes
	NodesSelectionByEpochFunc func(uint64, []byte) ([]string, error)

	// RDPoSCtx is the context of RollDPoS
	RDPoSCtx interface {
		consensusfsm.Context
		Chain() ChainManager
		BlockDeserializer() *block.Deserializer
		RoundCalculator() *roundCalculator
		Clock() clock.Clock
		CheckBlockProposer(uint64, *blockProposal, *endorsement.Endorsement) error
		CheckVoteEndorser(uint64, *ConsensusVote, *endorsement.Endorsement) error
		UpdateProducerKeys([]crypto.PrivateKey) error
	}

	// Option configures a rollDPoSCtx at construction time.
	Option func(*rollDPoSCtx)

	rollDPoSCtx struct {
		consensusfsm.ConsensusConfig

		chain             ChainManager
		blockDeserializer *block.Deserializer
		broadcastHandler  scheme.Broadcast
		roundCalc         *roundCalculator
		eManagerDB        db.KVStore
		toleratedOvertime time.Duration

		encodedAddrs   []string
		priKeys        []crypto.PrivateKey
		round          *roundCtx
		clock          clock.Clock
		active         bool
		disablePremint bool
		// startupAbstention makes a producer that cannot tell what it signed
		// before this start sit out the first rounds of the height it starts in
		startupAbstention bool
		// abstainHeight and abstainRound bound where this node does not sign:
		// rounds up to abstainRound at abstainHeight; abstainHeight 0 is none
		abstainHeight uint64
		abstainRound  uint32
		// abstainUntil: rounds starting at or before it are sat out because a
		// key started signing here at runtime (a stand-by node activated, or
		// a producer key added) and what it signed elsewhere is unknown; zero
		// is none. It is a time, not a height, because the key's previous
		// holder may have been ahead of this node's chain.
		abstainUntil time.Time
		// abstainUntilLost: the persisted runtime cutoff could not be read
		// back at start, so a fresh one is set when the first round starts
		abstainUntilLost bool
		// checkLogsBloom withholds the PROPOSAL endorsement from a proposal
		// whose header logs bloom does not match its receipts
		checkLogsBloom bool
		bloomGenesis   genesis.Blockchain
		mutex          sync.RWMutex
		// A pre-mint signs outside mutex, in its own goroutine. premintMu
		// guards what each of its signatures is checked against: premintGen
		// moves on whenever the node's signing state changes in a way that
		// may put the pre-minted round off limits (a new or later runtime
		// cutoff, going active or stand-by, a new lost lock, Stop), and
		// premintAddrs are the keys the node still holds. Lock order: mutex
		// before premintMu.
		premintMu    sync.RWMutex
		premintGen   uint64
		premintAddrs []string
	}
)

// maxFutureProposalTimestamp also bounds incoming vote endorsement clock skew.
// It is the maximum drift between a proposal's
// timestamp and this node's clock beyond which the node refuses to endorse
// the proposal. It must exceed the worst-case clock skew among honest
// delegates (NTP-synced nodes drift by far less); an honest proposal is
// stamped with its round's start time, which is never later than the
// producer's own clock. Endorsing a far-future proposal would anchor the
// chain at a future time and stall every node's consensus until the wall
// clock catches up. See GHSA-47pw-mwgm-24rf.
const maxFutureProposalTimestamp = 10 * time.Second

// validateProposalTimestamp reports whether the proposal is stamped too far
// into the future for this node to endorse
func validateProposalTimestamp(blk *block.Block, now time.Time) error {
	if blk.Timestamp().After(now.Add(maxFutureProposalTimestamp)) {
		return errors.Errorf(
			"proposal timestamp %s is more than %s in the future",
			blk.Timestamp(),
			maxFutureProposalTimestamp,
		)
	}
	return nil
}

// WithPremintDisabled turns off the prepareNextProposal pre-mint goroutine.
// API nodes (with a secondary erigon store) must pass this: their workingset
// store has no KVStore() for forking, so premint always fails at workingset.NewWorkingSet.
func WithPremintDisabled() Option {
	return func(ctx *rollDPoSCtx) {
		ctx.disablePremint = true
	}
}

// WithRoundLockEnforcement sets whether this node binds its endorsements to
// its round lock. It is enabled by default; disabling it restores
// the legacy behaviour and is meant only as an operational escape hatch.
func WithRoundLockEnforcement(enabled bool) Option {
	return func(ctx *rollDPoSCtx) {
		ctx.roundCalc.enforceRoundLock = enabled
	}
}

// WithStartupAbstention sets whether a producer whose signed votes and round
// lock from before this start are unknown (no consensus DB, a lost or
// unreadable one, or a lock that cannot be restored) refrains from signing
// and proposing in the rounds of that height it may have voted in, plus a
// margin. It only applies while the round lock is enforced.
func WithStartupAbstention(enabled bool) Option {
	return func(ctx *rollDPoSCtx) {
		ctx.startupAbstention = enabled
	}
}

// NewRollDPoSCtx returns a context of RollDPoSCtx
func NewRollDPoSCtx(
	cfg consensusfsm.ConsensusConfig,
	consensusDBConfig db.Config,
	active bool,
	toleratedOvertime time.Duration,
	timeBasedRotation bool,
	chain ChainManager,
	blockDeserializer *block.Deserializer,
	rp *rolldpos.Protocol,
	broadcastHandler scheme.Broadcast,
	delegatesByEpochFunc NodesSelectionByEpochFunc,
	proposersByEpochFunc NodesSelectionByEpochFunc,
	priKeys []crypto.PrivateKey,
	clock clock.Clock,
	beringHeight uint64,
	opts ...Option,
) (RDPoSCtx, error) {
	if chain == nil {
		return nil, errors.New("chain cannot be nil")
	}
	if rp == nil {
		return nil, errors.New("roll dpos protocol cannot be nil")
	}
	if clock == nil {
		return nil, errors.New("clock cannot be nil")
	}
	if delegatesByEpochFunc == nil {
		return nil, errors.New("delegates by epoch function cannot be nil")
	}
	if proposersByEpochFunc == nil {
		return nil, errors.New("proposers by epoch function cannot be nil")
	}
	if cfg.AcceptBlockTTL(0)+cfg.AcceptProposalEndorsementTTL(0)+cfg.AcceptLockEndorsementTTL(0)+cfg.CommitTTL(0) > cfg.BlockInterval(0) {
		return nil, errors.Errorf(
			"invalid ttl config, the sum of ttls should be equal to block interval. acceptBlockTTL %d, acceptProposalEndorsementTTL %d, acceptLockEndorsementTTL %d, commitTTL %d, blockInterval %d",
			cfg.AcceptBlockTTL(0),
			cfg.AcceptProposalEndorsementTTL(0),
			cfg.AcceptLockEndorsementTTL(0),
			cfg.CommitTTL(0),
			cfg.BlockInterval(0),
		)
	}
	var eManagerDB db.KVStore
	if len(consensusDBConfig.DbPath) > 0 {
		eManagerDB = db.NewBoltDB(consensusDBConfig)
	}
	roundCalc := &roundCalculator{
		delegatesByEpochFunc: delegatesByEpochFunc,
		proposersByEpochFunc: proposersByEpochFunc,
		chain:                chain,
		rp:                   rp,
		timeBasedRotation:    timeBasedRotation,
		beringHeight:         beringHeight,
		enforceRoundLock:     true,
		knownDelegates:       &knownDelegateCache{},
	}
	encodedAddrs := make([]string, 0, len(priKeys))
	for _, pk := range priKeys {
		encodedAddrs = append(encodedAddrs, pk.PublicKey().Address().String())
	}
	ctx := &rollDPoSCtx{
		ConsensusConfig:   cfg,
		active:            active,
		encodedAddrs:      encodedAddrs,
		premintAddrs:      encodedAddrs,
		priKeys:           priKeys,
		chain:             chain,
		blockDeserializer: blockDeserializer,
		broadcastHandler:  broadcastHandler,
		clock:             clock,
		roundCalc:         roundCalc,
		eManagerDB:        eManagerDB,
		toleratedOvertime: toleratedOvertime,
	}
	for _, opt := range opts {
		opt(ctx)
	}
	return ctx, nil
}

func (ctx *rollDPoSCtx) Start(c context.Context) (err error) {
	if err := ctx.chain.Start(c); err != nil {
		return errors.Wrap(err, "Error when starting the chain")
	}
	// Best-effort warm of trusted gossip buckets before RollDPoS opens ready,
	// even though the first Prepare is delayed. Retry transient storage failures,
	// but allow minimal/genesis bootstrap chains without delegate state to start.
	for attempt := 0; attempt < 3; attempt++ {
		if _, err := ctx.roundCalc.Delegates(ctx.chain.TipHeight() + 1); err == nil {
			break
		} else if attempt == 2 {
			log.L().Warn("failed to warm delegate cache at startup", zap.Error(err))
		}
	}
	var eManager *endorsementManager
	if ctx.eManagerDB != nil {
		if err := ctx.eManagerDB.Start(c); err != nil {
			return errors.Wrap(err, "Error when starting the collectionDB")
		}
		eManager, err = newEndorsementManager(ctx.eManagerDB, ctx.blockDeserializer)
		if err != nil {
			return errors.Wrap(err, "Error when creating the endorsement manager")
		}
	}
	if ctx.roundCalc.enforceRoundLock && ctx.eManagerDB == nil && len(ctx.priKeys) > 0 {
		log.L().Warn("consensusDBPath is not set: the round lock of this producer will not survive a restart")
	}
	ctx.round, err = ctx.roundCalc.NewRoundWithToleration(0, ctx.BlockInterval(0), ctx.clock.Now(), eManager, ctx.toleratedOvertime)
	if err != nil {
		return err
	}
	// a runtime abstention persisted before this start still holds
	ctx.abstainUntilLost = false
	if eManager != nil && ctx.startupAbstention && ctx.roundCalc.enforceRoundLock {
		switch until := eManager.RuntimeAbstainUntil(); {
		case eManager.RuntimeAbstainUnreadable():
			// The cutoff it held is unknown and may lie at any height, so the
			// one-height startup abstention below is not enough: a fresh
			// cutoff is set when the first round starts. It is no earlier
			// than the lost one, which was set before this start.
			ctx.abstainUntilLost = true
			log.L().Warn("persisted runtime abstention is unreadable: not signing in the first rounds after the start, at any height")
		case until.After(ctx.abstainUntil):
			ctx.abstainUntil = until
			log.L().Warn("restored runtime abstention: not signing in rounds starting before the cutoff",
				zap.Time("until", until))
		case ctx.abstainUntil.After(until):
			// set by a runtime change before this start; persist it before
			// any round starts, or a restart would lose it
			if err := eManager.SetRuntimeAbstainUntil(ctx.abstainUntil); err != nil {
				return errors.Wrap(err, "failed to persist the runtime abstention")
			}
		}
	}
	// decided afresh on every start, from what this start could read back
	ctx.abstainHeight, ctx.abstainRound = 0, 0
	if ctx.startupAbstention && ctx.roundCalc.enforceRoundLock && len(ctx.priKeys) > 0 && !eManager.signingStateKnown() {
		if tip := ctx.chain.TipHeight(); tip > 0 {
			// what this node signed at tip+1 before the start is unknown, so
			// signing there again could contradict it; the rounds to sit out
			// are set when the first round starts
			ctx.abstainHeight = tip + 1
			log.L().Warn("signed votes from before this start are unknown: not signing in the first rounds of the next height",
				zap.Uint64("height", ctx.abstainHeight))
		}
	}
	return nil
}

func (ctx *rollDPoSCtx) Stop(c context.Context) error {
	// a pre-mint still running signs nothing from here on; one signing now
	// finishes before this returns
	ctx.revokePremints()
	if ctx.eManagerDB != nil {
		return ctx.eManagerDB.Stop(c)
	}
	return nil
}

func (ctx *rollDPoSCtx) Chain() ChainManager {
	return ctx.chain
}

func (ctx *rollDPoSCtx) BlockDeserializer() *block.Deserializer {
	return ctx.blockDeserializer
}

func (ctx *rollDPoSCtx) RoundCalculator() *roundCalculator {
	return ctx.roundCalc
}

func (ctx *rollDPoSCtx) Clock() clock.Clock {
	return ctx.clock
}

// CheckVoteEndorser checks if the endorsement's endorser is a valid delegate at the given height
func (ctx *rollDPoSCtx) CheckVoteEndorser(
	height uint64,
	vote *ConsensusVote,
	en *endorsement.Endorsement,
) error {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	if en.Timestamp().After(ctx.clock.Now().Add(maxFutureProposalTimestamp)) {
		return errors.New("vote endorsement timestamp is too far in the future")
	}
	endorserAddr := en.Endorser().Address()
	if endorserAddr == nil {
		return errors.New("failed to get address")
	}
	prevHash := ctx.round.prevHash
	if height == ctx.round.height+1 && ctx.chain.TipHeight() >= ctx.round.height {
		// Commit advances the chain tip before releasing ctx.mutex to broadcast
		// the block, while ctx.round stays at H until Prepare runs. Fork at the
		// committed tip (the parent of H+1) instead of round.prevHash (H-1),
		// which non-archive nodes can no longer fork.
		prevHash = ctx.chain.TipHash()
	}
	fork, err := ctx.chain.Fork(prevHash)
	if err != nil {
		return errors.Wrapf(err, "failed to get fork at block %d, hash %x", height, prevHash[:])
	}
	roundCalc := ctx.roundCalc.Fork(fork)
	if !roundCalc.IsDelegate(endorserAddr.String(), height) {
		return errors.Errorf("%s is not delegate of the corresponding round", endorserAddr)
	}

	return nil
}

// CheckBlockProposer checks the block proposal
func (ctx *rollDPoSCtx) CheckBlockProposer(
	height uint64,
	proposal *blockProposal,
	en *endorsement.Endorsement,
) error {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	if err := validateProposalFooter(proposal.block); err != nil {
		return err
	}
	if height != proposal.block.Height() {
		return errors.Errorf(
			"block height %d different from expected %d",
			proposal.block.Height(),
			height,
		)
	}
	endorserAddr := en.Endorser().Address()
	if endorserAddr == nil {
		return errors.New("failed to get address")
	}
	prevHash := proposal.block.PrevHash()
	fork, err := ctx.chain.Fork(prevHash)
	if err != nil {
		return errors.Wrapf(err, "failed to get fork at block %d, hash %x", proposal.block.Height(), prevHash[:])
	}
	roundCalc := ctx.roundCalc.Fork(fork)
	if proposer := roundCalc.Proposer(height, ctx.BlockInterval(height), en.Timestamp()); proposer != endorserAddr.String() {
		return errors.Errorf(
			"%s is not proposer of the corresponding round, %s expected",
			endorserAddr.String(),
			proposer,
		)
	}
	proposerAddr := proposal.ProposerAddress()
	if roundCalc.Proposer(height, ctx.BlockInterval(height), proposal.block.Timestamp()) != proposerAddr {
		return errors.Errorf("%s is not proposer of the corresponding round", proposerAddr)
	}
	if !proposal.block.VerifySignature() {
		return errors.Errorf("invalid block signature")
	}
	if proposerAddr != endorserAddr.String() {
		if err := ctx.checkProofOfLockStructure(proposal.proofOfLock); err != nil {
			return err
		}
		round, err := roundCalc.NewRound(height, ctx.BlockInterval(height), en.Timestamp(), nil)
		if err != nil {
			return err
		}
		if err := round.AddBlock(proposal.block); err != nil {
			return err
		}
		blkHash := proposal.block.HashBlock()
		for _, e := range proposal.proofOfLock {
			if err := round.AddVoteEndorsement(
				NewConsensusVote(blkHash[:], PROPOSAL),
				e,
			); err == nil {
				continue
			}
			if err := round.AddVoteEndorsement(
				NewConsensusVote(blkHash[:], COMMIT),
				e,
			); err != nil {
				return err
			}
		}
		if !round.EndorsedByMajority(blkHash[:], []ConsensusVoteTopic{PROPOSAL, COMMIT}) {
			return errors.Wrap(ErrInsufficientEndorsements, "failed to verify proof of lock")
		}
	}
	return nil
}

func (ctx *rollDPoSCtx) RoundCalc() *roundCalculator {
	return ctx.roundCalc
}

/////////////////////////////////////
// Context of consensusFSM interfaces
/////////////////////////////////////

func (ctx *rollDPoSCtx) NewConsensusEvent(
	eventType fsm.EventType,
	data interface{},
) []*consensusfsm.ConsensusEvent {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.newConsensusEvent(eventType, data)
}

func (ctx *rollDPoSCtx) NewBackdoorEvt(
	dst fsm.State,
) []*consensusfsm.ConsensusEvent {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.newConsensusEvent(consensusfsm.BackdoorEvent, dst)
}

func (ctx *rollDPoSCtx) Logger() *zap.Logger {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.logger()
}

func (ctx *rollDPoSCtx) Prepare() error {
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()
	height := ctx.chain.TipHeight() + 1
	lostHeight, lostRound := ctx.round.eManager.LockLost()
	newRound, err := ctx.roundCalc.UpdateRound(ctx.round, height, ctx.BlockInterval(height), ctx.clock.Now(), ctx.toleratedOvertime)
	if err != nil {
		return err
	}
	if h, r := newRound.eManager.LockLost(); h != lostHeight || r != lostRound {
		// a lock that could not be restored opens a window a pre-mint
		// started before did not check against
		ctx.revokePremints()
	}
	ctx.logger().Debug(
		"new round",
		zap.Uint64("height", newRound.height),
		zap.String("ts", ctx.clock.Now().String()),
		zap.Uint64("epoch", newRound.epochNum),
		zap.Uint64("epochStartHeight", newRound.epochStartHeight),
		zap.Uint32("round", newRound.roundNum),
		zap.String("roundStartTime", newRound.roundStartTime.String()),
	)
	if ctx.round.height == 0 && ctx.abstainHeight != 0 {
		// The first round after the start. This node cannot have signed in a
		// round that had not started yet, so it sits out the rounds up to the
		// current one plus a margin, and then signs as a node without a lock
		// rather than stall the height for good when many producers start
		// like this at once.
		if newRound.height == ctx.abstainHeight {
			ctx.abstainRound = newRound.roundNum + _abstainRounds
		} else {
			ctx.abstainHeight = 0
		}
	}
	if ctx.round.height == 0 {
		// The first round after the start: the clock is now the one rounds
		// are timed by, so the runtime cutoff read back at start is checked
		// here. Unlike the height bound above, a cutoff set here also holds
		// when the tip moved before the first round, e.g. by block sync.
		ctx.settleRuntimeCutoff(newRound.height)
	}
	ctx.round = newRound
	_consensusHeightMtc.WithLabelValues().Set(float64(ctx.round.height))
	_timeSlotMtc.WithLabelValues().Set(float64(ctx.round.roundNum))
	return nil
}

func (ctx *rollDPoSCtx) HasDelegate() bool {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.hasDelegate()
}

func (ctx *rollDPoSCtx) Proposal() (interface{}, error) {
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()
	if len(ctx.priKeys) == 0 {
		return nil, nil
	}
	var privateKey crypto.PrivateKey = nil
	proposer := ctx.round.Proposer()
	// TODO: this is to pass unit tests, remove it after the unit tests are fixed
	if proposer == "" {
		privateKey = ctx.priKeys[0]
	} else {
		for i, addr := range ctx.encodedAddrs {
			if addr == proposer {
				privateKey = ctx.priKeys[i]
				break
			}
		}
	}
	if privateKey == nil {
		return nil, nil
	}
	if ctx.abstaining() {
		ctx.logger().Info("skip proposing: not signing in this round", zap.String("cause", ctx.abstainCause()))
		return nil, nil
	}
	if ctx.round.IsLocked() {
		if ctx.round.enforceLock && !ctx.round.hasValidProofOfLock() {
			// the lock was taken on 2/3 LOCK without a full polka at hand:
			// other nodes would reject the re-proposal, and a locked node
			// must not propose anything else, so sit this round out
			ctx.logger().Info("skip proposing: proof of lock is not a quorum yet",
				log.Hex("lock", ctx.round.HashOfBlockInLock()))
			return nil, nil
		}
		if _, err := ctx.round.checkSigning(PROPOSAL, ctx.round.HashOfBlockInLock()); err != nil {
			// Skip proposing without returning an error so ConsensusFSM.prepare
			// does not busy-loop and this node still participates in voting.
			ctx.logger().Warn("skip proposing: already signed a conflicting proposal in this round",
				log.Hex("lock", ctx.round.HashOfBlockInLock()), zap.Error(err))
			return nil, nil
		}
		return ctx.endorseBlockProposal(newBlockProposal(
			ctx.round.Block(ctx.round.HashOfBlockInLock()),
			ctx.round.ProofOfLock(),
		), privateKey)
	}
	if blk := ctx.round.CachedMintedBlock(); blk != nil {
		blkHash := blk.HashBlock()
		if _, err := ctx.round.checkSigning(PROPOSAL, blkHash[:]); err != nil {
			// Skip proposing without returning an error so ConsensusFSM.prepare
			// does not busy-loop and this node still participates in voting.
			ctx.logger().Warn("skip proposing: already signed a conflicting proposal in this round",
				log.Hex("block", blkHash[:]), zap.Error(err))
			return nil, nil
		}
	} else {
		if err := ctx.round.checkBeforeMintProposal(); err != nil {
			// Skip proposing without returning an error so ConsensusFSM.prepare
			// does not busy-loop and this node still participates in voting.
			ctx.logger().Warn("skip proposing: already signed a proposal in this round", zap.Error(err))
			return nil, nil
		}
	}
	return ctx.mintNewBlock(privateKey)
}

func (ctx *rollDPoSCtx) prepareNextProposal(prevHeight uint64, prevHash hash.Hash256) error {
	if ctx.disablePremint {
		return nil
	}
	var (
		height    = prevHeight + 1
		interval  = ctx.BlockInterval(height)
		startTime = ctx.round.StartTime().Add(interval)
		err       error
	)
	// Minting signs the block, so it must not run ahead of the abstention
	// that Proposal applies once the round starts.
	if cause := ctx.premintAbstainCause(height, startTime); cause != "" {
		ctx.logger().Debug("skip preparing next proposal: not signing in that round",
			zap.Uint64("height", height), zap.Time("timestamp", startTime), zap.String("cause", cause))
		return nil
	}
	fork, err := ctx.chain.Fork(prevHash)
	if err != nil {
		return errors.Wrapf(err, "failed to check fork at block %d, hash %x", prevHeight, prevHash[:])
	}
	roundCalc := ctx.roundCalc.Fork(fork)
	// check if the current node is the next proposer
	nextProposer := roundCalc.Proposer(height, interval, startTime)
	idx := slices.Index(ctx.encodedAddrs, nextProposer)
	if idx < 0 {
		return nil
	}
	// the key signs only while nothing changed since the checks above,
	// which hold ctx.mutex; see premintKey
	privateKey := ctx.newPremintKey(ctx.priKeys[idx], nextProposer)
	ctx.logger().Debug("prepare next proposal", log.Hex("prevHash", prevHash[:]), zap.Uint64("height", ctx.round.height+1), zap.Time("timestamp", startTime), zap.String("nextproposer", nextProposer))
	go func() {
		blk, err := fork.MintNewBlock(startTime, privateKey, prevHash)
		if err != nil {
			ctx.Logger().Error("failed to mint new block", zap.Error(err))
			return
		}
		ctx.Logger().Debug("prepared a new block", zap.Uint64("height", blk.Height()), zap.Time("timestamp", blk.Timestamp()))
	}()
	return nil
}

func (ctx *rollDPoSCtx) WaitUntilRoundStart() time.Duration {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	now := ctx.clock.Now()
	startTime := ctx.round.StartTime()
	if now.Before(startTime) {
		time.Sleep(startTime.Sub(now))
		return 0
	}
	overTime := now.Sub(startTime)
	if !ctx.hasDelegate() && ctx.toleratedOvertime > overTime {
		time.Sleep(ctx.toleratedOvertime - overTime)
		return 0
	}
	return overTime
}

func (ctx *rollDPoSCtx) PreCommitEndorsement() interface{} {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	endorsements := ctx.round.ReadyToCommit(ctx.encodedAddrs)
	if len(endorsements) == 0 {
		// DON'T CHANGE, this is on purpose, because endorsement as nil won't result in a nil "interface {}"
		return nil
	}
	return endorsements
}

func (ctx *rollDPoSCtx) NewProposalEndorsement(msg interface{}) (interface{}, error) {
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()
	var blockHash []byte
	if msg != nil {
		ecm, ok := msg.(*EndorsedConsensusMessage)
		if !ok {
			return nil, errors.New("invalid endorsed block")
		}
		proposal, ok := ecm.Document().(*blockProposal)
		if !ok {
			return nil, errors.New("invalid endorsed block")
		}
		if err := validateProposalFooter(proposal.block); err != nil {
			return nil, err
		}
		// Refuse to endorse a proposal stamped too far into the future. This is
		// node-local policy, not a block validity rule: the endorser simply
		// withholds its vote, so the fleet cannot split at any adoption rate.
		// Once >= 1/3 of the delegate weight runs this check, a future-stamped
		// proposal can no longer reach the 2/3+1 PROPOSAL endorsement quorum.
		if err := validateProposalTimestamp(proposal.block, ctx.clock.Now()); err != nil {
			ctx.logger().Warn("refuse to endorse proposal with future timestamp", zap.Error(err))
			return nil, err
		}
		blkHash := proposal.block.HashBlock()
		blockHash = blkHash[:]
		// While sitting out nothing is signed, so nothing stops a second
		// proposal of the round below; take in one per round only.
		abstaining := ctx.abstaining()
		if abstaining && ctx.round.abstainedProposal {
			return nil, errors.New("not taking in another proposal of the round while not signing after the start")
		}
		// After a restart within the round, a different block may already have
		// been signed; refuse before validating or storing anything.
		if _, err := ctx.round.checkSigning(PROPOSAL, blockHash); err != nil {
			ctx.loggerWithStats().Warn("refuse to endorse a second proposal in the round", zap.Error(err), log.Hex("block", blockHash))
			return nil, err
		}
		pastRoundDeadline := !ctx.clock.Now().Before(ctx.round.StartTime().Add(ctx.BlockInterval(ctx.round.height)))
		// Stop before bloom admission and lock checks, both of which can verify PoL.
		if (ctx.round.failedProposal || pastRoundDeadline) &&
			ctx.round.failedBackedProposals >= maxFailedBackedProposals {
			return nil, errors.New("backed proposal validation budget exhausted for this round")
		}
		// Once a proposal of the round was refused for its logs bloom, the
		// rest of the round's proposals are dropped here, before validating or
		// storing anything, unless a proof of lock backs them; a block already
		// refused for its bloom at the height is not validated again.
		bloomKnown := false
		if ctx.checkLogsBloom {
			known, err := ctx.admitAfterLogsBloomRefusal(proposal, blockHash)
			if err != nil {
				return nil, err
			}
			bloomKnown = known
		}
		// The round lock is checked next: it is cheap and has no side effect.
		lockMove, moveRound, lockErr := ctx.checkRoundLock(proposal, blockHash)
		// These are local admission limits, not block validity rules. A real
		// polka (or our existing lock) gets a separate, bounded recovery budget.
		alreadyLocked := lockMove == _relock ||
			(ctx.round.IsLocked() && bytes.Equal(blockHash, ctx.round.HashOfBlockInLock()))
		backed := alreadyLocked
		// Verify PoL only when needed to bypass the ordinary admission limit.
		if len(proposal.proofOfLock) > 0 && !alreadyLocked && lockErr == nil && (ctx.round.failedProposal || pastRoundDeadline) {
			backed = ctx.proofOfLockBacked(proposal)
		}
		validate := func() error {
			if backed {
				if ctx.round.failedBackedProposals >= maxFailedBackedProposals {
					return errors.New("backed proposal validation budget exhausted for this round")
				}
			} else {
				if ctx.round.failedProposal {
					return errors.New("proposal validation budget exhausted for this round")
				}
				if pastRoundDeadline {
					return errors.New("proposal validation deadline expired for this round")
				}
			}
			err := ctx.chain.ValidateBlock(proposal.block)
			if err != nil && !transientProposalFailure(err) {
				if backed {
					ctx.round.failedBackedProposals++
				} else {
					ctx.round.failedProposal = true
				}
			}
			return err
		}
		if lockErr != nil {
			ctx.loggerWithStats().Warn("refuse to endorse a proposal conflicting with the round lock", zap.Error(lockErr), log.Hex("block", blockHash))
			// Keep the first refused block of the round, so that a later
			// polka on it can still be observed and move the lock. Further
			// refused proposals of the round are neither validated nor stored,
			// so an equivocating proposer cannot grow the endorsement manager.
			if !ctx.round.refusedProposal && !bloomKnown {
				ctx.round.refusedProposal = true
				if err := validate(); err == nil {
					if err := ctx.round.AddBlock(proposal.block); err != nil {
						ctx.logger().Warn("failed to register refused proposal", zap.Error(err))
					}
				}
			}
			return nil, lockErr
		}
		if abstaining {
			ctx.round.abstainedProposal = true
		}
		if !bloomKnown {
			if err := validate(); err != nil {
				return nil, errors.Wrapf(err, "error when validating the proposed block")
			}
		}
		// Withhold the endorsement from a proposal whose header logs bloom does
		// not match its receipts. A block this node is locked on, or moves its
		// lock to, is never refused: a polka of it exists, so refusing would
		// only cost liveness, and when no proposal arrives the lock is endorsed
		// anyway (see the locked branch below).
		// A known block was validated, refused and registered before: its
		// verdict stands, and its registered (validated) block is kept.
		refuseBloom := ctx.checkLogsBloom && lockMove != _relock &&
			!(ctx.round.IsLocked() && bytes.Equal(blockHash, ctx.round.HashOfBlockInLock())) &&
			(bloomKnown || ctx.verifyProposalLogsBloom(proposal.block) != nil)
		if refuseBloom {
			// the round's budget is spent; the block is registered within the
			// height's bound, so that this node follows a quorum on it
			if err := ctx.keepLogsBloomRefused(proposal, blockHash); err != nil {
				return nil, err
			}
		} else if !bloomKnown {
			if err := ctx.round.AddBlock(proposal.block); err != nil {
				return nil, err
			}
		}
		switch lockMove {
		case _relock:
			// the block is registered (and persisted) before the lock moves to it
			if err := ctx.round.lockOn(blockHash, moveRound, proposal.proofOfLock); err != nil {
				return nil, err
			}
		case _unlockByProof:
			if err := ctx.round.unlock(proposal.proofOfLock); err != nil {
				return nil, err
			}
		}
		if refuseBloom {
			if !bloomKnown {
				// counted once per block, not per replay
				ctx.logLogsBloomRefusal(proposal.block, blockHash)
			}
			return nil, errLogsBloomMismatch
		}
		if err := ctx.prepareNextProposal(proposal.block.Height(), blkHash); err != nil {
			ctx.loggerWithStats().Warn("failed to prepare next proposal", zap.Error(err), zap.Uint64("prevHeight", proposal.block.Height()))
		}
		ctx.loggerWithStats().Debug("accept block proposal", log.Hex("block", blockHash))
	} else if ctx.round.IsLocked() {
		blockHash = ctx.round.HashOfBlockInLock()
	} else {
		if err := ctx.prepareNextProposal(ctx.round.Height()-1, ctx.round.PrevHash()); err != nil {
			ctx.loggerWithStats().Warn("failed to prepare next proposal", zap.Error(err), zap.Uint64("prevHeight", ctx.round.Height()-1))
		}
	}
	// TODO: prepare next block if the current node will be a proposer

	return ctx.newEndorsement(
		blockHash,
		PROPOSAL,
		ctx.round.StartTime().Add(ctx.AcceptBlockTTL(ctx.round.height)),
	)
}

func (ctx *rollDPoSCtx) NewLockEndorsement(
	msg interface{},
) (interface{}, error) {
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()
	blkHash, err := ctx.verifyVote(
		msg,
		[]ConsensusVoteTopic{PROPOSAL, COMMIT}, // commit is counted as one proposal
	)
	switch errors.Cause(err) {
	case ErrInsufficientEndorsements:
		return nil, nil
	case nil:
		if len(blkHash) != 0 {
			if ctx.round.enforceLock && !bytes.Equal(blkHash, ctx.round.HashOfBlockInLock()) {
				// unreachable while AddVoteEndorsement moves the lock on every polka
				return nil, errors.Errorf("refuse to lock on %x while locked on %x", blkHash, ctx.round.HashOfBlockInLock())
			}
			if bytes.Equal(ctx.round.lockBroadcasted, blkHash) {
				return nil, nil
			}
			if bytes.Equal(ctx.round.lockSignedHash, blkHash) && len(ctx.round.lockPending) > 0 {
				retry := make([]*EndorsedConsensusMessage, len(ctx.round.lockPending))
				copy(retry, ctx.round.lockPending)
				return retry, nil
			}
			ctx.loggerWithStats().Debug("Locked", log.Hex("block", blkHash))
			en, err := ctx.newEndorsement(
				blkHash,
				LOCK,
				ctx.round.StartTime().Add(
					ctx.AcceptBlockTTL(ctx.round.height)+ctx.AcceptProposalEndorsementTTL(ctx.round.height),
				),
			)
			if err != nil {
				return nil, err
			}
			ctx.round.lockSignedHash = append([]byte(nil), blkHash...)
			if len(en) == 0 {
				ctx.round.lockPending = nil
				ctx.round.lockBroadcasted = append([]byte(nil), blkHash...)
				return en, nil
			}
			ctx.round.lockPending = append([]*EndorsedConsensusMessage(nil), en...)
			return en, nil
		}
		ctx.loggerWithStats().Debug("Unlocked")
	}
	return nil, err
}

func (ctx *rollDPoSCtx) NewPreCommitEndorsement(
	msg interface{},
) (interface{}, error) {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	blkHash, err := ctx.verifyVote(
		msg,
		[]ConsensusVoteTopic{LOCK, COMMIT}, // commit endorse is counted as one lock endorse
	)
	switch errors.Cause(err) {
	case ErrInsufficientEndorsements:
		return nil, nil
	case nil:
		if ctx.round.enforceLock && len(blkHash) != 0 &&
			(!ctx.round.IsLocked() || !bytes.Equal(blkHash, ctx.round.HashOfBlockInLock())) {
			if ctx.round.IsLocked() && ctx.round.LockRound() == ctx.round.Number() {
				// a LOCK quorum conflicting with a polka of the same round
				// needs equivocating votes; never commit away from it
				return nil, errors.Errorf(
					"refuse to pre-commit %x while locked on %x in the same round",
					blkHash, ctx.round.HashOfBlockInLock(),
				)
			}
			// 2/3 LOCK of the current round implies a polka of the current
			// round; lock before signing COMMIT so that every COMMIT signer
			// is locked on what it signed
			if err := ctx.round.lockOn(
				blkHash,
				ctx.round.Number(),
				ctx.round.Endorsements(blkHash, []ConsensusVoteTopic{PROPOSAL, COMMIT}),
			); err != nil {
				return nil, err
			}
		}
		ctx.loggerWithStats().Debug("Ready to pre-commit")
		return ctx.newEndorsement(
			blkHash,
			COMMIT,
			ctx.round.StartTime().Add(
				ctx.AcceptBlockTTL(ctx.round.height)+ctx.AcceptProposalEndorsementTTL(ctx.round.height)+ctx.AcceptLockEndorsementTTL(ctx.round.height),
			),
		)
	default:
		return nil, err
	}
}

func (ctx *rollDPoSCtx) Commit(msg interface{}) (bool, error) {
	pendingBlock, roundStartTime, committed, err := ctx.commitLocked(msg)
	if err != nil || !committed {
		return committed, err
	}
	if pendingBlock == nil {
		// the height is already committed, e.g. by block sync, so the round is done
		return true, nil
	}
	// Run proto serialization and P2P block broadcast outside ctx.mutex so
	// concurrent consensus readers/Prepare(H+1) are not blocked.
	if blkProto := pendingBlock.ConvertToBlockPb(); blkProto != nil {
		if err := ctx.broadcastHandler(blkProto); err != nil {
			ctx.Logger().Error(
				"error when broadcasting blkProto",
				zap.Error(err),
				zap.Uint64("block", pendingBlock.Height()),
			)
		}
	} else {
		ctx.Logger().Panic(
			"error when converting a block into a proto msg",
			zap.Uint64("block", pendingBlock.Height()),
		)
	}

	_consensusDurationMtc.WithLabelValues().Set(float64(time.Since(roundStartTime)))
	if pendingBlock.Height() > 1 {
		prevBlkProposeTime, err := ctx.chain.BlockProposeTime(pendingBlock.Height() - 1)
		if err != nil {
			ctx.Logger().Error("Error when getting the previous block header.",
				zap.Error(err),
				zap.Uint64("height", pendingBlock.Height()-1),
			)
		}
		_blockIntervalMtc.WithLabelValues().Set(float64(pendingBlock.Timestamp().Sub(prevBlkProposeTime)))
	}
	return true, nil
}

func (ctx *rollDPoSCtx) commitLocked(msg interface{}) (*block.Block, time.Time, bool, error) {
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()
	blkHash, err := ctx.verifyVote(msg, []ConsensusVoteTopic{COMMIT})
	switch errors.Cause(err) {
	case ErrInsufficientEndorsements:
		return nil, time.Time{}, false, nil
	case nil:
		ctx.loggerWithStats().Debug("Ready to commit")
	default:
		return nil, time.Time{}, false, err
	}
	// this is redudant check for now, as we only accept endorsements of the received blocks
	pendingBlock := ctx.round.Block(blkHash)
	if pendingBlock == nil {
		return nil, time.Time{}, false, nil
	}
	if ctx.round.Height()%100 == 0 {
		ctx.logger().Info("consensus reached", zap.Uint64("blockHeight", ctx.round.Height()))
	}
	// Finalize a copy so the cached block remains available for another commit attempt.
	commitBlock := *pendingBlock
	pendingBlock = &commitBlock
	if err := pendingBlock.Finalize(
		ctx.round.Endorsements(blkHash, []ConsensusVoteTopic{COMMIT}),
		ctx.round.StartTime().Add(
			ctx.AcceptBlockTTL(ctx.round.height)+ctx.AcceptProposalEndorsementTTL(ctx.round.height)+ctx.AcceptLockEndorsementTTL(ctx.round.height),
		),
	); err != nil {
		return nil, time.Time{}, false, errors.Wrap(err, "failed to add endorsements to block")
	}

	// Commit the pending block
	if err := ctx.chain.CommitBlock(pendingBlock); err != nil {
		switch {
		case errors.Is(err, blockchain.ErrInvalidTipHeight):
			// the height is already committed, e.g. by block sync, so the round is done
			return nil, time.Time{}, true, nil
		case errors.Is(err, blockchain.ErrPaused):
			ctx.logger().Info("chain is paused, block will not be committed")
			return nil, time.Time{}, false, nil
		default:
			log.L().Error("error when committing the block", zap.Error(err))
			return nil, time.Time{}, false, errors.Wrap(err, "error when committing a block")
		}
	}
	// Warm the next epoch's known delegates before releasing ctx.mutex so gossip
	// admission never sees a window at an epoch boundary where new delegates are unknown.
	ctx.roundCalc.warmNextEpochOnCommit(pendingBlock.Height())
	return pendingBlock, ctx.round.roundStartTime, true, nil
}

func (ctx *rollDPoSCtx) encodeAndBroadcast(ecm *EndorsedConsensusMessage) error {
	msg, err := ecm.Proto()
	if err != nil {
		return err
	}
	return ctx.broadcastHandler(msg)
}

func isLockVoteMessage(ecm *EndorsedConsensusMessage) bool {
	if ecm == nil {
		return false
	}
	vote, ok := ecm.Document().(*ConsensusVote)
	return ok && vote.Topic() == LOCK
}

func sameLockVoteMessage(a, b *EndorsedConsensusMessage) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || a.Height() != b.Height() {
		return false
	}
	va, oka := a.Document().(*ConsensusVote)
	vb, okb := b.Document().(*ConsensusVote)
	if !oka || !okb || va.Topic() != LOCK || vb.Topic() != LOCK {
		return false
	}
	if !bytes.Equal(va.BlockHash(), vb.BlockHash()) {
		return false
	}
	ea, eb := a.Endorsement(), b.Endorsement()
	if ea == nil || eb == nil || ea.Endorser() == nil || eb.Endorser() == nil {
		return false
	}
	return bytes.Equal(ea.Endorser().Bytes(), eb.Endorser().Bytes()) &&
		ea.Timestamp().Equal(eb.Timestamp())
}

func (ctx *rollDPoSCtx) markLockBroadcastedLocked(sent []*EndorsedConsensusMessage) {
	if ctx.round == nil || len(ctx.round.lockPending) == 0 {
		return
	}
	remaining := ctx.round.lockPending[:0]
	for _, pending := range ctx.round.lockPending {
		delivered := false
		for _, s := range sent {
			if sameLockVoteMessage(pending, s) {
				delivered = true
				break
			}
		}
		if !delivered {
			remaining = append(remaining, pending)
		}
	}
	if len(remaining) == 0 {
		ctx.round.lockPending = nil
		ctx.round.lockBroadcasted = append([]byte(nil), ctx.round.lockSignedHash...)
	} else {
		ctx.round.lockPending = remaining
	}
}

func (ctx *rollDPoSCtx) Broadcast(endorsedMsg interface{}) {
	ctx.mutex.RLock()
	roundRef := ctx.round
	var sentLockMsgs []*EndorsedConsensusMessage
	switch em := endorsedMsg.(type) {
	case *EndorsedConsensusMessage:
		if err := ctx.encodeAndBroadcast(em); err != nil {
			ctx.loggerWithStats().Error("fail to broadcast", zap.Error(err))
		} else if isLockVoteMessage(em) {
			sentLockMsgs = append(sentLockMsgs, em)
		}
	case []*EndorsedConsensusMessage:
		for _, e := range em {
			if err := ctx.encodeAndBroadcast(e); err != nil {
				ctx.loggerWithStats().Error("fail to broadcast", zap.Error(err))
			} else if isLockVoteMessage(e) {
				sentLockMsgs = append(sentLockMsgs, e)
			}
		}
	default:
		ctx.loggerWithStats().Error("invalid message type", zap.Any("message", em))
	}
	ctx.mutex.RUnlock()

	if len(sentLockMsgs) > 0 && roundRef != nil {
		ctx.mutex.Lock()
		if ctx.round == roundRef {
			ctx.markLockBroadcastedLocked(sentLockMsgs)
		}
		ctx.mutex.Unlock()
	}
}

func (ctx *rollDPoSCtx) IsStaleEvent(evt *consensusfsm.ConsensusEvent) bool {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.round.IsStale(evt.Height(), evt.Round(), evt.Data())
}

func (ctx *rollDPoSCtx) IsFutureEvent(evt *consensusfsm.ConsensusEvent) bool {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.round.IsFuture(evt.Height(), evt.Round())
}

func (ctx *rollDPoSCtx) IsStaleUnmatchedEvent(evt *consensusfsm.ConsensusEvent) bool {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	ttl := ctx.UnmatchedEventTTL(ctx.round.height)
	if ctx.round.IsFuture(evt.Height(), evt.Round()) {
		// Retain nearby authenticated events while Prepare is delayed. Queue size
		// remains bounded by the FSM; the extended TTL also bounds a stalled node.
		if evt.Height() > ctx.round.height+1 || (evt.Height() == ctx.round.height && evt.Round() > ctx.round.roundNum+1) {
			return true
		}
		ttl += 2 * ctx.BlockInterval(ctx.round.height)
		if evt.UnmatchedDeadline().IsZero() {
			evt.ExtendUnmatchedDeadline(evt.Timestamp().Add(ttl))
		}
	}
	deadline := evt.UnmatchedDeadline()
	if deadline.IsZero() {
		deadline = evt.Timestamp().Add(ttl)
	}
	return ctx.clock.Now().After(deadline)
}

func (ctx *rollDPoSCtx) Height() uint64 {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.round.Height()
}

// Activate switches the node between active and stand-by. Activating a
// stand-by node fails, and leaves it stand-by, if the abstention it requires
// cannot be persisted.
func (ctx *rollDPoSCtx) Activate(active bool) error {
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()

	if active && !ctx.active {
		// a stand-by node taking over: its keys may have just signed on the
		// node it replaces, which this node's consensus DB knows nothing of
		if err := ctx.abstainAfterRuntimeChange("stand-by node activated"); err != nil {
			return err
		}
	}
	if active != ctx.active {
		// taking over opened a window; going stand-by hands the keys over
		ctx.revokePremints()
	}
	ctx.active = active
	return nil
}

func (ctx *rollDPoSCtx) Active() bool {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.active
}

// UpdateProducerKeys replaces the producer keys. Adding a key fails, and leaves
// the keys unchanged, if the abstention it requires cannot be persisted.
func (ctx *rollDPoSCtx) UpdateProducerKeys(priKeys []crypto.PrivateKey) error {
	encodedAddrs := make([]string, 0, len(priKeys))
	for _, pk := range priKeys {
		encodedAddrs = append(encodedAddrs, pk.PublicKey().Address().String())
	}

	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()
	added := slices.ContainsFunc(encodedAddrs, func(addr string) bool {
		return !slices.Contains(ctx.encodedAddrs, addr)
	})
	if added {
		// a key moved here from another node may have just signed there
		if err := ctx.abstainAfterRuntimeChange("producer key added"); err != nil {
			return err
		}
	}
	// a pre-mint stops signing once its key is gone; a key added that opened
	// a window revoked the pre-mints already above
	ctx.premintMu.Lock()
	ctx.premintAddrs = encodedAddrs
	ctx.premintMu.Unlock()
	ctx.priKeys = append([]crypto.PrivateKey(nil), priKeys...)
	ctx.encodedAddrs = encodedAddrs
	return nil
}

// revokePremints makes every pre-mint started so far sign nothing more. A
// signature in progress finishes first, so none is made after it returns.
func (ctx *rollDPoSCtx) revokePremints() {
	ctx.premintMu.Lock()
	ctx.premintGen++
	ctx.premintMu.Unlock()
}

// errPremintRevoked refuses a signature of a pre-mint started before a change
// that may put its round off limits
var errPremintRevoked = errors.New("pre-mint revoked by a change of the node's signing state")

// premintKey is the producer key handed to a pre-mint. The pre-mint is checked
// against the abstention windows when it starts, under ctx.mutex, but signs
// later, in its own goroutine. Each signature it makes (the block, and the
// system actions in it) is checked again, under premintMu, against what may
// have changed since: nothing opened a new window and the node still holds
// the key. A change takes premintMu to apply, so it either waits for a
// signature in progress or is seen by it.
type premintKey struct {
	crypto.PrivateKey
	ctx  *rollDPoSCtx
	gen  uint64
	addr string
}

// newPremintKey wraps pk for a pre-mint starting now. Callers hold ctx.mutex.
func (ctx *rollDPoSCtx) newPremintKey(pk crypto.PrivateKey, addr string) *premintKey {
	ctx.premintMu.RLock()
	defer ctx.premintMu.RUnlock()
	return &premintKey{PrivateKey: pk, ctx: ctx, gen: ctx.premintGen, addr: addr}
}

func (k *premintKey) Sign(h []byte) ([]byte, error) {
	k.ctx.premintMu.RLock()
	defer k.ctx.premintMu.RUnlock()
	if k.gen != k.ctx.premintGen || !slices.Contains(k.ctx.premintAddrs, k.addr) {
		return nil, errPremintRevoked
	}
	return k.PrivateKey.Sign(h)
}

// abstainAfterRuntimeChange makes this node sit out the rounds that start
// before now plus runtimeAbstainMargin, at any height: a key that starts
// signing here at runtime may have signed in those rounds elsewhere, and the
// node it came from was not necessarily at the same height. A round that
// starts later cannot have been signed by the previous holder, assuming it
// stopped before the change and its clock was at most _runtimeAbstainClockSkew
// ahead of this node's. Callers hold ctx.mutex.
//
// The cutoff is persisted before it takes effect, so that a restart before it
// still sits out: the consensus DB may hold an older readable signing record,
// which says nothing about what this key signed elsewhere. A failed write is
// returned, and the caller must not go on with the change: a retry of the same
// change then writes again, instead of finding it already done.
func (ctx *rollDPoSCtx) abstainAfterRuntimeChange(cause string) error {
	if !ctx.startupAbstention || !ctx.roundCalc.enforceRoundLock {
		return nil
	}
	height := ctx.chain.TipHeight() + 1
	until := ctx.clock.Now().Add(ctx.runtimeAbstainMargin(height))
	if ctx.abstainUntil.After(until) {
		until = ctx.abstainUntil
	}
	// before Start there is no endorsement manager yet; Start persists it
	if ctx.round != nil && ctx.round.eManager != nil {
		if err := ctx.round.eManager.SetRuntimeAbstainUntil(until); err != nil {
			log.L().Error("failed to persist runtime abstention", zap.Error(err),
				zap.String("cause", cause), zap.Time("until", until))
			return errors.Wrapf(err, "failed to persist the abstention after a runtime change (%s)", cause)
		}
	}
	if !until.Equal(ctx.abstainUntil) {
		// a pre-mint already running was checked against the old cutoff
		ctx.revokePremints()
	}
	ctx.abstainUntil = until
	log.L().Warn("signed votes of this node's keys elsewhere are unknown: not signing in rounds starting before the cutoff",
		zap.String("cause", cause), zap.Time("until", ctx.abstainUntil))
	return nil
}

// _runtimeAbstainClockSkew is the largest clock difference assumed between
// this node and the node a key comes from: the same bound honest delegates are
// assumed to keep for maxFutureProposalTimestamp.
const _runtimeAbstainClockSkew = maxFutureProposalTimestamp

// runtimeAbstainMargin is how far past now the runtime cutoff lies. The node a
// key comes from signs for its current round, which may start up to one
// interval after its clock (roundInfo moves to the next round once the
// tolerated overtime has passed), and pre-mints the round after that: every
// round it signs starts less than two intervals after its clock. Its clock is
// at most _runtimeAbstainClockSkew ahead of this node's, and it stopped before
// the change, so every round it signed starts before now + 2 intervals +
// skew, which is the cutoff.
func (ctx *rollDPoSCtx) runtimeAbstainMargin(height uint64) time.Duration {
	return _abstainRounds*ctx.BlockInterval(height) + _runtimeAbstainClockSkew
}

// settleRuntimeCutoff checks, when the first round after a start begins, the
// runtime cutoff read back at start, and replaces it with a fresh one, now
// plus the margin, if the record was unreadable or the cutoff lies further
// ahead than any this node could have set before the start: one is set at
// most a margin ahead of its clock, and the clock may since have been set
// back by up to _runtimeAbstainClockSkew. The fresh cutoff is no earlier than
// a valid lost one, as that was set before the start with the same margin; a
// cutoff further ahead is a damaged record, or was set by a clock wrong by
// more than the assumed skew, and keeping it would stop this node signing for
// as long. The fresh cutoff is persisted over the record; if that fails, it
// still holds in memory, and the record is left as it was, so the next start
// replaces it again. Callers hold ctx.mutex.
func (ctx *rollDPoSCtx) settleRuntimeCutoff(height uint64) {
	fresh := ctx.clock.Now().Add(ctx.runtimeAbstainMargin(height))
	var cause string
	switch {
	case ctx.abstainUntilLost:
		cause = "persisted runtime abstention was unreadable"
		if ctx.abstainUntil.After(fresh) && !ctx.abstainUntil.After(fresh.Add(_runtimeAbstainClockSkew)) {
			fresh = ctx.abstainUntil
		}
	case ctx.abstainUntil.After(fresh.Add(_runtimeAbstainClockSkew)):
		cause = "persisted runtime abstention lies implausibly far ahead"
		log.L().Error(cause, zap.Time("until", ctx.abstainUntil), zap.Time("fresh", fresh))
	default:
		return
	}
	ctx.abstainUntilLost = false
	ctx.abstainUntil = fresh
	if err := ctx.round.eManager.SetRuntimeAbstainUntil(fresh); err != nil {
		log.L().Error("failed to persist the fresh runtime abstention", zap.Error(err), zap.Time("until", fresh))
	}
	log.L().Warn(cause+": not signing in rounds starting before a fresh cutoff", zap.Time("until", fresh))
}

///////////////////////////////////////////
// private functions
///////////////////////////////////////////

func (ctx *rollDPoSCtx) mintNewBlock(privateKey crypto.PrivateKey) (*EndorsedConsensusMessage, error) {
	var err error
	blk := ctx.round.CachedMintedBlock()
	if blk == nil {
		// If a PROPOSAL was already signed in this (height, round) and no
		// cached block is available, refuse to mint a conflicting proposal.
		if err := ctx.round.checkBeforeMintProposal(); err != nil {
			return nil, err
		}
		// in case that there is no cached block in eManagerDB, it mints a new block.
		blk, err = ctx.chain.MintNewBlock(ctx.round.StartTime(), privateKey, ctx.round.PrevHash())
		if err != nil {
			return nil, err
		}
		if err = ctx.round.SetMintedBlock(blk); err != nil {
			return nil, err
		}
	}

	var proofOfUnlock []*endorsement.Endorsement
	if ctx.round.IsUnlocked() {
		proofOfUnlock = ctx.round.ProofOfLock()
	}
	return ctx.endorseBlockProposal(newBlockProposal(blk, proofOfUnlock), privateKey)
}

func (ctx *rollDPoSCtx) hasDelegate() bool {
	if active := ctx.active; !active {
		ctx.logger().Info("current node is in standby mode")
		return false
	}
	return slices.ContainsFunc(ctx.encodedAddrs, ctx.round.IsDelegate)
}

func (ctx *rollDPoSCtx) endorseBlockProposal(proposal *blockProposal, privateKey crypto.PrivateKey) (*EndorsedConsensusMessage, error) {
	if proposal.block != nil {
		blkHash := proposal.block.HashBlock()
		if err := ctx.round.recordSigning(PROPOSAL, blkHash[:]); err != nil {
			return nil, err
		}
	}
	ens, err := endorsement.Endorse(proposal, ctx.round.StartTime(), privateKey)
	if err != nil {
		return nil, err
	}
	if len(ens) != 1 {
		return nil, errors.New("invalid number of endorsements")
	}

	return NewEndorsedConsensusMessage(ctx.round.Height(), proposal, ens[0]), nil
}

func (ctx *rollDPoSCtx) logger() *zap.Logger {
	return ctx.round.Log(log.Logger("consensus"))
}

func (ctx *rollDPoSCtx) newConsensusEvent(
	eventType fsm.EventType,
	data interface{},
) []*consensusfsm.ConsensusEvent {
	var msgs []*EndorsedConsensusMessage
	switch ed := data.(type) {
	case []*EndorsedConsensusMessage:
		msgs = ed
	case *EndorsedConsensusMessage:
		msgs = []*EndorsedConsensusMessage{ed}
	default:
		return []*consensusfsm.ConsensusEvent{
			consensusfsm.NewConsensusEvent(
				eventType,
				data,
				ctx.round.Height(),
				ctx.round.Number(),
				ctx.clock.Now(),
			),
		}
	}
	events := make([]*consensusfsm.ConsensusEvent, 0, len(msgs))
	for _, msg := range msgs {
		height := msg.Height()
		roundNum, _, err := ctx.roundCalc.RoundInfo(height, ctx.BlockInterval(height), msg.Endorsement().Timestamp())
		if err != nil {
			ctx.logger().Error(
				"failed to calculate round for generating consensus event",
				zap.String("eventType", string(eventType)),
				zap.Uint64("height", msg.Height()),
				zap.String("timestamp", msg.Endorsement().Timestamp().String()),
				zap.Any("msg", msg),
				zap.Error(err),
			)
			return nil
		}
		events = append(events, consensusfsm.NewConsensusEvent(
			eventType,
			msg,
			msg.Height(),
			roundNum,
			ctx.clock.Now(),
		))
	}

	return events
}

func (ctx *rollDPoSCtx) loggerWithStats() *zap.Logger {
	return ctx.round.LogWithStats(log.Logger("consensus"))
}

// abstaining reports whether this node must not sign in the current round,
// because what it signed at this height before the start is unknown: the start
// found no record of its signed votes, or the round lock persisted for the
// height could not be restored. It still signs when the other delegates cannot
// form a quorum without it, since sitting out would then stop the chain.
func (ctx *rollDPoSCtx) abstaining() bool {
	return ctx.abstainCause() != ""
}

// abstainCause tells why this node must not sign in the current round, or ""
func (ctx *rollDPoSCtx) abstainCause() string {
	if !ctx.startupAbstention {
		return ""
	}
	height, num := ctx.round.Height(), ctx.round.Number()
	if height == 0 {
		return ""
	}
	var cause string
	lostHeight, lostRound := ctx.round.eManager.LockLost()
	switch {
	case height == ctx.abstainHeight && num <= ctx.abstainRound,
		height == lostHeight && num <= lostRound:
		cause = "votes signed there before this start are unknown"
	case !ctx.abstainUntil.IsZero() && !ctx.round.StartTime().After(ctx.abstainUntil):
		cause = "votes this node's keys signed elsewhere before a runtime activation are unknown"
	default:
		return ""
	}
	// count each delegate once: the same key may be configured twice
	mine := map[string]struct{}{}
	for _, addr := range ctx.encodedAddrs {
		if ctx.round.IsDelegate(addr) {
			mine[addr] = struct{}{}
		}
	}
	n := int(ctx.round.numOfDelegates)
	if 3*(n-len(mine)) > 2*n {
		return cause
	}
	return ""
}

// premintAbstainCause tells why this node must not mint ahead for the round
// of height that starts at startTime, or "": that round falls in one of the
// windows abstainCause sits out. Unlike abstainCause, it makes no exception
// for a missing quorum: the delegates of that round would come from a
// proposed, uncommitted block, and skipping the pre-mint costs no more than
// minting when the round starts, which Proposal does after its own check.
func (ctx *rollDPoSCtx) premintAbstainCause(height uint64, startTime time.Time) string {
	if !ctx.startupAbstention {
		return ""
	}
	if !ctx.abstainUntil.IsZero() && !startTime.After(ctx.abstainUntil) {
		return "votes this node's keys signed elsewhere before a runtime activation are unknown"
	}
	if height != ctx.round.Height() {
		// the startup windows below bound rounds of the current height
		return ""
	}
	num := ctx.round.Number() + 1
	lostHeight, lostRound := ctx.round.eManager.LockLost()
	if (height == ctx.abstainHeight && num <= ctx.abstainRound) ||
		(height == lostHeight && num <= lostRound) {
		return "votes signed there before this start are unknown"
	}
	return ""
}

type lockMove int

const (
	_keepLock lockMove = iota
	// _relock moves the lock to the proposed block (proof of lock)
	_relock
	// _unlockByProof releases the lock (proof of unlock: a nil polka)
	_unlockByProof
)

// checkRoundLock decides, without side effects, whether this node may endorse
// proposal while it holds a round lock. A conflicting proposal is endorsable
// only if it carries, from a round later than this node's lock round and
// earlier than the current round, either a proof of lock on the proposed
// block (the lock moves to it) or a proof of unlock, i.e. a polka on the
// empty block (the lock is released). The caller applies the move as of
// moveRound.
func (ctx *rollDPoSCtx) checkRoundLock(proposal *blockProposal, blkHash []byte) (move lockMove, moveRound uint32, err error) {
	round := ctx.round
	if !round.enforceLock || !round.IsLocked() || bytes.Equal(blkHash, round.HashOfBlockInLock()) {
		return _keepLock, 0, nil
	}
	inWindow := func(r uint32) bool { return r > round.LockRound() && r < round.Number() }
	polRound, decided, polErr := ctx.verifyProofOfLock(proposal.block, proposal.proofOfLock)
	if polErr == nil {
		if decided {
			// 2/3 COMMIT on the proposed block: it is final
			return _relock, round.Number(), nil
		}
		if !inWindow(polRound) {
			return _keepLock, 0, errors.Errorf(
				"locked on %x since round %d, proof of lock for %x is from round %d",
				round.HashOfBlockInLock(), round.LockRound(), blkHash, polRound,
			)
		}
		return _relock, polRound, nil
	}
	pouRound, pouErr := ctx.verifyProofOfUnlock(proposal.block.Height(), proposal.proofOfLock)
	if pouErr == nil {
		if !inWindow(pouRound) {
			return _keepLock, 0, errors.Errorf(
				"locked on %x since round %d, proof of unlock (nil polka) is from round %d",
				round.HashOfBlockInLock(), round.LockRound(), pouRound,
			)
		}
		return _unlockByProof, pouRound, nil
	}
	return _keepLock, 0, errors.Errorf(
		"locked on %x since round %d, no valid proof for %x: not a proof of lock (%v), not a proof of unlock (%v)",
		round.HashOfBlockInLock(), round.LockRound(), blkHash, polErr, pouErr,
	)
}

// verifyProofOfUnlock checks that pol is a polka on the empty block: 2/3
// PROPOSAL endorsements of the empty hash, all of a single round, which it
// returns. Honest nodes locked on a block never endorse the empty block, so a
// nil polka of a round after a lock proves nothing was decided since.
func (ctx *rollDPoSCtx) verifyProofOfUnlock(height uint64, pol []*endorsement.Endorsement) (polRound uint32, err error) {
	if err := ctx.checkProofOfLockStructure(pol); err != nil {
		return 0, err
	}
	if len(pol) == 0 {
		return 0, errors.New("empty proof of unlock")
	}
	// A failed PoL is also tried as a proof of unlock. Cache that verdict too,
	// otherwise a conflicting-lock replay would repeat signature verification.
	key, err := proofOfLockCacheKey(hash.ZeroHash256, pol)
	if err != nil {
		return 0, err
	}
	key.unlockHeight = height
	if verdict, ok := ctx.round.proofOfLockVerdicts[key]; ok {
		return verdict.round, verdict.err
	}
	if len(ctx.round.proofOfLockVerdicts) >= maxProofOfLockVerdicts {
		return 0, errors.New("proof of lock verification budget exhausted for this round")
	}
	if ctx.round.proofOfLockVerdicts == nil {
		ctx.round.proofOfLockVerdicts = make(map[proofOfLockKey]proofOfLockVerdict)
	}
	cacheVerdict := true
	defer func() {
		if !cacheVerdict {
			return
		}
		ctx.round.proofOfLockVerdicts[key] = proofOfLockVerdict{round: polRound, err: err}
	}()
	interval := ctx.BlockInterval(height)
	tmp, err := ctx.roundCalc.NewRound(height, interval, ctx.round.StartTime(), nil)
	if err != nil {
		// State availability can change within this round.
		cacheVerdict = false
		return 0, err
	}
	for i, en := range pol {
		if err := tmp.AddVoteEndorsement(NewConsensusVote(nil, PROPOSAL), en); err != nil {
			return 0, errors.Wrap(err, "not a PROPOSAL endorsement of the empty block")
		}
		r, _, err := ctx.roundCalc.RoundInfo(height, interval, en.Timestamp())
		if err != nil {
			// errInvalidCurrentTime is deterministic (message-supplied timestamp)
			// and must be cached so replays cannot repeat signature work.
			if !errors.Is(err, errInvalidCurrentTime) {
				cacheVerdict = false
			}
			return 0, err
		}
		if i > 0 && r != polRound {
			return 0, errors.New("proof of unlock spans multiple rounds")
		}
		polRound = r
	}
	if !tmp.EndorsedByMajority(nil, []ConsensusVoteTopic{PROPOSAL}) {
		return 0, errors.Wrap(ErrInsufficientEndorsements, "proof of unlock")
	}
	return polRound, nil
}

// verifyProofOfLock checks that pol holds 2/3 PROPOSAL(+COMMIT) endorsements
// of blk, and returns the round of its PROPOSAL endorsements, which must all
// belong to a single round. decided is true if pol holds 2/3 COMMIT alone.
func (ctx *rollDPoSCtx) verifyProofOfLock(
	blk *block.Block,
	pol []*endorsement.Endorsement,
) (polRound uint32, decided bool, err error) {
	if blk == nil || len(pol) == 0 {
		return 0, false, errors.New("empty proof of lock")
	}
	if err := ctx.checkProofOfLockStructure(pol); err != nil {
		return 0, false, err
	}
	key, err := proofOfLockCacheKey(blk.HashBlock(), pol)
	if err != nil {
		return 0, false, err
	}
	if verdict, ok := ctx.round.proofOfLockVerdicts[key]; ok {
		return verdict.round, verdict.decided, verdict.err
	}
	// Never evict within a round: eviction would let replays repeat signature work.
	if len(ctx.round.proofOfLockVerdicts) >= maxProofOfLockVerdicts {
		return 0, false, errors.New("proof of lock verification budget exhausted for this round")
	}
	if ctx.round.proofOfLockVerdicts == nil {
		ctx.round.proofOfLockVerdicts = make(map[proofOfLockKey]proofOfLockVerdict)
	}
	cacheVerdict := true
	defer func() {
		if !cacheVerdict {
			return
		}
		ctx.round.proofOfLockVerdicts[key] = proofOfLockVerdict{polRound, decided, err}
	}()
	height := blk.Height()
	interval := ctx.BlockInterval(height)
	tmp, err := ctx.roundCalc.NewRound(height, interval, ctx.round.StartTime(), nil)
	if err != nil {
		// State availability can change within this round.
		cacheVerdict = false
		return 0, false, err
	}
	if err := tmp.AddBlock(blk); err != nil {
		return 0, false, err
	}
	blkHash := blk.HashBlock()
	hasProposal := false
	for _, en := range pol {
		if err := tmp.AddVoteEndorsement(NewConsensusVote(blkHash[:], PROPOSAL), en); err == nil {
			r, _, err := ctx.roundCalc.RoundInfo(height, interval, en.Timestamp())
			if err != nil {
				// errInvalidCurrentTime is deterministic (message-supplied timestamp)
				// and must be cached so replays cannot repeat signature work.
				if !errors.Is(err, errInvalidCurrentTime) {
					cacheVerdict = false
				}
				return 0, false, err
			}
			if hasProposal && r != polRound {
				return 0, false, errors.New("proof of lock spans multiple rounds")
			}
			polRound, hasProposal = r, true
			continue
		}
		if err := tmp.AddVoteEndorsement(NewConsensusVote(blkHash[:], COMMIT), en); err != nil {
			return 0, false, errors.Wrap(err, "invalid endorsement in proof of lock")
		}
	}
	if tmp.EndorsedByMajority(blkHash[:], []ConsensusVoteTopic{COMMIT}) {
		return 0, true, nil
	}
	if !hasProposal || !tmp.EndorsedByMajority(blkHash[:], []ConsensusVoteTopic{PROPOSAL, COMMIT}) {
		return 0, false, errors.Wrap(ErrInsufficientEndorsements, "proof of lock")
	}
	return polRound, false, nil
}

func (ctx *rollDPoSCtx) verifyVote(
	msg interface{},
	topics []ConsensusVoteTopic,
) ([]byte, error) {
	consensusMsg, ok := msg.(*EndorsedConsensusMessage)
	if !ok {
		return nil, errors.New("invalid msg")
	}
	vote, ok := consensusMsg.Document().(*ConsensusVote)
	if !ok {
		return nil, errors.New("invalid msg")
	}
	blkHash := vote.BlockHash()
	endorsement := consensusMsg.Endorsement()
	if err := ctx.round.AddVoteEndorsement(vote, endorsement); err != nil {
		return blkHash, err
	}
	ctx.loggerWithStats().Debug(
		"verified consensus vote",
		log.Hex("block", blkHash),
		zap.Uint8("topic", uint8(vote.Topic())),
		zap.String("endorser", endorsement.Endorser().HexString()),
	)
	if !ctx.round.EndorsedByMajority(blkHash, topics) {
		return blkHash, ErrInsufficientEndorsements
	}
	return blkHash, nil
}

func (ctx *rollDPoSCtx) newEndorsement(
	blkHash []byte,
	topic ConsensusVoteTopic,
	timestamp time.Time,
) ([]*EndorsedConsensusMessage, error) {
	if cause := ctx.abstainCause(); cause != "" {
		return nil, errors.Errorf("not signing at height %d: %s", ctx.round.Height(), cause)
	}
	if err := ctx.round.recordSigning(topic, blkHash); err != nil {
		return nil, err
	}
	vote := NewConsensusVote(
		blkHash,
		topic,
	)
	privKeys := make([]crypto.PrivateKey, 0, len(ctx.priKeys))
	for i, addr := range ctx.encodedAddrs {
		if !ctx.round.IsDelegate(addr) {
			continue
		}
		privKeys = append(privKeys, ctx.priKeys[i])
	}
	ens, err := endorsement.Endorse(vote, timestamp, privKeys...)
	if err != nil {
		return nil, err
	}
	msgs := make([]*EndorsedConsensusMessage, 0, len(ens))
	for _, en := range ens {
		msgs = append(msgs, NewEndorsedConsensusMessage(ctx.round.Height(), vote, en))
	}

	return msgs, nil
}

// checkProofOfLockStructure runs before any proof signature verification.
func (ctx *rollDPoSCtx) checkProofOfLockStructure(pol []*endorsement.Endorsement) error {
	if uint64(len(pol)) > ctx.round.numOfDelegates {
		return errors.New("too many endorsements in proof of lock")
	}
	seen := make(map[string]struct{}, len(pol))
	for _, en := range pol {
		if en == nil || en.Endorser() == nil {
			return errors.New("nil endorser in proof of lock")
		}
		key := en.Endorser().HexString()
		if _, ok := seen[key]; ok {
			return errors.New("duplicate endorser in proof of lock")
		}
		seen[key] = struct{}{}
	}
	return nil
}

func proofOfLockCacheKey(blockHash hash.Hash256, pol []*endorsement.Endorsement) (proofOfLockKey, error) {
	key := proofOfLockKey{blockHash: blockHash}
	pb := &iotextypes.BlockProposal{}
	for _, en := range pol {
		pb.Endorsements = append(pb.Endorsements, en.Proto())
	}
	digest, err := (proposalWireDocument{pb}).Hash()
	if err != nil {
		return key, err
	}
	copy(key.polDigest[:], digest)
	return key, nil
}

// transientProposalFailure exempts explicit local storage/context failures from
// consuming the round's failed-validation budget. All other ValidateBlock errors
// fail closed and consume the budget so unclassified invalid blocks cannot flood.
func transientProposalFailure(err error) bool {
	if err == nil {
		return false
	}
	for _, transient := range []error{
		db.ErrIO,
		db.ErrNotExist,
		context.Canceled,
		context.DeadlineExceeded,
	} {
		if errors.Is(err, transient) {
			return true
		}
	}
	return false
}
