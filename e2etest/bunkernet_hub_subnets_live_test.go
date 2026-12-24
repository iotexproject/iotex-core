// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package e2etest

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	bnaccount "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/server/itx"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

type liveChain struct {
	name   string
	svr    *itx.Server
	rpcURL string
	client *subnet.RPCClient
}

func startLiveBunkerChain(
	t *testing.T,
	name string,
	nativeChainID uint32,
	evmChainID uint32,
	fundedAddrs map[common.Address]*big.Int,
) *liveChain {
	t.Helper()
	r := require.New(t)

	cfg := config.Default
	cfg.Genesis = genesis.TestDefault()
	cfg = deepcopy.Copy(cfg).(config.Config)
	initDBPaths(r, &cfg)

	cfg.Chain.ID = nativeChainID
	cfg.Chain.EVMNetworkID = evmChainID
	cfg.Chain.TrieDBPatchFile = ""
	cfg.Chain.EnableAsyncIndexWrite = false
	cfg.Network.Port = testutil.RandomPort()
	cfg.Network.BootstrapNodes = nil
	cfg.API.GRPCPort = testutil.RandomPort()
	cfg.API.HTTPPort = testutil.RandomPort()
	cfg.API.WebSocketPort = 0
	cfg.Plugins[config.GatewayPlugin] = true
	cfg.ActPool.MinGasPriceStr = "0"
	cfg.ActPool.MaxGasLimitPerPool = 500_000_000
	cfg.Consensus.Scheme = config.StandaloneScheme
	cfg.Genesis.BlockInterval = 400 * time.Millisecond
	cfg.Genesis.ActionGasLimit = 50_000_000
	cfg.Genesis.BunkerNetBlockGasLimit = 200_000_000
	cfg.Genesis.AtlanticBlockHeight = 1
	cfg.Genesis.BunkerNetBlockHeight = 1

	for ethAddr, bal := range fundedAddrs {
		ioAddr, err := address.FromBytes(ethAddr.Bytes())
		r.NoError(err)
		cfg.Genesis.InitBalanceMap[ioAddr.String()] = bal.String()
	}
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	// Ensure Atlantic and BunkerNet remain active from height 1 after normalization.
	cfg.Genesis.AtlanticBlockHeight = 1
	cfg.Genesis.BunkerNetBlockHeight = 1

	svr, err := itx.NewServer(cfg)
	r.NoError(err)
	startCtx := genesis.WithGenesisContext(context.Background(), cfg.Genesis)
	startCtx = protocol.WithFeatureCtx(protocol.WithBlockCtx(startCtx, protocol.BlockCtx{}))
	r.NoError(svr.Start(startCtx))

	rpcURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.API.HTTPPort)
	var cli *subnet.RPCClient
	r.Eventually(func() bool {
		cCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c, err := subnet.DialRPC(cCtx, rpcURL)
		if err != nil {
			return false
		}
		blk, err := c.Eth.BlockNumber(cCtx)
		if err != nil || blk < 1 {
			c.Close()
			return false
		}
		cli = c
		return true
	}, 20*time.Second, 200*time.Millisecond, "%s failed to start and mine block 1", name)

	t.Cleanup(func() {
		if cli != nil {
			cli.Close()
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = svr.Stop(stopCtx)
	})

	return &liveChain{name: name, svr: svr, rpcURL: rpcURL, client: cli}
}

