package actsync

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/pkg/fastrand"
	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

const (
	unicaseTimeout = time.Second
	batchPeerSize  = 2
	// maxRequestAttempts bounds how many times one hash is requested from
	// neighbors before it is dropped from the pending set, so hashes that never
	// resolve cannot hold their slots forever.
	maxRequestAttempts = 12
)

type (
	// Neighbors acquires p2p neighbors in the network
	Neighbors func() ([]peer.AddrInfo, error)
	// UniCastOutbound sends a unicase message to the peer
	UniCastOutbound func(context.Context, peer.AddrInfo, proto.Message) error

	// ActionSync implements the action syncer
	ActionSync struct {
		lifecycle.Readiness
		lifecycleMu sync.Mutex
		actions     sync.Map
		pending     atomic.Int64 // number of live entries in `actions`; bounded by cfg.Size
		syncChan    chan hash.Hash256
		wg          sync.WaitGroup
		helper      *Helper
		cfg         Config
		quit        chan struct{}
	}

	actionMsg struct {
		lastTime time.Time
		attempts int
	}
)

var (
	channelFullnessMtc = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "iotex_actionsync_fullness",
			Help: "ActionSync fullness statistics",
		},
		[]string{"message_type"},
	)
	counterMtc = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_actionsync_counter",
			Help: "ActionSync counter statistics",
		},
		[]string{"message_type"},
	)
)

func init() {
	prometheus.MustRegister(channelFullnessMtc, counterMtc)
}

// NewActionSync creates a new action syncer
func NewActionSync(cfg Config, helper *Helper) *ActionSync {
	var syncChan chan hash.Hash256
	if cfg.Size > 0 {
		syncChan = make(chan hash.Hash256, cfg.Size)
	}
	return &ActionSync{
		syncChan: syncChan,
		helper:   helper,
		cfg:      cfg,
		quit:     make(chan struct{}),
	}
}

// Start starts the action syncer
func (as *ActionSync) Start(ctx context.Context) error {
	as.lifecycleMu.Lock()
	defer as.lifecycleMu.Unlock()
	if as.cfg.Size <= 0 {
		return errors.New("action sync size must be greater than 0")
	}
	if as.cfg.Interval <= 0 {
		return errors.New("action sync interval must be greater than 0")
	}
	if as.syncChan == nil {
		as.syncChan = make(chan hash.Hash256, as.cfg.Size)
	}
	if err := as.TurnOn(); err != nil {
		return err
	}
	as.quit = make(chan struct{})
	log.L().Info("starting action sync")
	as.wg.Add(1)
	go as.sync()

	as.wg.Add(1)
	go as.triggerSync()

	return nil
}

// Stop stops the action syncer
func (as *ActionSync) Stop(ctx context.Context) error {
	as.lifecycleMu.Lock()
	defer as.lifecycleMu.Unlock()
	log.L().Info("stopping action sync")
	if err := as.TurnOff(); err != nil {
		return err
	}
	close(as.quit)
	as.wg.Wait()
	return nil
}

// RequestAction requests an action by hash
func (as *ActionSync) RequestAction(_ context.Context, hash hash.Hash256) {
	if !as.IsReady() {
		return
	}
	// Bound the pending request set: a peer can flood us with forged ACTION_HASH
	// messages that never resolve, so cap the live map by cfg.Size. Reserve the
	// slot atomically before touching the map to prevent OOM and unbounded
	// per-hash unicast amplification by triggerSync.
	if as.pending.Add(1) > int64(as.cfg.Size) {
		as.pending.Add(-1)
		counterMtc.WithLabelValues("capacityExceeded").Inc()
		log.L().Debug("action sync request capacity exceeded", log.Hex("hash", hash[:]))
		return
	}
	// check if the action is already requested
	if _, ok := as.actions.LoadOrStore(hash, &actionMsg{}); ok {
		as.pending.Add(-1)
		log.L().Debug("Action already requested", log.Hex("hash", hash[:]))
		return
	}
	log.L().Debug("Requesting action", log.Hex("hash", hash[:]))
	as.trigger(hash)
}

