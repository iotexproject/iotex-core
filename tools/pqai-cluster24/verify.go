// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
)

type leafKey struct {
	candID [20]byte
	certID [32]byte
	leaf   uint32
}

type blockVerifySummary struct {
	StageABlocks int
	StageBBlocks int
	StageCBlocks int
	UniqueLeaves int
	SeenLeaves   map[leafKey]uint64
	Participated map[[20]byte]int
}

func (c *cluster) verifyRawBlocks(ctx context.Context, start, end uint64, seen map[leafKey]uint64) (*blockVerifySummary, error) {
	if seen == nil {
		seen = make(map[leafKey]uint64)
	}
	sum := &blockVerifySummary{
		SeenLeaves:   seen,
		Participated: make(map[[20]byte]int),
	}
	v := c.validators[0]
	const batch = uint64(50)
	for cur := start; cur <= end; cur += batch {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cnt := batch
		if cur+cnt-1 > end {
			cnt = end - cur + 1
		}
		blks, err := c.getRawBlocks(ctx, v, cur, cnt)
		if err != nil {
			return nil, errors.Wrapf(err, "GetRawBlocks(%d, %d)", cur, cnt)
		}
		if uint64(len(blks)) != cnt {
			return nil, fmt.Errorf("GetRawBlocks(%d, %d) returned %d blocks", cur, cnt, len(blks))
		}
		for _, blk := range blks {
			hdr := blk.GetHeader()
			ftr := blk.GetFooter()
			h := hdr.GetCore().GetHeight()
			if h == 0 {
				continue
			}
			switch {
			case h < c.dualHeight:
				if len(hdr.GetProducerPubkey()) == 0 || len(hdr.GetSignature()) == 0 {
					return nil, fmt.Errorf("height %d (Stage 0/A) missing classical header signature", h)
				}
				if len(hdr.GetPqSignature()) > 0 || len(hdr.GetProducerCandidateID()) > 0 || len(ftr.GetPqEndorsements()) > 0 {
					return nil, fmt.Errorf("height %d (Stage 0/A) has unexpected PQ consensus fields", h)
				}
				sum.StageABlocks++
			case h < c.pureHeight:
				if len(hdr.GetProducerPubkey()) == 0 || len(hdr.GetSignature()) == 0 || len(ftr.GetEndorsements()) < 17 {
					return nil, fmt.Errorf("height %d (Stage B) missing classical signatures/endorsements (pub=%d sig=%d end=%d)",
						h, len(hdr.GetProducerPubkey()), len(hdr.GetSignature()), len(ftr.GetEndorsements()))
				}
				if len(hdr.GetProducerCandidateID()) != 20 || len(hdr.GetPqSignature()) == 0 || len(ftr.GetPqEndorsements()) < 17 {
					return nil, fmt.Errorf("height %d (Stage B) missing PQ signatures/endorsements (cand=%d pqSig=%d pqEnd=%d)",
						h, len(hdr.GetProducerCandidateID()), len(hdr.GetPqSignature()), len(ftr.GetPqEndorsements()))
				}
				if err := recordAndCheckBlockLeaves(h, hdr.GetProducerCandidateID(), hdr.GetPqSignature(), ftr.GetPqEndorsements(), seen, sum.Participated); err != nil {
					return nil, err
				}
				sum.StageBBlocks++
			default:
				if len(hdr.GetProducerPubkey()) != 0 || len(hdr.GetSignature()) != 0 || len(ftr.GetEndorsements()) != 0 {
					return nil, fmt.Errorf("height %d (Stage C) leaked classical signatures/endorsements (pub=%d sig=%d end=%d)",
						h, len(hdr.GetProducerPubkey()), len(hdr.GetSignature()), len(ftr.GetEndorsements()))
				}
				if len(hdr.GetProducerCandidateID()) != 20 || len(hdr.GetPqSignature()) == 0 || len(ftr.GetPqEndorsements()) < 17 {
					return nil, fmt.Errorf("height %d (Stage C) missing PQ signatures/endorsements (cand=%d pqSig=%d pqEnd=%d)",
						h, len(hdr.GetProducerCandidateID()), len(hdr.GetPqSignature()), len(ftr.GetPqEndorsements()))
				}
				if err := recordAndCheckBlockLeaves(h, hdr.GetProducerCandidateID(), hdr.GetPqSignature(), ftr.GetPqEndorsements(), seen, sum.Participated); err != nil {
					return nil, err
				}
				sum.StageCBlocks++
			}
		}
	}
	sum.UniqueLeaves = len(seen)
	return sum, nil
}

