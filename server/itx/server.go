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
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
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
	frameGossip          *frameTxGossipValidator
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
	_frameTxGossipMinPrefixGas = uint64(21_000)

	// Gas-metered gossip admission budgets per forwarding peer and globally.
	// A check reserves its declared prefix gas from both before it runs and
	// gives back what it did not use.
	_frameTxGossipPeerGasBurst   = 12_000_000
	_frameTxGossipPeerGasRate    = 4_000_000
	_frameTxGossipGlobalGasBurst = 32_000_000
	_frameTxGossipGlobalGasRate  = 16_000_000

	// _frameTxGossipPeerFailRate and _frameTxGossipGlobalFailRate bound unpaid
	// failed prefix verifications per peer and globally across all peers (including
	// rotating peer IDs). Valid transactions never consume failure tokens.
	_frameTxGossipPeerFailBurst        = 2
	_frameTxGossipPeerFailRate         = rate.Limit(1)
	_frameTxGossipGlobalFailBurst      = 24
	_frameTxGossipGlobalFailRate       = rate.Limit(12)
	_frameTxGossipCleanPeerFailReserve = 6.0
	_frameTxGossipRecentFailWindow     = 5 * time.Second
	_frameTxGossipGoodPeerWindow       = 30 * time.Second
	_frameTxGossipMaxConcurrentChecks  = 8
	_frameTxGossipReservedChecks       = 2

	// _frameTxGossipCheckedPerBlock bounds the hashes remembered as checked
	// at the current tip. The gas budgets admit at most a few thousand
	// checks per block; past the bound the oldest entries go and are simply
	// checked again.
	_frameTxGossipCheckedPerBlock = 16384

	// Bounded deferred retry queue for FrameTxs that hit a transient local
	// refusal during gossip admission.
	_frameTxGossipRetryMaxEntries  = 256
	_frameTxGossipRetryMaxPerPeer  = 16
	_frameTxGossipRetryMaxAltPeers = 2
)

var _defaultFrameTxGossipRetryBackoffs = []time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	1000 * time.Millisecond,
}

type frameGossipOutcome uint8

const (
	frameGossipValid frameGossipOutcome = iota
	frameGossipAlreadySeen
	frameGossipOverQuota
	frameGossipRetry
	frameGossipInvalid
)

type frameGossipReason uint8

const (
	frameGossipReasonNone frameGossipReason = iota
	frameGossipReasonPeerScoped
	frameGossipReasonInFlight
)

type frameGossipRetryEntry struct {
	txHash         hash.Hash256
	publisher      string
	forwardingPeer string
	altPeers       []string
	nextPeerIdx    int
	act            *iotextypes.Action
	attempts       int
	nextAttempt    time.Time
	inProgress     bool
}

func (e *frameGossipRetryEntry) allPeersLocked() []string {
	peers := make([]string, 1+len(e.altPeers))
	peers[0] = e.forwardingPeer
	copy(peers[1:], e.altPeers)
	return peers
}

type frameTxGossipValidator struct {
	chainID           uint32
	admissionMode     evm.FrameTxAdmissionMode
	deserializer      *action.Deserializer
	peerGasMu         sync.Mutex
	peerGasLimiters   *lru.Cache
	globalGasLimiter  *gasBucket
	peerConns         connectedPeerBudgets
	now               func() time.Time
	checkedMu         sync.Mutex
	checked           *lru.Cache
	checkedVersion    chainservice.FrameTxBroadcastVersion
	getVersion        func() (chainservice.FrameTxBroadcastVersion, error)
	inFlight          map[hash.Hash256]bool
	failMu            sync.Mutex
	peerFailLimiter   *dispatcher.RateLimiter
	globalFailLimiter *rate.Limiter
	recentFailPeers   *lru.Cache
	recentGoodPeers   *lru.Cache
	seen              *lru.Cache
	mixedSeen         *lru.Cache
	approved          *lru.Cache
	checkNonceWindow  func(sender address.Address, nonce uint64) error
	validate          func(*action.SealedEnvelope) error
	validateWithGas   func(*action.SealedEnvelope) (uint64, error)
	validateAt        func(*action.SealedEnvelope, chainservice.FrameTxBroadcastVersion) (uint64, error)
	deliverLocal      func(publisher string, batch *iotextypes.Actions)
	relaySubset       func(batch *iotextypes.Actions)

	retryMu       sync.Mutex
	retryByHash   map[hash.Hash256]*frameGossipRetryEntry
	retryPerPeer  map[string]int
	retryBackoffs []time.Duration
	retryWake     chan struct{}
	retryCancel   context.CancelFunc
	retryWG       sync.WaitGroup
}

