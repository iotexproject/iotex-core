// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"bytes"
	"context"
	"math"
	"sync"
	"time"

	"github.com/facebookgo/clock"
	fsm "github.com/iotexproject/go-fsm"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"slices"

	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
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
		CheckBlockProposerMsg(*EndorsedConsensusMessage) error
		CheckVoteEndorserMsg(*EndorsedConsensusMessage) error
		VerifyQConBlock(*block.Block) error
		UpdateProducerKeys([]crypto.PrivateKey)
	}

	// Option configures a rollDPoSCtx at construction time.
	Option func(*rollDPoSCtx)

	rollDPoSCtx struct {
		consensusfsm.ConsensusConfig

		chain              ChainManager
		blockDeserializer  *block.Deserializer
		broadcastHandler   scheme.Broadcast
		roundCalc          *roundCalculator
		eManagerDB         db.KVStore
		qconConfig         *QConConfig
		canonicalQConState *qconCanonicalState
		qconCursors        map[[20]byte]candguard.ConsensusCursor
		qconCursorMu       sync.Mutex
		toleratedOvertime  time.Duration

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
		mutex         sync.RWMutex
	}
)

// maxFutureProposalTimestamp is the maximum drift between a proposal's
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
		qconDualHeight:       math.MaxUint64,
		qconPureHeight:       math.MaxUint64,
		stageOffsetFn: func(h uint64, topic ConsensusVoteTopic) (time.Duration, bool) {
			switch topic {
			case PROPOSAL:
				return cfg.AcceptBlockTTL(h), true
			case LOCK:
				return cfg.AcceptBlockTTL(h) + cfg.AcceptProposalEndorsementTTL(h), true
			case COMMIT:
				return cfg.AcceptBlockTTL(h) + cfg.AcceptProposalEndorsementTTL(h) + cfg.AcceptLockEndorsementTTL(h), true
			default:
				return 0, false
			}
		},
	}
	encodedAddrs := make([]string, 0, len(priKeys))
	for _, pk := range priKeys {
		encodedAddrs = append(encodedAddrs, pk.PublicKey().Address().String())
	}
	ctx := &rollDPoSCtx{
		ConsensusConfig:   cfg,
		active:            active,
		encodedAddrs:      encodedAddrs,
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
	if err := ctx.startQConWithLockState(eManager != nil && eManager.lockUnreadable); err != nil {
		return err
	}
	if ctx.roundCalc.enforceRoundLock && ctx.eManagerDB == nil && len(ctx.priKeys) > 0 {
		log.L().Warn("consensusDBPath is not set: the round lock of this producer will not survive a restart")
	}
	ctx.round, err = ctx.roundCalc.NewRoundWithToleration(0, ctx.BlockInterval(0), ctx.clock.Now(), eManager, ctx.toleratedOvertime)
	if err != nil {
		return err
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
	if !ctx.qconActive(height) {
		_ = en.Endorser()
	}
	return ctx.CheckVoteEndorserMsg(NewEndorsedConsensusMessage(height, vote, en))
}

// CheckVoteEndorserMsg checks classical and/or IIP-66 PQ vote endorsements according to hardfork stage.
func (ctx *rollDPoSCtx) CheckVoteEndorserMsg(ecm *EndorsedConsensusMessage) error {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	if ecm == nil {
		return errors.New("nil consensus message")
	}
	height := ecm.Height()
	vote, ok := ecm.Document().(*ConsensusVote)
	if !ok {
		return errors.New("invalid consensus vote")
	}
	en := ecm.Endorsement()
	pqEn := ecm.PQEndorsement()
	if !ctx.qconActive(height) {
		if pqEn != nil || ecm.EpochCheckpoint() != nil || ecm.Round() != 0 || vote.Round() != 0 {
			return errors.New("unexpected IIP-66 fields before QConDual hardfork")
		}
		if en == nil {
			return errors.New("missing classical endorsement")
		}
		endorserAddr := en.Endorser().Address()
		if endorserAddr == nil {
			return errors.New("failed to get address")
		}
		fork, err := ctx.chain.Fork(ctx.round.prevHash)
		if err != nil {
			return errors.Wrapf(err, "failed to get fork at block %d, hash %x", height, ctx.round.prevHash[:])
		}
		roundCalc := ctx.roundCalc.Fork(fork)
		if !roundCalc.IsDelegate(endorserAddr.String(), height) {
			return errors.Errorf("%s is not delegate of the corresponding round", endorserAddr)
		}
		return nil
	}

	if vote == nil || pqEn == nil || ecm.Round() != vote.Round() {
		return errors.New("invalid or missing IIP-66 vote endorsement")
	}
	kind, err := qconTopicToMsgKind(vote.Topic())
	if err != nil {
		return err
	}
	docHash, err := qcon.NormalizeVoteDocumentHash(kind, vote.BlockHash())
	if err != nil {
		return err
	}
	qVote := qcon.Vote{
		Height:       height,
		Round:        ecm.Round(),
		Kind:         kind,
		DocumentHash: docHash,
		Endorsement:  *pqEn,
	}
	if ctx.qconPure(height) {
		if en != nil {
			return errors.New("Stage C rejects classical vote endorsement")
		}
		return ctx.VerifyQConVote(qVote, nil, nil, nil)
	}
	if en == nil || en.Timestamp().UnixNano() < 0 || uint64(en.Timestamp().UnixNano()) != pqEn.TimestampNano {
		return errors.New("Stage B vote requires matching classical and PQ endorsements")
	}
	digest, err := endorsementDigest(vote, en.Timestamp())
	if err != nil {
		return err
	}
	return ctx.VerifyQConVote(qVote, en.Endorser(), digest, en.Signature())
}

// CheckBlockProposer checks the block proposal
func (ctx *rollDPoSCtx) CheckBlockProposer(
	height uint64,
	proposal *blockProposal,
	en *endorsement.Endorsement,
) error {
	if !ctx.qconActive(height) {
		if height != proposal.block.Height() {
			return errors.Errorf(
				"block height %d different from expected %d",
				proposal.block.Height(),
				height,
			)
		}
		_ = en.Endorser()
	}
	return ctx.CheckBlockProposerMsg(NewEndorsedConsensusMessage(height, proposal, en))
}

// CheckBlockProposerMsg checks classical and/or IIP-66 PQ block proposals according to hardfork stage.
func (ctx *rollDPoSCtx) CheckBlockProposerMsg(ecm *EndorsedConsensusMessage) error {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	if ecm == nil {
		return errors.New("nil consensus message")
	}
	height := ecm.Height()
	proposal, ok := ecm.Document().(*blockProposal)
	if !ok || proposal == nil || proposal.block == nil {
		return errors.New("invalid block proposal")
	}
	if height != proposal.block.Height() {
		return errors.Errorf(
			"block height %d different from expected %d",
			proposal.block.Height(),
			height,
		)
	}
	en := ecm.Endorsement()
	pqEn := ecm.PQEndorsement()
	if !ctx.qconActive(height) {
		if pqEn != nil || ecm.EpochCheckpoint() != nil || ecm.Round() != 0 || proposal.round != 0 || len(proposal.pqProofOfLock) > 0 || proposal.hasPol {
			return errors.New("unexpected IIP-66 proposal fields before QConDual hardfork")
		}
		if en == nil {
			return errors.New("missing classical proposal endorsement")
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

	if pqEn == nil || ecm.Round() != proposal.round {
		return errors.New("invalid or missing IIP-66 proposal endorsement")
	}
	committee, err := ctx.qconConfig.CommitteeProvider(height)
	if err != nil {
		return err
	}
	if err := ctx.verifyQConBlockHeader(committee, proposal.block); err != nil {
		return errors.Wrap(err, "failed to verify IIP-66 block header")
	}
	polMode, _, err := ctx.verifyQConProposalProof(committee, proposal, *pqEn)
	if err != nil {
		return errors.Wrap(err, "failed to verify IIP-66 proposal")
	}
	if ctx.qconPure(height) {
		if en != nil || len(proposal.proofOfLock) > 0 {
			return errors.New("Stage C rejects classical proposal endorsement or proof of lock")
		}
		return nil
	}
	if en == nil || en.Timestamp().UnixNano() < 0 || uint64(en.Timestamp().UnixNano()) != pqEn.TimestampNano {
		return errors.New("Stage B proposal requires matching classical and PQ endorsements")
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
	if proposerAddr != endorserAddr.String() || proposal.hasPol {
		if proposal.hasPol {
			if err := ctx.verifyStageBPolPairing(committee, roundCalc, proposal, polMode); err != nil {
				return errors.Wrap(err, "failed to verify Stage B dual-leg proof of lock")
			}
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
	tipHeight := ctx.chain.TipHeight()
	if ctx.qconConfig != nil {
		for _, s := range ctx.qconConfig.LocalSigners {
			if s != nil && s.PreSignGuard != nil && !s.PreSignGuard.Synchronized() {
				if _, err := s.PreSignGuard.IsSynchronized(s.CandidateID, tipHeight); err != nil {
					return err
				}
			}
		}
	}
	height := tipHeight + 1
	newRound, err := ctx.roundCalc.UpdateRound(ctx.round, height, ctx.BlockInterval(height), ctx.clock.Now(), ctx.toleratedOvertime)
	if err != nil {
		return err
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
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	height := ctx.round.Height()
	if ctx.qconActive(height) {
		committee, err := ctx.qconConfig.CommitteeProvider(height)
		if err != nil {
			return nil, err
		}
		if ctx.round.StartTime().UnixNano() < 0 {
			return nil, errors.New("negative round start time")
		}
		_, proposerCandID, err := committee.RoundInfo(height, uint64(ctx.round.StartTime().UnixNano()))
		if err != nil {
			return nil, err
		}
		if ctx.localQConSignerByCandidateID(proposerCandID) == nil {
			return nil, nil
		}
		m := committee.Member(proposerCandID)
		if m == nil {
			return nil, qcon.ErrInvalid
		}
		opAddr, err := address.FromBytes(m.OperatorAddr[:])
		if err != nil {
			return nil, err
		}
		var privateKey crypto.PrivateKey
		for i, addr := range ctx.encodedAddrs {
			if addr == opAddr.String() {
				privateKey = ctx.priKeys[i]
				break
			}
		}
		if !ctx.qconPure(height) && privateKey == nil {
			return nil, nil
		}
		if ctx.abstaining() {
			ctx.logger().Info("skip proposing: votes signed at this height before the start are unknown")
			return nil, nil
		}
		if ctx.round.IsLocked() {
			if ctx.round.enforceLock && !ctx.round.hasValidProofOfLock() {
				ctx.logger().Info("skip proposing: proof of lock is not a quorum yet",
					log.Hex("lock", ctx.round.HashOfBlockInLock()))
				return nil, nil
			}
			var clPol []*endorsement.Endorsement
			if !ctx.qconPure(height) {
				clPol = ctx.round.ProofOfLock()
			}
			return ctx.endorseBlockProposal(newBlockProposalWithQCon(
				ctx.round.Block(ctx.round.HashOfBlockInLock()),
				clPol,
				ctx.round.PQProofOfLock(),
				ctx.round.Number(),
				ctx.round.PolRound(),
				true,
			), privateKey)
		}
		if privateKey == nil {
			return nil, errors.New("minting requires local operator private key")
		}
		return ctx.mintNewBlock(privateKey)
	}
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
		ctx.logger().Info("skip proposing: votes signed at this height before the start are unknown")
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
		return ctx.endorseBlockProposal(newBlockProposal(
			ctx.round.Block(ctx.round.HashOfBlockInLock()),
			ctx.round.ProofOfLock(),
		), privateKey)
	}
	return ctx.mintNewBlock(privateKey)
}

func (ctx *rollDPoSCtx) prepareNextProposal(prevHeight uint64, prevHash hash.Hash256) error {
	if ctx.disablePremint || ctx.qconActive(prevHeight+1) {
		return nil
	}
	var (
		height    = prevHeight + 1
		interval  = ctx.BlockInterval(height)
		startTime = ctx.round.StartTime().Add(interval)
		err       error
	)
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
	privateKey := ctx.priKeys[idx]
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

// AllowPreCommitShortcut reports whether prepare may skip directly to
// sAcceptPreCommitEndorsement when this node already signed COMMIT at height.
// IIP-66 requires a single-round COMMIT quorum, so skipping PROPOSAL and LOCK
// in later rounds deadlocks whenever fewer than 2/3+1 validators reached COMMIT
// in the earlier round.
func (ctx *rollDPoSCtx) AllowPreCommitShortcut(height uint64) bool {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	return !ctx.qconActive(height)
}

func (ctx *rollDPoSCtx) PreCommitEndorsement() interface{} {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	height := ctx.round.Height()
	if ctx.qconActive(height) {
		endorsements := ctx.round.ReadyToCommitQCon(ctx.localQConCommitCandidates(height), ctx.qconPure(height))
		if len(endorsements) == 0 {
			return nil
		}
		return endorsements
	}
	endorsements := ctx.round.ReadyToCommit(ctx.encodedAddrs)
	if len(endorsements) == 0 {
		// DON'T CHANGE, this is on purpose, because endorsement as nil won't result in a nil "interface {}"
		return nil
	}
	return endorsements
}

func (ctx *rollDPoSCtx) localQConCommitCandidates(height uint64) [][20]byte {
	if ctx.qconConfig == nil {
		return nil
	}
	pure := ctx.qconPure(height)
	addrSet := make(map[string]struct{}, len(ctx.encodedAddrs))
	for _, addr := range ctx.encodedAddrs {
		addrSet[addr] = struct{}{}
	}
	var committee *qcon.CommitteeSnapshot
	if ctx.qconConfig.CommitteeProvider != nil {
		committee, _ = ctx.qconConfig.CommitteeProvider(height)
	}
	seen := make(map[[20]byte]struct{}, len(ctx.qconConfig.LocalSigners))
	out := make([][20]byte, 0, len(ctx.qconConfig.LocalSigners))
	for _, s := range ctx.qconConfig.LocalSigners {
		if s == nil {
			continue
		}
		if _, dup := seen[s.CandidateID]; dup {
			continue
		}
		if !pure {
			if committee == nil {
				continue
			}
			m := committee.Member(s.CandidateID)
			if m == nil {
				continue
			}
			opAddr, err := address.FromBytes(m.OperatorAddr[:])
			if err != nil {
				continue
			}
			if _, ok := addrSet[opAddr.String()]; !ok {
				continue
			}
		} else if committee != nil {
			m := committee.Member(s.CandidateID)
			if m == nil {
				continue
			}
			opAddr, err := address.FromBytes(m.OperatorAddr[:])
			if err != nil || !ctx.round.IsDelegate(opAddr.String()) {
				continue
			}
		}
		seen[s.CandidateID] = struct{}{}
		out = append(out, s.CandidateID)
	}
	if len(out) == 0 && len(ctx.qconConfig.LocalSigners) == 0 && committee != nil && len(addrSet) > 0 {
		for _, m := range committee.Members {
			opAddr, err := address.FromBytes(m.OperatorAddr[:])
			if err != nil {
				continue
			}
			if _, ok := addrSet[opAddr.String()]; ok {
				if _, dup := seen[m.CandidateID]; !dup {
					seen[m.CandidateID] = struct{}{}
					out = append(out, m.CandidateID)
				}
			}
		}
	}
	return out
}

func (ctx *rollDPoSCtx) NewProposalEndorsement(msg interface{}) (interface{}, error) {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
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
		// The round lock is checked next: it is cheap and has no side effect.
		lockMove, moveRound, polRound, lockErr := ctx.checkRoundLock(proposal, blockHash)
		if lockErr != nil {
			ctx.loggerWithStats().Warn("refuse to endorse a proposal conflicting with the round lock", zap.Error(lockErr), log.Hex("block", blockHash))
			// Keep the first refused block of the round, so that a later
			// polka on it can still be observed and move the lock. Further
			// refused proposals of the round are neither validated nor stored,
			// so an equivocating proposer cannot grow the endorsement manager.
			if !ctx.round.refusedProposal {
				ctx.round.refusedProposal = true
				if err := ctx.chain.ValidateBlock(proposal.block); err == nil {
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
		if err := ctx.chain.ValidateBlock(proposal.block); err != nil {
			return nil, errors.Wrapf(err, "error when validating the proposed block")
		}
		if err := ctx.round.AddBlock(proposal.block); err != nil {
			return nil, err
		}
		switch lockMove {
		case _relock:
			// the block is registered (and persisted) before the lock moves to it
			if ctx.qconActive(ctx.round.Height()) {
				if err := ctx.round.lockOnQCon(blockHash, moveRound, polRound, proposal.proofOfLock, proposal.pqProofOfLock); err != nil {
					return nil, err
				}
			} else if err := ctx.round.lockOn(blockHash, moveRound, proposal.proofOfLock); err != nil {
				return nil, err
			}
		case _unlockByProof:
			if ctx.qconActive(ctx.round.Height()) {
				if err := ctx.round.unlockQCon(proposal.proofOfLock, proposal.pqProofOfLock, moveRound); err != nil {
					return nil, err
				}
			} else if err := ctx.round.unlock(proposal.proofOfLock); err != nil {
				return nil, err
			}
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
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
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
			ctx.loggerWithStats().Debug("Locked", log.Hex("block", blkHash))
			return ctx.newEndorsement(
				blkHash,
				LOCK,
				ctx.round.StartTime().Add(
					ctx.AcceptBlockTTL(ctx.round.height)+ctx.AcceptProposalEndorsementTTL(ctx.round.height),
				),
			)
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
			if ctx.qconActive(ctx.round.Height()) {
				entries, polRound := ctx.round.pqEndorsements(blkHash, []ConsensusVoteTopic{PROPOSAL, COMMIT})
				if len(entries) == 0 {
					polRound = ctx.round.Number()
				}
				pqPol := make([]qcon.EndorsementV2, len(entries))
				var clPol []*endorsement.Endorsement
				pure := ctx.qconPure(ctx.round.Height())
				if !pure {
					clPol = make([]*endorsement.Endorsement, 0, len(entries))
				}
				for i, e := range entries {
					pqPol[i] = e.en
					if !pure && e.classical != nil {
						clPol = append(clPol, e.classical)
					}
				}
				if err := ctx.round.lockOnQCon(blkHash, ctx.round.Number(), polRound, clPol, pqPol); err != nil {
					return nil, err
				}
			} else if err := ctx.round.lockOn(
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
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()
	blkHash, err := ctx.verifyVote(msg, []ConsensusVoteTopic{COMMIT})
	switch errors.Cause(err) {
	case ErrInsufficientEndorsements:
		return false, nil
	case nil:
		ctx.loggerWithStats().Debug("Ready to commit")
	default:
		return false, err
	}
	// this is redudant check for now, as we only accept endorsements of the received blocks
	pendingBlock := ctx.round.Block(blkHash)
	if pendingBlock == nil {
		return false, nil
	}
	if ctx.round.Height()%100 == 0 {
		ctx.logger().Info("consensus reached", zap.Uint64("blockHeight", ctx.round.Height()))
	}
	commitTS := ctx.round.StartTime().Add(
		ctx.AcceptBlockTTL(ctx.round.height) + ctx.AcceptProposalEndorsementTTL(ctx.round.height) + ctx.AcceptLockEndorsementTTL(ctx.round.height),
	)
	if ctx.qconActive(ctx.round.Height()) {
		entries, _ := ctx.round.pqEndorsements(blkHash, []ConsensusVoteTopic{COMMIT})
		pqEns := make([]qcon.EndorsementV2, len(entries))
		var clEns []*endorsement.Endorsement
		pure := ctx.qconPure(ctx.round.Height())
		if !pure {
			clEns = make([]*endorsement.Endorsement, 0, len(entries))
		}
		for i, e := range entries {
			pqEns[i] = e.en
			if !pure && e.classical != nil {
				clEns = append(clEns, e.classical)
			}
		}
		var cp *qcon.EpochFinalityCheckpoint
		if ctx.qconConfig.EpochCheckpointProvider != nil {
			committee, cerr := ctx.qconConfig.CommitteeProvider(ctx.round.Height())
			if cerr == nil && ctx.round.Height() == committee.EndHeight {
				if provided, perr := ctx.qconConfig.EpochCheckpointProvider(ctx.round.Height(), pendingBlock.HashBlock(), committee); perr == nil {
					cp = provided
				}
			}
		}
		if err := pendingBlock.FinalizeQCon(clEns, pqEns, cp, commitTS); err != nil {
			return false, errors.Wrap(err, "failed to add IIP-66 endorsements to block")
		}
		if err := ctx.VerifyQConBlock(pendingBlock); err != nil {
			return false, errors.Wrap(err, "failed to verify finalized IIP-66 block before commit")
		}
	} else if err := pendingBlock.Finalize(
		ctx.round.Endorsements(blkHash, []ConsensusVoteTopic{COMMIT}),
		commitTS,
	); err != nil {
		return false, errors.Wrap(err, "failed to add endorsements to block")
	}

	// Commit and broadcast the pending block
	if err := ctx.chain.CommitBlock(pendingBlock); err != nil {
		switch {
		case errors.Is(err, blockchain.ErrInvalidTipHeight):
			// the height is already committed, e.g. by block sync, so the round is done
			ctx.refreshQConSynchronizedLocked()
			return true, nil
		case errors.Is(err, blockchain.ErrPaused):
			ctx.logger().Info("chain is paused, block will not be committed")
			return false, nil
		default:
			log.L().Error("error when committing the block", zap.Error(err))
			return false, errors.Wrap(err, "error when committing a block")
		}
	}
	ctx.refreshQConSynchronizedLocked()
	// Broadcast the committed block to the network
	if blkProto := pendingBlock.ConvertToBlockPb(); blkProto != nil {
		if err := ctx.broadcastHandler(blkProto); err != nil {
			ctx.logger().Error(
				"error when broadcasting blkProto",
				zap.Error(err),
				zap.Uint64("block", pendingBlock.Height()),
			)
		}
	} else {
		ctx.logger().Panic(
			"error when converting a block into a proto msg",
			zap.Uint64("block", pendingBlock.Height()),
		)
	}

	_consensusDurationMtc.WithLabelValues().Set(float64(time.Since(ctx.round.roundStartTime)))
	if pendingBlock.Height() > 1 {
		prevBlkProposeTime, err := ctx.chain.BlockProposeTime(pendingBlock.Height() - 1)
		if err != nil {
			ctx.logger().Error("Error when getting the previous block header.",
				zap.Error(err),
				zap.Uint64("height", pendingBlock.Height()-1),
			)
		}
		_blockIntervalMtc.WithLabelValues().Set(float64(pendingBlock.Timestamp().Sub(prevBlkProposeTime)))
	}
	return true, nil
}

func (ctx *rollDPoSCtx) encodeAndBroadcast(ecm *EndorsedConsensusMessage) error {
	msg, err := ecm.Proto()
	if err != nil {
		return err
	}
	return ctx.broadcastHandler(msg)
}

func (ctx *rollDPoSCtx) Broadcast(endorsedMsg interface{}) {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()
	switch em := endorsedMsg.(type) {
	case *EndorsedConsensusMessage:
		if err := ctx.encodeAndBroadcast(em); err != nil {
			ctx.loggerWithStats().Error("fail to broadcast", zap.Error(err))
		}
	case []*EndorsedConsensusMessage:
		for _, e := range em {
			if err := ctx.encodeAndBroadcast(e); err != nil {
				ctx.loggerWithStats().Error("fail to broadcast", zap.Error(err))
			}
		}
	default:
		ctx.loggerWithStats().Error("invalid message type", zap.Any("message", em))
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

	return ctx.clock.Now().Sub(evt.Timestamp()) > ctx.UnmatchedEventTTL(ctx.round.height)
}

func (ctx *rollDPoSCtx) Height() uint64 {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.round.Height()
}

func (ctx *rollDPoSCtx) Activate(active bool) {
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()

	ctx.active = active
}

func (ctx *rollDPoSCtx) Active() bool {
	ctx.mutex.RLock()
	defer ctx.mutex.RUnlock()

	return ctx.active
}

func (ctx *rollDPoSCtx) UpdateProducerKeys(priKeys []crypto.PrivateKey) {
	encodedAddrs := make([]string, 0, len(priKeys))
	for _, pk := range priKeys {
		encodedAddrs = append(encodedAddrs, pk.PublicKey().Address().String())
	}

	ctx.mutex.Lock()
	ctx.priKeys = append([]crypto.PrivateKey(nil), priKeys...)
	ctx.encodedAddrs = encodedAddrs
	ctx.mutex.Unlock()
}

///////////////////////////////////////////
// private functions
///////////////////////////////////////////

func (ctx *rollDPoSCtx) mintNewBlock(privateKey crypto.PrivateKey) (*EndorsedConsensusMessage, error) {
	height := ctx.round.Height()
	if ctx.qconActive(height) {
		finalizeHeader := func(blk *block.Block) error {
			if blk.Header.HasPQSignature() {
				return nil
			}
			committee, err := ctx.qconConfig.CommitteeProvider(height)
			if err != nil {
				return err
			}
			if ctx.round.StartTime().UnixNano() < 0 {
				return errors.New("negative round start time")
			}
			tsNano := uint64(ctx.round.StartTime().UnixNano())
			roundNum, proposerCandID, err := committee.RoundInfo(height, tsNano)
			if err != nil {
				return err
			}
			m := committee.Member(proposerCandID)
			if m == nil {
				return qcon.ErrInvalid
			}
			opAddr, err := address.FromBytes(m.OperatorAddr[:])
			if err != nil {
				return err
			}
			coreHash := blk.Header.HashHeaderCore()
			hdrEn, _, err := ctx.signQConLocked(proposerCandID, height, roundNum, qcon.MsgKindHeaderMint, tsNano, coreHash)
			if err != nil {
				return err
			}
			blk.Header.SetPQSignature(proposerCandID, hdrEn.HeaderSigV2)
			blk.Header.SetProducerAddress(opAddr)
			if ctx.qconPure(height) {
				blk.Header.ClearClassicalSignature()
			}
			return nil
		}
		blk := ctx.round.CachedMintedBlock()
		if blk == nil {
			var err error
			if fm, ok := ctx.chain.(interface {
				MintNewBlockFinalized(time.Time, crypto.PrivateKey, hash.Hash256, func(*block.Block) error) (*block.Block, error)
			}); ok {
				blk, err = fm.MintNewBlockFinalized(ctx.round.StartTime(), privateKey, ctx.round.PrevHash(), finalizeHeader)
			} else {
				blk, err = ctx.chain.MintNewBlock(ctx.round.StartTime(), privateKey, ctx.round.PrevHash())
				if err == nil {
					err = finalizeHeader(blk)
				}
			}
			if err != nil {
				return nil, err
			}
		} else if err := finalizeHeader(blk); err != nil {
			return nil, err
		}
		if err := ctx.round.SetMintedBlock(blk); err != nil {
			return nil, err
		}
		if err := ctx.round.AddBlock(blk); err != nil {
			return nil, err
		}
		var clPou []*endorsement.Endorsement
		var pqPou []qcon.EndorsementV2
		var polRound uint32
		hasPol := false
		if ctx.round.IsUnlocked() {
			pqPou = ctx.round.PQProofOfLock()
			if len(pqPou) > 0 {
				hasPol = true
				polRound = ctx.round.PolRound()
				if !ctx.qconPure(height) {
					clPou = ctx.round.ProofOfLock()
				}
			}
		}
		return ctx.endorseBlockProposal(newBlockProposalWithQCon(blk, clPou, pqPou, ctx.round.Number(), polRound, hasPol), privateKey)
	}
	var err error
	blk := ctx.round.CachedMintedBlock()
	if blk == nil {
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
	if slices.ContainsFunc(ctx.encodedAddrs, ctx.round.IsDelegate) {
		return true
	}
	if ctx.qconActive(ctx.round.Height()) && len(ctx.qconConfig.LocalSigners) > 0 {
		if committee, err := ctx.qconConfig.CommitteeProvider(ctx.round.Height()); err == nil {
			for _, s := range ctx.qconConfig.LocalSigners {
				if s == nil {
					continue
				}
				if m := committee.Member(s.CandidateID); m != nil {
					if opAddr, err := address.FromBytes(m.OperatorAddr[:]); err == nil && ctx.round.IsDelegate(opAddr.String()) {
						return true
					}
				}
			}
		}
	}
	return false
}

func (ctx *rollDPoSCtx) endorseBlockProposal(proposal *blockProposal, privateKey crypto.PrivateKey) (*EndorsedConsensusMessage, error) {
	height := ctx.round.Height()
	if ctx.qconActive(height) {
		roundNum := ctx.round.Number()
		ts := ctx.round.StartTime()
		if ts.UnixNano() < 0 {
			return nil, errors.New("negative round start time")
		}
		tsNano := uint64(ts.UnixNano())
		committee, err := ctx.qconConfig.CommitteeProvider(height)
		if err != nil {
			return nil, err
		}
		_, proposerCandID, err := committee.RoundInfo(height, tsNano)
		if err != nil {
			return nil, err
		}
		polMode := qcon.PolModeNone
		var polDigest [32]byte
		if proposal.hasPol {
			if ctx.round.IsLocked() {
				polMode = qcon.PolModeLockQuorum
			} else {
				polMode = qcon.PolModeUnlockQuorum
			}
			tuples := make([]qcon.PolTuple, len(proposal.pqProofOfLock))
			for i, en := range proposal.pqProofOfLock {
				tuples[i] = qcon.PolTuple{
					CandidateID: en.CandidateID,
					CertID:      en.CertID,
					LeafIndex:   en.LeafIndex,
				}
			}
			polDigest, err = qcon.ComputePolDigest(polMode, tuples)
			if err != nil {
				return nil, err
			}
		}
		blkHash := proposal.block.HashBlock()
		propDoc, err := qcon.RoundProposalDocHash(blkHash, polMode, polDigest)
		if err != nil {
			return nil, err
		}
		pqEn, _, err := ctx.signQConLocked(proposerCandID, height, roundNum, qcon.MsgKindRoundProposal, tsNano, propDoc)
		if err != nil {
			return nil, err
		}
		if ctx.qconPure(height) {
			return NewEndorsedConsensusMessageWithQCon(height, roundNum, proposal, nil, &pqEn), nil
		}
		if privateKey == nil {
			return nil, errors.New("Stage B proposal requires classical private key")
		}
		ens, err := endorsement.Endorse(proposal, ts, privateKey)
		if err != nil {
			return nil, err
		}
		if len(ens) != 1 {
			return nil, errors.New("invalid number of endorsements")
		}
		return NewEndorsedConsensusMessageWithQCon(height, roundNum, proposal, ens[0], &pqEn), nil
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
		ts := msg.Timestamp()
		roundNum, _, err := ctx.roundCalc.RoundInfo(height, ctx.BlockInterval(height), ts)
		if err != nil {
			ctx.logger().Error(
				"failed to calculate round for generating consensus event",
				zap.String("eventType", string(eventType)),
				zap.Uint64("height", msg.Height()),
				zap.String("timestamp", ts.String()),
				zap.Any("msg", msg),
				zap.Error(err),
			)
			return nil
		}
		if ctx.qconActive(height) && roundNum != msg.Round() {
			ctx.logger().Error(
				"IIP-66 consensus message round mismatch",
				zap.Uint64("height", height),
				zap.Uint32("expectedRound", roundNum),
				zap.Uint32("msgRound", msg.Round()),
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
// height could not be restored. Before IIP-66 only, it still signs when the
// other delegates cannot form a quorum without it.
func (ctx *rollDPoSCtx) abstaining() bool {
	if !ctx.startupAbstention && !ctx.qconActive(ctx.round.Height()) {
		return false
	}
	height, num := ctx.round.Height(), ctx.round.Number()
	if height == 0 {
		return false
	}
	lostHeight, lostRound := ctx.round.eManager.LockLost()
	if !(height == ctx.abstainHeight && num <= ctx.abstainRound) &&
		!(height == lostHeight && num <= lostRound) {
		return false
	}
	if ctx.qconActive(height) {
		return true
	}
	// count each delegate once: the same key may be configured twice
	mine := map[string]struct{}{}
	for _, addr := range ctx.encodedAddrs {
		if ctx.round.IsDelegate(addr) {
			mine[addr] = struct{}{}
		}
	}
	n := int(ctx.round.numOfDelegates)
	return 3*(n-len(mine)) > 2*n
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
func (ctx *rollDPoSCtx) checkRoundLock(proposal *blockProposal, blkHash []byte) (move lockMove, moveRound, polRound uint32, err error) {
	round := ctx.round
	if !round.enforceLock || !round.IsLocked() || bytes.Equal(blkHash, round.HashOfBlockInLock()) {
		return _keepLock, 0, 0, nil
	}
	inWindow := func(r uint32) bool { return r > round.LockRound() && r < round.Number() }
	if ctx.qconActive(proposal.block.Height()) {
		return ctx.checkQConRoundLock(proposal, blkHash, inWindow)
	}
	polRound, decided, polErr := ctx.verifyProofOfLock(proposal.block, proposal.proofOfLock)
	if polErr == nil {
		if decided {
			// 2/3 COMMIT on the proposed block: it is final
			return _relock, round.Number(), polRound, nil
		}
		if !inWindow(polRound) {
			return _keepLock, 0, 0, errors.Errorf(
				"locked on %x since round %d, proof of lock for %x is from round %d",
				round.HashOfBlockInLock(), round.LockRound(), blkHash, polRound,
			)
		}
		return _relock, polRound, polRound, nil
	}
	pouRound, pouErr := ctx.verifyProofOfUnlock(proposal.block.Height(), proposal.proofOfLock)
	if pouErr == nil {
		if !inWindow(pouRound) {
			return _keepLock, 0, 0, errors.Errorf(
				"locked on %x since round %d, proof of unlock (nil polka) is from round %d",
				round.HashOfBlockInLock(), round.LockRound(), pouRound,
			)
		}
		return _unlockByProof, pouRound, pouRound, nil
	}
	return _keepLock, 0, 0, errors.Errorf(
		"locked on %x since round %d, no valid proof for %x: not a proof of lock (%v), not a proof of unlock (%v)",
		round.HashOfBlockInLock(), round.LockRound(), blkHash, polErr, pouErr,
	)
}

func (ctx *rollDPoSCtx) checkQConRoundLock(proposal *blockProposal, blkHash []byte, inWindow func(uint32) bool) (lockMove, uint32, uint32, error) {
	round := ctx.round
	height := proposal.block.Height()
	if !proposal.hasPol || len(proposal.pqProofOfLock) < 17 {
		return _keepLock, 0, 0, errors.Errorf(
			"locked on %x since round %d, missing IIP-66 proof of lock/unlock for %x",
			round.HashOfBlockInLock(), round.LockRound(), blkHash,
		)
	}
	committee, err := ctx.qconConfig.CommitteeProvider(height)
	if err != nil {
		return _keepLock, 0, 0, err
	}
	if !ctx.qconPure(height) {
		if len(proposal.proofOfLock) != len(proposal.pqProofOfLock) {
			return _keepLock, 0, 0, errors.New("Stage B proof count mismatch")
		}
	} else if len(proposal.proofOfLock) > 0 {
		return _keepLock, 0, 0, errors.New("Stage C rejects classical proof of lock")
	}

	bHash := proposal.block.HashBlock()
	polVotes := make([]qcon.Vote, len(proposal.pqProofOfLock))
	allCommit := true
	for i, en := range proposal.pqProofOfLock {
		if ctx.verifyQConStageTimestamp(height, proposal.polRound, qcon.MsgKindCommitVote, en.TimestampNano) == nil &&
			qcon.VerifyVoteStageC(ctx.qconConfig.QConDomain, committee, height, proposal.polRound, qcon.MsgKindCommitVote, en.TimestampNano, bHash, en) == nil {
			polVotes[i] = qcon.Vote{Height: height, Round: proposal.polRound, Kind: qcon.MsgKindCommitVote, DocumentHash: bHash, Endorsement: en}
		} else {
			allCommit = false
			polVotes[i] = qcon.Vote{Height: height, Round: proposal.polRound, Kind: qcon.MsgKindProposalVote, DocumentHash: bHash, Endorsement: en}
		}
	}
	// Check LockQuorum (all PROPOSAL or COMMIT on blkHash, or all COMMIT).
	isLock := true
	for _, v := range polVotes {
		if ctx.verifyQConStageTimestamp(height, proposal.polRound, v.Kind, v.Endorsement.TimestampNano) != nil ||
			qcon.VerifyVoteStageC(ctx.qconConfig.QConDomain, committee, height, proposal.polRound, v.Kind, v.Endorsement.TimestampNano, bHash, v.Endorsement) != nil {
			isLock = false
			break
		}
	}
	if isLock {
		// Verify unique candidate IDs (>= quorum threshold).
		seen := make(map[[20]byte]bool, len(polVotes))
		for _, v := range polVotes {
			if seen[v.Endorsement.CandidateID] {
				return _keepLock, 0, 0, errors.New("duplicate signer in proof of lock")
			}
			seen[v.Endorsement.CandidateID] = true
		}
		if len(seen) < round.pqQuorumThreshold() {
			return _keepLock, 0, 0, errors.Wrap(ErrInsufficientEndorsements, "proof of lock")
		}
		if !ctx.qconPure(height) {
			if err := ctx.verifyStageBPolPairing(committee, ctx.roundCalc, proposal, qcon.PolModeLockQuorum); err != nil {
				return _keepLock, 0, 0, err
			}
		}
		if allCommit {
			return _relock, round.Number(), proposal.polRound, nil
		}
		if !inWindow(proposal.polRound) {
			return _keepLock, 0, 0, errors.Errorf(
				"locked on %x since round %d, proof of lock for %x is from round %d",
				round.HashOfBlockInLock(), round.LockRound(), blkHash, proposal.polRound,
			)
		}
		return _relock, proposal.polRound, proposal.polRound, nil
	}

	// Otherwise check UnlockQuorum (nil PROPOSAL votes at polRound).
	pouVotes := make([]qcon.Vote, len(proposal.pqProofOfLock))
	pouTimestampsOK := true
	for i, en := range proposal.pqProofOfLock {
		if ctx.verifyQConStageTimestamp(height, proposal.polRound, qcon.MsgKindProposalVote, en.TimestampNano) != nil {
			pouTimestampsOK = false
			break
		}
		pouVotes[i] = qcon.Vote{
			Height:       height,
			Round:        proposal.polRound,
			Kind:         qcon.MsgKindProposalVote,
			DocumentHash: qcon.NilDocumentHash,
			Endorsement:  en,
		}
	}
	if pouTimestampsOK && qcon.VerifyQuorumStageC(ctx.qconConfig.QConDomain, committee, height, proposal.polRound, qcon.MsgKindProposalVote, qcon.NilDocumentHash, pouVotes, 0) == nil {
		if !ctx.qconPure(height) {
			if err := ctx.verifyStageBPolPairing(committee, ctx.roundCalc, proposal, qcon.PolModeUnlockQuorum); err != nil {
				return _keepLock, 0, 0, err
			}
		}
		if !inWindow(proposal.polRound) {
			return _keepLock, 0, 0, errors.Errorf(
				"locked on %x since round %d, proof of unlock (nil polka) is from round %d",
				round.HashOfBlockInLock(), round.LockRound(), proposal.polRound,
			)
		}
		return _unlockByProof, proposal.polRound, proposal.polRound, nil
	}
	return _keepLock, 0, 0, errors.Errorf(
		"locked on %x since round %d, invalid IIP-66 proof of lock/unlock for %x",
		round.HashOfBlockInLock(), round.LockRound(), blkHash,
	)
}

func (ctx *rollDPoSCtx) verifyStageBPolPairing(
	committee *qcon.CommitteeSnapshot,
	rc *roundCalculator,
	proposal *blockProposal,
	polMode qcon.PolMode,
) error {
	if proposal == nil || proposal.block == nil || len(proposal.proofOfLock) == 0 || len(proposal.proofOfLock) != len(proposal.pqProofOfLock) {
		return errors.Wrap(ErrInsufficientEndorsements, "Stage B proof of lock count mismatch")
	}
	if proposal.proofOfLock[0] == nil || proposal.proofOfLock[0].Timestamp().UnixNano() < 0 {
		return errors.New("invalid classical endorsement in Stage B proof of lock")
	}
	height := proposal.block.Height()
	interval := ctx.BlockInterval(height)
	// Anchor the temporary validation round on the proof-of-lock timestamp rather
	// than ctx.round.StartTime(), which may still belong to height-1 when a
	// proposal arrives before Prepare() advances ctx.round.
	tmp, err := rc.NewRound(height, interval, proposal.proofOfLock[0].Timestamp(), nil)
	if err != nil {
		return err
	}
	if err := tmp.AddBlock(proposal.block); err != nil {
		return err
	}

	bHash := proposal.block.HashBlock()
	type pairedPQ struct {
		en    qcon.EndorsementV2
		topic ConsensusVoteTopic
		doc   []byte
	}
	pqByCand := make(map[[20]byte]pairedPQ, len(proposal.pqProofOfLock))
	for _, pqEn := range proposal.pqProofOfLock {
		if _, dup := pqByCand[pqEn.CandidateID]; dup {
			return errors.New("duplicate PQ endorsement in Stage B proof of lock")
		}
		switch polMode {
		case qcon.PolModeUnlockQuorum:
			if err := ctx.verifyQConStageTimestamp(height, proposal.polRound, qcon.MsgKindProposalVote, pqEn.TimestampNano); err != nil {
				return err
			}
			if err := qcon.VerifyVoteStageC(ctx.qconConfig.QConDomain, committee, height, proposal.polRound, qcon.MsgKindProposalVote, pqEn.TimestampNano, qcon.NilDocumentHash, pqEn); err != nil {
				return err
			}
			pqByCand[pqEn.CandidateID] = pairedPQ{en: pqEn, topic: PROPOSAL, doc: nil}
		case qcon.PolModeLockQuorum:
			if ctx.verifyQConStageTimestamp(height, proposal.polRound, qcon.MsgKindCommitVote, pqEn.TimestampNano) == nil &&
				qcon.VerifyVoteStageC(ctx.qconConfig.QConDomain, committee, height, proposal.polRound, qcon.MsgKindCommitVote, pqEn.TimestampNano, bHash, pqEn) == nil {
				pqByCand[pqEn.CandidateID] = pairedPQ{en: pqEn, topic: COMMIT, doc: bHash[:]}
			} else if err := ctx.verifyQConStageTimestamp(height, proposal.polRound, qcon.MsgKindProposalVote, pqEn.TimestampNano); err == nil {
				if err := qcon.VerifyVoteStageC(ctx.qconConfig.QConDomain, committee, height, proposal.polRound, qcon.MsgKindProposalVote, pqEn.TimestampNano, bHash, pqEn); err == nil {
					pqByCand[pqEn.CandidateID] = pairedPQ{en: pqEn, topic: PROPOSAL, doc: bHash[:]}
				} else {
					return err
				}
			} else {
				return err
			}
		default:
			return qcon.ErrInvalid
		}
	}

	seenCl := make(map[[20]byte]bool, len(proposal.proofOfLock))
	for _, clEn := range proposal.proofOfLock {
		if clEn == nil || clEn.Endorser() == nil || clEn.Endorser().Address() == nil || clEn.Timestamp().UnixNano() < 0 {
			return errors.New("invalid classical endorsement in Stage B proof of lock")
		}
		var op [20]byte
		copy(op[:], clEn.Endorser().Address().Bytes())
		m := committee.MemberByOperator(op)
		if m == nil {
			return qcon.ErrInvalid
		}
		if seenCl[m.CandidateID] {
			return errors.New("duplicate classical endorsement in Stage B proof of lock")
		}
		seenCl[m.CandidateID] = true
		pqLeg, ok := pqByCand[m.CandidateID]
		if !ok {
			return errors.New("Stage B proof of lock candidate mismatch between classical and PQ legs")
		}
		if uint64(clEn.Timestamp().UnixNano()) != pqLeg.en.TimestampNano {
			return errors.New("Stage B proof of lock timestamp mismatch between classical and PQ legs")
		}
		r, _, err := rc.RoundInfo(height, interval, clEn.Timestamp())
		if err != nil || r != proposal.polRound {
			return errors.New("Stage B proof of lock round mismatch")
		}
		if err := tmp.AddVoteEndorsement(NewConsensusVoteWithRound(pqLeg.doc, pqLeg.topic, proposal.polRound), clEn); err != nil {
			return errors.Wrap(err, "Stage B classical proof of lock mismatch with PQ vote leg")
		}
	}
	if polMode == qcon.PolModeUnlockQuorum {
		if !tmp.classicalEndorsedByMajority(nil, []ConsensusVoteTopic{PROPOSAL}) {
			return errors.Wrap(ErrInsufficientEndorsements, "Stage B classical proof of unlock")
		}
		return nil
	}
	if !tmp.classicalEndorsedByMajority(bHash[:], []ConsensusVoteTopic{PROPOSAL, COMMIT}) {
		return errors.Wrap(ErrInsufficientEndorsements, "Stage B classical proof of lock")
	}
	return nil
}

// verifyProofOfUnlock checks that pol is a polka on the empty block: 2/3
// PROPOSAL endorsements of the empty hash, all of a single round, which it
// returns. Honest nodes locked on a block never endorse the empty block, so a
// nil polka of a round after a lock proves nothing was decided since.
func (ctx *rollDPoSCtx) verifyProofOfUnlock(height uint64, pol []*endorsement.Endorsement) (uint32, error) {
	if len(pol) == 0 {
		return 0, errors.New("empty proof of unlock")
	}
	interval := ctx.BlockInterval(height)
	tmp, err := ctx.roundCalc.NewRound(height, interval, ctx.round.StartTime(), nil)
	if err != nil {
		return 0, err
	}
	var polRound uint32
	for i, en := range pol {
		if err := tmp.AddVoteEndorsement(NewConsensusVote(nil, PROPOSAL), en); err != nil {
			return 0, errors.Wrap(err, "not a PROPOSAL endorsement of the empty block")
		}
		r, _, err := ctx.roundCalc.RoundInfo(height, interval, en.Timestamp())
		if err != nil {
			return 0, err
		}
		if i > 0 && r != polRound {
			return 0, errors.New("proof of unlock spans multiple rounds")
		}
		polRound = r
	}
	if !tmp.classicalEndorsedByMajority(nil, []ConsensusVoteTopic{PROPOSAL}) {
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
	height := blk.Height()
	interval := ctx.BlockInterval(height)
	tmp, err := ctx.roundCalc.NewRound(height, interval, ctx.round.StartTime(), nil)
	if err != nil {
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
	if ctx.qconActive(ctx.round.Height()) {
		pqEn := consensusMsg.PQEndorsement()
		if pqEn == nil {
			return blkHash, errors.New("missing IIP-66 PQ vote endorsement")
		}
		kind, err := qconTopicToMsgKind(vote.Topic())
		if err != nil {
			return blkHash, err
		}
		if err := ctx.verifyQConStageTimestamp(ctx.round.Height(), vote.Round(), kind, pqEn.TimestampNano); err != nil {
			return blkHash, err
		}
		pure := ctx.qconPure(ctx.round.Height())
		if !pure {
			clEn := consensusMsg.Endorsement()
			if clEn == nil || clEn.Timestamp().UnixNano() < 0 || uint64(clEn.Timestamp().UnixNano()) != pqEn.TimestampNano {
				return blkHash, errors.New("Stage B vote requires matching classical and PQ timestamps")
			}
		}
		if err := ctx.round.AddVoteEndorsementQCon(vote, consensusMsg.Endorsement(), pqEn, pure); err != nil {
			return blkHash, err
		}
		ctx.loggerWithStats().Debug(
			"verified IIP-66 consensus vote",
			log.Hex("block", blkHash),
			zap.Uint8("topic", uint8(vote.Topic())),
			zap.Uint32("round", vote.Round()),
		)
		if !ctx.round.EndorsedByMajority(blkHash, topics) {
			return blkHash, ErrInsufficientEndorsements
		}
		return blkHash, nil
	}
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
	height := ctx.round.Height()
	if ctx.abstaining() {
		return nil, errors.Errorf(
			"not signing at height %d: votes signed there before this start are unknown",
			height,
		)
	}
	if err := ctx.round.recordSigning(topic, blkHash); err != nil {
		return nil, err
	}
	if ctx.qconActive(height) {
		if timestamp.UnixNano() < 0 {
			return nil, errors.New("negative vote timestamp")
		}
		tsNano := uint64(timestamp.UnixNano())
		roundNum := ctx.round.Number()
		kind, err := qconTopicToMsgKind(topic)
		if err != nil {
			return nil, err
		}
		docHash, err := qcon.NormalizeVoteDocumentHash(kind, blkHash)
		if err != nil {
			return nil, err
		}
		committee, err := ctx.qconConfig.CommitteeProvider(height)
		if err != nil {
			return nil, err
		}
		vote := NewConsensusVoteWithRound(blkHash, topic, roundNum)
		pure := ctx.qconPure(height)

		keyByAddr := make(map[string]crypto.PrivateKey, len(ctx.priKeys))
		for i, addr := range ctx.encodedAddrs {
			keyByAddr[addr] = ctx.priKeys[i]
		}
		msgs := make([]*EndorsedConsensusMessage, 0, len(ctx.qconConfig.LocalSigners))
		for _, s := range ctx.qconConfig.LocalSigners {
			if s == nil {
				continue
			}
			m := committee.Member(s.CandidateID)
			if m == nil {
				continue
			}
			opAddr, err := address.FromBytes(m.OperatorAddr[:])
			if err != nil {
				return nil, err
			}
			if !ctx.round.IsDelegate(opAddr.String()) {
				continue
			}
			var clEn *endorsement.Endorsement
			if !pure {
				privKey := keyByAddr[opAddr.String()]
				if privKey == nil {
					continue
				}
				ens, err := endorsement.Endorse(vote, timestamp, privKey)
				if err != nil {
					return nil, err
				}
				clEn = ens[0]
			}
			pqEn, _, err := ctx.signQConLocked(s.CandidateID, height, roundNum, kind, tsNano, docHash)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, NewEndorsedConsensusMessageWithQCon(height, roundNum, vote, clEn, &pqEn))
		}
		return msgs, nil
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
		msgs = append(msgs, NewEndorsedConsensusMessage(height, vote, en))
	}

	return msgs, nil
}
