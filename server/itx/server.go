// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"context"
	"fmt"
	"net/http"
	"net/http/pprof"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/api"
	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/dispatcher"
	"github.com/iotexproject/iotex-core/v2/p2p"
	"github.com/iotexproject/iotex-core/v2/pkg/ha"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/probe"
	"github.com/iotexproject/iotex-core/v2/pkg/routine"
	"github.com/iotexproject/iotex-core/v2/pkg/util/httputil"
	"github.com/iotexproject/iotex-core/v2/server/itx/nodestats"
)

// Server is the iotex server instance containing all components.
type Server struct {
	cfg                  config.Config
	rootChainService     *chainservice.ChainService
	chainservices        map[uint32]*chainservice.ChainService
	apiServers           map[uint32]*api.ServerV2
	p2pAgent             p2p.Agent
	dispatcher           dispatcher.Dispatcher
	nodeStats            *nodestats.NodeStats
	pauseMgr             *PauseMgr
	initializedSubChains map[uint32]bool
	mutex                sync.RWMutex
	producerKeysMu       sync.Mutex
	subModuleCancel      context.CancelFunc
}

// NewServer creates a new server. opts are forwarded to the chainservice
// builder; a production node passes none and is fully described by cfg.
// TODO clean up config, make root config contains network, dispatch and chainservice
func NewServer(cfg config.Config, opts ...chainservice.BuildOption) (*Server, error) {
	return newServer(cfg, false, opts...)
}

// NewInMemTestServer creates a test server in memory
func NewInMemTestServer(cfg config.Config, opts ...chainservice.BuildOption) (*Server, error) { // notest
	return newServer(cfg, true, opts...)
}

const (
	// _frameTxGossipPeerBurst and _frameTxGossipPeerRate bound per-peer prefix
	// verification calls in pubsub gossip validation before dropping excess
	// FrameTxs (ValidationIgnore).
	_frameTxGossipPeerBurst   = 8
	_frameTxGossipPeerRate    = rate.Limit(4)
	_frameTxGossipGlobalBurst = 128
	_frameTxGossipGlobalRate  = rate.Limit(64)

	// _frameTxGossipPeerFailRate and _frameTxGossipGlobalFailRate bound unpaid
	// failed prefix verifications per peer and globally across all peers. Valid
	// transactions never consume failure tokens. When remaining global failure
	// tokens fall below _frameTxGossipCleanPeerFailReserve, peers with recent
	// failures are throttled while clean peers (0 recent failures) and local
	// submissions continue to validate through _frameTxGossipMaxConcurrentChecks.
	_frameTxGossipPeerFailBurst        = 2
	_frameTxGossipPeerFailRate         = rate.Limit(1)
	_frameTxGossipGlobalFailBurst      = 24
	_frameTxGossipGlobalFailRate       = rate.Limit(12)
	_frameTxGossipCleanPeerFailReserve = 6.0
	_frameTxGossipRecentFailWindow     = 5 * time.Second
	_frameTxGossipMaxConcurrentChecks  = 8
)

type frameGossipOutcome uint8

const (
	frameGossipValid frameGossipOutcome = iota
	frameGossipBenignSkip
	frameGossipInvalid
)

type frameTxGossipValidator struct {
	chainID           uint32
	deserializer      *action.Deserializer
	peerLimiter       *dispatcher.RateLimiter
	globalLimiter     *rate.Limiter
	evalSem           chan struct{}
	failMu            sync.Mutex
	peerFailLimiter   *dispatcher.RateLimiter
	globalFailLimiter *rate.Limiter
	recentFailPeers   *lru.Cache
	seen              *lru.Cache
	approved          *lru.Cache
	validate          func(*action.SealedEnvelope) error
	deliverLocal      func(publisher string, batch *iotextypes.Actions)
}

