// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/cache"
	"github.com/iotexproject/go-pkgs/hash"
	goproto "github.com/iotexproject/iotex-proto/golang"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/routine"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
	"github.com/iotexproject/iotex-core/v2/server/itx/nodestats"
)

const (
	// Envelope limits allow bounded additive fields across protocol versions.
	maxEnvelopeUnknownBytes        = 1024
	maxEnvelopeOverheadBytes       = 4096
	maxDirectConsensusVoteBytes    = 4096
	maxDirectConsensusUnknownBytes = 512

	_successStr = "success"
	_failureStr = "failure"
	// _unknownMsgTypeLabel is the "message" label value recorded for any
	// message type outside the iotexrpc.MessageType enum
	_unknownMsgTypeLabel     = "unknown"
	_blockedPeerCacheSize    = 1024
	_blockedPeerTTL          = 30 * time.Minute
	_unicastLimiterCacheSize = 1024
	// _syncCreditTTL is how long the responses a BlockSync request asked for
	// may skip the unicast rate limit. It outlives blocksync's own pending
	// window (max(90s, 3 × interval) with the shipped 10s/30s intervals).
	_syncCreditTTL = 2 * time.Minute
	// _maxSyncCreditsPerPeer caps the outstanding credits for one peer. It
	// matches blocksync's per-peer bound: 4096 heights, two responses each.
	_maxSyncCreditsPerPeer = 8192
)

var (
	_p2pMsgCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_p2p_message_counter",
			Help: "P2P message stats",
		},
		// deliberately no per-peer label: peer identities are unbounded (a
		// libp2p identity is just a keypair), so the label set would be too.
		[]string{"protocol", "message", "direction", "status"},
	)
	_p2pMsgLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "iotex_p2p_message_latency",
			Help:    "message latency",
			Buckets: prometheus.LinearBuckets(0, 10, 200),
		},
		[]string{"protocol", "message", "status"},
	)
	// ErrAgentNotStarted is the error returned when p2p agent has not been started
	ErrAgentNotStarted = errors.New("p2p agent has not been started")
)

func init() {
	prometheus.MustRegister(_p2pMsgCounter)
	prometheus.MustRegister(_p2pMsgLatency)
}

// msgTypeLabel returns the "message" label value for a message type. Message
// types are read from remote peers' payloads before they are validated, so
// only values defined in the iotexrpc.MessageType enum keep their numeric
// label; everything else shares a single label value. This keeps the number
// of series in _p2pMsgCounter and _p2pMsgLatency bounded.
func msgTypeLabel(t iotexrpc.MessageType) string {
	if _, ok := iotexrpc.MessageType_name[int32(t)]; !ok {
		return _unknownMsgTypeLabel
	}
	return strconv.Itoa(int(t))
}

const (
	// TODO: the topic could be fine tuned
	_broadcastTopic             = "broadcast"
	_broadcastSubTopicConsensus = "_consensus"
	_broadcastSubTopicAction    = "_action"
	_broadcastSubBundle         = "_bundle"
	_unicastTopic               = "unicast"
	_numDialRetries             = 8
	_dialRetryInterval          = 2 * time.Second
)

type (
	// ValidateBroadcastInbound validates the inbound broadcast message
	ValidateBroadcastInbound func(proto.Message) (bool, error)

	// HandleBroadcastInbound handles broadcast message when agent listens it from the network
	HandleBroadcastInbound func(context.Context, uint32, string, proto.Message)

	// HandleUnicastInboundAsync handles unicast message when agent listens it from the network
	HandleUnicastInboundAsync func(context.Context, uint32, peer.AddrInfo, proto.Message)

	// Config is the config of p2p
	Config struct {
		Host           string   `yaml:"host"`
		Port           int      `yaml:"port"`
		ExternalHost   string   `yaml:"externalHost"`
		ExternalPort   int      `yaml:"externalPort"`
		BootstrapNodes []string `yaml:"bootstrapNodes"`
		MasterKey      string   `yaml:"masterKey"` // master key will be PrivateKey if not set.
		// RelayType is the type of P2P network relay. By default, the value is empty, meaning disabled. Two relay types
		// are supported: active, nat.
		RelayType         string              `yaml:"relayType"`
		ReconnectInterval time.Duration       `yaml:"reconnectInterval"`
		RateLimit         p2p.RateLimitConfig `yaml:"rateLimit"`
		EnableRateLimit   bool                `yaml:"enableRateLimit"`
		PrivateNetworkPSK string              `yaml:"privateNetworkPSK"`
		MaxPeers          int                 `yaml:"maxPeers"`
		MaxMessageSize    int                 `yaml:"maxMessageSize"`
		RpcMsgCacheSize   int                 `yaml:"rpcMsgCacheSize"`
		RpcDedupCacheSize int                 `yaml:"rpcDedupCacheSize"`
		// DisableNoise stops offering the classical /noise security protocol
		// (X25519 only), so that a peer or on-path attacker cannot steer the
		// unauthenticated security negotiation down to it. The node then only
		// offers /tls/1.0.0, which negotiates the X25519MLKEM768 hybrid
		// post-quantum key exchange with Go 1.24+ peers. This is a node-local
		// transport setting applied on restart; it needs no hardfork. Peers
		// that only speak /noise can no longer connect to this node.
		DisableNoise bool `yaml:"disableNoise"`
		// DirectConsensusListen is an optional TCP listen address ("host:port")
		// for 1-hop persistent-stream delivery of consensus votes/endorsements
		// among active delegates (block proposals remain on GossipSub). Empty by
		// default (disabled).
		// Security/rollout: plaintext TCP authenticated only by source IP (an
		// on-path observer can link a delegate to its IP); firewall this port to
		// configured peers. Older binaries reject unknown YAML keys on startup,
		// so upgrade before enabling and remove these keys before downgrading.
		DirectConsensusListen string `yaml:"directConsensusListen"`
		// DirectConsensusPeers lists "host:port" endpoints of other delegates'
		// DirectConsensusListen sockets for 1-hop vote fanout and inbound IP
		// allowlisting. Empty by default (disabled). Required whenever
		// DirectConsensusListen is non-empty.
		DirectConsensusPeers []string `yaml:"directConsensusPeers"`
	}

	// Agent is the agent to help the blockchain node connect into the P2P networks and send/receive messages
	Agent interface {
		lifecycle.StartStopper
		nodestats.StatsReporter
		// BroadcastOutbound sends a broadcast message to the whole network
		BroadcastOutbound(ctx context.Context, msg proto.Message) (err error)
		// UnicastOutbound sends a unicast message to the given address
		UnicastOutbound(_ context.Context, peer peer.AddrInfo, msg proto.Message) (err error)
		// Info returns agents' peer info.
		Info() (peer.AddrInfo, error)
		// Self returns the self network address
		Self() ([]multiaddr.Multiaddr, error)
		// ConnectedPeers returns the connected peers' info
		ConnectedPeers() ([]peer.AddrInfo, error)
		// BlockPeer blocks the peer in p2p layer
		BlockPeer(string)
	}

	dummyAgent struct{}

	agent struct {
		cfg                        Config
		chainID                    uint32
		topicSuffix                string
		validatorBroadcastInbound  ValidateBroadcastInbound
		caches                     *rpcCache
		dedup                      cache.LRUCache
		broadcastInboundHandler    HandleBroadcastInbound
		unicastInboundAsyncHandler HandleUnicastInboundAsync
		host                       *p2p.Host
		bootNodeAddr               []multiaddr.Multiaddr
		reconnectTimeout           time.Duration
		reconnectTask              *routine.RecurringTask
		qosMetrics                 *Qos
		unifiedTopic               atomic.Bool
		isUnifiedTopic             func(height uint64) bool
		enableBundleTopic          bool
		blockedPeersMu             sync.Mutex
		blockedPeers               map[string]time.Time
		unicastLimiterMu           sync.Mutex
		unicastPeerLimiters        cache.LRUCache
		unicastGlobalLimiter       *rate.Limiter
		// syncCredits holds, per peer, how many unicast messages may still
		// skip the rate limit because this node asked that peer for blocks.
		// Guarded by unicastLimiterMu.
		syncCredits         cache.LRUCache
		directMu            sync.RWMutex
		directMesh          *directConsensusMesh
		directConsensusSeen *consensusValidationCache
		asyncBroadcastCh    chan asyncBroadcastItem
		asyncBroadcastStop  context.CancelFunc
		asyncBroadcastWG    sync.WaitGroup
	}

	asyncBroadcastItem struct {
		topic string
		data  []byte
		sent  time.Time
	}

	syncCredit struct {
		remaining uint64
		expiry    time.Time
	}

	cacheValue struct {
		msgType   iotexrpc.MessageType
		message   proto.Message
		timestamp time.Time
	}

	Option func(*agent)
)

