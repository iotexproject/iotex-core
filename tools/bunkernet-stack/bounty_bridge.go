// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"crypto/mlkem"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/crypto/hkdf"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/bountybridge"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

type persistedBountyBridgeKeys struct {
	FROSTDealerSeedHex string `json:"frostDealerSeedHex"`
	MLKEM768SeedHex    string `json:"mlkem768SeedHex"`
}

type bountyBridgeRuntime struct {
	zcashRegistryAddr   common.Address
	zcashNetwork        string
	equihashN           uint32
	equihashK           uint32
	minDifficultyBits   uint32
	vault               *bountybridge.ZcashCLTVVault
	frostGroupPubKey    []byte
	frostMlkem768EncapK []byte
	localFROSTKeys      *bountybridge.FROSTKeySet
	localMLKEMDecapKey  *mlkem.DecapsulationKey768
}

func parseZcashNetworkSettings(netStr, nBitsOverride string) (string, bountybridge.ZcashNetwork, uint32, uint32, uint32, error) {
	norm := strings.ToLower(strings.TrimSpace(netStr))
	if norm == "" {
		norm = "testnet"
	}
	var (
		net       bountybridge.ZcashNetwork
		eqN, eqK  uint32
		defaultNB uint32
	)
	switch norm {
	case "mainnet":
		net = bountybridge.ZcashMainnet
		eqN, eqK = 200, 9
		defaultNB = bountybridge.ZcashMainnetGenesisNBits
	case "testnet":
		net = bountybridge.ZcashTestnet
		eqN, eqK = 200, 9
		defaultNB = bountybridge.ZcashRegtestNBits
	case "regtest":
		net = bountybridge.ZcashTestnet
		eqN, eqK = 48, 5
		defaultNB = bountybridge.ZcashRegtestEasyNBits
	default:
		return "", 0, 0, 0, 0, fmt.Errorf("unsupported zcash-network %q (expected mainnet, testnet, or regtest)", netStr)
	}
	nBits := defaultNB
	if s := strings.TrimSpace(nBitsOverride); s != "" {
		u, err := strconv.ParseUint(s, 0, 32)
		if err != nil || u == 0 {
			return "", 0, 0, 0, 0, fmt.Errorf("invalid zcash-min-difficulty-bits %q: %w", s, err)
		}
		nBits = uint32(u)
	}
	return norm, net, eqN, eqK, nBits, nil
}

func loadOrCreateBountyBridgeKeys(dataDir string) (*bountybridge.FROSTKeySet, *mlkem.DecapsulationKey768, []byte, error) {
	path := filepath.Join(dataDir, "bounty-bridge-keys.json")
	var pk persistedBountyBridgeKeys

	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &pk); err != nil {
			return nil, nil, nil, fmt.Errorf("parse %s: %w", path, err)
		}
	} else if os.IsNotExist(err) {
		frostSeed, err := randomBytes(64)
		if err != nil {
			return nil, nil, nil, err
		}
		mlkemSeed, err := randomBytes(bountybridge.MLKEM768SeedBytes)
		if err != nil {
			return nil, nil, nil, err
		}
		pk.FROSTDealerSeedHex = hex.EncodeToString(frostSeed)
		pk.MLKEM768SeedHex = hex.EncodeToString(mlkemSeed)
		enc, err := json.MarshalIndent(pk, "", "  ")
		if err != nil {
			return nil, nil, nil, err
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, enc, 0o600); err != nil {
			return nil, nil, nil, fmt.Errorf("write %s: %w", tmp, err)
		}
		if err := os.Rename(tmp, path); err != nil {
			return nil, nil, nil, fmt.Errorf("rename %s: %w", path, err)
		}
	} else {
		return nil, nil, nil, fmt.Errorf("read %s: %w", path, err)
	}

	frostSeed, err := hex.DecodeString(pk.FROSTDealerSeedHex)
	if err != nil || len(frostSeed) < 32 {
		return nil, nil, nil, fmt.Errorf("invalid frostDealerSeedHex in %s", path)
	}
	mlkemSeed, err := hex.DecodeString(pk.MLKEM768SeedHex)
	if err != nil || len(mlkemSeed) != bountybridge.MLKEM768SeedBytes {
		return nil, nil, nil, fmt.Errorf("invalid mlkem768SeedHex in %s", path)
	}

	frostStream := hkdf.New(sha256.New, frostSeed, []byte("bunkernet-frost-2of3-keygen-v1"), nil)
	frostKeys, err := bountybridge.GenerateFROSTKeySet(2, 3, frostStream)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("generate FROST 2-of-3 keys: %w", err)
	}
	mlkemDK, mlkemEK, err := bountybridge.GenerateMLKEM768KeyPair(mlkemSeed)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("generate ML-KEM-768 keys: %w", err)
	}
	return frostKeys, mlkemDK, mlkemEK, nil
}

