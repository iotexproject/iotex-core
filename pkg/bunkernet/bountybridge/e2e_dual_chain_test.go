// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bountybridge

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/big"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	bnaccount "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/server/itx"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

type testLiveChain struct {
	name   string
	svr    *itx.Server
	rpcURL string
	client *subnet.RPCClient
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func bootTestChain(
	t *testing.T,
	name string,
	nativeChainID uint32,
	evmChainID uint32,
	enableBunkerNet bool,
	blockInterval time.Duration,
	funded map[common.Address]*big.Int,
) *testLiveChain {
	t.Helper()
	r := require.New(t)
	dir := t.TempDir()

	cfg := config.Default
	cfg.Genesis = genesis.TestDefault()
	cfg = deepcopy.Copy(cfg).(config.Config)

	cfg.Chain.ID = nativeChainID
	cfg.Chain.EVMNetworkID = evmChainID
	cfg.Chain.TrieDBPatchFile = ""
	cfg.Chain.EnableAsyncIndexWrite = false
	cfg.Chain.TrieDBPath = filepath.Join(dir, "trie.db")
	cfg.Chain.ChainDBPath = filepath.Join(dir, "chain.db")
	cfg.Chain.IndexDBPath = filepath.Join(dir, "index.db")
	cfg.Chain.StakingIndexDBPath = filepath.Join(dir, "stakingindex.db")
	cfg.Chain.ContractStakingIndexDBPath = filepath.Join(dir, "contractindex.db")
	cfg.Chain.BloomfilterIndexDBPath = filepath.Join(dir, "bloomfilter.db")
	cfg.Chain.CandidateIndexDBPath = filepath.Join(dir, "candidate.db")
	cfg.Chain.BlobStoreDBPath = filepath.Join(dir, "blob.db")
	cfg.Chain.HistoryIndexPath = ""
	cfg.DB.DbPath = filepath.Join(dir, "state.db")
	cfg.System.SystemLogDBPath = filepath.Join(dir, "systemlog.db")
	cfg.Consensus.RollDPoS.ConsensusDBPath = filepath.Join(dir, "consensus.db")
	if cfg.ActPool.Store != nil {
		cfg.ActPool.Store.Datadir = filepath.Join(dir, "actpool")
	}
	cfg.System.HTTPStatsPort = 0
	cfg.System.HTTPAdminPort = 0

	cfg.Network.Port = freeLocalPort(t)
	cfg.Network.BootstrapNodes = nil
	cfg.API.GRPCPort = freeLocalPort(t)
	cfg.API.HTTPPort = freeLocalPort(t)
	cfg.API.WebSocketPort = 0
	cfg.Plugins[config.GatewayPlugin] = true
	cfg.ActPool.MinGasPriceStr = "0"
	cfg.ActPool.MaxGasLimitPerPool = 500_000_000
	cfg.Consensus.Scheme = config.StandaloneScheme
	cfg.Genesis.BlockInterval = blockInterval
	cfg.Genesis.ActionGasLimit = 50_000_000
	cfg.Genesis.BunkerNetBlockGasLimit = 200_000_000

	for ethAddr, bal := range funded {
		ioAddr, err := address.FromBytes(ethAddr.Bytes())
		r.NoError(err)
		cfg.Genesis.InitBalanceMap[ioAddr.String()] = bal.String()
	}
	cfg.Genesis.AtlanticBlockHeight = 1
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	cfg.Genesis.AtlanticBlockHeight = 1
	if enableBunkerNet {
		cfg.Genesis.BunkerNetBlockHeight = 1
	} else {
		cfg.Genesis.BunkerNetBlockHeight = 0
	}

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
		c, dErr := subnet.DialRPC(cCtx, rpcURL)
		if dErr != nil {
			return false
		}
		blk, bErr := c.Eth.BlockNumber(cCtx)
		if bErr != nil || blk < 1 {
			c.Close()
			return false
		}
		cli = c
		return true
	}, 25*time.Second, 150*time.Millisecond, "%s failed to start on %s", name, rpcURL)

	t.Cleanup(func() {
		if cli != nil {
			cli.Close()
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = svr.Stop(stopCtx)
	})
	return &testLiveChain{name: name, svr: svr, rpcURL: rpcURL, client: cli}
}

func waitForBlockHeight(t *testing.T, ctx context.Context, cli *subnet.RPCClient, target uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		b, err := cli.Eth.BlockNumber(ctx)
		return err == nil && b >= target
	}, 30*time.Second, 60*time.Millisecond, "timed out waiting for block %d", target)
}

