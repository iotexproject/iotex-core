// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

// Run executes the configured PQAI load & adversarial stress suite and returns
// a full telemetry + convergence report.
func Run(ctx context.Context, cfg Config) (*Report, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	var cluster *InprocCluster
	if cfg.InprocCluster > 0 {
		ConfigureClusterLogging(cfg.Verbose, "")
		var err error
		cluster, err = StartInprocCluster(ctx, cfg.InprocCluster, cfg.BlockInterval, cfg.KeepClusterDB)
		if err != nil {
			return nil, fmt.Errorf("start inproc cluster: %w", err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = cluster.Stop(stopCtx)
		}()
		cfg.Endpoints = cluster.Endpoints
		cfg.Insecure = true
		if cfg.EVMNetworkID == 0 {
			cfg.EVMNetworkID = cluster.Configs[0].Chain.EVMNetworkID
		}
	}

	pool, err := DialEndpoints(ctx, cfg.Endpoints, cfg.Insecure, cfg.EVMNetworkID)
	if err != nil {
		return nil, err
	}
	defer pool.Close()

	// Load funded faucet/identity wallets.
	var baseWallets []*Wallet
	if cfg.KeyPairsPath != "" {
		baseWallets, err = LoadWalletsFromFile(cfg.KeyPairsPath)
		if err != nil {
			return nil, fmt.Errorf("load keypairs %s: %w", cfg.KeyPairsPath, err)
		}
	} else {
		baseWallets, err = DefaultIdentityWallets(0, 35)
		if err != nil {
			return nil, fmt.Errorf("load default identity wallets: %w", err)
		}
	}
	if len(baseWallets) == 0 {
		return nil, fmt.Errorf("no wallets available")
	}

	// Filter to wallets that actually have balance on-chain and sync nonces.
	funded := make([]*Wallet, 0, len(baseWallets))
	for _, w := range baseWallets {
		bal, berr := pool.GetAccountBalance(ctx, w.AddrStr)
		if berr != nil || bal.Sign() <= 0 {
			continue
		}
		if serr := w.Sync(ctx, pool); serr != nil {
			continue
		}
		funded = append(funded, w)
	}
	if len(funded) == 0 {
		return nil, fmt.Errorf("none of the %d configured wallets have positive on-chain balance", len(baseWallets))
	}

	// Optionally fund additional ephemeral accounts for high-concurrency TPS flood.
	if cfg.LoadTokenAmount.Sign() > 0 && cfg.Accounts > len(funded) {
		sponsors := append([]*Wallet(nil), funded...)
		extra := cfg.Accounts - len(funded)
		for i := 0; i < extra; i++ {
			sk, gerr := crypto.GenerateKey()
			if gerr != nil {
				return nil, gerr
			}
			nw, werr := NewWallet(sk)
			if werr != nil {
				return nil, werr
			}
			sponsor := sponsors[i%len(sponsors)]
			tsf := action.NewTransfer(new(big.Int).Set(cfg.LoadTokenAmount), nw.AddrStr, nil)
			_, rcpt, _, serr := SignAndSend(ctx, pool, sponsor, tsf, 20_000, cfg.GasPrice, true)
			if serr != nil || rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
				return nil, fmt.Errorf("fund extra account %d: %v", i, serr)
			}
			_ = nw.Sync(ctx, pool)
			funded = append(funded, nw)
		}
	}

	// Pre-generate real XMSS keys and KZG fixture before starting the timed load window.
	var xmssPK, xmssAltPK [52]byte
	if cfg.Mode == ModeCandGuard || cfg.Mode == ModePQAIAll {
		var xErr error
		xmssPK, _, xErr = NewXMSSPubKey()
		if xErr != nil {
			return nil, fmt.Errorf("generate XMSS tree 1: %w", xErr)
		}
		xmssAltPK, _, xErr = NewXMSSPubKey()
		if xErr != nil {
			return nil, fmt.Errorf("generate XMSS tree 2: %w", xErr)
		}
	}
	if cfg.Mode == ModeKZGAdversarial || cfg.Mode == ModePQAIAll {
		if _, kzgErr := prepareKZGFixture(); kzgErr != nil {
			return nil, fmt.Errorf("prepare KZG fixture: %w", kzgErr)
		}
	}

	// Ensure disposable in-process pqai-all clusters have at least 45 disjoint funded wallets.
	// Never drain funds into unrecoverable ephemeral accounts on remote clusters without explicit LoadTokenAmount.
	if cfg.Mode == ModePQAIAll && cfg.InprocCluster > 0 && len(funded) < 45 {
		need := 45 - len(funded)
		topup := unit.ConvertIotxToRau(50_000)
		sponsors := append([]*Wallet(nil), funded...)
		extraWallets := make([]*Wallet, need)
		var fundWG sync.WaitGroup
		for i := 0; i < need; i++ {
			fundWG.Add(1)
			go func(idx int) {
				defer fundWG.Done()
				sk, gerr := crypto.GenerateKey()
				if gerr != nil {
					return
				}
				nw, werr := NewWallet(sk)
				if werr != nil {
					return
				}
				sponsor := sponsors[idx%len(sponsors)]
				tsf := action.NewTransfer(topup, nw.AddrStr, nil)
				if _, rcpt, _, serr := SignAndSend(ctx, pool, sponsor, tsf, 20_000, cfg.GasPrice, true); serr == nil && rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
					_ = nw.Sync(ctx, pool)
					extraWallets[idx] = nw
				}
			}(i)
		}
		fundWG.Wait()
		for _, nw := range extraWallets {
			if nw != nil {
				funded = append(funded, nw)
			}
		}
	}

	startMeta, err := pool.GetChainMeta(ctx)
	if err != nil {
		return nil, fmt.Errorf("get start chain meta: %w", err)
	}
	startHeight := startMeta.GetHeight()

	// Partition wallets across workloads in pqai-all mode so candidate/bucket/tps/kzg
	// nonces and roles stay clean and isolated while hammering the cluster simultaneously!
	runCtx, runCancel := context.WithTimeout(ctx, cfg.Duration)
	defer runCancel()

	startTime := time.Now()
	var statsList []*WorkloadStats
	var fatalMu sync.Mutex
	var fatalErrs []string
	recordFatal := func(name string, werr error) {
		if werr == nil {
			return
		}
		fatalMu.Lock()
		fatalErrs = append(fatalErrs, fmt.Sprintf("%s: %v", name, werr))
		fatalMu.Unlock()
	}

	var wg sync.WaitGroup
	launch := func(name string, fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if werr := fn(); werr != nil {
				recordFatal(name, werr)
			}
		}()
	}

	switch cfg.Mode {
	case ModeCandGuard:
		st := &WorkloadStats{Name: ModeCandGuard}
		statsList = append(statsList, st)
		launch(ModeCandGuard, func() error {
			return RunCandGuardWorkload(runCtx, pool, funded, st, cfg, xmssPK, xmssAltPK)
		})

	case ModeBucketGuard:
		st := &WorkloadStats{Name: ModeBucketGuard}
		statsList = append(statsList, st)
		launch(ModeBucketGuard, func() error {
			return RunBucketGuardWorkload(runCtx, pool, funded, st, cfg)
		})

	case ModeBunkerNet:
		st := &WorkloadStats{Name: ModeBunkerNet}
		st.BunkerLifecycleRequired.Store(true)
		statsList = append(statsList, st)
		launch(ModeBunkerNet, func() error {
			return RunBunkerNetWorkload(runCtx, pool, funded, st, cfg)
		})

	case ModeKZGAdversarial:
		st := &WorkloadStats{Name: ModeKZGAdversarial}
		statsList = append(statsList, st)
		launch(ModeKZGAdversarial, func() error {
			return RunKZGAdversarialWorkload(runCtx, pool, funded, st, cfg)
		})

	case ModeTPSFlood:
		st := &WorkloadStats{Name: ModeTPSFlood}
		statsList = append(statsList, st)
		launch(ModeTPSFlood, func() error {
			return RunTPSFloodWorkload(runCtx, pool, funded, st, cfg)
		})

	case ModePQAIAll:
		cgW, bgW, bnW, kzgW, tpsW, err := partitionPQAIAllWallets(funded)
		if err != nil {
			return nil, err
		}

		stCG := &WorkloadStats{Name: ModeCandGuard}
		stBG := &WorkloadStats{Name: ModeBucketGuard}
		stBN := &WorkloadStats{Name: ModeBunkerNet}
		stBN.BunkerLifecycleRequired.Store(true)
		stKZG := &WorkloadStats{Name: ModeKZGAdversarial}
		stTPS := &WorkloadStats{Name: ModeTPSFlood}
		statsList = append(statsList, stCG, stBG, stBN, stKZG, stTPS)

		launch(ModeCandGuard, func() error {
			return RunCandGuardWorkload(runCtx, pool, cgW, stCG, cfg, xmssPK, xmssAltPK)
		})
		launch(ModeBucketGuard, func() error {
			return RunBucketGuardWorkload(runCtx, pool, bgW, stBG, cfg)
		})
		launch(ModeBunkerNet, func() error {
			return RunBunkerNetWorkload(runCtx, pool, bnW, stBN, cfg)
		})
		launch(ModeKZGAdversarial, func() error {
			return RunKZGAdversarialWorkload(runCtx, pool, kzgW, stKZG, cfg)
		})
		launch(ModeTPSFlood, func() error {
			return RunTPSFloodWorkload(runCtx, pool, tpsW, stTPS, cfg)
		})
	}

	wg.Wait()
	elapsed := time.Since(startTime).Seconds()

	// Allow cluster a short settle window before timing the convergence check.
	time.Sleep(max(cfg.BlockInterval*2, 1*time.Second))
	settleCtx, settleCancel := context.WithTimeout(context.Background(), max(cfg.BlockInterval*6, 15*time.Second))
	defer settleCancel()

	endMeta, err := pool.GetChainMeta(settleCtx)
	var endHeight uint64
	if err == nil {
		endHeight = endMeta.GetHeight()
	}

	convOK, convH, convHash, tips, convErr := pool.CheckConvergence(settleCtx, startHeight+1)
	if convErr != nil {
		fatalErrs = append(fatalErrs, fmt.Sprintf("convergence check: %v", convErr))
	}

	report := &Report{
		Mode:              cfg.Mode,
		Endpoints:         cfg.Endpoints,
		ElapsedSeconds:    elapsed,
		StartHeight:       startHeight,
		EndHeight:         endHeight,
		ConvergenceOK:     convOK,
		ConvergenceHeight: convH,
		ConvergenceHash:   convHash,
		NodeTips:          tips,
		FatalErrors:       fatalErrs,
	}

	for _, st := range statsList {
		snap := st.Snapshot()
		report.Workloads = append(report.Workloads, snap)
		report.TotalCreated += snap.TxCreated
		report.TotalConfirmed += snap.TxConfirmed
		report.TotalFailed += snap.TxFailed
		report.TotalAdvRejected += snap.AdversarialRejected + snap.AdversarialFailedOnChain
		report.TotalAdvUnresolved += snap.AdversarialUnresolved
		report.TotalAdvMismatched += snap.AdversarialMismatched
		report.TotalAdvUnexpected += snap.AdversarialUnexpectedPass
		report.TotalInvariantFailures += snap.InvariantFailures
		report.TotalGasConsumed += snap.TotalGasConsumed
	}
	if elapsed > 0 {
		report.EffectiveTPS = float64(report.TotalConfirmed) / elapsed
	}
	return report, nil
}