func newFrameTxGossipValidator(chainID, evmNetworkID uint32, validate func(*action.SealedEnvelope) error) *frameTxGossipValidator {
	seen, _ := lru.New(4096)
	mixedSeen, _ := lru.New(4096)
	approved, _ := lru.New(4096)
	recentFails, _ := lru.New(4096)
	recentGoods, _ := lru.New(4096)
	peerGas, _ := lru.New(4096)
	checked, _ := lru.New(_frameTxGossipCheckedPerBlock)
	v := &frameTxGossipValidator{
		chainID:           chainID,
		admissionMode:     evm.FrameTxAdmissionModeAll,
		deserializer:      (&action.Deserializer{}).SetEvmNetworkID(evmNetworkID),
		peerGasLimiters:   peerGas,
		globalGasLimiter:  newGasBucket(_frameTxGossipGlobalGasRate, _frameTxGossipGlobalGasBurst, true, time.Now),
		now:               time.Now,
		checked:           checked,
		inFlight:          make(map[hash.Hash256]bool),
		peerFailLimiter:   dispatcher.NewRateLimiter(4096, _frameTxGossipPeerFailRate, _frameTxGossipPeerFailBurst),
		globalFailLimiter: rate.NewLimiter(_frameTxGossipGlobalFailRate, _frameTxGossipGlobalFailBurst),
		recentFailPeers:   recentFails,
		recentGoodPeers:   recentGoods,
		seen:              seen,
		mixedSeen:         mixedSeen,
		approved:          approved,
		validate:          validate,
		retryByHash:       make(map[hash.Hash256]*frameGossipRetryEntry),
		retryPerPeer:      make(map[string]int),
		retryWake:         make(chan struct{}, 1),
	}
	v.peerConns.peers = make(map[string]connectedPeerBudget)
	v.peerConns.now = func() time.Time { return v.now() }
	return v
}

func (v *frameTxGossipValidator) retrySchedule() []time.Duration {
	if len(v.retryBackoffs) > 0 {
		return v.retryBackoffs
	}
	return _defaultFrameTxGossipRetryBackoffs
}

