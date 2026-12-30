// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	bnaccount "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
)

type apiServer struct {
	stack *bunkerStack
	http  *http.Server

	faucetMu     sync.Mutex
	faucetByAddr map[string]time.Time
	faucetByIP   map[string][]time.Time

	relayMu   sync.Mutex
	relayByIP map[string][]time.Time

	netCacheMu sync.Mutex
	netCache   []byte
	netCacheAt time.Time
}

func newAPIServer(stack *bunkerStack) *apiServer {
	a := &apiServer{
		stack:        stack,
		faucetByAddr: make(map[string]time.Time),
		faucetByIP:   make(map[string][]time.Time),
		relayByIP:    make(map[string][]time.Time),
	}

	chainRPC := func(fn func() *runningChain) func() string {
		return func() string {
			if a.stack == nil {
				return ""
			}
			c := fn()
			if c == nil {
				return ""
			}
			return c.rpcURL
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", a.withCORS(a.handleRoot))
	mux.HandleFunc("/api/health", a.withCORS(a.handleHealth))
	mux.HandleFunc("/api/network", a.withCORS(a.handleNetwork))
	mux.HandleFunc("/api/targets", a.withCORS(a.handleTargets))
	mux.HandleFunc("/api/targets/", a.withCORS(a.handleTargetSubroute))
	mux.HandleFunc("/api/benchmarks", a.withCORS(a.handleBenchmarks))
	mux.HandleFunc("/api/pouw/status", a.withCORS(a.handlePoUWStatus))
	mux.HandleFunc("/api/pouw/leaderboard", a.withCORS(a.handlePoUWLeaderboard))
	mux.HandleFunc("/api/pouw/submit", a.withCORS(a.handlePoUWSubmit))
	mux.HandleFunc("/api/pouw/submit-batch", a.withCORS(a.handlePoUWSubmitBatch))
	mux.HandleFunc("/api/pouw/commit-key", a.withCORS(a.handlePoUWCommitKey))
	mux.HandleFunc("/api/pouw/reveal-key", a.withCORS(a.handlePoUWRevealKey))
	mux.HandleFunc("/api/pouw/miner.py", a.withCORS(a.handlePoUWMinerPy))
	mux.HandleFunc("/api/pouw/miner.cu", a.withCORS(a.handlePoUWMinerCu))
	mux.HandleFunc("/api/faucet", a.withCORS(a.handleFaucet))
	mux.HandleFunc("/api/relay-cipher-tx", a.withCORS(a.handleRelayCipherTx))
	if stack != nil && stack.cfg.EnableBountyBridge {
		mux.HandleFunc("/api/bounty-bridge/status", a.withCORS(a.handleBountyBridgeStatus))
	}
	mux.HandleFunc("/rpc", a.withCORS(a.makeRPCProxy(chainRPC(func() *runningChain { return a.stack.hub }))))
	mux.HandleFunc("/rpc/9001", a.withCORS(a.makeRPCProxy(chainRPC(func() *runningChain { return a.stack.subnet9001 }))))
	mux.HandleFunc("/rpc/9002", a.withCORS(a.makeRPCProxy(chainRPC(func() *runningChain { return a.stack.subnet9002 }))))
	mux.HandleFunc("/rpc/9003", a.withCORS(a.makeRPCProxy(chainRPC(func() *runningChain { return a.stack.subnet9003 }))))
	mux.HandleFunc("/rpc/subnet-9001", a.withCORS(a.makeRPCProxy(chainRPC(func() *runningChain { return a.stack.subnet9001 }))))
	mux.HandleFunc("/rpc/subnet-9002", a.withCORS(a.makeRPCProxy(chainRPC(func() *runningChain { return a.stack.subnet9002 }))))
	mux.HandleFunc("/rpc/subnet-9003", a.withCORS(a.makeRPCProxy(chainRPC(func() *runningChain { return a.stack.subnet9003 }))))

	a.http = &http.Server{
		Addr:              fmt.Sprintf("0.0.0.0:%d", stack.cfg.APIPort),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      90 * time.Second,
	}
	return a
}

func (a *apiServer) Start() {
	go func() {
		log.Printf("[api] HTTP telemetry/faucet/relayer server listening on %s", a.http.Addr)
		if err := a.http.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[api] http server error: %v", err)
		}
	}()
}

func (a *apiServer) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = a.http.Shutdown(ctx)
}

func (a *apiServer) invalidateNetworkCache() {
	if a == nil {
		return
	}
	a.netCacheMu.Lock()
	a.netCache = nil
	a.netCacheAt = time.Time{}
	a.netCacheMu.Unlock()
}

func (a *apiServer) withCORS(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func clientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
			return strings.TrimSpace(parts[0])
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func (a *apiServer) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not found"})
		return
	}
	if r.Method == http.MethodPost {
		a.makeRPCProxy(func() string { return a.stack.hub.rpcURL })(w, r)
		return
	}
	a.handleHealth(w, r)
}

func chainBlockHeight(ctx context.Context, c *runningChain) uint64 {
	if c == nil || c.client == nil {
		return 0
	}
	h, _ := c.client.Eth.BlockNumber(ctx)
	return h
}

func (a *apiServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	hubH := chainBlockHeight(ctx, a.stack.hub)
	s9001H := chainBlockHeight(ctx, a.stack.subnet9001)
	s9002H := chainBlockHeight(ctx, a.stack.subnet9002)
	s9003H := chainBlockHeight(ctx, a.stack.subnet9003)
	snap := a.stack.state.Snapshot()

	healthy := hubH > 0 &&
		(a.stack.subnet9001 == nil || s9001H > 0) &&
		(a.stack.subnet9002 == nil || s9002H > 0) &&
		(a.stack.subnet9003 == nil || s9003H > 0)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               healthy,
		"bootstrapped":     snap.Bootstrapped,
		"hubHeight":        hubH,
		"subnet9001Height": s9001H,
		"subnet9002Height": s9002H,
		"subnet9003Height": s9003H,
		"uptimeSec":        int64(time.Since(a.stack.startedAt).Seconds()),
	})
}