func decodeOptionalHexOverride(rawHex string, expectedLen int, label string) ([]byte, error) {
	s := strings.TrimSpace(rawHex)
	if s == "" {
		return nil, nil
	}
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("decode %s hex: %w", label, err)
	}
	if len(b) != expectedLen {
		return nil, fmt.Errorf("%s must be %d bytes, got %d", label, expectedLen, len(b))
	}
	return b, nil
}

// ensureBountyBridgeIfEnabled is a strict no-op when cfg.EnableBountyBridge is false
// (the default Launch mode). When enabled, it loads/creates FROST 2-of-3 + ML-KEM-768
// keys and idempotently deploys ZcashBountyRegistry on BunkerNet Hub.
func (s *bunkerStack) ensureBountyBridgeIfEnabled(ctx context.Context) error {
	if !s.cfg.EnableBountyBridge {
		return nil
	}
	if s.hub == nil || s.hub.client == nil {
		return fmt.Errorf("hub RPC client not initialized")
	}

	normNet, zecNet, eqN, eqK, minBits, err := parseZcashNetworkSettings(s.cfg.ZcashNetwork, s.cfg.ZcashMinDifficultyBits)
	if err != nil {
		return err
	}
	expiry := uint32(3_500_000)
	if s.cfg.ZcashVaultExpiryHeight > 0 {
		expiry = uint32(s.cfg.ZcashVaultExpiryHeight)
	}

	frostKeys, mlkemDK, mlkemEK, err := loadOrCreateBountyBridgeKeys(s.cfg.DataDir)
	if err != nil {
		return err
	}
	groupPK := append([]byte(nil), frostKeys.GroupPubKey33[:]...)
	if overPK, err := decodeOptionalHexOverride(s.cfg.FROSTGroupPubKeyHex, 33, "FROST group pubkey"); err != nil {
		return err
	} else if len(overPK) == 33 {
		groupPK = overPK
	}
	encapKey := append([]byte(nil), mlkemEK...)
	if overEK, err := decodeOptionalHexOverride(s.cfg.FROSTMLKEM768EncapKeyHx, bountybridge.MLKEM768EncapKeyBytes, "ML-KEM-768 encap key"); err != nil {
		return err
	} else if len(overEK) == bountybridge.MLKEM768EncapKeyBytes {
		encapKey = overEK
	}

	sponsorRefundPK := crypto.CompressPubkey(&s.keys.Deployer.PublicKey)
	vault, err := bountybridge.NewZcashCLTVVault(zecNet, groupPK, sponsorRefundPK, expiry)
	if err != nil {
		return fmt.Errorf("build Zcash CLTV P2SH vault: %w", err)
	}

	snap := s.state.Snapshot()
	if snap.Contracts.LightClientRegistry == "" {
		return fmt.Errorf("LightClientRegistry not bootstrapped on Hub")
	}
	lcRegAddr := common.HexToAddress(snap.Contracts.LightClientRegistry)

	var zecRegAddr common.Address
	alreadyDeployed := false
	if snap.Contracts.ZcashBountyRegistry != "" {
		cand := common.HexToAddress(snap.Contracts.ZcashBountyRegistry)
		if code, cErr := s.hub.client.Eth.CodeAt(ctx, cand, nil); cErr == nil && len(code) > 0 {
			zecRegAddr = cand
			alreadyDeployed = true
		}
	}

	if !alreadyDeployed {
		s.deployerMu.Lock()
		addr, rcpt, dErr := bountybridge.DeployZcashBountyRegistry(
			ctx,
			s.hub.client,
			s.keys.Deployer,
			lcRegAddr,
			eqN,
			eqK,
			minBits,
			vault.ScriptHash20,
			groupPK,
			encapKey,
		)
		s.deployerMu.Unlock()
		if dErr != nil {
			return fmt.Errorf("deploy ZcashBountyRegistry on Hub: %w", dErr)
		}
		zecRegAddr = addr
		if err := s.state.Update(func(st *StackState) {
			st.Contracts.ZcashBountyRegistry = zecRegAddr.Hex()
			if st.BootstrapTxs == nil {
				st.BootstrapTxs = make(map[string]string)
			}
			st.BootstrapTxs["deployZcashBountyRegistry"] = rcpt.TxHash.Hex()
		}); err != nil {
			return fmt.Errorf("persist ZcashBountyRegistry state: %w", err)
		}
		log.Printf("[bounty-bridge] deployed ZcashBountyRegistry=%s (tx=%s, vault=%s, network=%s, equihash=%d/%d)",
			zecRegAddr.Hex(), rcpt.TxHash.Hex(), vault.P2SHAddress, normNet, eqN, eqK)
	} else {
		log.Printf("[bounty-bridge] verified existing ZcashBountyRegistry=%s (vault=%s, network=%s)",
			zecRegAddr.Hex(), vault.P2SHAddress, normNet)
	}

	s.bountyBridge = &bountyBridgeRuntime{
		zcashRegistryAddr:   zecRegAddr,
		zcashNetwork:        normNet,
		equihashN:           eqN,
		equihashK:           eqK,
		minDifficultyBits:   minBits,
		vault:               vault,
		frostGroupPubKey:    groupPK,
		frostMlkem768EncapK: encapKey,
		localFROSTKeys:      frostKeys,
		localMLKEMDecapKey:  mlkemDK,
	}
	return nil
}

