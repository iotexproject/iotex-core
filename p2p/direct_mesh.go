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
	"sync"
	"sync/atomic"
	"time"

	"github.com/iotexproject/go-pkgs/cache/lru"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

const (
	_directMeshSendQueue        = 256
	_directMeshDialTimeout      = 2 * time.Second
	_directMeshWriteTimeout     = 2 * time.Second
	_directMeshFrameReadTimeout = 15 * time.Second
	_directMeshRetryInterval    = 500 * time.Millisecond
	_directMeshDNSRefreshMin    = 30 * time.Second
	_directMeshMinInboundCap    = 64
	_directMeshSeenCacheSize    = 4096
)

type directMeshPeer struct {
	addr string
	ch   chan []byte
}

// directSeenCache provides atomic check-and-mark deduplication of signed
// CONSENSUS wire payloads shared between the 1-hop direct mesh and GossipSub.
type directSeenCache struct {
	mu    sync.Mutex
	cache *lru.Cache
}

func newDirectSeenCache(size int) *directSeenCache {
	return &directSeenCache{cache: lru.New(size)}
}

func (c *directSeenCache) has(h hash.Hash256) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	_, ok := c.cache.Get(h)
	c.mu.Unlock()
	return ok
}

// markIfNew inserts h and returns true iff h was not already present.
func (c *directSeenCache) markIfNew(h hash.Hash256) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.cache.Get(h); ok {
		return false
	}
	c.cache.Add(h, struct{}{})
	return true
}

