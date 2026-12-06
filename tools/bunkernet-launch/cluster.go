// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/server/itx"
)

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

	if serveArenaAddr != "" {
		dir, err := ResolveArenaDir(arenaDir)
		if err != nil {
			_ = c.Stop(context.Background())
			return nil, err
		}
		if err := c.startArenaServer(serveArenaAddr, dir, rpcEndpoint); err != nil {
			_ = c.Stop(context.Background())
			return nil, err
		}
	}

	return c, nil
}

// SetSeedResult records seeded scheme/vault metadata for /api/cluster.
func (c *Cluster) SetSeedResult(sr *SeedResult) {
	c.seedMu.Lock()
	defer c.seedMu.Unlock()
	c.seedResult = sr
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

func (c *Cluster) startArenaServer(addr, arenaDir, rpcEndpoint string) error {
	target, err := url.Parse(rpcEndpoint)
	if err != nil {
		return err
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
		resp.Header.Set("Access-Control-Allow-Origin", "*")
		resp.Header.Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
		resp.Header.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		proxy.ServeHTTP(w, r)
	})
	mux.HandleFunc("/api/cluster", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		c.seedMu.RLock()
		sr := c.seedResult
		c.seedMu.RUnlock()
		payload := map[string]any{
			"chainId":          c.Manifest.EVMChainID,
			"chainIdHex":       fmt.Sprintf("0x%x", c.Manifest.EVMChainID),
			"nativeChainId":    c.Manifest.ChainID,
			"rpcUrl":           "/rpc",
			"directRpcUrl":     rpcEndpoint,
			"validators":       len(c.Manifest.Validators),
			"pqTls":            true,
			"strictPqTls":      true,
			"blockInterval":    c.Manifest.BlockInterval,
			"bunkerNetHeight":  c.Manifest.BunkerNetHeight,
			"qConStageAHeight": c.Manifest.QConStageAHeight,
			"qConDualHeight":   c.Manifest.QConDualHeight,
			"qConPureHeight":   c.Manifest.QConPureHeight,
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
	})
	mux.Handle("/", http.FileServer(http.Dir(arenaDir)))

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.Wrapf(err, "listen arena server on %s", addr)
	}
	c.ArenaURL = fmt.Sprintf("http://%s", ln.Addr().String())
	c.arenaSvr = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := c.arenaSvr.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.L().Error("Arena HTTP server exited", zap.Error(err))
		}
	}()
	return nil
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
