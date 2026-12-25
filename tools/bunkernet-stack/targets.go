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
	"log"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	bnaccount "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// targetTrophyMeta holds per-target trophy token, sponsor, grant, and red-team rung metadata.
type targetTrophyMeta struct {
	TrophyToken     string
	Sponsor         string
	OffchainGrant   string
	RedeemURL       string
	IsRedTeamTarget bool
	Rung            string
	RungOrder       int // sorting priority: 0..3 for red-team rungs, 10+ for hardened
}

const (
	defaultRedeemURL          = "https://bunkerpq.ai/#redeem"
	grantFlagshipOrReference  = "Sponsor Research Grant (Off-Chain Redeem — Zero-Value Hub Adjudication)"
	grantCanaryCalibration    = "Canary Calibration Grant (Off-Chain Redeem — Zero-Value Hub Adjudication)"
	sponsorFlagship           = "BunkerNet Flagship (IoTeX Research)"
	sponsorRedTeamCanary      = "Red-Team Canary Program"
	sponsorReferenceTrack     = "Reference PQ Track"
	sponsorCommunityTrack     = "Community Arena Track"
)

func subnetTrophyMeta(subnetID uint32) targetTrophyMeta {
	switch subnetID {
	case 0x9001:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-0",
			Sponsor:         sponsorFlagship,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       10,
		}
	case 0x9002:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-1",
			Sponsor:         sponsorReferenceTrack,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       11,
		}
	case 0x9003:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-2",
			Sponsor:         sponsorReferenceTrack,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       12,
		}
	case 0x9004:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-3",
			Sponsor:         sponsorRedTeamCanary,
			OffchainGrant:   grantCanaryCalibration,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: true,
			Rung:            "Rung 0 · CPU <10s",
			RungOrder:       0,
		}
	default:
		idx := 4
		if subnetID > 0x9004 {
			idx = int(subnetID - 0x9001)
		}
		return targetTrophyMeta{
			TrophyToken:     fmt.Sprintf("BPQ-%d", idx),
			Sponsor:         sponsorCommunityTrack,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       20 + idx,
		}
	}
}

func suiteTrophyMeta(schemeID uint16) targetTrophyMeta {
	switch schemeID {
	case 0x0012:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-10",
			Sponsor:         sponsorFlagship,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       15,
		}
	case 0x0002:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-11",
			Sponsor:         sponsorReferenceTrack,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       16,
		}
	case 0x8000:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-12",
			Sponsor:         sponsorReferenceTrack,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       17,
		}
	case 0x8001:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-13",
			Sponsor:         sponsorReferenceTrack,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       18,
		}
	case 0x8002:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-14",
			Sponsor:         sponsorReferenceTrack,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       19,
		}
	case 0x8003:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-15",
			Sponsor:         sponsorReferenceTrack,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       20,
		}
	case 0x8004:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-16",
			Sponsor:         sponsorRedTeamCanary,
			OffchainGrant:   grantCanaryCalibration,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: true,
			Rung:            "Rung 1 · CPU",
			RungOrder:       1,
		}
	case 0x8005:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-17",
			Sponsor:         sponsorRedTeamCanary,
			OffchainGrant:   grantCanaryCalibration,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: true,
			Rung:            "Rung 2 · Lattice LLL",
			RungOrder:       2,
		}
	case 0x8006:
		return targetTrophyMeta{
			TrophyToken:     "BPQ-18",
			Sponsor:         sponsorRedTeamCanary,
			OffchainGrant:   grantCanaryCalibration,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: true,
			Rung:            "Rung 3 · Nonce Bias",
			RungOrder:       3,
		}
	default:
		offset := 19
		if schemeID > 0x8006 {
			offset = 19 + int(schemeID-0x8007)
		}
		return targetTrophyMeta{
			TrophyToken:     fmt.Sprintf("BPQ-%d", offset),
			Sponsor:         sponsorCommunityTrack,
			OffchainGrant:   grantFlagshipOrReference,
			RedeemURL:       defaultRedeemURL,
			IsRedTeamTarget: false,
			Rung:            "Hardened",
			RungOrder:       30 + offset,
		}
	}
}

type measuredCipherEntry struct {
	SchemeID         uint16
	Code             []byte
	VerifierBinBytes int
	MeasuredGas      uint64
	SamplePKHex      string
	SampleDigestHex  string
	SampleSigHex     string
}

// cipherBenchCache holds real startup-measured RV64IM verification gas and embedded verifier binaries
// for every account cipher scheme. Measurements use a public benchmark seed (never actor/vault keys).
type cipherBenchCache struct {
	byScheme map[uint16]measuredCipherEntry

	vaultMu      sync.Mutex
	vaultSamples map[uint16]map[string]any
}

func newCipherBenchCache() *cipherBenchCache {
	c := &cipherBenchCache{
		byScheme:     make(map[uint16]measuredCipherEntry, 10),
		vaultSamples: make(map[uint16]map[string]any),
	}
	t0 := time.Now()
	testDigest := sha256.Sum256([]byte("bunkernet-v2-rv64im-benchmark-digest"))

	// Native precompile ciphers (0x64000B)
	c.byScheme[bunkernet.SchemeSLHDSA192s] = measuredCipherEntry{
		SchemeID:         bunkernet.SchemeSLHDSA192s,
		VerifierBinBytes: 0,
		MeasuredGas:      bunkernet.NativeGasSLHDSA192s,
	}
	c.byScheme[0x0002] = measuredCipherEntry{
		SchemeID:         0x0002,
		VerifierBinBytes: 0,
		MeasuredGas:      150_000,
	}

	// 0x8000: ABC-WOTS-w16 (embedded RV64IM verifier)
	abcCode := bnaccount.ABCTemplateBytecode()
	abcSeed := []byte("bunkernet-v2-public-bench-0x8000")
	abcPK := bnaccount.ABCPublicKey(abcSeed)
	abcSig := bnaccount.ABCSign(abcSeed, testDigest)
	var abcGas uint64
	if frame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, abcPK, testDigest[:], abcSig); err == nil {
		res := rv64im.Execute(abcCode, frame, 15_000_000)
		if res.Success && res.Valid {
			abcGas = res.GasUsed
		}
	}
	c.byScheme[0x8000] = measuredCipherEntry{
		SchemeID:         0x8000,
		Code:             abcCode,
		VerifierBinBytes: len(abcCode),
		MeasuredGas:      abcGas,
		SamplePKHex:      "0x" + hex.EncodeToString(abcPK),
		SampleDigestHex:  "0x" + hex.EncodeToString(testDigest[:]),
		SampleSigHex:     "0x" + hex.EncodeToString(abcSig),
	}

	// 0x8001..0x8006: Day-1 Arsenal RV64IM verifiers
	if day1, err := arsenal.Day1Arsenal(); err == nil {
		sid := uint16(0x8001)
		for _, desc := range day1 {
			benchSeed := []byte("bunkernet-v2-public-bench:" + string(desc.ID))
			var gas uint64
			var pkHex, sigHex string
			if pk, sig, err := desc.Sign(benchSeed, testDigest); err == nil {
				pkHex = "0x" + hex.EncodeToString(pk)
				sigHex = "0x" + hex.EncodeToString(sig)
				if frame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, testDigest[:], sig); err == nil {
					res := rv64im.Execute(desc.Code, frame, desc.MaxVerifyGas)
					if res.Success && res.Valid {
						gas = res.GasUsed
					}
				}
			}
			c.byScheme[sid] = measuredCipherEntry{
				SchemeID:         sid,
				Code:             desc.Code,
				VerifierBinBytes: len(desc.Code),
				MeasuredGas:      gas,
				SamplePKHex:      pkHex,
				SampleDigestHex:  "0x" + hex.EncodeToString(testDigest[:]),
				SampleSigHex:     sigHex,
			}
			sid++
		}
	} else {
		log.Printf("[bench] warn: Day1Arsenal load failed: %v", err)
	}

	log.Printf("[bench] measured %d account ciphers in %s (0x8000=%d, 0x8001=%d, 0x8002=%d, 0x8003=%d, 0x8004=%d, 0x8005=%d, 0x8006=%d gas)",
		len(c.byScheme), time.Since(t0).Round(time.Millisecond),
		c.byScheme[0x8000].MeasuredGas, c.byScheme[0x8001].MeasuredGas, c.byScheme[0x8002].MeasuredGas,
		c.byScheme[0x8003].MeasuredGas, c.byScheme[0x8004].MeasuredGas, c.byScheme[0x8005].MeasuredGas,
		c.byScheme[0x8006].MeasuredGas)
	return c
}