type liveSuitePayload struct {
	ID               string `json:"id"`
	SchemeID         uint16 `json:"schemeId"`
	Name             string `json:"name"`
	Family           string `json:"family"`
	Kind             uint8  `json:"kind"`
	KindLabel        string `json:"kindLabel"`
	TierCode         uint8  `json:"tierCode"`
	Tier             string `json:"tier"`
	Gas              uint64 `json:"gas"`
	MeasuredGas      uint64 `json:"measuredGas"`
	MaxVerifyGas     uint64 `json:"maxVerifyGas"`
	VerifierBinBytes int    `json:"verifierBinBytes"`
	Bounty           uint64 `json:"bounty"`
	BountyBpq        uint64 `json:"bountyBpq"`
	BountyRau        string `json:"bountyRau"`
	Status           string `json:"status"`
	PubKeyMinBytes   uint32 `json:"pubKeyMinBytes"`
	PubKeyMaxBytes   uint32 `json:"pubKeyMaxBytes"`
	SigMaxBytes      uint32 `json:"sigMaxBytes"`
	CodeHash         string `json:"codeHash"`
	MetadataURI      string `json:"metadataURI"`
	RegisteredBlock  uint64 `json:"registeredBlock"`
	SurvivedBlocks   uint64 `json:"survivedBlocks"`
	VaultID          uint64 `json:"vaultId,omitempty"`
	TrophyToken      string `json:"trophyToken"`
	Sponsor          string `json:"sponsor"`
	OffchainGrant    string `json:"offchainGrant"`
	RedeemURL        string `json:"redeemUrl"`
	IsRedTeamTarget  bool   `json:"isRedTeamTarget"`
	Rung             string `json:"rung"`
}

type liveVaultPayload struct {
	VaultID         uint64 `json:"vaultId"`
	SchemeID        uint16 `json:"schemeId"`
	Mode            uint8  `json:"mode"`
	Status          uint8  `json:"status"`
	StatusLabel     string `json:"statusLabel"`
	BountyBalance   string `json:"bountyBalance"`
	BountyIotx      uint64 `json:"bountyIotx"`
	BountyBpq       uint64 `json:"bountyBpq"`
	CreatedBlock    uint64 `json:"createdBlock"`
	LockUntilBlock  uint64 `json:"lockUntilBlock"`
	Winner          string `json:"winner"`
	ChallengePubKey string `json:"challengePubKey,omitempty"`
	CorpusURI       string `json:"corpusURI"`
}

type liveSubnetPayload struct {
	ID                     string `json:"id"`
	SubnetID               uint32 `json:"subnetId"`
	Name                   string `json:"name"`
	AlgFamily              string `json:"algFamily"`
	Status                 string `json:"status"`
	Track                  string `json:"track"`
	Description            string `json:"description"`
	Quorum                 string `json:"quorum"`
	ThresholdNum           uint16 `json:"thresholdNum"`
	ThresholdDen           uint16 `json:"thresholdDen"`
	TargetBlockMs          uint32 `json:"targetBlockMs"`
	FinalizedHeight        uint64 `json:"finalizedHeight"`
	LiveHeight             uint64 `json:"liveHeight"`
	CheckpointSeq          uint64 `json:"checkpointSeq"`
	Checkpoints            uint64 `json:"checkpoints"`
	SurvivedBlocks         uint64 `json:"survivedBlocks"`
	LastVerifyGas          uint64 `json:"lastVerifyGas"`
	MeasuredGas            uint64 `json:"measuredGas"`
	MaxVerifyGas           uint64 `json:"maxVerifyGas"`
	VerifyGas              uint64 `json:"verifyGas"`
	QCBytes                uint32 `json:"qcBytes"`
	AvgQCBytes             uint64 `json:"avgQCBytes"`
	VerifyQCBinBytes       int    `json:"verifyQCBinBytes"`
	VerifierBinBytes       int    `json:"verifierBinBytes"`
	Bounty                 uint64 `json:"bounty"`
	BountyBpq              uint64 `json:"bountyBpq"`
	BountyRau              string `json:"bountyRau"`
	EscrowBalance          string `json:"escrowBalance"`
	EscrowBalanceIotx      string `json:"escrowBalanceIotx"`
	EscrowBalanceBpq       string `json:"escrowBalanceBpq"`
	LatestCheckpointTxHash string `json:"latestCheckpointTxHash"`
	RegisterTxHash         string `json:"registerTxHash"`
	VerifierCodeHash       string `json:"verifierCodeHash"`
	CommitteeRoot          string `json:"committeeRoot"`
	LastCheckpointTime     uint64 `json:"lastCheckpointTime"`
	FraudProver            string `json:"fraudProver"`
	TrophyToken            string `json:"trophyToken"`
	Sponsor                string `json:"sponsor"`
	OffchainGrant          string `json:"offchainGrant"`
	RedeemURL              string `json:"redeemUrl"`
	IsRedTeamTarget        bool   `json:"isRedTeamTarget"`
	Rung                   string `json:"rung"`
}

type networkSnapshot struct {
	HubHeight         uint64
	Subnet9001Height  uint64
	Subnet9002Height  uint64
	Subnet9003Height  uint64
	Bootstrapped      bool
	Contracts         DeployedContracts
	IIP64Contracts    IIP64Contracts
	ActiveCanaryID    string
	CanaryEpochsSlain int
	Actors            PublicActors
	Suites            []liveSuitePayload
	Vaults            []liveVaultPayload
	Subnets           []liveSubnetPayload
	BootstrapTxs      map[string]string
	RecentActivity    []ActivityItem
}

