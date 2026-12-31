// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"context"
	"encoding/binary"
	"sync"
	"time"

	"github.com/facebookgo/clock"
	"github.com/iotexproject/go-fsm"
	"github.com/iotexproject/go-pkgs/cache/lru"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state/factory"
)

// errParentStateUnavailable means the proposal's parent state could not be read.
var errParentStateUnavailable = errors.New("proposal parent state unavailable")

// maxLiveBlockActions is an ingress resource limit, above gas-limited block
// capacity. Never apply it to persisted blocks or sync/replay deserialization.
const maxLiveBlockActions = 10000

const maxConsensusVoteBytes = 4096
const maxConsensusUnknownBytes = 512
const maxVotesPerDelegateTopic = 16
const maxVoteBroadcasts = 2048
const voteBroadcastWindow = 30 * time.Second
const voteDuplicateTTL = 2 * time.Second

type voteBroadcastBucket struct {
	height   uint64
	endorser string
	topic    iotextypes.ConsensusVote_Topic
}

type voteBroadcastIdentity struct {
	voteBroadcastBucket
	blockHash         [32]byte
	hasBlockHash      bool
	timestampUnixNano int64
}

var (
	// ErrNewRollDPoS indicates the error of constructing RollDPoS
	ErrNewRollDPoS = errors.New("error when constructing RollDPoS")
	// ErrZeroDelegate indicates seeing 0 delegates in the network
	ErrZeroDelegate = errors.New("zero delegates in the network")
	// ErrNotEnoughCandidates indicates there are not enough candidates from the candidate pool
	ErrNotEnoughCandidates = errors.New("Candidate pool does not have enough candidates")
)

type (
	// Config is the config struct for RollDPoS consensus package
	Config struct {
		FSM               consensusfsm.ConsensusTiming `yaml:"fsm"`
		ToleratedOvertime time.Duration                `yaml:"toleratedOvertime"`
		Delay             time.Duration                `yaml:"delay"`
		ConsensusDBPath   string                       `yaml:"consensusDBPath"`
		// EnforceRoundLock binds this node's endorsements to its round lock.
		// Keep it enabled; disabling restores the legacy behaviour and is only
		// an operational escape hatch.
		EnforceRoundLock bool `yaml:"enforceRoundLock"`
		// RefuseLogsBloomMismatch withholds this node's PROPOSAL endorsement
		// from a proposal whose header logs bloom does not match the receipts
		// this node computed for it. Off by default. It is endorsement policy
		// only: block validation, commit and block sync are unchanged.
		RefuseLogsBloomMismatch bool `yaml:"refuseLogsBloomMismatch"`
	}
)

// DefaultConfig is the default config
var DefaultConfig = Config{
	FSM: consensusfsm.ConsensusTiming{
		UnmatchedEventTTL:            3 * time.Second,
		UnmatchedEventInterval:       100 * time.Millisecond,
		AcceptBlockTTL:               4 * time.Second,
		AcceptProposalEndorsementTTL: 2 * time.Second,
		AcceptLockEndorsementTTL:     2 * time.Second,
		CommitTTL:                    2 * time.Second,
		EventChanSize:                10000,
	},
	ToleratedOvertime: 2 * time.Second,
	Delay:             5 * time.Second,
	ConsensusDBPath:   "/var/data/consensus.db",
	EnforceRoundLock:  true,
	// RefuseLogsBloomMismatch is off by default
	RefuseLogsBloomMismatch: false,
}

// RollDPoS is Roll-DPoS consensus main entrance
type RollDPoS struct {
	cfsm                *consensusfsm.ConsensusFSM
	ctx                 RDPoSCtx
	startDelay          time.Duration
	ready               chan interface{}
	proposalMu          sync.Mutex
	proposals           *lru.Cache
	voteMu              sync.Mutex
	voteBroadcasts      *lru.Cache
	voteBroadcastCounts map[voteBroadcastBucket]int
	voteBroadcastTimes  map[voteBroadcastIdentity][]time.Time
	lastVoteSweep       time.Time
}

// Start starts RollDPoS consensus
func (r *RollDPoS) Start(ctx context.Context) error {
	if err := r.ctx.Start(ctx); err != nil {
		return errors.Wrap(err, "error when starting the roll dpos context")
	}
	if err := r.cfsm.Start(ctx); err != nil {
		return errors.Wrap(err, "error when starting the consensus FSM")
	}
	if _, err := r.cfsm.BackToPrepare(r.startDelay); err != nil {
		return err
	}
	close(r.ready)
	return nil
}

// Stop stops RollDPoS consensus
func (r *RollDPoS) Stop(ctx context.Context) error {
	if err := r.cfsm.Stop(ctx); err != nil {
		return errors.Wrap(err, "error when stopping the consensus FSM")
	}
	return errors.Wrap(r.ctx.Stop(ctx), "error when stopping the roll dpos context")
}

