// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/server/itx"
)

const (
	maxArenaRequestBodyBytes = 4 << 20   // 4 MiB
	maxRelayRequestBodyBytes = 256 << 10 // 256 KiB
	maxRelayCreateValueIOTX  = 1000
	relayRateLimitWindow     = 10 * time.Second
	relayRateLimitBurst      = 20
	relayMaxConcurrent       = 4
	defaultBodyReadTimeout   = 15 * time.Second
	maxBunkerNetActionGas    = 80_000_000
)

// ArenaOptions configures the optional Arena Web UI + /rpc proxy HTTP server.
type ArenaOptions struct {
	ServeAddr        string
	ArenaDir         string
	AllowRemote      bool
	AllowCORSOrigins []string
	BodyReadTimeout  time.Duration
}

// Cluster manages a running multi-validator BunkerNet (ChainID=4691) cluster
// and optional Arena Web UI + /rpc reverse proxy server.
type Cluster struct {
	Manifest   *Manifest
	Configs    []config.Config
	Servers    []*itx.Server
	RPC        *RPCClient
	ArenaURL   string
	arenaSvr   *http.Server
	tempDir    string
	seedMu     sync.RWMutex
	seedResult *SeedResult
	factory    common.Address
}

// ResolveArenaDir locates web/bunkernet-arena relative to cwd or executable.
func ResolveArenaDir(explicit string) (string, error) {
	if explicit != "" {
		info, err := os.Stat(explicit)
		if err != nil || !info.IsDir() {
			return "", errors.Errorf("invalid arena dir %q", explicit)
		}
		return explicit, nil
	}
	candidates := []string{
		filepath.Join("web", "bunkernet-arena"),
		filepath.Join("..", "web", "bunkernet-arena"),
		filepath.Join("..", "..", "web", "bunkernet-arena"),
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "web", "bunkernet-arena"),
			filepath.Join(dir, "..", "web", "bunkernet-arena"),
			filepath.Join(dir, "..", "..", "web", "bunkernet-arena"),
		)
	}
	for _, c := range candidates {
		if info, err := os.Stat(filepath.Join(c, "index.html")); err == nil && !info.IsDir() {
			abs, err := filepath.Abs(c)
			if err == nil {
				return abs, nil
			}
			return c, nil
		}
	}
	return "", errors.New("could not locate web/bunkernet-arena directory; pass --arena-dir")
}

// StartCluster boots a live BunkerNet cluster and optionally starts the Arena HTTP server.
func StartCluster(ctx context.Context, opts NetworkOptions, serveArenaAddr, arenaDir string) (*Cluster, error) {
	return StartClusterWithOptions(ctx, opts, ArenaOptions{
		ServeAddr: serveArenaAddr,
		ArenaDir:  arenaDir,
	})
}

