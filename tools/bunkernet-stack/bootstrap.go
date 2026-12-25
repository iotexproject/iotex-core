// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	bnaccount "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

const (
	aliceXMSSHeight uint8 = 14 // 16,384 one-time WOTS leaves (~3.8 days at 20s checkpoint interval)
	bobXMSSHeight   uint8 = 8  // 256 one-time WOTS leaves
)

type sidecarCache struct {
	CMQ   subnet.CommitteeKeys `json:"cmq"`
	Alice subnet.CommitteeKeys `json:"alice"`
	Bob   subnet.CommitteeKeys `json:"bob"`
	Can   subnet.CommitteeKeys `json:"canary"`
}

func loadOrGenerateSidecarKeys(
	dataDir string,
	rk *RuntimeKeys,
	cmqPlugin *subnet.CompactMQPlugin,
	alicePlugin *subnet.WOTSQuorumPlugin,
	bobPlugin *subnet.WOTSQuorumPlugin,
	canaryPlugin *subnet.CanaryWeakPlugin,
) (*sidecarCache, error) {
	cachePath := filepath.Join(dataDir, "sidecar-keys.json")
	if raw, err := os.ReadFile(cachePath); err == nil {
		var sc sidecarCache
		if err := json.Unmarshal(raw, &sc); err == nil &&
			sc.CMQ.CommitteeRoot != (common.Hash{}) &&
			sc.Alice.CommitteeRoot != (common.Hash{}) &&
			sc.Bob.CommitteeRoot != (common.Hash{}) &&
			sc.Can.CommitteeRoot != (common.Hash{}) {
			log.Printf("[sidecar] loaded cached PQ committee keys from %s", cachePath)
			return &sc, nil
		}
	}

	t0 := time.Now()
	log.Printf("[sidecar] generating PQ committee keys (XMSS height=%d for 0x9002)...", alicePlugin.XMSSHeight)
	cmqKeys, err := cmqPlugin.KeyGen(rk.CompactMQSeed)
	if err != nil {
		return nil, fmt.Errorf("cmq keygen: %w", err)
	}
	aliceKeys, err := alicePlugin.KeyGen(rk.AliceSubnetSeed)
	if err != nil {
		return nil, fmt.Errorf("alice xmss keygen: %w", err)
	}
	bobKeys, err := bobPlugin.KeyGen(rk.BobSubnetSeed)
	if err != nil {
		return nil, fmt.Errorf("bob xmss keygen: %w", err)
	}
	canaryKeys, err := canaryPlugin.KeyGen(rk.CanarySeed)
	if err != nil {
		return nil, fmt.Errorf("canary keygen: %w", err)
	}
	sc := &sidecarCache{
		CMQ:   cmqKeys,
		Alice: aliceKeys,
		Bob:   bobKeys,
		Can:   canaryKeys,
	}
	if enc, err := json.Marshal(sc); err == nil {
		tmp := cachePath + ".tmp"
		if err := os.WriteFile(tmp, enc, 0o600); err == nil {
			_ = os.Rename(tmp, cachePath)
		}
	}
	log.Printf("[sidecar] generated PQ committee keys in %s", time.Since(t0).Round(time.Millisecond))
	return sc, nil
}

type pendingVault struct {
	schemeID   uint16
	name       string
	lock       uint64
	anchor     uint64
	pk         []byte
	corpusURI  string
	signPairFn func(da, db [32]byte) (sigA, sigB []byte, err error)
}

func (s *bunkerStack) isAlreadyBootstrapped(ctx context.Context) bool {
	snap := s.state.Snapshot()
	if !snap.Bootstrapped || snap.Contracts.LightClientRegistry == "" {
		return false
	}
	regAddr := common.HexToAddress(snap.Contracts.LightClientRegistry)
	code, err := s.hub.client.Eth.CodeAt(ctx, regAddr, nil)
	if err != nil || len(code) == 0 {
		return false
	}
	return true
}

