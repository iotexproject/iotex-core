// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package dispatcher

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-pkgs/hash"
	goproto "github.com/iotexproject/iotex-proto/golang"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

type (
	// Config is the config for dispatcher
	Config struct {
		ActionChanSize    uint `yaml:"actionChanSize"`
		BlockChanSize     uint `yaml:"blockChanSize"`
		BlockSyncChanSize uint `yaml:"blockSyncChanSize"`
		BlockSyncLimit    uint `yaml:"blockSyncLimit"`
		ConsensusChanSize uint `yaml:"consensusChanSize"`
		MiscChanSize      uint `yaml:"miscChanSize"`
		// Deprecated: block-sync requests are now throttled by a per-peer token
		// bucket (see BlockSyncRequestBurst / BlockSyncRequestRefillPerSecond).
		// Retained for config compatibility; no longer read.
		ProcessSyncRequestInterval time.Duration `yaml:"processSyncRequestInterval"`
		AccountRateLimit           uint          `yaml:"accountRateLimit"`
		// BlockSyncRequestBurst is the per-peer burst of inbound block-sync
		// requests served before throttling; <=0 falls back to the default.
		BlockSyncRequestBurst int `yaml:"blockSyncRequestBurst"`
		// BlockSyncRequestRefillPerSecond refills each peer's block-sync request
		// bucket; <=0 falls back to the default.
		BlockSyncRequestRefillPerSecond float64 `yaml:"blockSyncRequestRefillPerSecond"`
	}
)

const (
	// maxActionsPerMessage bounds the per-element work one gossiped Actions
	// message can force in the pubsub validation goroutine. The message
	// batcher emits at most pkg/messagebatcher sizeLimit (1000) actions per
	// batch, so this leaves 2x headroom for legitimate traffic.
	maxActionsPerMessage = 2048

	// maxActionSyncHashes bounds the reflected unicasts one ActionSync request
	// can trigger on the single misc worker. actsync requests exactly one hash
	// per message (actsync/actionsync.go), so this is generous.
	maxActionSyncHashes = 64

	// syncRequestLimiterSize bounds the per-peer block-request throttle state:
	// the token buckets live in an LRU of this size, so a flood of distinct
	// (authenticated) peers cannot grow the map without bound.
	syncRequestLimiterSize = 4096

	// syncRequestBurst is the per-peer block-request burst. blockSyncer.sync()
	// splits the sync window into BufferSize/IntervalSize consecutive interval
	// requests (10 with the defaults) and may retry, so a bucket this size lets
	// an honest catch-up burst through in one round while still bounding a peer
	// that keeps asking. Each served request is additionally range-clamped in
	// ProcessSyncRequest, so egress per request is bounded too.
	syncRequestBurst = 30

	// syncRequestRefillPerSecond refills the per-peer bucket so sustained honest
	// sync (retried every 30s) keeps flowing while abusive volume is throttled.
	syncRequestRefillPerSecond = 5
)

var (
	// ErrMsgTooLarge is returned for an inbound message carrying more elements
	// than the node is willing to process.
	ErrMsgTooLarge = errors.New("message carries too many elements")

	// DefaultConfig is the default config
	DefaultConfig = Config{
		ActionChanSize:    5000,
		BlockChanSize:     1000,
		BlockSyncChanSize: 400,
		BlockSyncLimit:    2,
		ConsensusChanSize: 1000,
		MiscChanSize:      1000,
		AccountRateLimit:  100,

		ProcessSyncRequestInterval:      0, // deprecated, no longer read
		BlockSyncRequestBurst:           syncRequestBurst,
		BlockSyncRequestRefillPerSecond: syncRequestRefillPerSecond,
	}
)

// Dispatcher is used by peers, handles incoming block and header notifications and relays announcements of new blocks.
type Dispatcher interface {
	lifecycle.StartStopper

	// AddSubscriber adds to dispatcher
	AddSubscriber(uint32, Subscriber)
	// ValidateMessage validates the message
	ValidateMessage(proto.Message) (bool, error)
	// HandleBroadcast handles the incoming broadcast message. The transportation layer semantics is at least once.
	// That said, the handler is likely to receive duplicate messages.
	HandleBroadcast(context.Context, uint32, string, proto.Message)
	// HandleTell handles the incoming tell message. The transportation layer semantics is exact once. The sender is
	// given for the sake of replying the message
	HandleTell(context.Context, uint32, peer.AddrInfo, proto.Message)
}

