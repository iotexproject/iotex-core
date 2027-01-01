// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iotexproject/go-pkgs/cache/lru"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

const (
	_directMeshSendQueue          = 256
	_directMeshMaxFrameSize       = 64 * 1024 // votes/endorsements only; proposals stay on GossipSub
	_directMeshDialTimeout        = 2 * time.Second
	_directMeshWriteTimeout       = 2 * time.Second
	_directMeshFrameReadTimeout   = 15 * time.Second
	_directMeshIdleReadTimeout    = 2 * time.Minute
	_directMeshRetryInterval      = 500 * time.Millisecond
	_directMeshDNSRefreshInterval = 30 * time.Second
	_directMeshMinInboundCap      = 64
	_directMeshMaxPerIPConns      = 4
	_directMeshPerConnRate        = 200
	_directMeshPerConnBurst       = 512
	_directMeshSeenCacheSize      = 4096
	// Match voteDuplicateTTL (2 s) in consensus/scheme/rolldpos so intentional
	// consensus vote resends (e.g. a COMMIT that arrived before its block) are
	// accepted and relayed after the 2-second duplicate window.
	_directMeshValidationTTL = 2 * time.Second
)

type directFrameStatus int

const (
	directFrameValid directFrameStatus = iota
	directFrameIgnored
	directFrameMalformed
)

type directMeshPeer struct {
	addr string
	ch   chan []byte
}

// consensusValidationEntry stores the shared validation result for one signed
// CONSENSUS BroadcastMsg wire payload across both direct mesh and GossipSub.
type consensusValidationEntry struct {
	done       chan struct{}
	mu         sync.Mutex
	expiresAt  time.Time
	valid      bool
	ignore     bool
	err        error
	relayed    bool
	dispatched bool
}

// claimRelay atomically claims the single GossipSub relay acceptance allowed
// for this validated payload so replays under fresh pubsub IDs are ignored.
func (e *consensusValidationEntry) claimRelay() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.relayed {
		return false
	}
	e.relayed = true
	return true
}

// claimDispatch atomically claims the single consensus-layer delivery allowed
// across direct mesh and GossipSub ingress.
func (e *consensusValidationEntry) claimDispatch() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dispatched {
		return false
	}
	e.dispatched = true
	return true
}

// consensusValidationCache deduplicates and single-flights validation of signed
// CONSENSUS wire payloads shared between the 1-hop direct mesh and GossipSub.
type consensusValidationCache struct {
	mu       sync.Mutex
	cache    *lru.Cache
	inflight map[hash.Hash256]*consensusValidationEntry
	ttl      time.Duration
	now      func() time.Time
}

func newConsensusValidationCache(size int, ttl time.Duration) *consensusValidationCache {
	if ttl <= 0 {
		ttl = _directMeshValidationTTL
	}
	return &consensusValidationCache{
		cache:    lru.New(size),
		inflight: make(map[hash.Hash256]*consensusValidationEntry),
		ttl:      ttl,
		now:      time.Now,
	}
}

// getIfFresh returns an unexpired completed entry without running validation.
func (c *consensusValidationCache) getIfFresh(h hash.Hash256) *consensusValidationEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.cache.Get(h)
	if !ok {
		return nil
	}
	e := v.(*consensusValidationEntry)
	if c.now().After(e.expiresAt) {
		c.cache.Remove(h)
		return nil
	}
	return e
}

// validate runs fn at most once for an in-flight or fresh valid payload hash
// and shares the result with concurrent direct-mesh and GossipSub callers.
func (c *consensusValidationCache) validate(h hash.Hash256, fn func() (ignore bool, err error)) (entry *consensusValidationEntry) {
	c.mu.Lock()
	if existing, ok := c.inflight[h]; ok {
		c.mu.Unlock()
		<-existing.done
		return existing
	}
	if v, ok := c.cache.Get(h); ok {
		existing := v.(*consensusValidationEntry)
		if !c.now().After(existing.expiresAt) {
			c.mu.Unlock()
			return existing
		}
		c.cache.Remove(h)
	}
	entry = &consensusValidationEntry{done: make(chan struct{})}
	c.inflight[h] = entry
	c.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			log.L().Error("panic recovered in shared consensus validator",
				zap.Any("panic", r),
				zap.Stack("stack"))
			entry.err = errors.Errorf("panic in consensus validation: %v", r)
			entry.valid = false
		}
		c.mu.Lock()
		delete(c.inflight, h)
		if entry.valid {
			entry.expiresAt = c.now().Add(c.ttl)
			c.cache.Add(h, entry)
		}
		close(entry.done)
		c.mu.Unlock()
	}()

	ignore, err := fn()
	entry.ignore = ignore
	entry.err = err
	entry.valid = err == nil && !ignore
	return entry
}

