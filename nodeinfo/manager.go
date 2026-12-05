// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package nodeinfo

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iotexproject/go-pkgs/cache/lru"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/routine"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/pkg/version"
)

type (
	transmitter interface {
		BroadcastOutbound(context.Context, proto.Message) error
		UnicastOutbound(context.Context, peer.AddrInfo, proto.Message) error
		Info() (peer.AddrInfo, error)
	}

	chain interface {
		TipHeight() uint64
	}

	// Info node infomation
	Info struct {
		Version   string
		Height    uint64
		Timestamp time.Time
		Address   string
		PeerID    string
	}

	// InfoManager manage delegate node info
	InfoManager struct {
		lifecycle.Lifecycle
		version       string
		broadcastList atomic.Value // []string, whitelist to force enable broadcast
		nodeMap       *lru.Cache
		blockInterval time.Duration
		transmitter   transmitter
		chain         chain
		privKeys      map[string]crypto.PrivateKey
		addrs         []string
		mutex         sync.RWMutex
		// nodeMapMu makes comparing and storing a peer's info one step
		nodeMapMu sync.Mutex
		// heightSeries maps each address with an exported height gauge series
		// to its labels, so the number of series stays bounded
		heightSeries   *lru.Cache
		heightSeriesMu sync.Mutex
	}

	// heightSeriesEntry is the label value and height last exported for an address
	heightSeriesEntry struct {
		version string
		height  uint64
	}

	getBroadcastListFunc func() []string
)

// _maxVersionLabelLen caps the length of the version label value
const _maxVersionLabelLen = 64

const (
	// _maxNodeInfoAge bounds how old a node info may be, both when it is
	// received and when it is used. A sender stamps it when it sends it and
	// broadcasts a new one every minute by default, so a current one is only
	// as old as its delivery plus the sender's clock lag.
	_maxNodeInfoAge = 10 * time.Minute
	// _maxNodeInfoSkew bounds how far ahead of the local clock a node info may be.
	_maxNodeInfoSkew = 5 * time.Minute
)

var _nodeInfoHeightGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "iotex_node_info_height_gauge",
		Help: "height info of node",
	},
	[]string{"address", "version"},
)

func init() {
	prometheus.MustRegister(_nodeInfoHeightGauge)
}

// NewInfoManager new info manager
func NewInfoManager(cfg *Config, t transmitter, ch chain, blockInterval time.Duration, privKeys ...crypto.PrivateKey) *InfoManager {
	addrs := make([]string, 0, len(privKeys))
	keyMaps := make(map[string]crypto.PrivateKey)
	for _, privKey := range privKeys {
		addr := privKey.PublicKey().Address().String()
		addrs = append(addrs, addr)
		keyMaps[addr] = privKey
	}
	dm := &InfoManager{
		nodeMap:       lru.New(cfg.NodeMapSize),
		transmitter:   t,
		chain:         ch,
		addrs:         addrs,
		privKeys:      keyMaps,
		version:       version.PackageVersion,
		blockInterval: blockInterval,
	}
	// export at most one height series per address, for at most seriesLimit
	// addresses; the series of the least recently updated address is removed
	// when the limit is reached
	seriesLimit := cfg.NodeMapSize
	if seriesLimit <= 0 {
		seriesLimit = DefaultConfig.NodeMapSize
	}
	dm.heightSeries = lru.New(seriesLimit)
	dm.heightSeries.OnEvicted = func(key lru.Key, value interface{}) {
		_nodeInfoHeightGauge.DeleteLabelValues(key.(string), value.(heightSeriesEntry).version)
	}
	if cfg.DisableBroadcastNodeInfo {
		return dm
	}
	// init recurring tasks
	broadcastTask := routine.NewRecurringTask(func() {
		dm.mutex.RLock()
		privKeys := make([]crypto.PrivateKey, 0, len(dm.addrs))
		for _, addr := range dm.addrs {
			privKeys = append(privKeys, dm.privKeys[addr])
		}
		dm.mutex.RUnlock()
		// broadcastlist or nodes who are turned on will broadcast
		if len(privKeys) > 0 {
			if err := dm.BroadcastNodeInfo(context.Background(), privKeys); err != nil {
				log.L().Error("nodeinfo manager broadcast node info failed", zap.Error(err))
			}
		} else {
			log.L().Debug("nodeinfo manager general node disabled node info broadcast")
		}
	}, cfg.BroadcastNodeInfoInterval)
	dm.AddModels(broadcastTask)
	return dm
}

