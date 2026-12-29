// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// bunkernet-stack runs the complete persistent IoTeX BunkerNet v2 stack:
//   - BunkerNet Hub (ChainID=3, EVMNetworkID=4691, JSON-RPC :8545, gRPC :14014)
//   - Subnet 0x9001 CompactMQ-GF256 (ChainID=3001, EVMNetworkID=46911, JSON-RPC :8555 + Unix Sidecar)
//   - Subnet 0x9002 Alice-WOTS-Quorum (ChainID=3002, EVMNetworkID=46912, JSON-RPC :8565 + Unix Sidecar)
//   - Subnet 0x9003 Bob-WOTS-Quorum (ChainID=3003, EVMNetworkID=46913, JSON-RPC :8575 + Unix Sidecar)
//   - Idempotent Day-1 contract/cipher/subnet/PQ-ICM/IIP-64 bootstrap + Auto-Respawn Canary
//   - Continuous background Sidecar-signed VerifyQC checkpoint & bidirectional PQ-ICM relayer
//   - Live HTTP telemetry, PoUW faucet/leaderboard/batch API, sponsored relayer, and CORS JSON-RPC proxy (:8080)
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math/big"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

type stackConfig struct {
	DataDir            string
	HubRPCPort         int
	HubGRPCPort        int
	Subnet9001RPCPort  int
	Subnet9002RPCPort  int
	Subnet9003RPCPort  int
	APIPort            int
	BlockInterval      time.Duration
	CheckpointInterval time.Duration
	PublicHost         string
	PublicBaseURL      string

	// Phase-2 Origin-Locked Bounty Bridges (feature-flagged, default false for Launch).
	EnableBountyBridge      bool
	IoTeXOriginRPCURL       string
	IoTeXBountyEscrowAddr   string
	ZcashRPCURL             string
	ZcashRPCUser            string
	ZcashRPCPass            string
	ZcashFromAddress        string
	ZcashNetwork            string
	ZcashVaultExpiryHeight  int
	ZcashMinDifficultyBits  string
	FROSTGroupPubKeyHex     string
	FROSTMLKEM768EncapKeyHx string
}

type bunkerStack struct {
	cfg       stackConfig
	startedAt time.Time

	keys  *RuntimeKeys
	state *StateStore

	hub        *runningChain
	subnet9001 *runningChain
	subnet9002 *runningChain
	subnet9003 *runningChain

	cmqPlugin    *subnet.CompactMQPlugin
	alicePlugin  *subnet.WOTSQuorumPlugin
	bobPlugin    *subnet.WOTSQuorumPlugin
	canaryPlugin *subnet.CanaryWeakPlugin
	sidecarKeys  *sidecarCache

	cmqSrv       *subnet.SidecarServer
	cmqSidecar   *subnet.SidecarClient
	aliceSrv     *subnet.SidecarServer
	aliceSidecar *subnet.SidecarClient
	bobSrv       *subnet.SidecarServer
	bobSidecar   *subnet.SidecarClient

	deployerMu sync.Mutex
	faucetTxMu sync.Mutex
	relayTxMu  sync.Mutex

	canaryMu          sync.Mutex
	lastCanaryRespawn time.Time

	relayerMu        sync.Mutex
	relayerTickCount uint64
	pqicmPulseCount  uint64
	bobForceAnchor   bool
	bobLeafWarned    bool

	cipherBench  *cipherBenchCache
	pouw         *PoUWEngine
	bountyBridge *bountyBridgeRuntime
	api          *apiServer
}