// HandleConsensusMsg handles incoming consensus message
func (r *RollDPoS) HandleConsensusMsg(msg *iotextypes.ConsensusMessage) error {
	if msg == nil {
		return errors.New("nil consensus message")
	}
	// Do not handle consensus message if the node is not active in consensus
	if !r.ctx.Active() {
		return nil
	}
	<-r.ready
	// Drop committed messages before decoding, like other stale consensus traffic.
	if msg.GetHeight() <= r.ctx.Chain().TipHeight() {
		return nil
	}
	consensusHeight := r.ctx.Height()
	switch {
	case consensusHeight == 0:
		log.Logger("consensus").Debug("consensus component is not ready yet")
		return nil
	case msg.Height < consensusHeight:
		log.Logger("consensus").Debug(
			"old consensus message",
			zap.Uint64("consensusHeight", consensusHeight),
			zap.Uint64("msgHeight", msg.Height),
		)
		return nil
	case msg.Height > consensusHeight+1:
		log.Logger("consensus").Debug(
			"future consensus message",
			zap.Uint64("consensusHeight", consensusHeight),
			zap.Uint64("msgHeight", msg.Height),
		)
		return nil
	}
	if err := checkProposalFooterEmpty(msg); err != nil {
		return err
	}
	// Votes are tiny and cheap to decode: parse, verify signature, and check
	// endorser eligibility once instead of running authenticateConsensusMessage
	// followed by a duplicate LoadProto + VerifyEndorsedDocument + CheckVoteEndorser.
	if pb := msg.GetVote(); pb != nil {
		en := &endorsement.Endorsement{}
		if err := en.LoadProto(msg.GetEndorsement()); err != nil {
			return err
		}
		vote := &ConsensusVote{}
		if err := vote.LoadProto(pb); err != nil {
			return err
		}
		if !endorsement.VerifyEndorsement(vote, en) {
			return errors.New("failed to verify signature in endorsement")
		}
		if err := r.ctx.CheckVoteEndorser(msg.Height, vote, en); err != nil {
			// Preserve the existing treatment of votes arriving after commit on
			// non-archive nodes, which cannot fork the preceding state anymore.
			if errors.Is(err, factory.ErrNotSupported) {
				log.L().Debug("failed to verify vote", zap.Error(err))
				return nil
			}
			return err
		}
		endorsedMessage := NewEndorsedConsensusMessage(msg.Height, vote, en)
		switch vote.Topic() {
		case PROPOSAL:
			r.cfsm.ProduceReceiveProposalEndorsementEvent(endorsedMessage)
		case LOCK:
			r.cfsm.ProduceReceiveLockEndorsementEvent(endorsedMessage)
		case COMMIT:
			r.cfsm.ProduceReceivePreCommitEndorsementEvent(endorsedMessage)
		}
		return nil
	}
	if err := r.authenticateConsensusMessage(msg); err != nil {
		return err
	}
	endorsedMessage := &EndorsedConsensusMessage{}
	if err := endorsedMessage.LoadProto(msg, r.ctx.BlockDeserializer()); err != nil {
		return errors.Wrapf(err, "failed to decode endorsed consensus message")
	}
	if !endorsement.VerifyEndorsedDocument(endorsedMessage) {
		return errors.New("failed to verify signature in endorsement")
	}
	en := endorsedMessage.Endorsement()
	switch consensusMessage := endorsedMessage.Document().(type) {
	case *blockProposal:
		if err := r.ctx.CheckBlockProposer(endorsedMessage.Height(), consensusMessage, en); err != nil {
			return errors.Wrap(err, "failed to verify block proposal")
		}
		r.cfsm.ProduceReceiveBlockEvent(endorsedMessage)
		return nil
	// TODO: response block by hash, requestBlock.BlockHash
	default:
		return errors.Errorf("Invalid consensus message type %+v", msg)
	}
}

// Calibrate called on receive a new block not via consensus
func (r *RollDPoS) Calibrate(height uint64) {
	r.ctx.RoundCalculator().warmNextEpochOnCommit(height)
	r.cfsm.Calibrate(height)
}