type iotexEscrowStatusItem struct {
	EscrowID               string `json:"escrowId"`
	Sponsor                string `json:"sponsor"`
	Token                  string `json:"token"`
	IsNativeIOTX           bool   `json:"isNativeIotx"`
	Amount                 string `json:"amount"`
	TargetKind             uint8  `json:"targetKind"`
	TargetID               string `json:"targetId"`
	PinnedVerifierCodeHash string `json:"pinnedVerifierCodeHash"`
	ExpiryTimestamp        uint64 `json:"expiryTimestamp"`
	Status                 string `json:"status"`
	WinnerOnBunker         string `json:"winnerOnBunker,omitempty"`
	PayoutRecipient        string `json:"payoutRecipient,omitempty"`
	BrokenHubBlock         uint64 `json:"brokenHubBlock,omitempty"`
}

type zcashDepositStatusItem struct {
	DepositID              string `json:"depositId"`
	ZcashBlockHash         string `json:"zcashBlockHash"`
	ZcashTxid              string `json:"zcashTxid"`
	DepositVoutIdx         uint32 `json:"depositVoutIdx"`
	Zatoshis               uint64 `json:"zatoshis"`
	TargetKind             uint8  `json:"targetKind"`
	TargetID               string `json:"targetId"`
	PinnedVerifierCodeHash string `json:"pinnedVerifierCodeHash"`
	HubBlockNumber         uint64 `json:"hubBlockNumber"`
	VerifyGas              uint64 `json:"verifyGas"`
}

type zcashPayoutStatusItem struct {
	ClaimID                string `json:"claimId"`
	TargetKind             uint8  `json:"targetKind"`
	TargetID               string `json:"targetId"`
	PinnedVerifierCodeHash string `json:"pinnedVerifierCodeHash"`
	Winner                 string `json:"winner"`
	BrokenHubBlock         uint64 `json:"brokenHubBlock"`
	Zatoshis               uint64 `json:"zatoshis"`
	Settled                bool   `json:"settled"`
	ZcashShieldedTxOrOpID  string `json:"zcashShieldedTxOrOpId,omitempty"`
	FROSTSignatureHex      string `json:"frostSignatureHex,omitempty"`
}