func (a *apiServer) handleNetwork(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}

	a.netCacheMu.Lock()
	if len(a.netCache) > 0 && time.Since(a.netCacheAt) < 1500*time.Millisecond {
		cached := a.netCache
		a.netCacheMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cached)
		return
	}
	a.netCacheMu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	payload, err := a.buildNetworkPayload(ctx, r)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	a.netCacheMu.Lock()
	a.netCache = raw
	a.netCacheAt = time.Now()
	a.netCacheMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func tierLabel(t uint8) string {
	switch t {
	case 1:
		return "Canary"
	case 2:
		return "Combiner"
	case 3:
		return "Active"
	case 4:
		return "Anchor"
	case 5:
		return "Quarantined"
	default:
		return "Shadow"
	}
}

func vaultStatusLabel(s uint8) string {
	switch s {
	case 1:
		return "Active"
	case 2:
		return "Broken"
	case 3:
		return "Withdrawn"
	default:
		return "None"
	}
}

func formatIotx(rau *big.Int) string {
	if rau == nil || rau.Sign() == 0 {
		return "0"
	}
	one := unit.ConvertIotxToRau(1)
	whole := new(big.Int).Div(rau, one)
	rem := new(big.Int).Mod(rau, one)
	if rem.Sign() == 0 {
		return whole.String()
	}
	frac := fmt.Sprintf("%018s", rem.String())[:4]
	frac = strings.TrimRight(frac, "0")
	if frac == "" {
		return whole.String()
	}
	return whole.String() + "." + frac
}