var (
	requestMtc = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_dispatch_request",
			Help: "Dispatcher request counter.",
		},
		[]string{"method", "succeed"},
	)
	msgPanicMtc = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_dispatch_msg_panic",
			Help: "Inbound messages whose handler panicked and was recovered.",
		},
		[]string{"queue", "msgType"},
	)
)

func init() {
	prometheus.MustRegister(requestMtc)
	prometheus.MustRegister(msgPanicMtc)
}

type (
	VerificationFunc func(pm proto.Message) (string, error)

	// IotxDispatcher is the request and event dispatcher for iotx node.
	IotxDispatcher struct {
		lifecycle.Readiness
		lifecycle.Lifecycle
		// queue manager
		queueMgr    *msgQueueMgr
		lifecycleMu sync.Mutex
		stopped     bool
		// event stats
		eventAudit     map[iotexrpc.MessageType]int
		eventAuditLock sync.RWMutex
		// subscribers
		subscribers   map[uint32]Subscriber
		subscribersMU sync.RWMutex
		// per-peer token bucket throttling inbound block-sync requests
		syncRateLimiter  *RateLimiter
		ratelimiter      *RateLimiter
		verificationFunc VerificationFunc
	}

	message struct {
		ctx      context.Context
		chainID  uint32
		msg      proto.Message
		msgType  iotexrpc.MessageType
		peerInfo *peer.AddrInfo // peerInfo is only used for unicast message
		peer     string
	}
)

// NewDispatcher creates a new Dispatcher
func NewDispatcher(cfg Config, verificationFunc VerificationFunc) (Dispatcher, error) {
	syncBurst := cfg.BlockSyncRequestBurst
	if syncBurst <= 0 {
		syncBurst = syncRequestBurst
	}
	syncRefill := cfg.BlockSyncRequestRefillPerSecond
	if syncRefill <= 0 {
		syncRefill = syncRequestRefillPerSecond
	}
	d := &IotxDispatcher{
		subscribers:      make(map[uint32]Subscriber),
		syncRateLimiter:  NewRateLimiter(syncRequestLimiterSize, rate.Limit(syncRefill), syncBurst),
		eventAudit:       make(map[iotexrpc.MessageType]int),
		ratelimiter:      NewRateLimiter(100000, rate.Limit(cfg.AccountRateLimit), int(cfg.AccountRateLimit)),
		verificationFunc: verificationFunc,
	}
	queueMgr := newMsgQueueMgr(msgQueueConfig{
		actionChanSize: cfg.ActionChanSize,
		blockChanSize:  cfg.BlockChanSize,
		blockSyncSize:  cfg.BlockSyncChanSize,
		blockSyncLimit: cfg.BlockSyncLimit,
		consensusSize:  cfg.ConsensusChanSize,
		miscSize:       cfg.MiscChanSize,
	}, func(msg *message) {
		if !d.filter(msg) {
			return
		}
		d.dispatchMsg(msg)
	})
	d.queueMgr = queueMgr
	d.Lifecycle.Add(d.queueMgr)
	return d, nil
}

// AddSubscriber adds a subscriber to dispatcher
func (d *IotxDispatcher) AddSubscriber(
	chainID uint32,
	subscriber Subscriber,
) {
	d.subscribersMU.Lock()
	d.subscribers[chainID] = subscriber
	d.subscribersMU.Unlock()
}

// Start starts the dispatcher.
func (d *IotxDispatcher) Start(ctx context.Context) error {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if d.IsReady() || d.stopped {
		return lifecycle.ErrWrongState
	}
	log.L().Info("Starting dispatcher.")
	if err := d.OnStart(ctx); err != nil {
		return err
	}
	return d.TurnOn()
}