func (v *frameTxGossipValidator) start(ctx context.Context) {
	if v == nil {
		return
	}
	v.retryMu.Lock()
	if v.retryCancel != nil {
		v.retryMu.Unlock()
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithCancel(ctx)
	v.retryCancel = cancel
	v.retryWG.Add(1)
	v.retryMu.Unlock()

	go func() {
		defer v.retryWG.Done()
		v.runRetryWorker(rctx)
	}()
}

func (v *frameTxGossipValidator) stop() {
	if v == nil {
		return
	}
	v.retryMu.Lock()
	cancel := v.retryCancel
	v.retryCancel = nil
	v.retryMu.Unlock()
	if cancel != nil {
		cancel()
		v.retryWG.Wait()
	}
}

func (v *frameTxGossipValidator) signalRetryWorker() {
	if v.retryWake == nil {
		return
	}
	select {
	case v.retryWake <- struct{}{}:
	default:
	}
}

func (v *frameTxGossipValidator) retryPeerKey(forwardingPeer string) string {
	if forwardingPeer == "" {
		return "local"
	}
	return forwardingPeer
}

func (v *frameTxGossipValidator) deleteRetryLocked(txHash hash.Hash256) {
	entry, ok := v.retryByHash[txHash]
	if !ok {
		return
	}
	delete(v.retryByHash, txHash)
	peerKey := v.retryPeerKey(entry.forwardingPeer)
	if count := v.retryPerPeer[peerKey] - 1; count > 0 {
		v.retryPerPeer[peerKey] = count
	} else {
		delete(v.retryPerPeer, peerKey)
	}
}

func (v *frameTxGossipValidator) removeRetry(txHash hash.Hash256) {
	if v == nil || txHash == hash.ZeroHash256 {
		return
	}
	v.retryMu.Lock()
	v.deleteRetryLocked(txHash)
	v.retryMu.Unlock()
}

func (v *frameTxGossipValidator) addAltPeerLocked(entry *frameGossipRetryEntry, publisher, forwardingPeer string, failingPeer bool) bool {
	if failingPeer || len(entry.altPeers) >= _frameTxGossipRetryMaxAltPeers {
		return false
	}
	peerKey := v.retryPeerKey(forwardingPeer)
	if peerKey == v.retryPeerKey(entry.forwardingPeer) {
		return false
	}
	for _, existing := range entry.altPeers {
		if v.retryPeerKey(existing) == peerKey {
			return false
		}
	}
	if entry.publisher == "" && publisher != "" {
		entry.publisher = publisher
	}
	entry.altPeers = append(entry.altPeers, forwardingPeer)
	return true
}

func (v *frameTxGossipValidator) recordRetryAltPeer(txHash hash.Hash256, forwardingPeer string) {
	if v == nil || txHash == hash.ZeroHash256 {
		return
	}
	peerKey := v.retryPeerKey(forwardingPeer)
	failingPeer := v.isRecentFailingPeer(peerKey)
	v.retryMu.Lock()
	if existing, exists := v.retryByHash[txHash]; exists {
		v.addAltPeerLocked(existing, "", forwardingPeer, failingPeer)
	}
	v.retryMu.Unlock()
}

func (v *frameTxGossipValidator) removeRetryIfMatch(txHash hash.Hash256, entry *frameGossipRetryEntry) {
	v.retryMu.Lock()
	if cur, ok := v.retryByHash[txHash]; ok && cur == entry {
		v.deleteRetryLocked(txHash)
	}
	v.retryMu.Unlock()
}

func (v *frameTxGossipValidator) enqueueRetry(txHash hash.Hash256, publisher, forwardingPeer string, act *iotextypes.Action) bool {
	if v == nil || act == nil || txHash == hash.ZeroHash256 {
		return false
	}
	backoffs := v.retrySchedule()
	if len(backoffs) == 0 {
		return false
	}
	peerKey := v.retryPeerKey(forwardingPeer)
	failingPeer := v.isRecentFailingPeer(peerKey)
	v.retryMu.Lock()
	defer v.retryMu.Unlock()
	if v.seen != nil && v.seen.Contains(txHash) {
		return false
	}
	if v.retryByHash == nil {
		v.retryByHash = make(map[hash.Hash256]*frameGossipRetryEntry)
	}
	if v.retryPerPeer == nil {
		v.retryPerPeer = make(map[string]int)
	}
	if existing, exists := v.retryByHash[txHash]; exists {
		v.addAltPeerLocked(existing, publisher, forwardingPeer, failingPeer)
		return false
	}
	if len(v.retryByHash) >= _frameTxGossipRetryMaxEntries {
		return false
	}
	if v.retryPerPeer[peerKey] >= _frameTxGossipRetryMaxPerPeer {
		return false
	}
	v.retryByHash[txHash] = &frameGossipRetryEntry{
		txHash:         txHash,
		publisher:      publisher,
		forwardingPeer: forwardingPeer,
		act:            act,
		attempts:       0,
		nextAttempt:    time.Now().Add(backoffs[0]),
	}
	v.retryPerPeer[peerKey]++
	v.signalRetryWorker()
	return true
}

func (v *frameTxGossipValidator) rescheduleInProgressRetry(ctx context.Context, txHash hash.Hash256, entry *frameGossipRetryEntry, lastPeerIdx int) {
	backoffs := v.retrySchedule()
	v.retryMu.Lock()
	defer v.retryMu.Unlock()
	cur, ok := v.retryByHash[txHash]
	if !ok || cur != entry {
		return
	}
	if ctx.Err() != nil || (v.seen != nil && v.seen.Contains(txHash)) {
		v.deleteRetryLocked(txHash)
		return
	}
	nextIdx := entry.attempts + 1
	if nextIdx >= len(backoffs) {
		v.deleteRetryLocked(txHash)
		return
	}
	entry.attempts = nextIdx
	peerCount := 1 + len(entry.altPeers)
	entry.nextPeerIdx = (lastPeerIdx + 1) % peerCount
	entry.nextAttempt = time.Now().Add(backoffs[nextIdx])
	entry.inProgress = false
}

func (v *frameTxGossipValidator) claimNextDueRetry(now time.Time) (hash.Hash256, time.Time) {
	v.retryMu.Lock()
	defer v.retryMu.Unlock()
	var earliest *frameGossipRetryEntry
	for _, entry := range v.retryByHash {
		if entry.inProgress {
			continue
		}
		if earliest == nil || entry.nextAttempt.Before(earliest.nextAttempt) {
			earliest = entry
		}
	}
	if earliest == nil {
		return hash.ZeroHash256, time.Time{}
	}
	if earliest.nextAttempt.After(now) {
		return hash.ZeroHash256, earliest.nextAttempt
	}
	earliest.inProgress = true
	return earliest.txHash, time.Time{}
}

func (v *frameTxGossipValidator) processRetryEntry(ctx context.Context, txHash hash.Hash256) {
	v.retryMu.Lock()
	entry, exists := v.retryByHash[txHash]
	if !exists {
		v.retryMu.Unlock()
		return
	}
	if ctx.Err() != nil || (v.seen != nil && v.seen.Contains(txHash)) {
		v.deleteRetryLocked(txHash)
		v.retryMu.Unlock()
		return
	}
	act := entry.act
	publisher := entry.publisher
	startIdx := entry.nextPeerIdx
	v.retryMu.Unlock()

	var (
		finalOutcome     = frameGossipInvalid
		anyPeerRetryable bool
		lastPeerIdx      = startIdx
		allPeerScoped    = true
		triedCount       = 0
	)
	for {
		if ctx.Err() != nil {
			v.removeRetryIfMatch(txHash, entry)
			return
		}
		v.retryMu.Lock()
		cur, ok := v.retryByHash[txHash]
		if !ok || cur != entry {
			v.retryMu.Unlock()
			return
		}
		if v.seen != nil && v.seen.Contains(txHash) {
			v.deleteRetryLocked(txHash)
			v.retryMu.Unlock()
			return
		}
		peers := cur.allPeersLocked()
		v.retryMu.Unlock()

		if triedCount >= len(peers) {
			break
		}
		idx := (startIdx + triedCount) % len(peers)
		lastPeerIdx = idx
		candidatePeer := peers[idx]
		triedCount++

		_, _, outcome, reason := v.validateOneFrameTxWithReason(candidatePeer, act)
		finalOutcome = outcome
		if outcome == frameGossipValid {
			allPeerScoped = false
			break
		}
		if reason == frameGossipReasonPeerScoped {
			if outcome == frameGossipRetry {
				anyPeerRetryable = true
			}
			continue
		}
		if reason == frameGossipReasonInFlight {
			finalOutcome = frameGossipRetry
			allPeerScoped = false
			break
		}
		allPeerScoped = false
		break
	}

	if allPeerScoped && anyPeerRetryable {
		finalOutcome = frameGossipRetry
	}

	switch finalOutcome {
	case frameGossipValid:
		v.retryMu.Lock()
		cur, ok := v.retryByHash[txHash]
		alreadySeen := v.seen != nil && v.seen.Contains(txHash)
		if ok && cur == entry {
			v.deleteRetryLocked(txHash)
		}
		v.retryMu.Unlock()
		if !ok || cur != entry || alreadySeen || ctx.Err() != nil {
			return
		}
		batch := &iotextypes.Actions{Actions: []*iotextypes.Action{act}}
		if v.deliverLocal != nil {
			v.deliverLocal(publisher, batch)
		}
		if v.relaySubset != nil {
			v.relaySubset(batch)
		}
	case frameGossipRetry:
		v.rescheduleInProgressRetry(ctx, txHash, entry, lastPeerIdx)
	case frameGossipInvalid, frameGossipAlreadySeen, frameGossipOverQuota:
		// Non-retryable outcome: release slot immediately.
		v.removeRetryIfMatch(txHash, entry)
	}
}

func (v *frameTxGossipValidator) runRetryWorker(ctx context.Context) {
	var timer *time.Timer
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
		}
	}
	defer stopTimer()

	for {
		if ctx.Err() != nil {
			return
		}
		txHash, nextDue := v.claimNextDueRetry(time.Now())
		if txHash != hash.ZeroHash256 {
			v.processRetryEntry(ctx, txHash)
			continue
		}
		if nextDue.IsZero() {
			stopTimer()
			select {
			case <-ctx.Done():
				return
			case <-v.retryWake:
			}
			continue
		}
		wait := time.Until(nextDue)
		if wait <= 0 {
			continue
		}
		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-v.retryWake:
		case <-timer.C:
		}
	}
}