var WithUnifiedTopicHelper = func(isUnifiedTopic func(height uint64) bool) Option {
	return func(a *agent) {
		a.isUnifiedTopic = isUnifiedTopic
	}
}

// WithUnifiedTopicOption enables the unified topic for broadcast and unicast messages
var WithBundleEnabledOption = func() Option {
	return func(a *agent) {
		a.enableBundleTopic = true
	}
}

// DefaultConfig is the default config of p2p
var DefaultConfig = Config{
	Host:              "0.0.0.0",
	Port:              4689,
	ExternalHost:      "",
	ExternalPort:      4689,
	BootstrapNodes:    []string{},
	MasterKey:         "",
	RateLimit:         p2p.DefaultRatelimitConfig,
	ReconnectInterval: 150 * time.Second,
	EnableRateLimit:   true,
	PrivateNetworkPSK: "",
	MaxPeers:          30,
	MaxMessageSize:    p2p.DefaultConfig.MaxMessageSize,
	RpcMsgCacheSize:   10000,
	RpcDedupCacheSize: 40000,
	// keep offering /noise so that peers not speaking /tls/1.0.0 can connect
	DisableNoise:          false,
	DirectConsensusListen: "",
	DirectConsensusPeers:  []string{},
}

// NewDummyAgent creates a dummy p2p agent
func NewDummyAgent() Agent {
	return &dummyAgent{}
}

func (*dummyAgent) Start(context.Context) error {
	return nil
}

func (*dummyAgent) Stop(context.Context) error {
	return nil
}

func (*dummyAgent) BroadcastOutbound(ctx context.Context, msg proto.Message) error {
	return nil
}

func (*dummyAgent) UnicastOutbound(_ context.Context, peer peer.AddrInfo, msg proto.Message) error {
	return nil
}

func (*dummyAgent) Info() (peer.AddrInfo, error) {
	return peer.AddrInfo{}, nil
}

func (*dummyAgent) Self() ([]multiaddr.Multiaddr, error) {
	return nil, nil
}

func (*dummyAgent) ConnectedPeers() ([]peer.AddrInfo, error) {
	return nil, nil
}

func (*dummyAgent) BlockPeer(string) {
	return
}

func (*dummyAgent) BuildReport() string {
	return ""
}

// NewAgent instantiates a local P2P agent instance
func NewAgent(
	cfg Config,
	chainID uint32,
	genesisHash hash.Hash256,
	validateBroadcastInbound ValidateBroadcastInbound,
	broadcastHandler HandleBroadcastInbound,
	unicastHandler HandleUnicastInboundAsync,
	opts ...Option,
) Agent {
	log.L().Info("p2p agent", log.Hex("topicSuffix", genesisHash[22:]))
	a := &agent{
		cfg:     cfg,
		chainID: chainID,
		// Make sure the honest node only care the messages related the chain from the same genesis
		topicSuffix:               hex.EncodeToString(genesisHash[22:]), // last 10 bytes of genesis hash
		validatorBroadcastInbound: validateBroadcastInbound,
		blockedPeers:              make(map[string]time.Time),
		unicastPeerLimiters:       cache.NewThreadSafeLruCache(_unicastLimiterCacheSize),
		syncCredits:               cache.NewThreadSafeLruCache(_unicastLimiterCacheSize),
		// TODO: make the cache size configurable
		caches:                     newRPCCache(cfg.RpcMsgCacheSize),
		dedup:                      cache.NewThreadSafeLruCache(cfg.RpcDedupCacheSize),
		broadcastInboundHandler:    broadcastHandler,
		unicastInboundAsyncHandler: unicastHandler,
		reconnectTimeout:           cfg.ReconnectInterval,
		qosMetrics:                 NewQoS(time.Now(), 2*cfg.ReconnectInterval),
	}
	a.unifiedTopic.Store(true)
	for _, opt := range opts {
		opt(a)
	}
	if a.cfg.EnableRateLimit {
		globalAvg := a.cfg.RateLimit.GlobalUnicastAvg
		globalBurst := a.cfg.RateLimit.GlobalUnicastBurst
		if globalAvg <= 0 {
			globalAvg = p2p.DefaultRatelimitConfig.GlobalUnicastAvg
		}
		if globalBurst <= 0 {
			globalBurst = p2p.DefaultRatelimitConfig.GlobalUnicastBurst
		}
		a.unicastGlobalLimiter = rate.NewLimiter(rate.Limit(globalAvg), globalBurst)
	}
	return a
}

func (p *agent) duplicateActions(msg *iotexrpc.BroadcastMsg) bool {
	if !(msg.MsgType == iotexrpc.MessageType_ACTION || msg.MsgType == iotexrpc.MessageType_ACTIONS) {
		// for MessageType_ACTION and MessageType_ACTIONS:
		// duplicates will either be discarded by actpool, or constitute flooding attack, so stop forwarding
		// for other types of RPC message, could add specific policies later if needed
		return false
	}
	hash := hash.Hash160b(msg.MsgBody)
	if _, ok := p.dedup.Get(hash); ok {
		return true
	}
	p.dedup.Add(hash, 1)
	return false
}