// StartClusterWithOptions boots a live BunkerNet cluster and optionally starts the
// Arena HTTP server with explicit binding and CORS policy options.
func StartClusterWithOptions(ctx context.Context, opts NetworkOptions, arenaOpts ArenaOptions) (*Cluster, error) {
	var tempDir string
	if opts.OutDir == "" {
		td, err := os.MkdirTemp("", "bunkernet-cluster-*")
		if err != nil {
			return nil, err
		}
		tempDir = td
		opts.OutDir = td
	}

	manifest, cfgs, err := EnsureOrLoadNetwork(opts)
	if err != nil {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, err
	}

	_ = log.InitLoggers(cfgs[0].Log, cfgs[0].SubLogs, zap.AddCaller())
	genesis.SetGenesisTimestamp(cfgs[0].Genesis.Timestamp)
	block.SetGenesisHash(&cfgs[0].Genesis)

	svrs := make([]*itx.Server, len(cfgs))
	for i := range cfgs {
		svr, err := itx.NewServer(cfgs[i])
		if err != nil {
			stopServers(svrs[:i])
			if tempDir != "" {
				_ = os.RemoveAll(tempDir)
			}
			return nil, errors.Wrapf(err, "create validator-%d server", i)
		}
		svrs[i] = svr
	}

	// Start node 0 (bootstrap) first so peers can dial cleanly.
	if err := svrs[0].Start(ctx); err != nil {
		stopServers(svrs)
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, errors.Wrap(err, "start validator-0")
	}
	for i := 1; i < len(svrs); i++ {
		if err := svrs[i].Start(ctx); err != nil {
			stopServers(svrs[:i])
			if tempDir != "" {
				_ = os.RemoveAll(tempDir)
			}
			return nil, errors.Wrapf(err, "start validator-%d", i)
		}
	}

	rpcEndpoint := fmt.Sprintf("http://127.0.0.1:%d", manifest.Validators[0].HTTPPort)
	rpc := NewRPCClient(rpcEndpoint, uint64(manifest.EVMChainID))
	c := &Cluster{
		Manifest: manifest,
		Configs:  cfgs,
		Servers:  svrs,
		RPC:      rpc,
		tempDir:  tempDir,
	}

	// Wait for PQ-TLS peer connections when N > 1.
	if len(svrs) > 1 {
		if err := waitForPQTLSConnectivity(ctx, svrs, 30*time.Second); err != nil {
			_ = c.Stop(context.Background())
			return nil, err
		}
	}

	// Wait for live Web3 RPC and first block production (scaled by block interval).
	startupTimeout := parseBlockInterval(manifest)*3 + 30*time.Second
	if startupTimeout < 30*time.Second {
		startupTimeout = 30 * time.Second
	}
	if err := rpc.WaitForHealthy(ctx, 1, startupTimeout); err != nil {
		_ = c.Stop(context.Background())
		return nil, err
	}

	if arenaOpts.ServeAddr != "" {
		dir, err := ResolveArenaDir(arenaOpts.ArenaDir)
		if err != nil {
			_ = c.Stop(context.Background())
			return nil, err
		}
		arenaOpts.ArenaDir = dir
		if err := c.startArenaServerWithOpts(arenaOpts, rpcEndpoint); err != nil {
			_ = c.Stop(context.Background())
			return nil, err
		}
	}

	return c, nil
}

// SetSeedResult records seeded scheme, vault, and CipherAccountFactory metadata for /api/cluster and /api/network.
func (c *Cluster) SetSeedResult(sr *SeedResult) {
	c.seedMu.Lock()
	defer c.seedMu.Unlock()
	c.seedResult = sr
	if sr != nil && common.IsHexAddress(sr.CipherAccountFactory) {
		c.factory = common.HexToAddress(sr.CipherAccountFactory)
	}
}

// SetCipherAccountFactory records the deployed CipherAccountFactory address for /api/cluster and /api/relay-cipher-tx.
func (c *Cluster) SetCipherAccountFactory(addr common.Address) {
	c.seedMu.Lock()
	defer c.seedMu.Unlock()
	c.factory = addr
}

func (c *Cluster) factoryAddress() common.Address {
	c.seedMu.RLock()
	defer c.seedMu.RUnlock()
	if c.factory != (common.Address{}) {
		return c.factory
	}
	if c.seedResult != nil && common.IsHexAddress(c.seedResult.CipherAccountFactory) {
		return common.HexToAddress(c.seedResult.CipherAccountFactory)
	}
	return common.Address{}
}

func (c *Cluster) relayerAccount() *AccountInfo {
	if c.Manifest == nil {
		return nil
	}
	if acc := findAccount(c.Manifest, "relayer"); acc != nil && acc.PrivKeyHex != "" {
		return acc
	}
	if acc := findAccount(c.Manifest, "supplier"); acc != nil && acc.PrivKeyHex != "" {
		return acc
	}
	return nil
}