// ValidateBlockFooter validates the signatures in the block footer
func (r *RollDPoS) ValidateBlockFooter(blk *block.Block) error {
	height := blk.Height()
	roundCalc := r.ctx.RoundCalculator().Fork(r.ctx.Chain())
	round, err := roundCalc.NewRound(height, r.ctx.BlockInterval(height), blk.Timestamp(), nil)
	if err != nil {
		return err
	}
	if !round.IsDelegate(blk.ProducerAddress()) {
		return errors.Errorf(
			"block proposer %s is not a valid delegate",
			blk.ProducerAddress(),
		)
	}
	// Footer validation registers an already finalized block, not a proposal.
	if err := round.eManager.RegisterBlock(blk); err != nil {
		return err
	}
	blkHash := blk.HashBlock()
	type endorsementKey struct {
		endorser, signature string
		timestamp           time.Time
	}
	verified := make(map[endorsementKey]struct{})
	newest := make(map[string]time.Time)
	for _, en := range blk.Endorsements() {
		key := endorsementKey{en.Endorser().HexString(), string(en.Signature()), en.Timestamp()}
		// An old/new/old sequence must still fail with ErrExpiredEndorsement.
		if _, ok := verified[key]; ok && !newest[key.endorser].After(key.timestamp) {
			continue
		}
		if err := round.AddVoteEndorsement(
			NewConsensusVote(blkHash[:], COMMIT),
			en,
		); err != nil {
			return err
		}
		verified[key] = struct{}{}
		newest[key.endorser] = key.timestamp
	}
	if !round.EndorsedByMajority(blkHash[:], []ConsensusVoteTopic{COMMIT}) {
		return ErrInsufficientEndorsements
	}

	return nil
}

// Metrics returns RollDPoS consensus metrics
func (r *RollDPoS) Metrics() (scheme.ConsensusMetrics, error) {
	var metrics scheme.ConsensusMetrics
	height := r.ctx.Chain().TipHeight()
	round, err := r.ctx.RoundCalculator().NewRound(height+1, r.ctx.BlockInterval(height), r.ctx.Clock().Now(), nil)
	if err != nil {
		return metrics, errors.Wrap(err, "error when calculating round")
	}

	return scheme.ConsensusMetrics{
		LatestEpoch:         round.EpochNum(),
		LatestHeight:        height,
		LatestDelegates:     round.Delegates(),
		LatestBlockProducer: round.proposer,
	}, nil
}

// NumPendingEvts returns the number of pending events
func (r *RollDPoS) NumPendingEvts() int {
	return r.cfsm.NumPendingEvents()
}

// CurrentState returns the current state
func (r *RollDPoS) CurrentState() fsm.State {
	return r.cfsm.CurrentState()
}

// Activate activates or pauses the roll-DPoS consensus. When it is deactivated, the node will finish the current
// consensus round if it is doing the work and then return the initial state.
// An activation that fails leaves the node as it was.
func (r *RollDPoS) Activate(active bool) error {
	if err := r.ctx.Activate(active); err != nil {
		return err
	}
	// reactivate cfsm if the node is reactivated
	if _, err := r.cfsm.BackToPrepare(0); err != nil {
		log.L().Panic("Failed to reactivate cfsm", zap.Error(err))
	}
	return nil
}

// Active is true if the roll-DPoS consensus is active, or false if it is stand-by
func (r *RollDPoS) Active() bool {
	return r.ctx.Active() || r.cfsm.CurrentState() != consensusfsm.InitState
}

// UpdateProducerKeys refreshes the in-memory producer key set without restarting the node.
func (r *RollDPoS) UpdateProducerKeys(keys []crypto.PrivateKey) error {
	return r.ctx.UpdateProducerKeys(keys)
}

type (
	// BuilderConfig returns the configuration of the builder
	BuilderConfig struct {
		Chain              blockchain.Config
		Consensus          Config
		Scheme             string
		DardanellesUpgrade consensusfsm.DardanellesUpgrade
		WakeUpgrade        consensusfsm.WakeUpgrade
		DB                 db.Config
		Genesis            genesis.Genesis
		SystemActive       bool
	}

	// Builder is the builder for rollDPoS
	Builder struct {
		cfg BuilderConfig
		// TODO: we should use keystore in the future
		encodedAddr          string
		priKey               []crypto.PrivateKey
		chain                ChainManager
		blockDeserializer    *block.Deserializer
		broadcastHandler     scheme.Broadcast
		clock                clock.Clock
		rp                   *rolldpos.Protocol
		delegatesByEpochFunc NodesSelectionByEpochFunc
		proposersByEpochFunc NodesSelectionByEpochFunc
	}
)

// NewRollDPoSBuilder instantiates a Builder instance
func NewRollDPoSBuilder() *Builder {
	return &Builder{}
}

// SetConfig sets config
func (b *Builder) SetConfig(cfg BuilderConfig) *Builder {
	b.cfg = cfg
	return b
}

// SetPriKey sets the private key
func (b *Builder) SetPriKey(priKeys ...crypto.PrivateKey) *Builder {
	b.priKey = priKeys
	return b
}

// SetChainManager sets the blockchain APIs
func (b *Builder) SetChainManager(chain ChainManager) *Builder {
	b.chain = chain
	return b
}

// SetBlockDeserializer set block deserializer
func (b *Builder) SetBlockDeserializer(deserializer *block.Deserializer) *Builder {
	b.blockDeserializer = deserializer
	return b
}

// SetBroadcast sets the broadcast callback
func (b *Builder) SetBroadcast(broadcastHandler scheme.Broadcast) *Builder {
	b.broadcastHandler = broadcastHandler
	return b
}