// hostOptions returns the go-p2p host options derived from the agent config.
func (p *agent) hostOptions() []p2p.Option {
	opts := []p2p.Option{
		p2p.HostName(p.cfg.Host),
		p2p.Port(p.cfg.Port),
		p2p.Gossip(),
		p2p.SecureIO(),
		p2p.MasterKey(p.cfg.MasterKey),
		p2p.PrivateNetworkPSK(p.cfg.PrivateNetworkPSK),
		p2p.DHTProtocolID(p.chainID),
		p2p.DHTGroupID(p.chainID),
		p2p.WithMaxPeer(uint32(p.cfg.MaxPeers)),
		p2p.WithMaxMessageSize(p.cfg.MaxMessageSize),
	}
	if p.cfg.EnableRateLimit {
		opts = append(opts, p2p.WithRateLimit(p.cfg.RateLimit))
	}
	if p.cfg.ExternalHost != "" {
		opts = append(opts, p2p.ExternalHostName(p.cfg.ExternalHost))
		opts = append(opts, p2p.ExternalPort(p.cfg.ExternalPort))
	}
	if p.cfg.RelayType != "" {
		opts = append(opts, p2p.WithRelay(p.cfg.RelayType))
	}
	if p.cfg.DisableNoise {
		opts = append(opts, p2p.DisableNoise())
	}
	return opts
}

func (p *agent) Start(ctx context.Context) (err error) {
	ready := make(chan interface{})
	p2p.SetLogger(log.L())
	if p.cfg.DisableNoise {
		log.L().Info("p2p security transport options", zap.Bool("disableNoise", p.cfg.DisableNoise))
	}
	host, err := p2p.NewHost(ctx, p.hostOptions()...)
	if err != nil {
		return errors.Wrap(err, "error when instantiating Agent host")
	}

	defer func() {
		close(ready)
		if err != nil {
			p.stopDirectConsensus()
			if p.reconnectTask != nil {
				if stopErr := p.reconnectTask.Stop(ctx); stopErr != nil {
					log.L().Warn("error when stopping reconnect task", zap.Error(stopErr))
				}
			}
			if closeErr := host.Close(); closeErr != nil {
				log.L().Warn("error when closing Agent host", zap.Error(closeErr))
			}
			p.host = nil
			p.bootNodeAddr = nil
			p.reconnectTask = nil
		}
	}()

	broadcastValidator := func(ctx context.Context, pid peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		return p.validateBroadcast(ctx, pid, msg, host.HostIdentity(), nil)
	}
	// only consensus messages are published on the consensus topic (see messageTopic)
	consensusValidator := func(ctx context.Context, pid peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		return p.validateBroadcast(ctx, pid, msg, host.HostIdentity(), isConsensusTopicMsgType)
	}
	broadcastHandler := func(ctx context.Context, pid peer.ID, data []byte) (err error) {
		// Blocking handling the broadcast message until the agent is started
		<-ready
		if pid.String() == host.HostIdentity() {
			return nil
		}
		return p.handleBroadcast(ctx, pid, data)
	}

	// Initialize the shared vote validation cache before subscribing to
	// GossipSub so early consensus votes arriving during startup cannot be
	// delivered twice across GossipSub and the direct mesh.
	enableDirectMesh := p.cfg.DirectConsensusListen != "" || len(p.cfg.DirectConsensusPeers) > 0
	if enableDirectMesh {
		p.directMu.Lock()
		p.directConsensusSeen = newConsensusValidationCache(_directMeshSeenCacheSize, _directMeshValidationTTL)
		p.directMu.Unlock()
	}

	// default topics
	if err := host.AddBroadcastPubSub(
		ctx,
		_broadcastTopic+p.topicSuffix,
		broadcastValidator, broadcastHandler); err != nil {
		return errors.Wrap(err, "error when adding broadcast pubsub")
	}
	// add consensus topic. It carries a dedicated validator that, on top of the
	// chain-ID and structural checks, rejects any non-CONSENSUS message type:
	// without one, consensus gossip would skip those checks entirely and land
	// straight on the single consensus worker.
	if err := host.AddBroadcastPubSub(
		ctx,
		_broadcastTopic+_broadcastSubTopicConsensus+p.topicSuffix,
		consensusValidator, broadcastHandler); err != nil {
		return errors.Wrap(err, "error when adding broadcast pubsub")
	}
	// add action topic
	if err := host.AddBroadcastPubSub(
		ctx,
		_broadcastTopic+_broadcastSubTopicAction+p.topicSuffix,
		broadcastValidator, broadcastHandler); err != nil {
		return errors.Wrap(err, "error when adding broadcast pubsub")
	}
	if p.enableBundleTopic {
		// add bundle topic
		if err := host.AddBroadcastPubSub(
			ctx,
			_broadcastTopic+_broadcastSubBundle+p.topicSuffix,
			broadcastValidator,
			broadcastHandler,
		); err != nil {
			return errors.Wrap(err, "error when adding bundle broadcast pubsub")
		}
	}
	if err := host.AddUnicastPubSub(_unicastTopic+p.topicSuffix, func(ctx context.Context, peerInfo peer.AddrInfo, data []byte) (err error) {
		// Blocking handling the unicast message until the agent is started
		<-ready
		return p.handleUnicastInbound(ctx, peerInfo, data)
	}); err != nil {
		return errors.Wrap(err, "error when adding unicast pubsub")
	}

	// create boot nodes list except itself
	hostName := host.HostIdentity()
	for _, bootstrapNode := range p.cfg.BootstrapNodes {
		bootAddr := multiaddr.StringCast(bootstrapNode)
		if !strings.Contains(bootAddr.String(), hostName) {
			p.bootNodeAddr = append(p.bootNodeAddr, bootAddr)
		}
	}
	if err := host.AddBootstrap(p.bootNodeAddr); err != nil {
		return err
	}
	host.JoinOverlay()
	p.host = host

	// connect to bootstrap nodes
	if err := p.connectBootNode(ctx); err != nil {
		log.L().Error("fail to connect bootnode", zap.Error(err))
		return err
	}
	if err := p.host.AdvertiseAsync(); err != nil {
		return err
	}
	if err := p.host.FindPeersAsync(); err != nil {
		return err
	}

	if enableDirectMesh {
		mesh := newDirectConsensusMesh(
			p.cfg.DirectConsensusListen,
			p.cfg.ExternalHost,
			p.cfg.DirectConsensusPeers,
			p.cfg.MaxMessageSize,
			func(mCtx context.Context, remoteAddr string, data []byte) directFrameStatus {
				<-ready
				return p.handleDirectConsensus(mCtx, remoteAddr, data)
			},
		)
		mesh.isPeerBlocked = func(remoteAddr string) bool {
			peerID, remoteHost := directMeshPeerID(remoteAddr)
			return p.isPeerBlocked(peerID) || p.isPeerBlocked(remoteAddr) || p.isPeerBlocked(remoteHost)
		}
		if err = mesh.Start(ctx); err != nil {
			return err
		}
		asyncCtx, asyncCancel := context.WithCancel(context.Background())
		asyncCh := make(chan asyncBroadcastItem, 512)
		p.directMu.Lock()
		p.directMesh = mesh
		p.asyncBroadcastCh = asyncCh
		p.asyncBroadcastStop = asyncCancel
		p.directMu.Unlock()

		p.asyncBroadcastWG.Add(1)
		go func() {
			defer p.asyncBroadcastWG.Done()
			for {
				select {
				case <-asyncCtx.Done():
					return
				case item := <-asyncCh:
					if bErr := host.Broadcast(asyncCtx, item.topic, item.data); bErr != nil {
						_p2pMsgCounter.WithLabelValues(
							"broadcast",
							msgTypeLabel(iotexrpc.MessageType_CONSENSUS),
							"out",
							_failureStr,
						).Inc()
						p.qosMetrics.updateSendBroadcast(item.sent, false)
						log.L().Warn("async consensus gossip broadcast failed",
							zap.String("topic", item.topic),
							zap.Error(bErr))
					} else {
						p.qosMetrics.updateSendBroadcast(item.sent, true)
					}
				}
			}
		}()
	}

	// check network connectivity every 60 blocks, and reconnect in case of disconnection
	p.reconnectTask = routine.NewRecurringTask(p.reconnect, p.reconnectTimeout)
	return p.reconnectTask.Start(ctx)
}