// beginPrefixCheck claims one worker and one hash for the selected parent.
func (v *frameTxGossipValidator) beginPrefixCheck(txHash hash.Hash256, peerKey string) (chainservice.FrameTxBroadcastVersion, frameGossipOutcome) {
	version, outcome, _ := v.beginPrefixCheckInternal(txHash, peerKey, false)
	return version, outcome
}

func (v *frameTxGossipValidator) beginPrefixCheckInternal(txHash hash.Hash256, peerKey string, allowRetryOutcome bool) (chainservice.FrameTxBroadcastVersion, frameGossipOutcome, frameGossipReason) {
	var version chainservice.FrameTxBroadcastVersion
	v.checkedMu.Lock()
	if _, busy := v.inFlight[txHash]; busy {
		v.checkedMu.Unlock()
		return version, frameGossipOverQuota, frameGossipReasonInFlight
	}
	if len(v.inFlight) >= _frameTxGossipMaxConcurrentChecks {
		v.checkedMu.Unlock()
		if allowRetryOutcome && !v.isRecentFailingPeer(peerKey) {
			return version, frameGossipRetry, frameGossipReasonNone
		}
		return version, frameGossipOverQuota, frameGossipReasonNone
	}
	if len(v.inFlight) >= _frameTxGossipMaxConcurrentChecks-_frameTxGossipReservedChecks && !v.hasReservedPrefixWorker(peerKey) {
		v.checkedMu.Unlock()
		if allowRetryOutcome && !v.isRecentFailingPeer(peerKey) {
			return version, frameGossipRetry, frameGossipReasonPeerScoped
		}
		return version, frameGossipOverQuota, frameGossipReasonPeerScoped
	}
	v.inFlight[txHash] = true
	v.checkedMu.Unlock()
	if v.getVersion == nil {
		return version, frameGossipValid, frameGossipReasonNone
	}

	// The claimed slot also bounds slow parent lookups. OnRemoved can
	// invalidate the claim while the lookup is in progress.
	version, err := v.getVersion()
	v.checkedMu.Lock()
	defer v.checkedMu.Unlock()
	if err != nil || !v.inFlight[txHash] {
		delete(v.inFlight, txHash)
		if allowRetryOutcome && (err == nil || errors.Is(err, action.ErrFrameTxStateChanged)) {
			return version, frameGossipRetry, frameGossipReasonNone
		}
		return version, frameGossipOverQuota, frameGossipReasonNone
	}
	if v.checkedVersion != version {
		v.checked.Purge()
		v.checkedVersion = version
	}
	if cached, ok := v.checked.Get(txHash); ok {
		delete(v.inFlight, txHash)
		return version, cached.(frameGossipOutcome), frameGossipReasonNone
	}
	return version, frameGossipValid, frameGossipReasonNone
}