// Stop shuts down the Arena HTTP server and all validator servers.
func (c *Cluster) Stop(ctx context.Context) error {
	var firstErr error
	if c.arenaSvr != nil {
		if err := c.arenaSvr.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for i := len(c.Servers) - 1; i >= 0; i-- {
		if c.Servers[i] != nil {
			if err := c.Servers[i].Stop(ctx); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if c.tempDir != "" {
		_ = os.RemoveAll(c.tempDir)
	}
	return firstErr
}

func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.TrimSpace(host), "[]")
	if h == "" {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func extractHostname(hostPort string) string {
	trimmed := strings.TrimSpace(hostPort)
	if trimmed == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		return strings.Trim(h, "[]")
	}
	return strings.Trim(trimmed, "[]")
}

func isAllowedLoopbackHostHeader(reqHost string) bool {
	h := extractHostname(reqHost)
	return h == "127.0.0.1" || strings.EqualFold(h, "localhost") || h == "::1"
}

func normalizeArenaServeAddr(rawAddr string, allowRemote bool) (string, bool, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(rawAddr))
	if err != nil {
		return "", false, errors.Wrapf(err, "invalid arena listen address %q", rawAddr)
	}
	if host == "" {
		if !allowRemote {
			host = "127.0.0.1"
		}
	}
	loopback := isLoopbackHost(host)
	if !loopback && !allowRemote {
		return "", false, errors.Errorf("refusing non-loopback Arena listen address %q without --allow-remote-arena", rawAddr)
	}
	return net.JoinHostPort(host, port), loopback, nil
}

func parseAllowedCORSOrigins(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		for _, part := range strings.Split(entry, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if trimmed == "*" {
				return nil, errors.New("wildcard '*' is not permitted in --allow-cors-origin; specify explicit origin URLs")
			}
			u, err := url.Parse(trimmed)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
				return nil, errors.Errorf("invalid --allow-cors-origin %q", trimmed)
			}
			out = append(out, strings.ToLower(u.Scheme)+"://"+strings.ToLower(u.Host))
		}
	}
	return out, nil
}

func isOriginAllowed(origin, reqHost string, isLoopback bool, allowedCORSOrigins []string) bool {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	normalized := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	for _, allowed := range allowedCORSOrigins {
		if normalized == allowed {
			return true
		}
	}
	if reqHost != "" && strings.EqualFold(u.Host, reqHost) {
		return true
	}
	if isLoopback && isLoopbackHost(u.Hostname()) {
		return true
	}
	return false
}