func (p *agent) stopDirectConsensus() {
	p.directMu.Lock()
	stop := p.asyncBroadcastStop
	mesh := p.directMesh
	p.asyncBroadcastStop = nil
	p.asyncBroadcastCh = nil
	p.directMesh = nil
	p.directConsensusSeen = nil
	p.directMu.Unlock()

	if stop != nil {
		stop()
		p.asyncBroadcastWG.Wait()
	}
	if mesh != nil {
		if err := mesh.Stop(); err != nil {
			log.L().Warn("error when stopping direct consensus mesh", zap.Error(err))
		}
	}
}

func (p *agent) Stop(ctx context.Context) error {
	if p.host == nil {
		return ErrAgentNotStarted
	}
	log.L().Info("p2p is shutting down.", zap.Error(ctx.Err()))
	p.stopDirectConsensus()
	if p.reconnectTask != nil {
		if err := p.reconnectTask.Stop(ctx); err != nil {
			return err
		}
	}
	if err := p.host.Close(); err != nil {
		return errors.Wrap(err, "error when closing Agent host")
	}
	return nil
}

func (p *agent) BroadcastOutbound(ctx context.Context, msg proto.Message) (err error) {
	_, span := tracer.NewSpan(ctx, "Agent.BroadcastOutbound")
	defer span.End()

	host := p.host
	if host == nil {
		return ErrAgentNotStarted
	}
	var msgType iotexrpc.MessageType
	var msgBody []byte
	defer func() {
		status := _successStr
		if err != nil {
			status = _failureStr
		}
		_p2pMsgCounter.WithLabelValues(
			"broadcast",
			msgTypeLabel(msgType),
			"out",
			status,
		).Inc()
	}()
	msgType, msgBody, err = convertAppMsg(msg)
	if err != nil {
		return
	}
	broadcast := iotexrpc.BroadcastMsg{
		ChainId:   p.chainID,
		PeerId:    host.HostIdentity(),
		MsgType:   msgType,
		MsgBody:   msgBody,
		Timestamp: timestamppb.Now(),
	}
	data, err := proto.Marshal(&broadcast)
	if err != nil {
		err = errors.Wrap(err, "error when marshaling broadcast message")
		return
	}
	t := time.Now()
	topic := p.messageTopic(msgType)
	if msgType == iotexrpc.MessageType_CONSENSUS && isDirectConsensusVote(msg) {
		p.directMu.RLock()
		mesh := p.directMesh
		asyncCh := p.asyncBroadcastCh
		if mesh != nil {
			if dropped := mesh.Broadcast(data); dropped > 0 {
				log.L().Warn("direct consensus mesh dropped queued frames due to slow peers", zap.Int("dropped", dropped))
			}
			// Publish votes to GossipSub asynchronously for non-validator full
			// nodes so libp2p pubsub backpressure never stalls the consensus FSM.
			if asyncCh != nil {
				item := asyncBroadcastItem{topic: topic, data: data, sent: t}
				select {
				case asyncCh <- item:
				default:
					_p2pMsgCounter.WithLabelValues("broadcast", msgTypeLabel(msgType), "out", "dropped").Inc()
					p.qosMetrics.updateSendBroadcast(t, false)
					log.L().Warn("async consensus gossip queue full, dropping oldest message")
					select {
					case <-asyncCh:
					default:
					}
					select {
					case asyncCh <- item:
					default:
						_p2pMsgCounter.WithLabelValues("broadcast", msgTypeLabel(msgType), "out", "dropped").Inc()
						err = errors.New("async consensus gossip queue full")
					}
				}
				p.directMu.RUnlock()
				recordTraffic(trafficBroadcast, trafficOut, msgType, len(data))
				return
			}
		}
		p.directMu.RUnlock()
	}
	if err = host.Broadcast(ctx, topic, data); err != nil {
		err = errors.Wrapf(err, "error when sending broadcast message to topic %s", topic)
		p.qosMetrics.updateSendBroadcast(t, false)
		return
	}
	p.qosMetrics.updateSendBroadcast(t, true)
	recordTraffic(trafficBroadcast, trafficOut, msgType, len(data))
	return
}

func isConsensusTopicMsgType(msgType iotexrpc.MessageType) bool {
	return msgType == iotexrpc.MessageType_CONSENSUS
}

// isDirectConsensusVote reports whether msg is a RollDPoS consensus vote
// (endorsement). Block proposals stay on GossipSub so large proposals do not
// saturate delegate uplinks or delay consensus votes.
func isDirectConsensusVote(msg proto.Message) bool {
	cm, ok := msg.(*iotextypes.ConsensusMessage)
	if !ok || cm == nil {
		return false
	}
	_, isVote := cm.Msg.(*iotextypes.ConsensusMessage_Vote)
	return isVote
}

// validDirectConsensusVoteSize bounds the encoded vote size and unknown
// protobuf fields before consulting the shared canonical-vote cache so a
// padded copy cannot ride on a cached validation result of a clean copy.
func validDirectConsensusVoteSize(msg proto.Message) bool {
	cm, ok := msg.(*iotextypes.ConsensusMessage)
	if !ok || cm == nil {
		return false
	}
	if proto.Size(cm) > maxDirectConsensusVoteBytes {
		return false
	}
	unknown := len(cm.ProtoReflect().GetUnknown())
	if v := cm.GetVote(); v != nil {
		unknown += len(v.ProtoReflect().GetUnknown())
	}
	if end := cm.GetEndorsement(); end != nil {
		unknown += len(end.ProtoReflect().GetUnknown())
		if ts := end.GetTimestamp(); ts != nil {
			unknown += len(ts.ProtoReflect().GetUnknown())
		}
	}
	return unknown <= maxDirectConsensusUnknownBytes
}

// directConsensusVoteKey computes a canonical key over the signed inner
// consensus vote fields so re-wrapping the same vote in a fresh BroadcastMsg
// envelope (with different Timestamp or PeerId) still hits the same cache
// entry across direct mesh and GossipSub.
func directConsensusVoteKey(msg proto.Message) hash.Hash256 {
	cm := msg.(*iotextypes.ConsensusMessage)
	vote := cm.GetVote()
	en := cm.GetEndorsement()
	h := sha256.New()
	var buf [8]byte
	writeUint64 := func(v uint64) {
		binary.BigEndian.PutUint64(buf[:], v)
		_, _ = h.Write(buf[:])
	}
	writeBytes := func(b []byte) {
		writeUint64(uint64(len(b)))
		_, _ = h.Write(b)
	}
	writeUint64(cm.GetHeight())
	if vote != nil {
		writeUint64(uint64(vote.GetTopic()))
		writeBytes(vote.GetBlockHash())
	} else {
		writeUint64(0)
		writeBytes(nil)
	}
	if en != nil {
		if ts := en.GetTimestamp(); ts != nil {
			writeUint64(uint64(ts.GetSeconds()))
			writeUint64(uint64(ts.GetNanos()))
		} else {
			writeUint64(0)
			writeUint64(0)
		}
		writeBytes(en.GetEndorser())
		writeBytes(en.GetSignature())
	}
	var out hash.Hash256
	h.Sum(out[:0])
	return out
}