func (a *apiServer) collectNetworkSnapshot(ctx context.Context, _ *http.Request) (*networkSnapshot, error) {
	hub := a.stack.hub.client
	snap := a.stack.state.Snapshot()

	hubH := chainBlockHeight(ctx, a.stack.hub)
	s9001H := chainBlockHeight(ctx, a.stack.subnet9001)
	s9002H := chainBlockHeight(ctx, a.stack.subnet9002)
	s9003H := chainBlockHeight(ctx, a.stack.subnet9003)

	// Build scheme metadata map from bootstrap state
	metaByID := make(map[uint16]SchemeMeta, len(snap.Schemes))
	for _, sm := range snap.Schemes {
		metaByID[sm.SchemeID] = sm
	}

	// Read live vaults from 0x670002
	vaults := make([]liveVaultPayload, 0)
	vaultByScheme := make(map[uint16]liveVaultPayload)
	for vid := uint64(1); vid <= 64; vid++ {
		call, err := bunkernet.PackVaultCall("getVault", vid)
		if err != nil {
			break
		}
		out, err := hub.CallContract(ctx, bunkernet.AddrBountyVault, call)
		if err != nil || len(out) == 0 {
			break
		}
		vals, err := bunkernet.VaultABI.Unpack("getVault", out)
		if err != nil || len(vals) == 0 {
			break
		}
		// Struct tuple returned by abi.Unpack
		type vaultRec struct {
			VaultId                 uint64
			SchemeId                uint16
			Mode                    uint8
			Status                  uint8
			Creator                 common.Address
			BountyBalance           *big.Int
			CreatedBlock            uint64
			LockUntilBlock          uint64
			PinnedCodeHash          [32]byte
			BrokenBlock             uint64
			Winner                  common.Address
			WinnerEscrow            *big.Int
			QualificationCommitment [32]byte
			ActiveUnrevealedCommits uint32
			ChallengePubKey         []byte
			OracleCorpusRoot        [32]byte
			TargetHash              [32]byte
			SeedInputHash           [32]byte
			CorpusURI               string
		}
		rawBytes, _ := json.Marshal(vals[0])
		var vr vaultRec
		if err := json.Unmarshal(rawBytes, &vr); err != nil || vr.VaultId == 0 {
			break
		}
		bIotx := uint64(0)
		bStr := "0"
		if vr.BountyBalance != nil {
			bStr = vr.BountyBalance.String()
			bIotx = new(big.Int).Div(vr.BountyBalance, unit.ConvertIotxToRau(1)).Uint64()
		}
		pkHex := ""
		if len(vr.ChallengePubKey) > 0 {
			pkHex = "0x" + hex.EncodeToString(vr.ChallengePubKey)
		}
		vp := liveVaultPayload{
			VaultID:         vr.VaultId,
			SchemeID:        vr.SchemeId,
			Mode:            vr.Mode,
			Status:          vr.Status,
			StatusLabel:     vaultStatusLabel(vr.Status),
			BountyBalance:   bStr,
			BountyIotx:      bIotx,
			BountyBpq:       bIotx,
			CreatedBlock:    vr.CreatedBlock,
			LockUntilBlock:  vr.LockUntilBlock,
			Winner:          vr.Winner.Hex(),
			ChallengePubKey: pkHex,
			CorpusURI:       vr.CorpusURI,
		}
		vaults = append(vaults, vp)
		if _, exists := vaultByScheme[vr.SchemeId]; !exists {
			vaultByScheme[vr.SchemeId] = vp
		}
	}

	// Read live suites from 0x670001 CipherRegistry
	suites := make([]liveSuitePayload, 0, 12)
	readScheme := func(sid uint16) (liveSuitePayload, bool) {
		call, err := bunkernet.PackRegistryCall("getScheme", sid)
		if err != nil {
			return liveSuitePayload{}, false
		}
		out, err := hub.CallContract(ctx, bunkernet.AddrCipherRegistry, call)
		if err != nil || len(out) == 0 {
			return liveSuitePayload{}, false
		}
		vals, err := bunkernet.RegistryABI.Unpack("getScheme", out)
		if err != nil || len(vals) == 0 {
			return liveSuitePayload{}, false
		}
		type schemeRec struct {
			SchemeId         uint16
			Kind             uint8
			Tier             uint8
			CodeHash         [32]byte
			PubKeyMinBytes   uint32
			PubKeyMaxBytes   uint32
			SigMaxBytes      uint32
			MaxVerifyGas     uint64
			Registrant       common.Address
			RegisteredBlock  uint64
			TierUpdatedBlock uint64
			MetadataURI      string
		}
		rawBytes, _ := json.Marshal(vals[0])
		var sr schemeRec
		if err := json.Unmarshal(rawBytes, &sr); err != nil || sr.SchemeId == 0 {
			return liveSuitePayload{}, false
		}

		var survived uint64
		if scCall, err := bunkernet.PackVaultCall("schemeSurvivedBountyBlocks", sid); err == nil {
			if scOut, err := hub.CallContract(ctx, bunkernet.AddrBountyVault, scCall); err == nil && len(scOut) > 0 {
				if sv, err := bunkernet.VaultABI.Unpack("schemeSurvivedBountyBlocks", scOut); err == nil && len(sv) > 0 {
					if u, ok := sv[0].(uint64); ok {
						survived = u
					}
				}
			}
		}

		name := fmt.Sprintf("Scheme-0x%04x", sid)
		family := "RV64IM Signature Verifier"
		if sid == bunkernet.SchemeSLHDSA192s {
			name = "SLH-DSA-SHA2-192s"
			family = "Stateless Hash-Based (FIPS 205)"
		} else if sm, ok := metaByID[sid]; ok {
			name = sm.Name
			family = sm.Family
		}
		kindLabel := "Signature"
		if sr.Kind == uint8(bunkernet.Hash) {
			kindLabel = "Hash"
		}
		status := "Active"
		if sr.Tier == 5 {
			status = "Quarantined"
		}
		var bountyIotx uint64
		bountyRau := "0"
		var vaultID uint64
		if v, ok := vaultByScheme[sid]; ok {
			bountyIotx = v.BountyIotx
			bountyRau = v.BountyBalance
			vaultID = v.VaultID
			if v.Status == 2 && status != "Quarantined" {
				status = "Broken"
			}
		}
		// Fix survivedBlocks for active schemes when registeredBlock == 0 or vault isn't tracking exposure.
		if status == "Active" && survived == 0 {
			survived = hubH
		}

		var measuredGas uint64
		var binBytes int
		if a.stack.cipherBench != nil {
			if entry, ok := a.stack.cipherBench.byScheme[sr.SchemeId]; ok {
				measuredGas = entry.MeasuredGas
				binBytes = entry.VerifierBinBytes
			}
		}
		if measuredGas == 0 {
			measuredGas = sr.MaxVerifyGas
		}
		tm := suiteTrophyMeta(sr.SchemeId)

		return liveSuitePayload{
			ID:               fmt.Sprintf("0x%04x", sr.SchemeId),
			SchemeID:         sr.SchemeId,
			Name:             name,
			Family:           family,
			Kind:             sr.Kind,
			KindLabel:        kindLabel,
			TierCode:         sr.Tier,
			Tier:             tierLabel(sr.Tier),
			Gas:              sr.MaxVerifyGas,
			MeasuredGas:      measuredGas,
			MaxVerifyGas:     sr.MaxVerifyGas,
			VerifierBinBytes: binBytes,
			Bounty:           bountyIotx,
			BountyBpq:        bountyIotx,
			BountyRau:        bountyRau,
			Status:           status,
			PubKeyMinBytes:   sr.PubKeyMinBytes,
			PubKeyMaxBytes:   sr.PubKeyMaxBytes,
			SigMaxBytes:      sr.SigMaxBytes,
			CodeHash:         common.Hash(sr.CodeHash).Hex(),
			MetadataURI:      sr.MetadataURI,
			RegisteredBlock:  sr.RegisteredBlock,
			SurvivedBlocks:   survived,
			VaultID:          vaultID,
			TrophyToken:      tm.TrophyToken,
			Sponsor:          tm.Sponsor,
			OffchainGrant:    tm.OffchainGrant,
			RedeemURL:        tm.RedeemURL,
			IsRedTeamTarget:  tm.IsRedTeamTarget,
			Rung:             tm.Rung,
		}, true
	}

	// Native Anchor 0x0012 (SLH-DSA-SHA2-192s)
	if s0012, ok := readScheme(bunkernet.SchemeSLHDSA192s); ok {
		suites = append(suites, s0012)
	}
	// Native FIPS-204 ML-DSA-65 (0x0002) available via 0x64000B precompile
	tm0002 := suiteTrophyMeta(0x0002)
	suites = append(suites, liveSuitePayload{
		ID:               "0x0002",
		SchemeID:         0x0002,
		Name:             "ML-DSA-65",
		Family:           "Module-Lattice (FIPS 204 Native 0x64000B)",
		Kind:             1,
		KindLabel:        "Signature",
		TierCode:         4,
		Tier:             "Anchor",
		Gas:              150000,
		MeasuredGas:      150000,
		MaxVerifyGas:     150000,
		VerifierBinBytes: 0,
		Bounty:           0,
		BountyBpq:        0,
		BountyRau:        "0",
		Status:           "Active",
		PubKeyMinBytes:   1952,
		PubKeyMaxBytes:   1952,
		SigMaxBytes:      3309,
		CodeHash:         common.Hash{}.Hex(),
		MetadataURI:      "native:ML-DSA-65#fips204",
		RegisteredBlock:  0,
		SurvivedBlocks:   hubH,
		TrophyToken:      tm0002.TrophyToken,
		Sponsor:          tm0002.Sponsor,
		OffchainGrant:    tm0002.OffchainGrant,
		RedeemURL:        tm0002.RedeemURL,
		IsRedTeamTarget:  tm0002.IsRedTeamTarget,
		Rung:             tm0002.Rung,
	})
	// Community RV64IM Arena schemes (0x8000+)
	for sid := uint16(0x8000); sid <= 0x8050; sid++ {
		sp, ok := readScheme(sid)
		if !ok {
			break
		}
		suites = append(suites, sp)
	}

	// Read live Subnets from Hub LightClientRegistry + SubnetEscrowRouter
	canaryAlg := "Canary-Trunc16-RedTeam"
	if a.stack.canaryPlugin != nil {
		canaryAlg = a.stack.canaryPlugin.Info().AlgFamily
	}
	var (
		liveActiveCanaryID string
		liveCanarySlain    int
		hasLiveCanaryData  bool
	)

	subnets := make([]liveSubnetPayload, 0, 5)
	if snap.Contracts.LightClientRegistry != "" {
		regAddr := common.HexToAddress(snap.Contracts.LightClientRegistry)
		routerAddr := common.HexToAddress(snap.Contracts.SubnetEscrowRouter)
		routerABI := bnc.SubnetEscrowRouterABI()
		if entries, err := subnet.FetchScorecard(ctx, hub, regAddr); err == nil {
			for _, e := range entries {
				escrow := big.NewInt(0)
				if routerAddr != (common.Address{}) {
					if eCall, err := routerABI.Pack("escrowBalance", e.SubnetID); err == nil {
						if eOut, err := hub.CallContract(ctx, routerAddr, eCall); err == nil && len(eOut) > 0 {
							if ev, err := routerABI.Unpack("escrowBalance", eOut); err == nil && len(ev) > 0 {
								if bi, ok := ev[0].(*big.Int); ok && bi != nil {
									escrow = bi
								}
							}
						}
					}
				}
				statusUI := "Active"
				if e.Status == "QUARANTINED" {
					statusUI = "Quarantined"
				}
				if e.AlgFamily == canaryAlg {
					hasLiveCanaryData = true
					if statusUI == "Active" {
						liveActiveCanaryID = fmt.Sprintf("0x%04x", e.SubnetID)
					} else if statusUI == "Quarantined" {
						liveCanarySlain++
					}
				}

				var track, desc, regTx, latestTx string
				var binBytes int
				var verifiedBlk uint64
				if sm, ok := snap.Subnets[e.SubnetID]; ok {
					track = sm.Track
					desc = sm.Description
					regTx = sm.RegisterTxHash
					latestTx = sm.LatestCheckpointTxHash
					binBytes = sm.VerifyQCBinBytes
					verifiedBlk = sm.VerifiedBlockHeight
				}
				if e.AlgFamily == canaryAlg {
					if track == "" {
						track = "Red-Team Canary · Open Bounty"
					}
					if desc == "" {
						desc = "Intentionally weak 16-bit truncated digest consensus target with an open 50 BPQ red-team fraud proof bounty on Hub."
					}
				}
				if binBytes == 0 {
					switch {
					case e.SubnetID == 0x9001 && a.stack.cmqPlugin != nil:
						binBytes = len(a.stack.cmqPlugin.Info().VerifyQCBin)
					case e.SubnetID == 0x9002 && a.stack.alicePlugin != nil:
						binBytes = len(a.stack.alicePlugin.Info().VerifyQCBin)
					case e.SubnetID == 0x9003 && a.stack.bobPlugin != nil:
						binBytes = len(a.stack.bobPlugin.Info().VerifyQCBin)
					case (e.SubnetID == 0x9004 || e.AlgFamily == canaryAlg) && a.stack.canaryPlugin != nil:
						binBytes = len(a.stack.canaryPlugin.Info().VerifyQCBin)
					}
				}
				var maxVerifyGas uint64 = 20_000_000
				switch {
				case e.SubnetID == 0x9001 && a.stack.cmqPlugin != nil:
					maxVerifyGas = a.stack.cmqPlugin.Info().MaxVerifyGas
				case e.SubnetID == 0x9002 && a.stack.alicePlugin != nil:
					maxVerifyGas = a.stack.alicePlugin.Info().MaxVerifyGas
				case e.SubnetID == 0x9003 && a.stack.bobPlugin != nil:
					maxVerifyGas = a.stack.bobPlugin.Info().MaxVerifyGas
				case (e.SubnetID == 0x9004 || e.AlgFamily == canaryAlg) && a.stack.canaryPlugin != nil:
					maxVerifyGas = a.stack.canaryPlugin.Info().MaxVerifyGas
				}

				// Consistently report actual verified chain block height as finalizedHeight
				// and live chain tip as liveHeight for 0x9001, 0x9002, and 0x9003.
				finalizedH := e.FinalizedHeight
				liveH := e.FinalizedHeight
				checkpointSeq := e.TotalCheckpoints
				switch e.SubnetID {
				case 0x9001:
					if s9001H > 0 {
						liveH = s9001H
					}
				case 0x9002:
					if s9002H > 0 {
						liveH = s9002H
					}
					checkpointSeq = e.FinalizedHeight // on-chain LightClientRegistry height is the XMSS leaf seq
					if verifiedBlk == 0 {
						verifiedBlk = parseSubnetBlkFromActivity(snap.RecentActivity, "0x9002")
					}
					if verifiedBlk > 0 {
						finalizedH = verifiedBlk
					}
				case 0x9003:
					if s9003H > 0 {
						liveH = s9003H
					}
					checkpointSeq = e.FinalizedHeight // on-chain LightClientRegistry height is the XMSS leaf seq
					if verifiedBlk == 0 {
						verifiedBlk = parseSubnetBlkFromActivity(snap.RecentActivity, "0x9003")
					}
					if verifiedBlk > 0 {
						finalizedH = verifiedBlk
					}
				}

				survived := hubH
				if statusUI == "Quarantined" {
					survived = e.QuarantinedHeight
				}

				bountyIotx := uint64(0)
				bountyRau := "0"
				if e.BountyBalance != nil {
					bountyRau = e.BountyBalance.String()
					bountyIotx = new(big.Int).Div(e.BountyBalance, unit.ConvertIotxToRau(1)).Uint64()
				}
				escrowFmt := formatIotx(escrow)
				tm := subnetTrophyMetaFor(e.SubnetID, e.AlgFamily, statusUI)

				subnets = append(subnets, liveSubnetPayload{
					ID:                     fmt.Sprintf("0x%04x", e.SubnetID),
					SubnetID:               e.SubnetID,
					Name:                   e.Name,
					AlgFamily:              e.AlgFamily,
					Status:                 statusUI,
					Track:                  track,
					Description:            desc,
					Quorum:                 fmt.Sprintf("%d / %d", e.ThresholdNum, e.ThresholdDen),
					ThresholdNum:           e.ThresholdNum,
					ThresholdDen:           e.ThresholdDen,
					TargetBlockMs:          e.TargetBlockMs,
					FinalizedHeight:        finalizedH,
					LiveHeight:             liveH,
					CheckpointSeq:          checkpointSeq,
					Checkpoints:            e.TotalCheckpoints,
					SurvivedBlocks:         survived,
					LastVerifyGas:          e.LastVerifyGas,
					MeasuredGas:            e.LastVerifyGas,
					MaxVerifyGas:           maxVerifyGas,
					VerifyGas:              e.LastVerifyGas,
					QCBytes:                e.LastQCBytes,
					AvgQCBytes:             e.AvgQCBytes,
					VerifyQCBinBytes:       binBytes,
					VerifierBinBytes:       binBytes,
					Bounty:                 bountyIotx,
					BountyBpq:              bountyIotx,
					BountyRau:              bountyRau,
					EscrowBalance:          escrow.String(),
					EscrowBalanceIotx:      escrowFmt,
					EscrowBalanceBpq:       escrowFmt,
					LatestCheckpointTxHash: latestTx,
					RegisterTxHash:         regTx,
					VerifierCodeHash:       e.VerifierCodeHash.Hex(),
					CommitteeRoot:          e.CommitteeRoot.Hex(),
					LastCheckpointTime:     e.LastCheckpointTime,
					FraudProver:            e.FraudProver.Hex(),
					TrophyToken:            tm.TrophyToken,
					Sponsor:                tm.Sponsor,
					OffchainGrant:          tm.OffchainGrant,
					RedeemURL:              tm.RedeemURL,
					IsRedTeamTarget:        tm.IsRedTeamTarget,
					Rung:                   tm.Rung,
				})
			}
		}
	}

	iip64 := snap.IIP64Contracts
	if iip64.Create2Deployer == "" {
		iip64 = canonicalIIP64Contracts()
	}
	activeCanaryID := liveActiveCanaryID
	canarySlain := liveCanarySlain
	if !hasLiveCanaryData {
		activeCanaryID = snap.ActiveCanaryID
		canarySlain = snap.CanaryEpochsSlain
	}

	return &networkSnapshot{
		HubHeight:         hubH,
		Subnet9001Height:  s9001H,
		Subnet9002Height:  s9002H,
		Subnet9003Height:  s9003H,
		Bootstrapped:      snap.Bootstrapped,
		Contracts:         snap.Contracts,
		IIP64Contracts:    iip64,
		ActiveCanaryID:    activeCanaryID,
		CanaryEpochsSlain: canarySlain,
		Actors:            snap.Actors,
		Suites:            suites,
		Vaults:            vaults,
		Subnets:           subnets,
		BootstrapTxs:      snap.BootstrapTxs,
		RecentActivity:    snap.RecentActivity,
	}, nil
}