// TestBunkerNetHubAndSubnetsLiveE2E launches THREE independent real IoTeX blockchains
// (BunkerNet Hub + Alice Subnet + Bob Subnet) plus isolated Unix-socket PQ consensus
// sidecars and proves the full BunkerNet v2 architecture LIVE over real HTTP JSON-RPC:
//
//  1. Hub Cross-Cipher Hegota Accounts (MVP 1):
//     - Register community RV64IM WOTS-w16 cipher (abc.bin) into 0x670001 -> algID 0x8000.
//     - Upgrade Alice (0x8000 RV64IM) and Bob (0x0002 ML-DSA-65) to 0xef0101 || BunkerNetPQAccount.
//     - Execute live Type 0x06 FrameTx over eth_sendRawTransaction:
//     Alice (RV64IM 0x8000) -> Bob (ML-DSA-65) -> Carol (ECDSA) -> Alice.
//  2. Pluggable Consensus Arena + Live Scorecard (MVP 2):
//     - Register 4 real compiled RV64IM VerifyQC subnets on Hub LightClientRegistry:
//     * 0x9001 CompactMQ (GF(256) compact 1-round threshold MQ, 2,308 B QC) via Unix-socket Sidecar
//     * 0x9002 Alice-WOTS-Quorum (WOTS-w16 + Merkle, 6,733 B QC) via Unix-socket Sidecar
//     * 0x9003 Bob-WOTS-Quorum (WOTS-w16 + Merkle, 6,733 B QC)
//     * 0x9004 Canary-Weak-Trunc16 (with 50 IOTX red-team bounty)
//     - Submit real checkpoints verified inside live Hub 0x67000C RV64IM sandbox.
//  3. Cross-Subnet PQ-ICM Transfer + Escrow Firewall (MVP 3):
//     - Deposit 100 IOTX into Alice Subnet's Hub escrow.
//     - On live Alice Subnet, send 25 IOTX to Bob on Bob Subnet via SubnetInboxOutbox.
//     - Anchor Alice Subnet's outboxRoot to Hub via Sidecar-signed QC -> route through Hub Escrow Firewall.
//     - Verify Escrow Firewall REVERTS an over-escrow transfer (90 IOTX > 75 IOTX remaining).
//     - Anchor Hub's SLH-DSA-192s checkpoint to live Bob Subnet (verified via 0x64000B) and claim 25 IOTX -> Bob!
//  4. Live 1-tx Red-Team Fraud Proof & Bounty Payout:
//     - Red-teamer forges two conflicting QCs against Canary-Weak (0x9004) with ZERO secret keys,
//     submits 1-tx Fraud Proof on Hub -> immediate QUARANTINED + 50 IOTX bounty payout!
//     - Prints the final live on-chain BunkerNet Consensus Arena Scorecard.
func TestBunkerNetHubAndSubnetsLiveE2E(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Generate fresh actors for Hub & Subnets.
	deployerKey, err := crypto.GenerateKey()
	r.NoError(err)
	deployerAddr := crypto.PubkeyToAddress(deployerKey.PublicKey)

	aliceKey, err := crypto.GenerateKey()
	r.NoError(err)
	aliceAddr := crypto.PubkeyToAddress(aliceKey.PublicKey)

	bobKey, err := crypto.GenerateKey()
	r.NoError(err)
	bobAddr := crypto.PubkeyToAddress(bobKey.PublicKey)

	carolKey, err := crypto.GenerateKey()
	r.NoError(err)
	carolAddr := crypto.PubkeyToAddress(carolKey.PublicKey)

	redTeamKey, err := crypto.GenerateKey()
	r.NoError(err)
	redTeamAddr := crypto.PubkeyToAddress(redTeamKey.PublicKey)

	bobSubnetRecipient := common.HexToAddress("0x000000000000000000000000000000000000B0B3")

	bigFund := unit.ConvertIotxToRau(100_000)
	hubFunds := map[common.Address]*big.Int{
		deployerAddr: bigFund,
		aliceAddr:    unit.ConvertIotxToRau(1_000),
		bobAddr:      unit.ConvertIotxToRau(1_000),
		carolAddr:    unit.ConvertIotxToRau(1_000),
		redTeamAddr:  unit.ConvertIotxToRau(100),
	}
	subnetFunds := map[common.Address]*big.Int{
		deployerAddr: bigFund,
		aliceAddr:    unit.ConvertIotxToRau(1_000),
	}

	// Spin up 3 live IoTeX blockchains in parallel!
	hub := startLiveBunkerChain(t, "BunkerNet-Hub", genesis.BunkerNetNativeChainID, genesis.BunkerNetEVMChainID, hubFunds)
	aliceChain := startLiveBunkerChain(t, "Alice-Subnet", 4, 4692, subnetFunds)
	bobChain := startLiveBunkerChain(t, "Bob-Subnet", 5, 4693, subnetFunds)
	t.Logf("LIVE CHAINS UP: Hub=%s (chainId=%s) | Alice=%s (chainId=%s) | Bob=%s (chainId=%s)",
		hub.rpcURL, hub.client.ChainID, aliceChain.rpcURL, aliceChain.client.ChainID, bobChain.rpcURL, bobChain.client.ChainID)

	// =========================================================================
	// PART 1: HUB CROSS-CIPHER HEGOTA PQ ACCOUNTS (MVP 1) OVER LIVE JSON-RPC
	// =========================================================================
	abcBin, err := os.ReadFile(filepath.Join("..", "pkg", "bunkernet", "account", "testdata", "abc.bin"))
	r.NoError(err)
	regArenaCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		abcBin,
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCSigSize),
		uint64(15_000_000),
		"ipfs://bunkernet/wots-w16-abc",
	)
	r.NoError(err)
	cipherRegAddr := bunkernet.AddrCipherRegistry
	rcpt, err := hub.client.SendTx(ctx, deployerKey, &cipherRegAddr, nil, 30_000_000, regArenaCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status, "registerArenaScheme(abc.bin) must succeed on live Hub")
	const arenaAlgID = uint16(0x8000)

	// Deploy Hegota PQ account stack + Hub registries on live Hub.
	frameOpsAddr, _, err := hub.client.DeployContract(ctx, deployerKey, pq.MustDecodeHex(pq.EIP8141FrameOpsBin), nil, 10_000_000)
	r.NoError(err)
	adapterAddr, _, err := hub.client.DeployContract(ctx, deployerKey, bnc.MustDecodeHex(bnc.BunkerNetProofVerifierAdapterBin), nil, 10_000_000)
	r.NoError(err)
	acctABI := bnc.BunkerNetPQAccountABI()
	acctArgs, err := acctABI.Pack("", adapterAddr, frameOpsAddr)
	r.NoError(err)
	acctImplAddr, _, err := hub.client.DeployContract(ctx, deployerKey, append(bnc.MustDecodeHex(bnc.BunkerNetPQAccountBin), acctArgs...), nil, 15_000_000)
	r.NoError(err)

	registryAddr, _, err := hub.client.DeployContract(ctx, deployerKey, bnc.MustDecodeHex(bnc.LightClientRegistryBin), nil, 25_000_000)
	r.NoError(err)
	routerABI := bnc.SubnetEscrowRouterABI()
	routerArgs, err := routerABI.Pack("", registryAddr)
	r.NoError(err)
	routerAddr, _, err := hub.client.DeployContract(ctx, deployerKey, append(bnc.MustDecodeHex(bnc.SubnetEscrowRouterBin), routerArgs...), nil, 25_000_000)
	r.NoError(err)
	t.Logf("HUB CONTRACTS DEPLOYED: Adapter=%s AccountImpl=%s LightClientRegistry=%s EscrowRouter=%s",
		adapterAddr.Hex(), acctImplAddr.Hex(), registryAddr.Hex(), routerAddr.Hex())

	protoSecp := params.Secp256k1VerifierAddress
	setDelegateData := append(append([]byte(nil), types.FrameTxSetDelegateSelector...), acctImplAddr.Bytes()...)
	hubChainID := hub.client.ChainID
	maxFee := uint256.MustFromBig(unit.ConvertIotxToRau(30)) // Total EIP-8141 MaxFee covering baseFee * maxGas
	tipCap := uint256.NewInt(1)

	// Upgrade Alice EOA -> 0xef0101 || BunkerNetPQAccount with community RV64IM cipher 0x8000!
	aliceSecret := []byte("live-hub-alice-wots-secret")
	alicePK := bnaccount.ABCPublicKey(aliceSecret)
	aliceInitDigest := bnc.AccountInitDigest(hubChainID, aliceAddr, arenaAlgID, alicePK)
	alicePoP := bnaccount.ABCSign(aliceSecret, aliceInitDigest)
	aliceInitCall, err := acctABI.Pack("initialize", arenaAlgID, alicePK, alicePoP)
	r.NoError(err)

	aliceUpgradeTx := &types.FrameTx{
		ChainID: uint256.MustFromBig(hubChainID),
		Nonce:   0,
		Sender:  aliceAddr,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: tipCap},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelegateData},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 10_000_000}, Value: new(uint256.Int), Data: aliceInitCall},
		},
	}
	copy(aliceUpgradeTx.Frames[0].Data[:32], types.AddressClaimKey(aliceAddr).Bytes())
	sigA, err := crypto.Sign(aliceUpgradeTx.SigHash().Bytes(), aliceKey)
	r.NoError(err)
	aliceUpgradeTx.Frames[0].Data[64] = sigA[64]
	copy(aliceUpgradeTx.Frames[0].Data[65:129], sigA[:64])

	rcpt, err = hub.client.SendFrameTx(ctx, aliceUpgradeTx)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status, "Live Hub Alice RV64IM 0x8000 upgrade must succeed")

	// Upgrade Bob EOA -> 0xef0101 || BunkerNetPQAccount with native NIST ML-DSA-65 (0x0002)!
	bobPK, bobSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	bobInitDigest := bnc.AccountInitDigest(hubChainID, bobAddr, uint16(pqcrypto.AlgMLDSA65), bobPK)
	bobPoP, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, bobSK, bobInitDigest[:], nil)
	r.NoError(err)
	bobInitCall, err := acctABI.Pack("initialize", uint16(pqcrypto.AlgMLDSA65), bobPK, bobPoP)
	r.NoError(err)

	bobUpgradeTx := &types.FrameTx{
		ChainID: uint256.MustFromBig(hubChainID),
		Nonce:   0,
		Sender:  bobAddr,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: tipCap},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelegateData},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 5_000_000}, Value: new(uint256.Int), Data: bobInitCall},
		},
	}
	copy(bobUpgradeTx.Frames[0].Data[:32], types.AddressClaimKey(bobAddr).Bytes())
	sigB, err := crypto.Sign(bobUpgradeTx.SigHash().Bytes(), bobKey)
	r.NoError(err)
	bobUpgradeTx.Frames[0].Data[64] = sigB[64]
	copy(bobUpgradeTx.Frames[0].Data[65:129], sigB[:64])

	rcpt, err = hub.client.SendFrameTx(ctx, bobUpgradeTx)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status, "Live Hub Bob ML-DSA-65 upgrade must succeed")

	// Cross-Cipher FrameTx #1: Alice (0x8000 RV64IM WOTS) -> Bob (0x0002 ML-DSA-65) (7 IOTX)!
	validateCall, err := acctABI.Pack("validateFrame", uint8(types.ApproveExecutionAndPayment))
	r.NoError(err)
	bobBal0, err := hub.client.Eth.BalanceAt(ctx, bobAddr, nil)
	r.NoError(err)
	amtAliceToBob := unit.ConvertIotxToRau(7)
	execToBob, err := acctABI.Pack("execute", bobAddr, amtAliceToBob, []byte{})
	r.NoError(err)

	aliceToBobTx := &types.FrameTx{
		ChainID: uint256.MustFromBig(hubChainID),
		Nonce:   1,
		Sender:  aliceAddr,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: tipCap},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 10_000_000}, Value: new(uint256.Int), Data: bnc.EncodeProofClaim(arenaAlgID, common.Hash{}, alicePK, make([]byte, bnaccount.ABCSigSize))},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: validateCall},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: execToBob},
		},
	}
	aliceToBobSig := bnaccount.ABCSign(aliceSecret, [32]byte(aliceToBobTx.SigHash()))
	aliceToBobTx.Frames[0].Data = bnc.EncodeProofClaim(arenaAlgID, common.Hash{}, alicePK, aliceToBobSig)
	rcpt, err = hub.client.SendFrameTx(ctx, aliceToBobTx)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status, "Live Alice(0x8000 RV64IM) -> Bob(0x0002 ML-DSA-65) FrameTx must succeed")
	bobBal1, err := hub.client.Eth.BalanceAt(ctx, bobAddr, nil)
	r.NoError(err)
	r.Equal(new(big.Int).Add(bobBal0, amtAliceToBob), bobBal1)

	// Cross-Cipher FrameTx #2: Bob (0x0002 ML-DSA-65) -> Carol (ECDSA) (3 IOTX)!
	carolBal0, err := hub.client.Eth.BalanceAt(ctx, carolAddr, nil)
	r.NoError(err)
	amtBobToCarol := unit.ConvertIotxToRau(3)
	execToCarol, err := acctABI.Pack("execute", carolAddr, amtBobToCarol, []byte{})
	r.NoError(err)
	mlInfo, err := pqcrypto.Lookup(pqcrypto.AlgMLDSA65)
	r.NoError(err)
	bobToCarolTx := &types.FrameTx{
		ChainID: uint256.MustFromBig(hubChainID),
		Nonce:   1,
		Sender:  bobAddr,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: tipCap},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &adapterAddr, GasLimits: types.Limits{Execution: 5_000_000}, Value: new(uint256.Int), Data: bnc.EncodeProofClaim(uint16(pqcrypto.AlgMLDSA65), common.Hash{}, bobPK, make([]byte, mlInfo.SignatureSize))},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: validateCall},
			{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 200_000}, Value: new(uint256.Int), Data: execToCarol},
		},
	}
	bobToCarolSig, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, bobSK, bobToCarolTx.SigHash().Bytes(), nil)
	r.NoError(err)
	bobToCarolTx.Frames[0].Data = bnc.EncodeProofClaim(uint16(pqcrypto.AlgMLDSA65), common.Hash{}, bobPK, bobToCarolSig)
	rcpt, err = hub.client.SendFrameTx(ctx, bobToCarolTx)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status, "Live Bob(0x0002 ML-DSA-65) -> Carol(ECDSA) FrameTx must succeed")
	carolBal1, err := hub.client.Eth.BalanceAt(ctx, carolAddr, nil)
	r.NoError(err)
	r.Equal(new(big.Int).Add(carolBal0, amtBobToCarol), carolBal1)

	// Cross-Cipher Transfer #3: Carol (ECDSA) -> Alice (0x8000 RV64IM 0xef0101) (1 IOTX)!
	aliceBal0, err := hub.client.Eth.BalanceAt(ctx, aliceAddr, nil)
	r.NoError(err)
	amtCarolToAlice := unit.ConvertIotxToRau(1)
	rcpt, err = hub.client.SendTx(ctx, carolKey, &aliceAddr, amtCarolToAlice, 100_000, nil)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status)
	aliceBal1, err := hub.client.Eth.BalanceAt(ctx, aliceAddr, nil)
	r.NoError(err)
	r.Equal(new(big.Int).Add(aliceBal0, amtCarolToAlice), aliceBal1)
	t.Log("LIVE MVP 1 PASS: Alice(RV64IM 0x8000) -> Bob(ML-DSA-65) -> Carol(ECDSA) -> Alice verified over live Hub JSON-RPC!")

	// =========================================================================
	// PART 2: PLUGGABLE PQ CONSENSUS ARENA + UNIX-SOCKET SIDECARS (MVP 2)
	// =========================================================================
	cmqPlugin := subnet.NewCompactMQPlugin("CompactMQ", 3, 4)
	cmqKeys, err := cmqPlugin.KeyGen([]byte("live-compactmq-flagship-01"))
	r.NoError(err)

	alicePlugin := subnet.NewWOTSQuorumPlugin("Alice-WOTS-Quorum", 3, 4)
	aliceKeys, err := alicePlugin.KeyGen([]byte("live-alice-quorum-02"))
	r.NoError(err)

	bobPlugin := subnet.NewWOTSQuorumPlugin("Bob-WOTS-Quorum", 3, 4)
	bobKeys, err := bobPlugin.KeyGen([]byte("live-bob-quorum-03"))
	r.NoError(err)

	canaryPlugin := subnet.NewCanaryWeakPlugin("Canary-Weak-Trunc16", 3, 4)
	canaryKeys, err := canaryPlugin.KeyGen([]byte("live-canary-weak-04"))
	r.NoError(err)

	// Start real isolated Unix-socket Sidecars for CompactMQ & Alice Subnet!
	sockDir, err := os.MkdirTemp("/tmp", "bn-live-sc-*")
	r.NoError(err)
	defer os.RemoveAll(sockDir)

	cmqSock := filepath.Join(sockDir, "compactmq.sock")
	cmqSrv, err := subnet.StartSidecarServer(cmqSock, cmqPlugin, cmqKeys)
	r.NoError(err)
	defer cmqSrv.Close()
	cmqSidecar := subnet.DialSidecar(cmqSock)

	aliceSock := filepath.Join(sockDir, "alice.sock")
	aliceSrv, err := subnet.StartSidecarServer(aliceSock, alicePlugin, aliceKeys)
	r.NoError(err)
	defer aliceSrv.Close()
	aliceSidecar := subnet.DialSidecar(aliceSock)

	// Register all 4 subnets on live Hub LightClientRegistry!
	cmqID, _, err := subnet.RegisterSubnet(ctx, hub.client, deployerKey, registryAddr, cmqPlugin.Info(), cmqKeys.CommitteeRoot, unit.ConvertIotxToRau(100))
	r.NoError(err)
	r.Equal(uint32(0x9001), cmqID)

	aliceSubnetID, _, err := subnet.RegisterSubnet(ctx, hub.client, deployerKey, registryAddr, alicePlugin.Info(), aliceKeys.CommitteeRoot, unit.ConvertIotxToRau(20))
	r.NoError(err)
	r.Equal(uint32(0x9002), aliceSubnetID)

	bobSubnetID, _, err := subnet.RegisterSubnet(ctx, hub.client, deployerKey, registryAddr, bobPlugin.Info(), bobKeys.CommitteeRoot, unit.ConvertIotxToRau(20))
	r.NoError(err)
	r.Equal(uint32(0x9003), bobSubnetID)

	canaryBounty := unit.ConvertIotxToRau(50)
	canaryID, _, err := subnet.RegisterSubnet(ctx, hub.client, deployerKey, registryAddr, canaryPlugin.Info(), canaryKeys.CommitteeRoot, canaryBounty)
	r.NoError(err)
	r.Equal(uint32(0x9004), canaryID)

	// Helper to produce a real Sidecar-signed QC for a checkpoint header.
	signViaSidecar := func(sc *subnet.SidecarClient, hdr subnet.CheckpointHeader, vals []uint16) []byte {
		votes := make(map[uint16][]byte, len(vals))
		for _, idx := range vals {
			sig, err := sc.SignVote(ctx, idx, hdr)
			r.NoError(err)
			votes[idx] = sig
		}
		qc, err := sc.AggregateQC(ctx, hdr, votes)
		r.NoError(err)
		return qc
	}

	// Submit 2 live CompactMQ checkpoints via Unix-socket Sidecar -> verified in Hub 0x67000C!
	for h := uint64(1); h <= 2; h++ {
		hdr := subnet.CheckpointHeader{
			CommitteeRoot: cmqKeys.CommitteeRoot,
			SubnetID:      cmqID,
			Height:        h,
			Round:         0,
			BlockHash:     sha256.Sum256([]byte(fmt.Sprintf("compactmq-live-blk-%d", h))),
			OutboxRoot:    common.Hash{},
			Bitmap:        0b0111,
		}
		qc := signViaSidecar(cmqSidecar, hdr, []uint16{0, 1, 2})
		vGas, _, err := subnet.SubmitCheckpoint(ctx, hub.client, deployerKey, registryAddr, hdr, qc)
		r.NoError(err)
		r.Greater(vGas, uint64(0))
		t.Logf("CompactMQ (0x9001) live Hub checkpoint h=%d VERIFIED in 0x67000C: qcBytes=%d B, verifyGas=%d", h, len(qc), vGas)
	}

	// Submit 1 live checkpoint for Bob Subnet (0x9003).
	bobCpHdr := subnet.CheckpointHeader{
		CommitteeRoot: bobKeys.CommitteeRoot,
		SubnetID:      bobSubnetID,
		Height:        1,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("bob-live-blk-1")),
		OutboxRoot:    common.Hash{},
		Bitmap:        0b1011,
	}
	bobVotes := make(map[uint16][]byte)
	for _, idx := range []uint16{0, 1, 3} {
		v, err := bobPlugin.SignVote(idx, bobCpHdr, bobKeys.ValidatorKeys[idx])
		r.NoError(err)
		bobVotes[idx] = v
	}
	bobQC, err := bobPlugin.AggregateQC(bobCpHdr, bobVotes, bobKeys.AggregatorKey)
	r.NoError(err)
	bobGas, _, err := subnet.SubmitCheckpoint(ctx, hub.client, deployerKey, registryAddr, bobCpHdr, bobQC)
	r.NoError(err)
	t.Logf("Bob-WOTS-Quorum (0x9003) live Hub checkpoint h=1 VERIFIED in 0x67000C: qcBytes=%d B, verifyGas=%d", len(bobQC), bobGas)

	// =========================================================================
	// PART 3: LIVE CROSS-SUBNET PQ-ICM TRANSFER (ALICE -> HUB FIREWALL -> BOB)
	// =========================================================================
	// Generate BunkerNet Hub's SLH-DSA-SHA2-192s (0x0012) anchor keypair.
	hubAnchorPK, hubAnchorSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)

	inboxABI := bnc.SubnetInboxOutboxABI()
	aliceBoxArgs, err := inboxABI.Pack("", aliceSubnetID, uint16(pqcrypto.AlgSLHDSASHA2192s), hubAnchorPK)
	r.NoError(err)
	aliceBoxAddr, _, err := aliceChain.client.DeployContract(ctx, deployerKey, append(bnc.MustDecodeHex(bnc.SubnetInboxOutboxBin), aliceBoxArgs...), unit.ConvertIotxToRau(500), 15_000_000)
	r.NoError(err)

	bobBoxArgs, err := inboxABI.Pack("", bobSubnetID, uint16(pqcrypto.AlgSLHDSASHA2192s), hubAnchorPK)
	r.NoError(err)
	bobBoxAddr, _, err := bobChain.client.DeployContract(ctx, deployerKey, append(bnc.MustDecodeHex(bnc.SubnetInboxOutboxBin), bobBoxArgs...), unit.ConvertIotxToRau(500), 15_000_000)
	r.NoError(err)

	// Step 3a: Deposit 100 IOTX into Alice Subnet's Hub escrow.
	escrowDeposit := unit.ConvertIotxToRau(100)
	depCall, err := routerABI.Pack("depositToSubnet", aliceSubnetID, aliceAddr)
	r.NoError(err)
	rcpt, err = hub.client.SendTx(ctx, deployerKey, &routerAddr, escrowDeposit, 5_000_000, depCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status)

	// Step 3b: On LIVE Alice Subnet, Alice sends:
	//   seq 1: 25 IOTX to bobSubnetRecipient on Bob Subnet (0x9003) — within escrow
	//   seq 2: 90 IOTX to bobSubnetRecipient on Bob Subnet (0x9003) — exceeds remaining 75 IOTX escrow!
	transfer25 := unit.ConvertIotxToRau(25)
	transfer90 := unit.ConvertIotxToRau(90)
	sendToBobCall, err := inboxABI.Pack("sendToSubnet", bobSubnetID, bobSubnetRecipient)
	r.NoError(err)
	rcpt, err = aliceChain.client.SendTx(ctx, aliceKey, &aliceBoxAddr, transfer25, 5_000_000, sendToBobCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status)
	rcpt, err = aliceChain.client.SendTx(ctx, aliceKey, &aliceBoxAddr, transfer90, 5_000_000, sendToBobCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status)

	// Step 3c: Relayer reads live Alice Subnet outbox leaves + root, signs QC via Alice's Unix-socket Sidecar, anchors to Hub!
	aliceLeaves, aliceOutboxRoot, err := subnet.FetchOutboxLeaves(ctx, aliceChain.client, aliceBoxAddr)
	r.NoError(err)
	r.Len(aliceLeaves, 2)
	r.Equal(bnc.ComputeSortedMerkleRoot(aliceLeaves), aliceOutboxRoot)

	aliceLiveHeight, err := aliceChain.client.Eth.BlockNumber(ctx)
	r.NoError(err)
	aliceLiveHdr, err := aliceChain.client.Eth.HeaderByNumber(ctx, big.NewInt(int64(aliceLiveHeight)))
	r.NoError(err)

	aliceCpHdr := subnet.CheckpointHeader{
		CommitteeRoot: aliceKeys.CommitteeRoot,
		SubnetID:      aliceSubnetID,
		Height:        aliceLiveHeight,
		Round:         0,
		BlockHash:     aliceLiveHdr.Hash(),
		OutboxRoot:    aliceOutboxRoot,
		Bitmap:        0b0111,
	}
	aliceQC := signViaSidecar(aliceSidecar, aliceCpHdr, []uint16{0, 1, 2})
	aliceGas, _, err := subnet.SubmitCheckpoint(ctx, hub.client, deployerKey, registryAddr, aliceCpHdr, aliceQC)
	r.NoError(err)
	t.Logf("Alice-WOTS-Quorum (0x9002) live Hub checkpoint h=%d VERIFIED in 0x67000C: qcBytes=%d B, verifyGas=%d",
		aliceLiveHeight, len(aliceQC), aliceGas)

	// Step 3d: Relayer routes seq 1 (25 IOTX) through Hub SubnetEscrowRouter!
	proofSeq1 := bnc.ComputeSortedMerkleProof(aliceLeaves, 0)
	route1Call, err := routerABI.Pack("routeCrossSubnetTransfer", aliceSubnetID, bobSubnetID, aliceLiveHeight, uint64(1), aliceAddr, bobSubnetRecipient, transfer25, proofSeq1)
	r.NoError(err)
	rcpt, err = hub.client.SendTx(ctx, deployerKey, &routerAddr, nil, 5_000_000, route1Call)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status, "Hub Escrow Router must route 25 IOTX Alice -> Bob")

	// Step 3e: Live Escrow Firewall test: seq 2 (90 IOTX > remaining 75 IOTX) MUST REVERT!
	proofSeq2 := bnc.ComputeSortedMerkleProof(aliceLeaves, 1)
	route2Call, err := routerABI.Pack("routeCrossSubnetTransfer", aliceSubnetID, bobSubnetID, aliceLiveHeight, uint64(2), aliceAddr, bobSubnetRecipient, transfer90, proofSeq2)
	r.NoError(err)
	rcpt, err = hub.client.SendTx(ctx, deployerKey, &routerAddr, nil, 5_000_000, route2Call)
	r.NoError(err)
	r.NotEqual(types.ReceiptStatusSuccessful, rcpt.Status, "Live Hub Escrow Firewall MUST block over-escrow transfer!")

	// Step 3f: Relayer anchors Hub SLH-DSA-192s checkpoint onto LIVE Bob Subnet (verified via 0x64000B) & claims 25 IOTX!
	hubLeaves, hubPacketRoot, err := subnet.FetchHubPacketLeaves(ctx, hub.client, routerAddr)
	r.NoError(err)
	r.Len(hubLeaves, 2)
	r.Equal(bnc.ComputeSortedMerkleRoot(hubLeaves), hubPacketRoot)

	hubHeight, err := hub.client.Eth.BlockNumber(ctx)
	r.NoError(err)
	hubHdr, err := hub.client.Eth.HeaderByNumber(ctx, big.NewInt(int64(hubHeight)))
	r.NoError(err)
	hubAnchorSig, err := subnet.SignHubCheckpointAnchor(hubAnchorSK, hubHeight, hubHdr.Hash(), hubPacketRoot)
	r.NoError(err)

	updHubCall, err := inboxABI.Pack("updateHubCheckpoint", hubHeight, hubHdr.Hash(), hubPacketRoot, hubAnchorSig)
	r.NoError(err)
	rcpt, err = bobChain.client.SendTx(ctx, deployerKey, &bobBoxAddr, nil, 15_000_000, updHubCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status, "Live Bob Subnet must verify Hub SLH-DSA-192s anchor via 0x64000B")

	bobRecipBalBefore, err := bobChain.client.Eth.BalanceAt(ctx, bobSubnetRecipient, nil)
	r.NoError(err)
	hubProofSeq2 := bnc.ComputeSortedMerkleProof(hubLeaves, 1)
	claimCall, err := inboxABI.Pack("claimInbound", hubHeight, uint64(2), aliceSubnetID, aliceAddr, bobSubnetRecipient, transfer25, hubProofSeq2)
	r.NoError(err)
	rcpt, err = bobChain.client.SendTx(ctx, deployerKey, &bobBoxAddr, nil, 5_000_000, claimCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status, "Bob Subnet claimInbound must succeed")

	bobRecipBalAfter, err := bobChain.client.Eth.BalanceAt(ctx, bobSubnetRecipient, nil)
	r.NoError(err)
	r.Equal(new(big.Int).Add(bobRecipBalBefore, transfer25), bobRecipBalAfter, "Bob must receive exact 25 IOTX on live Bob Subnet!")
	t.Log("LIVE MVP 3 PASS: Alice Subnet (chain 4692) -> Hub Escrow Firewall (chain 4691) -> Bob Subnet (chain 4693) +25 IOTX delivered & over-escrow blocked!")

	// =========================================================================
	// PART 4: LIVE 1-TX RED-TEAM FRAUD PROOF AGAINST CANARY-WEAK (0x9004)
	// =========================================================================
	redBalBefore, err := hub.client.Eth.BalanceAt(ctx, redTeamAddr, nil)
	r.NoError(err)

	canaryHdrA := subnet.CheckpointHeader{
		CommitteeRoot: canaryKeys.CommitteeRoot,
		SubnetID:      canaryID,
		Height:        5,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("canary-live-fork-A")),
		OutboxRoot:    common.Hash{},
		Bitmap:        0b0111,
	}
	canaryHdrB := canaryHdrA
	canaryHdrB.Round = 1
	canaryHdrB.BlockHash = sha256.Sum256([]byte("canary-live-fork-B"))

	forgedA, err := subnet.ForgeCanaryWeakQC(canaryHdrA)
	r.NoError(err)
	forgedB, err := subnet.ForgeCanaryWeakQC(canaryHdrB)
	r.NoError(err)

	// Front-run-proof Commit -> wait 2 Hub blocks -> Reveal Fraud Proof to claim live 50 IOTX bounty!
	salt := sha256.Sum256([]byte("live-red-team-commit-salt"))
	commitHash, err := subnet.ComputeFraudProofCommitHash(ctx, hub.client, registryAddr, redTeamAddr, canaryHdrA, forgedA, canaryHdrB, forgedB, salt)
	r.NoError(err)
	commitRcpt, err := subnet.CommitFraudProof(ctx, hub.client, redTeamKey, registryAddr, canaryID, commitHash)
	r.NoError(err, "commitFraudProof against Canary-Weak must succeed on live Hub")

	targetBlk := commitRcpt.BlockNumber.Uint64() + 2
	for {
		curBlk, berr := hub.client.Eth.BlockNumber(ctx)
		r.NoError(berr)
		if curBlk >= targetBlk {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	_, err = subnet.RevealFraudProof(ctx, hub.client, redTeamKey, registryAddr, canaryHdrA, forgedA, canaryHdrB, forgedB, salt)
	r.NoError(err, "revealFraudProof against Canary-Weak must succeed on live Hub")

	redBalAfter, err := hub.client.Eth.BalanceAt(ctx, redTeamAddr, nil)
	r.NoError(err)
	// Red-teamer started with 100 IOTX and won 50 IOTX bounty (net of commit + reveal gas fees) -> > 45 IOTX net gain!
	r.Greater(redBalAfter.Cmp(new(big.Int).Add(redBalBefore, unit.ConvertIotxToRau(45))), 0, "Red-teamer must receive live 50 IOTX bounty payout!")

	// =========================================================================
	// PART 5: PRINT LIVE ON-CHAIN CONSENSUS ARENA SCORECARD FROM HUB
	// =========================================================================
	entries, err := subnet.FetchScorecard(ctx, hub.client, registryAddr)
	r.NoError(err)
	r.Len(entries, 4)
	r.Equal("ACTIVE", entries[0].Status)
	r.Equal("ACTIVE", entries[1].Status)
	r.Equal("ACTIVE", entries[2].Status)
	r.Equal("QUARANTINED", entries[3].Status)
	r.Equal(redTeamAddr, entries[3].FraudProver)
	r.Equal(int64(0), entries[3].BountyBalance.Int64())

	var sb strings.Builder
	sb.WriteString("\n=== LIVE BUNKERNET HUB ON-CHAIN CONSENSUS ARENA SCORECARD ===\n")
	sb.WriteString(fmt.Sprintf("%-8s %-20s %-22s %-11s %-7s %-5s %-8s %-11s %-12s\n",
		"ID", "NAME", "ALG FAMILY", "STATUS", "HEIGHT", "CPs", "QC(B)", "RV64_GAS", "BOUNTY(IOTX)"))
	for _, e := range entries {
		bountyIotx := new(big.Int).Div(e.BountyBalance, unit.ConvertIotxToRau(1))
		sb.WriteString(fmt.Sprintf("0x%04X   %-20s %-22s %-11s %-7d %-5d %-8d %-11d %s\n",
			e.SubnetID, e.Name, e.AlgFamily, e.Status, e.FinalizedHeight,
			e.TotalCheckpoints, e.LastQCBytes, e.LastVerifyGas, bountyIotx.String()))
	}
	t.Log(sb.String())
}
