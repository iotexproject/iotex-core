// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"testing"

	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

func buildTestMerkleProofs(ckpts [][2]*big.Int, endX *big.Int, steps uint64) (string, []PoUWSegmentProof) {
	totalLeaves := uint64(len(ckpts))
	treeSize := uint64(1)
	depth := 0
	for treeSize < totalLeaves {
		treeSize <<= 1
		depth++
	}
	level := make([][32]byte, treeSize)
	for i := uint64(0); i < totalLeaves; i++ {
		level[i] = ckptLeafHash(i, ckpts[i][0], ckpts[i][1])
	}
	layers := [][][32]byte{level}
	cur := level
	for d := 0; d < depth; d++ {
		nxt := make([][32]byte, len(cur)/2)
		for i := 0; i < len(cur); i += 2 {
			var buf [64]byte
			copy(buf[:32], cur[i][:])
			copy(buf[32:], cur[i+1][:])
			nxt[i/2] = sha256.Sum256(buf[:])
		}
		layers = append(layers, nxt)
		cur = nxt
	}
	rootHex := hex.EncodeToString(layers[len(layers)-1][0][:])
	numSegs := totalLeaves - 1
	reqSegs := fiatShamirAuditSegments(rootHex, endX, steps, numSegs)

	merklePath := func(leafIdx uint64) []string {
		sibs := make([]string, depth)
		idx := leafIdx
		for d := 0; d < depth; d++ {
			sib := layers[d][idx^1]
			sibs[d] = "0x" + hex.EncodeToString(sib[:])
			idx >>= 1
		}
		return sibs
	}

	out := make([]PoUWSegmentProof, 0, len(reqSegs))
	for _, segIdx := range reqSegs {
		out = append(out, PoUWSegmentProof{
			SegIdx:     segIdx,
			StartA:     fmtHexBig(ckpts[segIdx][0]),
			StartB:     fmtHexBig(ckpts[segIdx][1]),
			EndA:       fmtHexBig(ckpts[segIdx+1][0]),
			EndB:       fmtHexBig(ckpts[segIdx+1][1]),
			ProofStart: merklePath(segIdx),
			ProofEnd:   merklePath(segIdx + 1),
		})
	}
	return "0x" + rootHex, out
}

func TestClassicalLadderAnd21MSchedule(t *testing.T) {
	ladder := buildCanonicalLadder()
	if len(ladder) != 10 {
		t.Fatalf("expected 10 ladder tiers, got %d", len(ladder))
	}
	var sumTierBudgets uint64
	for _, tier := range ladder {
		sumTierBudgets += tier.TierBudgetBPQ
		if !tier.p.ProbablyPrime(20) {
			t.Fatalf("tier %s field p is not prime", tier.ID)
		}
		if !tier.n.ProbablyPrime(20) {
			t.Fatalf("tier %s order n is not prime", tier.ID)
		}
		if !tier.isOnCurve(tier.gx, tier.gy) {
			t.Fatalf("tier %s generator G not on curve", tier.ID)
		}
		if !tier.isOnCurve(tier.qx, tier.qy) {
			t.Fatalf("tier %s target Q not on curve", tier.ID)
		}
		if ox, _ := tier.scalarMul(tier.n, tier.gx, tier.gy); ox != nil {
			t.Fatalf("tier %s n*G != O", tier.ID)
		}
		if ox, _ := tier.scalarMul(tier.n, tier.qx, tier.qy); ox != nil {
			t.Fatalf("tier %s n*Q != O", tier.ID)
		}
	}
	if sumTierBudgets != PoUWMiningReserveBPQ {
		t.Fatalf("expected sum of tier budgets = %d BPQ, got %d BPQ", PoUWMiningReserveBPQ, sumTierBudgets)
	}

	// Verify 21,000,000 BPQ geometric halving invariant
	maxWei := unit.ConvertIotxToRau(int64(PoUWMaxSupplyBPQ))
	curWei := unit.ConvertIotxToRau(int64(PoUWBootstrapBPQ))
	var units uint64
	for era := 0; era < 30; era++ {
		rew, next := computeRewardWei(units, PoUWUnitsPerEra, curWei)
		curWei.Add(curWei, rew)
		units = next
		if curWei.Cmp(maxWei) > 0 {
			t.Fatalf("era %d exceeded 21M cap: %s > %s", era, curWei.String(), maxWei.String())
		}
	}
	// After 30 halvings (~60 years), total supply must be within < 0.05 BPQ of 21,000,000 BPQ
	diff := new(big.Int).Sub(maxWei, curWei)
	if diff.Cmp(unit.ConvertIotxToRau(1)) >= 0 {
		t.Fatalf("expected convergence to 21,000,000 BPQ, remaining diff=%s wei", diff.String())
	}
}