func (a *apiServer) buildNetworkPayload(ctx context.Context, r *http.Request) (map[string]any, error) {
	ns, err := a.collectNetworkSnapshot(ctx, r)
	if err != nil {
		return nil, err
	}

	host := a.stack.cfg.PublicHost
	if host == "" {
		h := r.Host
		if hp, _, err := net.SplitHostPort(h); err == nil && hp != "" {
			host = hp
		} else if h != "" {
			host = h
		} else {
			host = "127.0.0.1"
		}
	}

	rpcURLs := map[string]string{
		"hub":        fmt.Sprintf("http://%s:%d", host, a.stack.cfg.HubRPCPort),
		"subnet9001": fmt.Sprintf("http://%s:%d", host, a.stack.cfg.Subnet9001RPCPort),
		"subnet9002": fmt.Sprintf("http://%s:%d", host, a.stack.cfg.Subnet9002RPCPort),
		"subnet9003": fmt.Sprintf("http://%s:%d", host, a.stack.cfg.Subnet9003RPCPort),
	}
	if base := strings.TrimRight(a.stack.cfg.PublicBaseURL, "/"); base != "" {
		rpcURLs = map[string]string{
			"hub":        base + "/rpc",
			"subnet9001": base + "/rpc/subnet-9001",
			"subnet9002": base + "/rpc/subnet-9002",
			"subnet9003": base + "/rpc/subnet-9003",
		}
	}

	return map[string]any{
		"ok":                    true,
		"name":                  "BunkerNet v2",
		"chainId":               4691,
		"evmChainId":            4691,
		"nativeChainId":         3,
		"hubHeight":             ns.HubHeight,
		"subnet9001Height":      ns.Subnet9001Height,
		"subnet9002Height":      ns.Subnet9002Height,
		"subnet9003Height":      ns.Subnet9003Height,
		"blockIntervalSec":      a.stack.cfg.BlockInterval.Seconds(),
		"checkpointIntervalSec": a.stack.cfg.CheckpointInterval.Seconds(),
		"uptimeSec":             int64(time.Since(a.stack.startedAt).Seconds()),
		"bootstrapped":          ns.Bootstrapped,
		"relayerEnabled":        true,
		"cipherAccountFactory":  ns.Contracts.CipherAccountFactory,
		"activeCanaryId":        ns.ActiveCanaryID,
		"canaryEpochsSlain":     ns.CanaryEpochsSlain,
		"rpcUrls":               rpcURLs,
		"precompiles": map[string]string{
			"cipherRegistry":    bunkernet.AddrCipherRegistry.Hex(),
			"bountyVault":       bunkernet.AddrBountyVault.Hex(),
			"sandbox":           bunkernet.AddrSandbox.Hex(),
			"pqVerifier":        bunkernet.AddrPQVerifier.Hex(),
			"disabledAlgOracle": common.HexToAddress("0x000000000000000000000000000000000064000C").Hex(),
			"burnSink":          bunkernet.AddrBurnSink.Hex(),
		},
		"iip64Contracts": ns.IIP64Contracts,
		"contracts":      ns.Contracts,
		"actors":         ns.Actors,
		"suites":         ns.Suites,
		"schemes":        ns.Suites,
		"vaults":         ns.Vaults,
		"subnets":        ns.Subnets,
		"bootstrapTxs":   ns.BootstrapTxs,
		"recentActivity": ns.RecentActivity,
		"pouw":           a.pouwSummary(),
	}, nil
}