// directConsensusMesh maintains persistent TCP_NODELAY links among active
// consensus delegates so CONSENSUS messages propagate in 1 hop (0.5 RTT)
// instead of traversing multi-hop GossipSub (D=6) or paying multistream
// per-message negotiation RTT.
//
// Every message carried over this mesh is an already-signed consensus
// BroadcastMsg validated by the exact same ChainID / envelope / signature /
// dedup checks as GossipSub ingress. Inbound connections are restricted to
// configured peer IPs (when DirectConsensusPeers is non-empty) and bounded by
// a hard concurrent connection cap. Non-validator nodes continue receiving
// consensus messages via GossipSub as usual.
type directConsensusMesh struct {
	listenAddr string
	maxMsgSize int
	maxInbound int64
	onMessage  func(ctx context.Context, remoteAddr string, data []byte)

	peers    []*directMeshPeer
	listener net.Listener

	allowMu      sync.RWMutex
	allowedIPs   map[string]struct{}
	allowedHosts []string
	lastResolve  time.Time

	inboundConns atomic.Int64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newDirectConsensusMesh(
	listenAddr string,
	peerAddrs []string,
	maxMsgSize int,
	onMessage func(ctx context.Context, remoteAddr string, data []byte),
) *directConsensusMesh {
	if maxMsgSize <= 0 {
		maxMsgSize = 12 * 1024 * 1024
	}
	seen := make(map[string]struct{}, len(peerAddrs))
	peers := make([]*directMeshPeer, 0, len(peerAddrs))
	allowedIPs := make(map[string]struct{}, len(peerAddrs))
	seenHosts := make(map[string]struct{})
	var allowedHosts []string

	for _, addr := range peerAddrs {
		if addr == "" || addr == listenAddr {
			continue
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
				allowedIPs[ip.String()] = struct{}{}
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
		listenAddr:   listenAddr,
		maxMsgSize:   maxMsgSize,
		maxInbound:   maxInbound,
		onMessage:    onMessage,
		peers:        peers,
		allowedIPs:   allowedIPs,
		allowedHosts: allowedHosts,
	}
}

func (m *directConsensusMesh) Start(parentCtx context.Context) error {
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

func (m *directConsensusMesh) resolveAllowedHosts(ctx context.Context) {
	if len(m.allowedHosts) == 0 {
		return
	}
	resolveCtx, cancel := context.WithTimeout(ctx, _directMeshDialTimeout)
	defer cancel()
	resolved := make(map[string]struct{})
	for _, host := range m.allowedHosts {
		ips, err := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
		if err != nil {
			continue
		}
		for _, ip := range ips {
			resolved[ip.IP.String()] = struct{}{}
		}
	}
	m.allowMu.Lock()
	for ip := range resolved {
		m.allowedIPs[ip] = struct{}{}
	}
	m.lastResolve = time.Now()
	m.allowMu.Unlock()
}

func (m *directConsensusMesh) isAllowedRemote(remoteAddr net.Addr) bool {
	if len(m.peers) == 0 {
		return true
	}
	host, _, err := net.SplitHostPort(remoteAddr.String())
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	ipStr := ip.String()
	m.allowMu.RLock()
	_, ok := m.allowedIPs[ipStr]
	needRefresh := !ok && len(m.allowedHosts) > 0 && time.Since(m.lastResolve) >= _directMeshDNSRefreshMin
	m.allowMu.RUnlock()
	if ok {
		return true
	}
	if !needRefresh {
		return false
	}
	m.resolveAllowedHosts(m.ctx)
	m.allowMu.RLock()
	_, ok = m.allowedIPs[ipStr]
	m.allowMu.RUnlock()
	return ok
}

// Broadcast fans out raw BroadcastMsg bytes non-blockingly to every configured
// direct consensus peer. Slow or offline peers drop their own frames rather
// than stalling the caller.
func (m *directConsensusMesh) Broadcast(data []byte) {
	if m == nil || len(m.peers) == 0 {
		return
	}
	for _, p := range m.peers {
		select {
		case p.ch <- data:
		default:
			// Drop oldest queued message to keep consensus fresh under stalls.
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
		if !m.isAllowedRemote(conn.RemoteAddr()) {
			log.L().Debug("direct consensus mesh rejected unauthorized peer",
				zap.String("remote", conn.RemoteAddr().String()))
			_ = conn.Close()
			continue
		}
		if m.inboundConns.Add(1) > m.maxInbound {
			m.inboundConns.Add(-1)
			log.L().Debug("direct consensus mesh inbound connection limit reached",
				zap.String("remote", conn.RemoteAddr().String()))
			_ = conn.Close()
			continue
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(15 * time.Second)
		}
		m.wg.Add(1)
		go m.readLoop(conn)
	}
}

func (m *directConsensusMesh) readLoop(conn net.Conn) {
	defer m.wg.Done()
	defer m.inboundConns.Add(-1)
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-m.ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	r := bufio.NewReaderSize(conn, 64*1024)
	remote := conn.RemoteAddr().String()
	var lenBuf [4]byte
	for {
		// Allow idle persistent links between rounds while bounding partial-frame reads.
		_ = conn.SetReadDeadline(time.Time{})
		if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint32(lenBuf[:]))
		if n <= 0 || n > m.maxMsgSize {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(_directMeshFrameReadTimeout))
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return
		}
		m.onMessage(m.ctx, remote, payload)
	}
}

func (m *directConsensusMesh) senderLoop(p *directMeshPeer) {
	defer m.wg.Done()
	var conn net.Conn
	var hdr [4]byte

	closeConn := func() {
		if conn != nil {
			_ = conn.Close()
			conn = nil
		}
	}
	defer closeConn()

	var localAddr net.Addr
	if host, _, err := net.SplitHostPort(m.listenAddr); err == nil {
		if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() {
			localAddr = &net.TCPAddr{IP: ip}
		}
	}

	dial := func() net.Conn {
		dialer := net.Dialer{Timeout: _directMeshDialTimeout, LocalAddr: localAddr}
		c, err := dialer.DialContext(m.ctx, "tcp", p.addr)
		if err != nil {
			return nil
		}
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(15 * time.Second)
		}
		return c
	}

	// Eagerly establish the TCP link at startup so the very first block is 1-hop.
	conn = dial()
	retryTicker := time.NewTicker(_directMeshRetryInterval)
	defer retryTicker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-retryTicker.C:
			if conn == nil {
				conn = dial()
			}
		case data := <-p.ch:
			if conn == nil {
				conn = dial()
				if conn == nil {
					continue
				}
			}
			binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
			_ = conn.SetWriteDeadline(time.Now().Add(_directMeshWriteTimeout))
			bufs := net.Buffers{hdr[:], data}
			if _, err := bufs.WriteTo(conn); err != nil {
				closeConn()
			}
		}
	}
}