func recordAndCheckBlockLeaves(height uint64, candRaw, hdrSigRaw []byte, pqEndRaw [][]byte, seen map[leafKey]uint64, participated map[[20]byte]int) error {
	var candID [20]byte
	copy(candID[:], candRaw)
	var hdrSig qcon.HeaderSigV2
	if err := hdrSig.UnmarshalBinary(hdrSigRaw); err != nil {
		return errors.Wrapf(err, "height %d unmarshal HeaderSigV2", height)
	}
	hk := leafKey{candID: candID, certID: hdrSig.CertID, leaf: hdrSig.LeafIndex}
	if prevH, dup := seen[hk]; dup {
		return fmt.Errorf("XMSS leaf reuse detected for producer %x cert %x leaf %d (heights %d and %d)",
			candID[:4], hdrSig.CertID[:4], hdrSig.LeafIndex, prevH, height)
	}
	seen[hk] = height
	participated[candID]++

	for i, raw := range pqEndRaw {
		var en qcon.EndorsementV2
		if err := en.UnmarshalBinary(raw); err != nil {
			return errors.Wrapf(err, "height %d unmarshal PQ endorsement %d", height, i)
		}
		ek := leafKey{candID: en.CandidateID, certID: en.CertID, leaf: en.LeafIndex}
		if prevH, dup := seen[ek]; dup {
			return fmt.Errorf("XMSS leaf reuse detected for endorser %x cert %x leaf %d (heights %d and %d)",
				en.CandidateID[:4], en.CertID[:4], en.LeafIndex, prevH, height)
		}
		seen[ek] = height
		participated[en.CandidateID]++
	}
	return nil
}

func (c *cluster) runChaosTestA(ctx context.Context, seenLeaves map[leafKey]uint64, lastVerified uint64) (uint64, time.Duration, error) {
	killedIndices := []int{20, 21, 22, 23}
	skip := map[int]bool{20: true, 21: true, 22: true, 23: true}

	hBefore, err := c.getHeight(ctx, c.validators[0])
	if err != nil {
		return 0, 0, err
	}
	fmt.Printf("[Chaos A] Sending SIGKILL to val-20..23 at height %d under live tx load...\n", hBefore)
	for _, idx := range killedIndices {
		if err := c.stopValidator(ctx, c.validators[idx], true); err != nil {
			return 0, 0, err
		}
	}

	// Remaining 20 validators must keep finalizing >= 10 Stage C pure-XMSS blocks.
	targetDuringCrash := hBefore + 10
	if err := c.waitForAllHeight(ctx, targetDuringCrash, 120*time.Second, skip); err != nil {
		return 0, 0, errors.Wrap(err, "20 healthy validators stalled during Chaos A")
	}
	hAfterCrash, err := c.getHeight(ctx, c.validators[0])
	if err != nil {
		return 0, 0, err
	}
	verifyFrom := lastVerified + 1
	if verifyFrom <= hAfterCrash {
		if _, err := c.verifyRawBlocks(ctx, verifyFrom, hAfterCrash, seenLeaves); err != nil {
			return 0, 0, errors.Wrap(err, "verify Stage C blocks during 4-node crash")
		}
	}
	fmt.Printf("[Chaos A] 20 healthy validators finalized %d Stage C blocks (%d -> %d) while 4 nodes were down.\n",
		hAfterCrash-hBefore, hBefore, hAfterCrash)

	// Restart the 4 killed validators and verify catch-up + resumed participation.
	recStart := time.Now()
	for _, idx := range killedIndices {
		if err := c.startValidator(ctx, c.validators[idx]); err != nil {
			return 0, 0, err
		}
	}
	for _, idx := range killedIndices {
		if err := c.waitForGRPCPort(ctx, c.validators[idx], 45*time.Second); err != nil {
			return 0, 0, err
		}
	}
	targetResume := hAfterCrash + 8
	if err := c.waitForAllHeight(ctx, targetResume, 120*time.Second, nil); err != nil {
		return 0, 0, errors.Wrap(err, "restarted validators failed to catch up in Chaos A")
	}
	recDur := time.Since(recStart)

	hFinal := hAfterCrash
	participated := make(map[[20]byte]int)
	resumedCount := 0
	deadline := time.Now().Add(45 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		tipNow, err := c.getHeight(ctx, c.validators[0])
		if err != nil {
			return 0, 0, err
		}
		if tipNow > hFinal {
			sum, err := c.verifyRawBlocks(ctx, hFinal+1, tipNow, seenLeaves)
			if err != nil {
				return 0, 0, errors.Wrap(err, "verify Stage C blocks after 4-node recovery")
			}
			for cid, cnt := range sum.Participated {
				participated[cid] += cnt
			}
			hFinal = tipNow
		}
		resumedCount = 0
		for _, idx := range killedIndices {
			if participated[c.validators[idx].CandID] > 0 {
				resumedCount++
			}
		}
		if resumedCount == len(killedIndices) {
			break
		}
		if !time.Now().Before(deadline) {
			return 0, 0, fmt.Errorf("only %d/%d restarted validators resumed signing Stage C blocks after Chaos A recovery",
				resumedCount, len(killedIndices))
		}
		if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
			return 0, 0, err
		}
	}
	fmt.Printf("[Chaos A] All 4 SIGKILL'd validators recovered in %s, caught up to %d, and %d/4 signed Stage C blocks with zero XMSS leaf reuse.\n",
		recDur.Round(time.Millisecond), hFinal, resumedCount)
	return hFinal, recDur, nil
}