func (a *apiServer) pouwSummary() map[string]any {
	if a.stack == nil || a.stack.pouw == nil {
		return nil
	}
	st := a.stack.pouw.StatusPayload()
	return map[string]any{
		"supplySchedule": st["supplySchedule"],
		"activeTier":     st["activeTier"],
		"crackedTiers":   st["crackedTiers"],
		"totalMiners":    st["totalMiners"],
		"topMiners":      st["topMiners"],
	}
}

func (a *apiServer) handlePoUWStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use GET"})
		return
	}
	if a.stack.pouw == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "PoUW engine initializing"})
		return
	}
	writeJSON(w, http.StatusOK, a.stack.pouw.StatusPayload())
}

func (a *apiServer) handlePoUWLeaderboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use GET"})
		return
	}
	if a.stack.pouw == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "PoUW engine initializing"})
		return
	}
	limit := 50
	if q := strings.TrimSpace(r.URL.Query().Get("limit")); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			limit = n
		}
	}
	writeJSON(w, http.StatusOK, a.stack.pouw.LeaderboardPayload(limit))
}

func (a *apiServer) handlePoUWSubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use POST"})
		return
	}
	if a.stack.pouw == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "PoUW engine initializing"})
		return
	}
	var req PoUWSubmitRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 128*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body"})
		return
	}
	res, code, err := a.stack.pouw.VerifyAndSubmit(r.Context(), req, clientIP(r), false)
	if err != nil {
		writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *apiServer) handlePoUWSubmitBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use POST"})
		return
	}
	if a.stack.pouw == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "PoUW engine initializing"})
		return
	}
	var req PoUWBatchSubmitRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body"})
		return
	}
	res, code, err := a.stack.pouw.VerifyAndSubmitBatch(r.Context(), req, clientIP(r))
	if err != nil {
		writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, code, res)
}