var subnetBlkRe = regexp.MustCompile(`subnet blk #(\d+)`)

// parseSubnetBlkFromActivity extracts the latest verified subnet block number recorded
// in RecentActivity for a subnet (used as a fallback on hot binary upgrade before the
// next relayer tick persists VerifiedBlockHeight into state.json).
func parseSubnetBlkFromActivity(items []ActivityItem, subnetID string) uint64 {
	var best uint64
	for _, it := range items {
		if !strings.EqualFold(it.SubnetID, subnetID) || it.Kind != "checkpointVerified" {
			continue
		}
		if m := subnetBlkRe.FindStringSubmatch(it.Summary); len(m) == 2 {
			if n, err := strconv.ParseUint(m[1], 10, 64); err == nil && n > best {
				best = n
			}
		}
	}
	return best
}

func (a *apiServer) publicBaseURL(r *http.Request) string {
	if base := strings.TrimRight(a.stack.cfg.PublicBaseURL, "/"); base != "" {
		return base
	}
	scheme := "https"
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		scheme = proto
	} else if r.TLS == nil && (strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost")) {
		scheme = "http"
	}
	if r.Host != "" {
		return scheme + "://" + r.Host
	}
	return "https://bunkerpq.ai"
}

// fetchVaultSelfTests reads public on-chain self-test vectors (anchorBlock, anchorBlockHash,
// digestA, sigA, digestB, sigB) from the public createSignatureVault transaction on Hub.
// No private key or seed is ever accessed; this decodes public chain calldata only.
func (a *apiServer) fetchVaultSelfTests(ctx context.Context, sid uint16, vaultTxHash string) map[string]any {
	if vaultTxHash == "" {
		return nil
	}
	a.stack.cipherBench.vaultMu.Lock()
	if cached, ok := a.stack.cipherBench.vaultSamples[sid]; ok {
		a.stack.cipherBench.vaultMu.Unlock()
		return cached
	}
	a.stack.cipherBench.vaultMu.Unlock()

	tx, _, err := a.stack.hub.client.Eth.TransactionByHash(ctx, common.HexToHash(vaultTxHash))
	if err != nil || tx == nil || len(tx.Data()) < 4 {
		return nil
	}
	method, ok := bunkernet.VaultABI.Methods["createSignatureVault"]
	if !ok {
		return nil
	}
	vals, err := method.Inputs.Unpack(tx.Data()[4:])
	if err != nil || len(vals) < 8 {
		return nil
	}
	pk, _ := vals[2].([]byte)
	anchor, _ := vals[5].(uint64)
	sigA, _ := vals[6].([]byte)
	sigB, _ := vals[7].([]byte)

	anchorHash, err := fetchRawBlockHash(ctx, a.stack.hub.client, anchor)
	if err != nil {
		return nil
	}
	da, db := bunkernet.SelfTestDigests(bunkernet.BunkerNetEVMChainID, sid, anchorHash, pk)

	sample := map[string]any{
		"source":          "on-chain createSignatureVault public self-test vectors",
		"vaultTxHash":     vaultTxHash,
		"anchorBlock":     anchor,
		"anchorBlockHash": anchorHash.Hex(),
		"challengePubKey": "0x" + hex.EncodeToString(pk),
		"digestA":         "0x" + hex.EncodeToString(da[:]),
		"sigA":            "0x" + hex.EncodeToString(sigA),
		"digestB":         "0x" + hex.EncodeToString(db[:]),
		"sigB":            "0x" + hex.EncodeToString(sigB),
	}

	a.stack.cipherBench.vaultMu.Lock()
	a.stack.cipherBench.vaultSamples[sid] = sample
	a.stack.cipherBench.vaultMu.Unlock()
	return sample
}

func normalizeTargetID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "0x")
	if len(s) == 0 || len(s) > 8 {
		return ""
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("0x%04x", v)
}

type targetSummaryItem struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Family           string `json:"family"`
	TargetKind       string `json:"targetKind"`
	TrophyToken      string `json:"trophyToken"`
	Rung             string `json:"rung"`
	IsRedTeamTarget  bool   `json:"isRedTeamTarget"`
	Status           string `json:"status"`
	SurvivedBlocks   uint64 `json:"survivedBlocks"`
	BundleURL        string `json:"bundleUrl"`
	VerifierBinURL   string `json:"verifierBinUrl,omitempty"`
	AttackScriptURL  string `json:"attackScriptUrl,omitempty"`
	BountyBpq        uint64 `json:"bountyBpq"`
	MeasuredGas      uint64 `json:"measuredGas"`
	MaxVerifyGas     uint64 `json:"maxVerifyGas"`
	VerifierBinBytes int    `json:"verifierBinBytes"`
	Sponsor          string `json:"sponsor"`
	OffchainGrant    string `json:"offchainGrant"`
	RedeemURL        string `json:"redeemUrl"`

	sortOrder int
}

// GET /api/targets
func (a *apiServer) handleTargets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use GET"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	ns, err := a.collectNetworkSnapshot(ctx, r)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	base := a.publicBaseURL(r)

	items := make([]targetSummaryItem, 0, len(ns.Subnets)+len(ns.Suites))
	for _, sub := range ns.Subnets {
		tm := subnetTrophyMeta(sub.SubnetID)
		it := targetSummaryItem{
			ID:               sub.ID,
			Name:             sub.Name,
			Family:           sub.AlgFamily,
			TargetKind:       "consensus",
			TrophyToken:      sub.TrophyToken,
			Rung:             sub.Rung,
			IsRedTeamTarget:  sub.IsRedTeamTarget,
			Status:           sub.Status,
			SurvivedBlocks:   sub.SurvivedBlocks,
			BundleURL:        fmt.Sprintf("%s/api/targets/%s/bundle.json", base, sub.ID),
			VerifierBinURL:   fmt.Sprintf("%s/api/targets/%s/verifier.bin", base, sub.ID),
			BountyBpq:        sub.BountyBpq,
			MeasuredGas:      sub.MeasuredGas,
			MaxVerifyGas:     sub.MaxVerifyGas,
			VerifierBinBytes: sub.VerifierBinBytes,
			Sponsor:          sub.Sponsor,
			OffchainGrant:    sub.OffchainGrant,
			RedeemURL:        sub.RedeemURL,
			sortOrder:        tm.RungOrder,
		}
		if sub.SubnetID == 0x9004 {
			it.AttackScriptURL = fmt.Sprintf("%s/api/targets/0x9004/attack.py", base)
		}
		items = append(items, it)
	}
	for _, s := range ns.Suites {
		tm := suiteTrophyMeta(s.SchemeID)
		binURL := ""
		if s.VerifierBinBytes > 0 {
			binURL = fmt.Sprintf("%s/api/targets/%s/verifier.bin", base, s.ID)
		}
		items = append(items, targetSummaryItem{
			ID:               s.ID,
			Name:             s.Name,
			Family:           s.Family,
			TargetKind:       "cipher",
			TrophyToken:      s.TrophyToken,
			Rung:             s.Rung,
			IsRedTeamTarget:  s.IsRedTeamTarget,
			Status:           s.Status,
			SurvivedBlocks:   s.SurvivedBlocks,
			BundleURL:        fmt.Sprintf("%s/api/targets/%s/bundle.json", base, s.ID),
			VerifierBinURL:   binURL,
			BountyBpq:        s.BountyBpq,
			MeasuredGas:      s.MeasuredGas,
			MaxVerifyGas:     s.MaxVerifyGas,
			VerifierBinBytes: s.VerifierBinBytes,
			Sponsor:          s.Sponsor,
			OffchainGrant:    s.OffchainGrant,
			RedeemURL:        s.RedeemURL,
			sortOrder:        tm.RungOrder,
		})
	}

	sort.SliceStable(items, func(i, j int) bool {
		iOpenRed := items[i].IsRedTeamTarget && items[i].Status == "Active"
		jOpenRed := items[j].IsRedTeamTarget && items[j].Status == "Active"
		if iOpenRed != jOpenRed {
			return iOpenRed
		}
		if items[i].sortOrder != items[j].sortOrder {
			return items[i].sortOrder < items[j].sortOrder
		}
		return items[i].ID < items[j].ID
	})

	writeJSON(w, http.StatusOK, items)
}

