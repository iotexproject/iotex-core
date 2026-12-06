// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pkg/errors"
)

func main() {
	if err := runCLI(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "bunkernet-launch: %v\n", err)
		os.Exit(1)
	}
}

func runCLI(args []string) error {
	if len(args) == 0 {
		printUsage()
		return errors.New("subcommand required: generate-configs or up")
	}
	switch args[0] {
	case "generate-configs":
		return runGenerateConfigs(args[1:])
	case "up":
		return runUp(args[1:])
	case "-h", "--help", "help":
		printUsage()
		return nil
	default:
		printUsage()
		return errors.Errorf("unknown subcommand %q", args[0])
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `BunkerNet (ChainID = 4691) Network Launcher & Arena Server

Usage:
  bunkernet-launch generate-configs --out-dir <dir> --validators <N> [options]
  bunkernet-launch up --validators <N> --http-port 15014 --grpc-port 14014 [options]

Subcommands:
  generate-configs   Generate genesis.yaml, per-validator config.yaml, and 0600 PQ-TLS keys
  up                 Boot a live BunkerNet cluster, optionally seed demo vaults, serve Arena UI, or run smoke test
`)
}

func runGenerateConfigs(args []string) error {
	fs := flag.NewFlagSet("generate-configs", flag.ContinueOnError)
	var opts NetworkOptions
	fs.StringVar(&opts.OutDir, "out-dir", "", "Output directory for generated configs")
	fs.IntVar(&opts.Validators, "validators", 4, "Number of validators")
	fs.DurationVar(&opts.BlockInterval, "block-interval", defaultBlockInterval, "Target block interval (e.g. 2.5s)")
	fs.IntVar(&opts.BaseP2PPort, "base-p2p-port", 46890, "Base P2P port")
	fs.IntVar(&opts.BaseGRPCPort, "base-grpc-port", 14014, "Base gRPC port")
	fs.IntVar(&opts.BaseHTTPPort, "base-http-port", 15014, "Base Web3 HTTP JSON-RPC port")
	fs.IntVar(&opts.BaseWSPort, "base-ws-port", 0, "Base Web3 WebSocket port (0 disables)")
	fs.Uint64Var(&opts.QConDualHeight, "qcon-dual-height", defaultQConDualHeight, "IIP-66 QConDual activation height")
	fs.Uint64Var(&opts.QConPureHeight, "qcon-pure-height", defaultQConPureHeight, "IIP-66 QConPure activation height")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if opts.OutDir == "" {
		return errors.New("--out-dir is required")
	}

	manifest, _, err := GenerateNetwork(opts)
	if err != nil {
		return err
	}
	fmt.Printf("Generated BunkerNet (ChainID=%d / NativeChainID=%d) configs in %s\n",
		manifest.EVMChainID, manifest.ChainID, opts.OutDir)
	fmt.Printf("  Genesis: %s (hash=%s)\n", manifest.GenesisPath, manifest.GenesisHash)
	fmt.Printf("  Validators: %d (Strict PQ-TLS SLH-DSA-SHA2-192s enabled, KZG/Blobs disabled from block 1)\n",
		len(manifest.Validators))
	fmt.Printf("  IIP-66 Schedule: StageA=%d, Dual=%d, Pure=%d | BlockInterval=%s\n",
		manifest.QConStageAHeight, manifest.QConDualHeight, manifest.QConPureHeight, manifest.BlockInterval)
	return nil
}