// Start start delegate broadcast task
func (dm *InfoManager) Start(ctx context.Context) error {
	return dm.OnStart(ctx)
}

// Stop stop delegate broadcast task
func (dm *InfoManager) Stop(ctx context.Context) error {
	return dm.OnStop(ctx)
}

// MayHaveBlock check whether the peer may have the block starting from 'start'
func (dm *InfoManager) MayHaveBlock(peerID string, start uint64) bool {
	value, ok := dm.nodeMap.Get(peerID)
	if !ok {
		return false
	}
	info := value.(Info)
	duration := max(time.Now().Sub(info.Timestamp), 0)
	// an info the peer has not refreshed is no longer a basis for an estimate
	if duration > _maxNodeInfoAge {
		return false
	}

	if info.Height > start {
		return true
	}
	if dm.blockInterval <= 0 {
		return false
	}
	return uint64(duration/dm.blockInterval) > start-info.Height
}

// HandleNodeInfo handle node info message
func (dm *InfoManager) HandleNodeInfo(ctx context.Context, peerID string, msg *iotextypes.NodeInfo) {
	log.L().Debug("nodeinfo manager handle node info")
	// reject malformed messages from peers before dereferencing inner fields
	if msg == nil || msg.Info == nil {
		log.L().Warn("nodeinfo manager received malformed node info", zap.String("peerID", peerID))
		return
	}
	// recover pubkey
	hash := hashNodeInfo(msg.Info)
	pubKey, err := crypto.RecoverPubkey(hash[:], msg.Signature)
	if err != nil {
		log.L().Warn("nodeinfo manager recover pubkey failed", zap.Error(err))
		return
	}
	// verify signature
	if addr := pubKey.Address().String(); addr != msg.Info.Address {
		log.L().Warn("nodeinfo manager node info message verify failed", zap.String("expected", addr), zap.String("recieved", msg.Info.Address))
		return
	}
	// Use only an info stamped near the local time, and never let it
	// replace a later one from the same peer.
	ts := msg.Info.Timestamp.AsTime()
	if now := time.Now(); ts.Before(now.Add(-_maxNodeInfoAge)) || ts.After(now.Add(_maxNodeInfoSkew)) {
		log.L().Debug("nodeinfo manager ignored node info outside the freshness window", zap.String("peerID", peerID), zap.Time("timestamp", ts))
		return
	}
	if !dm.updateNode(&Info{
		Version:   msg.Info.Version,
		Height:    msg.Info.Height,
		Timestamp: ts,
		Address:   msg.Info.Address,
		PeerID:    peerID,
	}) {
		log.L().Debug("nodeinfo manager ignored node info older than the stored one", zap.String("peerID", peerID), zap.Time("timestamp", ts))
	}
}

// updateNode stores the info of a peer unless the stored one has a later
// timestamp, and reports whether it was stored. The comparison and the store
// happen under one lock, so concurrent updates keep the latest info.
func (dm *InfoManager) updateNode(node *Info) bool {
	node.Version = sanitizeVersion(node.Version)
	id := node.PeerID
	dm.nodeMapMu.Lock()
	defer dm.nodeMapMu.Unlock()
	if prev, ok := dm.nodeMap.Get(id); ok && prev.(Info).Timestamp.After(node.Timestamp) {
		return false
	}
	dm.nodeMap.Add(id, *node)
	dm.updateHeightSeries(node.Address, node.Version, node.Height)
	return true
}

// updateHeightSeries exports the height of an address under its latest version.
// A message reporting a lower height than the one already exported for the
// address is ignored, and the series of the previous version is removed when
// the version changes.
func (dm *InfoManager) updateHeightSeries(addr, ver string, height uint64) {
	dm.heightSeriesMu.Lock()
	defer dm.heightSeriesMu.Unlock()
	if value, ok := dm.heightSeries.Get(addr); ok {
		prev := value.(heightSeriesEntry)
		if height < prev.height {
			return
		}
		if prev.version != ver {
			_nodeInfoHeightGauge.DeleteLabelValues(addr, prev.version)
		}
	}
	dm.heightSeries.Add(addr, heightSeriesEntry{version: ver, height: height})
	_nodeInfoHeightGauge.WithLabelValues(addr, ver).Set(float64(height))
}