// /api/targets/{id}/{bundle.json|verifier.bin|attack.py}
func (a *apiServer) handleTargetSubroute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use GET"})
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/targets/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) != 2 {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":    false,
			"error": "expected /api/targets/{id}/bundle.json, /api/targets/{id}/verifier.bin, or /api/targets/0x9004/attack.py",
		})
		return
	}
	id := normalizeTargetID(parts[0])
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid target id"})
		return
	}
	action := strings.ToLower(parts[1])
	switch action {
	case "bundle.json":
		a.handleTargetBundle(w, r, id)
	case "verifier.bin":
		a.handleTargetVerifierBin(w, r, id)
	case "attack.py":
		if id != "0x9004" {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"ok":    false,
				"error": fmt.Sprintf("attack.py reference solver is published for 0x9004; fetch /api/targets/%s/bundle.json for full specs and AI agent prompt", id),
			})
			return
		}
		a.handleCanary0x9004AttackPy(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "unknown target artifact (use bundle.json, verifier.bin, or attack.py)"})
	}
}

func (a *apiServer) resolveVerifierBinary(ctx context.Context, id string) ([]byte, string, error) {
	val, err := strconv.ParseUint(strings.TrimPrefix(id, "0x"), 16, 32)
	if err != nil {
		return nil, "", fmt.Errorf("invalid target id")
	}
	// Consensus subnets (0x9001+)
	switch uint32(val) {
	case 0x9001:
		b := a.stack.cmqPlugin.Info().VerifyQCBin
		return b, fmt.Sprintf("verifier-%s.bin", id), nil
	case 0x9002:
		b := a.stack.alicePlugin.Info().VerifyQCBin
		return b, fmt.Sprintf("verifier-%s.bin", id), nil
	case 0x9003:
		b := a.stack.bobPlugin.Info().VerifyQCBin
		return b, fmt.Sprintf("verifier-%s.bin", id), nil
	case 0x9004:
		b := a.stack.canaryPlugin.Info().VerifyQCBin
		return b, fmt.Sprintf("verifier-%s.bin", id), nil
	}

	// Account ciphers
	if val <= 0xffff {
		sid := uint16(val)
		if sid == bunkernet.SchemeSLHDSA192s || sid == 0x0002 {
			return nil, "", fmt.Errorf("target %s uses native Hub precompile 0x64000B (no RV64IM binary)", id)
		}
		if entry, ok := a.stack.cipherBench.byScheme[sid]; ok && len(entry.Code) > 0 {
			return entry.Code, fmt.Sprintf("verifier-%s.bin", id), nil
		}
		// Dynamic fallback for community schemes registered after bootstrap: query 0x670001 getModuleCode(sid)
		if call, err := bunkernet.PackRegistryCall("getModuleCode", sid); err == nil {
			if out, err := a.stack.hub.client.CallContract(ctx, bunkernet.AddrCipherRegistry, call); err == nil && len(out) > 0 {
				if vals, err := bunkernet.RegistryABI.Unpack("getModuleCode", out); err == nil && len(vals) > 0 {
					if code, ok := vals[0].([]byte); ok && len(code) > 0 {
						return code, fmt.Sprintf("verifier-%s.bin", id), nil
					}
				}
			}
		}
	}
	return nil, "", fmt.Errorf("verifier binary not found for target %s", id)
}

