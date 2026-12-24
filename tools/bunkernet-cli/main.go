// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// bunkernet-cli is the developer CLI for BunkerNet v2 Pluggable PQ Consensus Subnets:
//
//	bunkernet-cli init      --name my-pq-subnet --alg compactmq --out ./my-subnet
//	bunkernet-cli test      --alg compactmq --threshold 3 --committee 4
//	bunkernet-cli sidecar   --alg compactmq --seed my-seed --sock /tmp/my-subnet.sock
//	bunkernet-cli register  --hub-rpc http://127.0.0.1:8545 --registry 0x... --privkey <hex> --alg compactmq --name CompactMQ
//	bunkernet-cli scorecard --hub-rpc http://127.0.0.1:8545 --registry 0x...
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	var err error
	switch sub {
	case "init":
		err = cmdInit(args)
	case "test":
		err = cmdTest(args)
	case "sidecar":
		err = cmdSidecar(args)
	case "register":
		err = cmdRegister(args)
	case "scorecard":
		err = cmdScorecard(args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", sub)
		usage()
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Println(`bunkernet-cli — BunkerNet v2 Post-Quantum Consensus Subnet SDK

Subcommands:
  init       Scaffold a new PQ consensus subnet manifest, keys, and RV64IM VerifyQC binary
  test       Run local KeyGen -> SignVote -> AggregateQC -> RV64IM VerifyQC + Sidecar benchmark
  sidecar    Start an isolated Unix-domain-socket PQ consensus crypto sidecar daemon
  register   Permissionlessly register a subnet's RV64IM VerifyQC binary on BunkerNet Hub
  scorecard  Display the live on-chain BunkerNet Consensus Arena scorecard from Hub`)
}

func makePlugin(alg, name string, threshold, committee int) (subnet.ConsensusCryptoPlugin, error) {
	switch strings.ToLower(alg) {
	case "compactmq", "compactmq-tight":
		return subnet.NewCompactMQPlugin(name, uint16(threshold), uint16(committee)), nil
	case "quorum", "wots", "wots-quorum":
		return subnet.NewWOTSQuorumPlugin(name, uint16(threshold), uint16(committee)), nil
	case "canary", "canary-weak":
		return subnet.NewCanaryWeakPlugin(name, uint16(threshold), uint16(committee)), nil
	default:
		return nil, fmt.Errorf("unsupported algorithm %q (supported: compactmq, quorum, canary)", alg)
	}
}

type subnetManifest struct {
	Name          string `json:"name"`
	Alg           string `json:"alg"`
	AlgFamily     string `json:"algFamily"`
	ThresholdNum  uint16 `json:"thresholdNum"`
	ThresholdDen  uint16 `json:"thresholdDen"`
	TargetBlockMs uint32 `json:"targetBlockMs"`
	MaxVerifyGas  uint64 `json:"maxVerifyGas"`
	CommitteeRoot string `json:"committeeRoot"`
	VerifyQCBin   string `json:"verifyQCBin"`
	VerifyQCBytes int    `json:"verifyQCBytes"`
}

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	name := fs.String("name", "my-pq-subnet", "Subnet display name")
	alg := fs.String("alg", "compactmq", "Consensus algorithm template (compactmq | quorum | canary)")
	seed := fs.String("seed", "bunkernet-subnet-seed-1", "Deterministic key generation seed")
	threshold := fs.Int("threshold", 3, "Quorum threshold numerator")
	committee := fs.Int("committee", 4, "Committee size denominator")
	outDir := fs.String("out", "./bunkernet-subnet", "Output directory")
	if err := fs.Parse(args); err != nil {
		return err
	}

	plugin, err := makePlugin(*alg, *name, *threshold, *committee)
	if err != nil {
		return err
	}
	info := plugin.Info()
	keys, err := plugin.KeyGen([]byte(*seed))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	binPath := filepath.Join(*outDir, "verify_qc.bin")
	if err := os.WriteFile(binPath, info.VerifyQCBin, 0o644); err != nil {
		return err
	}
	manifest := subnetManifest{
		Name:          info.Name,
		Alg:           *alg,
		AlgFamily:     info.AlgFamily,
		ThresholdNum:  info.ThresholdNum,
		ThresholdDen:  info.ThresholdDen,
		TargetBlockMs: info.TargetBlockMs,
		MaxVerifyGas:  info.MaxVerifyGas,
		CommitteeRoot: keys.CommitteeRoot.Hex(),
		VerifyQCBin:   binPath,
		VerifyQCBytes: len(info.VerifyQCBin),
	}
	mBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	mPath := filepath.Join(*outDir, "subnet.json")
	if err := os.WriteFile(mPath, mBytes, 0o644); err != nil {
		return err
	}
	fmt.Printf("Scaffolded BunkerNet PQ Subnet in %s\n", *outDir)
	fmt.Printf("  Name:          %s (%s)\n", info.Name, info.AlgFamily)
	fmt.Printf("  Quorum:        %d-of-%d\n", info.ThresholdNum, info.ThresholdDen)
	fmt.Printf("  CommitteeRoot: %s\n", keys.CommitteeRoot.Hex())
	fmt.Printf("  RV64IM Binary: %s (%d bytes)\n", binPath, len(info.VerifyQCBin))
	fmt.Printf("  Manifest:      %s\n", mPath)
	return nil
}