// Stop gracefully shuts down the dispatcher by stopping all handlers and waiting for them to finish.
func (d *IotxDispatcher) Stop(ctx context.Context) error {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if err := d.TurnOff(); err != nil {
		log.L().Warn("Dispatcher already in the process of shutting down.")
		return err
	}
	d.stopped = true
	log.L().Info("Dispatcher is shutting down.")
	return d.OnStop(ctx)
}

// EventQueueSize returns the event queue size
func (d *IotxDispatcher) EventQueueSize() map[string]int {
	res := make(map[string]int)
	for k, v := range d.queueMgr.queues {
		res[k] = len(v)
	}
	return res
}

// EventAudit returns the event audit map
func (d *IotxDispatcher) EventAudit() map[iotexrpc.MessageType]int {
	d.eventAuditLock.RLock()
	defer d.eventAuditLock.RUnlock()
	snapshot := make(map[iotexrpc.MessageType]int)
	maps.Copy(snapshot, d.eventAudit)
	return snapshot
}

func (d *IotxDispatcher) subscriber(chainID uint32) Subscriber {
	d.subscribersMU.RLock()
	defer d.subscribersMU.RUnlock()
	subscriber, ok := d.subscribers[chainID]
	if !ok {
		return nil
	}

	return subscriber
}

// ValidateMessage validates the message
func (d *IotxDispatcher) ValidateMessage(pMsg proto.Message) (bool, error) {
	return d.ValidatePeerMessage("", pMsg)
}

// ValidatePeerMessage validates an inbound gossip message with the authenticated
// libp2p publisher peer ID. Actions whose verificationFunc returns an empty key
// (e.g. EIP-8141 FrameTx prior to stateful PROOF/VERIFY authorization) are
// budgeted per authenticated peer rather than per unauthenticated claimed sender.
func (d *IotxDispatcher) ValidatePeerMessage(peer string, pMsg proto.Message) (bool, error) {
	rateKey := func(verifiedKey string) string {
		if verifiedKey != "" {
			return verifiedKey
		}
		if peer != "" {
			return "peer:" + peer
		}
		return ""
	}
	switch pb := pMsg.(type) {
	case *iotextypes.Action:
		sender, err := d.verificationFunc(pb)
		if err != nil {
			return true, err
		}
		return d.ratelimiter.Remainings(rateKey(sender)) == 0, nil
	case *iotextypes.Actions:
		actions := pb.GetActions()
		// bound the per-element work before doing any of it: every action below
		// costs a full secp256k1 recovery, inline in the pubsub validation
		// goroutine.
		if len(actions) > maxActionsPerMessage {
			return true, errors.Wrapf(ErrMsgTooLarge, "actions = %d, max %d", len(actions), maxActionsPerMessage)
		}
		counters := make(map[string]int, len(actions))
		for _, act := range actions {
			sender, err := d.verificationFunc(act)
			if err != nil {
				return true, err
			}
			counters[rateKey(sender)]++
		}
		for sender, count := range counters {
			if d.ratelimiter.Remainings(sender) < count {
				return true, nil
			}
		}
	}
	return false, nil
}

func (d *IotxDispatcher) queueMessage(msg *message) {
	subscriber := d.subscriber(msg.chainID)
	if subscriber == nil {
		log.L().Warn("chainID has not been registered in dispatcher.", zap.Uint32("chainID", msg.chainID))
		return
	}
	if !d.queueMgr.Queue(msg, subscriber) {
		return
	}
	d.updateEventAudit(msg.msgType)
}

func (d *IotxDispatcher) actionRateLimitKey(peer string, act *iotextypes.Action) (string, bool) {
	if pubKey := act.GetSenderPubKey(); len(pubKey) > 0 {
		return string(pubKey), true
	}
	if d.verificationFunc == nil {
		if peer != "" {
			return "peer:" + peer, true
		}
		return "", true
	}
	key, err := d.verificationFunc(act)
	if err != nil {
		return "", false
	}
	if key == "" && peer != "" {
		return "peer:" + peer, true
	}
	return key, true
}