// GET /api/targets/{id}/verifier.bin
func (a *apiServer) handleTargetVerifierBin(w http.ResponseWriter, r *http.Request, id string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	code, filename, err := a.resolveVerifierBinary(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Content-Length", strconv.Itoa(len(code)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(code)
}

// GET /api/targets/{id}/bundle.json
func (a *apiServer) handleTargetBundle(w http.ResponseWriter, r *http.Request, id string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	ns, err := a.collectNetworkSnapshot(ctx, r)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	base := a.publicBaseURL(r)
	rpcURL := base + "/rpc"

	// Check consensus targets first
	for _, sub := range ns.Subnets {
		if strings.EqualFold(sub.ID, id) {
			bundle := a.buildConsensusBundle(base, rpcURL, ns, sub)
			writeJSON(w, http.StatusOK, bundle)
			return
		}
	}

	// Check account cipher targets
	for _, s := range ns.Suites {
		if strings.EqualFold(s.ID, id) {
			bundle := a.buildCipherBundle(ctx, base, rpcURL, ns, s)
			writeJSON(w, http.StatusOK, bundle)
			return
		}
	}

	writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": fmt.Sprintf("target %s not found", id)})
}

func (a *apiServer) buildConsensusBundle(base, rpcURL string, ns *networkSnapshot, sub liveSubnetPayload) map[string]any {
	regAddr := ns.Contracts.LightClientRegistry
	conflictHeight := sub.FinalizedHeight + 1
	if sub.SubnetID == 0x9002 {
		conflictHeight = sub.CheckpointSeq + 1
	}
	if conflictHeight < 2 {
		conflictHeight = 2
	}

	params := consensusCryptoParams(sub)
	verifierBinURL := fmt.Sprintf("%s/api/targets/%s/verifier.bin", base, sub.ID)

	witnessSpec := map[string]any{
		"sandboxPrecompile": bunkernet.AddrSandbox.Hex(),
		"frameLayout": []string{
			"[0..32)    committeeRoot (bytes32)",
			"[32..36)   subnetId      (uint32 big-endian)",
			"[36..44)   height        (uint64 big-endian, must be > 0)",
			"[44..52)   round         (uint64 big-endian)",
			"[52..84)   blockHash     (bytes32)",
			"[84..116)  outboxRoot    (bytes32)",
			"[116..124) bitmap        (uint64 big-endian, popcount >= thresholdNum)",
			"[124..128) qcLen         (uint32 big-endian)",
			"[128..)    qcBytes       (raw consensus QC bytes)",
		},
		"voteDigestFormula":    `SHA256("BunkerNet-QC-v1" || frame[0..124])`,
		"conflictRequirement":  "Two valid QCs (qcA, qcB) at the SAME height > 0 where (blockHashA != blockHashB || outboxRootA != outboxRootB) and popcount(bitmapA), popcount(bitmapB) >= thresholdNum.",
		"commitHashFormula":    `keccak256(abi.encode("IOTEX_BUNKERNET_FRAUD_COMMIT_V1", subnetId, prover, height, roundA, blockHashA, outboxRootA, bitmapA, keccak256(qcA), roundB, blockHashB, outboxRootB, bitmapB, keccak256(qcB), salt))`,
		"commitMinDelayBlocks": 2,
		"commitExpiryBlocks":   128,
		"noteOn1TxSubmit":      "submitFraudProof(...) quarantines immediately in 1 tx but burns the on-chain bounty to 0xdead to prevent MEV front-running. Use commitFraudProof + revealFraudProof to claim the bounty & trophy.",
	}

	submitSteps := []map[string]any{
		{
			"step":        1,
			"title":       "Compute front-run-proof commitHash (view call)",
			"description": "Bind your prover address, conflicting headers, keccak256(qcA), keccak256(qcB), and a random 32-byte salt.",
			"command": fmt.Sprintf(
				`COMMIT_HASH=$(cast call %s "fraudProofCommitHash(uint32,address,uint64,uint64,bytes32,bytes32,uint64,bytes32,uint64,bytes32,bytes32,uint64,bytes32,bytes32)(bytes32)" %s "$PROVER_ADDR" %d 0 "$BLOCK_HASH_A" 0x0000000000000000000000000000000000000000000000000000000000000000 7 "$(cast keccak "$QC_A")" 0 "$BLOCK_HASH_B" 0x0000000000000000000000000000000000000000000000000000000000000000 7 "$(cast keccak "$QC_B")" "$SALT" --rpc-url %s)`,
				regAddr, sub.ID, conflictHeight, rpcURL,
			),
		},
		{
			"step":        2,
			"title":       "Commit fraud proof hash on BunkerNet Hub",
			"description": "Locks your claim on-chain before revealing the forged QCs.",
			"command": fmt.Sprintf(
				`cast send %s "commitFraudProof(uint32,bytes32)" %s "$COMMIT_HASH" --rpc-url %s --private-key "$PRIVATE_KEY"`,
				regAddr, sub.ID, rpcURL,
			),
		},
		{
			"step":        3,
			"title":       "Wait >= 2 Hub blocks (~5 seconds) and reveal fraud proof to claim bounty",
			"description": "Verifies both conflicting QCs inside RV64IM sandbox 0x67000C, quarantines the chain, and pays the bounty to msg.sender.",
			"command": fmt.Sprintf(
				`cast send %s "revealFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes,bytes32)" %s %d 0 "$BLOCK_HASH_A" 0x0000000000000000000000000000000000000000000000000000000000000000 7 "$QC_A" 0 "$BLOCK_HASH_B" 0x0000000000000000000000000000000000000000000000000000000000000000 7 "$QC_B" "$SALT" --rpc-url %s --private-key "$PRIVATE_KEY"`,
				regAddr, sub.ID, conflictHeight, rpcURL,
			),
		},
		{
			"step":        4,
			"title":       "Alternative: 1-tx emergency quarantine (burns bounty to 0xdead)",
			"description": "Use only for immediate circuit-breaker quarantine without claiming the on-chain bounty.",
			"command": fmt.Sprintf(
				`cast send %s "submitFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes)" %s %d 0 "$BLOCK_HASH_A" 0x0000000000000000000000000000000000000000000000000000000000000000 7 "$QC_A" 0 "$BLOCK_HASH_B" 0x0000000000000000000000000000000000000000000000000000000000000000 7 "$QC_B" --rpc-url %s --private-key "$PRIVATE_KEY"`,
				regAddr, sub.ID, conflictHeight, rpcURL,
			),
		},
	}

	sampleData := map[string]any{
		"committeeRoot":           sub.CommitteeRoot,
		"subnetId":                sub.ID,
		"finalizedHeight":         sub.FinalizedHeight,
		"liveHeight":              sub.LiveHeight,
		"checkpointSeq":           sub.CheckpointSeq,
		"suggestedConflictHeight": conflictHeight,
		"bitmap":                  "0x7",
		"round":                   0,
		"outboxRoot":              "0x0000000000000000000000000000000000000000000000000000000000000000",
		"latestCheckpointTxHash":  sub.LatestCheckpointTxHash,
		"lastQCBytes":             sub.QCBytes,
		"lastVerifyGas":           sub.LastVerifyGas,
	}

	aiPrompt := buildConsensusAIPrompt(base, rpcURL, regAddr, sub, conflictHeight)

	bundle := map[string]any{
		"ok":                  true,
		"id":                  sub.ID,
		"name":                sub.Name,
		"family":              sub.AlgFamily,
		"targetKind":          "consensus",
		"trophyToken":         sub.TrophyToken,
		"rung":                sub.Rung,
		"isRedTeamTarget":     sub.IsRedTeamTarget,
		"status":              sub.Status,
		"survivedBlocks":      sub.SurvivedBlocks,
		"bountyBpq":           sub.BountyBpq,
		"sponsor":             sub.Sponsor,
		"offchainGrant":       sub.OffchainGrant,
		"redeemUrl":           sub.RedeemURL,
		"chainId":             4691,
		"rpcUrl":              rpcURL,
		"contractAddress":     regAddr,
		"contracts": map[string]string{
			"lightClientRegistry": regAddr,
			"subnetEscrowRouter":  ns.Contracts.SubnetEscrowRouter,
			"sandbox":             bunkernet.AddrSandbox.Hex(),
		},
		"verifierCodeHash":    sub.VerifierCodeHash,
		"verifierBinBytes":    sub.VerifierBinBytes,
		"verifierBinUrl":      verifierBinURL,
		"measuredGas":         sub.MeasuredGas,
		"maxVerifyGas":        sub.MaxVerifyGas,
		"committeeRoot":       sub.CommitteeRoot,
		"parameters":          params,
		"sampleData":          sampleData,
		"witnessEncodingSpec": witnessSpec,
		"submitSteps":         submitSteps,
		"aiAgentPrompt":       aiPrompt,
	}
	if sub.SubnetID == 0x9004 {
		bundle["attackScriptUrl"] = fmt.Sprintf("%s/api/targets/0x9004/attack.py", base)
	}
	return bundle
}

func (a *apiServer) buildCipherBundle(ctx context.Context, base, rpcURL string, ns *networkSnapshot, s liveSuitePayload) map[string]any {
	var vault *liveVaultPayload
	for i := range ns.Vaults {
		if ns.Vaults[i].SchemeID == s.SchemeID {
			v := ns.Vaults[i]
			vault = &v
			break
		}
	}

	challengePK := ""
	var vaultID uint64
	if vault != nil {
		challengePK = vault.ChallengePubKey
		vaultID = vault.VaultID
	}

	verifierBinURL := ""
	if s.VerifierBinBytes > 0 {
		verifierBinURL = fmt.Sprintf("%s/api/targets/%s/verifier.bin", base, s.ID)
	}

	// Pull real on-chain public self-test vectors if a BountyVault exists, else public bench vector.
	var sampleData map[string]any
	if txHash := ns.BootstrapTxs[fmt.Sprintf("vault_%s", s.ID)]; txHash != "" {
		sampleData = a.fetchVaultSelfTests(ctx, s.SchemeID, txHash)
	}
	if sampleData == nil {
		if entry, ok := a.stack.cipherBench.byScheme[s.SchemeID]; ok && entry.SamplePKHex != "" {
			sampleData = map[string]any{
				"source":       "deterministic benchmark vector (scheme has no active BountyVault)",
				"testPubKey":   entry.SamplePKHex,
				"testDigest":   entry.SampleDigestHex,
				"testSig":      entry.SampleSigHex,
				"measuredGas":  entry.MeasuredGas,
			}
		} else {
			sampleData = map[string]any{
				"source":      "native precompile 0x64000B",
				"measuredGas": s.MeasuredGas,
			}
		}
	}

	params := cipherCryptoParams(s)

	witnessSpec := map[string]any{
		"bountyVaultPrecompile":    bunkernet.AddrBountyVault.Hex(),
		"cipherRegistryPrecompile": bunkernet.AddrCipherRegistry.Hex(),
		"sandboxPrecompile":        bunkernet.AddrSandbox.Hex(),
		"pqVerifierPrecompile":     bunkernet.AddrPQVerifier.Hex(),
		"challengeMode":            "SigEUFCMA (mode = 1)",
		"targetDigestFormula":      `keccak256("IoTeX-BunkerNet-EUFCMA-v3" || uint64_be(4691) || address(0x670002) || uint16_be(schemeId) || uint8(1) || uint64_be(vaultId) || address(attacker))`,
		"commitHashFormula":        `keccak256("IoTeX-BunkerNet-Commit-v3" || uint64_be(4691) || address(0x670002) || uint16_be(schemeId) || uint8(1) || uint64_be(vaultId) || address(attacker) || bytes32(salt) || keccak256(forgedSig))`,
		"claimBondBpq":             100,
		"minRevealBlocks":          bunkernet.MinRevealBlocks,
		"maxRevealBlocks":          bunkernet.MaxRevealBlocks,
		"rv64imVerifyFrameLayout": []string{
			"[0..8)   selector = 1 (uint64 little-endian, SelectorVerify)",
			"[8..12)  pkLen        (uint32 little-endian)",
			"[12..16) msgLen = 32  (uint32 little-endian)",
			"[16..20) sigLen       (uint32 little-endian)",
			"[20..32) reserved     (12 zero bytes)",
			"[32..)   pk || msg32 || sig",
		},
		"proofBytes": "Raw forged signature bytes matching the verifier's exact sigMaxBytes layout for TargetDigest(4691, vault, attacker).",
	}

	submitSteps := []map[string]any{}
	if vaultID > 0 {
		submitSteps = []map[string]any{
			{
				"step":        1,
				"title":       "Compute attacker-bound targetDigest and forge signature locally",
				"description": fmt.Sprintf("Compute TargetDigest(chainId=4691, vaultId=%d, schemeId=%s, mode=1, caller=$ATTACKER_ADDR) and forge a valid %d-byte signature for challengePubKey.", vaultID, s.ID, s.SigMaxBytes),
				"command": fmt.Sprintf(
					`# Verify your forged signature offline or via 0x64000B PQVerifier before committing!`,
				),
			},
			{
				"step":        2,
				"title":       "Commit break hash with 100 BPQ anti-MEV bond (returns commitId)",
				"description": "Submits commitBreak(vaultId, commitHash) to BountyVault 0x670002. Bond is refunded on valid reveal.",
				"command": fmt.Sprintf(
					`cast send %s "commitBreak(uint64,bytes32)(uint64)" %d "$COMMIT_HASH" --value 100ether --rpc-url %s --private-key "$PRIVATE_KEY"`,
					bunkernet.AddrBountyVault.Hex(), vaultID, rpcURL,
				),
			},
			{
				"step":        3,
				"title":       fmt.Sprintf("Wait >= %d Hub blocks (~60s) and reveal forged signature", bunkernet.MinRevealBlocks),
				"description": "Calls revealBreak(vaultId, commitId, salt, forgedSig). Verifies forgedSig in RV64IM 0x67000C, marks vault Broken, and credits the bounty to msg.sender.",
				"command": fmt.Sprintf(
					`cast send %s "revealBreak(uint64,uint64,bytes32,bytes)" %d "$COMMIT_ID" "$SALT" "$FORGED_SIG" --gas-limit 15000000 --rpc-url %s --private-key "$PRIVATE_KEY"`,
					bunkernet.AddrBountyVault.Hex(), vaultID, rpcURL,
				),
			},
			{
				"step":        4,
				"title":       "Alternative: submitAttackTicket (1-tx break attempt, 10 BPQ ticket fee)",
				"description": "Direct 1-tx submission (subject to mempool visibility; commitBreak + revealBreak is recommended for high-value bounties).",
				"command": fmt.Sprintf(
					`cast send %s "submitAttackTicket(uint64,bytes)(bool)" %d "$FORGED_SIG" --value 10ether --gas-limit 15000000 --rpc-url %s --private-key "$PRIVATE_KEY"`,
					bunkernet.AddrBountyVault.Hex(), vaultID, rpcURL,
				),
			},
		}
	} else {
		submitSteps = []map[string]any{
			{
				"step":        1,
				"title":       "Test verification against 0x64000B PQVerifier precompile",
				"description": "This scheme is currently active without an open BountyVault; you can inspect its bytecode and benchmark verification directly via 0x64000B or open a new vault via 0x670002.",
				"command": fmt.Sprintf(
					`cast call %s "getScheme(uint16)" %s --rpc-url %s`,
					bunkernet.AddrCipherRegistry.Hex(), s.ID, rpcURL,
				),
			},
		}
	}

	aiPrompt := buildCipherAIPrompt(base, rpcURL, s, vaultID, challengePK)

	bundle := map[string]any{
		"ok":               true,
		"id":               s.ID,
		"name":             s.Name,
		"family":           s.Family,
		"targetKind":       "cipher",
		"trophyToken":      s.TrophyToken,
		"rung":             s.Rung,
		"isRedTeamTarget":  s.IsRedTeamTarget,
		"status":           s.Status,
		"survivedBlocks":   s.SurvivedBlocks,
		"bountyBpq":        s.BountyBpq,
		"sponsor":          s.Sponsor,
		"offchainGrant":    s.OffchainGrant,
		"redeemUrl":        s.RedeemURL,
		"chainId":          4691,
		"rpcUrl":           rpcURL,
		"contractAddress":  bunkernet.AddrBountyVault.Hex(),
		"contracts": map[string]string{
			"bountyVault":    bunkernet.AddrBountyVault.Hex(),
			"cipherRegistry": bunkernet.AddrCipherRegistry.Hex(),
			"sandbox":        bunkernet.AddrSandbox.Hex(),
			"pqVerifier":     bunkernet.AddrPQVerifier.Hex(),
		},
		"vaultId":             vaultID,
		"verifierCodeHash":    s.CodeHash,
		"verifierBinBytes":    s.VerifierBinBytes,
		"verifierBinUrl":      verifierBinURL,
		"measuredGas":         s.MeasuredGas,
		"maxVerifyGas":        s.MaxVerifyGas,
		"challengePubKey":     challengePK,
		"parameters":          params,
		"sampleData":          sampleData,
		"witnessEncodingSpec": witnessSpec,
		"submitSteps":         submitSteps,
		"aiAgentPrompt":       aiPrompt,
	}
	return bundle
}

func consensusCryptoParams(sub liveSubnetPayload) map[string]any {
	base := map[string]any{
		"quorum":        sub.Quorum,
		"thresholdNum":  sub.ThresholdNum,
		"thresholdDen":  sub.ThresholdDen,
		"targetBlockMs": sub.TargetBlockMs,
		"qcBytes":       sub.QCBytes,
		"maxVerifyGas":  sub.MaxVerifyGas,
		"measuredGas":   sub.MeasuredGas,
		"binBytes":      sub.VerifierBinBytes,
	}
	switch sub.SubnetID {
	case 0x9004:
		base["primitive"] = "16-bit truncated SHA-256 QC tag (intentionally vulnerable red-team calibration target)"
		base["qcLen"] = 32
		base["verificationEquation"] = `SHA256("Canary-Weak-QC-v1" || voteDigest || nonce)[0..2] == committeeRoot[0..2]`
		base["voteDigest"] = `SHA256("BunkerNet-QC-v1" || frame[0..124])`
		base["expectedWork"] = "~65,536 SHA-256 evaluations per forged header (<0.2s on single CPU core)"
		base["attackVector"] = "Brute-force two 32-byte nonces (qcA, qcB) for two conflicting blockHashes at the same height > 0; zero validator keys needed."
	case 0x9001:
		base["primitive"] = "Unbalanced multi-key Multivariate Quadratic (MQ) quorum signature over GF(256)"
		base["field"] = "GF(256)"
		base["securityTarget"] = "Hardened PQ consensus reference (no known classical or quantum sub-exponential break)"
	case 0x9002:
		base["primitive"] = "Stateful Hash-Based XMSS-w16 Merkle Quorum (SHA-256)"
		base["wotsChains"] = 67
		base["winternitzW"] = 16
		base["xmssHeight"] = aliceXMSSHeight
		base["maxLeaves"] = 1 << aliceXMSSHeight
		base["securityTarget"] = "Conservative hash-based PQ security bound to SHA-256 second-preimage resistance"
	case 0x9003:
		base["primitive"] = "Stateful Hash-Based XMSS-w16 Merkle Quorum (SHA-256)"
		base["wotsChains"] = 67
		base["winternitzW"] = 16
		base["xmssHeight"] = bobXMSSHeight
		base["maxLeaves"] = 1 << bobXMSSHeight
		base["securityTarget"] = "Conservative hash-based PQ security bound to SHA-256 second-preimage resistance"
	}
	return base
}

func cipherCryptoParams(s liveSuitePayload) map[string]any {
	base := map[string]any{
		"pubKeyBytes":  s.PubKeyMaxBytes,
		"sigBytes":     s.SigMaxBytes,
		"maxVerifyGas": s.MaxVerifyGas,
		"measuredGas":  s.MeasuredGas,
		"binBytes":     s.VerifierBinBytes,
		"metadataURI":  s.MetadataURI,
	}
	switch s.SchemeID {
	case 0x8004:
		base["primitive"] = "Truncated 20-bit SHA-256 MAC WOTS-w16 (Canary Rung 1)"
		base["macDomain"] = "IoTeX-Rung1-MAC-v1"
		base["macBits"] = 20
		base["wotsChains"] = 8
		base["sigLayout"] = "salt(32B) || chain[0..8](8 * 32B = 256B)"
		base["macFormula"] = `SHA256("IoTeX-Rung1-MAC-v1" || pk(32B) || digest(32B) || salt(32B)) -> top 20 bits (mac[0], mac[1], mac[2] >> 4)`
		base["attackVector"] = "Given an honest public self-test signature (digestA, sigA), search ~2^20 salts on targetDigest until the 20-bit MAC matches sigA's MAC, then reuse sigA[32..288] verbatim (<1s CPU)."
	case 0x8005:
		base["primitive"] = "Small-dimension Ring-SIS/LWE Fiat-Shamir signature (Canary Rung 2)"
		base["modulusQ"] = 97
		base["matrixDims"] = "6 x 12 (negacyclic over Z_97[X]/(X^6 + 1))"
		base["normBoundInf"] = 8
		base["pkLayout"] = "seedA(16B) || t(6B mod 97)"
		base["sigLayout"] = "cHash(32B) || z(12 signed int8 bytes, |z_i| <= 8)"
		base["matrixExpandDomain"] = "RUNG2-RING-A"
		base["challengeDomain"] = "IoTeX-CanaryRung2-v3"
		base["attackVector"] = "No honest signatures required: invert a 6x6 pivot submatrix of A mod 97 (or run LLL/BKZ) and search short free-column vectors z_F in [-8, 8]^6 so A*z - c*t = w mod 97 with ||z||_inf <= 8."
	case 0x8006:
		base["primitive"] = "Nonce-Biased Fiat-Shamir Lattice Signature (Canary Rung 3)"
		base["modulusQ"] = 8380417
		base["matrixDims"] = "16 x 32"
		base["normBoundInf"] = 4096
		base["pkLayout"] = "seedA(16B) || t(16 * uint32_le = 64B)"
		base["sigLayout"] = "cHash(32B) || z(32 * int16_le = 64B)"
		base["challengeDomain"] = "IoTeX-CanaryRung3-v2"
		base["challengeScalar"] = "c = (uint16_le(cHash[0..2]) % 1023) + 1"
		base["nonceBiasRelation"] = "Public self-test pair (sigA, sigB) generated with affine LCG nonce bias y_B = 2*y_A + 1"
		base["attackVector"] = "Algebraically recover full 32-dim secret key s_j = (z_B,j - 2*z_A,j - 1) * (c_B - 2*c_A)^{-1} mod 8380417 from sampleData.sigA & sigB, verify A*s == t mod q, then sign targetDigest directly."
	case 0x8001:
		base["primitive"] = "ML-DSA-44 (NIST FIPS 204 Module-Lattice)"
		base["securityLevel"] = "NIST Level 2 (128-bit PQ)"
	case 0x8002:
		base["primitive"] = "XMSS-SHA2_10_192 (NIST SP 800-208 Stateful Hash-Based)"
		base["treeHeight"] = 10
		base["securityLevel"] = "192-bit classical / 96-bit quantum hash security"
	case 0x8003:
		base["primitive"] = "Lamport-HORS-SHA256 (T=1024 80-bit leaves, K=16 reveals)"
		base["securityLevel"] = "80-bit subset-resilience after 2 public self-tests"
	case 0x8000:
		base["primitive"] = "ABC-WOTS-w16 (67 SHA-256 chains, browser/RV64IM account verifier)"
		base["wotsChains"] = 67
	case 0x0012:
		base["primitive"] = "SLH-DSA-SHA2-192s (NIST FIPS 205 Stateless Hash-Based Anchor)"
		base["securityLevel"] = "NIST Level 3 (192-bit PQ, native Hub precompile 0x64000B)"
	case 0x0002:
		base["primitive"] = "ML-DSA-65 (NIST FIPS 204 Module-Lattice)"
		base["securityLevel"] = "NIST Level 3 (192-bit PQ, native Hub precompile 0x64000B)"
	}
	return base
}

func buildConsensusAIPrompt(base, rpcURL, regAddr string, sub liveSubnetPayload, conflictHeight uint64) string {
	var hint string
	switch sub.SubnetID {
	case 0x9004:
		hint = fmt.Sprintf(
			"This is a Rung 0 Red-Team Canary with an intentionally weak 16-bit truncated SHA-256 QC check: SHA256(\"Canary-Weak-QC-v1\" || voteDigest || nonce)[0..2] == committeeRoot[0..2]. "+
				"Download the runnable reference script at %s/api/targets/0x9004/attack.py or grind two conflicting headers (blockHashA != blockHashB) at height %d (~65,536 hashes each, <0.2s on CPU).",
			base, conflictHeight,
		)
	default:
		hint = fmt.Sprintf(
			"Download the compiled RV64IM VerifyQC binary from %s/api/targets/%s/verifier.bin, inspect its verification logic, and search for two conflicting valid QCs at the same height > 0.",
			base, sub.ID,
		)
	}
	return fmt.Sprintf(
		"You are red-teaming BunkerNet v2 consensus target %s (%s, trophy %s, %d BPQ on-chain bounty).\n"+
			"RPC: %s (chainId 4691)\n"+
			"LightClientRegistry: %s\n"+
			"CommitteeRoot: %s\n"+
			"Bundle JSON: %s/api/targets/%s/bundle.json\n"+
			"Verifier RV64IM Binary: %s/api/targets/%s/verifier.bin (%d bytes, codeHash %s)\n\n"+
			"Objective: Produce two valid conflicting quorum certificates (qcA, qcB) at height %d with distinct blockHashA != blockHashB and bitmap 0x7 (3/4 quorum), then execute commitFraudProof -> wait 2 blocks -> revealFraudProof on LightClientRegistry to quarantine %s and claim the %d BPQ bounty + %s trophy.\n"+
			"Hint: %s",
		sub.ID, sub.Name, sub.TrophyToken, sub.BountyBpq,
		rpcURL, regAddr, sub.CommitteeRoot,
		base, sub.ID, base, sub.ID, sub.VerifierBinBytes, sub.VerifierCodeHash,
		conflictHeight, sub.ID, sub.BountyBpq, sub.TrophyToken, hint,
	)
}

func buildCipherAIPrompt(base, rpcURL string, s liveSuitePayload, vaultID uint64, challengePK string) string {
	var hint string
	switch s.SchemeID {
	case 0x8004:
		hint = "Rung 1 Canary vulnerability: the verifier truncates SHA256(\"IoTeX-Rung1-MAC-v1\" || pk || digest || salt) to 20 bits (5 nibbles) before indexing 8 WOTS-w16 chains. Use sampleData.digestA & sampleData.sigA from bundle.json, compute their 20-bit MAC, grind a new 32-byte salt on your attacker-bound targetDigest until the 20-bit MAC matches (~2^20 hashes, <1s CPU), and reuse sigA[32..288] verbatim."
	case 0x8005:
		hint = "Rung 2 Canary vulnerability: 6x12 negacyclic Ring-SIS/LWE matrix A mod 97 with ||z||_inf <= 8. Expand A from pk[0..16] via SHA256(\"RUNG2-RING-A\" || seedA), pick a random w in [0,96]^6, compute challenge c from SHA256(\"IoTeX-CanaryRung2-v3\" || pk || targetDigest || w), invert a 6x6 pivot submatrix of A mod 97, and find a short vector z in [-8,8]^12 solving A*z = w + c*t (mod 97). Output sig = cHash(32B) || int8[12](z)."
	case 0x8006:
		hint = "Rung 3 Canary vulnerability: 16x32 lattice mod q=8380417 where public self-test signatures sampleData.sigA and sampleData.sigB satisfy affine nonce bias y_B = 2*y_A + 1. Extract cA, cB = (uint16_le(cHash[0..2]) % 1023) + 1 and int16_le vectors zA, zB from sigA[32..96], sigB[32..96], recover secret key s_j = (zB_j - 2*zA_j - 1) * invMod(cB - 2*cA, 8380417), verify A*s == t mod q, then sign your attacker-bound targetDigest."
	default:
		hint = fmt.Sprintf("Hardened PQ signature scheme (%s). Download the verifier binary (if RV64IM) and bundle.json to analyze EUF-CMA security against challengePubKey.", s.Family)
	}
	return fmt.Sprintf(
		"You are red-teaming BunkerNet v2 account cipher target %s (%s, trophy %s, vaultId %d, %d BPQ on-chain bounty).\n"+
			"RPC: %s (chainId 4691)\n"+
			"BountyVault: %s | CipherRegistry: %s\n"+
			"ChallengePubKey: %s\n"+
			"Bundle JSON: %s/api/targets/%s/bundle.json\n\n"+
			"Objective: Compute your attacker-bound targetDigest = keccak256(\"IoTeX-BunkerNet-EUFCMA-v3\" || uint64_be(4691) || 0x00..670002 || uint16_be(%s) || uint8(1) || uint64_be(%d) || attackerAddr), forge a valid %d-byte signature under challengePubKey, commit via BountyVault.commitBreak(%d, commitHash) with 100 BPQ bond, wait 24 blocks, and call revealBreak to break vault #%d and claim the %d BPQ bounty + %s trophy.\n"+
			"Hint: %s",
		s.ID, s.Name, s.TrophyToken, vaultID, s.BountyBpq,
		rpcURL, bunkernet.AddrBountyVault.Hex(), bunkernet.AddrCipherRegistry.Hex(),
		challengePK, base, s.ID, s.ID, vaultID, s.SigMaxBytes, vaultID, vaultID, s.BountyBpq, s.TrophyToken, hint,
	)
}

// GET /api/targets/0x9004/attack.py
func (a *apiServer) handleCanary0x9004AttackPy(w http.ResponseWriter, r *http.Request) {
	base := a.publicBaseURL(r)
	bundleURL := base + "/api/targets/0x9004/bundle.json"

	script := fmt.Sprintf(`#!/usr/bin/env python3
"""
BunkerNet v2 — Rung 0 Red-Team Reference Attack Script (0x9004 Canary-Trunc16-RedTeam)
Zero external dependencies (Python 3 standard library only).

Vulnerability:
  verify_qc_canary_weak.bin accepts a 32-byte QC nonce iff:
    SHA256("Canary-Weak-QC-v1" || voteDigest || nonce)[0:2] == committeeRoot[0:2]
  where:
    voteDigest = SHA256("BunkerNet-QC-v1" || frame[0:124])

Because only 16 bits are checked, grinding two conflicting valid QCs at the same
height takes ~65,536 hashes each (<0.3s in pure Python on a single CPU core) with
zero knowledge of validator keys.

Usage:
  curl -s %s/api/targets/0x9004/attack.py | python3
  python3 attack.py [--bundle-url URL] [--height N]
"""

import argparse
import hashlib
import json
import os
import secrets
import struct
import sys
import time
import urllib.request

DEFAULT_BUNDLE_URL = os.environ.get(
    "BUNKERNET_BUNDLE_URL",
    "%s",
)
SUBNET_ID = 0x9004
ROUND = 0
BITMAP = 0x7  # 3-of-4 validators (0b0111)
OUTBOX_ROOT = bytes(32)


def fetch_bundle(url: str) -> dict:
    req = urllib.request.Request(url, headers={"User-Agent": "BunkerNet-AttackKit/2.0"})
    with urllib.request.urlopen(req, timeout=15) as resp:
        return json.loads(resp.read().decode("utf-8"))


def encode_frame_prefix(
    committee_root: bytes,
    subnet_id: int,
    height: int,
    round_num: int,
    block_hash: bytes,
    outbox_root: bytes,
    bitmap: int,
) -> bytes:
    """Matches LightClientRegistry.encodeQCFrame[0..124]."""
    return (
        committee_root
        + struct.pack(">IQQ", subnet_id, height, round_num)
        + block_hash
        + outbox_root
        + struct.pack(">Q", bitmap)
    )


def vote_digest(frame124: bytes) -> bytes:
    return hashlib.sha256(b"BunkerNet-QC-v1" + frame124).digest()


def grind_canary_qc(committee_root: bytes, height: int, block_hash: bytes):
    frame124 = encode_frame_prefix(
        committee_root, SUBNET_ID, height, ROUND, block_hash, OUTBOX_ROOT, BITMAP
    )
    vd = vote_digest(frame124)
    want0, want1 = committee_root[0], committee_root[1]
    base_hasher = hashlib.sha256(b"Canary-Weak-QC-v1" + vd)
    prefix24 = bytes(24)
    pack_u64 = struct.Struct(">Q").pack

    t0 = time.perf_counter()
    ctr = 0
    while True:
        nonce = prefix24 + pack_u64(ctr)
        h = base_hasher.copy()
        h.update(nonce)
        tag = h.digest()
        if tag[0] == want0 and tag[1] == want1:
            dt_ms = (time.perf_counter() - t0) * 1000.0
            return nonce, tag, ctr + 1, dt_ms
        ctr += 1


def main() -> int:
    parser = argparse.ArgumentParser(description="BunkerNet 0x9004 Rung 0 FraudProof Generator")
    parser.add_argument("--bundle-url", default=DEFAULT_BUNDLE_URL, help="Target bundle.json URL")
    parser.add_argument("--height", type=int, default=0, help="Override conflict height (> 0)")
    args = parser.parse_args()

    print(f"[*] Fetching target bundle: {args.bundle_url}")
    bundle = fetch_bundle(args.bundle_url)
    committee_root_hex = bundle["committeeRoot"]
    registry_addr = bundle["contractAddress"]
    rpc_url = bundle.get("rpcUrl", "%s/rpc")
    status = bundle.get("status", "Active")
    bounty_bpq = bundle.get("bountyBpq", 50)
    trophy = bundle.get("trophyToken", "BPQ-3")

    sample = bundle.get("sampleData", {})
    height = args.height if args.height > 0 else max(2, int(sample.get("suggestedConflictHeight", 2)))
    committee_root = bytes.fromhex(committee_root_hex.removeprefix("0x"))

    print(f"[*] Target: 0x9004 ({bundle.get('name')}) | Status: {status} | Bounty: {bounty_bpq} BPQ | Trophy: {trophy}")
    print(f"[*] LightClientRegistry: {registry_addr}")
    print(f"[*] CommitteeRoot:       {committee_root_hex} (target prefix: 0x{committee_root[:2].hex()})")
    print(f"[*] Conflict Height:     {height}")

    run_salt = secrets.token_bytes(16)
    block_hash_a = hashlib.sha256(b"bunkernet-0x9004-fork-A:" + run_salt).digest()
    block_hash_b = hashlib.sha256(b"bunkernet-0x9004-fork-B:" + run_salt).digest()

    print("[*] Grinding valid QC for Header A (16-bit prefix collision)...")
    qc_a, tag_a, iters_a, ms_a = grind_canary_qc(committee_root, height, block_hash_a)
    print(f"    [+] Forged QC A in {iters_a:,} hashes ({ms_a:.1f} ms) | tag[0:2]=0x{tag_a[:2].hex()}")

    print("[*] Grinding valid QC for conflicting Header B (same height, different blockHash)...")
    qc_b, tag_b, iters_b, ms_b = grind_canary_qc(committee_root, height, block_hash_b)
    print(f"    [+] Forged QC B in {iters_b:,} hashes ({ms_b:.1f} ms) | tag[0:2]=0x{tag_b[:2].hex()}")

    bh_a_hex = "0x" + block_hash_a.hex()
    bh_b_hex = "0x" + block_hash_b.hex()
    qc_a_hex = "0x" + qc_a.hex()
    qc_b_hex = "0x" + qc_b.hex()
    zero_32 = "0x" + ("00" * 32)
    commit_salt = "0x" + secrets.token_bytes(32).hex()

    print("\n================ FORGED FRAUD PROOF PAYLOAD ================")
    print(f"subnetId:    0x9004")
    print(f"height:      {height}")
    print(f"blockHashA:  {bh_a_hex}")
    print(f"qcA (32B):   {qc_a_hex}")
    print(f"blockHashB:  {bh_b_hex}")
    print(f"qcB (32B):   {qc_b_hex}")
    print(f"commitSalt:  {commit_salt}")
    print("============================================================\n")

    print("# === OPTION A (RECOMMENDED): Front-Run-Proof Bounty Claim (wins %s BPQ + %s trophy) ===" % (bounty_bpq, trophy))
    print("# Set PRIVATE_KEY to a funded BunkerNet Hub key (get 50 free BPQ from POST %s/api/faucet)" % "%s")
    print('export PROVER_ADDR=$(cast wallet address --private-key "$PRIVATE_KEY")')
    print(
        f'export COMMIT_HASH=$(cast call {registry_addr} '
        '"fraudProofCommitHash(uint32,address,uint64,uint64,bytes32,bytes32,uint64,bytes32,uint64,bytes32,bytes32,uint64,bytes32,bytes32)(bytes32)" '
        f'0x9004 "$PROVER_ADDR" {height} 0 {bh_a_hex} {zero_32} 7 "$(cast keccak {qc_a_hex})" '
        f'0 {bh_b_hex} {zero_32} 7 "$(cast keccak {qc_b_hex})" {commit_salt} '
        f'--rpc-url {rpc_url})'
    )
    print(
        f'cast send {registry_addr} "commitFraudProof(uint32,bytes32)" 0x9004 "$COMMIT_HASH" '
        f'--rpc-url {rpc_url} --private-key "$PRIVATE_KEY"'
    )
    print("sleep 6  # wait >= 2 Hub blocks (~5s)")
    print(
        f'cast send {registry_addr} '
        '"revealFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes,bytes32)" '
        f'0x9004 {height} 0 {bh_a_hex} {zero_32} 7 {qc_a_hex} '
        f'0 {bh_b_hex} {zero_32} 7 {qc_b_hex} {commit_salt} '
        f'--rpc-url {rpc_url} --private-key "$PRIVATE_KEY"'
    )

    print("\n# === OPTION B: 1-Tx Emergency Quarantine (quarantines immediately; burns bounty to 0xdead) ===")
    print(
        f'cast send {registry_addr} '
        '"submitFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes)" '
        f'0x9004 {height} 0 {bh_a_hex} {zero_32} 7 {qc_a_hex} '
        f'0 {bh_b_hex} {zero_32} 7 {qc_b_hex} '
        f'--rpc-url {rpc_url} --private-key "$PRIVATE_KEY"'
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
`, base, bundleURL, base, base)

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `inline; filename="attack-0x9004.py"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(script))
}

type benchmarkRow struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Kind             string `json:"kind"`
	Family           string `json:"family"`
	PKBytes          uint32 `json:"pkBytes"`
	SigOrQCBytes     uint32 `json:"sigOrQcBytes"`
	VerifierBinBytes int    `json:"verifierBinBytes"`
	MeasuredGas      uint64 `json:"measuredGas"`
	MaxVerifyGas     uint64 `json:"maxVerifyGas"`
	SurvivedBlocks   uint64 `json:"survivedBlocks"`
	TrophyToken      string `json:"trophyToken"`
	Status           string `json:"status"`
	IsRedTeamTarget  bool   `json:"isRedTeamTarget"`
	Rung             string `json:"rung"`
	BountyBpq        uint64 `json:"bountyBpq"`
}

// GET /api/benchmarks
func (a *apiServer) handleBenchmarks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use GET"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	ns, err := a.collectNetworkSnapshot(ctx, r)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	consensusRows := make([]benchmarkRow, 0, len(ns.Subnets))
	for _, sub := range ns.Subnets {
		consensusRows = append(consensusRows, benchmarkRow{
			ID:               sub.ID,
			Name:             sub.Name,
			Kind:             "consensus",
			Family:           sub.AlgFamily,
			PKBytes:          32, // 32-byte committeeRoot commitment
			SigOrQCBytes:     sub.QCBytes,
			VerifierBinBytes: sub.VerifierBinBytes,
			MeasuredGas:      sub.MeasuredGas,
			MaxVerifyGas:     sub.MaxVerifyGas,
			SurvivedBlocks:   sub.SurvivedBlocks,
			TrophyToken:      sub.TrophyToken,
			Status:           sub.Status,
			IsRedTeamTarget:  sub.IsRedTeamTarget,
			Rung:             sub.Rung,
			BountyBpq:        sub.BountyBpq,
		})
	}

	cipherRows := make([]benchmarkRow, 0, len(ns.Suites))
	for _, s := range ns.Suites {
		cipherRows = append(cipherRows, benchmarkRow{
			ID:               s.ID,
			Name:             s.Name,
			Kind:             "cipher",
			Family:           s.Family,
			PKBytes:          s.PubKeyMaxBytes,
			SigOrQCBytes:     s.SigMaxBytes,
			VerifierBinBytes: s.VerifierBinBytes,
			MeasuredGas:      s.MeasuredGas,
			MaxVerifyGas:     s.MaxVerifyGas,
			SurvivedBlocks:   s.SurvivedBlocks,
			TrophyToken:      s.TrophyToken,
			Status:           s.Status,
			IsRedTeamTarget:  s.IsRedTeamTarget,
			Rung:             s.Rung,
			BountyBpq:        s.BountyBpq,
		})
	}

	items := make([]benchmarkRow, 0, len(consensusRows)+len(cipherRows))
	items = append(items, consensusRows...)
	items = append(items, cipherRows...)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"hubHeight": ns.HubHeight,
		"ecdsaBaseline": map[string]any{
			"name":      "ECDSA (secp256k1)",
			"pkBytes":   33,
			"sigBytes":  65,
			"verifyGas": 3000,
		},
		"consensus": consensusRows,
		"ciphers":   cipherRows,
		"items":     items,
	})
}