func (c *cluster) runChaosTestB(ctx context.Context) error {
	val := c.validators[23]
	fmt.Println("[Chaos B] Stopping val-23, deleting consensus.db while keeping qcon-key.json (QConAutoSynchronize=false)...")
	if err := c.stopValidator(ctx, val, false); err != nil {
		return err
	}
	if c.remoteMode {
		if val.SSHHost == "" {
			return errors.New("val-23 has no sshHost configured for Chaos B")
		}
		rmCtx, rmCancel := context.WithTimeout(ctx, 15*time.Second)
		rmArgs := append(val.sshArgs(), val.sshTarget(), "sudo rm -rf "+shellQuote(val.ConsensusDBPath))
		cmd := exec.CommandContext(rmCtx, "ssh", rmArgs...)
		out, err := cmd.CombinedOutput()
		rmCancel()
		if err != nil {
			return fmt.Errorf("remote wipe consensus.db: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	} else {
		if err := os.RemoveAll(val.ConsensusDBPath); err != nil {
			return err
		}
	}

	if c.remoteMode {
		sinceTS := time.Now().UTC().Add(-2 * time.Second).Format("2006-01-02 15:04:05")
		if err := c.startValidator(ctx, val); err != nil {
			return errors.Wrap(err, "remote start val-23 in Chaos B")
		}
		deadline := time.Now().Add(45 * time.Second)
		var lastJStr string
		for time.Now().Before(deadline) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := c.waitForGRPCPort(ctx, val, 2*time.Second); err == nil {
				return errors.New("val-23 unexpectedly came online after consensus.db wipe")
			}
			jCtx, jCancel := context.WithTimeout(ctx, 10*time.Second)
			jArgs := append(val.sshArgs(), val.sshTarget(),
				fmt.Sprintf("sudo journalctl -u %s --since '%s UTC' -n 100 --no-pager", val.ServiceName, sinceTS))
			jCmd := exec.CommandContext(jCtx, "ssh", jArgs...)
			jOut, jErr := jCmd.CombinedOutput()
			jCancel()
			if jErr == nil {
				lastJStr = string(jOut)
				if strings.Contains(lastJStr, "signing watermark") ||
					strings.Contains(lastJStr, "empty signing journal") ||
					strings.Contains(lastJStr, "ErrWatermark") {
					fmt.Println("[Chaos B] Verified val-23 refused to start/sign after consensus.db wipe (fail-closed).")
					return nil
				}
			}
			if err := sleepContext(ctx, 1*time.Second); err != nil {
				return err
			}
		}
		return fmt.Errorf("val-23 failed to start remotely but lacked expected watermark/journal diagnostic:\n%s", lastJStr)
	}

	var startOffset int64
	if fi, statErr := os.Stat(val.LogPath); statErr == nil {
		startOffset = fi.Size()
	}

	// Launch val-23 directly and wait up to 15s for it to fail-closed and exit non-zero.
	f, err := os.OpenFile(val.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.Command(c.serverBin,
		"-genesis-path", c.genesisPath,
		"-config-path", val.ConfigPath,
		"-plugin", "gateway",
	)
	configureChildProcess(cmd)
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		signalProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return ctx.Err()
	case waitErr := <-done:
		if waitErr == nil {
			return errors.New("val-23 exited 0 after consensus.db wipe; expected fail-closed error")
		}
		ok, matched, _ := fileContainsFromOffset(val.LogPath, startOffset,
			"signing watermark", "empty signing journal", "ErrWatermark")
		if !ok {
			return fmt.Errorf("val-23 exited (%v) but expected watermark/journal fail-closed error in %s (offset %d)", waitErr, val.LogPath, startOffset)
		}
		lines := strings.Split(strings.TrimSpace(matched), "\n")
		last := lines[len(lines)-1]
		fmt.Printf("[Chaos B] Verified fail-closed protection: val-23 refused to sign and exited (%v): %s\n", waitErr, last)
		return nil
	case <-timer.C:
		signalProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return errors.New("val-23 stayed alive >15s after consensus.db wipe; expected fail-closed abort")
	}
}

func fileContainsFromOffset(path string, offset int64, substrs ...string) (bool, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, "", err
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return false, "", err
		}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var matches []string
	for sc.Scan() {
		line := sc.Text()
		for _, sub := range substrs {
			if strings.Contains(line, sub) {
				matches = append(matches, line)
				break
			}
		}
	}
	if err := sc.Err(); err != nil {
		return false, "", err
	}
	if len(matches) > 0 {
		return true, strings.Join(matches, "\n"), nil
	}
	return false, "", nil
}