// SetClock sets the clock
func (b *Builder) SetClock(clock clock.Clock) *Builder {
	b.clock = clock
	return b
}

// SetDelegatesByEpochFunc sets delegatesByEpochFunc
func (b *Builder) SetDelegatesByEpochFunc(
	delegatesByEpochFunc NodesSelectionByEpochFunc,
) *Builder {
	b.delegatesByEpochFunc = delegatesByEpochFunc
	return b
}

// SetProposersByEpochFunc sets proposersByEpochFunc
func (b *Builder) SetProposersByEpochFunc(
	proposersByEpochFunc NodesSelectionByEpochFunc,
) *Builder {
	b.proposersByEpochFunc = proposersByEpochFunc
	return b
}

// RegisterProtocol sets the rolldpos protocol
func (b *Builder) RegisterProtocol(rp *rolldpos.Protocol) *Builder {
	b.rp = rp
	return b
}

// Build builds a RollDPoS consensus module
func (b *Builder) Build() (*RollDPoS, error) {
	if b.chain == nil {
		return nil, errors.Wrap(ErrNewRollDPoS, "blockchain APIs is nil")
	}
	if b.broadcastHandler == nil {
		return nil, errors.Wrap(ErrNewRollDPoS, "broadcast callback is nil")
	}
	if b.clock == nil {
		b.clock = clock.New()
	}
	b.cfg.DB.DbPath = b.cfg.Consensus.ConsensusDBPath
	opts := []Option{
		WithRoundLockEnforcement(b.cfg.Consensus.EnforceRoundLock),
		WithLogsBloomCheck(b.cfg.Consensus.RefuseLogsBloomMismatch, b.cfg.Genesis.Blockchain),
		WithStartupAbstention(true),
	}
	// Premint forks a previous workingset to mint a block ahead of the committed chain tip.
	// That path needs ws.store.KVStore(), which is nil when a secondary erigon store is wired
	// (api nodes set HistoryIndexPath). Disable premint there so mint falls back to building
	// a workingset from scratch.
	if len(b.cfg.Chain.HistoryIndexPath) > 0 {
		opts = append(opts, WithPremintDisabled())
	}
	ctx, err := NewRollDPoSCtx(
		consensusfsm.NewConsensusConfig(b.cfg.Consensus.FSM, b.cfg.DardanellesUpgrade, b.cfg.WakeUpgrade, b.cfg.Genesis, b.cfg.Consensus.Delay),
		b.cfg.DB,
		b.cfg.SystemActive,
		b.cfg.Consensus.ToleratedOvertime,
		b.cfg.Genesis.TimeBasedRotation,
		b.chain,
		b.blockDeserializer,
		b.rp,
		b.broadcastHandler,
		b.delegatesByEpochFunc,
		b.proposersByEpochFunc,
		b.priKey,
		b.clock,
		b.cfg.Genesis.BeringBlockHeight,
		opts...,
	)
	if err != nil {
		return nil, errors.Wrap(err, "error when constructing consensus context")
	}
	cfsm, err := consensusfsm.NewConsensusFSM(ctx, b.clock)
	if err != nil {
		return nil, errors.Wrap(err, "error when constructing the consensus FSM")
	}
	return &RollDPoS{
		cfsm:       cfsm,
		ctx:        ctx,
		startDelay: b.cfg.Consensus.Delay,
		ready:      make(chan interface{}),
	}, nil
}

// proposalWireDocument hashes an already-normalized proposal protobuf.
// Full canonical validation still follows this ingress gate.
type proposalWireDocument struct{ proposal *iotextypes.BlockProposal }

func (d proposalWireDocument) Hash() ([]byte, error) {
	b, err := proto.Marshal(d.proposal)
	if err != nil {
		return nil, err
	}
	h := hash.Hash256b(b)
	return h[:], nil
}

func (r *RollDPoS) authenticateConsensusMessage(msg *iotextypes.ConsensusMessage) error {
	_, err := r.authenticateConsensusMessageWithDigest(msg)
	return err
}