func newFrameTxGossipValidator(chainID, evmNetworkID uint32, validate func(*action.SealedEnvelope) error) *frameTxGossipValidator {
	seen, _ := lru.New(4096)
	approved, _ := lru.New(4096)
	recentFails, _ := lru.New(4096)
	return &frameTxGossipValidator{
		chainID:           chainID,
		deserializer:      (&action.Deserializer{}).SetEvmNetworkID(evmNetworkID),
		peerLimiter:       dispatcher.NewRateLimiter(4096, _frameTxGossipPeerRate, _frameTxGossipPeerBurst),
		globalLimiter:     rate.NewLimiter(_frameTxGossipGlobalRate, _frameTxGossipGlobalBurst),
		evalSem:           make(chan struct{}, _frameTxGossipMaxConcurrentChecks),
		peerFailLimiter:   dispatcher.NewRateLimiter(4096, _frameTxGossipPeerFailRate, _frameTxGossipPeerFailBurst),
		globalFailLimiter: rate.NewLimiter(_frameTxGossipGlobalFailRate, _frameTxGossipGlobalFailBurst),
		recentFailPeers:   recentFails,
		seen:              seen,
		approved:          approved,
		validate:          validate,
	}
}

func (v *frameTxGossipValidator) isRecentFailingPeerLocked(peerKey string) bool {
	if v.recentFailPeers == nil {
		return false
	}
	raw, ok := v.recentFailPeers.Get(peerKey)
	if !ok {
		return false
	}
	ts, ok := raw.(time.Time)
	if !ok || time.Since(ts) > _frameTxGossipRecentFailWindow {
		v.recentFailPeers.Remove(peerKey)
		return false
	}
	return true
}

func (v *frameTxGossipValidator) canRunPrefixCheck(peerKey string) bool {
	if peerKey == "" || peerKey == "local" {
		return true
	}
	v.failMu.Lock()
	defer v.failMu.Unlock()
	if v.peerFailLimiter != nil && v.peerFailLimiter.Remainings(peerKey) < 1 {
		return false
	}
	if v.globalFailLimiter != nil && v.globalFailLimiter.Tokens() < _frameTxGossipCleanPeerFailReserve {
		if v.isRecentFailingPeerLocked(peerKey) {
			return false
		}
	}
	return true
}

func (v *frameTxGossipValidator) recordPrefixFailure(peerKey string) {
	v.failMu.Lock()
	defer v.failMu.Unlock()
	if v.peerFailLimiter != nil && peerKey != "" && peerKey != "local" {
		v.peerFailLimiter.Allow(peerKey)
	}
	if v.globalFailLimiter != nil {
		v.globalFailLimiter.Allow()
	}
	if v.recentFailPeers != nil && peerKey != "" && peerKey != "local" {
		v.recentFailPeers.Add(peerKey, time.Now())
	}
}

func isBenignFrameGossipSkipErr(err error) bool {
	return errors.Is(err, chainservice.ErrFrameTxAlreadySeen) ||
		errors.Is(err, action.ErrExistedInPool) ||
		errors.Is(err, action.ErrNonceTooLow) ||
		errors.Is(err, action.ErrTxPoolOverflow) ||
		errors.Is(err, action.ErrReplaceUnderpriced)
}