func (p *agent) messageTopic(msgType iotexrpc.MessageType) string {
	defaultTopic := _broadcastTopic + p.topicSuffix
	switch msgType {
	case iotexrpc.MessageType_ACTION, iotexrpc.MessageType_ACTIONS:
		// TODO: can be removed after wake activated
		if p.unifiedTopic.Load() {
			return defaultTopic
		}
		return _broadcastTopic + _broadcastSubTopicAction + p.topicSuffix
	case iotexrpc.MessageType_BUNDLE:
		return _broadcastTopic + _broadcastSubBundle + p.topicSuffix
	case iotexrpc.MessageType_CONSENSUS:
		// TODO: can be removed after wake activated
		if p.unifiedTopic.Load() {
			return defaultTopic
		}
		return _broadcastTopic + _broadcastSubTopicConsensus + p.topicSuffix
	default:
		return defaultTopic
	}
}

func (p *agent) UnicastOutbound(ctx context.Context, peer peer.AddrInfo, msg proto.Message) (err error) {
	host := p.host
	if host == nil {
		return ErrAgentNotStarted
	}
	var (
		peerName = peer.ID.String()
		msgType  iotexrpc.MessageType
		msgBody  []byte
	)
	defer func() {
		status := _successStr
		if err != nil {
			status = _failureStr
		}
		_p2pMsgCounter.WithLabelValues("unicast", msgTypeLabel(msgType), "out", status).Inc()
	}()

	msgType, msgBody, err = convertAppMsg(msg)
	if err != nil {
		return
	}
	// Grant before sending: a response can arrive before Unicast returns.
	if req, ok := msg.(*iotexrpc.BlockSync); ok {
		p.grantSyncCredit(peerName, req.GetStart(), req.GetEnd())
	}
	unicast := iotexrpc.UnicastMsg{
		ChainId:   p.chainID,
		PeerId:    host.HostIdentity(),
		MsgType:   msgType,
		MsgBody:   msgBody,
		Timestamp: timestamppb.Now(),
	}
	data, err := proto.Marshal(&unicast)
	if err != nil {
		err = errors.Wrap(err, "error when marshaling unicast message")
		return
	}

	t := time.Now()
	if err = host.Unicast(ctx, peer, _unicastTopic+p.topicSuffix, data); err != nil {
		err = errors.Wrap(err, "error when sending unicast message")
		p.qosMetrics.updateSendUnicast(peerName, t, false)
		return
	}
	p.qosMetrics.updateSendUnicast(peerName, t, true)
	recordTraffic(trafficUnicast, trafficOut, msgType, len(data))
	return
}

func (p *agent) Info() (peer.AddrInfo, error) {
	if p.host == nil {
		return peer.AddrInfo{}, ErrAgentNotStarted
	}
	return p.host.Info(), nil
}

func (p *agent) Self() ([]multiaddr.Multiaddr, error) {
	if p.host == nil {
		return nil, ErrAgentNotStarted
	}
	return p.host.Addresses(), nil
}

func (p *agent) ConnectedPeers() ([]peer.AddrInfo, error) {
	if p.host == nil {
		return nil, ErrAgentNotStarted
	}
	return p.host.ConnectedPeers(), nil
}

// handleBroadcast consumes a validated broadcast and releases its cache entry.
func (p *agent) handleBroadcast(ctx context.Context, pid peer.ID, data []byte) (err error) {
	var (
		pMsg    proto.Message
		msgType iotexrpc.MessageType
		latency int64
	)
	// go-p2p v0.3.7 passes msg.GetFrom(): the signed pubsub publisher,
	// not msg.ReceivedFrom (the forwarding hop). Its default StrictSign
	// policy authenticates this identity. Never use broadcast.PeerId:
	// that payload field is set by the publisher and can name any peer.
	// Downstream this identity keys bookkeeping and BlockPeer().
	peerID := pid.String()
	if p.isPeerBlocked(peerID) {
		return nil
	}
	defer func() {
		status := _successStr
		if err != nil {
			status = _failureStr
		}
		label := msgTypeLabel(msgType)
		_p2pMsgCounter.WithLabelValues("broadcast", label, "in", status).Inc()
		_p2pMsgLatency.WithLabelValues("broadcast", label, status).Observe(float64(latency))
	}()
	// Check the cache first
	msgHash := hash.Hash256b(data)
	value, ok := p.caches.Pop(msgHash)
	if ok {
		pMsg = value.message
		msgType = value.msgType
		latency = time.Since(value.timestamp).Nanoseconds() / time.Millisecond.Nanoseconds()
	} else {
		var broadcast iotexrpc.BroadcastMsg
		if err = proto.Unmarshal(data, &broadcast); err != nil {
			// TODO: unexpected error
			err = errors.Wrap(err, "error when marshaling broadcast message")
			return
		}
		t := broadcast.GetTimestamp().AsTime()
		latency = time.Since(t).Nanoseconds() / time.Millisecond.Nanoseconds()
		pMsg, err = goproto.TypifyRPCMsg(broadcast.MsgType, broadcast.MsgBody)
		if err != nil {
			err = errors.Wrap(err, "error when typifying broadcast message")
			return
		}
		msgType = broadcast.MsgType
	}
	// Check if already validated and dispatched via 1-hop direct consensus mesh.
	if isConsensusTopicMsgType(msgType) && isDirectConsensusVote(pMsg) {
		p.directMu.RLock()
		seen := p.directConsensusSeen
		p.directMu.RUnlock()
		if seen != nil {
			if entry := seen.getIfFresh(directConsensusVoteKey(pMsg)); entry != nil && !entry.claimDispatch() {
				return nil
			}
		}
	}
	// TODO: skip signature verification for actions
	p.broadcastInboundHandler(ctx, p.chainID, peerID, pMsg)
	p.qosMetrics.updateRecvBroadcast(time.Now())
	return
}

const _directPeerIDPrefix = "direct:"

func directMeshPeerID(remoteAddr string) (peerID, host string) {
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil && h != "" {
		return _directPeerIDPrefix + h, h
	}
	return _directPeerIDPrefix + remoteAddr, remoteAddr
}