// HandleBroadcast handles incoming broadcast message
func (d *IotxDispatcher) HandleBroadcast(ctx context.Context, chainID uint32, peer string, msgProto proto.Message) {
	if !d.IsReady() {
		return
	}
	msgType, err := goproto.GetTypeFromRPCMsg(msgProto)
	if err != nil {
		log.L().Warn("Unexpected msgType handled by HandleBroadcast.", zap.Any("msgType", msgType))
		return
	}
	switch actions := msgProto.(type) {
	case *iotextypes.Actions:
		if len(actions.GetActions()) > maxActionsPerMessage {
			log.L().Warn("Dropping oversized actions batch", zap.Int("actions", len(actions.GetActions())))
			return
		}
		for _, act := range actions.Actions {
			key, ok := d.actionRateLimitKey(peer, act)
			if !ok {
				requestMtc.WithLabelValues("RateLimitAction", "false").Inc()
				continue
			}
			// never block the pubsub delivery goroutine; drop actions over the per-sender rate
			if !d.ratelimiter.Allow(key) {
				requestMtc.WithLabelValues("RateLimitAction", "false").Inc()
				continue
			}
			msg := &message{
				ctx:     ctx,
				chainID: chainID,
				msg:     act,
				peer:    peer,
				msgType: msgType,
			}
			d.queueMessage(msg)
		}
		return
	case *iotextypes.Action:
		key, ok := d.actionRateLimitKey(peer, actions)
		if !ok || !d.ratelimiter.Allow(key) {
			requestMtc.WithLabelValues("RateLimitAction", "false").Inc()
			return
		}
	}
	msg := &message{
		ctx:     ctx,
		chainID: chainID,
		msg:     msgProto,
		peer:    peer,
		msgType: msgType,
	}
	d.queueMessage(msg)
}

// HandleTell handles incoming unicast message
func (d *IotxDispatcher) HandleTell(ctx context.Context, chainID uint32, peer peer.AddrInfo, msgProto proto.Message) {
	if !d.IsReady() {
		return
	}
	msgType, err := goproto.GetTypeFromRPCMsg(msgProto)
	if err != nil {
		log.L().Warn("Unexpected message handled by HandleTell.", zap.Error(err))
	}
	if msgType == iotexrpc.MessageType_CONSENSUS {
		log.L().Debug("Dropping consensus message received over unicast")
		return
	}
	cp := peer
	msg := &message{
		ctx:      ctx,
		chainID:  chainID,
		msg:      msgProto,
		peerInfo: &cp,
		peer:     cp.ID.String(),
		msgType:  msgType,
	}
	if actions, ok := msgProto.(*iotextypes.Actions); ok {
		if len(actions.GetActions()) > maxActionsPerMessage {
			log.L().Warn("Dropping oversized actions batch", zap.Int("actions", len(actions.GetActions())))
			return
		}
		for _, act := range actions.GetActions() {
			if !d.ratelimiter.Allow(cp.ID.String()) {
				requestMtc.WithLabelValues("RateLimitAction", "false").Inc()
				log.L().Debug("Dropping rate-limited action")
				continue
			}
			actionMsg := *msg
			actionMsg.msg = act
			d.queueMessage(&actionMsg)
		}
		return
	}
	if _, ok := msgProto.(*iotextypes.Action); ok {
		if !d.ratelimiter.Allow(cp.ID.String()) {
			requestMtc.WithLabelValues("RateLimitAction", "false").Inc()
			return
		}
	}
	d.queueMessage(msg)
}

func (d *IotxDispatcher) updateEventAudit(t iotexrpc.MessageType) {
	d.eventAuditLock.Lock()
	defer d.eventAuditLock.Unlock()
	d.eventAudit[t]++
}

func (d *IotxDispatcher) filter(msg *message) bool {
	if msg.msgType != iotexrpc.MessageType_BLOCK_REQUEST {
		return true
	}
	// Throttle block-sync requests with a per-peer token bucket. An honest
	// requester bursts a whole sync window (BufferSize/IntervalSize consecutive
	// interval requests) at once and is served; a peer that keeps asking beyond
	// the refill rate is dropped. The bucket size absorbs the honest burst, the
	// per-request range clamp in ProcessSyncRequest bounds egress per request,
	// and the limiter's LRU bounds the per-peer state.
	return d.syncRateLimiter.Allow(msg.peer)
}