func (v *frameTxGossipValidator) validateOneFrameTx(forwardingPeer string, pb *iotextypes.Action) (txHash hash.Hash256, isFrameTx bool, outcome frameGossipOutcome) {
	if pb.GetEncoding() != iotextypes.Encoding_TX_CONTAINER {
		return hash.ZeroHash256, false, frameGossipValid
	}
	selp, err := v.deserializer.ActionToSealedEnvelope(pb)
	if err != nil {
		return hash.ZeroHash256, true, frameGossipInvalid
	}
	if selp.TxType() != action.FrameTxType {
		return hash.ZeroHash256, false, frameGossipValid
	}
	if v.chainID != 0 && selp.ChainID() != v.chainID {
		return hash.ZeroHash256, true, frameGossipInvalid
	}
	txHash, err = selp.Hash()
	if err != nil {
		return hash.ZeroHash256, true, frameGossipInvalid
	}
	// Deduplicate by inner transaction hash before spending any limiter or CPU.
	if v.seen != nil && v.seen.Contains(txHash) {
		return txHash, true, frameGossipBenignSkip
	}
	peerKey := forwardingPeer
	if peerKey == "" {
		peerKey = "local"
	}
	// Rate-limit by the direct forwarding libp2p peer (msg.ReceivedFrom), NOT
	// the self-signed publisher ID (msg.GetFrom()) which any attacker can forge
	// with throwaway keys.
	if peerKey != "local" && !v.peerLimiter.Allow(peerKey) {
		return txHash, true, frameGossipBenignSkip
	}
	// Avoid burning prefix CPU when the global accepted-FrameTx budget is already
	// exhausted, WITHOUT consuming a global token yet.
	if peerKey != "local" && v.globalLimiter.Tokens() < 1 {
		return txHash, true, frameGossipBenignSkip
	}
	// Bound concurrent prefix evaluations across goroutines and charge the
	// global/per-peer failure budget ONLY after validation actually fails.
	if v.evalSem != nil {
		v.evalSem <- struct{}{}
		defer func() { <-v.evalSem }()
	}
	if !v.canRunPrefixCheck(peerKey) {
		return txHash, true, frameGossipBenignSkip
	}
	if err := v.validate(selp); err != nil {
		if errors.Is(err, chainservice.ErrFrameTxAlreadySeen) || errors.Is(err, action.ErrExistedInPool) {
			if v.seen != nil {
				v.seen.Add(txHash, struct{}{})
			}
			return txHash, true, frameGossipBenignSkip
		}
		if isBenignFrameGossipSkipErr(err) {
			return txHash, true, frameGossipBenignSkip
		}
		v.recordPrefixFailure(peerKey)
		return txHash, true, frameGossipInvalid
	}
	// Consume global accepted budget ONLY for FrameTxs that passed validation.
	if peerKey != "local" && !v.globalLimiter.Allow() {
		return txHash, true, frameGossipBenignSkip
	}
	return txHash, true, frameGossipValid
}

// shouldIgnore returns true when msg should be ignored (ValidationIgnore).
// For *iotextypes.Actions batches:
//   - Clean batches (or batches where a FrameTx was benignly skipped as already
//     seen or over quota alongside at least one forwardable valid action) return
//     false (ValidationAccept) so co-batched ordinary transfers keep propagating
//     across hops while filterDeliveredBatch strips any unapproved FrameTx locally.
//   - Only batches containing a genuinely invalid FrameTx are contained via
//     ValidationIgnore (delivering any valid subset locally via v.deliverLocal).
func (v *frameTxGossipValidator) shouldIgnore(forwardingPeer string, msg proto.Message) bool {
	return v.shouldIgnoreWithPublisher("", forwardingPeer, msg)
}

func (v *frameTxGossipValidator) shouldIgnoreWithPublisher(publisher, forwardingPeer string, msg proto.Message) bool {
	if v == nil || v.validate == nil {
		return false
	}
	switch pb := msg.(type) {
	case *iotextypes.Action:
		txHash, isFrameTx, outcome := v.validateOneFrameTx(forwardingPeer, pb)
		if outcome != frameGossipValid {
			return true
		}
		if isFrameTx && v.seen != nil {
			v.seen.Add(txHash, struct{}{})
		}
		return false
	case *iotextypes.Actions:
		actions := pb.GetActions()
		if len(actions) == 0 {
			return false
		}
		validActions := make([]*iotextypes.Action, 0, len(actions))
		validFrameHashes := make([]hash.Hash256, 0)
		polluted := false
		for _, act := range actions {
			txHash, isFrameTx, outcome := v.validateOneFrameTx(forwardingPeer, act)
			switch outcome {
			case frameGossipInvalid:
				polluted = true
			case frameGossipBenignSkip:
				// Already-seen or over-quota FrameTx: strip from local delivery via
				// filterDeliveredBatch, but do NOT mark the batch polluted so
				// co-batched ordinary transfers keep forwarding across hops.
			case frameGossipValid:
				validActions = append(validActions, act)
				if isFrameTx {
					if v.seen != nil {
						v.seen.Add(txHash, struct{}{})
					}
					validFrameHashes = append(validFrameHashes, txHash)
				}
			}
		}
		if len(validActions) == 0 {
			return true
		}
		if polluted {
			// Deliver the clean subset locally, but return ValidationIgnore so
			// go-libp2p-pubsub does NOT re-broadcast a batch containing an invalid FrameTx.
			if v.deliverLocal != nil {
				v.deliverLocal(publisher, &iotextypes.Actions{Actions: validActions})
			}
			return true
		}
		if v.approved != nil {
			for _, txHash := range validFrameHashes {
				v.approved.Add(txHash, struct{}{})
			}
		}
		return false
	default:
		return false
	}
}