func (c *Cluster) startArenaServerWithOpts(opts ArenaOptions, rpcEndpoint string) error {
	listenAddr, isLoopback, err := normalizeArenaServeAddr(opts.ServeAddr, opts.AllowRemote)
	if err != nil {
		return err
	}
	allowedOrigins, err := parseAllowedCORSOrigins(opts.AllowCORSOrigins)
	if err != nil {
		return err
	}

	target, err := url.Parse(rpcEndpoint)
	if err != nil {
		return err
	}

	stripCORSHeaders := func(hdr http.Header) {
		hdr.Del("Access-Control-Allow-Origin")
		hdr.Del("Access-Control-Allow-Methods")
		hdr.Del("Access-Control-Allow-Headers")
		hdr.Del("Access-Control-Allow-Credentials")
	}
	applyOriginHeaders := func(hdr http.Header, origin string) {
		stripCORSHeaders(hdr)
		if origin == "" {
			return
		}
		hdr.Set("Vary", "Origin")
		hdr.Set("Access-Control-Allow-Origin", origin)
		hdr.Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
		hdr.Set("Access-Control-Allow-Headers", "Content-Type")
	}

	proxy := httputil.NewSingleHostReverseProxy(target)
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.URL.Path = "/"
		req.URL.RawPath = "/"
		req.Host = target.Host
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		// Strip upstream wildcard CORS headers; protected middleware already sets exact validated headers once.
		stripCORSHeaders(resp.Header)
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, proxyErr error) {
		var maxErr *http.MaxBytesError
		if errors.As(proxyErr, &maxErr) {
			http.Error(w, "request body exceeds maximum allowed size", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "upstream JSON-RPC proxy error", http.StatusBadGateway)
	}

	limiter := newRelayRateLimiter(relayRateLimitBurst, relayRateLimitWindow, relayMaxConcurrent)
	bodyReadTimeout := opts.BodyReadTimeout
	if bodyReadTimeout <= 0 {
		bodyReadTimeout = defaultBodyReadTimeout
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.ContentLength > maxArenaRequestBodyBytes {
			http.Error(w, "request body exceeds maximum allowed size", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxArenaRequestBodyBytes)
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout))
		bodyBytes, rerr := io.ReadAll(r.Body)
		if rerr != nil {
			// Skip post-handler body draining and close slow/broken connections immediately.
			w.Header().Set("Connection", "close")
			var maxErr *http.MaxBytesError
			if errors.As(rerr, &maxErr) {
				http.Error(w, "request body exceeds maximum allowed size", http.StatusRequestEntityTooLarge)
				return
			}
			if isReadTimeoutErr(rerr) {
				http.Error(w, "request body read timeout", http.StatusRequestTimeout)
				return
			}
			http.Error(w, "failed reading request body", http.StatusBadRequest)
			return
		}
		_ = rc.SetReadDeadline(time.Time{})
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
		proxy.ServeHTTP(w, r)
	})

	networkMetaHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxArenaRequestBodyBytes)
		w.Header().Set("Content-Type", "application/json")
		c.seedMu.RLock()
		sr := c.seedResult
		factoryAddr := c.factory
		c.seedMu.RUnlock()
		if factoryAddr == (common.Address{}) && sr != nil && common.IsHexAddress(sr.CipherAccountFactory) {
			factoryAddr = common.HexToAddress(sr.CipherAccountFactory)
		}
		var factoryHex string
		if factoryAddr != (common.Address{}) {
			factoryHex = factoryAddr.Hex()
		}
		payload := map[string]any{
			"chainId":              c.Manifest.EVMChainID,
			"chainIdHex":           fmt.Sprintf("0x%x", c.Manifest.EVMChainID),
			"nativeChainId":        c.Manifest.ChainID,
			"rpcUrl":               "/rpc",
			"directRpcUrl":         rpcEndpoint,
			"validators":           len(c.Manifest.Validators),
			"pqTls":                true,
			"strictPqTls":          true,
			"blockInterval":        c.Manifest.BlockInterval,
			"bunkerNetHeight":      c.Manifest.BunkerNetHeight,
			"qConStageAHeight":     c.Manifest.QConStageAHeight,
			"qConDualHeight":       c.Manifest.QConDualHeight,
			"qConPureHeight":       c.Manifest.QConPureHeight,
			"cipherAccountFactory": factoryHex,
			"relayerEnabled":       c.relayerAccount() != nil,
			"precompiles": map[string]string{
				"cipherRegistry": bunkernet.AddrCipherRegistry.Hex(),
				"bountyVault":    bunkernet.AddrBountyVault.Hex(),
				"sandbox":        bunkernet.AddrSandbox.Hex(),
				"pqVerifier":     bunkernet.AddrPQVerifier.Hex(),
				"burnSink":       bunkernet.AddrBurnSink.Hex(),
			},
			"seeded": sr,
		}
		_ = json.NewEncoder(w).Encode(payload)
	}
	mux.HandleFunc("/api/cluster", networkMetaHandler)
	mux.HandleFunc("/api/network", networkMetaHandler)
	mux.HandleFunc("/api/relay-cipher-tx", c.handleRelayCipherTx(limiter, bodyReadTimeout))
	mux.Handle("/", http.FileServer(http.Dir(opts.ArenaDir)))

	protected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isLoopback && !isAllowedLoopbackHostHeader(r.Host) {
			http.Error(w, "forbidden Host header", http.StatusForbidden)
			return
		}
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin != "" {
			if !isOriginAllowed(origin, r.Host, isLoopback, allowedOrigins) {
				http.Error(w, "forbidden Origin", http.StatusForbidden)
				return
			}
			applyOriginHeaders(w.Header(), origin)
		} else if r.Method == http.MethodOptions {
			http.Error(w, "preflight requires allowed Origin", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return errors.Wrapf(err, "listen arena server on %s", listenAddr)
	}
	c.ArenaURL = fmt.Sprintf("http://%s", ln.Addr().String())
	c.arenaSvr = &http.Server{
		Handler:           protected,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		if err := c.arenaSvr.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.L().Error("Arena HTTP server exited", zap.Error(err))
		}
	}()
	return nil
}