// FormatReport renders either JSON or a readable ASCII telemetry summary.
func FormatReport(r *Report, asJSON bool) string {
	if asJSON {
		b, _ := json.MarshalIndent(r, "", "  ")
		return string(b) + "\n"
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("=== PQAI Load Test Report (mode=%s, elapsed=%.2fs, height %d -> %d) ===\n",
		r.Mode, r.ElapsedSeconds, r.StartHeight, r.EndHeight))
	sb.WriteString(fmt.Sprintf("Endpoints (%d): %s\n", len(r.Endpoints), strings.Join(r.Endpoints, ", ")))
	sb.WriteString(fmt.Sprintf("Totals: created=%d confirmed=%d failed=%d effectiveTPS=%.2f gas=%d advRejected=%d advUnresolved=%d advMismatched=%d advUnexpectedPass=%d invariantFailures=%d\n",
		r.TotalCreated, r.TotalConfirmed, r.TotalFailed, r.EffectiveTPS, r.TotalGasConsumed, r.TotalAdvRejected, r.TotalAdvUnresolved, r.TotalAdvMismatched, r.TotalAdvUnexpected, r.TotalInvariantFailures))
	sb.WriteString(fmt.Sprintf("Convergence: ok=%v height=%d hash=%s\n", r.ConvergenceOK, r.ConvergenceHeight, r.ConvergenceHash))
	for _, nt := range r.NodeTips {
		sb.WriteString(fmt.Sprintf("  node %-22s tip=%d hash=%s stateRoot=%s\n", nt.Endpoint, nt.Height, nt.BlockHash, nt.StateRoot))
	}
	sb.WriteString("\nWorkloads:\n")
	sb.WriteString(fmt.Sprintf("%-16s %8s %8s %8s %8s %8s %8s %8s %10s\n",
		"NAME", "CREATED", "ACCEPT", "CONFIRM", "FAILED", "ADV_SENT", "ADV_REJ", "ADV_PASS", "P50/P95ms"))
	for _, w := range r.Workloads {
		sb.WriteString(fmt.Sprintf("%-16s %8d %8d %8d %8d %8d %8d %8d %4.1f/%-5.1f\n",
			w.Name, w.TxCreated, w.TxAccepted, w.TxConfirmed, w.TxFailed,
			w.AdversarialSent, w.AdversarialRejected+w.AdversarialFailedOnChain, w.AdversarialUnexpectedPass,
			w.P50LatencyMs, w.P95LatencyMs))
		if w.Name == ModeCandGuard {
			sb.WriteString(fmt.Sprintf("  candguard extras: epochCheckpoints=%d subtreeCerts=%d\n", w.CheckpointsSubmitted, w.SubtreeCertsPublished))
		}
		if w.Name == ModeBunkerNet {
			sb.WriteString(fmt.Sprintf("  bunkernet extras: vaultsCreated=%v lifecycleCompleted=%v schemesBroken=%d conservation40_40_20=%v\n",
				w.BunkerVaultsCreated, w.BunkerLifecycleCompleted, w.BunkerSchemesBroken, w.BunkerConservationVerified))
		}
		for i, e := range w.Errors {
			if i >= 5 {
				sb.WriteString(fmt.Sprintf("  ... (%d more errors)\n", len(w.Errors)-5))
				break
			}
			sb.WriteString(fmt.Sprintf("  err: %s\n", e))
		}
	}
	for _, fe := range r.FatalErrors {
		sb.WriteString(fmt.Sprintf("FATAL: %s\n", fe))
	}
	return sb.String()
}