// sanitizeVersion truncates the version to _maxVersionLabelLen bytes and
// replaces any byte outside [0-9A-Za-z._+-] with '_'
func sanitizeVersion(v string) string {
	if len(v) > _maxVersionLabelLen {
		v = v[:_maxVersionLabelLen]
	}
	b := []byte(v)
	for i, c := range b {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z',
			c == '.', c == '_', c == '+', c == '-':
		default:
			b[i] = '_'
		}
	}
	return string(b)
}

// GetNodeInfo get node info by address
func (dm *InfoManager) GetNodeInfo(addr string) (Info, bool) {
	info, ok := dm.nodeMap.Get(addr)
	if !ok {
		return Info{}, false
	}
	return info.(Info), true
}

// BroadcastNodeInfo broadcast request node info message
func (dm *InfoManager) BroadcastNodeInfo(ctx context.Context, privKeys []crypto.PrivateKey) error {
	log.L().Debug("nodeinfo manager broadcast node info")
	infos, err := dm.genNodeInfoMsg(privKeys)
	if err != nil {
		return err
	}
	for _, info := range infos {
		// broadcast request meesage
		if err := dm.transmitter.BroadcastOutbound(ctx, info); err != nil {
			return err
		}
		// manually update self node info for broadcast message to myself will be ignored
		peer, err := dm.transmitter.Info()
		if err != nil {
			return err
		}
		dm.updateNode(&Info{
			Version:   info.Info.Version,
			Height:    info.Info.Height,
			Timestamp: info.Info.Timestamp.AsTime(),
			Address:   info.Info.Address,
			PeerID:    peer.ID.String(),
		})
	}
	return nil
}

// RequestSingleNodeInfoAsync unicast request node info message
func (dm *InfoManager) RequestSingleNodeInfoAsync(ctx context.Context, peer peer.AddrInfo) error {
	log.L().Debug("nodeinfo manager request one node info", zap.String("peer", peer.ID.String()))
	return dm.transmitter.UnicastOutbound(ctx, peer, &iotextypes.NodeInfoRequest{})
}

// HandleNodeInfoRequest tell node info to peer
func (dm *InfoManager) HandleNodeInfoRequest(ctx context.Context, peer peer.AddrInfo) error {
	log.L().Debug("nodeinfo manager tell node info", zap.Any("peer", peer.ID.String()))
	dm.mutex.RLock()
	privKeys := make([]crypto.PrivateKey, 0, len(dm.addrs))
	for _, addr := range dm.addrs {
		privKeys = append(privKeys, dm.privKeys[addr])
	}
	dm.mutex.RUnlock()
	infos, err := dm.genNodeInfoMsg(privKeys)
	if err != nil {
		return err
	}
	for _, info := range infos {
		if err := dm.transmitter.UnicastOutbound(ctx, peer, info); err != nil {
			return err
		}
	}
	return nil
}

// UpdateProducerKeys refreshes the producer key cache used for node-info broadcasts.
func (dm *InfoManager) UpdateProducerKeys(privKeys []crypto.PrivateKey) {
	addrs := make([]string, 0, len(privKeys))
	keyMaps := make(map[string]crypto.PrivateKey, len(privKeys))
	for _, privKey := range privKeys {
		addr := privKey.PublicKey().Address().String()
		addrs = append(addrs, addr)
		keyMaps[addr] = privKey
	}

	dm.mutex.Lock()
	dm.addrs = addrs
	dm.privKeys = keyMaps
	dm.mutex.Unlock()
}

func (dm *InfoManager) genNodeInfoMsg(privKeys []crypto.PrivateKey) ([]*iotextypes.NodeInfo, error) {
	tip := dm.chain.TipHeight()
	ts := timestamppb.Now()
	infos := make([]*iotextypes.NodeInfo, 0, len(privKeys))
	for _, privKey := range privKeys {
		core := &iotextypes.NodeInfoCore{
			Version:   dm.version,
			Height:    tip,
			Timestamp: ts,
			Address:   privKey.PublicKey().Address().String(),
		}
		// add sig for msg
		h := hashNodeInfo(core)
		sig, err := privKey.Sign(h[:])
		if err != nil {
			return nil, errors.Wrap(err, "sign node info message failed")
		}
		infos = append(infos, &iotextypes.NodeInfo{
			Info:      core,
			Signature: sig,
		})
	}
	return infos, nil
}

func hashNodeInfo(msg *iotextypes.NodeInfoCore) hash.Hash256 {
	return hash.Hash256b(byteutil.Must(proto.Marshal(msg)))
}