func (s *bunkerStack) bootstrapIfNeeded(ctx context.Context) error {
	if s.isAlreadyBootstrapped(ctx) {
		snap := s.state.Snapshot()
		log.Printf("[bootstrap] existing persisted state verified (LightClientRegistry=%s, EscrowRouter=%s); skipping redeploy",
			snap.Contracts.LightClientRegistry, snap.Contracts.SubnetEscrowRouter)
		return nil
	}

	log.Printf("[bootstrap] starting fresh BunkerNet v2 Hub + Subnets bootstrap...")
	s.deployerMu.Lock()
	defer s.deployerMu.Unlock()

	hub := s.hub.client
	s9001 := s.subnet9001.client
	s9002 := s.subnet9002.client
	rk := s.keys
	hubChainID := hub.ChainID

	var (
		contracts     DeployedContracts
		schemes       []SchemeMeta
		bootstrapTxs  = make(map[string]string)
		subnetsMeta   = make(map[uint32]*SubnetMeta)
		pendingVaults []pendingVault
	)

	recordActivity := func(chain, kind, summary, txHash string, blk, gas uint64, subnetID, schemeID string) {
		s.state.AddActivity(ActivityItem{
			Timestamp:   time.Now().UnixMilli(),
			Chain:       chain,
			Kind:        kind,
			Summary:     summary,
			TxHash:      txHash,
			BlockNumber: blk,
			GasUsed:     gas,
			SubnetID:    subnetID,
			SchemeID:    schemeID,
		})
	}

	// =========================================================================
	// STEP 1: REGISTER COMMUNITY RV64IM CIPHERS INTO 0x670001 + RESERVE VAULTS
	// =========================================================================
	cipherRegAddr := bunkernet.AddrCipherRegistry
	vaultRegAddr := bunkernet.AddrBountyVault

	// 1a. Register 0x8000: ABC-WOTS-w16 (embedded in pkg/bunkernet/account)
	abcBin := bnaccount.ABCTemplateBytecode()
	regABCCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		abcBin,
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCSigSize),
		uint64(15_000_000),
		"name=ABC-WOTS-w16#bunkernet/wots-w16-abc",
	)
	if err != nil {
		return fmt.Errorf("pack registerArenaScheme(abc): %w", err)
	}
	rcpt, err := hub.SendTx(ctx, rk.Deployer, &cipherRegAddr, nil, 30_000_000, regABCCall)
	if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("register ABC-WOTS-w16 failed: err=%v status=%v", err, rcpt)
	}
	const abcSchemeID = uint16(0x8000)
	bootstrapTxs["registerABCWOTS"] = rcpt.TxHash.Hex()
	schemes = append(schemes, SchemeMeta{
		SchemeID:       abcSchemeID,
		ID:             fmt.Sprintf("0x%04x", abcSchemeID),
		Name:           "ABC-WOTS-w16",
		Family:         "Winternitz OTS (Browser Signer)",
		Kind:           uint8(bunkernet.Signature),
		MaxVerifyGas:   15_000_000,
		PubKeyMinBytes: bnaccount.ABCPubKeySize,
		PubKeyMaxBytes: bnaccount.ABCPubKeySize,
		SigMaxBytes:    bnaccount.ABCSigSize,
		CodeHash:       crypto.Keccak256Hash(abcBin).Hex(),
		MetadataURI:    "name=ABC-WOTS-w16#bunkernet/wots-w16-abc",
		RegisterTxHash: rcpt.TxHash.Hex(),
	})
	recordActivity("hub", "registerArenaScheme", "Registered 0x8000 ABC-WOTS-w16 (RV64IM)", rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "", "0x8000")
	log.Printf("[bootstrap] registered 0x8000 ABC-WOTS-w16 tx=%s", rcpt.TxHash.Hex())

	// 1b. Register Day-1 Arsenal RV64IM ciphers (0x8001..0x8006)
	day1, err := arsenal.Day1Arsenal()
	if err != nil {
		return fmt.Errorf("load Day1Arsenal: %w", err)
	}
	nextSchemeID := uint16(0x8001)
	for _, desc := range day1 {
		callData, err := bunkernet.PackRegistryCall(
			"registerArenaScheme",
			uint8(desc.Kind),
			desc.Code,
			desc.PubKeySize,
			desc.PubKeySize,
			desc.SigSize,
			desc.MaxVerifyGas,
			desc.MetadataURI,
		)
		if err != nil {
			return fmt.Errorf("pack register %s: %w", desc.Name, err)
		}
		rcpt, err := hub.SendTx(ctx, rk.Deployer, &cipherRegAddr, nil, 30_000_000, callData)
		if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
			return fmt.Errorf("register %s failed: err=%v", desc.Name, err)
		}
		sid := nextSchemeID
		nextSchemeID++
		schemes = append(schemes, SchemeMeta{
			SchemeID:       sid,
			ID:             fmt.Sprintf("0x%04x", sid),
			Name:           desc.Name,
			Family:         desc.Family,
			Kind:           uint8(desc.Kind),
			MaxVerifyGas:   desc.MaxVerifyGas,
			PubKeyMinBytes: desc.PubKeySize,
			PubKeyMaxBytes: desc.PubKeySize,
			SigMaxBytes:    desc.SigSize,
			CodeHash:       desc.CodeHash.Hex(),
			MetadataURI:    desc.MetadataURI,
			RegisterTxHash: rcpt.TxHash.Hex(),
		})
		recordActivity("hub", "registerArenaScheme", fmt.Sprintf("Registered 0x%04x %s (RV64IM)", sid, desc.Name), rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "", fmt.Sprintf("0x%04x", sid))
		log.Printf("[bootstrap] registered 0x%04x %s tx=%s", sid, desc.Name, rcpt.TxHash.Hex())

		// Reserve BountyVault challenge immediately so the 24-block anchor delay runs in parallel!
		descCopy := desc
		seed := append(append([]byte(nil), rk.ArsenalSeed...), []byte(":"+string(desc.ID))...)
		pk, err := descCopy.PublicKey(seed)
		if err != nil {
			return fmt.Errorf("arsenal pubkey %s: %w", desc.Name, err)
		}
		curBlk, err := hub.Eth.BlockNumber(ctx)
		if err != nil {
			return err
		}
		lock := curBlk + bunkernet.MinLockBlocks + 500
		cfgHash := bunkernet.ChallengeConfigHash(sid, rk.DeployerAddr, lock, bunkernet.SigEUFCMA, pk, nil)
		resvCall, err := bunkernet.PackVaultCall("reserveChallenge", cfgHash)
		if err != nil {
			return err
		}
		resvRcpt, err := hub.SendTx(ctx, rk.Deployer, &vaultRegAddr, nil, 5_000_000, resvCall)
		if err != nil || resvRcpt.Status != types.ReceiptStatusSuccessful {
			log.Printf("[bootstrap] warn: reserveChallenge(%s) failed: %v", desc.Name, err)
			continue
		}
		anchor := resvRcpt.BlockNumber.Uint64() + bunkernet.AnchorDelayBlocks
		pendingVaults = append(pendingVaults, pendingVault{
			schemeID:  sid,
			name:      desc.Name,
			lock:      lock,
			anchor:    anchor,
			pk:        pk,
			corpusURI: desc.CorpusURI,
			signPairFn: func(da, db [32]byte) ([]byte, []byte, error) {
				_, sa, sb, err := descCopy.SignSelfTests(seed, da, db)
				return sa, sb, err
			},
		})
	}

	// 1c. Also reserve a BountyVault challenge for native anchor 0x0012 (SLH-DSA-SHA2-192s)
	{
		slhPK, slhSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
		if err == nil {
			curBlk, _ := hub.Eth.BlockNumber(ctx)
			lock := curBlk + bunkernet.MinLockBlocks + 500
			cfgHash := bunkernet.ChallengeConfigHash(bunkernet.SchemeSLHDSA192s, rk.DeployerAddr, lock, bunkernet.SigEUFCMA, slhPK, nil)
			if resvCall, err := bunkernet.PackVaultCall("reserveChallenge", cfgHash); err == nil {
				if resvRcpt, err := hub.SendTx(ctx, rk.Deployer, &vaultRegAddr, nil, 5_000_000, resvCall); err == nil && resvRcpt.Status == types.ReceiptStatusSuccessful {
					anchor := resvRcpt.BlockNumber.Uint64() + bunkernet.AnchorDelayBlocks
					pendingVaults = append(pendingVaults, pendingVault{
						schemeID:  bunkernet.SchemeSLHDSA192s,
						name:      "SLH-DSA-SHA2-192s",
						lock:      lock,
						anchor:    anchor,
						pk:        slhPK,
						corpusURI: "native:SLH-DSA-SHA2-192s#fips205",
						signPairFn: func(da, db [32]byte) ([]byte, []byte, error) {
							sa, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, da[:], nil)
							if err != nil {
								return nil, nil, err
							}
							sb, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, db[:], nil)
							return sa, sb, err
						},
					})
				}
			}
		}
	}

	// =========================================================================
	// STEP 2: DEPLOY CANONICAL BUNKERNET HUB CONTRACTS
	// =========================================================================
	frameOpsAddr, rcpt, err := hub.DeployContract(ctx, rk.Deployer, pq.MustDecodeHex(pq.EIP8141FrameOpsBin), nil, 10_000_000)
	if err != nil {
		return fmt.Errorf("deploy EIP8141FrameOps: %w", err)
	}
	contracts.EIP8141FrameOps = frameOpsAddr.Hex()
	bootstrapTxs["deployFrameOps"] = rcpt.TxHash.Hex()

	adapterAddr, rcpt, err := hub.DeployContract(ctx, rk.Deployer, bnc.MustDecodeHex(bnc.BunkerNetProofVerifierAdapterBin), nil, 10_000_000)
	if err != nil {
		return fmt.Errorf("deploy BunkerNetProofVerifierAdapter: %w", err)
	}
	contracts.ProofVerifierAdapter = adapterAddr.Hex()
	bootstrapTxs["deployAdapter"] = rcpt.TxHash.Hex()

	acctABI := bnc.BunkerNetPQAccountABI()
	acctArgs, err := acctABI.Pack("", adapterAddr, frameOpsAddr)
	if err != nil {
		return err
	}
	acctImplAddr, rcpt, err := hub.DeployContract(ctx, rk.Deployer, append(bnc.MustDecodeHex(bnc.BunkerNetPQAccountBin), acctArgs...), nil, 15_000_000)
	if err != nil {
		return fmt.Errorf("deploy BunkerNetPQAccount: %w", err)
	}
	contracts.PQAccountImpl = acctImplAddr.Hex()
	bootstrapTxs["deployPQAccountImpl"] = rcpt.TxHash.Hex()

	registryAddr, rcpt, err := hub.DeployContract(ctx, rk.Deployer, bnc.MustDecodeHex(bnc.LightClientRegistryBin), nil, 25_000_000)
	if err != nil {
		return fmt.Errorf("deploy LightClientRegistry: %w", err)
	}
	contracts.LightClientRegistry = registryAddr.Hex()
	bootstrapTxs["deployLightClientRegistry"] = rcpt.TxHash.Hex()

	routerABI := bnc.SubnetEscrowRouterABI()
	routerArgs, err := routerABI.Pack("", registryAddr)
	if err != nil {
		return err
	}
	routerAddr, rcpt, err := hub.DeployContract(ctx, rk.Deployer, append(bnc.MustDecodeHex(bnc.SubnetEscrowRouterBin), routerArgs...), nil, 25_000_000)
	if err != nil {
		return fmt.Errorf("deploy SubnetEscrowRouter: %w", err)
	}
	contracts.SubnetEscrowRouter = routerAddr.Hex()
	bootstrapTxs["deploySubnetEscrowRouter"] = rcpt.TxHash.Hex()

	factoryAddr, rcpt, err := hub.DeployContract(ctx, rk.Deployer, bnaccount.FactoryBytecode, nil, 25_000_000)
	if err != nil {
		return fmt.Errorf("deploy CipherAccountFactory: %w", err)
	}
	contracts.CipherAccountFactory = factoryAddr.Hex()
	bootstrapTxs["deployCipherAccountFactory"] = rcpt.TxHash.Hex()

	log.Printf("[bootstrap] Hub contracts deployed: FrameOps=%s Adapter=%s PQAccount=%s LightClientRegistry=%s EscrowRouter=%s CipherAccountFactory=%s",
		frameOpsAddr.Hex(), adapterAddr.Hex(), acctImplAddr.Hex(), registryAddr.Hex(), routerAddr.Hex(), factoryAddr.Hex())

	// =========================================================================
	// STEP 3: HEGOTA TYPE 0x06 FRAMETX CROSS-CIPHER TRANSFER RING ON HUB
	// =========================================================================
	protoSecp := params.Secp256k1VerifierAddress
	setDelegateData := append(append([]byte(nil), types.FrameTxSetDelegateSelector...), acctImplAddr.Bytes()...)
	maxFee := uint256.MustFromBig(unit.ConvertIotxToRau(30))
	tipCap := uint256.NewInt(1)

	// 3a. Upgrade Alice -> 0xef0101 || BunkerNetPQAccount (0x8000 RV64IM ABC-WOTS-w16)
	alicePK := bnaccount.ABCPublicKey(rk.AliceWOTSSecret)
	aliceInitDigest := bnc.AccountInitDigest(hubChainID, rk.AliceAddr, abcSchemeID, alicePK)
	alicePoP := bnaccount.ABCSign(rk.AliceWOTSSecret, aliceInitDigest)
	aliceInitCall, err := acctABI.Pack("initialize", abcSchemeID, alicePK, alicePoP)
	if err != nil {
		return err
	}
	aliceUpgradeTx := &types.FrameTx{
		ChainID: uint256.MustFromBig(hubChainID),
		Nonce:   0,
		Sender:  rk.AliceAddr,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: tipCap},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelegateData},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 10_000_000}, Value: new(uint256.Int), Data: aliceInitCall},
		},
	}
	copy(aliceUpgradeTx.Frames[0].Data[:32], types.AddressClaimKey(rk.AliceAddr).Bytes())
	sigA, err := crypto.Sign(aliceUpgradeTx.SigHash().Bytes(), rk.Alice)
	if err != nil {
		return err
	}
	aliceUpgradeTx.Frames[0].Data[64] = sigA[64]
	copy(aliceUpgradeTx.Frames[0].Data[65:129], sigA[:64])
	rcpt, err = hub.SendFrameTx(ctx, aliceUpgradeTx)
	if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("Alice 0x8000 upgrade FrameTx failed: err=%v", err)
	}
	bootstrapTxs["aliceUpgradeFrameTx"] = rcpt.TxHash.Hex()
	recordActivity("hub", "frameTxUpgrade", "Alice upgraded to 0xef0101 PQAccount (0x8000 RV64IM)", rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "", "0x8000")

	// 3b. Upgrade Bob -> 0xef0101 || BunkerNetPQAccount (0x0002 ML-DSA-65)
	bobPK, bobSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	if err != nil {
		return err
	}
	bobInitDigest := bnc.AccountInitDigest(hubChainID, rk.BobAddr, uint16(pqcrypto.AlgMLDSA65), bobPK)
	bobPoP, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, bobSK, bobInitDigest[:], nil)
	if err != nil {
		return err
	}
	bobInitCall, err := acctABI.Pack("initialize", uint16(pqcrypto.AlgMLDSA65), bobPK, bobPoP)
	if err != nil {
		return err
	}
	bobUpgradeTx := &types.FrameTx{
		ChainID: uint256.MustFromBig(hubChainID),
		Nonce:   0,
		Sender:  rk.BobAddr,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: tipCap},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelegateData},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 5_000_000}, Value: new(uint256.Int), Data: bobInitCall},
		},
	}
	copy(bobUpgradeTx.Frames[0].Data[:32], types.AddressClaimKey(rk.BobAddr).Bytes())
	sigB, err := crypto.Sign(bobUpgradeTx.SigHash().Bytes(), rk.Bob)
	if err != nil {
		return err
	}
	bobUpgradeTx.Frames[0].Data[64] = sigB[64]
	copy(bobUpgradeTx.Frames[0].Data[65:129], sigB[:64])
	rcpt, err = hub.SendFrameTx(ctx, bobUpgradeTx)
	if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("Bob ML-DSA-65 upgrade FrameTx failed: err=%v", err)
	}
	bootstrapTxs["bobUpgradeFrameTx"] = rcpt.TxHash.Hex()
	recordActivity("hub", "frameTxUpgrade", "Bob upgraded to 0xef0101 PQAccount (0x0002 ML-DSA-65)", rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "", "0x0002")

	// 3c. Cross-cipher transfer ring: Alice (RV64IM) -> Bob (ML-DSA-65) -> Carol (ECDSA) -> Alice
	validateCall, err := acctABI.Pack("validateFrame", uint8(types.ApproveExecutionAndPayment))
	if err != nil {
		return err
	}
	execToBob, err := acctABI.Pack("execute", rk.BobAddr, unit.ConvertIotxToRau(7), []byte{})
	if err != nil {
		return err
	}
	aliceToBobTx := &types.FrameTx{
		ChainID: uint256.MustFromBig(hubChainID),
		Nonce:   1,
		Sender:  rk.AliceAddr,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: tipCap},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 10_000_000}, Value: new(uint256.Int), Data: bnc.EncodeProofClaim(abcSchemeID, common.Hash{}, alicePK, make([]byte, bnaccount.ABCSigSize))},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: validateCall},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: execToBob},
		},
	}
	aliceToBobSig := bnaccount.ABCSign(rk.AliceWOTSSecret, [32]byte(aliceToBobTx.SigHash()))
	aliceToBobTx.Frames[0].Data = bnc.EncodeProofClaim(abcSchemeID, common.Hash{}, alicePK, aliceToBobSig)
	rcpt, err = hub.SendFrameTx(ctx, aliceToBobTx)
	if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("Alice->Bob FrameTx failed: err=%v", err)
	}
	bootstrapTxs["crossCipherAliceToBob"] = rcpt.TxHash.Hex()
	recordActivity("hub", "crossCipherFrameTx", "Alice (0x8000 RV64IM) -> Bob (0x0002 ML-DSA-65): 7 BPQ", rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "", "0x8000")

	mlInfo, err := pqcrypto.Lookup(pqcrypto.AlgMLDSA65)
	if err != nil {
		return err
	}
	execToCarol, err := acctABI.Pack("execute", rk.CarolAddr, unit.ConvertIotxToRau(3), []byte{})
	if err != nil {
		return err
	}
	bobToCarolTx := &types.FrameTx{
		ChainID: uint256.MustFromBig(hubChainID),
		Nonce:   1,
		Sender:  rk.BobAddr,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: tipCap},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 5_000_000}, Value: new(uint256.Int), Data: bnc.EncodeProofClaim(uint16(pqcrypto.AlgMLDSA65), common.Hash{}, bobPK, make([]byte, mlInfo.SignatureSize))},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: validateCall},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: execToCarol},
		},
	}
	bobToCarolSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, bobSK, bobToCarolTx.SigHash().Bytes(), nil)
	if err != nil {
		return err
	}
	bobToCarolTx.Frames[0].Data = bnc.EncodeProofClaim(uint16(pqcrypto.AlgMLDSA65), common.Hash{}, bobPK, bobToCarolSig)
	rcpt, err = hub.SendFrameTx(ctx, bobToCarolTx)
	if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("Bob->Carol FrameTx failed: err=%v", err)
	}
	bootstrapTxs["crossCipherBobToCarol"] = rcpt.TxHash.Hex()
	recordActivity("hub", "crossCipherFrameTx", "Bob (0x0002 ML-DSA-65) -> Carol (ECDSA): 3 BPQ", rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "", "0x0002")

	rcpt, err = hub.SendTx(ctx, rk.Carol, &rk.AliceAddr, unit.ConvertIotxToRau(1), 100_000, nil)
	if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("Carol->Alice transfer failed: err=%v", err)
	}
	bootstrapTxs["crossCipherCarolToAlice"] = rcpt.TxHash.Hex()
	recordActivity("hub", "crossCipherTransfer", "Carol (ECDSA) -> Alice (0x8000 RV64IM): 1 BPQ", rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "", "ECDSA")
	log.Printf("[bootstrap] cross-cipher ring complete: Alice->Bob=%s Bob->Carol=%s Carol->Alice=%s",
		bootstrapTxs["crossCipherAliceToBob"], bootstrapTxs["crossCipherBobToCarol"], bootstrapTxs["crossCipherCarolToAlice"])

	// =========================================================================
	// STEP 4: REGISTER SUBNETS 0x9001..0x9004 ON HUB LIGHTCLIENTREGISTRY
	// =========================================================================
	cmqID, cmqRegRcpt, err := subnet.RegisterSubnet(ctx, hub, rk.Deployer, registryAddr, s.cmqPlugin.Info(), s.sidecarKeys.CMQ.CommitteeRoot, unit.ConvertIotxToRau(100))
	if err != nil || cmqID != 0x9001 {
		return fmt.Errorf("register 0x9001 CompactMQ-GF256 failed (id=0x%x): %w", cmqID, err)
	}
	bootstrapTxs["registerSubnet9001"] = cmqRegRcpt.TxHash.Hex()
	subnetsMeta[cmqID] = &SubnetMeta{
		SubnetID:         cmqID,
		ID:               "0x9001",
		Name:             s.cmqPlugin.Info().Name,
		AlgFamily:        s.cmqPlugin.Info().AlgFamily,
		Track:            "Track A · Flagship Reference",
		Description:      "Compact unbalanced multi-key multivariate quadratic consensus over GF(256) with 2.3 KB quorum certificates verified inside Hub RV64IM.",
		Quorum:           "3 / 4",
		VerifyQCBinBytes: len(s.cmqPlugin.Info().VerifyQCBin),
		CommitteeRoot:    s.sidecarKeys.CMQ.CommitteeRoot.Hex(),
		RegisterTxHash:   cmqRegRcpt.TxHash.Hex(),
	}
	recordActivity("hub", "registerSubnet", "Connected Chain 0x9001 CompactMQ-GF256 (100 BPQ bounty)", cmqRegRcpt.TxHash.Hex(), cmqRegRcpt.BlockNumber.Uint64(), cmqRegRcpt.GasUsed, "0x9001", "")

	aliceSubID, aliceRegRcpt, err := subnet.RegisterSubnet(ctx, hub, rk.Deployer, registryAddr, s.alicePlugin.Info(), s.sidecarKeys.Alice.CommitteeRoot, unit.ConvertIotxToRau(20))
	if err != nil || aliceSubID != 0x9002 {
		return fmt.Errorf("register 0x9002 Alice-WOTS-Quorum failed (id=0x%x): %w", aliceSubID, err)
	}
	bootstrapTxs["registerSubnet9002"] = aliceRegRcpt.TxHash.Hex()
	subnetsMeta[aliceSubID] = &SubnetMeta{
		SubnetID:         aliceSubID,
		ID:               "0x9002",
		Name:             s.alicePlugin.Info().Name,
		AlgFamily:        s.alicePlugin.Info().AlgFamily,
		Track:            "Track A · Reference",
		Description:      "Conservative hash-based XMSS/WOTS-w16 Merkle quorum subnet running live checkpoints and PQ-ICM transfers through Hub Escrow.",
		Quorum:           "3 / 4",
		VerifyQCBinBytes: len(s.alicePlugin.Info().VerifyQCBin),
		CommitteeRoot:    s.sidecarKeys.Alice.CommitteeRoot.Hex(),
		RegisterTxHash:   aliceRegRcpt.TxHash.Hex(),
	}
	recordActivity("hub", "registerSubnet", "Connected Chain 0x9002 Alice-WOTS-Quorum (20 BPQ bounty)", aliceRegRcpt.TxHash.Hex(), aliceRegRcpt.BlockNumber.Uint64(), aliceRegRcpt.GasUsed, "0x9002", "")

	bobSubID, bobRegRcpt, err := subnet.RegisterSubnet(ctx, hub, rk.Deployer, registryAddr, s.bobPlugin.Info(), s.sidecarKeys.Bob.CommitteeRoot, unit.ConvertIotxToRau(20))
	if err != nil || bobSubID != 0x9003 {
		return fmt.Errorf("register 0x9003 Bob-WOTS-Quorum failed (id=0x%x): %w", bobSubID, err)
	}
	bootstrapTxs["registerSubnet9003"] = bobRegRcpt.TxHash.Hex()
	subnetsMeta[bobSubID] = &SubnetMeta{
		SubnetID:         bobSubID,
		ID:               "0x9003",
		Name:             s.bobPlugin.Info().Name,
		AlgFamily:        s.bobPlugin.Info().AlgFamily,
		Track:            "Track A · Reference",
		Description:      "Independent hash-based WOTS-w16 Merkle quorum subnet acting as PQ-ICM settlement destination on BunkerNet Hub.",
		Quorum:           "3 / 4",
		VerifyQCBinBytes: len(s.bobPlugin.Info().VerifyQCBin),
		CommitteeRoot:    s.sidecarKeys.Bob.CommitteeRoot.Hex(),
		RegisterTxHash:   bobRegRcpt.TxHash.Hex(),
	}
	recordActivity("hub", "registerSubnet", "Connected Chain 0x9003 Bob-WOTS-Quorum (20 BPQ bounty)", bobRegRcpt.TxHash.Hex(), bobRegRcpt.BlockNumber.Uint64(), bobRegRcpt.GasUsed, "0x9003", "")

	canaryID, canaryRegRcpt, err := subnet.RegisterSubnet(ctx, hub, rk.Deployer, registryAddr, s.canaryPlugin.Info(), s.sidecarKeys.Can.CommitteeRoot, unit.ConvertIotxToRau(50))
	if err != nil || canaryID != 0x9004 {
		return fmt.Errorf("register 0x9004 Canary-Trunc16-RedTeam failed (id=0x%x): %w", canaryID, err)
	}
	bootstrapTxs["registerSubnet9004"] = canaryRegRcpt.TxHash.Hex()
	subnetsMeta[canaryID] = &SubnetMeta{
		SubnetID:         canaryID,
		ID:               "0x9004",
		Name:             s.canaryPlugin.Info().Name,
		AlgFamily:        s.canaryPlugin.Info().AlgFamily,
		Track:            "Red-Team Canary · Open Bounty",
		Description:      "Intentionally weak 16-bit truncated digest consensus target with an open 50 BPQ red-team fraud proof bounty on Hub.",
		Quorum:           "3 / 4",
		VerifyQCBinBytes: len(s.canaryPlugin.Info().VerifyQCBin),
		CommitteeRoot:    s.sidecarKeys.Can.CommitteeRoot.Hex(),
		RegisterTxHash:   canaryRegRcpt.TxHash.Hex(),
	}
	recordActivity("hub", "registerSubnet", "Connected Chain 0x9004 Canary-Trunc16-RedTeam (50 BPQ open bounty)", canaryRegRcpt.TxHash.Hex(), canaryRegRcpt.BlockNumber.Uint64(), canaryRegRcpt.GasUsed, "0x9004", "")

	// =========================================================================
	// STEP 5: DEPLOY SUBNET INBOX/OUTBOX & EXECUTE INITIAL PQ-ICM + CHECKPOINTS
	// =========================================================================
	inboxABI := bnc.SubnetInboxOutboxABI()
	s9001BoxArgs, err := inboxABI.Pack("", cmqID, uint16(pqcrypto.AlgSLHDSASHA2192s), rk.HubAnchorPK)
	if err != nil {
		return err
	}
	s9001BoxAddr, rcpt, err := s9001.DeployContract(ctx, rk.Deployer, append(bnc.MustDecodeHex(bnc.SubnetInboxOutboxBin), s9001BoxArgs...), unit.ConvertIotxToRau(500), 15_000_000)
	if err != nil {
		return fmt.Errorf("deploy SubnetInboxOutbox on 0x9001: %w", err)
	}
	contracts.Subnet9001InboxOutbox = s9001BoxAddr.Hex()
	bootstrapTxs["deploySubnet9001InboxOutbox"] = rcpt.TxHash.Hex()

	s9002BoxArgs, err := inboxABI.Pack("", aliceSubID, uint16(pqcrypto.AlgSLHDSASHA2192s), rk.HubAnchorPK)
	if err != nil {
		return err
	}
	s9002BoxAddr, rcpt, err := s9002.DeployContract(ctx, rk.Deployer, append(bnc.MustDecodeHex(bnc.SubnetInboxOutboxBin), s9002BoxArgs...), unit.ConvertIotxToRau(500), 15_000_000)
	if err != nil {
		return fmt.Errorf("deploy SubnetInboxOutbox on 0x9002: %w", err)
	}
	contracts.Subnet9002InboxOutbox = s9002BoxAddr.Hex()
	bootstrapTxs["deploySubnet9002InboxOutbox"] = rcpt.TxHash.Hex()

	// 5a. Deposit 100 test-IOTX into Alice Subnet (0x9002) Hub escrow
	depCall, err := routerABI.Pack("depositToSubnet", aliceSubID, rk.AliceAddr)
	if err != nil {
		return err
	}
	rcpt, err = hub.SendTx(ctx, rk.Deployer, &routerAddr, unit.ConvertIotxToRau(100), 5_000_000, depCall)
	if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("depositToSubnet(0x9002) failed: %v", err)
	}
	bootstrapTxs["escrowDeposit9002"] = rcpt.TxHash.Hex()
	recordActivity("hub", "escrowDeposit", "Deposited 100 BPQ into 0x9002 Hub Escrow", rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "0x9002", "")

	// 5b. On live Subnet 0x9002, Alice sends 25 test-IOTX to Bob on 0x9003 via SubnetInboxOutbox
	transfer25 := unit.ConvertIotxToRau(25)
	sendToBobCall, err := inboxABI.Pack("sendToSubnet", bobSubID, rk.BobAddr)
	if err != nil {
		return err
	}
	rcpt, err = s9002.SendTx(ctx, rk.Alice, &s9002BoxAddr, transfer25, 5_000_000, sendToBobCall)
	if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("Alice sendToSubnet(0x9003, 25 IOTX) on 0x9002 failed: %v", err)
	}
	bootstrapTxs["pqicmAliceSendOn9002"] = rcpt.TxHash.Hex()
	recordActivity("subnet-9002", "pqicmSend", "Alice sent 25 BPQ on 0x9002 -> Bob on 0x9003", rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "0x9002", "")

	// 5c. Fetch 0x9002 outbox leaves + root, anchor height=1 via Alice Sidecar -> Hub LightClientRegistry
	aliceLeaves, aliceOutboxRoot, err := subnet.FetchOutboxLeaves(ctx, s9002, s9002BoxAddr)
	if err != nil {
		return fmt.Errorf("fetch 0x9002 outbox leaves: %w", err)
	}
	s9002Blk, err := s9002.Eth.BlockNumber(ctx)
	if err != nil {
		return err
	}
	s9002Hdr, err := s9002.Eth.HeaderByNumber(ctx, new(big.Int).SetUint64(s9002Blk))
	if err != nil {
		return err
	}
	aliceCpHdr := subnet.CheckpointHeader{
		CommitteeRoot: s.sidecarKeys.Alice.CommitteeRoot,
		SubnetID:      aliceSubID,
		Height:        1,
		Round:         0,
		BlockHash:     s9002Hdr.Hash(),
		OutboxRoot:    aliceOutboxRoot,
		Bitmap:        0b0111,
	}
	aliceQC, err := signViaSidecar(ctx, s.aliceSidecar, aliceCpHdr, []uint16{0, 1, 2})
	if err != nil {
		return fmt.Errorf("sign 0x9002 initial checkpoint via sidecar: %w", err)
	}
	aliceGas, aliceCpRcpt, err := subnet.SubmitCheckpoint(ctx, hub, rk.Deployer, registryAddr, aliceCpHdr, aliceQC)
	if err != nil {
		return fmt.Errorf("submit 0x9002 initial checkpoint: %w", err)
	}
	bootstrapTxs["initialCheckpoint9002"] = aliceCpRcpt.TxHash.Hex()
	subnetsMeta[aliceSubID].LatestCheckpointTxHash = aliceCpRcpt.TxHash.Hex()
	subnetsMeta[aliceSubID].VerifiedBlockHeight = s9002Blk
	recordActivity("hub", "checkpointVerified", fmt.Sprintf("0x9002 Alice-WOTS-Quorum checkpoint #1 verified (%d B, %d RV64 gas)", len(aliceQC), aliceGas), aliceCpRcpt.TxHash.Hex(), aliceCpRcpt.BlockNumber.Uint64(), aliceGas, "0x9002", "")

	// 5d. Route 25 test-IOTX cross-subnet transfer through Hub Escrow Firewall (0x9002 -> 0x9003)
	proofSeq1 := bnc.ComputeSortedMerkleProof(aliceLeaves, 0)
	routeCall, err := routerABI.Pack("routeCrossSubnetTransfer", aliceSubID, bobSubID, uint64(1), uint64(1), rk.AliceAddr, rk.BobAddr, transfer25, proofSeq1)
	if err != nil {
		return err
	}
	rcpt, err = hub.SendTx(ctx, rk.Deployer, &routerAddr, nil, 5_000_000, routeCall)
	if err != nil || rcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("routeCrossSubnetTransfer failed: %v", err)
	}
	bootstrapTxs["pqicmHubRoute"] = rcpt.TxHash.Hex()
	recordActivity("hub", "pqicmRoute", "Hub Escrow routed 25 BPQ: 0x9002 (Alice) -> 0x9003 (Bob)", rcpt.TxHash.Hex(), rcpt.BlockNumber.Uint64(), rcpt.GasUsed, "0x9002", "")

	// 5e. Submit initial checkpoint for 0x9001 (CompactMQ-GF256) via Sidecar
	s9001Blk, err := s9001.Eth.BlockNumber(ctx)
	if err != nil {
		return err
	}
	s9001Hdr, err := s9001.Eth.HeaderByNumber(ctx, new(big.Int).SetUint64(s9001Blk))
	if err != nil {
		return err
	}
	_, s9001OutboxRoot, _ := subnet.FetchOutboxLeaves(ctx, s9001, s9001BoxAddr)
	cmqCpHdr := subnet.CheckpointHeader{
		CommitteeRoot: s.sidecarKeys.CMQ.CommitteeRoot,
		SubnetID:      cmqID,
		Height:        s9001Blk,
		Round:         0,
		BlockHash:     s9001Hdr.Hash(),
		OutboxRoot:    s9001OutboxRoot,
		Bitmap:        0b0111,
	}
	cmqQC, err := signViaSidecar(ctx, s.cmqSidecar, cmqCpHdr, []uint16{0, 1, 2})
	if err != nil {
		return fmt.Errorf("sign 0x9001 initial checkpoint via sidecar: %w", err)
	}
	cmqGas, cmqCpRcpt, err := subnet.SubmitCheckpoint(ctx, hub, rk.Deployer, registryAddr, cmqCpHdr, cmqQC)
	if err != nil {
		return fmt.Errorf("submit 0x9001 initial checkpoint: %w", err)
	}
	bootstrapTxs["initialCheckpoint9001"] = cmqCpRcpt.TxHash.Hex()
	subnetsMeta[cmqID].LatestCheckpointTxHash = cmqCpRcpt.TxHash.Hex()
	subnetsMeta[cmqID].VerifiedBlockHeight = s9001Blk
	recordActivity("hub", "checkpointVerified", fmt.Sprintf("0x9001 CompactMQ-GF256 checkpoint #%d verified (%d B, %d RV64 gas)", s9001Blk, len(cmqQC), cmqGas), cmqCpRcpt.TxHash.Hex(), cmqCpRcpt.BlockNumber.Uint64(), cmqGas, "0x9001", "")

	// 5f. Submit initial checkpoint for 0x9003 (Bob-WOTS-Quorum)
	bobCpHdr := subnet.CheckpointHeader{
		CommitteeRoot: s.sidecarKeys.Bob.CommitteeRoot,
		SubnetID:      bobSubID,
		Height:        1,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("bob-wots-quorum-genesis-checkpoint-1")),
		OutboxRoot:    common.Hash{},
		Bitmap:        0b1011,
	}
	bobVotes := make(map[uint16][]byte)
	for _, idx := range []uint16{0, 1, 3} {
		v, err := s.bobPlugin.SignVote(idx, bobCpHdr, s.sidecarKeys.Bob.ValidatorKeys[idx])
		if err != nil {
			return err
		}
		bobVotes[idx] = v
	}
	bobQC, err := s.bobPlugin.AggregateQC(bobCpHdr, bobVotes, s.sidecarKeys.Bob.AggregatorKey)
	if err != nil {
		return err
	}
	bobGas, bobCpRcpt, err := subnet.SubmitCheckpoint(ctx, hub, rk.Deployer, registryAddr, bobCpHdr, bobQC)
	if err != nil {
		return fmt.Errorf("submit 0x9003 initial checkpoint: %w", err)
	}
	bootstrapTxs["initialCheckpoint9003"] = bobCpRcpt.TxHash.Hex()
	subnetsMeta[bobSubID].LatestCheckpointTxHash = bobCpRcpt.TxHash.Hex()
	subnetsMeta[bobSubID].VerifiedBlockHeight = 1
	recordActivity("hub", "checkpointVerified", fmt.Sprintf("0x9003 Bob-WOTS-Quorum checkpoint #1 verified (%d B, %d RV64 gas)", len(bobQC), bobGas), bobCpRcpt.TxHash.Hex(), bobCpRcpt.BlockNumber.Uint64(), bobGas, "0x9003", "")

	// 5g. Submit initial checkpoint for 0x9004 (Canary-Trunc16-RedTeam) — stays ACTIVE with open 50 IOTX bounty!
	canaryCpHdr := subnet.CheckpointHeader{
		CommitteeRoot: s.sidecarKeys.Can.CommitteeRoot,
		SubnetID:      canaryID,
		Height:        1,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("canary-trunc16-open-redteam-target-1")),
		OutboxRoot:    common.Hash{},
		Bitmap:        0b0111,
	}
	canaryQC, err := subnet.ForgeCanaryWeakQC(canaryCpHdr)
	if err != nil {
		return err
	}
	canaryGas, canaryCpRcpt, err := subnet.SubmitCheckpoint(ctx, hub, rk.Deployer, registryAddr, canaryCpHdr, canaryQC)
	if err != nil {
		return fmt.Errorf("submit 0x9004 initial checkpoint: %w", err)
	}
	bootstrapTxs["initialCheckpoint9004"] = canaryCpRcpt.TxHash.Hex()
	subnetsMeta[canaryID].LatestCheckpointTxHash = canaryCpRcpt.TxHash.Hex()
	subnetsMeta[canaryID].VerifiedBlockHeight = 1
	recordActivity("hub", "checkpointVerified", fmt.Sprintf("0x9004 Canary-Trunc16-RedTeam checkpoint #1 verified (50 BPQ open bounty, %d B, %d gas)", len(canaryQC), canaryGas), canaryCpRcpt.TxHash.Hex(), canaryCpRcpt.BlockNumber.Uint64(), canaryGas, "0x9004", "")

	// =========================================================================
	// STEP 6: FINALIZE BOUNTY VAULT CHALLENGES ON 0x670002 ONCE ANCHOR MATURES
	// =========================================================================
	if len(pendingVaults) > 0 {
		var maxAnchor uint64
		for _, pv := range pendingVaults {
			if pv.anchor > maxAnchor {
				maxAnchor = pv.anchor
			}
		}
		targetBlk := maxAnchor + 1
		curBlk, _ := hub.Eth.BlockNumber(ctx)
		if curBlk < targetBlk {
			log.Printf("[bootstrap] waiting for Hub block #%d (currently #%d) to open %d BountyVault challenge vaults...", targetBlk, curBlk, len(pendingVaults))
			for curBlk < targetBlk {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(1 * time.Second):
				}
				if b, err := hub.Eth.BlockNumber(ctx); err == nil {
					curBlk = b
				}
			}
		}

		vaultIdx := uint64(0)
		for _, pv := range pendingVaults {
			anchorHash, err := fetchRawBlockHash(ctx, hub, pv.anchor)
			if err != nil {
				log.Printf("[bootstrap] warn: fetch anchor block #%d for %s: %v", pv.anchor, pv.name, err)
				continue
			}
			da, db := bunkernet.SelfTestDigests(hubChainID.Uint64(), pv.schemeID, anchorHash, pv.pk)
			sigA, sigB, err := pv.signPairFn(da, db)
			if err != nil {
				log.Printf("[bootstrap] warn: sign self-tests for %s: %v", pv.name, err)
				continue
			}
			createCall, err := bunkernet.PackVaultCall(
				"createSignatureVault",
				pv.schemeID,
				pv.lock,
				pv.pk,
				[32]byte{},
				pv.corpusURI,
				pv.anchor,
				sigA,
				sigB,
			)
			if err != nil {
				log.Printf("[bootstrap] warn: pack createSignatureVault %s: %v", pv.name, err)
				continue
			}
			vRcpt, err := hub.SendTx(ctx, rk.Deployer, &vaultRegAddr, bunkernet.MinBountyStake, 45_000_000, createCall)
			if err != nil || vRcpt.Status != types.ReceiptStatusSuccessful {
				log.Printf("[bootstrap] warn: createSignatureVault(%s) failed: err=%v rcpt=%v", pv.name, err, vRcpt)
				continue
			}
			vaultIdx++
			for i := range schemes {
				if schemes[i].SchemeID == pv.schemeID {
					schemes[i].VaultID = vaultIdx
					schemes[i].VaultTxHash = vRcpt.TxHash.Hex()
				}
			}
			bootstrapTxs[fmt.Sprintf("vault_0x%04x", pv.schemeID)] = vRcpt.TxHash.Hex()
			recordActivity("hub", "createSignatureVault", fmt.Sprintf("Opened BountyVault #%d for 0x%04x %s (10,000 BPQ)", vaultIdx, pv.schemeID, pv.name), vRcpt.TxHash.Hex(), vRcpt.BlockNumber.Uint64(), vRcpt.GasUsed, "", fmt.Sprintf("0x%04x", pv.schemeID))
			log.Printf("[bootstrap] opened BountyVault #%d for 0x%04x %s tx=%s", vaultIdx, pv.schemeID, pv.name, vRcpt.TxHash.Hex())
		}
	}

	// Persist completed bootstrap state!
	if err := s.state.Update(func(st *StackState) {
		st.Bootstrapped = true
		st.Contracts = contracts
		st.Actors = PublicActors{
			Deployer: rk.DeployerAddr.Hex(),
			Faucet:   rk.FaucetAddr.Hex(),
			Relayer:  rk.RelayerAddr.Hex(),
			Alice:    rk.AliceAddr.Hex(),
			Bob:      rk.BobAddr.Hex(),
			Carol:    rk.CarolAddr.Hex(),
		}
		st.Schemes = schemes
		st.Subnets = subnetsMeta
		st.BootstrapTxs = bootstrapTxs
	}); err != nil {
		return fmt.Errorf("persist state.json: %w", err)
	}

	log.Printf("[bootstrap] BunkerNet v2 bootstrap COMPLETE! State persisted to %s/state.json", s.cfg.DataDir)
	return nil
}

func fetchRawBlockHash(ctx context.Context, client *subnet.RPCClient, height uint64) (common.Hash, error) {
	var blk struct {
		Hash common.Hash `json:"hash"`
	}
	if err := client.Raw.CallContext(ctx, &blk, "eth_getBlockByNumber", fmt.Sprintf("0x%x", height), false); err != nil {
		return common.Hash{}, err
	}
	if blk.Hash == (common.Hash{}) {
		return common.Hash{}, fmt.Errorf("empty block hash for height %d", height)
	}
	return blk.Hash, nil
}

func signViaSidecar(ctx context.Context, sc *subnet.SidecarClient, hdr subnet.CheckpointHeader, vals []uint16) ([]byte, error) {
	votes := make(map[uint16][]byte, len(vals))
	for _, idx := range vals {
		sig, err := sc.SignVote(ctx, idx, hdr)
		if err != nil {
			return nil, fmt.Errorf("sidecar signVote(%d): %w", idx, err)
		}
		votes[idx] = sig
	}
	qc, err := sc.AggregateQC(ctx, hdr, votes)
	if err != nil {
		return nil, fmt.Errorf("sidecar aggregateQC: %w", err)
	}
	return qc, nil
}