func cmdTest(args []string) error {
	fs := flag.NewFlagSet("test", flag.ExitOnError)
	alg := fs.String("alg", "compactmq", "Consensus algorithm (compactmq | quorum | canary)")
	name := fs.String("name", "local-test-subnet", "Subnet name")
	threshold := fs.Int("threshold", 3, "Threshold numerator")
	committee := fs.Int("committee", 4, "Committee size")
	if err := fs.Parse(args); err != nil {
		return err
	}

	plugin, err := makePlugin(*alg, *name, *threshold, *committee)
	if err != nil {
		return err
	}
	info := plugin.Info()
	if err := rv64im.ValidateCode(info.VerifyQCBin); err != nil {
		return fmt.Errorf("RV64IM validation failed: %w", err)
	}

	t0 := time.Now()
	keys, err := plugin.KeyGen([]byte("bunkernet-cli-test-seed"))
	if err != nil {
		return err
	}
	keygenDur := time.Since(t0)

	var bitmap uint64
	for i := 0; i < *threshold; i++ {
		bitmap |= 1 << uint(i)
	}
	hdr := subnet.CheckpointHeader{
		CommitteeRoot: keys.CommitteeRoot,
		SubnetID:      0x9001,
		Height:        1,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("test-block-1")),
		OutboxRoot:    sha256.Sum256([]byte("test-outbox-1")),
		Bitmap:        bitmap,
	}

	t1 := time.Now()
	votes := make(map[uint16][]byte, *threshold)
	for i := uint16(0); i < uint16(*threshold); i++ {
		v, err := plugin.SignVote(i, hdr, keys.ValidatorKeys[i])
		if err != nil {
			return err
		}
		votes[i] = v
	}
	qc, err := plugin.AggregateQC(hdr, votes, keys.AggregatorKey)
	if err != nil {
		return err
	}
	aggDur := time.Since(t1)

	t2 := time.Now()
	valid, gasUsed, err := plugin.VerifyQC(hdr, qc)
	if err != nil {
		return err
	}
	verifyDur := time.Since(t2)
	if !valid {
		return fmt.Errorf("VerifyQC returned invalid for honest QC")
	}

	// Negative forgery check (flip last byte)
	badQC := append([]byte(nil), qc...)
	badQC[len(badQC)-1] ^= 0xff
	validBad, _, _ := plugin.VerifyQC(hdr, badQC)
	if validBad {
		return fmt.Errorf("VerifyQC accepted tampered QC")
	}

	fmt.Printf("BunkerNet Subnet SDK Self-Test PASS\n")
	fmt.Printf("  Algorithm:        %s (%s)\n", info.Name, info.AlgFamily)
	fmt.Printf("  Quorum:           %d-of-%d\n", info.ThresholdNum, info.ThresholdDen)
	fmt.Printf("  RV64IM Binary:    %d bytes (pure RV64IM validated)\n", len(info.VerifyQCBin))
	fmt.Printf("  QC Wire Size:     %d bytes\n", len(qc))
	fmt.Printf("  RV64IM VerifyGas: %d / %d\n", gasUsed, info.MaxVerifyGas)
	fmt.Printf("  Timings:          KeyGen=%s  Sign+Agg=%s  RV64IM-Verify=%s\n", keygenDur.Round(time.Millisecond), aggDur.Round(time.Millisecond), verifyDur.Round(time.Millisecond))
	fmt.Printf("  Forgery Reject:   PASS\n")
	return nil
}

