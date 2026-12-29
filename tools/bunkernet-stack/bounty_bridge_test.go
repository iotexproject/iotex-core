// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/bountybridge"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
)

func TestBountyBridgeFeatureFlagAndStatusAPI(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dataDir := t.TempDir()
	rk, err := loadOrCreateKeys(dataDir)
	r.NoError(err)
	st, err := loadStateStore(dataDir)
	r.NoError(err)

	hubFunds := map[common.Address]*big.Int{
		rk.DeployerAddr: unit.ConvertIotxToRau(100_000),
		rk.RelayerAddr:  unit.ConvertIotxToRau(20_000),
		rk.AliceAddr:    unit.ConvertIotxToRau(10_000),
	}
	hubChain, err := startPersistentChain(ctx, dataDir, chainSpec{
		Name:          "BunkerNet-Hub-BountyBridgeFlagTest",
		DirName:       "hub",
		NativeChainID: 3,
		EVMChainID:    4691,
		HTTPPort:      reserveFreeTCPPort(t),
		GRPCPort:      reserveFreeTCPPort(t),
		P2PPort:       reserveFreeTCPPort(t),
	}, hubFunds, 100*time.Millisecond)
	r.NoError(err)
	defer hubChain.Stop()

	// Seed LightClientRegistry in state so post-bootstrap hooks have a valid Hub registry address.
	lcRegAddr, _, err := hubChain.client.DeployContract(ctx, rk.Deployer, bnc.MustDecodeHex(bnc.LightClientRegistryBin), nil, 25_000_000)
	r.NoError(err)
	r.NoError(st.Update(func(s *StackState) {
		s.Bootstrapped = true
		s.Contracts.LightClientRegistry = lcRegAddr.Hex()
	}))

	// =========================================================================
	// 1. DEFAULT LAUNCH MODE (EnableBountyBridge = false): ZERO EXTRA CONTRACTS
	// =========================================================================
	disabledStack := &bunkerStack{
		cfg: stackConfig{
			DataDir:            dataDir,
			EnableBountyBridge: false,
		},
		startedAt: time.Now(),
		keys:      rk,
		state:     st,
		hub:       hubChain,
	}
	r.NoError(disabledStack.ensureBountyBridgeIfEnabled(ctx))
	r.Empty(st.Snapshot().Contracts.ZcashBountyRegistry, "default false mode must deploy zero extra contracts")
	_, statErr := os.Stat(filepath.Join(dataDir, "bounty-bridge-keys.json"))
	r.True(os.IsNotExist(statErr), "default false mode must not create bounty-bridge-keys.json")

	disabledAPI := newAPIServer(disabledStack)
	reqOff := httptest.NewRequest(http.MethodGet, "/api/bounty-bridge/status", nil)
	recOff := httptest.NewRecorder()
	disabledAPI.http.Handler.ServeHTTP(recOff, reqOff)
	r.Equal(http.StatusNotFound, recOff.Code, "bounty-bridge status endpoint must not be exposed when disabled")

	// =========================================================================
	// 2. ENABLED MODE (EnableBountyBridge = true): IDEMPOTENT DEPLOY & STATUS API
	// =========================================================================
	// Deploy BunkerBountyEscrow + lock 125 IOTX on a second chain role (reusing hubChain RPC as Origin RPC for status telemetry test).
	escrowAddr, _, err := bountybridge.DeployBunkerBountyEscrow(
		ctx,
		hubChain.client,
		rk.Deployer,
		4691,
		pqcrypto.AlgSLHDSASHA2192s,
		rk.HubAnchorPK,
	)
	r.NoError(err)
	_, _, err = bountybridge.CreateNativeBounty(
		ctx,
		hubChain.client,
		rk.Alice,
		escrowAddr,
		unit.ConvertIotxToRau(125),
		bountybridge.TargetKindCipherVault,
		0x8004,
		crypto.Keccak256Hash([]byte("cipher-0x8004-code")),
		uint64(time.Now().Unix()+7200),
	)
	r.NoError(err)

	enabledStack := &bunkerStack{
		cfg: stackConfig{
			DataDir:                dataDir,
			EnableBountyBridge:     true,
			IoTeXOriginRPCURL:      hubChain.rpcURL,
			IoTeXBountyEscrowAddr:  escrowAddr.Hex(),
			ZcashNetwork:           "regtest",
			ZcashVaultExpiryHeight: 3_500_000,
		},
		startedAt: time.Now(),
		keys:      rk,
		state:     st,
		hub:       hubChain,
	}
	r.NoError(enabledStack.ensureBountyBridgeIfEnabled(ctx))
	firstRegAddr := st.Snapshot().Contracts.ZcashBountyRegistry
	r.NotEmpty(firstRegAddr)

	// Calling ensureBountyBridgeIfEnabled a second time must be 100% idempotent (same contract + same FROST/ML-KEM keys).
	firstGroupPK := append([]byte(nil), enabledStack.bountyBridge.frostGroupPubKey...)
	r.NoError(enabledStack.ensureBountyBridgeIfEnabled(ctx))
	r.Equal(firstRegAddr, st.Snapshot().Contracts.ZcashBountyRegistry)
	r.Equal(firstGroupPK, enabledStack.bountyBridge.frostGroupPubKey)

	// Register one real RV64IM-verified Zcash bounty deposit into ZcashBountyRegistry.
	simZec := bountybridge.NewSimulatedZcashTestnet(enabledStack.bountyBridge.vault)
	targetHash := crypto.Keccak256Hash([]byte("subnet-0x9004-code"))
	_, _, zecTxid, zecVout, zecProof, err := simZec.MineBountyDepositTx(
		1_500_000_000, // 15 TAZ
		4691,
		bountybridge.TargetKindConsensusSubnet,
		0x9004,
		targetHash,
	)
	r.NoError(err)
	_, verifyGas, _, _, err := bountybridge.RegisterZcashBountyDeposit(
		ctx,
		hubChain.client,
		rk.Relayer,
		common.HexToAddress(firstRegAddr),
		zecTxid,
		zecVout,
		1_500_000_000,
		bountybridge.TargetKindConsensusSubnet,
		0x9004,
		targetHash,
		zecProof,
	)
	r.NoError(err)
	r.Greater(verifyGas, uint64(100_000))

	// Query GET /api/bounty-bridge/status and verify full payload.
	enabledAPI := newAPIServer(enabledStack)
	reqOn := httptest.NewRequest(http.MethodGet, "/api/bounty-bridge/status", nil)
	recOn := httptest.NewRecorder()
	enabledAPI.http.Handler.ServeHTTP(recOn, reqOn)
	r.Equal(http.StatusOK, recOn.Code)

	var resp struct {
		OK               bool   `json:"ok"`
		Enabled          bool   `json:"enabled"`
		HubChainID       uint64 `json:"hubChainId"`
		HubAnchorAlgID   string `json:"hubAnchorAlgId"`
		HubAnchorAlgName string `json:"hubAnchorAlgName"`
		HubAnchorPubKey  string `json:"hubAnchorPubKey"`
		IoTeX            struct {
			Configured         bool                    `json:"configured"`
			BunkerBountyEscrow string                  `json:"bunkerBountyEscrow"`
			TotalEscrows       int                     `json:"totalEscrows"`
			ActiveBounties     []iotexEscrowStatusItem `json:"activeBounties"`
		} `json:"iotex"`
		Zcash struct {
			Bootstrapped          bool                     `json:"bootstrapped"`
			ZcashBountyRegistry   string                   `json:"zcashBountyRegistry"`
			VaultP2SHAddress      string                   `json:"vaultP2shAddress"`
			FROSTGroupPubKey      string                   `json:"frostGroupPubKey"`
			FROSTMLKEM768EncapKey string                   `json:"frostMlkem768EncapKey"`
			TotalDeposits         int                      `json:"totalDeposits"`
			ActiveDeposits        []zcashDepositStatusItem `json:"activeDeposits"`
		} `json:"zcash"`
	}
	r.NoError(json.Unmarshal(recOn.Body.Bytes(), &resp))
	r.True(resp.OK)
	r.True(resp.Enabled)
	r.Equal(uint64(4691), resp.HubChainID)
	r.Equal("0x0012", resp.HubAnchorAlgID)
	r.Equal("SLH-DSA-SHA2-192s", resp.HubAnchorAlgName)
	r.Len(resp.HubAnchorPubKey, 2+96)
	r.True(resp.IoTeX.Configured)
	r.Equal(escrowAddr.Hex(), resp.IoTeX.BunkerBountyEscrow)
	r.Equal(1, resp.IoTeX.TotalEscrows)
	r.Len(resp.IoTeX.ActiveBounties, 1)
	r.Equal("0x8004", resp.IoTeX.ActiveBounties[0].TargetID)

	r.True(resp.Zcash.Bootstrapped)
	r.Equal(firstRegAddr, resp.Zcash.ZcashBountyRegistry)
	r.Equal(enabledStack.bountyBridge.vault.P2SHAddress, resp.Zcash.VaultP2SHAddress)
	r.Len(resp.Zcash.FROSTGroupPubKey, 2+66)
	r.Len(resp.Zcash.FROSTMLKEM768EncapKey, 2+2368)
	r.Equal(1, resp.Zcash.TotalDeposits)
	r.Len(resp.Zcash.ActiveDeposits, 1)
	r.Equal(uint64(1_500_000_000), resp.Zcash.ActiveDeposits[0].Zatoshis)
}