// filterDeliveredBatch removes skipped/unapproved FrameTxs from an inbound
// *iotextypes.Actions batch before delivery to dispatcher/actpool while leaving
// all non-FrameTx actions and approved FrameTxs intact.
func (v *frameTxGossipValidator) filterDeliveredBatch(pb *iotextypes.Actions) *iotextypes.Actions {
	if v == nil || pb == nil || len(pb.Actions) == 0 {
		return pb
	}
	var filtered []*iotextypes.Action
	changed := false
	for i, act := range pb.Actions {
		if act.GetEncoding() != iotextypes.Encoding_TX_CONTAINER {
			if changed {
				filtered = append(filtered, act)
			}
			continue
		}
		selp, err := v.deserializer.ActionToSealedEnvelope(act)
		if err != nil {
			if !changed {
				filtered = append(filtered, pb.Actions[:i]...)
				changed = true
			}
			continue
		}
		if selp.TxType() != action.FrameTxType {
			if changed {
				filtered = append(filtered, act)
			}
			continue
		}
		h, herr := selp.Hash()
		approved := herr == nil && v.approved != nil && v.approved.Contains(h)
		if approved {
			v.approved.Remove(h)
			if changed {
				filtered = append(filtered, act)
			}
		} else {
			if !changed {
				filtered = append(filtered, pb.Actions[:i]...)
				changed = true
			}
		}
	}
	if !changed {
		return pb
	}
	return &iotextypes.Actions{Actions: filtered}
}

func newActionBroadcastVerifier(evmNetworkID uint32, isHegotaPQ func() bool) func(proto.Message) (string, error) {
	actionDeserializer := (&action.Deserializer{}).SetEvmNetworkID(evmNetworkID)
	return func(msg proto.Message) (string, error) {
		// TODO: support more types of messages
		switch pb := msg.(type) {
		case *iotextypes.Action:
			// untrusted gossip: bound decimal fields before they are parsed
			if err := action.ValidateProtoDecimalLengths(pb); err != nil {
				return "", err
			}
			act, err := actionDeserializer.ActionToSealedEnvelope(pb)
			if err != nil {
				return "", err
			}
			if err := act.VerifySignature(); err != nil {
				return "", err
			}
			pubkey := act.SrcPubkey()
			if pubkey == nil {
				if act.TxType() == action.FrameTxType {
					if isHegotaPQ != nil && !isHegotaPQ() {
						return "", errors.Wrap(action.ErrInvalidAct, "frame tx is not enabled before Hegota PQ upgrade")
					}
					if act.SenderAddress() == nil {
						return "", errors.New("frame tx sender is nil")
					}
					// FrameTx sender is not authenticated until stateful PROOF/VERIFY
					// execution in actpool; return empty key so dispatcher budgets by
					// the authenticated libp2p publisher peer rather than claimed sender.
					return "", nil
				}
				return "", errors.New("public key is nil")
			}
			return string(pubkey.Bytes()), nil
		default:
			return "", nil
		}
	}
}