// directConsensusMesh maintains persistent TCP_NODELAY links among active
// consensus delegates so small consensus votes/endorsements propagate in 1 hop
// (0.5 RTT) instead of traversing multi-hop GossipSub (D=6) or paying
// multistream per-message negotiation RTT. Block proposals remain on GossipSub
// so large proposals do not saturate delegate uplinks or delay votes.
//
// Security & rollout notes:
//   - The transport is plaintext TCP authenticated only by source IP against
//     the configured peer allowlist; an on-path observer can link a delegate to
//     its IP. Operators should firewall DirectConsensusListen to peer IPs only.
//   - Every message carried over this mesh is an already-signed consensus vote
//     BroadcastMsg validated by the exact same ChainID / envelope / signature /
//     dedup checks as GossipSub ingress, bounded by _directMeshMaxFrameSize and
//     a per-connection rate limit before decoding.
//   - Inbound connections require a non-empty peer allowlist and are bounded
//     globally and per remote IP. Non-validator nodes continue receiving all
//     consensus messages via GossipSub as usual.
type directConsensusMesh struct {
	listenAddr         string
	maxMsgSize         int
	maxInbound         int64
	maxPerIP           int
	idleReadTimeout    time.Duration
	perConnRate        rate.Limit
	perConnBurst       int
	dnsRefreshInterval time.Duration
	onMessage          func(ctx context.Context, remoteAddr string, data []byte) directFrameStatus
	isPeerBlocked      func(remoteAddr string) bool
	lookupHost         func(ctx context.Context, host string) ([]net.IPAddr, error)
	dialContext        func(ctx context.Context, network, addr string) (net.Conn, error)

	listenHost string
	listenPort string
	localIPs   map[string]struct{}

	peers    []*directMeshPeer
	listener net.Listener

	allowMu          sync.RWMutex
	staticAllowedIPs map[string]struct{}
	hostAllowedIPs   map[string][]string
	allowedIPs       map[string]struct{}
	allowedHosts     []string

	connMu          sync.Mutex
	inboundConnsMap map[net.Conn]string
	outboundConns   map[*directMeshPeer]net.Conn

	ipMu         sync.Mutex
	inboundByIP  map[string]int
	inboundConns atomic.Int64
	droppedCount atomic.Uint64
	resendCount  atomic.Uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func isLocalSelfHost(host, listenHost string, localIPs map[string]struct{}) bool {
	if ip := net.ParseIP(host); ip != nil {
		if listenHost != "" {
			if listenIP := net.ParseIP(listenHost); listenIP != nil && ip.Equal(listenIP) {
				return true
			}
		}
		if _, isLocal := localIPs[ip.String()]; isLocal {
			return true
		}
		return false
	}
	normalized := strings.TrimSuffix(strings.ToLower(host), ".")
	if normalized == "localhost" {
		if localIPs != nil {
			return true
		}
		if listenHost != "" {
			if listenIP := net.ParseIP(listenHost); listenIP != nil && listenIP.IsLoopback() {
				return true
			}
		}
	}
	return false
}

func localInterfaceIPs() map[string]struct{} {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	ips := make(map[string]struct{}, len(addrs))
	for _, a := range addrs {
		switch v := a.(type) {
		case *net.IPNet:
			if v.IP != nil {
				ips[v.IP.String()] = struct{}{}
			}
		case *net.IPAddr:
			if v.IP != nil {
				ips[v.IP.String()] = struct{}{}
			}
		}
	}
	return ips
}

func newDirectConsensusMesh(
	listenAddr string,
	externalHost string,
	peerAddrs []string,
	maxMsgSize int,
	onMessage func(ctx context.Context, remoteAddr string, data []byte) directFrameStatus,
) *directConsensusMesh {
	if maxMsgSize <= 0 || maxMsgSize > _directMeshMaxFrameSize {
		maxMsgSize = _directMeshMaxFrameSize
	}
	selfExternalAddr := ""
	listenHost, listenPort := "", ""
	var localIPs map[string]struct{}
	if listenAddr != "" {
		if h, p, err := net.SplitHostPort(listenAddr); err == nil && p != "" {
			listenHost, listenPort = h, p
			if externalHost != "" {
				selfExternalAddr = net.JoinHostPort(externalHost, p)
			}
			// When bound to a wildcard address (0.0.0.0 / :: / ""), skip any peer
			// entry pointing at one of this host's own interface IPs on listenPort
			// so a shared delegate peer list does not cause self-dial loopback.
			if p != "0" && (h == "" || net.ParseIP(h).IsUnspecified()) {
				localIPs = localInterfaceIPs()
			}
		}
	}
	seen := make(map[string]struct{}, len(peerAddrs))
	peers := make([]*directMeshPeer, 0, len(peerAddrs))
	staticAllowedIPs := make(map[string]struct{}, len(peerAddrs))
	allowedIPs := make(map[string]struct{}, len(peerAddrs))
	seenHosts := make(map[string]struct{})
	var allowedHosts []string

	for _, addr := range peerAddrs {
		if addr == "" || addr == listenAddr || (selfExternalAddr != "" && addr == selfExternalAddr) {
			continue
		}
		if host, port, err := net.SplitHostPort(addr); err == nil && port != "" {
			if listenPort != "" && listenPort != "0" && port == listenPort {
				if isLocalSelfHost(host, listenHost, localIPs) {
					continue
				}
			}
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		peers = append(peers, &directMeshPeer{
			addr: addr,
			ch:   make(chan []byte, _directMeshSendQueue),
		})
		if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
			if ip := net.ParseIP(host); ip != nil {
				s := ip.String()
				staticAllowedIPs[s] = struct{}{}
				allowedIPs[s] = struct{}{}
			} else if _, dup := seenHosts[host]; !dup {
				seenHosts[host] = struct{}{}
				allowedHosts = append(allowedHosts, host)
			}
		}
	}
	maxInbound := int64(len(peers) * 4)
	if maxInbound < _directMeshMinInboundCap {
		maxInbound = _directMeshMinInboundCap
	}
	return &directConsensusMesh{
		listenAddr:         listenAddr,
		listenHost:         listenHost,
		listenPort:         listenPort,
		localIPs:           localIPs,
		maxMsgSize:         maxMsgSize,
		maxInbound:         maxInbound,
		maxPerIP:           _directMeshMaxPerIPConns,
		idleReadTimeout:    _directMeshIdleReadTimeout,
		perConnRate:        rate.Limit(_directMeshPerConnRate),
		perConnBurst:       _directMeshPerConnBurst,
		dnsRefreshInterval: _directMeshDNSRefreshInterval,
		onMessage:          onMessage,
		lookupHost:         net.DefaultResolver.LookupIPAddr,
		peers:              peers,
		staticAllowedIPs:   staticAllowedIPs,
		hostAllowedIPs:     make(map[string][]string, len(allowedHosts)),
		allowedIPs:         allowedIPs,
		allowedHosts:       allowedHosts,
		inboundConnsMap:    make(map[net.Conn]string),
		outboundConns:      make(map[*directMeshPeer]net.Conn),
		inboundByIP:        make(map[string]int),
	}
}

func (m *directConsensusMesh) Start(parentCtx context.Context) error {
	if m.listenAddr != "" && len(m.peers) == 0 {
		return errors.New("directConsensusListen requires at least one directConsensusPeers entry")
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.resolveAllowedHosts(parentCtx)
	if m.listenAddr != "" {
		lc := net.ListenConfig{}
		ln, err := lc.Listen(parentCtx, "tcp", m.listenAddr)
		if err != nil {
			m.cancel()
			return errors.Wrapf(err, "failed to listen direct consensus mesh on %s", m.listenAddr)
		}
		m.listener = ln
		m.wg.Add(1)
		go m.acceptLoop()
	}
	if len(m.allowedHosts) > 0 && m.dnsRefreshInterval > 0 {
		m.wg.Add(1)
		go m.dnsRefreshLoop()
	}
	for _, p := range m.peers {
		peer := p
		m.wg.Add(1)
		go m.senderLoop(peer)
	}
	log.L().Info("direct consensus mesh started",
		zap.String("listen", m.listenAddr),
		zap.Int("peers", len(m.peers)))
	return nil
}

func (m *directConsensusMesh) Stop() error {
	if m.cancel != nil {
		m.cancel()
	}
	if m.listener != nil {
		_ = m.listener.Close()
	}
	m.wg.Wait()
	return nil
}

func (m *directConsensusMesh) dnsRefreshLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.dnsRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.resolveAllowedHosts(m.ctx)
		}
	}
}