func (r *RollDPoS) authenticateConsensusMessageWithDigest(msg *iotextypes.ConsensusMessage) ([]byte, error) {
	if len(msg.GetBlockProposal().GetBlock().GetBody().GetActions()) > maxLiveBlockActions {
		return nil, errors.New("too many live block actions")
	}
	en := &endorsement.Endorsement{}
	if err := en.LoadProto(msg.GetEndorsement()); err != nil {
		return nil, err
	}
	if proposal := msg.GetBlockProposal(); proposal != nil {
		var header block.Header
		if err := header.LoadFromBlockHeaderProto(proposal.GetBlock().GetHeader()); err != nil {
			return nil, err
		}
		if header.Height() != msg.Height {
			return nil, errors.New("block height different from expected")
		}
		if !header.VerifySignature() {
			return nil, errors.New("invalid block signature")
		}
		addr := en.Endorser().Address()
		if addr == nil {
			return nil, errors.New("failed to get address")
		}
		fork, err := r.ctx.Chain().Fork(header.PrevHash())
		if err != nil {
			return nil, errors.Wrap(errParentStateUnavailable, err.Error())
		}
		calc := r.ctx.RoundCalculator().Fork(fork)
		interval := r.ctx.BlockInterval(msg.Height)
		enProposer, enErr := calc.proposer(msg.Height, interval, en.Timestamp())
		headerProposer, headerErr := calc.proposer(msg.Height, interval, header.Timestamp())
		// A known signer mismatch is final, whatever the other lookup returned.
		if (enErr == nil && enProposer != addr.String()) || (headerErr == nil && headerProposer != header.ProducerAddress()) {
			return nil, errors.New("invalid block proposer")
		}
		if err := classifyProposerErrors(enErr, headerErr); err != nil {
			return nil, err
		}
		return verifyProposalEndorsement(proposal, &header, en)
	}
	if pb := msg.GetVote(); pb != nil {
		vote := &ConsensusVote{}
		if err := vote.LoadProto(pb); err != nil {
			return nil, err
		}
		if !endorsement.VerifyEndorsement(vote, en) {
			return nil, errors.New("failed to verify signature in endorsement")
		}
		return nil, r.ctx.CheckVoteEndorser(msg.Height, vote, en)
	}
	return nil, errors.New("unknown consensus message type")
}

// classifyProposerErrors reports a timestamp outside the round schedule, which
// is the message's fault, ahead of any parent-state lookup failure.
func classifyProposerErrors(errs ...error) error {
	var lookup error
	for _, err := range errs {
		switch {
		case err == nil:
		case errors.Is(err, errInvalidCurrentTime):
			return errors.New("invalid block proposer")
		case lookup == nil:
			lookup = err
		}
	}
	if lookup != nil {
		// Delegate or block-time lookups on the parent state failed.
		return errors.Wrap(errParentStateUnavailable, lookup.Error())
	}
	return nil
}

type prehashedDocument []byte

func (d prehashedDocument) Hash() ([]byte, error) { return d, nil }

// verifyProposalEndorsement checks the outer endorsement over the proposal,
// which binds the body to the signed header, and returns the exact verified
// digest so gossip admission can reuse it without re-marshaling. It reads no
// chain state and avoids cloning/walking the action body on the common path.
func verifyProposalEndorsement(proposal *iotextypes.BlockProposal, header *block.Header, en *endorsement.Endorsement) ([]byte, error) {
	// Rebuild only metadata. Header.Proto normalizes producer keys and drops
	// unknown fields; Footer.Proto also supplies the omitted empty footer.
	// No action deserializer may run before the outer signature is verified.
	var footer block.Footer
	if err := footer.ConvertFromBlockFooterPb(proposal.GetBlock().GetFooter()); err != nil {
		return nil, err
	}
	pb := &iotextypes.BlockProposal{Block: &iotextypes.Block{
		Header: header.Proto(), Footer: footer.Proto(),
		Body: &iotextypes.BlockBody{Actions: proposal.GetBlock().GetBody().GetActions()},
	}}
	var decoder endorsement.ProtoDecoder
	for _, raw := range proposal.GetEndorsements() {
		e, _, err := decoder.Decode(raw)
		if err != nil {
			return nil, err
		}
		pb.Endorsements = append(pb.Endorsements, e.Proto())
	}
	digest, err := (proposalWireDocument{pb}).Hash()
	if err != nil {
		return nil, err
	}
	if endorsement.VerifyEndorsement(prehashedDocument(digest), en) {
		return digest, nil
	}
	// Fallback only on verification failure: strip unknown fields from a cloned
	// body in case the canonical action decoder ignored them when signing.
	body := proto.Clone(pb.Block.Body).(*iotextypes.BlockBody)
	if discardProposalUnknownFields(body.ProtoReflect()) {
		pb.Block.Body = body
		strippedDigest, err := (proposalWireDocument{pb}).Hash()
		if err != nil {
			return nil, err
		}
		if endorsement.VerifyEndorsement(prehashedDocument(strippedDigest), en) {
			return strippedDigest, nil
		}
	}
	return nil, errors.New("failed to verify signature in endorsement")
}