func newServer(cfg config.Config, testing bool, opts ...chainservice.BuildOption) (*Server, error) {
	// TODO: move to a separate package
	var cs *chainservice.ChainService
	// create dispatcher instance
	dispatcher, err := dispatcher.NewDispatcher(cfg.Dispatcher, newActionBroadcastVerifier(
		cfg.Chain.EVMNetworkID,
		func() bool {
			if cs == nil {
				return false
			}
			return cfg.Genesis.IsAtlantic(cs.Blockchain().TipHeight() + 1)
		},
	))
	if err != nil {
		return nil, errors.Wrap(err, "fail to create dispatcher")
	}
	frameGossip := newFrameTxGossipValidator(cfg.Chain.ID, cfg.Chain.EVMNetworkID, func(selp *action.SealedEnvelope) error {
		if cs == nil {
			return errors.New("chainservice not initialized")
		}
		return cs.ValidateFrameTxBroadcast(selp)
	})
	frameGossip.deliverLocal = func(publisher string, cleanBatch *iotextypes.Actions) {
		if len(cleanBatch.GetActions()) == 0 {
			return
		}
		dispatcher.HandleBroadcast(context.Background(), cfg.Chain.ID, publisher, cleanBatch)
	}

	var p2pAgent p2p.Agent
	switch cfg.Consensus.Scheme {
	case config.StandaloneScheme:
		p2pAgent = p2p.NewDummyAgent()
	default:
		validateInbound := func(publisher, forwardingPeer string, msg proto.Message) (bool, error) {
			if pb, ok := msg.(*iotextypes.ConsensusMessage); ok && cs != nil {
				if err := cs.ValidateConsensusBroadcast(pb); err != nil {
					if errors.Is(err, chainservice.ErrConsensusMessageCommitted) ||
						errors.Is(err, chainservice.ErrConsensusProposalUnauthenticated) ||
						errors.Is(err, scheme.ErrDuplicateConsensusBroadcast) {
						return true, nil
					}
					return false, err
				}
			}
			if pb, ok := msg.(*iotextypes.Block); ok {
				if cs == nil {
					return true, nil
				}
				if err := cs.ValidateBlockBroadcast(pb); err != nil {
					// Sync lag or a repeated header does not identify a bad publisher.
					// Ignore without queueing or relaying; sync can fetch the genuine body.
					if errors.Is(err, chainservice.ErrBlockParentUnavailable) || errors.Is(err, chainservice.ErrBlockAlreadySeen) {
						return true, nil
					}
					return false, err
				}
			}
			var (
				ignore bool
				err    error
			)
			if pv, ok := dispatcher.(interface {
				ValidatePeerMessage(string, proto.Message) (bool, error)
			}); ok {
				ignore, err = pv.ValidatePeerMessage(publisher, msg)
			} else {
				ignore, err = dispatcher.ValidateMessage(msg)
			}
			if err != nil || ignore {
				return ignore, err
			}
			if frameGossip.shouldIgnoreWithPublisher(publisher, forwardingPeer, msg) {
				return true, nil
			}
			return false, nil
		}
		handleBroadcast := func(ctx context.Context, chainID uint32, peer string, msg proto.Message) {
			if actions, ok := msg.(*iotextypes.Actions); ok {
				actions = frameGossip.filterDeliveredBatch(actions)
				if len(actions.GetActions()) == 0 {
					return
				}
				msg = actions
			}
			dispatcher.HandleBroadcast(ctx, chainID, peer, msg)
		}
		p2pAgent = p2p.NewAgent(
			cfg.Network,
			cfg.Chain.ID,
			cfg.Genesis.Hash(),
			func(msg proto.Message) (bool, error) {
				return validateInbound("", "", msg)
			},
			handleBroadcast,
			dispatcher.HandleTell,
			p2p.WithForwardingPeerBroadcastValidator(validateInbound),
			p2p.WithUnifiedTopicHelper(func(height uint64) bool {
				return height <= cfg.Genesis.WakeBlockHeight
			}),
			p2p.WithBundleEnabledOption(),
		)
	}
	chains := make(map[uint32]*chainservice.ChainService)
	apiServers := make(map[uint32]*api.ServerV2)
	builder := chainservice.NewBuilder(cfg, opts...)
	builder.SetP2PAgent(p2pAgent)
	rpcStats := nodestats.NewAPILocalStats()
	builder.SetRPCStats(rpcStats)
	if testing {
		cs, err = builder.BuildForTest()
	} else {
		cs, err = builder.Build()
	}
	if err != nil {
		return nil, errors.Wrap(err, "fail to create chain service")
	}
	nodeStats := nodestats.NewNodeStats(rpcStats, cs.BlockSync(), p2pAgent)
	pauseMgr := NewPauseMgr(cs.Blockchain(), cs)
	apiServer, err := cs.NewAPIServer(cfg.API, len(cfg.Chain.HistoryIndexPath) > 0)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create api server")
	}
	if apiServer != nil {
		apiServers[cs.ChainID()] = apiServer
		if err := cs.Blockchain().AddSubscriber(apiServer); err != nil {
			return nil, errors.Wrap(err, "failed to add api server as subscriber")
		}
	}
	chains[cs.ChainID()] = cs
	dispatcher.AddSubscriber(cs.ChainID(), cs)
	svr := Server{
		cfg:                  cfg,
		p2pAgent:             p2pAgent,
		dispatcher:           dispatcher,
		rootChainService:     cs,
		chainservices:        chains,
		apiServers:           apiServers,
		nodeStats:            nodeStats,
		pauseMgr:             pauseMgr,
		initializedSubChains: map[uint32]bool{},
	}
	// Setup sub-chain starter
	// TODO: sub-chain infra should use main-chain API instead of protocol directly
	return &svr, nil
}