func (v *frameTxGossipValidator) finishPrefixCheck(txHash hash.Hash256, version chainservice.FrameTxBroadcastVersion, cacheDecision bool, outcome frameGossipOutcome) {
	if cacheDecision && v.getVersion != nil {
		current, err := v.getVersion()
		cacheDecision = err == nil && current == version
	}
	// Actpool removal takes this lock through OnRemoved. Parent reads
	// must finish before we take it.
	v.checkedMu.Lock()
	defer v.checkedMu.Unlock()
	live := v.inFlight[txHash]
	delete(v.inFlight, txHash)
	if live && cacheDecision && v.getVersion != nil && v.checkedVersion == version {
		v.checked.Add(txHash, outcome)
	}
}

func (v *frameTxGossipValidator) getPeerGasLimiter(peerKey string) *gasBucket {
	v.peerGasMu.Lock()
	defer v.peerGasMu.Unlock()
	raw, ok := v.peerGasLimiters.Get(peerKey)
	if ok {
		return raw.(*gasBucket)
	}
	b := newGasBucket(_frameTxGossipPeerGasRate, _frameTxGossipPeerGasBurst, true, v.now)
	v.peerGasLimiters.Add(peerKey, b)
	return b
}

// reserveGas takes gas from the forwarding peer's budget first, then from
// the global budget or, once that is used up, from the peer's guaranteed
// budget if it has been connected long enough. It returns nil when there is
// not enough.
func (v *frameTxGossipValidator) reserveGas(peerKey string, gas uint64) *gasReservation {
	peerB := v.getPeerGasLimiter(peerKey)
	if !peerB.take(gas) {
		return nil
	}
	if v.globalGasLimiter.take(gas) {
		return &gasReservation{amount: gas, buckets: []*gasBucket{peerB, v.globalGasLimiter}}
	}
	if g := v.peerConns.guaranteedBudget(peerKey); g != nil && g.take(gas) {
		return &gasReservation{amount: gas, buckets: []*gasBucket{peerB, g}}
	}
	peerB.give(gas)
	return nil
}