func (c *cluster) verifyFinalConvergence(ctx context.Context, excludeIdx int) (uint64, string, string, error) {
	heights := make([]uint64, 0, numValidators-1)
	minH := ^uint64(0)
	maxH := uint64(0)
	for _, v := range c.validators {
		if v.Index == excludeIdx {
			continue
		}
		h, err := c.getHeight(ctx, v)
		if err != nil {
			return 0, "", "", errors.Wrapf(err, "GetChainMeta val-%02d", v.Index)
		}
		heights = append(heights, h)
		if h < minH {
			minH = h
		}
		if h > maxH {
			maxH = h
		}
	}
	if maxH-minH > 2 {
		return 0, "", "", fmt.Errorf("excessive height spread across 23 healthy validators: min=%d max=%d", minH, maxH)
	}

	var refHash, refDigest string
	for _, v := range c.validators {
		if v.Index == excludeIdx {
			continue
		}
		cli, err := c.grpcClient(v)
		if err != nil {
			return 0, "", "", err
		}
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, err := cli.GetBlockMetas(callCtx, &iotexapi.GetBlockMetasRequest{
			Lookup: &iotexapi.GetBlockMetasRequest_ByIndex{
				ByIndex: &iotexapi.GetBlockMetasByIndexRequest{
					Start: minH,
					Count: 1,
				},
			},
		})
		cancel()
		if err != nil || len(resp.GetBlkMetas()) == 0 {
			return 0, "", "", fmt.Errorf("val-%02d GetBlockMetas(%d) failed: %v", v.Index, minH, err)
		}
		m := resp.GetBlkMetas()[0]
		if refHash == "" {
			refHash = m.GetHash()
			refDigest = m.GetDeltaStateDigest()
		} else {
			if m.GetHash() != refHash || m.GetDeltaStateDigest() != refDigest {
				return 0, "", "", fmt.Errorf("state divergence on val-%02d at height %d: hash=%s (want %s), digest=%s (want %s)",
					v.Index, minH, m.GetHash(), refHash, m.GetDeltaStateDigest(), refDigest)
			}
		}
	}
	fmt.Printf("[Convergence] All %d healthy validators agree 100%% at height %d (blockHash=%s, deltaStateDigest=%s).\n",
		len(heights), minH, refHash, refDigest)
	return minH, refHash, refDigest, nil
}