func runUp(args []string) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	var (
		opts             NetworkOptions
		serveArena       string
		arenaDir         string
		testdataDir      string
		allowRemoteArena bool
		allowCORSOrigin  string
		seedDemoVaults   bool
		smokeTest        bool
	)
	fs.StringVar(&opts.OutDir, "data-dir", "", "Optional directory for node state/configs (temp dir if empty)")
	fs.IntVar(&opts.Validators, "validators", 4, "Number of validators")
	fs.IntVar(&opts.BaseHTTPPort, "http-port", 15014, "Web3 HTTP JSON-RPC port for validator-0")
	fs.IntVar(&opts.BaseGRPCPort, "grpc-port", 14014, "gRPC port for validator-0")
	fs.IntVar(&opts.BaseP2PPort, "base-p2p-port", 0, "Base P2P port (0 picks ephemeral ports)")
	fs.IntVar(&opts.BaseWSPort, "ws-port", 0, "Web3 WebSocket port (0 disables)")
	fs.DurationVar(&opts.BlockInterval, "block-interval", defaultBlockInterval, "Target block interval (e.g. 2.5s)")
	fs.Uint64Var(&opts.QConDualHeight, "qcon-dual-height", defaultQConDualHeight, "IIP-66 QConDual activation height")
	fs.Uint64Var(&opts.QConPureHeight, "qcon-pure-height", defaultQConPureHeight, "IIP-66 QConPure activation height")
	fs.StringVar(&serveArena, "serve-arena", "", "Address to serve Cryptographic Arena UI + /rpc proxy (e.g. 127.0.0.1:8088)")
	fs.StringVar(&arenaDir, "arena-dir", "", "Path to web/bunkernet-arena static directory")
	fs.BoolVar(&allowRemoteArena, "allow-remote-arena", false, "Allow binding Arena HTTP server to non-loopback addresses")
	fs.StringVar(&allowCORSOrigin, "allow-cors-origin", "", "Comma-separated explicit CORS origin(s) permitted alongside same-origin/localhost")
	fs.StringVar(&testdataDir, "testdata-dir", "", "Path to pkg/rv64im/testdata directory")
	fs.BoolVar(&seedDemoVaults, "seed-demo-vaults", false, "Seed CipherRegistry (0x670001), BountyVaults (0x670002), and CipherAccountFactory")
	fs.BoolVar(&smokeTest, "smoke-test", false, "Run end-to-end Web3 verification and exit 0 on pass")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var corsList []string
	if allowCORSOrigin != "" {
		corsList = []string{allowCORSOrigin}
	}
	cluster, err := StartClusterWithOptions(ctx, opts, ArenaOptions{
		ServeAddr:        serveArena,
		ArenaDir:         arenaDir,
		AllowRemote:      allowRemoteArena,
		AllowCORSOrigins: corsList,
	})
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = cluster.Stop(shutdownCtx)
	}()

	fmt.Printf("BunkerNet live (ChainID=%d / 0x%x, NativeChainID=%d, Validators=%d, PQ-TLS=strict)\n",
		cluster.Manifest.EVMChainID, cluster.Manifest.EVMChainID, cluster.Manifest.ChainID, len(cluster.Servers))
	fmt.Printf("  Web3 RPC: %s\n", cluster.RPC.Endpoint)
	if cluster.ArenaURL != "" {
		fmt.Printf("  Arena UI: %s (proxied RPC: %s/rpc)\n", cluster.ArenaURL, cluster.ArenaURL)
	}

	var modules []ModuleSpec
	if seedDemoVaults || smokeTest {
		td, err := ResolveTestdataDir(testdataDir)
		if err != nil {
			return err
		}
		modules, err = DiscoverRV64IMModules(td)
		if err != nil {
			return err
		}
		fmt.Printf("Discovered %d RV64IM module(s) in %s\n", len(modules), td)
	}

	if seedDemoVaults {
		fmt.Println("Seeding CipherRegistry (0x670001), BountyVaults (0x670002), and CipherAccountFactory...")
		seedRes, err := SeedDemoVaults(ctx, cluster.RPC, cluster.Manifest, modules)
		if err != nil {
			return err
		}
		cluster.SetSeedResult(seedRes)
		fmt.Printf("Seeded %d schemes, %d vaults, factory=%s.\n", len(seedRes.Schemes), len(seedRes.Vaults), seedRes.CipherAccountFactory)
	}

	if smokeTest {
		fmt.Println("Running BunkerNet (4691) Web3 end-to-end smoke test...")
		if err := RunSmokeTest(ctx, cluster.RPC, cluster.Manifest, modules); err != nil {
			return err
		}
		fmt.Println("SMOKE TEST PASSED: ChainID=4691, 0x67000C sandbox, 0x670001 registry, 0x670002 vault, 20% burn, TIER_3_QUARANTINED, BN254/BLS12-381/KZG sunset, and PluggableCipherAccount E2E verified!")
		return nil
	}

	<-ctx.Done()
	fmt.Println("Shutting down BunkerNet cluster...")
	return nil
}