type relayTxRequest struct {
	To       string `json:"to"`
	Data     string `json:"data"`
	ValueRau string `json:"valueRau,omitempty"`
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func isReadTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (c *Cluster) handleRelayCipherTx(limiter *relayRateLimiter, bodyReadTimeout time.Duration) http.HandlerFunc {
	if bodyReadTimeout <= 0 {
		bodyReadTimeout = defaultBodyReadTimeout
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if r.ContentLength > maxRelayRequestBodyBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body exceeds 256 KiB limit")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRelayRequestBodyBytes)

		relayer := c.relayerAccount()
		if relayer == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "devnet relayer unavailable (no local manifest account)")
			return
		}
		factoryAddr := c.factoryAddress()
		if factoryAddr == (common.Address{}) {
			writeJSONError(w, http.StatusServiceUnavailable, "CipherAccountFactory is not configured on this cluster")
			return
		}

		// Bound and read the full request body to EOF BEFORE acquiring the concurrency slot so slow/partial uploads cannot stall the relayer.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout))

		bodyBytes, rerr := io.ReadAll(r.Body)
		if rerr != nil {
			w.Header().Set("Connection", "close")
			var maxErr *http.MaxBytesError
			if errors.As(rerr, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "request body exceeds 256 KiB limit")
				return
			}
			if isReadTimeoutErr(rerr) {
				writeJSONError(w, http.StatusRequestTimeout, "request body read timeout")
				return
			}
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("failed reading request body: %v", rerr))
			return
		}
		_ = rc.SetReadDeadline(time.Time{})

		var req relayTxRequest
		dec := json.NewDecoder(bytes.NewReader(bodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, "unexpected trailing JSON data")
			return
		}
		if !common.IsHexAddress(strings.TrimSpace(req.To)) {
			writeJSONError(w, http.StatusBadRequest, "invalid target address")
			return
		}
		toAddr := common.HexToAddress(strings.TrimSpace(req.To))
		if toAddr == (common.Address{}) {
			writeJSONError(w, http.StatusBadRequest, "zero target address is forbidden")
			return
		}
		rawHex := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(req.Data), "0x"), "0X")
		data, err := hex.DecodeString(rawHex)
		if err != nil || len(data) < 4 {
			writeJSONError(w, http.StatusBadRequest, "invalid calldata hex")
			return
		}
		valueRau, err := parseRelayValueRau(req.ValueRau)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}

		sel := data[:4]
		createMethod := account.FactoryABI.Methods["createAccount"]
		execMethod := account.AccountABI.Methods["executeWithCipher"]
		execBatchMethod := account.AccountABI.Methods["executeBatchWithCipher"]

		var isExecCall bool
		switch {
		case bytes.Equal(sel, createMethod.ID):
			if toAddr != factoryAddr {
				writeJSONError(w, http.StatusForbidden, "createAccount must target the cluster CipherAccountFactory")
				return
			}
			maxVal := unit.ConvertIotxToRau(maxRelayCreateValueIOTX)
			if valueRau.Cmp(maxVal) > 0 {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("relay createAccount funding capped at %d IOTX", maxRelayCreateValueIOTX))
				return
			}
			args, uerr := createMethod.Inputs.Unpack(data[4:])
			if uerr != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid createAccount args: %v", uerr))
				return
			}
			repacked, perr := createMethod.Inputs.Pack(args...)
			if perr != nil || !bytes.Equal(repacked, data[4:]) {
				writeJSONError(w, http.StatusBadRequest, "non-canonical createAccount calldata")
				return
			}

		case bytes.Equal(sel, execMethod.ID) || bytes.Equal(sel, execBatchMethod.ID):
			if valueRau.Sign() != 0 {
				writeJSONError(w, http.StatusBadRequest, "executeWithCipher / executeBatchWithCipher must send 0 msg.value")
				return
			}
			method := execMethod
			if bytes.Equal(sel, execBatchMethod.ID) {
				method = execBatchMethod
			}
			args, uerr := method.Inputs.Unpack(data[4:])
			if uerr != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid %s args: %v", method.Name, uerr))
				return
			}
			repacked, perr := method.Inputs.Pack(args...)
			if perr != nil || !bytes.Equal(repacked, data[4:]) {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("non-canonical %s calldata", method.Name))
				return
			}
			isExecCall = true

		default:
			writeJSONError(w, http.StatusForbidden, "relayer permits only CipherAccountFactory.createAccount or PluggableCipherAccount.executeWithCipher / executeBatchWithCipher")
			return
		}

		release, ok := limiter.tryAcquire()
		if !ok {
			writeJSONError(w, http.StatusTooManyRequests, "relayer rate limit exceeded; retry shortly")
			return
		}
		defer release()

		if isExecCall {
			code, cerr := c.RPC.CodeAt(r.Context(), toAddr)
			if cerr != nil {
				writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("verify smart account code: %v", cerr))
				return
			}
			expectedRuntime := account.EIP1167InitCode(crypto.CreateAddress(factoryAddr, 1))[10:]
			if !bytes.Equal(code, expectedRuntime) {
				writeJSONError(w, http.StatusForbidden, "target is not a deployed EIP-1167 PluggableCipherAccount clone from this cluster factory")
				return
			}
		}

		relayCtx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()

		relayerAddr := common.HexToAddress(relayer.EthAddr)
		estGas, err := c.RPC.EstimateGas(relayCtx, relayerAddr, &toAddr, valueRau, data)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("preflight simulation failed: %v", err))
			return
		}
		if estGas > maxBunkerNetActionGas {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("estimated gas %d exceeds action gas limit %d", estGas, maxBunkerNetActionGas))
			return
		}
		gasLimit := estGas*12/10 + 50_000
		if gasLimit > maxBunkerNetActionGas {
			gasLimit = maxBunkerNetActionGas
		}

		txHash, err := c.RPC.SendTx(relayCtx, relayer.PrivKeyHex, toAddr, valueRau, data, gasLimit)
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("relay submit failed: %v", err))
			return
		}
		rcpt, err := c.RPC.WaitReceipt(relayCtx, txHash, 45*time.Second)
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("relay confirmation failed: %v", err))
			return
		}

		resp := map[string]any{
			"txHash":      rcpt.TransactionHash,
			"blockNumber": rcpt.BlockNumber,
			"gasUsed":     rcpt.GasUsed,
			"status":      rcpt.Status,
			"logs":        rcpt.Logs,
		}
		if acctCreatedTopic := account.FactoryABI.Events["AccountCreated"].ID.Hex(); acctCreatedTopic != "" {
			for _, lg := range rcpt.Logs {
				if len(lg.Topics) >= 2 && strings.EqualFold(lg.Topics[0], acctCreatedTopic) {
					resp["accountAddress"] = common.HexToAddress(lg.Topics[1]).Hex()
					break
				}
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}
}