func (m *directConsensusMesh) resolveAllowedHosts(ctx context.Context) {
	if len(m.allowedHosts) == 0 {
		return
	}
	resolveCtx, cancel := context.WithTimeout(ctx, _directMeshDialTimeout)
	defer cancel()
	updates := make(map[string][]string, len(m.allowedHosts))
	for _, host := range m.allowedHosts {
		ips, err := m.lookupHost(resolveCtx, host)
		if err != nil {
			continue
		}
		list := make([]string, 0, len(ips))
		for _, ip := range ips {
			if ip.IP != nil {
				list = append(list, ip.IP.String())
			}
		}
		updates[host] = list
	}
	m.allowMu.Lock()
	for host, list := range updates {
		m.hostAllowedIPs[host] = list
	}
	m.rebuildAllowedIPsLocked()
	m.allowMu.Unlock()
	m.closeDisallowedConns()
}

func (m *directConsensusMesh) rebuildAllowedIPsLocked() {
	rebuilt := make(map[string]struct{}, len(m.staticAllowedIPs)+len(m.hostAllowedIPs)*2)
	for ip := range m.staticAllowedIPs {
		rebuilt[ip] = struct{}{}
	}
	for host, list := range m.hostAllowedIPs {
		for _, ip := range list {
			if m.isWildcardLocalHostIP(host, ip) {
				continue
			}
			rebuilt[ip] = struct{}{}
		}
	}
	m.allowedIPs = rebuilt
}