func (v *frameTxGossipValidator) isRecentFailingPeer(peerKey string) bool {
	if peerKey == "" || peerKey == "local" {
		return false
	}
	v.failMu.Lock()
	defer v.failMu.Unlock()
	return v.isRecentFailingPeerLocked(peerKey)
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

func (v *frameTxGossipValidator) isRecentGoodPeerLocked(peerKey string) bool {
	if v.recentGoodPeers == nil {
		return false
	}
	raw, ok := v.recentGoodPeers.Get(peerKey)
	if !ok {
		return false
	}
	ts, ok := raw.(time.Time)
	if !ok || time.Since(ts) > _frameTxGossipGoodPeerWindow {
		v.recentGoodPeers.Remove(peerKey)
		return false
	}
	return true
}

// Keep worker slots available for established direct relays. Otherwise a
// relay can still have gas available while all workers are occupied.
func (v *frameTxGossipValidator) hasReservedPrefixWorker(peerKey string) bool {
	if peerKey == "local" {
		return true
	}
	v.failMu.Lock()
	defer v.failMu.Unlock()
	return !v.isRecentFailingPeerLocked(peerKey) && (v.peerConns.guaranteedBudget(peerKey) != nil || v.isRecentGoodPeerLocked(peerKey))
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
	if v.globalFailLimiter != nil {
		tokens := v.globalFailLimiter.Tokens()
		if tokens < 1 {
			// A peer with recent success or a sustained connection can use
			// its gas allowance while its own failure budget is healthy.
			return (v.peerConns.guaranteedBudget(peerKey) != nil || v.isRecentGoodPeerLocked(peerKey)) && !v.isRecentFailingPeerLocked(peerKey)
		}
		if tokens < _frameTxGossipCleanPeerFailReserve {
			if v.isRecentFailingPeerLocked(peerKey) {
				return false
			}
		}
	}
	return true
}

func (v *frameTxGossipValidator) recordPrefixSuccess(peerKey string) {
	if peerKey == "" || peerKey == "local" || v.recentGoodPeers == nil {
		return
	}
	v.failMu.Lock()
	v.recentGoodPeers.Add(peerKey, time.Now())
	v.failMu.Unlock()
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

func isFrameGossipTimeoutErr(err error) bool {
	return errors.Is(err, action.ErrFrameTxAdmissionTimeout) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled)
}

func isFrameGossipRetryablePoolErr(err error) bool {
	return errors.Is(err, action.ErrTxPoolOverflow) ||
		errors.Is(err, action.ErrReplaceUnderpriced)
}

func (v *frameTxGossipValidator) classifyFrameGossipError(peerKey string, err error, cacheDecision *bool) frameGossipOutcome {
	switch {
	case errors.Is(err, action.ErrFrameTxAdmissionDisabled), errors.Is(err, action.ErrFrameTxPolicyRejected):
		*cacheDecision = true
		return frameGossipInvalid
	case errors.Is(err, action.ErrFrameTxStateChanged):
		return frameGossipRetry
	case errors.Is(err, chainservice.ErrFrameTxAlreadySeen), errors.Is(err, action.ErrExistedInPool):
		return frameGossipAlreadySeen
	case errors.Is(err, action.ErrNonceTooLow), errors.Is(err, action.ErrNonceTooHigh):
		return frameGossipOverQuota
	case isFrameGossipRetryablePoolErr(err):
		if !v.isRecentFailingPeer(peerKey) {
			return frameGossipRetry
		}
		return frameGossipOverQuota
	case errors.Is(err, chainservice.ErrFrameTxNotAcceptedByPool):
		// Bare ErrFrameTxNotAcceptedByPool (no wrapped cause) is treated as a
		// transient pool refusal. Wrapped static or policy causes (minimum gas
		// price, blacklist, insufficient funds, invalid action, etc.) are not
		// retried and do not debit the forwarding peer.
		if err == chainservice.ErrFrameTxNotAcceptedByPool && !v.isRecentFailingPeer(peerKey) {
			return frameGossipRetry
		}
		return frameGossipOverQuota
	default:
		*cacheDecision = true
		v.recordPrefixFailure(peerKey)
		return frameGossipInvalid
	}
}

func (v *frameTxGossipValidator) validateOneFrameTx(forwardingPeer string, pb *iotextypes.Action) (txHash hash.Hash256, isFrameTx bool, outcome frameGossipOutcome) {
	txHash, isFrameTx, outcome, _ = v.validateOneFrameTxWithReason(forwardingPeer, pb)
	return txHash, isFrameTx, outcome
}

func (v *frameTxGossipValidator) validateOneFrameTxWithReason(forwardingPeer string, pb *iotextypes.Action) (txHash hash.Hash256, isFrameTx bool, outcome frameGossipOutcome, reason frameGossipReason) {
	if pb.GetEncoding() != iotextypes.Encoding_TX_CONTAINER {
		return hash.ZeroHash256, false, frameGossipValid, frameGossipReasonNone
	}
	selp, err := v.deserializer.ActionToSealedEnvelope(pb)
	if err != nil {
		return hash.ZeroHash256, true, frameGossipInvalid, frameGossipReasonNone
	}
	if selp.TxType() != action.FrameTxType {
		return hash.ZeroHash256, false, frameGossipValid, frameGossipReasonNone
	}
	if v.admissionMode == evm.FrameTxAdmissionModeOff {
		return hash.ZeroHash256, true, frameGossipInvalid, frameGossipReasonNone
	}
	if v.chainID != 0 && selp.ChainID() != v.chainID {
		return hash.ZeroHash256, true, frameGossipInvalid, frameGossipReasonNone
	}
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return hash.ZeroHash256, true, frameGossipInvalid, frameGossipReasonNone
	}
	ftx, ok := ethTx.FrameTxData()
	if !ok {
		return hash.ZeroHash256, true, frameGossipInvalid, frameGossipReasonNone
	}
	txHash, err = selp.Hash()
	if err != nil {
		return hash.ZeroHash256, true, frameGossipInvalid, frameGossipReasonNone
	}
	// Deduplicate by inner transaction hash before spending any limiter or CPU.
	if v.seen != nil && v.seen.Contains(txHash) {
		return txHash, true, frameGossipAlreadySeen, frameGossipReasonNone
	}
	// Enforce node-local structural policy before reserving gas budgets or
	// acquiring prefix worker slots.
	if evm.CheckFrameTxAdmissionPolicyStatic(v.admissionMode, ftx) != nil {
		return txHash, true, frameGossipInvalid, frameGossipReasonNone
	}
	// The caps bound both declarations before their sum is used as a reserve.
	if evm.CheckFrameTxPrefixGasCaps(ftx) != nil {
		return txHash, true, frameGossipInvalid, frameGossipReasonNone
	}
	verifyGas, proofGas := evm.FrameTxPrefixDeclaredGas(ftx)
	costGas := max(verifyGas+proofGas, _frameTxGossipMinPrefixGas)
	peerKey := forwardingPeer
	if peerKey == "" {
		peerKey = "local"
	}
	version, previous, beginReason := v.beginPrefixCheckInternal(txHash, peerKey, true)
	if previous != frameGossipValid {
		if beginReason == frameGossipReasonInFlight {
			v.recordRetryAltPeer(txHash, forwardingPeer)
		}
		return txHash, true, previous, beginReason
	}
	cacheDecision := false
	defer func() { v.finishPrefixCheck(txHash, version, cacheDecision, outcome) }()
	// Reject far-future nonces outside the pool's nonce window BEFORE charging
	// gossip gas limiters or running prefix execution. Only a transient state
	// change from the window lookup enters the retry queue.
	if v.checkNonceWindow != nil {
		if err := v.checkNonceWindow(selp.SenderAddress(), ftx.Nonce); err != nil {
			if errors.Is(err, action.ErrFrameTxAdmissionDisabled) || errors.Is(err, action.ErrFrameTxPolicyRejected) {
				return txHash, true, frameGossipInvalid, frameGossipReasonNone
			}
			if errors.Is(err, action.ErrFrameTxStateChanged) {
				return txHash, true, frameGossipRetry, frameGossipReasonNone
			}
			return txHash, true, frameGossipOverQuota, frameGossipReasonNone
		}
	}
	// Gas-metered rate limit by the direct forwarding libp2p peer (msg.ReceivedFrom),
	// NOT the self-signed publisher ID (msg.GetFrom()). The declared prefix gas
	// is reserved before any prefix CPU is spent; the part a check does not
	// use is given back after a completed check. Expiry and timeout keep
	// the full reservation.
	var res *gasReservation
	if peerKey != "local" {
		if res = v.reserveGas(peerKey, costGas); res == nil {
			if !v.isRecentFailingPeer(peerKey) {
				return txHash, true, frameGossipRetry, frameGossipReasonPeerScoped
			}
			return txHash, true, frameGossipOverQuota, frameGossipReasonPeerScoped
		}
	}
	charge := costGas
	defer func() { res.settle(charge) }()
	if !v.canRunPrefixCheck(peerKey) {
		charge = 0
		return txHash, true, frameGossipOverQuota, frameGossipReasonPeerScoped
	}
	var actualGas uint64
	if v.validateAt != nil {
		actualGas, err = v.validateAt(selp, version)
	} else if v.validateWithGas != nil {
		actualGas, err = v.validateWithGas(selp)
	} else {
		err = v.validate(selp)
		actualGas = costGas
	}
	if isFrameGossipTimeoutErr(err) {
		// Timeouts keep the declared reservation without debiting the
		// direct relay's failure budget, and are retryable for clean peers.
		if !v.isRecentFailingPeer(peerKey) {
			return txHash, true, frameGossipRetry, frameGossipReasonNone
		}
		return txHash, true, frameGossipOverQuota, frameGossipReasonNone
	}
	if errors.Is(err, action.ErrFrameTxExpired) {
		// Expired transactions keep the declared reservation without
		// debiting the direct relay's failure budget, and are not retried.
		return txHash, true, frameGossipOverQuota, frameGossipReasonNone
	}
	if errors.Is(err, action.ErrFrameTxAdmissionDisabled) {
		charge = 0
		return txHash, true, frameGossipInvalid, frameGossipReasonNone
	}
	charge = min(max(actualGas, _frameTxGossipMinPrefixGas), costGas)
	if v.getVersion != nil {
		if current, versionErr := v.getVersion(); versionErr != nil || current != version {
			return txHash, true, frameGossipRetry, frameGossipReasonNone
		}
	}
	if err != nil {
		return txHash, true, v.classifyFrameGossipError(peerKey, err, &cacheDecision), frameGossipReasonNone
	}
	v.recordPrefixSuccess(peerKey)
	return txHash, true, frameGossipValid, frameGossipReasonNone
}