// Start starts the server
func (s *Server) Start(ctx context.Context) (err error) {
	var started []func(context.Context) error
	cctx, cancel := context.WithCancel(ctx)
	s.subModuleCancel = cancel
	defer func() {
		if err == nil {
			return
		}
		cancel()
		for i := len(started) - 1; i >= 0; i-- {
			if stopErr := started[i](context.WithoutCancel(ctx)); stopErr != nil {
				log.L().Error("Failed to stop component after startup error.", zap.Error(stopErr))
			}
		}
	}()
	for id, cs := range s.chainServicesSnapshot() {
		if err := cs.Start(cctx); err != nil {
			return errors.Wrap(err, "error when starting blockchain")
		}
		started = append(started, cs.Stop)
		if as := s.APIServer(id); as != nil {
			if err := as.Start(cctx); err != nil {
				return errors.Wrapf(err, "failed to start api server for chain %d", id)
			}
			started = append(started, as.Stop)
		}
	}
	if err := s.p2pAgent.Start(cctx); err != nil {
		return errors.Wrap(err, "error when starting P2P agent")
	}
	started = append(started, s.p2pAgent.Stop)
	if err := s.dispatcher.Start(cctx); err != nil {
		return errors.Wrap(err, "error when starting dispatcher")
	}
	started = append(started, s.dispatcher.Stop)
	if err := s.nodeStats.Start(cctx); err != nil {
		return errors.Wrap(err, "error when starting node stats")
	}
	started = append(started, s.nodeStats.Stop)
	return nil
}

// Stop stops the server
func (s *Server) Stop(ctx context.Context) error {
	if s.subModuleCancel != nil {
		defer s.subModuleCancel()
	}
	if s.nodeStats != nil {
		if err := s.nodeStats.Stop(ctx); err != nil {
			return errors.Wrap(err, "error when stopping node stats")
		}
	}
	if err := s.p2pAgent.Stop(ctx); err != nil {
		// notest
		return errors.Wrap(err, "error when stopping P2P agent")
	}
	if err := s.dispatcher.Stop(ctx); err != nil {
		// notest
		return errors.Wrap(err, "error when stopping dispatcher")
	}
	for id, cs := range s.chainServicesSnapshot() {
		if as := s.APIServer(id); as != nil {
			if err := as.Stop(ctx); err != nil {
				return errors.Wrapf(err, "error when stopping api server")
			}
		}
		if err := cs.Stop(ctx); err != nil {
			return errors.Wrap(err, "error when stopping blockchain")
		}
	}
	return nil
}