func TestPoUWSegmentedProofAndRealECC48Crack(t *testing.T) {
	dir := t.TempDir()
	eng, err := newPoUWEngine(nil, dir)
	if err != nil {
		t.Fatalf("newPoUWEngine: %v", err)
	}
	minerA := "0x1111111111111111111111111111111111111111"
	minerB := "0x2222222222222222222222222222222222222222"

	// 1. Test Segmented Merkle Proof (> 131,072 steps) on ECC-48
	tier0 := eng.ladder[0]
	tp0 := eng.state.TierProgressMap[tier0.ID]
	wnLong := "seg-test-1"
	a0, b0 := tier0.deriveStartScalars(tp0.TierSeed, minerA, wnLong)

	curA, curB := new(big.Int).Set(a0), new(big.Int).Set(b0)
	ckpts := [][2]*big.Int{{new(big.Int).Set(curA), new(big.Int).Set(curB)}}
	var totalSteps uint64
	var endX, endY *big.Int

	// Walk at least 135,000 steps and continue until hitting a 14-bit DP
	for {
		rem := PoUWCheckpointStride - (totalSteps % PoUWCheckpointStride)
		for s := uint64(0); s < rem; s++ {
			nx, ny, na, nb, err := tier0.replayRhoSegment(curA, curB, 1)
			if err != nil {
				t.Fatal(err)
			}
			totalSteps++
			curA, curB, endX, endY = na, nb, nx, ny
			if totalSteps > PoUWDirectReplayMaxSteps && trailingZeroBitsBig(endX, tier0.Bits) >= tier0.BaseDpBits {
				break
			}
		}
		ckpts = append(ckpts, [2]*big.Int{new(big.Int).Set(curA), new(big.Int).Set(curB)})
		if totalSteps > PoUWDirectReplayMaxSteps && trailingZeroBitsBig(endX, tier0.Bits) >= tier0.BaseDpBits {
			break
		}
	}

	rootHex, segProofs := buildTestMerkleProofs(ckpts, endX, totalSteps)
	res, code, err := eng.VerifyAndSubmit(context.Background(), PoUWSubmitRequest{
		Miner:         minerA,
		TierID:        tier0.ID,
		WalkNonce:     wnLong,
		Steps:         totalSteps,
		EndA:          fmtHexBig(curA),
		EndB:          fmtHexBig(curB),
		EndX:          fmtHexBig(endX),
		EndY:          fmtHexBig(endY),
		CkptRoot:      rootHex,
		SegmentProofs: segProofs,
	}, "127.0.0.1", false)
	if err != nil || code != 200 || !res.OK {
		t.Fatalf("segmented submit failed (code=%d): %v", code, err)
	}
	if res.MintedBPQ != "5" {
		t.Fatalf("expected Era 0 standard DP reward = 5 BPQ, got %s", res.MintedBPQ)
	}

	// 2. Reject fake/spoofed non-canonical endpoint
	_, badCode, badErr := eng.VerifyAndSubmit(context.Background(), PoUWSubmitRequest{
		Miner:     minerA,
		TierID:    tier0.ID,
		WalkNonce: "spoof-1",
		Steps:     10,
		EndA:      fmtHexBig(curA),
		EndB:      fmtHexBig(curB),
		EndX:      fmtHexBig(endX),
		EndY:      fmtHexBig(endY),
	}, "127.0.0.1", true)
	if badErr == nil || badCode == 200 {
		t.Fatalf("expected spoofed walk to be rejected")
	}

	// 3. Mine real Distinguished Points until ECC-48 genuinely collides and solves Q = d*G!
	cracked := false
	for nonceIdx := 1; nonceIdx <= 6000; nonceIdx++ {
		miner := minerA
		if nonceIdx%2 == 1 {
			miner = minerB
		}
		wn := fmt.Sprintf("rho-%d", nonceIdx)
		sa, sb := tier0.deriveStartScalars(tp0.TierSeed, miner, wn)

		// Fast walk up to DirectReplayMaxSteps looking for 14-bit DP
		a := new(big.Int).Set(sa)
		b := new(big.Int).Set(sb)
		px, py := tier0.linearPoint(a, b)
		if px == nil {
			a.Add(a, big.NewInt(1))
			px, py = tier0.linearPoint(a, b)
		}
		x, y := new(big.Int).Set(px), new(big.Int).Set(py)
		var num, den, lam, nx, ny big.Int
		var foundStep uint64
		for step := uint64(1); step <= PoUWDirectReplayMaxSteps; step++ {
			j := rhoBranchIndex(x)
			br := &tier0.steps[j]
			if x.Cmp(br.rx) == 0 {
				tx, ty, ta, tb, _ := tier0.replayRhoSegment(a, b, 1)
				x, y, a, b = tx, ty, ta, tb
			} else {
				num.Sub(br.ry, y)
				if num.Sign() < 0 {
					num.Add(&num, tier0.p)
				}
				den.Sub(br.rx, x)
				if den.Sign() < 0 {
					den.Add(&den, tier0.p)
				}
				den.ModInverse(&den, tier0.p)
				lam.Mul(&num, &den)
				lam.Mod(&lam, tier0.p)
				nx.Mul(&lam, &lam)
				nx.Sub(&nx, x)
				nx.Sub(&nx, br.rx)
				nx.Mod(&nx, tier0.p)
				ny.Sub(x, &nx)
				ny.Mul(&lam, &ny)
				ny.Sub(&ny, y)
				ny.Mod(&ny, tier0.p)
				x.Set(&nx)
				y.Set(&ny)
				a.Add(a, br.u)
				if a.Cmp(tier0.n) >= 0 {
					a.Sub(a, tier0.n)
				}
				b.Add(b, br.v)
				if b.Cmp(tier0.n) >= 0 {
					b.Sub(b, tier0.n)
				}
			}
			if trailingZeroBitsBig(x, tier0.Bits) >= tier0.BaseDpBits {
				foundStep = step
				break
			}
		}
		if foundStep == 0 {
			continue
		}
		r, c, err := eng.VerifyAndSubmit(context.Background(), PoUWSubmitRequest{
			Miner:     miner,
			TierID:    tier0.ID,
			WalkNonce: wn,
			Steps:     foundStep,
			EndA:      fmtHexBig(a),
			EndB:      fmtHexBig(b),
			EndX:      fmtHexBig(x),
			EndY:      fmtHexBig(y),
		}, "127.0.0.1", false)
		if err != nil || c != 200 {
			t.Fatalf("submit #%d failed (%d): %v", nonceIdx, c, err)
		}
		if r.TierCracked {
			cracked = true
			if r.NextActiveTierID != "ecc-64" {
				t.Fatalf("expected advancement to ecc-64, got %s", r.NextActiveTierID)
			}
			privD, ok := parseHexOrDecBig(r.CrackedRecord.PrivateKeyHex)
			if !ok {
				t.Fatalf("invalid cracked key hex: %s", r.CrackedRecord.PrivateKeyHex)
			}
			gx, gy := tier0.scalarMul(privD, tier0.gx, tier0.gy)
			if gx.Cmp(tier0.qx) != 0 || gy.Cmp(tier0.qy) != 0 {
				t.Fatalf("recovered d*G != Q")
			}
			t.Logf("SOLVED %s in %d DPs (%d total steps): private key d = %s",
				tier0.Name, r.CrackedRecord.TotalVerifiedDPs, r.CrackedRecord.TotalSteps, r.CrackedRecord.PrivateKeyHex)
			break
		}
	}
	if !cracked {
		t.Fatalf("expected ECC-48 to collide within 6000 walks")
	}
}