// partitionPQAIAllWallets assigns strictly disjoint wallet slices across the 5
// concurrent pqai-all workloads so nonces and candidate identities never contend.
func partitionPQAIAllWallets(funded []*Wallet) (cgW, bgW, bnW, kzgW, tpsW []*Wallet, err error) {
	if len(funded) < 11 {
		return nil, nil, nil, nil, nil, fmt.Errorf("pqai-all mode requires at least 11 disjoint funded wallets (got %d); increase funded accounts or --load-token-amount", len(funded))
	}
	if len(funded) >= 40 {
		return funded[0:25], funded[25:29], funded[29:34], funded[34:35], funded[35:], nil
	}
	if len(funded) >= 35 {
		return funded[0:25], funded[25:29], funded[29:32], funded[32:33], funded[33:], nil
	}
	// 11..34 wallets: guarantee per-workload minimums (candguard>=2, bucketguard>=3,
	// bunkernet>=3, kzg-adversarial>=1, tps-flood>=2) with zero overlap.
	n := len(funded)
	const bgN, bnN, kzgN = 3, 3, 1
	tpsN := 2
	rem := n - (bgN + bnN + kzgN + tpsN) // >= 2 for cgW
	cgN := min(25, max(2, rem-max(0, (rem-2)/4)))
	tpsN += rem - cgN

	off := 0
	cgW = funded[off : off+cgN]
	off += cgN
	bgW = funded[off : off+bgN]
	off += bgN
	bnW = funded[off : off+bnN]
	off += bnN
	kzgW = funded[off : off+kzgN]
	off += kzgN
	tpsW = funded[off:]
	return cgW, bgW, bnW, kzgW, tpsW, nil
}