func (a *apiServer) handlePoUWCommitKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use POST"})
		return
	}
	if a.stack.pouw == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "PoUW engine initializing"})
		return
	}
	var req PoUWCommitKeyRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body"})
		return
	}
	res, code, err := a.stack.pouw.CommitDirectKey(req)
	if err != nil {
		writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, code, res)
}

func (a *apiServer) handlePoUWRevealKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use POST"})
		return
	}
	if a.stack.pouw == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "PoUW engine initializing"})
		return
	}
	var req PoUWRevealKeyRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body"})
		return
	}
	res, code, err := a.stack.pouw.RevealDirectKey(r.Context(), req)
	if err != nil {
		writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, code, res)
}

type faucetRequest struct {
	Address string             `json:"address"`
	Chain   string             `json:"chain"`
	PoUW    *PoUWSubmitRequest `json:"pouw,omitempty"`
	// Also accept flat PoUW fields directly
	TierID        string             `json:"tierId,omitempty"`
	WalkNonce     string             `json:"walkNonce,omitempty"`
	Steps         uint64             `json:"steps,omitempty"`
	EndA          string             `json:"endA,omitempty"`
	EndB          string             `json:"endB,omitempty"`
	EndX          string             `json:"endX,omitempty"`
	EndY          string             `json:"endY,omitempty"`
	CkptRoot      string             `json:"ckptRoot,omitempty"`
	SegmentProofs []PoUWSegmentProof `json:"segmentProofs,omitempty"`
}

