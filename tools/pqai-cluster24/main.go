// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

type runConfig struct {
	workDir       string
	serverBin     string
	ioctlBin      string
	hostsFile     string
	sshKnownHosts string
	keepData      bool
	skipChaos     bool
	stageAH       uint64
	dualH         uint64
	pureH         uint64
	targetPure    uint64
	tps           int
}

func main() {
	var cfg runConfig
	flag.StringVar(&cfg.workDir, "work-dir", "", "working directory for cluster configs, keys, DBs, and logs (default: temp dir)")
	flag.StringVar(&cfg.serverBin, "server-bin", "", "path to prebuilt iotex-server binary (built from ./server if empty)")
	flag.StringVar(&cfg.ioctlBin, "ioctl-bin", "", "path to prebuilt ioctl binary (built from ./tools/ioctl if empty)")
	flag.StringVar(&cfg.hostsFile, "hosts-file", "", "optional JSON file describing 24 remote validator hosts")
	flag.StringVar(&cfg.sshKnownHosts, "ssh-known-hosts", "", "optional SSH known_hosts file (enforces StrictHostKeyChecking=yes when set; uses per-workdir accept-new pinned known_hosts when omitted)")
	flag.BoolVar(&cfg.keepData, "keep-data", false, "preserve work-dir after run completes")
	flag.BoolVar(&cfg.skipChaos, "skip-chaos", false, "skip Chaos A / Chaos B fault-injection tests")
	flag.Uint64Var(&cfg.stageAH, "stage-a-height", 5, "QConStageABlockHeight")
	flag.Uint64Var(&cfg.dualH, "dual-height", 97, "QConDualBlockHeight (Epoch 5 start)")
	flag.Uint64Var(&cfg.pureH, "pure-height", 121, "QConPureBlockHeight (Epoch 6 start)")
	flag.Uint64Var(&cfg.targetPure, "target-pure-blocks", 55, "minimum Stage C blocks before checkpoint/chaos")
	flag.IntVar(&cfg.tps, "tps", 80, "target aggregate concurrent transaction rate")
	flag.Parse()

	ctx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	if err := run(ctx, cfg); err != nil {
		log.Fatalf("%v", err)
	}
}