func (m *directConsensusMesh) resolveHost(ctx context.Context, host string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	resolveCtx, cancel := context.WithTimeout(ctx, _directMeshDialTimeout)
	defer cancel()
	ips, err := m.lookupHost(resolveCtx, host)
	if err != nil {
		return false
	}
	list := make([]string, 0, len(ips))
	for _, ip := range ips {
		if ip.IP != nil {
			list = append(list, ip.IP.String())
		}
	}
	if len(list) == 0 {
		return false
	}
	m.allowMu.Lock()
	m.hostAllowedIPs[host] = list
	m.rebuildAllowedIPsLocked()
	m.allowMu.Unlock()
	return true
}

func (m *directConsensusMesh) isWildcardLocalHostIP(host, ip string) bool {
	if m.localIPs == nil || m.listenPort == "" || m.listenPort == "0" {
		return false
	}
	if _, isLocal := m.localIPs[ip]; !isLocal {
		return false
	}
	// Only treat resolved local IPs as self when the hostname is configured on
	// this mesh's own listen port.
	for _, p := range m.peers {
		h, port, err := net.SplitHostPort(p.addr)
		if err == nil && h == host && port != m.listenPort {
			return false
		}
	}
	return true
}

func (m *directConsensusMesh) isPeerSelfAddr(peerAddr string) bool {
	if m.localIPs == nil || m.listenPort == "" || m.listenPort == "0" {
		return false
	}
	host, port, err := net.SplitHostPort(peerAddr)
	if err != nil || port != m.listenPort {
		return false
	}
	if isLocalSelfHost(host, m.listenHost, m.localIPs) {
		return true
	}
	m.allowMu.RLock()
	resolved := m.hostAllowedIPs[host]
	m.allowMu.RUnlock()
	for _, ip := range resolved {
		if _, isLocal := m.localIPs[ip]; isLocal {
			return true
		}
	}
	return false
}

func (m *directConsensusMesh) isRemoteBlocked(remoteAddr string) bool {
	return m.isPeerBlocked != nil && m.isPeerBlocked(remoteAddr)
}

func (m *directConsensusMesh) isPeerAddrBlocked(peerAddr string) bool {
	if m.isPeerBlocked == nil {
		return false
	}
	if m.isRemoteBlocked(peerAddr) {
		return true
	}
	peerHost, _, err := net.SplitHostPort(peerAddr)
	if err != nil || net.ParseIP(peerHost) != nil {
		return false
	}
	m.allowMu.RLock()
	resolved := append([]string(nil), m.hostAllowedIPs[peerHost]...)
	m.allowMu.RUnlock()
	if len(resolved) == 0 {
		return false
	}
	for _, ip := range resolved {
		if !m.isRemoteBlocked(ip) {
			return false
		}
	}
	return true
}