func (a *apiServer) handleFaucet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use POST"})
		return
	}
	var req faucetRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body"})
		return
	}
	if !common.IsHexAddress(req.Address) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid 0x Ethereum address"})
		return
	}

	var pouwReq PoUWSubmitRequest
	if req.PoUW != nil {
		pouwReq = *req.PoUW
	} else if req.WalkNonce != "" && req.Steps > 0 {
		pouwReq = PoUWSubmitRequest{
			TierID:        req.TierID,
			WalkNonce:     req.WalkNonce,
			Steps:         req.Steps,
			EndA:          req.EndA,
			EndB:          req.EndB,
			EndX:          req.EndX,
			EndY:          req.EndY,
			CkptRoot:      req.CkptRoot,
			SegmentProofs: req.SegmentProofs,
		}
	} else {
		base := a.publicAPIBase(r)
		writeJSON(w, http.StatusPreconditionRequired, map[string]any{
			"ok":          false,
			"error":       "PoUW share required: BPQ test fuel is minted by submitting a quick Pollard's Rho Distinguished Point on the active classical curve.",
			"statusUrl":   base + "/api/pouw/status",
			"cliQuickCmd": fmt.Sprintf("curl -sL %s/api/pouw/miner.py | python3 - --wallet %s --once", base, req.Address),
		})
		return
	}

	pouwReq.Miner = req.Address
	if req.Chain != "" {
		pouwReq.Chain = req.Chain
	}
	res, code, err := a.stack.pouw.VerifyAndSubmit(r.Context(), pouwReq, clientIP(r), true)
	if err != nil {
		writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"txHash":        res.TxHash,
		"amount":        res.MintedBPQ,
		"mintedBpq":     res.MintedBPQ,
		"shareType":     res.ShareType,
		"zeroBits":      res.ZeroBits,
		"verifiedSteps": res.VerifiedSteps,
		"tierId":        res.TierID,
		"tierCracked":   res.TierCracked,
		"crackedRecord": res.CrackedRecord,
		"chain":         res.Chain,
		"address":       res.Miner,
		"blockNumber":   res.BlockNumber,
	})
}

type relayCipherTxRequest struct {
	To       string `json:"to"`
	Data     string `json:"data"`
	ValueRau string `json:"valueRau"`
}

func (a *apiServer) handleRelayCipherTx(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use POST"})
		return
	}
	var req relayCipherTxRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body"})
		return
	}
	if !common.IsHexAddress(req.To) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid target address"})
		return
	}
	if req.ValueRau != "" && req.ValueRau != "0" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "sponsored relayer only permits zero-value calls"})
		return
	}
	dataHex := strings.TrimPrefix(strings.TrimSpace(req.Data), "0x")
	callData, err := hex.DecodeString(dataHex)
	if err != nil || len(callData) < 4 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid calldata hex"})
		return
	}

	// Rate-limit per IP: max 10 sponsored relay calls / 60s
	now := time.Now()
	ip := clientIP(r)
	a.relayMu.Lock()
	recent := a.relayByIP[ip][:0]
	for _, ts := range a.relayByIP[ip] {
		if now.Sub(ts) < 60*time.Second {
			recent = append(recent, ts)
		}
	}
	if len(recent) >= 10 {
		a.relayByIP[ip] = recent
		a.relayMu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "relayer rate-limited (max 10 req/min)"})
		return
	}
	a.relayByIP[ip] = append(recent, now)
	a.relayMu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	toAddr := common.HexToAddress(req.To)
	snap := a.stack.state.Snapshot()
	factoryAddr := common.HexToAddress(snap.Contracts.CipherAccountFactory)

	// Scope sponsored relayer strictly to CipherAccountFactory or deployed EIP-1167 clones.
	allowed := toAddr == factoryAddr && factoryAddr != (common.Address{})
	if !allowed {
		code, err := a.stack.hub.client.Eth.CodeAt(ctx, toAddr, nil)
		if err == nil && len(code) == 45 && bytes.HasPrefix(code, []byte{0x36, 0x3d, 0x3d, 0x37, 0x3d, 0x3d, 0x3d, 0x36, 0x3d, 0x73}) {
			allowed = true
		}
	}
	if !allowed {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "target not permitted for sponsored relayer (must be CipherAccountFactory or PluggableCipherAccount clone)"})
		return
	}

	a.stack.relayTxMu.Lock()
	rcpt, err := a.stack.hub.client.SendTx(ctx, a.stack.keys.Relayer, &toAddr, big.NewInt(0), 15_000_000, callData)
	a.stack.relayTxMu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": fmt.Sprintf("relay tx failed: %v", err)})
		return
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":          false,
			"error":       "relayed transaction reverted on-chain",
			"txHash":      rcpt.TxHash.Hex(),
			"blockNumber": fmt.Sprintf("0x%x", rcpt.BlockNumber.Uint64()),
			"gasUsed":     fmt.Sprintf("0x%x", rcpt.GasUsed),
		})
		return
	}

	var accountAddress string
	if toAddr == factoryAddr {
		evID := bnaccount.FactoryABI.Events["AccountCreated"].ID
		evKeyID := bnaccount.FactoryABI.Events["AccountCreatedWithKeyId"].ID
		for _, lg := range rcpt.Logs {
			if lg.Address == factoryAddr && len(lg.Topics) >= 2 && (lg.Topics[0] == evID || lg.Topics[0] == evKeyID) {
				accountAddress = common.BytesToAddress(lg.Topics[1].Bytes()).Hex()
				break
			}
		}
	}

	a.stack.state.AddActivity(ActivityItem{
		Timestamp:   time.Now().UnixMilli(),
		Chain:       "hub",
		Kind:        "relayCipherTx",
		Summary:     fmt.Sprintf("Sponsored relay tx to %s", toAddr.Hex()),
		TxHash:      rcpt.TxHash.Hex(),
		BlockNumber: rcpt.BlockNumber.Uint64(),
		GasUsed:     rcpt.GasUsed,
	})

	resp := map[string]any{
		"ok":          true,
		"txHash":      rcpt.TxHash.Hex(),
		"blockNumber": fmt.Sprintf("0x%x", rcpt.BlockNumber.Uint64()),
		"gasUsed":     fmt.Sprintf("0x%x", rcpt.GasUsed),
	}
	if accountAddress != "" {
		resp["accountAddress"] = accountAddress
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *apiServer) makeRPCProxy(targetFn func() string) http.HandlerFunc {
	client := &http.Client{Timeout: 30 * time.Second}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "use POST"})
			return
		}
		targetURL := targetFn()
		if targetURL == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "chain RPC unavailable"})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "failed to read request body"})
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL, bytes.NewReader(body))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}
}