func run(ctx context.Context, cfg runConfig) error {
	if cfg.dualH <= cfg.stageAH || cfg.pureH <= cfg.dualH {
		return fmt.Errorf("invalid fork heights: stageA=%d dual=%d pure=%d", cfg.stageAH, cfg.dualH, cfg.pureH)
	}
	epochBlocks := uint64(numValidators) // wakeNumSubEpochs=1
	if cfg.dualH < 2*epochBlocks+1 {
		return fmt.Errorf("dual-height (%d) must be at least %d (Epoch 3) so Stage A certificate publication (StartEpoch=3) is active", cfg.dualH, 2*epochBlocks+1)
	}
	if maxNeeded := cfg.pureH + cfg.targetPure + 2*epochBlocks; maxNeeded > 10*epochBlocks {
		return fmt.Errorf("configured run length reaches ~height %d > Epoch 10 limit (%d) for single SubtreeCert window (Epochs 3..10); reduce --pure-height or --target-pure-blocks",
			maxNeeded, 10*epochBlocks)
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	autoWorkDir := cfg.workDir == ""
	workDir := cfg.workDir
	if autoWorkDir {
		workDir, err = os.MkdirTemp("", "pqai-cluster24-*")
		if err != nil {
			return fmt.Errorf("mkdtemp: %w", err)
		}
	} else {
		workDir, err = filepath.Abs(workDir)
		if err != nil {
			return fmt.Errorf("abs work-dir: %w", err)
		}
	}

	runStart := time.Now()
	fmt.Printf("=== IoTeX 24-Validator Live Consensus Stress & Chaos Suite ===\n")
	fmt.Printf("WorkDir: %s | StageA=%d | Dual=%d | Pure=%d | TargetTPS=%d\n",
		workDir, cfg.stageAH, cfg.dualH, cfg.pureH, cfg.tps)

	serverBin, ioctlBin, err := ensureBinaries(ctx, repoRoot, cfg.serverBin, cfg.ioctlBin, workDir)
	if err != nil {
		if !cfg.keepData && autoWorkDir && cfg.hostsFile == "" {
			_ = os.RemoveAll(workDir)
		}
		return fmt.Errorf("build binaries: %w", err)
	}

	c, err := newCluster(repoRoot, workDir, serverBin, ioctlBin, cfg.hostsFile, cfg.sshKnownHosts, cfg.stageAH, cfg.dualH, cfg.pureH)
	if err != nil {
		if !cfg.keepData && autoWorkDir && cfg.hostsFile == "" {
			_ = os.RemoveAll(workDir)
		}
		return fmt.Errorf("init cluster: %w", err)
	}
	defer func() {
		c.StopAll()
		if !cfg.keepData && autoWorkDir && cfg.hostsFile == "" {
			_ = os.RemoveAll(workDir)
		}
	}()

	if err := c.writeGenesisAndConfigs(); err != nil {
		return fmt.Errorf("write genesis and configs: %w", err)
	}
	if err := c.generateAllQConKeys(); err != nil {
		return fmt.Errorf("generate QCon keys: %w", err)
	}

	if c.remoteMode {
		fmt.Println("[Boot] Distributing genesis, configs, and PQ identities to 24 remote validators...")
		if err := c.deployAndStartRemoteAll(ctx); err != nil {
			return fmt.Errorf("deploy/start 24 remote validators: %w", err)
		}
	} else {
		fmt.Println("[Boot] Launching 24 separate iotex-server OS processes (StrictPQTLS=true, PollMode=native)...")
		if err := c.startAllLocal(ctx); err != nil {
			return fmt.Errorf("start 24 validators: %w", err)
		}
	}

	// Stage 0 -> Stage A
	fmt.Printf("[Stage 0] Waiting for all 24 validators to reach QConStageA (height %d)...\n", cfg.stageAH)
	if err := c.waitForAllHeight(ctx, cfg.stageAH, 180*time.Second, nil); err != nil {
		return fmt.Errorf("Stage 0 -> Stage A failed: %w", err)
	}
	if err := c.verifyStageAKZGSunset(ctx); err != nil {
		return fmt.Errorf("Stage A KZG sunset check failed: %w", err)
	}
	if err := c.setupStageACandGuards(ctx); err != nil {
		return fmt.Errorf("Stage A candguard/subtree setup failed: %w", err)
	}

	inj, err := newStressInjector(c, cfg.tps)
	if err != nil {
		return fmt.Errorf("init stress injector: %w", err)
	}
	if err := inj.prepareGuardedBuckets(ctx); err != nil {
		return fmt.Errorf("prepare guarded buckets: %w", err)
	}

	// Start continuous multi-worker tx stress across all 24 validator gRPC ports.
	fmt.Printf("[Load] Starting multi-worker tx stress injector (target %d TPS)...\n", cfg.tps)
	inj.start(ctx)
	defer inj.stop()

	// Cross QConDualBlockHeight (Stage B) and run through PureBlockHeight (Stage C).
	fmt.Printf("[Stage B] Crossing QConDualBlockHeight=%d and waiting for QConPureBlockHeight=%d under live tx load...\n",
		cfg.dualH, cfg.pureH)
	if err := c.waitForAllHeight(ctx, cfg.pureH+12, 360*time.Second, nil); err != nil {
		return fmt.Errorf("Stage B -> Stage C transition failed: %w", err)
	}

	seenLeaves := make(map[leafKey]uint64)
	tipNow, err := c.getHeight(ctx, c.validators[0])
	if err != nil {
		return fmt.Errorf("get tip: %w", err)
	}
	sumAB, err := c.verifyRawBlocks(ctx, 1, tipNow, seenLeaves)
	if err != nil {
		return fmt.Errorf("block verification failed up to %d: %w", tipNow, err)
	}
	fmt.Printf("[Verify] Verified blocks 1..%d: Stage0/A=%d, StageB(ECDSA^XMSS)=%d, StageC(PureXMSS)=%d, UniqueXMSSLeaves=%d\n",
		tipNow, sumAB.StageABlocks, sumAB.StageBBlocks, sumAB.StageCBlocks, sumAB.UniqueLeaves)

	// Anchor EpochFinalityCheckpoint for the epoch containing QConPureBlockHeight.
	blocksPerEpoch := uint64(numValidators) * c.genesisCfg.WakeNumSubEpochs
	pureEpoch := (cfg.pureH-1)/blocksPerEpoch + 1
	if err := c.submitAndVerifyEpochCheckpoint(ctx, pureEpoch); err != nil {
		return fmt.Errorf("EpochFinalityCheckpoint failed: %w", err)
	}

	// Ensure at least targetPure Stage C blocks before Chaos.
	if err := c.waitForAllHeight(ctx, cfg.pureH+cfg.targetPure, 360*time.Second, nil); err != nil {
		return fmt.Errorf("waiting for target Stage C blocks failed: %w", err)
	}
	hPreChaos, err := c.getHeight(ctx, c.validators[0])
	if err != nil {
		return fmt.Errorf("get pre-chaos height: %w", err)
	}
	if hPreChaos > tipNow {
		if _, err := c.verifyRawBlocks(ctx, tipNow+1, hPreChaos, seenLeaves); err != nil {
			return fmt.Errorf("Stage C verification before chaos failed: %w", err)
		}
		tipNow = hPreChaos
	}

	var chaosADur time.Duration
	if !cfg.skipChaos {
		var hChaosEnd uint64
		hChaosEnd, chaosADur, err = c.runChaosTestA(ctx, seenLeaves, tipNow)
		if err != nil {
			return fmt.Errorf("Chaos Test A failed: %w", err)
		}
		if hChaosEnd > tipNow {
			tipNow = hChaosEnd
		}
		if err := c.runChaosTestB(ctx); err != nil {
			return fmt.Errorf("Chaos Test B failed: %w", err)
		}
	}

	inj.stop()
	if err := sleepContext(ctx, 3*time.Second); err != nil {
		return err
	}

	// Verify all remaining blocks up to final tip for zero XMSS leaf reuse and Stage C purity.
	finalTip, err := c.getHeight(ctx, c.validators[0])
	if err != nil {
		return fmt.Errorf("get final tip: %w", err)
	}
	if finalTip > tipNow {
		if _, err := c.verifyRawBlocks(ctx, tipNow+1, finalTip, seenLeaves); err != nil {
			return fmt.Errorf("final Stage C block verification failed: %w", err)
		}
	}

	excludeIdx := -1
	if !cfg.skipChaos {
		excludeIdx = 23 // val-23 intentionally failed closed in Chaos B
	}
	convHeight, convHash, convDigest, err := c.verifyFinalConvergence(ctx, excludeIdx)
	if err != nil {
		return fmt.Errorf("final convergence check failed: %w", err)
	}

	snap := inj.stats.snapshot()
	elapsed := inj.stats.EndTime.Sub(inj.stats.StartTime).Seconds()
	if elapsed <= 0 {
		elapsed = 1
	}
	totalConfirmed := snap.TransfersConfirmed +
		snap.BucketOpsConfirmed +
		snap.CandOpsConfirmed +
		snap.BunkerNetConfirmed
	totalSent := snap.TransfersSent +
		snap.BucketOpsSent +
		snap.CandOpsSent +
		snap.BunkerNetSent

	fmt.Println("\n=== 24-VALIDATOR CLUSTER STRESS & CHAOS TELEMETRY ===")
	fmt.Printf("Total Wall Time:            %s\n", time.Since(runStart).Round(time.Millisecond))
	fmt.Printf("Convergence Height:         %d\n", convHeight)
	fmt.Printf("Convergence Block Hash:     %s\n", convHash)
	fmt.Printf("Convergence State Digest:   %s\n", convDigest)
	fmt.Printf("Total Unique XMSS Leaves:   %d (0 reuses)\n", len(seenLeaves))
	fmt.Printf("Tx Load Duration:           %.2fs\n", elapsed)
	fmt.Printf("Transfers (S/A/C/R/U):      %d / %d / %d / %d / %d\n",
		snap.TransfersSent, snap.TransfersAccepted, snap.TransfersConfirmed, snap.TransfersReverted, snap.TransfersUnresolved)
	fmt.Printf("GuardedBucketOps (S/A/C/R/U): %d / %d / %d / %d / %d\n",
		snap.BucketOpsSent, snap.BucketOpsAccepted, snap.BucketOpsConfirmed, snap.BucketOpsReverted, snap.BucketOpsUnresolved)
	fmt.Printf("GuardedCandOps (S/A/C/R/U): %d / %d / %d / %d / %d\n",
		snap.CandOpsSent, snap.CandOpsAccepted, snap.CandOpsConfirmed, snap.CandOpsReverted, snap.CandOpsUnresolved)
	fmt.Printf("BunkerNet (S/A/C/R/U):      %d / %d / %d / %d / %d (sandbox=%d vault=%d pqv=%d)\n",
		snap.BunkerNetSent, snap.BunkerNetAccepted, snap.BunkerNetConfirmed, snap.BunkerNetReverted, snap.BunkerNetUnresolved,
		snap.BunkerSandboxConfirmed, snap.BunkerVaultConfirmed, snap.BunkerPQVerifierConfirmed)
	fmt.Printf("Adversarial Txs (S/Rej):    %d / %d\n", snap.AdversarialSent, snap.AdversarialRejected)
	fmt.Printf("Send Errors:                %d\n", snap.SendErrors)
	fmt.Printf("Aggregate Sustained TPS:    %.2f confirmed tx/s (%.2f sent tx/s)\n",
		float64(totalConfirmed)/elapsed, float64(totalSent)/elapsed)
	if !cfg.skipChaos {
		fmt.Printf("Chaos Test A Recovery:      %s (4 SIGKILL'd nodes synced & resumed Stage C signing)\n", chaosADur.Round(time.Millisecond))
		fmt.Printf("Chaos Test B Fail-Closed:   PASS (val-23 refused to sign after consensus.db wipe)\n")
	}

	if err := validateStressResults(snap, cfg.skipChaos); err != nil {
		return err
	}
	fmt.Println("ALL 24-NODE STRESS, PQ CONSENSUS, AND CHAOS CHECKS PASSED!")
	return nil
}

func validateStressResults(snap stressStatsSnapshot, skipChaos bool) error {
	if snap.TransfersSent == 0 || snap.TransfersAccepted == 0 || snap.TransfersConfirmed == 0 {
		return fmt.Errorf("insufficient native transfer confirmations (sent=%d accepted=%d confirmed=%d)",
			snap.TransfersSent, snap.TransfersAccepted, snap.TransfersConfirmed)
	}
	if snap.TransfersReverted > 0 {
		return fmt.Errorf("native transfers reverted on-chain: %d", snap.TransfersReverted)
	}
	maxUnresTransfers := uint64(0)
	minConfTransfers := snap.TransfersAccepted
	if !skipChaos {
		maxUnresTransfers = max(uint64(5), snap.TransfersAccepted/50)
		minConfTransfers = snap.TransfersAccepted * 98 / 100
	}
	if snap.TransfersUnresolved > maxUnresTransfers {
		return fmt.Errorf("native transfers unresolved exceeded threshold: unresolved=%d max=%d",
			snap.TransfersUnresolved, maxUnresTransfers)
	}
	if snap.TransfersConfirmed < minConfTransfers {
		return fmt.Errorf("native transfer confirmation rate too low: confirmed=%d min=%d (accepted=%d)",
			snap.TransfersConfirmed, minConfTransfers, snap.TransfersAccepted)
	}

	if snap.BucketOpsSent == 0 || snap.BucketOpsAccepted == 0 || snap.BucketOpsConfirmed == 0 {
		return fmt.Errorf("insufficient GuardedBucketOp confirmations (sent=%d accepted=%d confirmed=%d)",
			snap.BucketOpsSent, snap.BucketOpsAccepted, snap.BucketOpsConfirmed)
	}
	if snap.BucketOpsReverted > 0 {
		return fmt.Errorf("GuardedBucketOps reverted on-chain: %d", snap.BucketOpsReverted)
	}
	maxUnresBucket := uint64(0)
	minConfBucket := snap.BucketOpsAccepted
	if !skipChaos {
		maxUnresBucket = max(uint64(2), snap.BucketOpsAccepted/10)
		minConfBucket = snap.BucketOpsAccepted * 90 / 100
	}
	if snap.BucketOpsUnresolved > maxUnresBucket || snap.BucketOpsConfirmed < minConfBucket {
		return fmt.Errorf("GuardedBucketOp settlement failure (confirmed=%d min=%d unresolved=%d maxUnres=%d)",
			snap.BucketOpsConfirmed, minConfBucket, snap.BucketOpsUnresolved, maxUnresBucket)
	}

	if snap.CandOpsSent == 0 || snap.CandOpsAccepted == 0 || snap.CandOpsConfirmed == 0 {
		return fmt.Errorf("insufficient GuardedCandidateOp confirmations (sent=%d accepted=%d confirmed=%d)",
			snap.CandOpsSent, snap.CandOpsAccepted, snap.CandOpsConfirmed)
	}
	if snap.CandOpsReverted > 0 {
		return fmt.Errorf("GuardedCandidateOps reverted on-chain: %d", snap.CandOpsReverted)
	}
	maxUnresCand := uint64(0)
	minConfCand := snap.CandOpsAccepted
	if !skipChaos {
		maxUnresCand = max(uint64(2), snap.CandOpsAccepted/10)
		minConfCand = snap.CandOpsAccepted * 90 / 100
	}
	if snap.CandOpsUnresolved > maxUnresCand || snap.CandOpsConfirmed < minConfCand {
		return fmt.Errorf("GuardedCandidateOp settlement failure (confirmed=%d min=%d unresolved=%d maxUnres=%d)",
			snap.CandOpsConfirmed, minConfCand, snap.CandOpsUnresolved, maxUnresCand)
	}

	if snap.BunkerNetSent == 0 || snap.BunkerNetAccepted == 0 || snap.BunkerNetConfirmed == 0 {
		return fmt.Errorf("insufficient BunkerNet confirmations (sent=%d accepted=%d confirmed=%d)",
			snap.BunkerNetSent, snap.BunkerNetAccepted, snap.BunkerNetConfirmed)
	}
	if snap.BunkerSandboxConfirmed == 0 || snap.BunkerVaultConfirmed == 0 || snap.BunkerPQVerifierConfirmed == 0 {
		return fmt.Errorf("incomplete BunkerNet sub-workload confirmations (sandbox=%d vault=%d pqv=%d)",
			snap.BunkerSandboxConfirmed, snap.BunkerVaultConfirmed, snap.BunkerPQVerifierConfirmed)
	}
	if snap.BunkerNetReverted > 0 {
		return fmt.Errorf("BunkerNet executions reverted on-chain: %d", snap.BunkerNetReverted)
	}
	maxUnresBunker := uint64(0)
	minConfBunker := snap.BunkerNetAccepted
	if !skipChaos {
		maxUnresBunker = max(uint64(3), snap.BunkerNetAccepted/20)
		minConfBunker = snap.BunkerNetAccepted * 95 / 100
	}
	if snap.BunkerNetUnresolved > maxUnresBunker || snap.BunkerNetConfirmed < minConfBunker {
		return fmt.Errorf("BunkerNet settlement failure (confirmed=%d min=%d unresolved=%d maxUnres=%d)",
			snap.BunkerNetConfirmed, minConfBunker, snap.BunkerNetUnresolved, maxUnresBunker)
	}

	totalSent := snap.TransfersSent + snap.BucketOpsSent + snap.CandOpsSent + snap.BunkerNetSent
	maxSendErrors := totalSent / 100
	if !skipChaos {
		maxSendErrors = max(uint64(8), totalSent/20)
	}
	if snap.SendErrors > maxSendErrors {
		return fmt.Errorf("excessive send errors: %d > max %d (totalSent=%d)", snap.SendErrors, maxSendErrors, totalSent)
	}

	if snap.AdversarialSent == 0 || snap.AdversarialRejected != snap.AdversarialSent {
		return fmt.Errorf("adversarial rejection mismatch: sent=%d rejected=%d", snap.AdversarialSent, snap.AdversarialRejected)
	}
	return nil
}