func parseRelayValueRau(raw string) (*big.Int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return big.NewInt(0), nil
	}
	var v *big.Int
	var ok bool
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		v, ok = new(big.Int).SetString(s[2:], 16)
	} else {
		v, ok = new(big.Int).SetString(s, 10)
	}
	if !ok || v.Sign() < 0 {
		return nil, errors.Errorf("invalid non-negative valueRau %q", raw)
	}
	return v, nil
}

type relayRateLimiter struct {
	mu          sync.Mutex
	window      time.Duration
	burst       int
	maxInFlight int
	inFlight    int
	timestamps  []time.Time
}

func newRelayRateLimiter(burst int, window time.Duration, maxInFlight int) *relayRateLimiter {
	return &relayRateLimiter{
		window:      window,
		burst:       burst,
		maxInFlight: maxInFlight,
	}
}

func (l *relayRateLimiter) tryAcquire() (func(), bool) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.inFlight >= l.maxInFlight {
		return nil, false
	}
	cutoff := now.Add(-l.window)
	keep := l.timestamps[:0]
	for _, ts := range l.timestamps {
		if ts.After(cutoff) {
			keep = append(keep, ts)
		}
	}
	l.timestamps = keep
	if len(l.timestamps) >= l.burst {
		return nil, false
	}
	l.timestamps = append(l.timestamps, now)
	l.inFlight++
	return func() {
		l.mu.Lock()
		if l.inFlight > 0 {
			l.inFlight--
		}
		l.mu.Unlock()
	}, true
}

func waitForPQTLSConnectivity(ctx context.Context, svrs []*itx.Server, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		peers, err := svrs[0].P2PAgent().ConnectedPeers()
		if err == nil && len(peers) >= len(svrs)-1 {
			allPQ := true
			for _, p := range peers {
				pqInfo, ok := svrs[0].P2PAgent().PeerPQIdentity(p.ID)
				if !ok || !pqInfo.PQAuthenticated {
					allPQ = false
					break
				}
			}
			if allPQ {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return errors.New("timeout waiting for strict PQ-TLS peer connectivity")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func stopServers(svrs []*itx.Server) {
	for i := len(svrs) - 1; i >= 0; i-- {
		if svrs[i] != nil {
			_ = svrs[i].Stop(context.Background())
		}
	}
}