// handleDirectConsensus validates and dispatches a consensus vote BroadcastMsg
// received over the 1-hop direct delegate mesh. Non-vote frames and malformed
// envelopes return directFrameMalformed so the reader disconnects the peer.
func (p *agent) handleDirectConsensus(ctx context.Context, remoteAddr string, data []byte) (status directFrameStatus) {
	status = directFrameIgnored
	meteredType := iotexrpc.MessageType_UNKNOWN
	defer func() {
		if r := recover(); r != nil {
			log.L().Error("panic recovered in direct consensus handler",
				zap.Any("panic", r),
				zap.String("remote", remoteAddr),
				zap.Stack("stack"))
			status = directFrameIgnored
		}
		recordTraffic(trafficBroadcast, trafficIn, meteredType, len(data))
	}()
	// Never trust broadcast.PeerId (attacker-controlled payload field); key
	// downstream identity and block checks on the socket's authenticated remote IP.
	peerID, remoteHost := directMeshPeerID(remoteAddr)
	if p.isPeerBlocked(peerID) || p.isPeerBlocked(remoteAddr) || p.isPeerBlocked(remoteHost) {
		return directFrameMalformed
	}

	var broadcast iotexrpc.BroadcastMsg
	if err := proto.Unmarshal(data, &broadcast); err != nil {
		return directFrameMalformed
	}
	meteredType = broadcast.MsgType
	if !validEnvelopeSize(&broadcast, broadcast.Timestamp, len(data), len(broadcast.MsgBody)) {
		return directFrameMalformed
	}
	if broadcast.ChainId != p.chainID || !isConsensusTopicMsgType(broadcast.MsgType) {
		return directFrameMalformed
	}
	pMsg, err := goproto.TypifyRPCMsg(broadcast.MsgType, broadcast.MsgBody)
	if err != nil {
		return directFrameMalformed
	}
	// Direct mesh carries votes/endorsements only; proposals belong on GossipSub.
	if !isDirectConsensusVote(pMsg) {
		return directFrameMalformed
	}
	// Check encoded size and unknown fields before consulting the shared cache.
	if !validDirectConsensusVoteSize(pMsg) {
		return directFrameMalformed
	}

	voteKey := directConsensusVoteKey(pMsg)
	p.directMu.RLock()
	seen := p.directConsensusSeen
	p.directMu.RUnlock()
	if seen != nil {
		if entry := seen.getIfFresh(voteKey); entry != nil {
			if !entry.valid {
				return directFrameIgnored
			}
			if entry.claimDispatch() {
				p.broadcastInboundHandler(ctx, p.chainID, peerID, pMsg)
				p.qosMetrics.updateRecvBroadcast(time.Now())
			}
			return directFrameValid
		}
		entry := seen.validate(voteKey, func() (bool, error) {
			if p.validatorBroadcastInbound == nil {
				return false, nil
			}
			return p.validatorBroadcastInbound(pMsg)
		})
		if !entry.valid {
			return directFrameIgnored
		}
		if entry.claimDispatch() {
			p.broadcastInboundHandler(ctx, p.chainID, peerID, pMsg)
			p.qosMetrics.updateRecvBroadcast(time.Now())
		}
		return directFrameValid
	}
	if p.validatorBroadcastInbound != nil {
		ignore, err := p.validatorBroadcastInbound(pMsg)
		if err != nil || ignore {
			return directFrameIgnored
		}
	}
	p.broadcastInboundHandler(ctx, p.chainID, peerID, pMsg)
	p.qosMetrics.updateRecvBroadcast(time.Now())
	return directFrameValid
}

// validEnvelopeSize bounds retained unknown fields and total encoded overhead.
func validEnvelopeSize(envelope proto.Message, timestamp *timestamppb.Timestamp, rawSize, bodySize int) bool {
	if rawSize < bodySize || rawSize-bodySize > maxEnvelopeOverheadBytes {
		return false
	}
	unknownSize := len(envelope.ProtoReflect().GetUnknown())
	if unknownSize > maxEnvelopeUnknownBytes {
		return false
	}
	return timestamp == nil || len(timestamp.ProtoReflect().GetUnknown()) <= maxEnvelopeUnknownBytes-unknownSize
}

// validateBroadcast attributes bans to the authenticated publisher, not the forwarding peer.
func (p *agent) validateBroadcast(ctx context.Context, pid peer.ID, msg *pubsub.Message, selfID string, allowType func(iotexrpc.MessageType) bool) (res pubsub.ValidationResult) {
	var (
		broadcast iotexrpc.BroadcastMsg
		// Inbound traffic is counted here, before it is validated, so that
		// rejected traffic shows up too. This node's own messages, which
		// pubsub validates as well, are counted as outbound instead.
		fromSelf = pid.String() == selfID
		// set only once the whole envelope has decoded: a failed Unmarshal
		// may already have filled broadcast.MsgType
		meteredType = iotexrpc.MessageType_UNKNOWN
	)
	defer func() {
		if r := recover(); r != nil {
			log.L().Error("panic recovered in broadcast validator", zap.Any("panic", r), zap.String("peer", pid.String()), zap.Stack("stack"))
			res = pubsub.ValidationReject
		}
		if !fromSelf {
			size := 0
			if msg != nil {
				size = len(msg.GetData()) // nil-safe, unlike msg.Data
			}
			recordTraffic(trafficBroadcast, trafficIn, meteredType, size)
		}
	}()
	if p.isPeerBlocked(msg.GetFrom().String()) {
		return pubsub.ValidationReject
	}
	if err := proto.Unmarshal(msg.Data, &broadcast); err != nil {
		log.L().Debug("error when unmarshaling broadcast message", zap.Error(err))
		return pubsub.ValidationReject
	}
	meteredType = broadcast.MsgType
	if !validEnvelopeSize(&broadcast, broadcast.Timestamp, len(msg.Data), len(broadcast.MsgBody)) {
		return pubsub.ValidationReject
	}
	if broadcast.ChainId != p.chainID {
		log.L().Debug("chain ID mismatch", zap.Uint32("received", broadcast.ChainId), zap.Uint32("expecting", p.chainID))
		return pubsub.ValidationReject
	}
	if allowType != nil && !allowType(broadcast.MsgType) {
		log.L().Debug("unexpected message type for topic", zap.Int("type", int(broadcast.MsgType)))
		return pubsub.ValidationReject
	}
	// BLOCK_REQUEST carries the BlockSync control message. Bound total wire size
	// before decoding control message bodies.
	switch broadcast.MsgType {
	case iotexrpc.MessageType_NODE_INFO_REQUEST, iotexrpc.MessageType_NODE_INFO, iotexrpc.MessageType_BLOCK_REQUEST,
		iotexrpc.MessageType_ACTION_HASH, iotexrpc.MessageType_ACTION_REQUEST, iotexrpc.MessageType_TEST:
		if len(broadcast.MsgBody) > maxControlBroadcastBytes || len(msg.Data) > maxControlBroadcastBytes {
			return pubsub.ValidationReject
		}
	}
	if fromSelf {
		return pubsub.ValidationAccept
	}
	pMsg, err := goproto.TypifyRPCMsg(broadcast.MsgType, broadcast.MsgBody)
	if err != nil {
		log.L().Debug("error when typifying broadcast message", zap.Error(err))
		return pubsub.ValidationReject
	}
	// dedup message
	if p.duplicateActions(&broadcast) {
		log.L().Debug("duplicate msg", zap.Int("type", int(broadcast.MsgType)))
		return pubsub.ValidationIgnore
	}
	var ignore bool
	if isConsensusTopicMsgType(broadcast.MsgType) && isDirectConsensusVote(pMsg) {
		if !validDirectConsensusVoteSize(pMsg) {
			return pubsub.ValidationReject
		}
		p.directMu.RLock()
		seen := p.directConsensusSeen
		p.directMu.RUnlock()
		if seen != nil {
			voteKey := directConsensusVoteKey(pMsg)
			entry := seen.validate(voteKey, func() (bool, error) {
				if p.validatorBroadcastInbound == nil {
					return false, nil
				}
				return p.validatorBroadcastInbound(pMsg)
			})
			if errors.Is(entry.err, scheme.ErrDuplicateConsensusBroadcast) || entry.ignore {
				return pubsub.ValidationIgnore
			}
			if entry.err != nil {
				log.L().Debug("error when validating broadcast message", zap.Error(entry.err))
				return pubsub.ValidationReject
			}
			// Relay each validated payload once on GossipSub; replays under new
			// pubsub message IDs are ignored instead of being re-flooded.
			if !entry.claimRelay() {
				return pubsub.ValidationIgnore
			}
			return pubsub.ValidationAccept
		}
	}
	ignore, err = p.validatorBroadcastInbound(pMsg)
	if errors.Is(err, scheme.ErrDuplicateConsensusBroadcast) {
		return pubsub.ValidationIgnore
	}
	if err != nil {
		log.L().Debug("error when validating broadcast message", zap.Error(err))
		return pubsub.ValidationReject
	}
	if ignore {
		log.L().Debug("invalid broadcast message")
		return pubsub.ValidationIgnore
	}
	// Large payloads are decoded again on delivery instead of being retained.
	switch broadcast.MsgType {
	case iotexrpc.MessageType_CONSENSUS, iotexrpc.MessageType_BLOCK, iotexrpc.MessageType_BUNDLE, iotexrpc.MessageType_ACTIONS:
	default:
		if len(msg.Data) > maxRPCCacheEntryBytes {
			return pubsub.ValidationAccept
		}
		p.caches.Add(hash.Hash256b(msg.Data), &cacheValue{
			msgType:   broadcast.MsgType,
			message:   pMsg,
			timestamp: time.Now(),
		}, len(msg.Data))
	}
	return pubsub.ValidationAccept
}