func (m *directConsensusMesh) isOutboundConnAllowed(p *directMeshPeer, conn net.Conn) bool {
	return m.checkOutboundConnAllowed(p, conn, true)
}

func (m *directConsensusMesh) checkOutboundConnAllowed(p *directMeshPeer, conn net.Conn, refreshOnEmpty bool) bool {
	if conn == nil {
		return false
	}
	remoteStr := conn.RemoteAddr().String()
	if m.isRemoteBlocked(remoteStr) {
		return false
	}
	remoteHost, _, err := net.SplitHostPort(remoteStr)
	if err != nil {
		// Non-IP test transports (e.g. net.Pipe) only check explicit blocks above.
		return true
	}
	remoteIP := net.ParseIP(remoteHost)
	if remoteIP == nil {
		return true
	}
	remoteIPStr := remoteIP.String()
	if m.isRemoteBlocked(remoteIPStr) {
		return false
	}
	peerHost, peerPort, err := net.SplitHostPort(p.addr)
	if err == nil {
		if m.localIPs != nil && m.listenPort != "" && m.listenPort != "0" && peerPort == m.listenPort {
			if _, isLocal := m.localIPs[remoteIPStr]; isLocal {
				return false
			}
		}
		if net.ParseIP(peerHost) == nil {
			m.allowMu.RLock()
			resolved := m.hostAllowedIPs[peerHost]
			m.allowMu.RUnlock()
			if len(resolved) == 0 && refreshOnEmpty {
				if m.resolveHost(m.ctx, peerHost) {
					m.allowMu.RLock()
					resolved = m.hostAllowedIPs[peerHost]
					m.allowMu.RUnlock()
				}
			}
			if len(resolved) == 0 || !slices.Contains(resolved, remoteIPStr) {
				return false
			}
		}
	}
	if _, allowed := m.isAllowedRemote(conn.RemoteAddr()); !allowed {
		return false
	}
	return true
}

func (m *directConsensusMesh) registerInboundConn(conn net.Conn, remoteIP string) {
	m.connMu.Lock()
	m.inboundConnsMap[conn] = remoteIP
	m.connMu.Unlock()
}

func (m *directConsensusMesh) unregisterInboundConn(conn net.Conn) {
	m.connMu.Lock()
	delete(m.inboundConnsMap, conn)
	m.connMu.Unlock()
}

func (m *directConsensusMesh) setOutboundConn(p *directMeshPeer, conn net.Conn) {
	m.connMu.Lock()
	if conn == nil {
		delete(m.outboundConns, p)
	} else {
		m.outboundConns[p] = conn
	}
	m.connMu.Unlock()
}

func (m *directConsensusMesh) closeDisallowedConns() {
	m.connMu.Lock()
	var toClose []net.Conn
	for conn := range m.inboundConnsMap {
		_, allowed := m.isAllowedRemote(conn.RemoteAddr())
		if !allowed || m.isRemoteBlocked(conn.RemoteAddr().String()) {
			toClose = append(toClose, conn)
		}
	}
	for p, conn := range m.outboundConns {
		if !m.checkOutboundConnAllowed(p, conn, false) {
			toClose = append(toClose, conn)
		}
	}
	m.connMu.Unlock()
	for _, conn := range toClose {
		_ = conn.Close()
	}
}

func (m *directConsensusMesh) isAllowedRemote(remoteAddr net.Addr) (string, bool) {
	if len(m.staticAllowedIPs) == 0 && len(m.allowedHosts) == 0 {
		return "", false
	}
	host, _, err := net.SplitHostPort(remoteAddr.String())
	if err != nil {
		return "", false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "", false
	}
	ipStr := ip.String()
	m.allowMu.RLock()
	_, ok := m.allowedIPs[ipStr]
	m.allowMu.RUnlock()
	return ipStr, ok
}