// ValidateProposalBroadcast authenticates live consensus messages in the
// gossip validator. A replayed producer header with a substituted body is then
// neither relayed nor queued, and its linear hashing cost is paid on the
// parallel validator goroutines instead of the single consensus worker, where
// it would delay every honest proposal and vote queued behind it.
// Future messages use cached delegate membership until parent state is available.
func (r *RollDPoS) ValidateProposalBroadcast(msg *iotextypes.ConsensusMessage) error {
	if msg == nil || (msg.GetBlockProposal() == nil && msg.GetVote() == nil) {
		return errors.New("unknown consensus message type")
	}
	unknownBytes := len(msg.ProtoReflect().GetUnknown())
	if en := msg.GetEndorsement(); en != nil {
		unknownBytes += len(en.ProtoReflect().GetUnknown())
		if ts := en.GetTimestamp(); ts != nil {
			unknownBytes += len(ts.ProtoReflect().GetUnknown())
		}
	}
	if vote := msg.GetVote(); vote != nil {
		unknownBytes += len(vote.ProtoReflect().GetUnknown())
	}
	if unknownBytes > maxConsensusUnknownBytes {
		return errors.New("consensus unknown protobuf fields exceed byte budget")
	}
	tip := r.ctx.Chain().TipHeight()
	if msg.GetHeight() > tip && msg.GetHeight()-tip > 2 {
		return errors.New("consensus message height too far ahead")
	}
	if vote := msg.GetVote(); vote != nil {
		if proto.Size(msg) > maxConsensusVoteBytes {
			return errors.New("consensus vote too large")
		}
		if size := len(vote.GetBlockHash()); size != 0 && size != 32 {
			return errors.New("invalid consensus vote block hash length")
		}
	}
	select {
	case <-r.ready:
	default:
		return nil
	}
	// Standby nodes still relay gossip, so authenticate regardless of Active().
	if msg.GetVote() != nil {
		en := &endorsement.Endorsement{}
		if err := en.LoadProto(msg.GetEndorsement()); err != nil {
			return err
		}
		if tipTime, err := r.ctx.Chain().BlockProposeTime(tip); err == nil && !en.Timestamp().After(tipTime) {
			return errors.New("vote endorsement timestamp predates the tip block")
		}
		var err error
		if msg.GetHeight() == tip+1 {
			err = r.authenticateConsensusMessage(msg)
		}
		if msg.GetHeight() != tip+1 || errors.Is(err, errParentStateUnavailable) || errors.Is(err, factory.ErrNotSupported) {
			_, err = r.authenticateKnownDelegateBroadcast(msg)
		}
		if err != nil {
			return err
		}
		if en.Timestamp().After(r.ctx.Clock().Now().Add(maxFutureProposalTimestamp)) {
			return errors.New("vote endorsement timestamp is too far in the future")
		}
		return r.limitVoteBroadcast(msg, en)
	}
	if msg.GetHeight() > tip && msg.GetHeight()-tip == 2 {
		if err := checkProposalFooterEmpty(msg); err != nil {
			return err
		}
		digest, err := r.authenticateKnownDelegateBroadcast(msg)
		if err != nil {
			return err
		}
		return r.limitProposalBroadcast(msg, false, digest)
	}
	if msg.GetHeight() != tip+1 {
		return nil
	}
	if err := checkProposalFooterEmpty(msg); err != nil {
		return err
	}
	verifiedDigest, err := r.authenticateConsensusMessageWithDigest(msg)
	if errors.Is(err, errParentStateUnavailable) {
		// The parent may be the tip whose state is still being committed.
		// Leave that proposal to the worker once its state-independent checks
		// pass, so only a body endorsed by the endorser is relayed or queued.
		// A fabricated parent is dropped.
		var header block.Header
		en := &endorsement.Endorsement{}
		if header.LoadFromBlockHeaderProto(msg.GetBlockProposal().GetBlock().GetHeader()) == nil &&
			header.PrevHash() == r.ctx.Chain().TipHash() &&
			en.LoadProto(msg.GetEndorsement()) == nil {
			digest, err := verifyProposalEndorsement(msg.GetBlockProposal(), &header, en)
			if err != nil {
				return err
			}
			// Delegate membership is unverified while parent state is unavailable,
			// so charge a shared fallback bucket independent of signer identity.
			return r.limitProposalBroadcast(msg, false, digest)
		}
	}
	if err != nil {
		return err
	}
	return r.limitProposalBroadcast(msg, true, verifiedDigest)
}