// handleUnicastInbound is the ingress callback after startup readiness.
func (p *agent) handleUnicastInbound(ctx context.Context, peerInfo peer.AddrInfo, data []byte) (err error) {
	var (
		unicast iotexrpc.UnicastMsg
		peerID  = peerInfo.ID.String()
		latency int64
		// set only once the whole envelope has decoded: a failed Unmarshal
		// may already have filled unicast.MsgType
		meteredType = iotexrpc.MessageType_UNKNOWN
	)
	defer func() {
		status := _successStr
		if err != nil {
			status = _failureStr
		}
		// unicast.MsgType is still unvalidated on the error paths below
		label := msgTypeLabel(unicast.MsgType)
		_p2pMsgCounter.WithLabelValues("unicast", label, "in", status).Inc()
		// counted before validation, like inbound broadcasts; "other" if
		// the message was dropped before its envelope decoded
		recordTraffic(trafficUnicast, trafficIn, meteredType, len(data))
		_p2pMsgLatency.WithLabelValues("unicast", label, status).Observe(float64(latency))
	}()
	if p.isPeerBlocked(peerID) {
		err = errors.Errorf("peer %s is blocked", peerID)
		return
	}
	if !p.allowUnicastPeer(peerID) {
		err = errors.Errorf("unicast rate limit exceeded for peer %s", peerID)
		return
	}
	if err = proto.Unmarshal(data, &unicast); err != nil {
		err = errors.Wrap(err, "error when marshaling unicast message")
		return
	}
	meteredType = unicast.MsgType
	if !validEnvelopeSize(&unicast, unicast.Timestamp, len(data), len(unicast.MsgBody)) {
		return errors.New("unicast envelope exceeds size limits")
	}
	// Match broadcast admission before decoding control message bodies.
	// BLOCK_REQUEST carries the BlockSync control message.
	switch unicast.MsgType {
	case iotexrpc.MessageType_CONSENSUS:
		return errors.New("consensus messages are not allowed over unicast")
	case iotexrpc.MessageType_NODE_INFO_REQUEST, iotexrpc.MessageType_NODE_INFO, iotexrpc.MessageType_BLOCK_REQUEST,
		iotexrpc.MessageType_ACTION_HASH, iotexrpc.MessageType_ACTION_REQUEST, iotexrpc.MessageType_TEST:
		if len(unicast.MsgBody) > maxControlBroadcastBytes || len(data) > maxControlBroadcastBytes {
			return errors.New("unicast control message envelope exceeds 64 KiB")
		}
	}
	msg, err := goproto.TypifyRPCMsg(unicast.MsgType, unicast.MsgBody)
	if err != nil {
		err = errors.Wrap(err, "error when typifying unicast message")
		return
	}
	if unicast.ChainId != p.chainID {
		err = errors.Errorf("chain ID mismatch, received %d, expecting %d", unicast.ChainId, p.chainID)
		return
	}

	t := unicast.GetTimestamp().AsTime()
	latency = time.Since(t).Nanoseconds() / time.Millisecond.Nanoseconds()

	p.unicastInboundAsyncHandler(ctx, unicast.ChainId, peerInfo, msg)
	p.qosMetrics.updateRecvUnicast(peerID, time.Now())
	return
}

func (p *agent) BlockPeer(pidStr string) {
	var (
		key      string
		pid      peer.ID
		isLibp2p bool
	)
	if strings.HasPrefix(pidStr, _directPeerIDPrefix) && len(pidStr) > len(_directPeerIDPrefix) {
		key = pidStr
	} else {
		var err error
		pid, err = peer.Decode(pidStr)
		if err != nil {
			return
		}
		key = pid.String()
		isLibp2p = true
	}
	p.blockedPeersMu.Lock()
	if p.blockedPeers == nil {
		p.blockedPeers = make(map[string]time.Time)
	}
	now := time.Now()
	// Reclaim expired bans without shortening any active ban's TTL.
	for k, expiry := range p.blockedPeers {
		if !now.Before(expiry) {
			delete(p.blockedPeers, k)
		}
	}
	if _, exists := p.blockedPeers[key]; !exists && len(p.blockedPeers) >= _blockedPeerCacheSize {
		log.L().Warn("blocked peer cache is full of active bans; skipping cached ban", zap.String("peer", key))
	} else {
		p.blockedPeers[key] = now.Add(_blockedPeerTTL)
	}
	p.blockedPeersMu.Unlock()
	if isLibp2p && p.host != nil {
		p.host.BlockPeer(pid)
	}
	p.directMu.RLock()
	mesh := p.directMesh
	p.directMu.RUnlock()
	if mesh != nil {
		mesh.closeDisallowedConns()
	}
}

func (p *agent) isPeerBlocked(pidStr string) bool {
	p.blockedPeersMu.Lock()
	defer p.blockedPeersMu.Unlock()
	expiry, ok := p.blockedPeers[pidStr]
	if !ok {
		return false
	}
	if !time.Now().Before(expiry) {
		delete(p.blockedPeers, pidStr)
		return false
	}
	return true
}