// shouldIgnore returns true when msg should be ignored (ValidationIgnore).
// For *iotextypes.Actions batches:
//   - Clean batches (or batches where a FrameTx was already seen/validated
//     alongside at least one forwardable valid action) return false
//     (ValidationAccept) so co-batched ordinary transfers keep propagating
//     across hops while filterDeliveredBatch strips any already-seen FrameTx locally.
//   - Batches containing any invalid OR over-quota/unchecked FrameTx are contained
//     via ValidationIgnore (delivering any valid subset locally via v.deliverLocal)
//     so unchecked FrameTxs are never re-forwarded to downstream peers.
func (v *frameTxGossipValidator) shouldIgnore(forwardingPeer string, msg proto.Message) bool {
	return v.shouldIgnoreWithPublisher("", forwardingPeer, msg)
}

// OnAdded implements actpool.Subscriber so a FrameTx is only marked seen in the
// gossip dedup cache after actpool actually accepts it.
func (v *frameTxGossipValidator) OnAdded(_ context.Context, act *action.SealedEnvelope) {
	if v == nil || v.seen == nil || act == nil || act.TxType() != action.FrameTxType {
		return
	}
	if h, err := act.Hash(); err == nil {
		v.seen.Add(h, struct{}{})
		v.removeRetry(h)
	}
}

// OnRemoved implements actpool.Subscriber.
func (v *frameTxGossipValidator) OnRemoved(act *action.SealedEnvelope) {
	if act == nil || act.TxType() != action.FrameTxType {
		return
	}
	h, err := act.Hash()
	if err != nil {
		return
	}
	v.seen.Remove(h)
	v.approved.Remove(h)
	v.checkedMu.Lock()
	defer v.checkedMu.Unlock()
	v.checked.Remove(h)
	if _, busy := v.inFlight[h]; busy {
		v.inFlight[h] = false
	}
}