func (a *apiServer) handleBountyBridgeStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if a.stack == nil || !a.stack.cfg.EnableBountyBridge {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "enabled": false, "error": "bounty bridge disabled"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	s := a.stack
	rt := s.bountyBridge
	hubHeight := chainBlockHeight(ctx, s.hub)

	// 1. Channel 1: Origin IoTeX BunkerBountyEscrow status.
	originConfigured := strings.TrimSpace(s.cfg.IoTeXOriginRPCURL) != "" &&
		common.IsHexAddress(strings.TrimSpace(s.cfg.IoTeXBountyEscrowAddr))
	var (
		escrowAddrHex    string
		activeIoTeX      = make([]iotexEscrowStatusItem, 0)
		settledIoTeX     = make([]iotexEscrowStatusItem, 0)
		originTotalCount int
		originQueryError string
	)
	if common.IsHexAddress(strings.TrimSpace(s.cfg.IoTeXBountyEscrowAddr)) {
		escrowAddrHex = common.HexToAddress(strings.TrimSpace(s.cfg.IoTeXBountyEscrowAddr)).Hex()
	}
	if originConfigured {
		escrowAddr := common.HexToAddress(escrowAddrHex)
		origCli, err := subnet.DialRPC(ctx, strings.TrimSpace(s.cfg.IoTeXOriginRPCURL))
		if err != nil {
			originQueryError = err.Error()
		} else {
			escrows, fErr := bountybridge.FetchAllOriginEscrows(ctx, origCli, escrowAddr)
			origCli.Close()
			if fErr != nil {
				originQueryError = fErr.Error()
			} else {
				originTotalCount = len(escrows)
				for _, e := range escrows {
					status := "ACTIVE"
					if e.Claimed {
						status = "SETTLED"
					} else if e.Refunded {
						status = "REFUNDED"
					}
					item := iotexEscrowStatusItem{
						EscrowID:               e.EscrowID.String(),
						Sponsor:                e.Sponsor.Hex(),
						Token:                  e.Token.Hex(),
						IsNativeIOTX:           e.Token == (common.Address{}),
						Amount:                 e.Amount.String(),
						TargetKind:             e.TargetKind,
						TargetID:               fmt.Sprintf("0x%04x", e.TargetID),
						PinnedVerifierCodeHash: e.PinnedVerifierCodeHash.Hex(),
						ExpiryTimestamp:        e.ExpiryTimestamp,
						Status:                 status,
						BrokenHubBlock:         e.BrokenHubBlock,
					}
					if e.WinnerOnBunker != (common.Address{}) {
						item.WinnerOnBunker = e.WinnerOnBunker.Hex()
					}
					if e.PayoutRecipient != (common.Address{}) {
						item.PayoutRecipient = e.PayoutRecipient.Hex()
					}
					if e.Claimed {
						settledIoTeX = append(settledIoTeX, item)
					} else if !e.Refunded {
						activeIoTeX = append(activeIoTeX, item)
					}
				}
			}
		}
	}

	iotexSection := map[string]any{
		"configured":         originConfigured,
		"originRpcUrl":       strings.TrimSpace(s.cfg.IoTeXOriginRPCURL),
		"bunkerBountyEscrow": escrowAddrHex,
		"pqPrecompile":       "0x000000000000000000000000000000000064000B",
		"totalEscrows":       originTotalCount,
		"activeBounties":     activeIoTeX,
		"settledPayouts":     settledIoTeX,
	}
	if originQueryError != "" {
		iotexSection["queryError"] = originQueryError
	}

	// 2. Channel 2: Zcash RV64IM SPV Light Client & 2-of-3 FROST Shielded Payout status.
	activeZcashDeposits := make([]zcashDepositStatusItem, 0)
	pendingZcashClaims := make([]zcashPayoutStatusItem, 0)
	settledZcashPayouts := make([]zcashPayoutStatusItem, 0)
	zcashSection := map[string]any{
		"bootstrapped": rt != nil && rt.zcashRegistryAddr != (common.Address{}),
	}

	if rt != nil && rt.zcashRegistryAddr != (common.Address{}) {
		claimedTargets := make(map[string]bool)
		if claims, err := bountybridge.FetchAllZcashClaims(ctx, s.hub.client, rt.zcashRegistryAddr); err == nil {
			for _, c := range claims {
				tk := fmt.Sprintf("%d:%d:%s", c.TargetKind, c.TargetID, c.PinnedVerifierCodeHash.Hex())
				claimedTargets[tk] = c.Settled
				item := zcashPayoutStatusItem{
					ClaimID:                c.ClaimID.String(),
					TargetKind:             c.TargetKind,
					TargetID:               fmt.Sprintf("0x%04x", c.TargetID),
					PinnedVerifierCodeHash: c.PinnedVerifierCodeHash.Hex(),
					Winner:                 c.Winner.Hex(),
					BrokenHubBlock:         c.BrokenHubBlock,
					Zatoshis:               c.Zatoshis,
					Settled:                c.Settled,
				}
				if c.ZcashShieldedTxOrOpID != (common.Hash{}) {
					item.ZcashShieldedTxOrOpID = c.ZcashShieldedTxOrOpID.Hex()
				}
				if len(c.FrostSignature) > 0 {
					item.FROSTSignatureHex = "0x" + hex.EncodeToString(c.FrostSignature)
				}
				if c.Settled {
					settledZcashPayouts = append(settledZcashPayouts, item)
				} else {
					pendingZcashClaims = append(pendingZcashClaims, item)
				}
			}
		}

		totalDeposits := 0
		if deposits, err := bountybridge.FetchAllZcashDeposits(ctx, s.hub.client, rt.zcashRegistryAddr); err == nil {
			totalDeposits = len(deposits)
			for _, d := range deposits {
				tk := fmt.Sprintf("%d:%d:%s", d.TargetKind, d.TargetID, d.PinnedVerifierCodeHash.Hex())
				if claimedTargets[tk] {
					continue
				}
				activeZcashDeposits = append(activeZcashDeposits, zcashDepositStatusItem{
					DepositID:              d.DepositID.String(),
					ZcashBlockHash:         d.ZcashBlockHash.Hex(),
					ZcashTxid:              d.ZcashTxid.Hex(),
					DepositVoutIdx:         d.DepositVoutIdx,
					Zatoshis:               d.Zatoshis,
					TargetKind:             d.TargetKind,
					TargetID:               fmt.Sprintf("0x%04x", d.TargetID),
					PinnedVerifierCodeHash: d.PinnedVerifierCodeHash.Hex(),
					HubBlockNumber:         d.HubBlockNumber,
					VerifyGas:              d.VerifyGas,
				})
			}
		}

		spvCodeHash := crypto.Keccak256Hash(bountybridge.VerifyZcashSPVBin)
		zcashSection = map[string]any{
			"bootstrapped":          true,
			"zcashBountyRegistry":   rt.zcashRegistryAddr.Hex(),
			"rv64imSandbox":         "0x000000000000000000000000000000000067000C",
			"spvVerifierCodeHash":   spvCodeHash.Hex(),
			"spvVerifierBytes":      len(bountybridge.VerifyZcashSPVBin),
			"zcashNetwork":          rt.zcashNetwork,
			"equihashN":             rt.equihashN,
			"equihashK":             rt.equihashK,
			"minDifficultyBits":     fmt.Sprintf("0x%08x", rt.minDifficultyBits),
			"vaultP2shAddress":      rt.vault.P2SHAddress,
			"vaultP2shHash":         "0x" + hex.EncodeToString(rt.vault.ScriptHash20[:]),
			"vaultExpiryHeight":     rt.vault.ExpiryHeight,
			"frostThreshold":        "2-of-3",
			"frostGroupPubKey":      "0x" + hex.EncodeToString(rt.frostGroupPubKey),
			"frostMlkem768EncapKey": "0x" + hex.EncodeToString(rt.frostMlkem768EncapK),
			"zcashRpcConfigured":    strings.TrimSpace(s.cfg.ZcashRPCURL) != "",
			"totalDeposits":         totalDeposits,
			"activeDeposits":        activeZcashDeposits,
			"pendingClaims":         pendingZcashClaims,
			"settledPayouts":        settledZcashPayouts,
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"enabled":          true,
		"hubChainId":       4691,
		"hubHeight":        hubHeight,
		"hubAnchorAlgId":   fmt.Sprintf("0x%04x", pqcrypto.AlgSLHDSASHA2192s),
		"hubAnchorAlgName": "SLH-DSA-SHA2-192s",
		"hubAnchorPubKey":  "0x" + hex.EncodeToString(s.keys.HubAnchorPK),
		"iotex":            iotexSection,
		"zcash":            zcashSection,
	})
}