// grantSyncCredit lets the peer answer a BlockSync request for [start, end]
// without being rate limited: one credit per requested height. A sync round
// asks one peer for up to bufferSize blocks at once (400 on mainnet), far more
// than the per-peer burst, so without credits honest responses are dropped and
// the node waits a whole sync interval to ask again.
func (p *agent) grantSyncCredit(pidStr string, start, end uint64) {
	if end < start {
		return
	}
	n := uint64(_maxSyncCreditsPerPeer)
	if end-start < n {
		n = end - start + 1
	}
	now := time.Now()
	p.unicastLimiterMu.Lock()
	defer p.unicastLimiterMu.Unlock()
	var c syncCredit
	if val, ok := p.syncCredits.Get(pidStr); ok {
		if c = val.(syncCredit); !now.Before(c.expiry) {
			c = syncCredit{}
		}
	}
	c.remaining = min(c.remaining+n, _maxSyncCreditsPerPeer)
	c.expiry = now.Add(_syncCreditTTL)
	p.syncCredits.Add(pidStr, c)
}

// takeSyncCredit consumes one credit granted by grantSyncCredit. Any unicast
// message from the peer consumes it, whatever its type, so a peer this node
// asked for n blocks can send at most n messages past the limiter before it is
// rate limited like any other peer.
func (p *agent) takeSyncCredit(pidStr string) bool {
	p.unicastLimiterMu.Lock()
	defer p.unicastLimiterMu.Unlock()
	val, ok := p.syncCredits.Get(pidStr)
	if !ok {
		return false
	}
	c := val.(syncCredit)
	if c.remaining == 0 || !time.Now().Before(c.expiry) {
		p.syncCredits.Remove(pidStr)
		return false
	}
	if c.remaining--; c.remaining == 0 {
		p.syncCredits.Remove(pidStr)
	} else {
		p.syncCredits.Add(pidStr, c)
	}
	return true
}

func (p *agent) allowUnicastPeer(pidStr string) bool {
	if !p.cfg.EnableRateLimit {
		return true
	}
	// Responses this node asked for skip both limiters: they are bounded by
	// the requests it sent, not by the peer.
	if p.takeSyncCredit(pidStr) {
		return true
	}
	// Check per-peer quota BEFORE deducting from the shared global limiter so a
	// single flooding peer cannot exhaust global tokens and starve honest peers.
	if p.unicastPeerLimiters != nil {
		p.unicastLimiterMu.Lock()
		val, ok := p.unicastPeerLimiters.Get(pidStr)
		var limiter *rate.Limiter
		if ok {
			limiter = val.(*rate.Limiter)
		} else {
			globalAvg := p.cfg.RateLimit.GlobalUnicastAvg
			globalBurst := p.cfg.RateLimit.GlobalUnicastBurst
			if globalAvg <= 0 {
				globalAvg = p2p.DefaultRatelimitConfig.GlobalUnicastAvg
			}
			if globalBurst <= 0 {
				globalBurst = p2p.DefaultRatelimitConfig.GlobalUnicastBurst
			}
			perPeerAvg := max(1, globalAvg/4)
			perPeerBurst := max(1, globalBurst/4)
			limiter = rate.NewLimiter(rate.Limit(perPeerAvg), perPeerBurst)
			p.unicastPeerLimiters.Add(pidStr, limiter)
		}
		p.unicastLimiterMu.Unlock()
		if !limiter.Allow() {
			return false
		}
	}
	if p.unicastGlobalLimiter != nil && !p.unicastGlobalLimiter.Allow() {
		return false
	}
	return true
}

// BuildReport builds a report of p2p agent
func (p *agent) BuildReport() string {
	neighbors, err := p.ConnectedPeers()
	if err == nil {
		return fmt.Sprintf("P2P ConnectedPeers: %d", len(neighbors))
	}
	return ""
}

func (p *agent) ReceiveBlock(blk *block.Block) error {
	if p.isUnifiedTopic == nil {
		return nil
	}
	p.unifiedTopic.Store(p.isUnifiedTopic(blk.Height()))
	return nil
}

func (p *agent) connectBootNode(ctx context.Context) error {
	if len(p.bootNodeAddr) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	host := p.host
	conn := make(chan struct{}, len(p.bootNodeAddr))
	connErrChan := make(chan error, len(p.bootNodeAddr))

	// try to connect to all bootstrap node beside itself.
	for i := range p.bootNodeAddr {
		bootAddr := p.bootNodeAddr[i]
		go func() {
			if err := exponentialRetry(
				ctx,
				func() error { return host.ConnectWithMultiaddr(ctx, bootAddr) },
				_dialRetryInterval,
				_numDialRetries,
			); err != nil {
				err := errors.Wrap(err, fmt.Sprintf("error when connecting bootstrap node %s", bootAddr.String()))
				connErrChan <- err
				return
			}
			conn <- struct{}{}
			log.L().Info("Connected bootstrap node.", zap.String("address", bootAddr.String()))
		}()
	}

	return waitForBootNodes(ctx, len(p.bootNodeAddr), conn, connErrChan)
}

func waitForBootNodes(ctx context.Context, total int, conn <-chan struct{}, connErr <-chan error) error {
	desiredConnNum := total/2 + 1
	var errNum, connNum int
	for connNum < desiredConnNum {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-connErr:
			log.L().Info("Connection failed.", zap.Error(err))
			errNum++
			if total-errNum < desiredConnNum {
				return errors.New("failed to connect to enough bootstrap nodes")
			}
		case <-conn:
			connNum++
		}
	}
	return nil
}

func (p *agent) reconnect() {
	if p.host == nil {
		return
	}
	if len(p.host.ConnectedPeers()) == 0 || p.qosMetrics.lostConnection() {
		log.L().Info("network lost, try re-connecting.")
		p.host.ClearBlocklist()
		if err := p.connectBootNode(context.Background()); err != nil {
			// transient network hiccup, will retry on the next reconnect tick
			log.L().Warn("fail to connect bootnode, will retry.", zap.Error(err))
			return
		}
		if err := p.host.AdvertiseAsync(); err != nil {
			log.L().Warn("fail to advertise, will retry.", zap.Error(err))
			return
		}
	}
	if err := p.host.FindPeersAsync(); err != nil {
		log.L().Warn("fail to find peer, will retry.", zap.Error(err))
	}
}

func convertAppMsg(msg proto.Message) (iotexrpc.MessageType, []byte, error) {
	msgType, err := goproto.GetTypeFromRPCMsg(msg)
	if err != nil {
		return 0, nil, errors.Wrap(err, "error when converting application message to proto")
	}
	msgBody, err := proto.Marshal(msg)
	if err != nil {
		return 0, nil, errors.Wrap(err, "error when marshaling application message")
	}
	return msgType, msgBody, nil
}

func exponentialRetry(ctx context.Context, f func() error, retryInterval time.Duration, numRetries int) (err error) {
	for i := 0; i < numRetries; i++ {
		if err = ctx.Err(); err != nil {
			return
		}
		if err = f(); err == nil {
			return
		}
		// expected during cold start (e.g. bootnode not yet reachable), will retry
		log.L().Warn("Error happens, will retry.", zap.Error(err))
		timer := time.NewTimer(retryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		retryInterval *= 2
	}
	return
}