func cmdSidecar(args []string) error {
	fs := flag.NewFlagSet("sidecar", flag.ExitOnError)
	alg := fs.String("alg", "compactmq", "Consensus algorithm (compactmq | quorum | canary)")
	name := fs.String("name", "bunkernet-sidecar", "Subnet name")
	seed := fs.String("seed", "bunkernet-sidecar-seed", "Deterministic committee seed")
	threshold := fs.Int("threshold", 3, "Threshold numerator")
	committee := fs.Int("committee", 4, "Committee size")
	sockPath := fs.String("sock", "/tmp/bunkernet-sidecar.sock", "Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	plugin, err := makePlugin(*alg, *name, *threshold, *committee)
	if err != nil {
		return err
	}
	keys, err := plugin.KeyGen([]byte(*seed))
	if err != nil {
		return err
	}
	srv, err := subnet.StartSidecarServer(*sockPath, plugin, keys)
	if err != nil {
		return err
	}
	defer srv.Close()

	fmt.Printf("BunkerNet Consensus Sidecar listening on unix://%s\n", *sockPath)
	fmt.Printf("  Algorithm:     %s (%s)\n", plugin.Info().Name, plugin.Info().AlgFamily)
	fmt.Printf("  CommitteeRoot: %s\n", keys.CommitteeRoot.Hex())

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	fmt.Println("Shutting down sidecar...")
	return nil
}

func cmdRegister(args []string) error {
	fs := flag.NewFlagSet("register", flag.ExitOnError)
	hubRPC := fs.String("hub-rpc", "http://127.0.0.1:8545", "BunkerNet Hub Web3 RPC URL")
	registryHex := fs.String("registry", "", "LightClientRegistry contract address")
	privHex := fs.String("privkey", "", "Registrar ECDSA private key hex (no 0x)")
	alg := fs.String("alg", "compactmq", "Consensus algorithm (compactmq | quorum | canary)")
	name := fs.String("name", "Community-PQ-Subnet", "Subnet display name")
	seed := fs.String("seed", "community-seed-1", "Deterministic committee seed")
	threshold := fs.Int("threshold", 3, "Threshold numerator")
	committee := fs.Int("committee", 4, "Committee size")
	bountyStr := fs.String("bounty", "0", "Initial red-team bounty in Rau (wei)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *registryHex == "" || *privHex == "" {
		return fmt.Errorf("--registry and --privkey are required")
	}

	keyBytes, err := hex.DecodeString(strings.TrimPrefix(*privHex, "0x"))
	if err != nil {
		return err
	}
	privKey, err := crypto.ToECDSA(keyBytes)
	if err != nil {
		return err
	}
	bounty, ok := new(big.Int).SetString(*bountyStr, 10)
	if !ok {
		return fmt.Errorf("invalid --bounty value %q", *bountyStr)
	}

	plugin, err := makePlugin(*alg, *name, *threshold, *committee)
	if err != nil {
		return err
	}
	keys, err := plugin.KeyGen([]byte(*seed))
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hub, err := subnet.DialRPC(ctx, *hubRPC)
	if err != nil {
		return err
	}
	defer hub.Close()

	sid, rcpt, err := subnet.RegisterSubnet(ctx, hub, privKey, common.HexToAddress(*registryHex), plugin.Info(), keys.CommitteeRoot, bounty)
	if err != nil {
		return err
	}
	fmt.Printf("Registered Subnet on BunkerNet Hub (chainId=%s)\n", hub.ChainID.String())
	fmt.Printf("  Subnet ID:     0x%04X\n", sid)
	fmt.Printf("  Name:          %s (%s)\n", plugin.Info().Name, plugin.Info().AlgFamily)
	fmt.Printf("  CommitteeRoot: %s\n", keys.CommitteeRoot.Hex())
	fmt.Printf("  Tx Hash:       %s (block %s)\n", rcpt.TxHash.Hex(), rcpt.BlockNumber.String())
	return nil
}

func cmdScorecard(args []string) error {
	fs := flag.NewFlagSet("scorecard", flag.ExitOnError)
	hubRPC := fs.String("hub-rpc", "http://127.0.0.1:8545", "BunkerNet Hub Web3 RPC URL")
	registryHex := fs.String("registry", "", "LightClientRegistry contract address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *registryHex == "" {
		return fmt.Errorf("--registry is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	hub, err := subnet.DialRPC(ctx, *hubRPC)
	if err != nil {
		return err
	}
	defer hub.Close()

	entries, err := subnet.FetchScorecard(ctx, hub, common.HexToAddress(*registryHex))
	if err != nil {
		return err
	}
	fmt.Printf("BunkerNet Hub Live Consensus Arena Scorecard (chainId=%s, subnets=%d)\n", hub.ChainID.String(), len(entries))
	fmt.Println(strings.Repeat("-", 104))
	fmt.Printf("%-8s %-20s %-22s %-11s %-7s %-6s %-9s %-11s %-10s\n",
		"ID", "NAME", "ALG FAMILY", "STATUS", "HEIGHT", "CPs", "QC(B)", "RV64_GAS", "BOUNTY")
	fmt.Println(strings.Repeat("-", 104))
	for _, e := range entries {
		fmt.Printf("0x%04X   %-20s %-22s %-11s %-7d %-6d %-9d %-11d %s\n",
			e.SubnetID, e.Name, e.AlgFamily, e.Status, e.FinalizedHeight,
			e.TotalCheckpoints, e.LastQCBytes, e.LastVerifyGas, e.BountyBalance.String())
	}
	return nil
}