// authenticateKnownDelegateBroadcast checks signatures without consulting parent
// state. Cached delegate membership is required when exact eligibility is unknown.
func (r *RollDPoS) authenticateKnownDelegateBroadcast(msg *iotextypes.ConsensusMessage) ([]byte, error) {
	en := &endorsement.Endorsement{}
	if err := en.LoadProto(msg.GetEndorsement()); err != nil {
		return nil, err
	}
	addr := en.Endorser().Address()
	if addr == nil || !r.ctx.RoundCalculator().IsKnownDelegate(addr.String()) {
		return nil, errors.New("unknown consensus delegate")
	}
	if pb := msg.GetVote(); pb != nil {
		vote := &ConsensusVote{}
		if err := vote.LoadProto(pb); err != nil {
			return nil, err
		}
		if !endorsement.VerifyEndorsement(vote, en) {
			return nil, errors.New("failed to verify signature in endorsement")
		}
		if en.Timestamp().After(r.ctx.Clock().Now().Add(maxFutureProposalTimestamp)) {
			return nil, errors.New("vote endorsement timestamp is too far in the future")
		}
		return nil, nil
	}
	proposal := msg.GetBlockProposal()
	if len(proposal.GetBlock().GetBody().GetActions()) > maxLiveBlockActions {
		return nil, errors.New("too many live block actions")
	}
	var header block.Header
	if err := header.LoadFromBlockHeaderProto(proposal.GetBlock().GetHeader()); err != nil {
		return nil, err
	}
	if header.Height() != msg.GetHeight() {
		return nil, errors.New("block height different from expected")
	}
	if !header.VerifySignature() {
		return nil, errors.New("invalid block signature")
	}
	return verifyProposalEndorsement(proposal, &header, en)
}

// limitVoteBroadcast tracks admissions in a sliding window. Each identity retains
// at most the per-bucket budget of timestamps; eviction releases its bookkeeping.
func (r *RollDPoS) limitVoteBroadcast(msg *iotextypes.ConsensusMessage, en *endorsement.Endorsement) error {
	vote := msg.GetVote()
	key := voteBroadcastIdentity{
		voteBroadcastBucket: voteBroadcastBucket{msg.GetHeight(), en.Endorser().HexString(), vote.GetTopic()},
		hasBlockHash:        len(vote.GetBlockHash()) != 0,
		timestampUnixNano:   en.Timestamp().UnixNano(),
	}
	copy(key.blockHash[:], vote.GetBlockHash())
	r.voteMu.Lock()
	defer r.voteMu.Unlock()
	now := r.ctx.Clock().Now()
	if r.voteBroadcasts == nil {
		r.voteBroadcastCounts = make(map[voteBroadcastBucket]int)
		r.voteBroadcastTimes = make(map[voteBroadcastIdentity][]time.Time)
		r.voteBroadcasts = lru.New(maxVoteBroadcasts)
		r.voteBroadcasts.OnEvicted = func(k lru.Key, _ interface{}) {
			identity := k.(voteBroadcastIdentity)
			bucket := identity.voteBroadcastBucket
			r.voteBroadcastCounts[bucket] -= len(r.voteBroadcastTimes[identity])
			if r.voteBroadcastCounts[bucket] == 0 {
				delete(r.voteBroadcastCounts, bucket)
			}
			delete(r.voteBroadcastTimes, identity)
		}
	}
	// Expiry is local ingress bookkeeping and does not affect chain state.
	// Prune the current identity eagerly, and sweep the full map periodically
	// (or when the bucket is at capacity) instead of O(N) scanning on every vote.
	if times := r.voteBroadcastTimes[key]; len(times) > 0 {
		i := 0
		for i < len(times) && now.Sub(times[i]) >= voteBroadcastWindow {
			i++
		}
		if i == len(times) {
			r.voteBroadcasts.Remove(key)
		} else if i > 0 {
			r.voteBroadcastCounts[key.voteBroadcastBucket] -= i
			r.voteBroadcastTimes[key] = times[i:]
		}
	}
	if r.lastVoteSweep.IsZero() || now.Before(r.lastVoteSweep) ||
		now.Sub(r.lastVoteSweep) >= voteDuplicateTTL ||
		r.voteBroadcastCounts[key.voteBroadcastBucket] >= maxVotesPerDelegateTopic {
		for identity, times := range r.voteBroadcastTimes {
			i := 0
			for i < len(times) && now.Sub(times[i]) >= voteBroadcastWindow {
				i++
			}
			if i == len(times) {
				r.voteBroadcasts.Remove(identity)
			} else if i > 0 {
				r.voteBroadcastCounts[identity.voteBroadcastBucket] -= i
				r.voteBroadcastTimes[identity] = times[i:]
			}
		}
		r.lastVoteSweep = now
	}
	times := r.voteBroadcastTimes[key]
	if len(times) > 0 && now.Sub(times[len(times)-1]) < voteDuplicateTTL {
		return scheme.ErrDuplicateConsensusBroadcast
	}
	if r.voteBroadcastCounts[key.voteBroadcastBucket] >= maxVotesPerDelegateTopic {
		return errors.Wrap(scheme.ErrDuplicateConsensusBroadcast, "too many consensus votes from delegate for topic at height")
	}
	r.voteBroadcastCounts[key.voteBroadcastBucket]++
	r.voteBroadcastTimes[key] = append(times, now)
	r.voteBroadcasts.Add(key, struct{}{})
	return nil
}