func envString(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func main() {
	var cfg stackConfig
	flag.StringVar(&cfg.DataDir, "data-dir", envString("BUNKERNET_DATA_DIR", "/var/lib/bunkernet"), "Persistent data directory for chain DBs, keys, sockets, and state")
	flag.IntVar(&cfg.HubRPCPort, "hub-rpc-port", envInt("BUNKERNET_HUB_RPC_PORT", 8545), "Hub HTTP JSON-RPC port")
	flag.IntVar(&cfg.HubGRPCPort, "hub-grpc-port", envInt("BUNKERNET_HUB_GRPC_PORT", 14014), "Hub gRPC port")
	flag.IntVar(&cfg.Subnet9001RPCPort, "subnet-9001-rpc-port", envInt("BUNKERNET_SUBNET_9001_RPC_PORT", 8555), "Subnet 0x9001 HTTP JSON-RPC port")
	flag.IntVar(&cfg.Subnet9002RPCPort, "subnet-9002-rpc-port", envInt("BUNKERNET_SUBNET_9002_RPC_PORT", 8565), "Subnet 0x9002 HTTP JSON-RPC port")
	flag.IntVar(&cfg.Subnet9003RPCPort, "subnet-9003-rpc-port", envInt("BUNKERNET_SUBNET_9003_RPC_PORT", 8575), "Subnet 0x9003 HTTP JSON-RPC port")
	flag.IntVar(&cfg.APIPort, "api-port", envInt("BUNKERNET_API_PORT", 8080), "Live Telemetry/Faucet/Relayer HTTP API port")
	flag.DurationVar(&cfg.BlockInterval, "block-interval", envDuration("BUNKERNET_BLOCK_INTERVAL", 2500*time.Millisecond), "Block production interval for Hub and Subnets")
	flag.DurationVar(&cfg.CheckpointInterval, "checkpoint-interval", envDuration("BUNKERNET_CHECKPOINT_INTERVAL", 20*time.Second), "Background Sidecar checkpoint relayer interval")
	flag.StringVar(&cfg.PublicHost, "public-host", envString("BUNKERNET_PUBLIC_HOST", ""), "Optional public hostname or IP reported in /api/network rpcUrls")
	flag.StringVar(&cfg.PublicBaseURL, "public-base-url", envString("BUNKERNET_PUBLIC_BASE_URL", ""), "Optional public HTTPS/HTTP base URL (e.g. https://rpc.bunkerpq.ai) reported in /api/network rpcUrls")
	flag.BoolVar(&cfg.EnableBountyBridge, "enable-bounty-bridge", envBool("BUNKERNET_ENABLE_BOUNTY_BRIDGE", false), "Enable Origin IoTeX SLH-DSA & Zcash RV64IM SPV/FROST Bounty Bridges (default false)")
	flag.StringVar(&cfg.IoTeXOriginRPCURL, "iotex-origin-rpc-url", envString("BUNKERNET_IOTEX_ORIGIN_RPC_URL", ""), "Optional Origin IoTeX JSON-RPC URL for BunkerBountyEscrow telemetry")
	flag.StringVar(&cfg.IoTeXBountyEscrowAddr, "iotex-bounty-escrow-addr", envString("BUNKERNET_IOTEX_BOUNTY_ESCROW_ADDR", ""), "Optional Origin IoTeX BunkerBountyEscrow contract address")
	flag.StringVar(&cfg.ZcashRPCURL, "zcash-rpc-url", envString("BUNKERNET_ZCASH_RPC_URL", ""), "Optional zcashd/zingo JSON-RPC endpoint for FROST shielded Orchard payouts")
	flag.StringVar(&cfg.ZcashRPCUser, "zcash-rpc-user", envString("BUNKERNET_ZCASH_RPC_USER", ""), "Optional zcashd JSON-RPC username")
	flag.StringVar(&cfg.ZcashRPCPass, "zcash-rpc-pass", envString("BUNKERNET_ZCASH_RPC_PASS", ""), "Optional zcashd JSON-RPC password")
	flag.StringVar(&cfg.ZcashFromAddress, "zcash-from-address", envString("BUNKERNET_ZCASH_FROM_ADDRESS", ""), "Optional Zcash vault source address for z_sendmany payouts")
	flag.StringVar(&cfg.ZcashNetwork, "zcash-network", envString("BUNKERNET_ZCASH_NETWORK", "testnet"), "Zcash network parameter set (mainnet, testnet, or regtest)")
	flag.IntVar(&cfg.ZcashVaultExpiryHeight, "zcash-vault-expiry-height", envInt("BUNKERNET_ZCASH_VAULT_EXPIRY_HEIGHT", 3500000), "Zcash CLTV P2SH vault sponsor refund locktime height")
	flag.StringVar(&cfg.ZcashMinDifficultyBits, "zcash-min-difficulty-bits", envString("BUNKERNET_ZCASH_MIN_DIFFICULTY_BITS", ""), "Optional compact nBits difficulty floor for ZcashBountyRegistry (hex or uint32)")
	flag.StringVar(&cfg.FROSTGroupPubKeyHex, "frost-group-pubkey-hex", envString("BUNKERNET_FROST_GROUP_PUBKEY_HEX", ""), "Optional 33-byte compressed FROST secp256k1 group public key hex override")
	flag.StringVar(&cfg.FROSTMLKEM768EncapKeyHx, "frost-mlkem768-encap-key-hex", envString("BUNKERNET_FROST_MLKEM768_ENCAP_KEY_HEX", ""), "Optional 1184-byte ML-KEM-768 encapsulation key hex override")
	flag.Parse()

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Printf("[bunkernet-stack] starting (data-dir=%s hub=:%d/%d s9001=:%d s9002=:%d s9003=:%d api=:%d block=%s checkpoint=%s)",
		cfg.DataDir, cfg.HubRPCPort, cfg.HubGRPCPort, cfg.Subnet9001RPCPort, cfg.Subnet9002RPCPort, cfg.Subnet9003RPCPort, cfg.APIPort, cfg.BlockInterval, cfg.CheckpointInterval)

	if err := run(cfg); err != nil {
		log.Fatalf("[bunkernet-stack] fatal: %v", err)
	}
}

func run(cfg stackConfig) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	rk, err := loadOrCreateKeys(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("load keys: %w", err)
	}
	st, err := loadStateStore(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}

	log.Printf("[keys] Deployer=%s Faucet=%s Relayer=%s Alice=%s Bob=%s Carol=%s",
		rk.DeployerAddr.Hex(), rk.FaucetAddr.Hex(), rk.RelayerAddr.Hex(),
		rk.AliceAddr.Hex(), rk.BobAddr.Hex(), rk.CarolAddr.Hex())

	cmqPlugin := subnet.NewCompactMQPlugin("CompactMQ-GF256", 3, 4)
	alicePlugin := subnet.NewWOTSQuorumPlugin("Alice-WOTS-Quorum", 3, 4)
	alicePlugin.XMSSHeight = aliceXMSSHeight
	bobPlugin := subnet.NewWOTSQuorumPlugin("Bob-WOTS-Quorum", 3, 4)
	bobPlugin.XMSSHeight = bobXMSSHeight
	canaryPlugin := subnet.NewCanaryWeakPlugin("Canary-Trunc16-RedTeam", 3, 4)

	scKeys, err := loadOrGenerateSidecarKeys(cfg.DataDir, rk, cmqPlugin, alicePlugin, bobPlugin, canaryPlugin)
	if err != nil {
		return fmt.Errorf("sidecar keys: %w", err)
	}

	sockDir := filepath.Join(cfg.DataDir, "sockets")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		return fmt.Errorf("mkdir sockets: %w", err)
	}
	cmqSock := filepath.Join(sockDir, "subnet-9001-compactmq.sock")
	cmqSrv, err := subnet.StartSidecarServer(cmqSock, cmqPlugin, scKeys.CMQ)
	if err != nil {
		return fmt.Errorf("start 0x9001 sidecar: %w", err)
	}
	defer cmqSrv.Close()

	aliceSock := filepath.Join(sockDir, "subnet-9002-alice-wots.sock")
	aliceSrv, err := subnet.StartSidecarServer(aliceSock, alicePlugin, scKeys.Alice)
	if err != nil {
		return fmt.Errorf("start 0x9002 sidecar: %w", err)
	}
	defer aliceSrv.Close()

	bobSock := filepath.Join(sockDir, "subnet-9003-bob-wots.sock")
	bobSrv, err := subnet.StartSidecarServer(bobSock, bobPlugin, scKeys.Bob)
	if err != nil {
		return fmt.Errorf("start 0x9003 sidecar: %w", err)
	}
	defer bobSrv.Close()
	log.Printf("[sidecar] Unix-socket PQ consensus sidecars active: %s, %s, %s (bob XMSSHeight=%d)",
		cmqSock, aliceSock, bobSock, bobPlugin.XMSSHeight)

	// Hard-capped 21,000,000 BPQ Hub genesis ledger:
	//   - 180,000 BPQ (0.857%) Genesis System Seed (Deployer vaults/escrows, Relayer gas, Day-1 cross-cipher actors)
	//   - 20,820,000 BPQ (99.143%) PoUW Curve Reserve emitted across the 10-year 2-year-halving schedule (2026-2036)
	hubFunds := map[common.Address]*big.Int{
		rk.DeployerAddr: unit.ConvertIotxToRau(100_000),
		rk.FaucetAddr:   unit.ConvertIotxToRau(int64(PoUWMiningReserveBPQ)),
		rk.RelayerAddr:  unit.ConvertIotxToRau(50_000),
		rk.AliceAddr:    unit.ConvertIotxToRau(10_000),
		rk.BobAddr:      unit.ConvertIotxToRau(10_000),
		rk.CarolAddr:    unit.ConvertIotxToRau(10_000),
	}
	subnetFunds := map[common.Address]*big.Int{
		rk.DeployerAddr: unit.ConvertIotxToRau(10_000_000),
		rk.FaucetAddr:   unit.ConvertIotxToRau(10_000_000),
		rk.AliceAddr:    unit.ConvertIotxToRau(10_000),
		rk.BobAddr:      unit.ConvertIotxToRau(10_000),
	}

	hubChain, err := startPersistentChain(ctx, cfg.DataDir, chainSpec{
		Name:          "BunkerNet-Hub",
		DirName:       "hub",
		NativeChainID: 3,
		EVMChainID:    4691,
		HTTPPort:      cfg.HubRPCPort,
		GRPCPort:      cfg.HubGRPCPort,
		P2PPort:       46891,
	}, hubFunds, cfg.BlockInterval)
	if err != nil {
		return fmt.Errorf("start Hub: %w", err)
	}
	defer hubChain.Stop()
	log.Printf("[chain] Hub ONLINE on :%d (gRPC :%d, chainId=%s)", cfg.HubRPCPort, cfg.HubGRPCPort, hubChain.client.ChainID)

	s9001Chain, err := startPersistentChain(ctx, cfg.DataDir, chainSpec{
		Name:          "Subnet-9001-CompactMQ",
		DirName:       "subnet-9001",
		NativeChainID: 3001,
		EVMChainID:    46911,
		HTTPPort:      cfg.Subnet9001RPCPort,
		GRPCPort:      0,
		P2PPort:       46892,
	}, subnetFunds, cfg.BlockInterval)
	if err != nil {
		return fmt.Errorf("start Subnet 0x9001: %w", err)
	}
	defer s9001Chain.Stop()
	log.Printf("[chain] Subnet 0x9001 ONLINE on :%d (chainId=%s)", cfg.Subnet9001RPCPort, s9001Chain.client.ChainID)

	s9002Chain, err := startPersistentChain(ctx, cfg.DataDir, chainSpec{
		Name:          "Subnet-9002-Alice-WOTS",
		DirName:       "subnet-9002",
		NativeChainID: 3002,
		EVMChainID:    46912,
		HTTPPort:      cfg.Subnet9002RPCPort,
		GRPCPort:      0,
		P2PPort:       46893,
	}, subnetFunds, cfg.BlockInterval)
	if err != nil {
		return fmt.Errorf("start Subnet 0x9002: %w", err)
	}
	defer s9002Chain.Stop()
	log.Printf("[chain] Subnet 0x9002 ONLINE on :%d (chainId=%s)", cfg.Subnet9002RPCPort, s9002Chain.client.ChainID)

	s9003Chain, err := startPersistentChain(ctx, cfg.DataDir, chainSpec{
		Name:          "Subnet-9003-Bob-WOTS",
		DirName:       "subnet-9003",
		NativeChainID: 3003,
		EVMChainID:    46913,
		HTTPPort:      cfg.Subnet9003RPCPort,
		GRPCPort:      0,
		P2PPort:       46894,
	}, subnetFunds, cfg.BlockInterval)
	if err != nil {
		return fmt.Errorf("start Subnet 0x9003: %w", err)
	}
	defer s9003Chain.Stop()
	log.Printf("[chain] Subnet 0x9003 ONLINE on :%d (chainId=%s)", cfg.Subnet9003RPCPort, s9003Chain.client.ChainID)

	stack := &bunkerStack{
		cfg:          cfg,
		startedAt:    time.Now(),
		keys:         rk,
		state:        st,
		hub:          hubChain,
		subnet9001:   s9001Chain,
		subnet9002:   s9002Chain,
		subnet9003:   s9003Chain,
		cmqPlugin:    cmqPlugin,
		alicePlugin:  alicePlugin,
		bobPlugin:    bobPlugin,
		canaryPlugin: canaryPlugin,
		sidecarKeys:  scKeys,
		cmqSrv:       cmqSrv,
		cmqSidecar:   subnet.DialSidecar(cmqSock),
		aliceSrv:     aliceSrv,
		aliceSidecar: subnet.DialSidecar(aliceSock),
		bobSrv:       bobSrv,
		bobSidecar:   subnet.DialSidecar(bobSock),
		cipherBench:  newCipherBenchCache(),
	}

	pouwEng, err := newPoUWEngine(stack, cfg.DataDir)
	if err != nil {
		return fmt.Errorf("init PoUW engine: %w", err)
	}
	stack.pouw = pouwEng

	// Start API server immediately so /api/health responds even during first-boot bootstrap.
	stack.api = newAPIServer(stack)
	stack.api.Start()
	defer stack.api.Stop()

	// Run idempotent bootstrap (skips on restarts if already bootstrapped on-disk).
	if err := stack.bootstrapIfNeeded(ctx); err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}

	// Launch continuous background Sidecar-signed checkpoint relayer.
	go stack.startRelayerLoop(ctx)

	<-ctx.Done()
	log.Printf("[bunkernet-stack] shutdown signal received; draining cleanly...")
	return nil
}