// ReceiveAction receives an action
func (as *ActionSync) ReceiveAction(_ context.Context, hash hash.Hash256) {
	if !as.IsReady() {
		return
	}
	log.L().Debug("received action", log.Hex("hash", hash[:]))
	if _, loaded := as.actions.LoadAndDelete(hash); loaded {
		as.pending.Add(-1)
	}
}

func (as *ActionSync) sync() {
	defer as.wg.Done()
	for {
		select {
		case hash := <-as.syncChan:
			log.L().Debug("syncing action", log.Hex("hash", hash[:]))
			channelFullnessMtc.WithLabelValues("action").Set(float64(len(as.syncChan)) / float64(cap(as.syncChan)))
			msg, ok := as.actions.Load(hash)
			if !ok {
				log.L().Debug("action not requested or already received", log.Hex("hash", hash[:]))
				continue
			}
			am := msg.(*actionMsg)
			if time.Since(am.lastTime) < as.cfg.Interval {
				log.L().Debug("action is recently requested", log.Hex("hash", hash[:]))
				continue
			}
			if am.attempts >= maxRequestAttempts {
				if as.actions.CompareAndDelete(hash, msg) {
					as.pending.Add(-1)
					counterMtc.WithLabelValues("expired").Inc()
					log.L().Debug("action request expired", log.Hex("hash", hash[:]))
				}
				continue
			}
			am.lastTime = time.Now()
			am.attempts++
			// TODO: enhancement, request multiple actions in one message
			ctx, cancel := context.WithTimeout(context.Background(), unicaseTimeout)
			err := as.requestFromNeighbors(ctx, hash)
			cancel()
			if err != nil {
				log.L().Warn("Failed to request action from neighbors", zap.Error(err))
				counterMtc.WithLabelValues("failed").Inc()
			}
		case <-as.quit:
			log.L().Info("quitting action sync")
			return
		}
	}
}

func (as *ActionSync) triggerSync() {
	defer as.wg.Done()
	ticker := time.NewTicker(as.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			as.actions.Range(func(key, value interface{}) bool {
				as.trigger(key.(hash.Hash256))
				return true
			})
		case <-as.quit:
			log.L().Info("quitting action trigger sync")
			return
		}
	}
}

func (as *ActionSync) trigger(hash hash.Hash256) {
	if !as.IsReady() {
		return
	}

	select {
	case as.syncChan <- hash:
		channelFullnessMtc.WithLabelValues("action").Set(float64(len(as.syncChan)) / float64(cap(as.syncChan)))
	default:
		log.L().Warn("action sync channel is full, fail to sync action", log.Hex("hash", hash[:]))
	}
}

func (as *ActionSync) selectPeers() ([]peer.AddrInfo, error) {
	neighbors, err := as.helper.P2PNeighbor()
	if err != nil {
		return nil, err
	}
	repeat := min(batchPeerSize, len(neighbors))
	if repeat == 0 {
		return nil, errors.New("no peers")
	}
	peers := make([]peer.AddrInfo, repeat)
	for i := 0; i < repeat; i++ {
		peer := neighbors[fastrand.Uint32n(uint32(len(neighbors)))]
		peers[i] = peer
	}
	return peers, nil
}

func (as *ActionSync) requestFromNeighbors(ctx context.Context, hash hash.Hash256) error {
	l := log.L().With(log.Hex("hash", hash[:]))
	neighbors, err := as.selectPeers()
	if err != nil {
		l.Debug("Failed to get neighbors", zap.Error(err))
		return err
	}
	success := false
	for i := range neighbors {
		if err := as.helper.UnicastOutbound(ctx, neighbors[i], &iotexrpc.ActionSync{Hashes: [][]byte{hash[:]}}); err != nil {
			l.Debug("Failed to request action", zap.Error(err), zap.String("peer", neighbors[i].String()))
			continue
		}
		success = true
	}
	if !success {
		l.Debug("Failed to request action from neighbors", zap.Any("peers", neighbors))
		return errors.Errorf("failed to request action from neighbors")
	}
	return nil
}