// Only authenticated proposals spend the bounded gossip budget. Use the
// endorsement round: a later proposer can re-propose an older block header.
func (r *RollDPoS) limitProposalBroadcast(msg *iotextypes.ConsensusMessage, proposerVerified bool, verifiedDigest []byte) error {
	var header block.Header
	if err := header.LoadFromBlockHeaderProto(msg.GetBlockProposal().GetBlock().GetHeader()); err != nil {
		return err
	}
	en := &endorsement.Endorsement{}
	if err := en.LoadProto(msg.GetEndorsement()); err != nil {
		return err
	}
	now := r.ctx.Clock().Now()
	if en.Timestamp().After(now.Add(maxFutureProposalTimestamp)) {
		// ChainService wraps broadcast validation errors with ErrConsensusProposalUnauthenticated.
		return errors.New("proposal endorsement timestamp too far in the future")
	}
	// Bound historical rounds before touching the LRU, without taking the
	// consensus context mutex on concurrent gossip validators.
	maxPastProposalAge := 4 * r.ctx.BlockInterval(msg.Height)
	if en.Timestamp().Before(now.Add(-maxPastProposalAge)) {
		return errors.New("proposal endorsement timestamp too far in the past")
	}
	fork, err := r.ctx.Chain().Fork(header.PrevHash())
	if err != nil {
		// The tip's state may be mid-commit, but its block timing is available.
		fork = r.ctx.Chain()
	}
	round, _, err := r.ctx.RoundCalculator().Fork(fork).RoundInfo(msg.Height, r.ctx.BlockInterval(msg.Height), en.Timestamp())
	roundKnown := err == nil
	if !roundKnown {
		round = 0
	}
	proposer := ""
	if proposerVerified {
		proposer = en.Endorser().HexString()
	} else if addr := en.Endorser().Address(); addr != nil && r.ctx.RoundCalculator().IsKnownDelegate(addr.String()) {
		// Known delegates keep their own bucket during the parent-state-unavailable
		// window (using cached epoch sets, without touching unavailable tip state)
		// so unverified throwaway keys cannot starve an honest proposal.
		proposer = en.Endorser().HexString()
	}
	key := struct {
		height     uint64
		round      uint32
		roundKnown bool
		proposer   string
	}{msg.Height, round, roundKnown, proposer}
	// Reuse the exact digest that passed signature verification (no re-marshal).
	digest := verifiedDigest
	if len(digest) == 0 {
		var err error
		if digest, err = verifyProposalEndorsement(msg.GetBlockProposal(), &header, en); err != nil {
			return err
		}
	}
	identity := append(append([]byte(nil), digest...), en.Endorser().Bytes()...)
	identity = binary.BigEndian.AppendUint64(identity, uint64(en.Timestamp().UTC().UnixNano()))
	proposalHash := hash.Hash256b(identity)
	r.proposalMu.Lock()
	defer r.proposalMu.Unlock()
	if r.proposals == nil {
		r.proposals = lru.New(256)
	}
	var hashes []hash.Hash256
	if value, ok := r.proposals.Get(key); ok {
		hashes = value.([]hash.Hash256)
	}
	for _, seen := range hashes {
		if seen == proposalHash {
			return nil
		}
	}
	if len(hashes) >= 2 {
		return errors.New("too many distinct proposals from proposer in this round")
	}
	r.proposals.Add(key, append(hashes, proposalHash))
	return nil
}

// checkProposalFooterEmpty rejects already-invalid proposal footers before
// their endorsements' public keys are parsed.
func checkProposalFooterEmpty(msg *iotextypes.ConsensusMessage) error {
	proposal := msg.GetBlockProposal()
	if proposal == nil {
		return nil
	}
	footer := proposal.GetBlock().GetFooter()
	if len(footer.GetEndorsements()) > 0 || (footer.GetTimestamp() != nil && !footer.GetTimestamp().AsTime().IsZero()) {
		return errors.New("block proposal must have an empty footer")
	}
	return nil
}

// ValidateBlockHeader authenticates live block ingress without decoding actions.
// The caller bounds the height to state for which the parent is available.
func (r *RollDPoS) ValidateBlockHeader(header *block.Header) error {
	calc := r.ctx.RoundCalculator().Fork(r.ctx.Chain())
	if calc.Proposer(header.Height(), r.ctx.BlockInterval(header.Height()), header.Timestamp()) != header.ProducerAddress() {
		return errors.New("invalid block proposer")
	}
	return nil
}

// discardProposalUnknownFields only walks protobufs; it never decodes actions.
func discardProposalUnknownFields(msg protoreflect.Message) bool {
	changed := len(msg.GetUnknown()) > 0
	msg.SetUnknown(nil)
	msg.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Message() == nil {
			return true
		}
		if fd.IsList() {
			list := v.List()
			for i := 0; i < list.Len(); i++ {
				if discardProposalUnknownFields(list.Get(i).Message()) {
					changed = true
				}
			}
		} else if !fd.IsMap() {
			if discardProposalUnknownFields(v.Message()) {
				changed = true
			}
		}
		return true
	})
	return changed
}