// NewSubChainService creates a new chain service in this server.
func (s *Server) NewSubChainService(cfg config.Config) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	builder := chainservice.NewBuilder(cfg)
	cs, err := builder.SetP2PAgent(s.p2pAgent).BuildForSubChain()
	if err != nil {
		return err
	}
	s.chainservices[cs.ChainID()] = cs
	return nil
}

// StopChainService stops the chain service run in the server.
func (s *Server) StopChainService(ctx context.Context, id uint32) error {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	c, ok := s.chainservices[id]
	if !ok {
		return errors.New("Chain ID does not match any existing chains")
	}
	return c.Stop(ctx)
}

// Config returns the server's config
func (s *Server) Config() config.Config {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.cfg
}

// UpdateProducerKeys refreshes the root chain producer keys in memory and updates the cached config copy.
func (s *Server) UpdateProducerKeys(keys []crypto.PrivateKey) ([]string, error) {
	s.producerKeysMu.Lock()
	defer s.producerKeysMu.Unlock()
	return s.updateProducerKeys(keys)
}

func (s *Server) updateProducerKeys(keys []crypto.PrivateKey) ([]string, error) {
	if err := s.rootChainService.UpdateProducerKeys(keys); err != nil {
		return nil, err
	}

	encodedKeys := make([]string, 0, len(keys))
	addresses := make([]string, 0, len(keys))
	for _, key := range keys {
		encodedKeys = append(encodedKeys, key.HexString())
		addresses = append(addresses, key.PublicKey().Address().String())
	}

	s.mutex.Lock()
	s.cfg.Chain.ProducerPrivKey = strings.Join(encodedKeys, ",")
	s.mutex.Unlock()
	log.L().Info("Updated producer keys in memory.", zap.Strings("operatorAddresses", addresses))
	return addresses, nil
}

// P2PAgent returns the P2P agent
func (s *Server) P2PAgent() p2p.Agent {
	return s.p2pAgent
}

// ChainService returns the chainservice hold in Server with given id.
func (s *Server) ChainService(id uint32) *chainservice.ChainService {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.chainservices[id]
}

// APIServer returns the API Server hold in Server with given id.
func (s *Server) APIServer(id uint32) *api.ServerV2 {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.apiServers[id]
}

// Dispatcher returns the Dispatcher
func (s *Server) Dispatcher() dispatcher.Dispatcher {
	return s.dispatcher
}