func erc20BalanceOf(t *testing.T, ctx context.Context, cli *subnet.RPCClient, tokenAddr, acct common.Address) *big.Int {
	t.Helper()
	erc20ABI := bnc.TestERC20ABI()
	data, err := erc20ABI.Pack("balanceOf", acct)
	require.NoError(t, err)
	raw, err := cli.CallContract(ctx, tokenAddr, data)
	require.NoError(t, err)
	vals, err := erc20ABI.Unpack("balanceOf", raw)
	require.NoError(t, err)
	return vals[0].(*big.Int)
}

// TestEndToEndDualChainIoTeXAndZcashBountyBridges boots TWO real IoTeX blockchains
// side-by-side (`Origin IoTeX Atlantic Chain 4689` + `BunkerNet Hub Chain 4691`)
// together with an Equihash Zcash chain and proves BOTH zero-custody bounty settlement
// channels end-to-end with zero cryptographic mocks:
//
//  1. Channel 1 (Origin IoTeX SLH-DSA-SHA2-192s Bounty Escrow):
//     - Sponsor locks 500 IOTX + 1,000 TestUSDC targeting BunkerNet cipher 0x8004
//     (plus an expiring 75 IOTX bounty to prove refundExpiredBounty).
//     - White-hat hunter breaks cipher 0x8004 on BunkerNet Hub (commitBreak + revealBreak
//     on 0x670002 BountyVault).
//     - BunkerNet Hub signs the finalized kill Merkle root with SLH-DSA-SHA2-192s (16,224 B).
//     - Hunter submits claimWithKillProof on Origin IoTeX redirecting payout to a fresh
//     cold address; Origin IoTeX verifies the 16,224 B SLH-DSA-SHA2-192s signature via
//     native 0x64000B and pays out 500 IOTX + 1,000 TestUSDC!
//
//  2. Channel 2 (Zcash RV64IM SPV Light Client + CLTV Vault + ML-KEM-768 + 2-of-3 FROST):
//     - Sponsor locks 25 TAZ (2,500,000,000 zatoshis) in the CLTV P2SH Zcash vault (t2...)
//     with a 53-byte "BNKZEC01" OP_RETURN tag targeting Canary subnet 0x9004, mined into
//     an Equihash Zcash block.
//     - Relayer registers the Zcash header + SPV Merkle proof on ZcashBountyRegistry.sol
//     on BunkerNet Hub (verified on-chain inside 0x67000C RV64IM Sandbox!).
//     - Hunter slays Canary subnet 0x9004 on BunkerNet Hub (commitFraudProof + revealFraudProof)
//     and submits an ML-KEM-768 encrypted utest1... Orchard Unified Address claim.
//     - The 2-of-3 FROST committee verifies Hub's SLH-DSA-SHA2-192s kill proof, decrypts the
//     utest1... Orchard receiver, co-signs via 2-of-3 FROST(secp256k1), and settles the
//     25 TAZ shielded Orchard payout!
func TestEndToEndDualChainIoTeXAndZcashBountyBridges(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Generate fresh actors & BunkerNet Hub SLH-DSA-SHA2-192s anchor keypair.
	deployerKey, err := crypto.GenerateKey()
	r.NoError(err)
	deployerAddr := crypto.PubkeyToAddress(deployerKey.PublicKey)

	sponsorKey, err := crypto.GenerateKey()
	r.NoError(err)
	sponsorAddr := crypto.PubkeyToAddress(sponsorKey.PublicKey)

	hunterKey, err := crypto.GenerateKey()
	r.NoError(err)
	hunterAddr := crypto.PubkeyToAddress(hunterKey.PublicKey)

	freshColdKey, err := crypto.GenerateKey()
	r.NoError(err)
	freshColdAddr := crypto.PubkeyToAddress(freshColdKey.PublicKey)

	impostorKey, err := crypto.GenerateKey()
	r.NoError(err)

	hubAnchorPK, hubAnchorSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	r.NoError(err)
	r.Len(hubAnchorPK, 48)
	r.Len(hubAnchorSK, 96)

	// =========================================================================
	// BOOT CHAIN 1 (Origin IoTeX Atlantic 4689) & CHAIN 2 (BunkerNet Hub 4691)
	// =========================================================================
	originFunds := map[common.Address]*big.Int{
		deployerAddr: unit.ConvertIotxToRau(50_000),
		sponsorAddr:  unit.ConvertIotxToRau(50_000),
		hunterAddr:   unit.ConvertIotxToRau(1_000),
	}
	hubFunds := map[common.Address]*big.Int{
		deployerAddr: unit.ConvertIotxToRau(200_000),
		sponsorAddr:  unit.ConvertIotxToRau(50_000),
		hunterAddr:   unit.ConvertIotxToRau(50_000),
		crypto.PubkeyToAddress(impostorKey.PublicKey): unit.ConvertIotxToRau(1_000),
	}

	originChain := bootTestChain(t, "Origin-IoTeX-Atlantic", 1, 4689, false, 120*time.Millisecond, originFunds)
	hubChain := bootTestChain(t, "BunkerNet-Hub-4691", 3, 4691, true, 80*time.Millisecond, hubFunds)

	originRPC := originChain.client
	hubRPC := hubChain.client
	r.Equal(uint64(4689), originRPC.ChainID.Uint64())
	r.Equal(uint64(4691), hubRPC.ChainID.Uint64())

	// =========================================================================
	// SETUP BUNKERNET HUB: REGISTER 0x8000..0x8004 CIPHERS & 0x9001..0x9004 SUBNETS
	// =========================================================================
	abcBin := bnaccount.ABCTemplateBytecode()
	reg0Call, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		abcBin,
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCSigSize),
		uint64(15_000_000),
		"name=ABC-WOTS-w16#bunkernet/wots-w16-abc",
	)
	r.NoError(err)
	rcpt, err := hubRPC.SendTx(ctx, deployerKey, &bunkernet.AddrCipherRegistry, nil, 30_000_000, reg0Call)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rcpt.Status)

	day1, err := arsenal.Day1Arsenal()
	r.NoError(err)
	var rung1Desc arsenal.CipherDescriptor
	for idx := 0; idx < 4; idx++ {
		d := day1[idx]
		callData, pErr := bunkernet.PackRegistryCall(
			"registerArenaScheme",
			uint8(d.Kind),
			d.Code,
			d.PubKeySize,
			d.PubKeySize,
			d.SigSize,
			d.MaxVerifyGas,
			d.MetadataURI,
		)
		r.NoError(pErr)
		regRcpt, sErr := hubRPC.SendTx(ctx, deployerKey, &bunkernet.AddrCipherRegistry, nil, 30_000_000, callData)
		r.NoError(sErr)
		r.Equal(types.ReceiptStatusSuccessful, regRcpt.Status)
		if idx == 3 {
			rung1Desc = d
		}
	}
	const targetCipher0x8004 = uint16(0x8004)
	r.Equal(arsenal.CipherCanaryRung1Trunc, rung1Desc.ID)
	cipher8004CodeHash := rung1Desc.CodeHash

	// Reserve BountyVault challenge for 0x8004 immediately so 24-block anchor delay matures while we deploy contracts!
	rung1Seed := []byte("dual-chain-e2e-rung1-seed-0x8004")
	rung1PK, err := rung1Desc.PublicKey(rung1Seed)
	r.NoError(err)
	curHubBlk, err := hubRPC.Eth.BlockNumber(ctx)
	r.NoError(err)
	vaultLockUntil := curHubBlk + bunkernet.MinLockBlocks + 500
	cfgHash := bunkernet.ChallengeConfigHash(targetCipher0x8004, deployerAddr, vaultLockUntil, bunkernet.SigEUFCMA, rung1PK, nil)
	resvCall, err := bunkernet.PackVaultCall("reserveChallenge", cfgHash)
	r.NoError(err)
	resvRcpt, err := hubRPC.SendTx(ctx, deployerKey, &bunkernet.AddrBountyVault, nil, 5_000_000, resvCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, resvRcpt.Status)
	vaultAnchorHeight := resvRcpt.BlockNumber.Uint64() + bunkernet.AnchorDelayBlocks

	// Deploy LightClientRegistry on BunkerNet Hub and register subnets 0x9001..0x9004 (Canary).
	lcRegAddr, _, err := hubRPC.DeployContract(ctx, deployerKey, bnc.MustDecodeHex(bnc.LightClientRegistryBin), nil, 25_000_000)
	r.NoError(err)

	canaryPlugin := subnet.NewCanaryWeakPlugin("Canary-Weak-0x9004", 3, 4)
	canaryKeys, err := canaryPlugin.KeyGen([]byte("canary-0x9004-e2e-seed"))
	r.NoError(err)
	var canarySubnetID uint32
	for i := 0; i < 4; i++ {
		pInfo := canaryPlugin.Info()
		pInfo.Name = fmt.Sprintf("Subnet-%d", i+1)
		bounty := big.NewInt(0)
		if i == 3 {
			pInfo.Name = "Canary-Trunc16-0x9004"
			bounty = unit.ConvertIotxToRau(50)
		}
		sid, _, regErr := subnet.RegisterSubnet(ctx, hubRPC, deployerKey, lcRegAddr, pInfo, canaryKeys.CommitteeRoot, bounty)
		r.NoError(regErr)
		if i == 3 {
			canarySubnetID = sid
		}
	}
	r.Equal(uint32(0x9004), canarySubnetID)
	canary9004CodeHash := crypto.Keccak256Hash(canaryPlugin.Info().VerifyQCBin)

	// =========================================================================
	// CHANNEL 1 SETUP ON ORIGIN IOTEX: LOCK 500 IOTX + 1,000 TestUSDC + EXPIRING BOUNTY
	// =========================================================================
	escrowAddr, _, err := DeployBunkerBountyEscrow(
		ctx,
		originRPC,
		deployerKey,
		4691,
		pqcrypto.AlgSLHDSASHA2192s,
		hubAnchorPK,
	)
	r.NoError(err)

	// Deploy TestUSDC (6 decimals) on Origin IoTeX and mint 5,000 TestUSDC to Sponsor.
	erc20ABI := bnc.TestERC20ABI()
	usdcCtor, err := erc20ABI.Pack("", "Test USD Coin", "TestUSDC", uint8(6))
	r.NoError(err)
	usdcAddr, _, err := originRPC.DeployContract(ctx, deployerKey, append(bnc.MustDecodeHex(bnc.TestERC20Bin), usdcCtor...), nil, 10_000_000)
	r.NoError(err)

	usdc1000 := big.NewInt(1_000_000_000) // 1,000.000000 TestUSDC
	mintCall, err := erc20ABI.Pack("mint", sponsorAddr, big.NewInt(5_000_000_000))
	r.NoError(err)
	mintRcpt, err := originRPC.SendTx(ctx, deployerKey, &usdcAddr, nil, 1_000_000, mintCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, mintRcpt.Status)

	approveCall, err := erc20ABI.Pack("approve", escrowAddr, usdc1000)
	r.NoError(err)
	appRcpt, err := originRPC.SendTx(ctx, sponsorKey, &usdcAddr, nil, 1_000_000, approveCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, appRcpt.Status)

	nowUnix := uint64(time.Now().Unix())
	activeExpiry := nowUnix + 3600

	// Escrow #1: 400 IOTX initial + 100 IOTX top-up = 500 IOTX targeting cipher 0x8004!
	iotxEscrowID, _, err := CreateNativeBounty(
		ctx,
		originRPC,
		sponsorKey,
		escrowAddr,
		unit.ConvertIotxToRau(400),
		TargetKindCipherVault,
		uint32(targetCipher0x8004),
		cipher8004CodeHash,
		activeExpiry,
	)
	r.NoError(err)
	_, err = TopUpNativeBounty(ctx, originRPC, sponsorKey, escrowAddr, iotxEscrowID, unit.ConvertIotxToRau(100))
	r.NoError(err)

	// Escrow #2: 1,000 TestUSDC targeting cipher 0x8004!
	usdcEscrowID, _, err := CreateERC20Bounty(
		ctx,
		originRPC,
		sponsorKey,
		escrowAddr,
		usdcAddr,
		usdc1000,
		TargetKindCipherVault,
		uint32(targetCipher0x8004),
		cipher8004CodeHash,
		activeExpiry,
	)
	r.NoError(err)

	// Escrow #3: Short-expiry 75 IOTX bounty targeting an unbroken hardened cipher (0x8001) to prove refundExpiredBounty!
	originHdr, err := originRPC.Eth.HeaderByNumber(ctx, nil)
	r.NoError(err)
	shortExpiry := originHdr.Time + 1
	expiringEscrowID, _, err := CreateNativeBounty(
		ctx,
		originRPC,
		sponsorKey,
		escrowAddr,
		unit.ConvertIotxToRau(75),
		TargetKindCipherVault,
		0x8001,
		day1[0].CodeHash,
		shortExpiry,
	)
	r.NoError(err)

	watched, err := WatchBountyCreatedEvents(ctx, originRPC, escrowAddr, 1)
	r.NoError(err)
	r.Len(watched, 3, "relayer event watcher must discover all 3 Origin IoTeX escrows")

	// =========================================================================
	// CHANNEL 2 SETUP ON ZCASH + BUNKERNET HUB: 25 TAZ DEPOSIT -> RV64IM 0x67000C SPV
	// =========================================================================
	frostKeys, err := GenerateFROSTKeySet(2, 3, nil)
	r.NoError(err)
	mlkemDK, mlkemEKBytes, err := GenerateMLKEM768KeyPair(nil)
	r.NoError(err)

	sponsorCompPK := crypto.CompressPubkey(&sponsorKey.PublicKey)
	zcashVault, err := NewZcashCLTVVault(ZcashTestnet, frostKeys.GroupPubKey33[:], sponsorCompPK, 3_500_000)
	r.NoError(err)
	r.True(strings.HasPrefix(zcashVault.P2SHAddress, "t2"))

	simZcash := NewSimulatedZcashTestnet(zcashVault)
	zcashRegAddr, _, err := DeployZcashBountyRegistry(
		ctx,
		hubRPC,
		deployerKey,
		lcRegAddr,
		simZcash.EquihashN,
		simZcash.EquihashK,
		simZcash.NBits,
		zcashVault.ScriptHash20,
		frostKeys.GroupPubKey33[:],
		mlkemEKBytes,
	)
	r.NoError(err)

	// Sponsor locks 25 TAZ (2,500,000,000 zatoshis) into the Zcash CLTV P2SH vault with BNKZEC01 tag targeting 0x9004!
	const bounty25TAZ = uint64(2_500_000_000)
	minedZecBlk, _, zecDepTxid, zecDepVout, zecSPVProof, err := simZcash.MineBountyDepositTx(
		bounty25TAZ,
		4691,
		TargetKindConsensusSubnet,
		canarySubnetID,
		canary9004CodeHash,
	)
	r.NoError(err)

	// Relayer submits Zcash header + SPV Merkle proof to ZcashBountyRegistry on BunkerNet Hub (0x67000C RV64IM verifies on-chain!).
	depID, onChainSPVGas, verifiedZecBlkHash, _, err := RegisterZcashBountyDeposit(
		ctx,
		hubRPC,
		deployerKey,
		zcashRegAddr,
		zecDepTxid,
		zecDepVout,
		bounty25TAZ,
		TargetKindConsensusSubnet,
		canarySubnetID,
		canary9004CodeHash,
		zecSPVProof,
	)
	r.NoError(err)
	r.Equal(int64(1), depID.Int64())
	r.Greater(onChainSPVGas, uint64(100_000))
	r.Equal(common.Hash(minedZecBlk.BlockHash), verifiedZecBlkHash)
	t.Logf("On-Hub 0x67000C Zcash Equihash + SPV Deposit verified! depositId=%s verifyGas=%d zcashBlockHash=%s",
		depID, onChainSPVGas, verifiedZecBlkHash.Hex())

	// Duplicate (zcashTxid, depositVoutIdx) replay MUST revert on-chain!
	_, _, _, _, dupErr := RegisterZcashBountyDeposit(
		ctx,
		hubRPC,
		deployerKey,
		zcashRegAddr,
		zecDepTxid,
		zecDepVout,
		bounty25TAZ,
		TargetKindConsensusSubnet,
		canarySubnetID,
		canary9004CodeHash,
		zecSPVProof,
	)
	r.Error(dupErr, "duplicate Zcash UTXO registration must revert")

	// =========================================================================
	// OPEN & BREAK 0x8004 VAULT + SLAY 0x9004 CANARY SUBNET ON BUNKERNET HUB
	// =========================================================================
	waitForBlockHeight(t, ctx, hubRPC, vaultAnchorHeight+1)
	anchorHash, err := FetchIoTeXBlockHash(ctx, hubRPC, vaultAnchorHeight)
	r.NoError(err)
	da, db := bunkernet.SelfTestDigests(4691, targetCipher0x8004, anchorHash, rung1PK)
	_, sigA, sigB, err := rung1Desc.SignSelfTests(rung1Seed, da, db)
	r.NoError(err)

	createVaultCall, err := bunkernet.PackVaultCall(
		"createSignatureVault",
		targetCipher0x8004,
		vaultLockUntil,
		rung1PK,
		[32]byte{},
		rung1Desc.CorpusURI,
		vaultAnchorHeight,
		sigA,
		sigB,
	)
	r.NoError(err)
	cvRcpt, err := hubRPC.SendTx(ctx, deployerKey, &bunkernet.AddrBountyVault, bunkernet.MinBountyStake, 45_000_000, createVaultCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, cvRcpt.Status)
	const vaultID8004 = uint64(1)

	// Read live Vault #1 record and solve 0x8004 (Canary Rung 1) for hunterAddr!
	vRec := bunkernet.Vault{
		VaultId:  vaultID8004,
		SchemeId: targetCipher0x8004,
		Mode:     bunkernet.SigEUFCMA,
	}
	targetDigest := bunkernet.TargetDigest(4691, vRec, hunterAddr)
	forgedRung1Sig, err := arsenal.SolveCanaryRung1(rung1PK, da, sigA, targetDigest)
	r.NoError(err)

	var breakSalt [32]byte
	copy(breakSalt[:], "hunter-0x8004-commit-salt")
	breakCommitHash := bunkernet.CommitHash(4691, vRec, hunterAddr, breakSalt, forgedRung1Sig)
	commitBreakCall, err := bunkernet.PackVaultCall("commitBreak", vaultID8004, breakCommitHash)
	r.NoError(err)
	cbRcpt, err := hubRPC.SendTx(ctx, hunterKey, &bunkernet.AddrBountyVault, bunkernet.ClaimBond, 5_000_000, commitBreakCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, cbRcpt.Status)
	revealReadyBlk := cbRcpt.BlockNumber.Uint64() + bunkernet.MinRevealBlocks

	// While waiting for 0x8004's 24-block MinRevealBlocks window, Hunter ALSO slays Canary Subnet 0x9004!
	hdrA := subnet.CheckpointHeader{
		CommitteeRoot: canaryKeys.CommitteeRoot,
		SubnetID:      canarySubnetID,
		Height:        1,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("canary-fork-A")),
		Bitmap:        0b0111,
	}
	hdrB := subnet.CheckpointHeader{
		CommitteeRoot: canaryKeys.CommitteeRoot,
		SubnetID:      canarySubnetID,
		Height:        1,
		Round:         1,
		BlockHash:     sha256.Sum256([]byte("canary-fork-B")),
		Bitmap:        0b0111,
	}
	qcA, err := subnet.ForgeCanaryWeakQC(hdrA)
	r.NoError(err)
	qcB, err := subnet.ForgeCanaryWeakQC(hdrB)
	r.NoError(err)
	var fraudSalt [32]byte
	copy(fraudSalt[:], "hunter-0x9004-fraud-salt")
	fpCommit, err := subnet.ComputeFraudProofCommitHash(ctx, hubRPC, lcRegAddr, hunterAddr, hdrA, qcA, hdrB, qcB, fraudSalt)
	r.NoError(err)
	fpCommitRcpt, err := subnet.CommitFraudProof(ctx, hubRPC, hunterKey, lcRegAddr, canarySubnetID, fpCommit)
	r.NoError(err)
	waitForBlockHeight(t, ctx, hubRPC, fpCommitRcpt.BlockNumber.Uint64()+2)
	_, err = subnet.RevealFraudProof(ctx, hubRPC, hunterKey, lcRegAddr, hdrA, qcA, hdrB, qcB, fraudSalt)
	r.NoError(err)

	// Now reveal 0x8004 break on 0x670002 once MinRevealBlocks matures!
	waitForBlockHeight(t, ctx, hubRPC, revealReadyBlk)
	revealBreakCall, err := bunkernet.PackVaultCall("revealBreak", vaultID8004, uint64(1), breakSalt, forgedRung1Sig)
	r.NoError(err)
	rbRcpt, err := hubRPC.SendTx(ctx, hunterKey, &bunkernet.AddrBountyVault, nil, 30_000_000, revealBreakCall)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, rbRcpt.Status)
	t.Logf("Hunter %s broke BOTH cipher 0x8004 (blk %d) and Canary subnet 0x9004 on BunkerNet Hub!",
		hunterAddr.Hex(), rbRcpt.BlockNumber.Uint64())

	// =========================================================================
	// SETTLE CHANNEL 1 ON ORIGIN IOTEX VIA 0x64000B SLH-DSA-SHA2-192s KILL PROOF
	// =========================================================================
	coldBalBefore, err := originRPC.Eth.BalanceAt(ctx, freshColdAddr, nil)
	r.NoError(err)
	r.Zero(coldBalBefore.Sign())
	r.Zero(erc20BalanceOf(t, ctx, originRPC, usdcAddr, freshColdAddr).Sign())

	// Build & submit SLH-DSA-SHA2-192s kill claim for Escrow #1 (500 IOTX -> freshColdAddr)!
	claim1, hubSnap, err := BuildKillClaim(
		ctx,
		hubRPC,
		lcRegAddr,
		hubAnchorSK,
		hubAnchorPK,
		originRPC,
		escrowAddr,
		iotxEscrowID,
		freshColdAddr,
		hunterKey,
	)
	r.NoError(err)
	r.Len(claim1.HubSlhDsaSig, 16224, "SLH-DSA-SHA2-192s signature must be 16,224 bytes")
	r.GreaterOrEqual(len(hubSnap.Kills), 3, "Hub kill Merkle tree must contain 0x8004 + vault #1 + 0x9004")

	// Negative check: tampered redirect signature MUST revert on Origin IoTeX!
	badClaim := *claim1
	badClaim.WinnerPayoutAuthSig = append([]byte(nil), claim1.WinnerPayoutAuthSig...)
	badClaim.WinnerPayoutAuthSig[0] ^= 0xff
	_, badErr := SubmitKillClaim(ctx, originRPC, hunterKey, escrowAddr, iotxEscrowID, &badClaim)
	r.Error(badErr, "tampered EIP-191 redirect signature must revert")

	// Valid 0x64000B SLH-DSA-SHA2-192s claim settles 500 IOTX to freshColdAddr!
	claim1Rcpt, err := SubmitKillClaim(ctx, originRPC, hunterKey, escrowAddr, iotxEscrowID, claim1)
	r.NoError(err)
	t.Logf("Origin IoTeX Escrow #1 (500 IOTX) settled via 0x64000B SLH-DSA-SHA2-192s! tx=%s gasUsed=%d",
		claim1Rcpt.TxHash.Hex(), claim1Rcpt.GasUsed)

	coldBalAfter, err := originRPC.Eth.BalanceAt(ctx, freshColdAddr, nil)
	r.NoError(err)
	r.Equal(0, coldBalAfter.Cmp(unit.ConvertIotxToRau(500)), "freshColdAddr must receive exact 500 IOTX")

	// Build & submit SLH-DSA-SHA2-192s kill claim for Escrow #2 (1,000 TestUSDC -> freshColdAddr)!
	claim2, _, err := BuildKillClaim(
		ctx,
		hubRPC,
		lcRegAddr,
		hubAnchorSK,
		hubAnchorPK,
		originRPC,
		escrowAddr,
		usdcEscrowID,
		freshColdAddr,
		hunterKey,
	)
	r.NoError(err)
	claim2Rcpt, err := SubmitKillClaim(ctx, originRPC, hunterKey, escrowAddr, usdcEscrowID, claim2)
	r.NoError(err)
	t.Logf("Origin IoTeX Escrow #2 (1,000 TestUSDC) settled via 0x64000B SLH-DSA-SHA2-192s! tx=%s gasUsed=%d",
		claim2Rcpt.TxHash.Hex(), claim2Rcpt.GasUsed)
	r.Equal(0, erc20BalanceOf(t, ctx, originRPC, usdcAddr, freshColdAddr).Cmp(usdc1000))

	// Double-claim replay on Escrow #1 MUST revert!
	_, replayErr := SubmitKillClaim(ctx, originRPC, hunterKey, escrowAddr, iotxEscrowID, claim1)
	r.Error(replayErr)

	// Verify Escrow #3 (75 IOTX expiring bounty) refunds cleanly to Sponsor once block.timestamp > shortExpiry!
	r.Eventually(func() bool {
		h, hErr := originRPC.Eth.HeaderByNumber(ctx, nil)
		return hErr == nil && h.Time > shortExpiry
	}, 10*time.Second, 200*time.Millisecond)
	sponsorBalBeforeRefund, err := originRPC.Eth.BalanceAt(ctx, sponsorAddr, nil)
	r.NoError(err)
	// Trigger refund from deployerKey so Sponsor's balance delta is purely +75 IOTX (zero gas deduction on sponsorAddr!).
	_, err = RefundExpiredBounty(ctx, originRPC, deployerKey, escrowAddr, expiringEscrowID)
	r.NoError(err)
	sponsorBalAfterRefund, err := originRPC.Eth.BalanceAt(ctx, sponsorAddr, nil)
	r.NoError(err)
	refundDelta := new(big.Int).Sub(sponsorBalAfterRefund, sponsorBalBeforeRefund)
	r.Equal(0, refundDelta.Cmp(unit.ConvertIotxToRau(75)), "Sponsor must receive full 75 IOTX principal refund")

	// =========================================================================
	// SETTLE CHANNEL 2 ON ZCASH: ML-KEM-768 ENCRYPTED utest1... CLAIM + 2-of-3 FROST
	// =========================================================================
	var hunterOrchardRaw [43]byte
	for i := range hunterOrchardRaw {
		hunterOrchardRaw[i] = byte(0x70 + i)
	}
	hunterShieldedUA, err := NewOrchardUnifiedAddress(ZcashTestnet, hunterOrchardRaw)
	r.NoError(err)
	r.True(strings.HasPrefix(hunterShieldedUA, "utest1"))

	mlkemEnvelope, err := EncryptShieldedPayoutClaim(
		mlkemEKBytes,
		ZcashTestnet,
		hunterShieldedUA,
		"Hunter 0x9004 Shielded Orchard Payout",
		4691,
		TargetKindConsensusSubnet,
		canarySubnetID,
		canary9004CodeHash,
		hunterAddr,
	)
	r.NoError(err)

	// Non-winner impostor trying to claim 0x9004's Zcash pool MUST revert on-chain!
	_, _, impErr := SubmitShieldedPayoutClaim(
		ctx,
		hubRPC,
		impostorKey,
		zcashRegAddr,
		TargetKindConsensusSubnet,
		canarySubnetID,
		mlkemEnvelope,
	)
	r.Error(impErr, "non-winner impostor must be rejected by ZcashBountyRegistry")

	// Verified on-chain winner submits ML-KEM-768 encrypted Orchard Unified Address claim!
	zcashClaimID, _, err := SubmitShieldedPayoutClaim(
		ctx,
		hubRPC,
		hunterKey,
		zcashRegAddr,
		TargetKindConsensusSubnet,
		canarySubnetID,
		mlkemEnvelope,
	)
	r.NoError(err)
	r.Equal(int64(1), zcashClaimID.Int64())

	// 2-of-3 FROST committee (using signers #1 and #3, i.e., indices {0, 2}) verifies
	// SLH-DSA-SHA2-192s Hub kill proof, decrypts ML-KEM-768 utest1... UA, co-signs via FROST,
	// and settles the 25 TAZ shielded Orchard note!
	coord := &ZcashFROSTCoordinator{
		Network:                 ZcashTestnet,
		HubRPC:                  hubRPC,
		RegistrarKey:            deployerKey,
		LightClientRegistryAddr: lcRegAddr,
		ZcashRegistryAddr:       zcashRegAddr,
		HubAnchorPK:             hubAnchorPK,
		HubAnchorSK:             hubAnchorSK,
		Vault:                   zcashVault,
		MLKEMDecapKey:           mlkemDK,
		FROSTKeys:               frostKeys,
		ActiveSignerIndices:     []int{0, 2}, // 2-of-3 threshold quorum!
		Executor:                simZcash,
	}
	settledSummary, err := coord.SettleClaim(ctx, zcashClaimID, nil, nil)
	r.NoError(err)
	r.Equal(bounty25TAZ, settledSummary.Zatoshis)
	r.Equal(hunterShieldedUA, settledSummary.RecipientUnifiedUA)
	r.Equal(hunterOrchardRaw, settledSummary.OrchardReceiver43)
	r.NotEqual(common.Hash{}, settledSummary.HubSettlementTxHash)

	shieldedBal, notes, err := simZcash.ShieldedOrchardBalance(hunterShieldedUA)
	r.NoError(err)
	r.Equal(bounty25TAZ, shieldedBal, "Hunter's utest1... Orchard wallet must receive 25 TAZ (2,500,000,000 zatoshis)")
	r.Len(notes, 1)

	onChainClaim, err := GetZcashClaim(ctx, hubRPC, zcashRegAddr, zcashClaimID)
	r.NoError(err)
	r.True(onChainClaim.Settled)
	r.Len(onChainClaim.FrostSignature, FROSTSignatureBytes)
	t.Logf("Zcash 25 TAZ Shielded Orchard Payout settled via 2-of-3 FROST! ua=%s... cmx=0x%x hubSettleTx=%s",
		hunterShieldedUA[:24], notes[0].CommitmentCmx[:8], settledSummary.HubSettlementTxHash.Hex())
}