func (m *directConsensusMesh) acquireInboundSlot(ip string) bool {
	if m.inboundConns.Add(1) > m.maxInbound {
		m.inboundConns.Add(-1)
		return false
	}
	m.ipMu.Lock()
	if m.maxPerIP > 0 && m.inboundByIP[ip] >= m.maxPerIP {
		m.ipMu.Unlock()
		m.inboundConns.Add(-1)
		return false
	}
	m.inboundByIP[ip]++
	m.ipMu.Unlock()
	return true
}

func (m *directConsensusMesh) releaseInboundSlot(ip string) {
	m.ipMu.Lock()
	if m.inboundByIP[ip] <= 1 {
		delete(m.inboundByIP, ip)
	} else {
		m.inboundByIP[ip]--
	}
	m.ipMu.Unlock()
	m.inboundConns.Add(-1)
}

func (m *directConsensusMesh) recordDrop(peerAddr, reason string) {
	m.droppedCount.Add(1)
	_p2pMsgCounter.WithLabelValues(
		"direct_consensus",
		msgTypeLabel(iotexrpc.MessageType_CONSENSUS),
		"out",
		"dropped",
	).Inc()
	log.L().Debug("direct consensus mesh dropped frame",
		zap.String("peer", peerAddr),
		zap.String("reason", reason))
}

// Broadcast fans out raw vote BroadcastMsg bytes non-blockingly to every
// configured direct consensus peer. Slow or offline peers drop their oldest
// queued frame (logged and counted) rather than stalling the caller.
func (m *directConsensusMesh) Broadcast(data []byte) (dropped int) {
	if m == nil || len(m.peers) == 0 {
		return 0
	}
	for _, p := range m.peers {
		select {
		case p.ch <- data:
		default:
			dropped++
			m.recordDrop(p.addr, "queue_full")
			select {
			case <-p.ch:
			default:
			}
			select {
			case p.ch <- data:
			default:
			}
		}
	}
	return dropped
}

func (m *directConsensusMesh) acceptLoop() {
	defer m.wg.Done()
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			select {
			case <-m.ctx.Done():
				return
			default:
				log.L().Debug("direct consensus mesh accept error", zap.Error(err))
				continue
			}
		}
		remoteIP, allowed := m.isAllowedRemote(conn.RemoteAddr())
		if !allowed || m.isRemoteBlocked(conn.RemoteAddr().String()) {
			log.L().Debug("direct consensus mesh rejected unauthorized peer",
				zap.String("remote", conn.RemoteAddr().String()))
			_ = conn.Close()
			continue
		}
		if !m.acquireInboundSlot(remoteIP) {
			log.L().Debug("direct consensus mesh inbound connection limit reached",
				zap.String("remote", conn.RemoteAddr().String()),
				zap.String("ip", remoteIP))
			_ = conn.Close()
			continue
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(15 * time.Second)
		}
		m.wg.Add(1)
		go m.readLoop(conn, remoteIP)
	}
}

func (m *directConsensusMesh) readLoop(conn net.Conn, remoteIP string) {
	defer m.wg.Done()
	m.registerInboundConn(conn, remoteIP)
	defer m.unregisterInboundConn(conn)
	defer m.releaseInboundSlot(remoteIP)
	defer conn.Close()

	// Re-check after registering so a concurrent DNS refresh or block cannot race.
	if _, allowed := m.isAllowedRemote(conn.RemoteAddr()); !allowed || m.isRemoteBlocked(conn.RemoteAddr().String()) {
		return
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-m.ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	var limiter *rate.Limiter
	if m.perConnRate > 0 && m.perConnBurst > 0 {
		limiter = rate.NewLimiter(m.perConnRate, m.perConnBurst)
	}

	r := bufio.NewReaderSize(conn, 64*1024)
	remote := conn.RemoteAddr().String()
	var lenBuf [4]byte
	var idleDeadline time.Time
	if m.idleReadTimeout > 0 {
		idleDeadline = time.Now().Add(m.idleReadTimeout)
	}
	for {
		if m.idleReadTimeout > 0 {
			if !time.Now().Before(idleDeadline) {
				return
			}
			_ = conn.SetReadDeadline(idleDeadline)
		} else {
			_ = conn.SetReadDeadline(time.Time{})
		}
		if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint32(lenBuf[:]))
		if n <= 0 || n > m.maxMsgSize {
			return
		}
		frameDeadline := time.Now().Add(_directMeshFrameReadTimeout)
		if m.idleReadTimeout > 0 && idleDeadline.Before(frameDeadline) {
			frameDeadline = idleDeadline
		}
		_ = conn.SetReadDeadline(frameDeadline)
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return
		}
		// Re-check allowlist and peer block status on every frame so DNS rotation
		// or runtime peer blocks terminate active inbound connections promptly.
		if _, allowed := m.isAllowedRemote(conn.RemoteAddr()); !allowed || m.isRemoteBlocked(remote) {
			return
		}
		// Enforce per-connection rate limit before protobuf decoding and
		// signature verification; rate-limited frames do not extend idleDeadline.
		if limiter != nil && !limiter.Allow() {
			continue
		}
		switch m.onMessage(m.ctx, remote, payload) {
		case directFrameValid:
			if m.idleReadTimeout > 0 {
				idleDeadline = time.Now().Add(m.idleReadTimeout)
			}
		case directFrameMalformed:
			return
		case directFrameIgnored:
			// Keep connection open (e.g. duplicate/stale vote), but do not
			// refresh idleDeadline so invalid floods cannot hold slots.
		}
	}
}