func (v *frameTxGossipValidator) shouldIgnoreWithPublisher(publisher, forwardingPeer string, msg proto.Message) bool {
	if v == nil || (v.validate == nil && v.admissionMode != evm.FrameTxAdmissionModeOff) {
		return false
	}
	switch pb := msg.(type) {
	case *iotextypes.Action:
		txHash, isFrameTx, outcome := v.validateOneFrameTx(forwardingPeer, pb)
		if isFrameTx {
			switch outcome {
			case frameGossipRetry:
				v.enqueueRetry(txHash, publisher, forwardingPeer, pb)
			case frameGossipValid, frameGossipAlreadySeen, frameGossipInvalid:
				v.removeRetry(txHash)
			}
		}
		return outcome != frameGossipValid
	case *iotextypes.Actions:
		actions := pb.GetActions()
		if len(actions) == 0 {
			return false
		}
		validActions := make([]*iotextypes.Action, 0, len(actions))
		validFrameHashes := make([]hash.Hash256, 0)
		validFrames := make([]*iotextypes.Action, 0)
		polluted := false
		var containsFrame, containsOrdinary bool
		for _, act := range actions {
			txHash, isFrameTx, outcome := v.validateOneFrameTx(forwardingPeer, act)
			containsFrame = containsFrame || isFrameTx
			containsOrdinary = containsOrdinary || !isFrameTx
			switch outcome {
			case frameGossipRetry:
				if isFrameTx {
					v.enqueueRetry(txHash, publisher, forwardingPeer, act)
				}
				polluted = true
			case frameGossipInvalid:
				if isFrameTx {
					v.removeRetry(txHash)
				}
				polluted = true
			case frameGossipOverQuota:
				// Never re-forward a batch containing an invalid or over-quota
				// (unchecked) FrameTx.
				polluted = true
			case frameGossipAlreadySeen:
				if isFrameTx {
					v.removeRetry(txHash)
				}
				// Already-validated FrameTx: strip from local delivery via
				// filterDeliveredBatch, while letting co-batched ordinary transfers
				// keep propagating across hops.
			case frameGossipValid:
				validActions = append(validActions, act)
				if isFrameTx {
					v.removeRetry(txHash)
					validFrameHashes = append(validFrameHashes, txHash)
					validFrames = append(validFrames, act)
				}
			}
		}
		// Raw P2P deduplication is bypassed for batches containing frames so
		// the frames can retry. Keep ordinary payloads from the same batch
		// on bounded deduplication while still relaying newly approved frames.
		if containsFrame && containsOrdinary && len(validActions) > len(validFrames) {
			if raw, err := proto.Marshal(pb); err == nil {
				if seen, _ := v.mixedSeen.ContainsOrAdd(hash.Hash256b(raw), struct{}{}); seen {
					validActions = validFrames
					polluted = true
				}
			}
		}
		if len(validActions) == 0 {
			return true
		}
		if polluted {
			cleanBatch := &iotextypes.Actions{Actions: validActions}
			// Deliver the clean subset locally and relay the checked valid
			// subset as a new *iotextypes.Actions message, while returning
			// ValidationIgnore for the original batch so invalid/over-quota
			// FrameTxs are never re-forwarded.
			if v.deliverLocal != nil {
				v.deliverLocal(publisher, cleanBatch)
			}
			if v.relaySubset != nil {
				v.relaySubset(cleanBatch)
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
	frameTxMode, err := cfg.ActPool.ParseFrameTxAdmissionMode()
	if err != nil {
		return nil, errors.Wrap(err, "invalid actpool config")
	}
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
	frameGossip.admissionMode = frameTxMode
	frameGossip.validateAt = func(tx *action.SealedEnvelope, version chainservice.FrameTxBroadcastVersion) (uint64, error) {
		return cs.ValidateFrameTxBroadcastAt(tx, version)
	}
	frameGossip.getVersion = func() (chainservice.FrameTxBroadcastVersion, error) {
		return cs.FrameTxBroadcastState()
	}
	frameGossip.checkNonceWindow = func(sender address.Address, nonce uint64) error {
		if cs == nil {
			return action.ErrFrameTxStateChanged
		}
		if pool, ok := cs.ActionPool().(interface {
			CheckFrameTxRelayNonceWindow(address.Address, uint64) error
		}); ok {
			return pool.CheckFrameTxRelayNonceWindow(sender, nonce)
		}
		return nil
	}
	frameGossip.deliverLocal = func(publisher string, cleanBatch *iotextypes.Actions) {
		if len(cleanBatch.GetActions()) == 0 {
			return
		}
		dispatcher.HandleBroadcast(context.Background(), cfg.Chain.ID, publisher, cleanBatch)
	}

	var p2pAgent p2p.Agent
	frameGossip.relaySubset = func(cleanBatch *iotextypes.Actions) {
		if len(cleanBatch.GetActions()) == 0 || p2pAgent == nil {
			return
		}
		go func() {
			if err := p2pAgent.BroadcastOutbound(context.Background(), cleanBatch); err != nil {
				log.L().Debug("failed to relay clean action batch subset", zap.Error(err))
			}
		}()
	}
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
			p2p.WithConnectedPeerObserver(frameGossip.peerConns.update),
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
	if cs.ActionPool() != nil {
		cs.ActionPool().AddSubscriber(frameGossip)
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
		frameGossip:          frameGossip,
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
	if s.frameGossip != nil {
		s.frameGossip.start(cctx)
		started = append(started, func(context.Context) error {
			s.frameGossip.stop()
			return nil
		})
	}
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
		if s.frameGossip != nil {
			s.frameGossip.stop()
		}
		return errors.Wrap(err, "error when stopping P2P agent")
	}
	if s.frameGossip != nil {
		s.frameGossip.stop()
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
