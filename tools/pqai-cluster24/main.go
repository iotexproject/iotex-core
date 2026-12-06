// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

func main() {
	var (
		workDir    string
		serverBin  string
		ioctlBin   string
		hostsFile  string
		keepData   bool
		skipChaos  bool
		stageAH    uint64
		dualH      uint64
		pureH      uint64
		targetPure uint64
		tps        int
	)
	flag.StringVar(&workDir, "work-dir", "", "working directory for cluster configs, keys, DBs, and logs (default: temp dir)")
	flag.StringVar(&serverBin, "server-bin", "", "path to prebuilt iotex-server binary (built from ./server if empty)")
	flag.StringVar(&ioctlBin, "ioctl-bin", "", "path to prebuilt ioctl binary (built from ./tools/ioctl if empty)")
	flag.StringVar(&hostsFile, "hosts-file", "", "optional JSON file describing 24 remote validator hosts")
	flag.BoolVar(&keepData, "keep-data", false, "preserve work-dir after run completes")
	flag.BoolVar(&skipChaos, "skip-chaos", false, "skip Chaos A / Chaos B fault-injection tests")
	flag.Uint64Var(&stageAH, "stage-a-height", 5, "QConStageABlockHeight")
	flag.Uint64Var(&dualH, "dual-height", 97, "QConDualBlockHeight (Epoch 5 start)")
	flag.Uint64Var(&pureH, "pure-height", 121, "QConPureBlockHeight (Epoch 6 start)")
	flag.Uint64Var(&targetPure, "target-pure-blocks", 55, "minimum Stage C blocks before checkpoint/chaos")
	flag.IntVar(&tps, "tps", 80, "target aggregate concurrent transaction rate")
	flag.Parse()

	if dualH <= stageAH || pureH <= dualH {
		log.Fatalf("invalid fork heights: stageA=%d dual=%d pure=%d", stageAH, dualH, pureH)
	}
	epochBlocks := uint64(numValidators) // wakeNumSubEpochs=1
	if dualH < 2*epochBlocks+1 {
		log.Fatalf("dual-height (%d) must be at least %d (Epoch 3) so Stage A certificate publication (StartEpoch=3) is active", dualH, 2*epochBlocks+1)
	}
	if maxNeeded := pureH + targetPure + 2*epochBlocks; maxNeeded > 10*epochBlocks {
		log.Fatalf("configured run length reaches ~height %d > Epoch 10 limit (%d) for single SubtreeCert window (Epochs 3..10); reduce --pure-height or --target-pure-blocks",
			maxNeeded, 10*epochBlocks)
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		log.Fatalf("getwd: %v", err)
	}
	autoWorkDir := workDir == ""
	if autoWorkDir {
		workDir, err = os.MkdirTemp("", "pqai-cluster24-*")
		if err != nil {
			log.Fatalf("mkdtemp: %v", err)
		}
	} else {
		workDir, err = filepath.Abs(workDir)
		if err != nil {
			log.Fatalf("abs work-dir: %v", err)
		}
	}

	runStart := time.Now()
	fmt.Printf("=== IoTeX 24-Validator Live Consensus Stress & Chaos Suite ===\n")
	fmt.Printf("WorkDir: %s | StageA=%d | Dual=%d | Pure=%d | TargetTPS=%d\n",
		workDir, stageAH, dualH, pureH, tps)

	serverBin, ioctlBin, err = ensureBinaries(repoRoot, serverBin, ioctlBin, workDir)
	if err != nil {
		log.Fatalf("build binaries: %v", err)
	}

	c, err := newCluster(repoRoot, workDir, serverBin, ioctlBin, hostsFile, stageAH, dualH, pureH)
	if err != nil {
		log.Fatalf("init cluster: %v", err)
	}
	if err := c.writeGenesisAndConfigs(); err != nil {
		log.Fatalf("write genesis and configs: %v", err)
	}
	if err := c.generateAllQConKeys(); err != nil {
		log.Fatalf("generate QCon keys: %v", err)
	}

	defer func() {
		c.stopAll()
		if !keepData && autoWorkDir && hostsFile == "" {
			_ = os.RemoveAll(workDir)
		}
	}()

	fatal := func(format string, args ...any) {
		c.stopAll()
		log.Fatalf(format, args...)
	}

	if c.remoteMode {
		fmt.Println("[Boot] Distributing genesis, configs, and PQ identities to 24 remote validators...")
		if err := c.deployAndStartRemoteAll(); err != nil {
			fatal("deploy/start 24 remote validators: %v", err)
		}
	} else {
		fmt.Println("[Boot] Launching 24 separate iotex-server OS processes (StrictPQTLS=true, PollMode=native)...")
		if err := c.startAllLocal(); err != nil {
			fatal("start 24 validators: %v", err)
		}
	}

	// Stage 0 -> Stage A
	fmt.Printf("[Stage 0] Waiting for all 24 validators to reach QConStageA (height %d)...\n", stageAH)
	if err := c.waitForAllHeight(stageAH, 180*time.Second, nil); err != nil {
		fatal("Stage 0 -> Stage A failed: %v", err)
	}
	if err := c.verifyStageAKZGSunset(); err != nil {
		fatal("Stage A KZG sunset check failed: %v", err)
	}
	if err := c.setupStageACandGuards(); err != nil {
		fatal("Stage A candguard/subtree setup failed: %v", err)
	}

	inj, err := newStressInjector(c, tps)
	if err != nil {
		fatal("init stress injector: %v", err)
	}
	if err := inj.prepareGuardedBuckets(); err != nil {
		fatal("prepare guarded buckets: %v", err)
	}

	// Start continuous multi-worker tx stress across all 24 validator gRPC ports.
	fmt.Printf("[Load] Starting multi-worker tx stress injector (target %d TPS)...\n", tps)
	inj.start()

	// Cross QConDualBlockHeight (Stage B) and run through PureBlockHeight (Stage C).
	fmt.Printf("[Stage B] Crossing QConDualBlockHeight=%d and waiting for QConPureBlockHeight=%d under live tx load...\n",
		dualH, pureH)
	if err := c.waitForAllHeight(pureH+12, 360*time.Second, nil); err != nil {
		inj.stop()
		fatal("Stage B -> Stage C transition failed: %v", err)
	}

	seenLeaves := make(map[leafKey]uint64)
	tipNow, err := c.getHeight(c.validators[0])
	if err != nil {
		inj.stop()
		fatal("get tip: %v", err)
	}
	sumAB, err := c.verifyRawBlocks(1, tipNow, seenLeaves)
	if err != nil {
		inj.stop()
		fatal("block verification failed up to %d: %v", tipNow, err)
	}
	fmt.Printf("[Verify] Verified blocks 1..%d: Stage0/A=%d, StageB(ECDSA^XMSS)=%d, StageC(PureXMSS)=%d, UniqueXMSSLeaves=%d\n",
		tipNow, sumAB.StageABlocks, sumAB.StageBBlocks, sumAB.StageCBlocks, sumAB.UniqueLeaves)

	// Anchor EpochFinalityCheckpoint for the epoch containing QConPureBlockHeight.
	blocksPerEpoch := uint64(numValidators) * c.genesisCfg.WakeNumSubEpochs
	pureEpoch := (pureH-1)/blocksPerEpoch + 1
	if err := c.submitAndVerifyEpochCheckpoint(pureEpoch); err != nil {
		inj.stop()
		fatal("EpochFinalityCheckpoint failed: %v", err)
	}

	// Ensure at least targetPure Stage C blocks before Chaos.
	if err := c.waitForAllHeight(pureH+targetPure, 360*time.Second, nil); err != nil {
		inj.stop()
		fatal("waiting for target Stage C blocks failed: %v", err)
	}
	hPreChaos, err := c.getHeight(c.validators[0])
	if err != nil {
		inj.stop()
		fatal("get pre-chaos height: %v", err)
	}
	if hPreChaos > tipNow {
		if _, err := c.verifyRawBlocks(tipNow+1, hPreChaos, seenLeaves); err != nil {
			inj.stop()
			fatal("Stage C verification before chaos failed: %v", err)
		}
		tipNow = hPreChaos
	}

	var chaosADur time.Duration
	if !skipChaos {
		var hChaosEnd uint64
		hChaosEnd, chaosADur, err = c.runChaosTestA(seenLeaves, tipNow)
		if err != nil {
			inj.stop()
			fatal("Chaos Test A failed: %v", err)
		}
		if hChaosEnd > tipNow {
			tipNow = hChaosEnd
		}
		if err := c.runChaosTestB(); err != nil {
			inj.stop()
			fatal("Chaos Test B failed: %v", err)
		}
	}

	inj.stop()
	time.Sleep(3 * time.Second)

	// Verify all remaining blocks up to final tip for zero XMSS leaf reuse and Stage C purity.
	finalTip, err := c.getHeight(c.validators[0])
	if err != nil {
		fatal("get final tip: %v", err)
	}
	if finalTip > tipNow {
		if _, err := c.verifyRawBlocks(tipNow+1, finalTip, seenLeaves); err != nil {
			fatal("final Stage C block verification failed: %v", err)
		}
	}

	excludeIdx := -1
	if !skipChaos {
		excludeIdx = 23 // val-23 intentionally failed closed in Chaos B
	}
	convHeight, convHash, convDigest, err := c.verifyFinalConvergence(excludeIdx)
	if err != nil {
		fatal("final convergence check failed: %v", err)
	}

	elapsed := inj.stats.EndTime.Sub(inj.stats.StartTime).Seconds()
	if elapsed <= 0 {
		elapsed = 1
	}
	totalAccepted := inj.stats.TransfersAccepted.Load() +
		inj.stats.BucketOpsSucceeded.Load() +
		inj.stats.CandOpsSucceeded.Load() +
		inj.stats.BunkerNetSucceeded.Load()
	totalSent := inj.stats.TransfersSent.Load() +
		inj.stats.BucketOpsSent.Load() +
		inj.stats.CandOpsSent.Load() +
		inj.stats.BunkerNetSent.Load()

	fmt.Println("\n=== 24-VALIDATOR CLUSTER STRESS & CHAOS TELEMETRY ===")
	fmt.Printf("Total Wall Time:            %s\n", time.Since(runStart).Round(time.Millisecond))
	fmt.Printf("Convergence Height:         %d\n", convHeight)
	fmt.Printf("Convergence Block Hash:     %s\n", convHash)
	fmt.Printf("Convergence State Digest:   %s\n", convDigest)
	fmt.Printf("Total Unique XMSS Leaves:   %d (0 reuses)\n", len(seenLeaves))
	fmt.Printf("Tx Load Duration:           %.2fs\n", elapsed)
	fmt.Printf("Transfers (Sent/Acc/Rec):  %d / %d / %d\n", inj.stats.TransfersSent.Load(), inj.stats.TransfersAccepted.Load(), inj.stats.TransfersReceiptsOK.Load())
	fmt.Printf("GuardedBucketOps (S/OK):    %d / %d\n", inj.stats.BucketOpsSent.Load(), inj.stats.BucketOpsSucceeded.Load())
	fmt.Printf("GuardedCandidateOps (S/OK): %d / %d\n", inj.stats.CandOpsSent.Load(), inj.stats.CandOpsSucceeded.Load())
	fmt.Printf("BunkerNet RV64IM (S/Acc/Rec): %d / %d / %d\n", inj.stats.BunkerNetSent.Load(), inj.stats.BunkerNetSucceeded.Load(), inj.stats.BunkerNetReceiptsOK.Load())
	fmt.Printf("Adversarial Txs (S/Rej):    %d / %d\n", inj.stats.AdversarialSent.Load(), inj.stats.AdversarialRejected.Load())
	fmt.Printf("Send Errors:                %d\n", inj.stats.SendErrors.Load())
	fmt.Printf("Aggregate Sustained TPS:    %.2f accepted tx/s (%.2f sent tx/s)\n",
		float64(totalAccepted)/elapsed, float64(totalSent)/elapsed)
	if !skipChaos {
		fmt.Printf("Chaos Test A Recovery:      %s (4 SIGKILL'd nodes synced & resumed Stage C signing)\n", chaosADur.Round(time.Millisecond))
		fmt.Printf("Chaos Test B Fail-Closed:   PASS (val-23 refused to sign after consensus.db wipe)\n")
	}

	if inj.stats.TransfersReceiptsOK.Load() == 0 {
		fatal("no native transfer receipts succeeded under live load (accepted=%d)", inj.stats.TransfersAccepted.Load())
	}
	if inj.stats.BucketOpsSucceeded.Load() == 0 {
		fatal("no GuardedBucketOp receipts succeeded under live load (sent=%d)", inj.stats.BucketOpsSent.Load())
	}
	if inj.stats.CandOpsSucceeded.Load() == 0 {
		fatal("no GuardedCandidateOp receipts succeeded under live load (sent=%d)", inj.stats.CandOpsSent.Load())
	}
	if inj.stats.BunkerNetReceiptsOK.Load() == 0 {
		fatal("no BunkerNet RV64IM receipts succeeded under live load (sent=%d)", inj.stats.BunkerNetSent.Load())
	}
	if inj.stats.AdversarialSent.Load() == 0 || inj.stats.AdversarialRejected.Load() != inj.stats.AdversarialSent.Load() {
		fatal("adversarial rejection mismatch: sent=%d rejected=%d", inj.stats.AdversarialSent.Load(), inj.stats.AdversarialRejected.Load())
	}
	fmt.Println("ALL 24-NODE STRESS, PQ CONSENSUS, AND CHAOS CHECKS PASSED!")
}