func watchOutboundClose(conn net.Conn) <-chan struct{} {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		var buf [1]byte
		for {
			if _, err := conn.Read(buf[:]); err != nil {
				return
			}
		}
	}()
	return closed
}

func (m *directConsensusMesh) senderLoop(p *directMeshPeer) {
	defer m.wg.Done()
	var conn net.Conn
	var connClosed <-chan struct{}
	var hdr [4]byte

	closeConn := func() {
		if conn != nil {
			m.setOutboundConn(p, nil)
			_ = conn.Close()
			conn = nil
			connClosed = nil
		}
	}
	defer closeConn()

	var localAddr net.Addr
	if host, _, err := net.SplitHostPort(m.listenAddr); err == nil {
		if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() {
			localAddr = &net.TCPAddr{IP: ip}
		}
	}

	dial := func() bool {
		if m.isPeerSelfAddr(p.addr) || m.isPeerAddrBlocked(p.addr) {
			return false
		}
		var (
			c   net.Conn
			err error
		)
		if m.dialContext != nil {
			c, err = m.dialContext(m.ctx, "tcp", p.addr)
		} else {
			dialer := net.Dialer{Timeout: _directMeshDialTimeout, LocalAddr: localAddr}
			c, err = dialer.DialContext(m.ctx, "tcp", p.addr)
		}
		if err != nil {
			return false
		}
		if !m.isOutboundConnAllowed(p, c) {
			_ = c.Close()
			return false
		}
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(15 * time.Second)
		}
		conn = c
		m.setOutboundConn(p, c)
		// Re-check after registering so a concurrent DNS refresh or block cannot race.
		if !m.checkOutboundConnAllowed(p, c, false) {
			closeConn()
			return false
		}
		connClosed = watchOutboundClose(c)
		return true
	}

	writeFrame := func(data []byte) error {
		binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
		_ = conn.SetWriteDeadline(time.Now().Add(_directMeshWriteTimeout))
		bufs := net.Buffers{hdr[:], data}
		_, err := bufs.WriteTo(conn)
		return err
	}

	// Eagerly establish the TCP link at startup so the very first block is 1-hop.
	dial()
	retryTicker := time.NewTicker(_directMeshRetryInterval)
	defer retryTicker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-connClosed:
			// Peer closed/restarted: tear down immediately so next frame dials fresh.
			closeConn()
		case <-retryTicker.C:
			if conn != nil && !m.checkOutboundConnAllowed(p, conn, false) {
				closeConn()
			}
			if conn == nil {
				dial()
			}
		case data := <-p.ch:
			if connClosed != nil {
				select {
				case <-connClosed:
					closeConn()
				default:
				}
			}
			if conn != nil && !m.checkOutboundConnAllowed(p, conn, false) {
				closeConn()
			}
			if conn == nil && !dial() {
				m.recordDrop(p.addr, "dial_failed")
				continue
			}
			if err := writeFrame(data); err != nil {
				// Peer may have restarted mid-flight; reconnect and resend once.
				closeConn()
				m.resendCount.Add(1)
				if !dial() {
					m.recordDrop(p.addr, "resend_dial_failed")
					continue
				}
				if rErr := writeFrame(data); rErr != nil {
					closeConn()
					m.recordDrop(p.addr, "resend_failed")
				}
			}
		}
	}
}