func TestPoUWDirectKeyRecoveryCommitReveal(t *testing.T) {
	dir := t.TempDir()
	eng, err := newPoUWEngine(nil, dir)
	if err != nil {
		t.Fatalf("newPoUWEngine: %v", err)
	}

	// Replace tier 0 target Q with a known scalar d*G for deterministic Direct Key Recovery testing
	tier0 := eng.ladder[0]
	knownD := big.NewInt(0x1337c0de42)
	qx, qy := tier0.scalarMul(knownD, tier0.gx, tier0.gy)
	tier0.qx, tier0.qy = qx, qy
	tier0.QxHex, tier0.QyHex = fmtHexBig(qx), fmtHexBig(qy)

	prover := "0x3333333333333333333333333333333333333333"
	salt := "secret-salt-2026"
	dHex := fmtHexBig(knownD)

	// 1. Missing commitment must be rejected
	if _, code, err := eng.RevealDirectKey(context.Background(), PoUWRevealKeyRequest{
		TierID:        tier0.ID,
		Prover:        prover,
		PrivateKeyHex: dHex,
		Salt:          salt,
	}); err == nil || code != 400 {
		t.Fatalf("expected 400 for missing commitment, got code=%d err=%v", code, err)
	}

	// 2. Commit with default 10s delay -> immediate reveal must be rejected with 425
	commitHash := ComputeKeyCommitHash(tier0.ID, prover, dHex, salt)
	cRes, cCode, err := eng.CommitDirectKey(PoUWCommitKeyRequest{
		TierID:     tier0.ID,
		Prover:     prover,
		CommitHash: commitHash,
	})
	if err != nil || cCode != 200 || !cRes.OK {
		t.Fatalf("CommitDirectKey failed (code=%d): %v", cCode, err)
	}
	if _, code, err := eng.RevealDirectKey(context.Background(), PoUWRevealKeyRequest{
		TierID:        tier0.ID,
		Prover:        prover,
		PrivateKeyHex: dHex,
		Salt:          salt,
	}); err == nil || code != 425 {
		t.Fatalf("expected 425 during reveal delay window, got code=%d err=%v", code, err)
	}

	// 3. Test with 0s reveal delay in test mode
	eng.soloRevealDelay = 0
	// Reset existing commitment revealAfter for immediate test reveal
	eng.mu.Lock()
	for k, v := range eng.state.KeyCommits {
		v.RevealAfter = 0
		eng.state.KeyCommits[k] = v
	}
	eng.mu.Unlock()

	// 4. Wrong salt must be rejected
	if _, code, err := eng.RevealDirectKey(context.Background(), PoUWRevealKeyRequest{
		TierID:        tier0.ID,
		Prover:        prover,
		PrivateKeyHex: dHex,
		Salt:          "wrong-salt",
	}); err == nil || code != 400 {
		t.Fatalf("expected 400 for wrong salt, got code=%d err=%v", code, err)
	}

	// 5. Wrong private key d (even with a valid commitment) must be rejected
	wrongD := "0xdeadbeef"
	wrongHash := ComputeKeyCommitHash(tier0.ID, prover, wrongD, salt)
	if _, code, err := eng.CommitDirectKey(PoUWCommitKeyRequest{
		TierID:     tier0.ID,
		Prover:     prover,
		CommitHash: wrongHash,
	}); err != nil || code != 200 {
		t.Fatalf("CommitDirectKey(wrongD) failed: code=%d err=%v", code, err)
	}
	if _, code, err := eng.RevealDirectKey(context.Background(), PoUWRevealKeyRequest{
		TierID:        tier0.ID,
		Prover:        prover,
		PrivateKeyHex: wrongD,
		Salt:          salt,
	}); err == nil || code != 400 {
		t.Fatalf("expected 400 for wrong private key d*G != Q, got code=%d err=%v", code, err)
	}

	// 6. Simulate partial Pollard's Rho minting on tier0 (100 BPQ already minted), then valid Solo Kill sweeps remaining 6,300 BPQ
	eng.mu.Lock()
	tp0 := eng.ensureActiveTierProgressLocked()
	tp0.MintedWei = unit.ConvertIotxToRau(100).String()
	eng.mu.Unlock()

	rRes, rCode, err := eng.RevealDirectKey(context.Background(), PoUWRevealKeyRequest{
		TierID:        tier0.ID,
		Prover:        prover,
		PrivateKeyHex: dHex,
		Salt:          salt,
	})
	if err != nil || rCode != 200 || !rRes.OK {
		t.Fatalf("RevealDirectKey valid reveal failed (code=%d): %v", rCode, err)
	}
	if rRes.SolveMethod != "solo_kill" {
		t.Fatalf("expected solveMethod=solo_kill, got %s", rRes.SolveMethod)
	}
	if rRes.SweptBPQ != "6300" {
		t.Fatalf("expected remaining tier sweep = 6300 BPQ (6400 - 100), got %s", rRes.SweptBPQ)
	}
	if rRes.NextActiveTierID != "ecc-64" {
		t.Fatalf("expected advancement to ecc-64, got %s", rRes.NextActiveTierID)
	}
	if rRes.CrackedRecord == nil || rRes.CrackedRecord.SolveMethod != "solo_kill" || rRes.CrackedRecord.PrivateKeyHex != dHex {
		t.Fatalf("unexpected crackedRecord: %+v", rRes.CrackedRecord)
	}

	// Verify solver appears on leaderboard with TiersCracked == 1
	lb := eng.LeaderboardPayload(10)
	rows, _ := lb["leaderboard"].([]map[string]any)
	if len(rows) != 1 || rows[0]["address"] != prover {
		t.Fatalf("expected prover on leaderboard, got %+v", rows)
	}
	if rows[0]["tiersCracked"] != 1 {
		t.Fatalf("expected tiersCracked=1, got %v", rows[0]["tiersCracked"])
	}
}