func (d *IotxDispatcher) dispatchMsg(message *message) {
	subscriber := d.subscriber(message.chainID)
	if subscriber == nil {
		log.L().Warn("chainID has not been registered in dispatcher.", zap.Uint32("chainID", message.chainID))
		return
	}
	switch msg := message.msg.(type) {
	case *iotextypes.ConsensusMessage:
		if err := subscriber.HandleConsensusMsg(msg); err != nil {
			log.L().Warn("Failed to handle consensus message.", zap.Error(err))
		}
	case *iotextypes.Bundle:
		if err := subscriber.HandleBundle(message.ctx, msg); err != nil {
			requestMtc.WithLabelValues("AddBundle", "false").Inc()
			log.L().Warn("Failed to handle bundle message.", zap.Error(err))
		}
	case *iotextypes.Action:
		if err := subscriber.HandleAction(message.ctx, msg); err != nil {
			requestMtc.WithLabelValues("AddAction", "false").Inc()
			log.L().Warn("Handle action request error.", zap.Error(err))
		}
	case *iotextypes.Actions:
		for i := range msg.Actions {
			if err := subscriber.HandleAction(message.ctx, msg.Actions[i]); err != nil {
				requestMtc.WithLabelValues("AddAction", "false").Inc()
				log.L().Warn("Handle action request error.", zap.Error(err))
			}
		}
	case *iotextypes.Block:
		if err := subscriber.HandleBlock(withBlockDelivery(message.ctx, message.peerInfo == nil), message.peer, msg); err != nil {
			logBlockError := log.L().Error
			if message.peerInfo != nil {
				logBlockError = log.L().Debug
			}
			logBlockError("Fail to handle the block.", zap.String("peer", message.peer), zap.Uint64("height", msg.GetHeader().GetCore().GetHeight()), zap.String("error", boundedBlockError(err)))
		}
	case *iotextypes.NodeInfo:
		if err := subscriber.HandleNodeInfo(message.ctx, message.peer, msg); err != nil {
			log.L().Warn("Failed to handle node info message.", zap.Error(err))
		}
	case *iotexrpc.BlockSync:
		if message.peerInfo == nil {
			log.L().Warn("BlockSync message must be unicast.")
			return
		}
		if err := subscriber.HandleSyncRequest(message.ctx, *message.peerInfo, msg); err != nil {
			log.L().Debug("Failed to handle consensus message.", zap.Error(err))
		}
	case *iotextypes.NodeInfoRequest:
		if message.peerInfo == nil {
			log.L().Warn("NodeInfoRequest message must be unicast.")
			return
		}
		if err := subscriber.HandleNodeInfoRequest(message.ctx, *message.peerInfo, msg); err != nil {
			log.L().Warn("Failed to handle node info request message.", zap.Error(err))
		}
	case *iotextypes.ActionHash:
		if err := subscriber.HandleActionHash(message.ctx, hash.BytesToHash256(msg.Hash), message.peer); err != nil {
			log.L().Warn("Failed to handle action hash message.", zap.Error(err))
		}
	case *iotexrpc.ActionSync:
		if message.peerInfo == nil {
			log.L().Warn("ActionSync message must be unicast.")
			return
		}
		// each hash costs a pool lookup and, on a hit, a reflected unicast, all
		// on the single misc worker -- bound the reflection factor.
		if len(msg.Hashes) > maxActionSyncHashes {
			log.L().Warn("ActionSync message carries too many hashes.",
				zap.Int("hashes", len(msg.Hashes)),
				zap.Int("max", maxActionSyncHashes),
				zap.String("peer", message.peer))
			return
		}
		for _, h := range msg.Hashes {
			if err := subscriber.HandleActionRequest(message.ctx, *message.peerInfo, hash.BytesToHash256(h)); err != nil {
				log.L().Warn("Failed to handle action sync message.", zap.Error(err))
			}
		}
	default:
		msgType, _ := goproto.GetTypeFromRPCMsg(message.msg)
		log.L().Warn("Unexpected msgType handled by HandleBroadcast.", zap.Any("msgType", msgType))
	}
}