// StartServer starts a node server
func StartServer(ctx context.Context, svr *Server, probeSvr *probe.Server, cfg config.Config) {
	if err := svr.Start(ctx); err != nil {
		log.L().Fatal("Failed to start server.", zap.Error(err))
		return
	}
	defer func() {
		if err := svr.Stop(context.Background()); err != nil {
			log.L().Panic("Failed to stop server.", zap.Error(err))
		}
	}()
	if h := cfg.Chain.StopAtHeight; h > 0 {
		// Start() only returns once the indexer catch-up has reached StopAtHeight
		// (blockdao caps CheckIndexer at it), so getting here means we are done.
		// Raise SIGTERM on ourselves rather than returning early: that reuses the
		// normal signal path, so ctx is cancelled, the deferred Stop() runs, and
		// the process exits 0 with the state DB closed cleanly — which is what
		// makes the resulting data dir usable as a checkpoint.
		log.L().Info("Reached stop-at-height, shutting down.", zap.Uint64("height", h))
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
			log.L().Error("Failed to signal self for stop-at-height shutdown.", zap.Error(err))
		}
	}
	if _, isGateway := cfg.Plugins[config.GatewayPlugin]; isGateway && cfg.API.ReadyDuration > 0 {
		// wait for a while to make sure the server is ready
		// The original intention was to ensure that all transactions that were not received during the restart were included in block, thereby avoiding inconsistencies in the state of the API node.
		log.L().Info("Waiting for server to be ready.", zap.Duration("duration", cfg.API.ReadyDuration))
		time.Sleep(cfg.API.ReadyDuration)
	}
	if err := svr.rootChainService.Blockchain().AddSubscriber(probeSvr); err != nil {
		log.L().Panic("Failed to add probe server as subscriber.", zap.Error(err))
	}
	if err := probeSvr.TurnOn(); err != nil {
		log.L().Panic("Failed to turn on probe server.", zap.Error(err))
	}
	log.L().Info("Server is ready.")

	if cfg.System.HeartbeatInterval > 0 {
		task := routine.NewRecurringTask(NewHeartbeatHandler(svr, cfg.Network).Log, cfg.System.HeartbeatInterval)
		if err := task.Start(ctx); err != nil {
			log.L().Panic("Failed to start heartbeat routine.", zap.Error(err))
		}
		defer func() {
			if err := task.Stop(ctx); err != nil {
				log.L().Panic("Failed to stop heartbeat routine.", zap.Error(err))
			}
		}()
	}

	var adminserv http.Server
	if cfg.System.HTTPAdminPort > 0 {
		mux := http.NewServeMux()
		log.RegisterLevelConfigMux(mux)
		haCtl := ha.New(svr.rootChainService.Consensus())
		mux.Handle("/ha", http.HandlerFunc(haCtl.Handle))
		mux.Handle("/debug/pprof/", http.HandlerFunc(pprof.Index))
		mux.Handle("/debug/pprof/cmdline", http.HandlerFunc(pprof.Cmdline))
		mux.Handle("/debug/pprof/profile", http.HandlerFunc(pprof.Profile))
		mux.Handle("/debug/pprof/symbol", http.HandlerFunc(pprof.Symbol))
		mux.Handle("/debug/pprof/trace", http.HandlerFunc(pprof.Trace))
		mux.Handle("/pause", http.HandlerFunc(svr.pauseMgr.HandlePause))
		mux.Handle("/unpause", http.HandlerFunc(svr.pauseMgr.HandleUnPause))
		mux.Handle("/producer-keys", NewProducerKeysAdmin(svr))

		// Bind the admin mux (which exposes /pause, /unpause, /producer-keys and
		// pprof) to the loopback interface only. Exposing these on an external
		// address lets any peer that can reach the admin port halt block
		// production with an unauthenticated POST to /pause.
		port := fmt.Sprintf("127.0.0.1:%d", cfg.System.HTTPAdminPort)
		adminserv = httputil.NewServer(port, mux)
		defer func() {
			if err := adminserv.Shutdown(ctx); err != nil {
				log.L().Error("Error when serving metrics data.", zap.Error(err))
			}
		}()
		go func() {
			runtime.SetMutexProfileFraction(1)
			runtime.SetBlockProfileRate(1)
			ln, err := httputil.LimitListener(adminserv.Addr)
			if err != nil {
				log.L().Error("Error when listen to profiling port.", zap.Error(err))
				return
			}
			if err := adminserv.Serve(ln); err != nil {
				log.L().Error("Error when serving performance profiling data.", zap.Error(err))
			}
		}()
	}

	<-ctx.Done()
	if probeSvr.IsReady() {
		if err := probeSvr.TurnOff(); err != nil {
			log.L().Panic("Failed to turn off probe server.", zap.Error(err))
		}
	}
}

func (s *Server) chainServicesSnapshot() map[uint32]*chainservice.ChainService {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	services := make(map[uint32]*chainservice.ChainService, len(s.chainservices))
	for id, cs := range s.chainservices {
		services[id] = cs
	}
	return services
}
