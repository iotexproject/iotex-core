// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	bnaccount "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

func reserveFreeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func mineStandardDPForTest(t *testing.T, tier *ECCTierSpec, tierSeed, miner string, startNonce int) (PoUWSubmitRequest, int) {
	t.Helper()
	for nonceIdx := startNonce; nonceIdx < startNonce+5000; nonceIdx++ {
		wn := fmt.Sprintf("batch-dp-%d", nonceIdx)
		sa, sb := tier.deriveStartScalars(tierSeed, strings.ToLower(miner), wn)
		a := new(big.Int).Set(sa)
		b := new(big.Int).Set(sb)
		px, py := tier.linearPoint(a, b)
		if px == nil {
			a.Add(a, big.NewInt(1))
			px, py = tier.linearPoint(a, b)
		}
		x, y := new(big.Int).Set(px), new(big.Int).Set(py)
		var num, den, lam, nx, ny big.Int
		for step := uint64(1); step <= PoUWDirectReplayMaxSteps; step++ {
			j := rhoBranchIndex(x)
			br := &tier.steps[j]
			if x.Cmp(br.rx) == 0 {
				tx, ty, ta, tb, err := tier.replayRhoSegment(a, b, 1)
				require.NoError(t, err)
				x, y, a, b = tx, ty, ta, tb
			} else {
				num.Sub(br.ry, y)
				if num.Sign() < 0 {
					num.Add(&num, tier.p)
				}
				den.Sub(br.rx, x)
				if den.Sign() < 0 {
					den.Add(&den, tier.p)
				}
				den.ModInverse(&den, tier.p)
				lam.Mul(&num, &den)
				lam.Mod(&lam, tier.p)
				nx.Mul(&lam, &lam)
				nx.Sub(&nx, x)
				nx.Sub(&nx, br.rx)
				nx.Mod(&nx, tier.p)
				ny.Sub(x, &nx)
				ny.Mul(&lam, &ny)
				ny.Sub(&ny, y)
				ny.Mod(&ny, tier.p)
				x.Set(&nx)
				y.Set(&ny)
				a.Add(a, br.u)
				if a.Cmp(tier.n) >= 0 {
					a.Sub(a, tier.n)
				}
				b.Add(b, br.v)
				if b.Cmp(tier.n) >= 0 {
					b.Sub(b, tier.n)
				}
			}
			if trailingZeroBitsBig(x, tier.Bits) >= tier.BaseDpBits {
				return PoUWSubmitRequest{
					Miner:     miner,
					TierID:    tier.ID,
					WalkNonce: wn,
					Steps:     step,
					EndA:      fmtHexBig(a),
					EndB:      fmtHexBig(b),
					EndX:      fmtHexBig(x),
					EndY:      fmtHexBig(y),
				}, nonceIdx + 1
			}
		}
	}
	t.Fatal("failed to find DP within 5000 candidate walks")
	return PoUWSubmitRequest{}, 0
}

func TestCachedBobXMSSHeightDetection(t *testing.T) {
	r := require.New(t)
	dataDir := t.TempDir()

	rk, err := loadOrCreateKeys(dataDir)
	r.NoError(err)

	// Simulate production bunkerpq-testnet-1 cached sidecar-keys.json where Bob was generated at height=8 (256 leaves),
	// while new deployments default bobXMSSHeight = 14.
	r.Equal(uint8(14), bobXMSSHeight)

	cmqPlugin := subnet.NewCompactMQPlugin("CompactMQ-GF256", 3, 4)
	aliceLegacy := subnet.NewWOTSQuorumPlugin("Alice-WOTS-Quorum", 3, 4)
	aliceLegacy.XMSSHeight = 8
	bobLegacy := subnet.NewWOTSQuorumPlugin("Bob-WOTS-Quorum", 3, 4)
	bobLegacy.XMSSHeight = 8
	canaryPlugin := subnet.NewCanaryWeakPlugin("Canary-Trunc16-RedTeam", 3, 4)

	scGen, err := loadOrGenerateSidecarKeys(dataDir, rk, cmqPlugin, aliceLegacy, bobLegacy, canaryPlugin)
	r.NoError(err)
	r.Equal(uint8(8), extractWOTSQuorumXMSSHeight(scGen.Bob))

	// Now initialize plugins with new default height=14 and load from cached sidecar-keys.json:
	// both plugins MUST auto-adapt to height=8 so existing on-chain CommitteeRoots verify cleanly!
	aliceReload := subnet.NewWOTSQuorumPlugin("Alice-WOTS-Quorum", 3, 4)
	aliceReload.XMSSHeight = aliceXMSSHeight
	bobReload := subnet.NewWOTSQuorumPlugin("Bob-WOTS-Quorum", 3, 4)
	bobReload.XMSSHeight = bobXMSSHeight

	scLoaded, err := loadOrGenerateSidecarKeys(dataDir, rk, cmqPlugin, aliceReload, bobReload, canaryPlugin)
	r.NoError(err)
	r.Equal(uint8(8), aliceReload.XMSSHeight)
	r.Equal(uint8(8), bobReload.XMSSHeight)
	r.Equal(scGen.Bob.CommitteeRoot, scLoaded.Bob.CommitteeRoot)

	// Verify signing with reloaded bobPlugin produces a valid RV64IM QC under the cached h=8 CommitteeRoot!
	hdr := subnet.CheckpointHeader{
		CommitteeRoot: scLoaded.Bob.CommitteeRoot,
		SubnetID:      0x9003,
		Height:        2,
		Round:         0,
		BlockHash:     sha256.Sum256([]byte("cached-h8-bob-test")),
		Bitmap:        0b1011,
	}
	votes := make(map[uint16][]byte)
	for _, idx := range []uint16{0, 1, 3} {
		sig, sErr := bobReload.SignVote(idx, hdr, scLoaded.Bob.ValidatorKeys[idx])
		r.NoError(sErr)
		votes[idx] = sig
	}
	qc, err := bobReload.AggregateQC(hdr, votes, scLoaded.Bob.AggregatorKey)
	r.NoError(err)
	valid, gasUsed, err := bobReload.VerifyQC(hdr, qc)
	r.NoError(err)
	r.True(valid)
	r.Greater(gasUsed, uint64(0))
}

func TestBunkerNetDeliverablesEndToEnd(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dataDir := t.TempDir()
	rk, err := loadOrCreateKeys(dataDir)
	r.NoError(err)
	st, err := loadStateStore(dataDir)
	r.NoError(err)

	hubFunds := map[common.Address]*big.Int{
		rk.DeployerAddr: unit.ConvertIotxToRau(100_000),
		rk.FaucetAddr:   unit.ConvertIotxToRau(int64(PoUWMiningReserveBPQ)),
		rk.RelayerAddr:  unit.ConvertIotxToRau(50_000),
		rk.AliceAddr:    unit.ConvertIotxToRau(10_000),
		rk.BobAddr:      unit.ConvertIotxToRau(10_000),
		rk.CarolAddr:    unit.ConvertIotxToRau(10_000),
	}
	subnetFunds := map[common.Address]*big.Int{
		rk.DeployerAddr: unit.ConvertIotxToRau(10_000_000),
		rk.FaucetAddr:   unit.ConvertIotxToRau(10_000_000),
		rk.AliceAddr:    unit.ConvertIotxToRau(10_000),
		rk.BobAddr:      unit.ConvertIotxToRau(10_000),
	}

	// =========================================================================
	// 1. PERSISTENT DB BACKWARD COMPATIBILITY & RESTART VERIFICATION
	// =========================================================================
	hubSpec := chainSpec{
		Name:          "BunkerNet-Hub-Test",
		DirName:       "hub",
		NativeChainID: 3,
		EVMChainID:    4691,
		HTTPPort:      reserveFreeTCPPort(t),
		GRPCPort:      reserveFreeTCPPort(t),
		P2PPort:       reserveFreeTCPPort(t),
	}
	hubBoot1, err := startPersistentChain(ctx, dataDir, hubSpec, hubFunds, 180*time.Millisecond)
	r.NoError(err)

	// Send a transaction and mine several blocks so persistent trie/chain DB is populated beyond genesis.
	txRcpt, err := hubBoot1.client.SendTx(ctx, rk.Carol, &rk.AliceAddr, unit.ConvertIotxToRau(1), 100_000, nil)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, txRcpt.Status)
	preStopHeight, err := hubBoot1.client.Eth.BlockNumber(ctx)
	r.NoError(err)
	r.GreaterOrEqual(preStopHeight, uint64(2))
	hubBoot1.Stop()

	// Restart itx.NewServer on the EXACT same persistent DB directory (fresh ports) and verify
	// clean startup without replaying old blocks or losing state.
	hubSpec.HTTPPort = reserveFreeTCPPort(t)
	hubSpec.GRPCPort = reserveFreeTCPPort(t)
	hubSpec.P2PPort = reserveFreeTCPPort(t)
	hubChain, err := startPersistentChain(ctx, dataDir, hubSpec, hubFunds, 180*time.Millisecond)
	r.NoError(err)
	defer hubChain.Stop()

	postRestartHeight, err := hubChain.client.Eth.BlockNumber(ctx)
	r.NoError(err)
	r.GreaterOrEqual(postRestartHeight, preStopHeight)
	savedRcpt, err := hubChain.client.Eth.TransactionReceipt(ctx, txRcpt.TxHash)
	r.NoError(err)
	r.NotNil(savedRcpt)
	r.Equal(txRcpt.BlockNumber.Uint64(), savedRcpt.BlockNumber.Uint64())

	// Start Subnets 0x9002 (Alice) and 0x9003 (Bob) with Unix sidecars for live PQ-ICM testing.
	s9002Port := reserveFreeTCPPort(t)
	s9002Chain, err := startPersistentChain(ctx, dataDir, chainSpec{
		Name:          "Subnet-9002-Alice-Test",
		DirName:       "subnet-9002",
		NativeChainID: 3002,
		EVMChainID:    46912,
		HTTPPort:      s9002Port,
		P2PPort:       reserveFreeTCPPort(t),
	}, subnetFunds, 180*time.Millisecond)
	r.NoError(err)
	defer s9002Chain.Stop()

	s9003Port := reserveFreeTCPPort(t)
	s9003Chain, err := startPersistentChain(ctx, dataDir, chainSpec{
		Name:          "Subnet-9003-Bob-Test",
		DirName:       "subnet-9003",
		NativeChainID: 3003,
		EVMChainID:    46913,
		HTTPPort:      s9003Port,
		P2PPort:       reserveFreeTCPPort(t),
	}, subnetFunds, 180*time.Millisecond)
	r.NoError(err)
	defer s9003Chain.Stop()

	// Use fast h=8 XMSS trees for test keygen speed while verifying sidecar servers & leaf budget logic.
	cmqPlugin := subnet.NewCompactMQPlugin("CompactMQ-GF256", 3, 4)
	alicePlugin := subnet.NewWOTSQuorumPlugin("Alice-WOTS-Quorum", 3, 4)
	alicePlugin.XMSSHeight = 8
	bobPlugin := subnet.NewWOTSQuorumPlugin("Bob-WOTS-Quorum", 3, 4)
	bobPlugin.XMSSHeight = 8
	canaryPlugin := subnet.NewCanaryWeakPlugin("Canary-Trunc16-RedTeam", 3, 4)

	scKeys, err := loadOrGenerateSidecarKeys(dataDir, rk, cmqPlugin, alicePlugin, bobPlugin, canaryPlugin)
	r.NoError(err)

	// Use a short /tmp socket dir because macOS Unix domain socket paths are capped at 104 bytes.
	sockDir, err := os.MkdirTemp("/tmp", "bn-sock-*")
	r.NoError(err)
	defer os.RemoveAll(sockDir)

	aliceSock := filepath.Join(sockDir, "s9002.sock")
	aliceSrv, err := subnet.StartSidecarServer(aliceSock, alicePlugin, scKeys.Alice)
	r.NoError(err)
	defer aliceSrv.Close()

	bobSock := filepath.Join(sockDir, "s9003.sock")
	bobSrv, err := subnet.StartSidecarServer(bobSock, bobPlugin, scKeys.Bob)
	r.NoError(err)
	defer bobSrv.Close()

	cfg := stackConfig{
		DataDir:            dataDir,
		HubRPCPort:         hubSpec.HTTPPort,
		HubGRPCPort:        hubSpec.GRPCPort,
		Subnet9002RPCPort:  s9002Port,
		Subnet9003RPCPort:  s9003Port,
		APIPort:            reserveFreeTCPPort(t),
		BlockInterval:      180 * time.Millisecond,
		CheckpointInterval: 5 * time.Second,
	}
	stack := &bunkerStack{
		cfg:          cfg,
		startedAt:    time.Now(),
		keys:         rk,
		state:        st,
		hub:          hubChain,
		subnet9002:   s9002Chain,
		subnet9003:   s9003Chain,
		cmqPlugin:    cmqPlugin,
		alicePlugin:  alicePlugin,
		bobPlugin:    bobPlugin,
		canaryPlugin: canaryPlugin,
		sidecarKeys:  scKeys,
		aliceSrv:     aliceSrv,
		aliceSidecar: subnet.DialSidecar(aliceSock),
		bobSrv:       bobSrv,
		bobSidecar:   subnet.DialSidecar(bobSock),
		cipherBench:  newCipherBenchCache(),
	}
	pouwEng, err := newPoUWEngine(stack, dataDir)
	r.NoError(err)
	stack.pouw = pouwEng
	stack.api = newAPIServer(stack)

	ts := httptest.NewServer(stack.api.http.Handler)
	defer ts.Close()
	stack.cfg.PublicBaseURL = ts.URL

	// =========================================================================
	// 2. DELIVERABLE 1.2: CANONICAL IIP-64 §10.1 CREATE2 DEPLOYMENT & IDEMPOTENCY
	// =========================================================================
	r.NoError(stack.ensureCanonicalIIP64Contracts(ctx))

	wantRuntimeHashes := map[common.Address]common.Hash{
		common.HexToAddress(pq.CanonicalCreate2Deployer):    crypto.Keccak256Hash(pq.MustDecodeHex(canonicalArachnidRuntimeHex)),
		common.HexToAddress(pq.PQProofVerifierAdapterAddr):  common.HexToHash("0x51d2221479a0b4326a1653ca5c8956d78481474d45430eeb6a198710392366c1"),
		common.HexToAddress(pq.EIP8141FrameOpsAddr):         common.HexToHash("0x50260acb8a6813e85c714a1890c018190c72a715fd42ea94ee05ca52dc1ddb71"),
		common.HexToAddress(pq.IoTeXPQAccountSingletonAddr): common.HexToHash("0xd650355a3f6ad5be539786ba74068f4354931472e33bc8ec375fc58979d1b56d"),
		common.HexToAddress(pq.IoTeXPQAccountFactoryAddr):   common.HexToHash("0xcc5658e00f47b68fc17368ceb1d0697c1cb3803cf337d50e1eb46bcac12156d7"),
		params.FrameTxExpiryVerifier:                        crypto.Keccak256Hash(params.FrameTxExpiryVerifierCode),
	}
	for addr, wantHash := range wantRuntimeHashes {
		code, cErr := hubChain.client.Eth.CodeAt(ctx, addr, nil)
		r.NoError(cErr)
		r.NotEmpty(code, "expected deployed runtime code at %s", addr.Hex())
		r.Equal(wantHash, crypto.Keccak256Hash(code), "runtime codehash mismatch at %s", addr.Hex())
	}

	// Verify live eth_call on IoTeXPQAccountFactory.computeSingleAddress matches Mainnet Chain 4689 conformance vector!
	var mldsaSeed [mldsa65.SeedSize]byte
	for i := range mldsaSeed {
		mldsaSeed[i] = byte(i)
	}
	mldsaPub, _ := mldsa65.NewKeyFromSeed(&mldsaSeed)
	mldsaPubBytes, err := mldsaPub.MarshalBinary()
	r.NoError(err)
	compCD, err := pq.IoTeXPQAccountFactoryABI().Pack(
		"computeSingleAddress",
		uint16(0x0002),
		mldsaPubBytes,
		common.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000001"),
	)
	r.NoError(err)
	compOut, err := hubChain.client.CallContract(ctx, common.HexToAddress(pq.IoTeXPQAccountFactoryAddr), compCD)
	r.NoError(err)
	compVals, err := pq.IoTeXPQAccountFactoryABI().Unpack("computeSingleAddress", compOut)
	r.NoError(err)
	r.Equal("0xc82D69522293812a238752E44d3cE98eC7017FAa", compVals[0].(common.Address).Hex())

	// Second call to ensureCanonicalIIP64Contracts must be 100% idempotent (0 txs sent).
	nonceBefore, err := hubChain.client.Eth.PendingNonceAt(ctx, rk.DeployerAddr)
	r.NoError(err)
	r.NoError(stack.ensureCanonicalIIP64Contracts(ctx))
	nonceAfter, err := hubChain.client.Eth.PendingNonceAt(ctx, rk.DeployerAddr)
	r.NoError(err)
	r.Equal(nonceBefore, nonceAfter, "idempotent ensureCanonicalIIP64Contracts should not send txs")

	// =========================================================================
	// 3. SEED MINIMAL HUB CONTRACTS, CIPHERS (0x8000..0x8006), & SUBNETS (0x9001..0x9004)
	// =========================================================================
	regAddr, _, err := hubChain.client.DeployContract(ctx, rk.Deployer, bnc.MustDecodeHex(bnc.LightClientRegistryBin), nil, 25_000_000)
	r.NoError(err)
	routerArgs, err := bnc.SubnetEscrowRouterABI().Pack("", regAddr)
	r.NoError(err)
	routerAddr, _, err := hubChain.client.DeployContract(ctx, rk.Deployer, append(bnc.MustDecodeHex(bnc.SubnetEscrowRouterBin), routerArgs...), nil, 25_000_000)
	r.NoError(err)

	// Register 0x8000 ABC-WOTS-w16 + Day-1 Arsenal 0x8001..0x8006 on 0x670001 so all Rung 1-3 ciphers are live on Hub!
	cipherRegAddr := bunkernet.AddrCipherRegistry
	abcCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		bnaccount.ABCTemplateBytecode(),
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCPubKeySize),
		uint32(bnaccount.ABCSigSize),
		uint64(15_000_000),
		"name=ABC-WOTS-w16#bunkernet/wots-w16-abc",
	)
	r.NoError(err)
	_, err = hubChain.client.SendTx(ctx, rk.Deployer, &cipherRegAddr, nil, 30_000_000, abcCall)
	r.NoError(err)

	var schemesMeta []SchemeMeta
	day1, err := arsenal.Day1Arsenal()
	r.NoError(err)
	var rung1Desc arsenal.CipherDescriptor
	sid := uint16(0x8001)
	for _, desc := range day1 {
		cd, pErr := bunkernet.PackRegistryCall(
			"registerArenaScheme",
			uint8(desc.Kind),
			desc.Code,
			desc.PubKeySize,
			desc.PubKeySize,
			desc.SigSize,
			desc.MaxVerifyGas,
			desc.MetadataURI,
		)
		r.NoError(pErr)
		rcpt, sErr := hubChain.client.SendTx(ctx, rk.Deployer, &cipherRegAddr, nil, 30_000_000, cd)
		r.NoError(sErr)
		r.Equal(types.ReceiptStatusSuccessful, rcpt.Status)
		schemesMeta = append(schemesMeta, SchemeMeta{
			SchemeID: sid,
			ID:       fmt.Sprintf("0x%04x", sid),
			Name:     desc.Name,
			Family:   desc.Family,
			Kind:     uint8(desc.Kind),
		})
		if sid == 0x8004 {
			rung1Desc = desc
		}
		sid++
	}

	// Register 0x9001..0x9004 on LightClientRegistry and anchor initial checkpoints.
	id9001, _, err := subnet.RegisterSubnet(ctx, hubChain.client, rk.Deployer, regAddr, cmqPlugin.Info(), scKeys.CMQ.CommitteeRoot, unit.ConvertIotxToRau(100))
	r.NoError(err)
	r.Equal(uint32(0x9001), id9001)

	id9002, _, err := subnet.RegisterSubnet(ctx, hubChain.client, rk.Deployer, regAddr, alicePlugin.Info(), scKeys.Alice.CommitteeRoot, unit.ConvertIotxToRau(20))
	r.NoError(err)
	r.Equal(uint32(0x9002), id9002)

	id9003, _, err := subnet.RegisterSubnet(ctx, hubChain.client, rk.Deployer, regAddr, bobPlugin.Info(), scKeys.Bob.CommitteeRoot, unit.ConvertIotxToRau(20))
	r.NoError(err)
	r.Equal(uint32(0x9003), id9003)

	id9004, _, err := subnet.RegisterSubnet(ctx, hubChain.client, rk.Deployer, regAddr, canaryPlugin.Info(), scKeys.Can.CommitteeRoot, unit.ConvertIotxToRau(50))
	r.NoError(err)
	r.Equal(uint32(0x9004), id9004)

	// Deploy 0x9002 SubnetInboxOutbox & deposit 100 BPQ into 0x9002 escrow.
	inboxABI := bnc.SubnetInboxOutboxABI()
	s9002Args, err := inboxABI.Pack("", uint32(0x9002), uint16(pqcrypto.AlgSLHDSASHA2192s), rk.HubAnchorPK)
	r.NoError(err)
	s9002BoxAddr, _, err := s9002Chain.client.DeployContract(ctx, rk.Deployer, append(bnc.MustDecodeHex(bnc.SubnetInboxOutboxBin), s9002Args...), unit.ConvertIotxToRau(500), 15_000_000)
	r.NoError(err)

	dep9002, err := bnc.SubnetEscrowRouterABI().Pack("depositToSubnet", uint32(0x9002), rk.AliceAddr)
	r.NoError(err)
	_, err = hubChain.client.SendTx(ctx, rk.Deployer, &routerAddr, unit.ConvertIotxToRau(100), 5_000_000, dep9002)
	r.NoError(err)

	// Submit height=1 checkpoint for 0x9004 Canary.
	canHdr1 := subnet.CheckpointHeader{
		CommitteeRoot: scKeys.Can.CommitteeRoot,
		SubnetID:      0x9004,
		Height:        1,
		BlockHash:     sha256.Sum256([]byte("test-canary-cp-1")),
		Bitmap:        0b0111,
	}
	canQC1, err := subnet.ForgeCanaryWeakQC(canHdr1)
	r.NoError(err)
	_, _, err = subnet.SubmitCheckpoint(ctx, hubChain.client, rk.Deployer, regAddr, canHdr1, canQC1)
	r.NoError(err)

	r.NoError(st.Update(func(s *StackState) {
		s.Bootstrapped = true
		s.Contracts.LightClientRegistry = regAddr.Hex()
		s.Contracts.SubnetEscrowRouter = routerAddr.Hex()
		s.Contracts.Subnet9002InboxOutbox = s9002BoxAddr.Hex()
		s.Schemes = schemesMeta
		s.ActiveCanaryID = "0x9004"
		s.Subnets = map[uint32]*SubnetMeta{
			0x9001: {SubnetID: 0x9001, ID: "0x9001", Name: "CompactMQ-GF256", AlgFamily: cmqPlugin.Info().AlgFamily},
			0x9002: {SubnetID: 0x9002, ID: "0x9002", Name: "Alice-WOTS-Quorum", AlgFamily: alicePlugin.Info().AlgFamily},
			0x9003: {SubnetID: 0x9003, ID: "0x9003", Name: "Bob-WOTS-Quorum", AlgFamily: bobPlugin.Info().AlgFamily},
			0x9004: {SubnetID: 0x9004, ID: "0x9004", Name: "Canary-Trunc16-RedTeam", AlgFamily: canaryPlugin.Info().AlgFamily},
		}
	}))

	// =========================================================================
	// 4. DELIVERABLE 4.1: SUBNET 0x9003 ESCROWS, RPC PROXY & BIDIRECTIONAL PQ-ICM
	// =========================================================================
	r.NoError(stack.ensureSubnet9003AndEscrows(ctx))
	snapAfterEscrow := st.Snapshot()
	r.NotEmpty(snapAfterEscrow.Contracts.Subnet9003InboxOutbox)

	esc9001, err := stack.readSubnetEscrowBalance(ctx, routerAddr, 0x9001)
	r.NoError(err)
	r.Equal(0, esc9001.Cmp(unit.ConvertIotxToRau(200)), "0x9001 Flagship BPQ-0 escrow should be funded with 200 BPQ")

	esc9003, err := stack.readSubnetEscrowBalance(ctx, routerAddr, 0x9003)
	r.NoError(err)
	r.GreaterOrEqual(esc9003.Cmp(unit.ConvertIotxToRau(50)), 0, "0x9003 escrow should have >= 50 BPQ")

	// Verify /rpc/9003 and /rpc/subnet-9003 CORS JSON-RPC proxy routes
	for _, rpcPath := range []string{"/rpc/9003", "/rpc/subnet-9003"} {
		rpcResp, pErr := http.Post(ts.URL+rpcPath, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
		r.NoError(pErr)
		var rpcBody map[string]any
		r.NoError(json.NewDecoder(rpcResp.Body).Decode(&rpcBody))
		_ = rpcResp.Body.Close()
		r.Equal("0xb741", rpcBody["result"], "expected EVMChainID 46913 (0xb741) on %s", rpcPath)
	}

	// Execute 2 Bidirectional PQ-ICM pulses:
	//   Pulse 1: 0x9002 (Alice) -> 0x9003 (Bob) (1 BPQ)
	//   Pulse 2: 0x9003 (Bob)   -> 0x9002 (Alice) (1 BPQ)
	s9003BoxAddr := common.HexToAddress(snapAfterEscrow.Contracts.Subnet9003InboxOutbox)
	esc9002Start, err := stack.readSubnetEscrowBalance(ctx, routerAddr, 0x9002)
	r.NoError(err)
	esc9003Start, err := stack.readSubnetEscrowBalance(ctx, routerAddr, 0x9003)
	r.NoError(err)

	r.NoError(stack.runBidirectionalPQICMPulse(ctx, regAddr, routerAddr, s9002BoxAddr, s9003BoxAddr))
	esc9002After1, err := stack.readSubnetEscrowBalance(ctx, routerAddr, 0x9002)
	r.NoError(err)
	esc9003After1, err := stack.readSubnetEscrowBalance(ctx, routerAddr, 0x9003)
	r.NoError(err)
	r.Equal(0, new(big.Int).Sub(esc9002Start, esc9002After1).Cmp(unit.ConvertIotxToRau(1)))
	r.Equal(0, new(big.Int).Sub(esc9003After1, esc9003Start).Cmp(unit.ConvertIotxToRau(1)))

	r.NoError(stack.runBidirectionalPQICMPulse(ctx, regAddr, routerAddr, s9002BoxAddr, s9003BoxAddr))
	esc9002After2, err := stack.readSubnetEscrowBalance(ctx, routerAddr, 0x9002)
	r.NoError(err)
	esc9003After2, err := stack.readSubnetEscrowBalance(ctx, routerAddr, 0x9003)
	r.NoError(err)
	r.Equal(0, esc9002After2.Cmp(esc9002Start))
	r.Equal(0, esc9003After2.Cmp(esc9003Start))

	// Verify Bob XMSS h=8 leaf-budget protection stops cleanly at maxLeaves - 4 (252) without error.
	cpSkip, _, err := stack.anchorBobWOTSCheckpoint(ctx, regAddr, s9003BoxAddr, 251)
	r.NoError(err)
	r.Equal(uint64(0), cpSkip, "expected clean leaf-budget stop at seq >= maxLeaves-4")

	// =========================================================================
	// 5. DELIVERABLE 2: AUTO-RESPAWN CANARY (0x9004 QUARANTINED -> 0x9005 SPAWNED)
	// =========================================================================
	hdrA := subnet.CheckpointHeader{
		CommitteeRoot: scKeys.Can.CommitteeRoot,
		SubnetID:      0x9004,
		Height:        2,
		BlockHash:     sha256.Sum256([]byte("slay-0x9004-A")),
		Bitmap:        0b0111,
	}
	hdrB := subnet.CheckpointHeader{
		CommitteeRoot: scKeys.Can.CommitteeRoot,
		SubnetID:      0x9004,
		Height:        2,
		BlockHash:     sha256.Sum256([]byte("slay-0x9004-B")),
		Bitmap:        0b0111,
	}
	qcA, err := subnet.ForgeCanaryWeakQC(hdrA)
	r.NoError(err)
	qcB, err := subnet.ForgeCanaryWeakQC(hdrB)
	r.NoError(err)
	_, err = subnet.SubmitFraudProof(ctx, hubChain.client, rk.Carol, regAddr, hdrA, qcA, hdrB, qcB)
	r.NoError(err)

	// Trigger auto-respawn -> spawns 0x9005 (Canary-Trunc16-E2, 50 BPQ open bounty)!
	r.NoError(stack.ensureActiveCanary(ctx))
	stack.api.invalidateNetworkCache()

	// Check /api/network fields: iip64Contracts, subnet9003Height, activeCanaryId, canaryEpochsSlain
	netResp, err := http.Get(ts.URL + "/api/network")
	r.NoError(err)
	var netPayload map[string]any
	r.NoError(json.NewDecoder(netResp.Body).Decode(&netPayload))
	_ = netResp.Body.Close()

	r.Equal("0x9005", netPayload["activeCanaryId"])
	r.Equal(float64(1), netPayload["canaryEpochsSlain"])
	r.Greater(netPayload["subnet9003Height"].(float64), float64(0))

	iip64Map, ok := netPayload["iip64Contracts"].(map[string]any)
	r.True(ok)
	r.Equal(pq.CanonicalCreate2Deployer, iip64Map["create2Deployer"])
	r.Equal(pq.PQProofVerifierAdapterAddr, iip64Map["pqProofVerifierAdapter"])
	r.Equal(pq.EIP8141FrameOpsAddr, iip64Map["eip8141FrameOps"])
	r.Equal(pq.IoTeXPQAccountSingletonAddr, iip64Map["iotexPqAccountImpl"])
	r.Equal(pq.IoTeXPQAccountFactoryAddr, iip64Map["iotexPqAccountFactory"])
	r.Equal(params.FrameTxExpiryVerifier.Hex(), iip64Map["frameTxExpiryVerifier"])
	r.Equal(bunkernet.AddrPQVerifier.Hex(), iip64Map["pqVerifier"])
	r.Equal(common.HexToAddress("0x000000000000000000000000000000000064000C").Hex(), iip64Map["disabledAlgOracle"])

	// Verify /api/targets/canary/bundle.json resolves to 0x9005 and /api/targets/0x9005/verifier.bin returns binary
	canBundleResp, err := http.Get(ts.URL + "/api/targets/canary/bundle.json")
	r.NoError(err)
	var canBundle map[string]any
	r.NoError(json.NewDecoder(canBundleResp.Body).Decode(&canBundle))
	_ = canBundleResp.Body.Close()
	r.Equal("0x9005", canBundle["id"])
	r.Equal("Active", canBundle["status"])
	r.Equal(float64(50), canBundle["bountyBpq"])

	verResp, err := http.Get(ts.URL + "/api/targets/0x9005/verifier.bin")
	r.NoError(err)
	verBytes := new(bytes.Buffer)
	_, err = verBytes.ReadFrom(verResp.Body)
	_ = verResp.Body.Close()
	r.NoError(err)
	r.Equal(canaryPlugin.Info().VerifyQCBin, verBytes.Bytes())

	// Verify /api/targets/0x9004/attack.py auto-redirects to live 0x9005 with clear banner!
	atk9004Resp, err := http.Get(ts.URL + "/api/targets/0x9004/attack.py")
	r.NoError(err)
	atk9004Buf := new(bytes.Buffer)
	_, _ = atk9004Buf.ReadFrom(atk9004Resp.Body)
	_ = atk9004Resp.Body.Close()
	r.Equal(http.StatusOK, atk9004Resp.StatusCode)
	atk9004Py := atk9004Buf.String()
	r.Contains(atk9004Py, "[Auto-Respawn] Epoch #1 (0x9004) was already slain; targeting live active Canary 0x9005 (50 BPQ open bounty)!")
	r.Contains(atk9004Py, "/api/targets/0x9005/bundle.json")

	// =========================================================================
	// 6. DELIVERABLE 3: ALL TARGETS attack.py, PY_COMPILE & HASH/0x64000B/0x67000C PARITY
	// =========================================================================
	targetsResp, err := http.Get(ts.URL + "/api/targets")
	r.NoError(err)
	var targetItems []targetSummaryItem
	r.NoError(json.NewDecoder(targetsResp.Body).Decode(&targetItems))
	_ = targetsResp.Body.Close()
	r.NotEmpty(targetItems)
	// First item must be the active Rung 0 Canary 0x9005; slain 0x9004 must sort below active targets.
	r.Equal("0x9005", targetItems[0].ID)

	scriptsByID := make(map[string]string)
	for _, it := range targetItems {
		r.NotEmpty(it.AttackScriptURL, "every target in /api/targets must expose attackScriptUrl (%s)", it.ID)
		sResp, gErr := http.Get(it.AttackScriptURL)
		r.NoError(gErr)
		r.Equal(http.StatusOK, sResp.StatusCode, "GET %s returned %d", it.AttackScriptURL, sResp.StatusCode)
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(sResp.Body)
		_ = sResp.Body.Close()
		scriptsByID[it.ID] = buf.String()
	}
	scriptsByID["0x9004_redirect"] = atk9004Py

	if pyBin, lookErr := exec.LookPath("python3"); lookErr == nil {
		pyDir := t.TempDir()
		for idKey, codeStr := range scriptsByID {
			p := filepath.Join(pyDir, fmt.Sprintf("attack_%s.py", strings.ReplaceAll(idKey, "0x", "x")))
			r.NoError(os.WriteFile(p, []byte(codeStr), 0o755))
			cmd := exec.CommandContext(ctx, pyBin, "-m", "py_compile", p)
			out, cErr := cmd.CombinedOutput()
			r.NoError(cErr, "python3 -m py_compile failed for %s: %s", idKey, string(out))
		}

		// Execute the auto-redirected 0x9004 -> 0x9005 Canary attack.py live against Hub 0x67000C!
		canaryScriptPath := filepath.Join(pyDir, "attack_x9004_redirect.py")
		runCanary := exec.CommandContext(ctx, pyBin, canaryScriptPath, "--prover", rk.CarolAddr.Hex())
		canOut, cErr := runCanary.CombinedOutput()
		r.NoError(cErr, "canary attack.py execution failed: %s", string(canOut))
		r.Contains(string(canOut), "[Auto-Respawn] Epoch #1 (0x9004) was already slain; targeting live active Canary 0x9005")
		r.Contains(string(canOut), "[LIVE 0x67000C] Header A -> success=True valid=1")
		r.Contains(string(canOut), "[LIVE 0x67000C] Header B -> success=True valid=1")

		// Verify --ai-prompt flag on 0x8004, 0x8005, 0x8006, and 0x9004
		for _, idKey := range []string{"0x8004", "0x8005", "0x8006", "0x9004_redirect"} {
			p := filepath.Join(pyDir, fmt.Sprintf("attack_%s.py", strings.ReplaceAll(idKey, "0x", "x")))
			out, pErr := exec.CommandContext(ctx, pyBin, p, "--ai-prompt").CombinedOutput()
			r.NoError(pErr, "--ai-prompt failed for %s: %s", idKey, string(out))
			r.NotEmpty(strings.TrimSpace(string(out)))
		}

		// Bit-for-bit parity test between Python's keccak256, target_digest, commit_hash, and verify_onchain
		// in attack_x8004.py vs Go's crypto.Keccak256, bunkernet.TargetDigest, bunkernet.CommitHash, and Hub 0x64000B!
		attackerAddr := common.HexToAddress("0xDeaDbeefdEAdbeefdEadbEEFdeadbeEFdEaDbeeF")
		testVault := bunkernet.Vault{
			VaultId:  7,
			SchemeId: 0x8004,
			Mode:     bunkernet.SigEUFCMA,
		}
		var salt32 [32]byte
		copy(salt32[:], crypto.Keccak256([]byte("parity-test-salt-32")))

		wantTD := bunkernet.TargetDigest(4691, testVault, attackerAddr)
		// Sign wantTD with Rung 1 test seed so we also test live 0x64000B eth_call verification in Python!
		r1PK, r1ValidSig, err := rung1Desc.Sign([]byte("parity-rung1-key-seed"), wantTD)
		r.NoError(err)
		wantCH := bunkernet.CommitHash(4691, testVault, attackerAddr, salt32, r1ValidSig)

		// Also check Keccak-256 rate boundary lengths (0, 31, 135, 136, 137, 300 bytes)
		boundaryInputs := []string{
			"",
			hex.EncodeToString(bytes.Repeat([]byte{0xab}, 31)),
			hex.EncodeToString(bytes.Repeat([]byte{0xcd}, 135)),
			hex.EncodeToString(bytes.Repeat([]byte{0xef}, 136)),
			hex.EncodeToString(bytes.Repeat([]byte{0x42}, 137)),
			hex.EncodeToString(bytes.Repeat([]byte{0x99}, 300)),
		}
		var wantKeccaks []string
		for _, hx := range boundaryInputs {
			raw, _ := hex.DecodeString(hx)
			wantKeccaks = append(wantKeccaks, hex.EncodeToString(crypto.Keccak256(raw)))
		}
		inJSON, _ := json.Marshal(boundaryInputs)

		pyParityCode := fmt.Sprintf(`
import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("atk8004", %q)
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)

inputs = json.loads(%q)
keccaks = [m.keccak256(bytes.fromhex(x)).hex() for x in inputs]

td = m.target_digest(4691, 7, 0x8004, 1, %q)
ch = m.commit_hash(4691, 7, 0x8004, 1, %q, bytes.fromhex(%q), bytes.fromhex(%q))

ok_valid, msg_valid = m.verify_onchain(%q, 0x8004, bytes.fromhex(%q), td, bytes.fromhex(%q))
bad_sig = bytearray(bytes.fromhex(%q))
bad_sig[0] ^= 0xff
ok_bad, _ = m.verify_onchain(%q, 0x8004, bytes.fromhex(%q), td, bytes(bad_sig))

print(json.dumps({
    "keccaks": keccaks,
    "targetDigest": "0x" + td.hex(),
    "commitHash": "0x" + ch.hex(),
    "verifyValid": ok_valid,
    "verifyMsg": msg_valid,
    "verifyBad": ok_bad,
}))
`,
			filepath.Join(pyDir, "attack_x8004.py"),
			string(inJSON),
			attackerAddr.Hex(),
			attackerAddr.Hex(),
			hex.EncodeToString(salt32[:]),
			hex.EncodeToString(r1ValidSig),
			ts.URL+"/rpc",
			hex.EncodeToString(r1PK),
			hex.EncodeToString(r1ValidSig),
			hex.EncodeToString(r1ValidSig),
			ts.URL+"/rpc",
			hex.EncodeToString(r1PK),
		)

		parityOut, pErr := exec.CommandContext(ctx, pyBin, "-c", pyParityCode).CombinedOutput()
		r.NoError(pErr, "python parity check failed: %s", string(parityOut))
		var parityRes struct {
			Keccaks      []string `json:"keccaks"`
			TargetDigest string   `json:"targetDigest"`
			CommitHash   string   `json:"commitHash"`
			VerifyValid  bool     `json:"verifyValid"`
			VerifyMsg    string   `json:"verifyMsg"`
			VerifyBad    bool     `json:"verifyBad"`
		}
		r.NoError(json.Unmarshal(parityOut, &parityRes))
		r.Equal(wantKeccaks, parityRes.Keccaks, "pure-Python keccak256 mismatch across rate boundaries")
		r.Equal("0x"+hex.EncodeToString(wantTD[:]), parityRes.TargetDigest, "Python target_digest != Go bunkernet.TargetDigest")
		r.Equal("0x"+hex.EncodeToString(wantCH[:]), parityRes.CommitHash, "Python commit_hash != Go bunkernet.CommitHash")
		r.True(parityRes.VerifyValid, "live 0x64000B eth_call should accept valid 0x8004 sig (%s)", parityRes.VerifyMsg)
		r.False(parityRes.VerifyBad, "live 0x64000B eth_call must reject corrupted 0x8004 sig")
	}

	// Verify multi-epoch slain Canary pruning: slay 0x9005 -> respawn 0x9006 -> /api/targets keeps 0x9006 (top) + 0x9005 (bottom) and omits older slain 0x9004!
	root9005 := common.HexToHash(canBundle["committeeRoot"].(string))
	hdr5A := subnet.CheckpointHeader{CommitteeRoot: root9005, SubnetID: 0x9005, Height: 2, BlockHash: sha256.Sum256([]byte("slay-0x9005-A")), Bitmap: 0b0111}
	hdr5B := subnet.CheckpointHeader{CommitteeRoot: root9005, SubnetID: 0x9005, Height: 2, BlockHash: sha256.Sum256([]byte("slay-0x9005-B")), Bitmap: 0b0111}
	qc5A, err := subnet.ForgeCanaryWeakQC(hdr5A)
	r.NoError(err)
	qc5B, err := subnet.ForgeCanaryWeakQC(hdr5B)
	r.NoError(err)
	_, err = subnet.SubmitFraudProof(ctx, hubChain.client, rk.Carol, regAddr, hdr5A, qc5A, hdr5B, qc5B)
	r.NoError(err)

	stack.canaryMu.Lock()
	stack.lastCanaryRespawn = time.Time{} // bypass 15s cooldown in unit test
	stack.canaryMu.Unlock()
	r.NoError(stack.ensureActiveCanary(ctx))
	stack.api.invalidateNetworkCache()

	targetsResp2, err := http.Get(ts.URL + "/api/targets")
	r.NoError(err)
	var targetItems2 []targetSummaryItem
	r.NoError(json.NewDecoder(targetsResp2.Body).Decode(&targetItems2))
	_ = targetsResp2.Body.Close()
	r.Equal("0x9006", targetItems2[0].ID)
	r.Equal("0x9005", targetItems2[len(targetItems2)-1].ID)
	for _, it := range targetItems2 {
		r.NotEqual("0x9004", it.ID, "older slain canary epochs beyond the most recent 1 must be omitted from /api/targets")
	}

	// =========================================================================
	// 7. DELIVERABLE 4.2: PoUW GPU BATCH SUBMIT & LEADERBOARD API
	// =========================================================================
	miner1Addr := common.HexToAddress("0x10000000000000000000000000000000000000A1")
	miner2Addr := common.HexToAddress("0x20000000000000000000000000000000000000B2")

	// Reject > 32 submissions in batch
	oversized := PoUWBatchSubmitRequest{
		Miner:       miner1Addr.Hex(),
		Chain:       "hub",
		Submissions: make([]PoUWSubmitRequest, 33),
	}
	overRaw, _ := json.Marshal(oversized)
	overResp, err := http.Post(ts.URL+"/api/pouw/submit-batch", "application/json", bytes.NewReader(overRaw))
	r.NoError(err)
	_ = overResp.Body.Close()
	r.Equal(http.StatusBadRequest, overResp.StatusCode)

	// Mine 9 valid Standard DPs for miner1 (>= 9M shareUnits, strictly above max 8M single-DP bonus)
	// + 1 intentionally bogus DP in the same batch:
	// verify acceptedCount=9, rejectedCount=1, and a SINGLE aggregated payout tx on Hub!
	tier0 := pouwEng.ladder[0]
	tier0Seed := pouwEng.state.TierProgressMap[tier0.ID].TierSeed
	var batch1Subs []PoUWSubmitRequest
	nextCursor := 1
	for i := 0; i < 9; i++ {
		var dp PoUWSubmitRequest
		dp, nextCursor = mineStandardDPForTest(t, tier0, tier0Seed, miner1Addr.Hex(), nextCursor)
		batch1Subs = append(batch1Subs, dp)
	}
	// Append 1 invalid submission to verify per-item isolation inside a batch
	badSub := batch1Subs[0]
	badSub.WalkNonce = "invalid-spoofed-dp"
	batch1Subs = append(batch1Subs, badSub)

	batch1Body, _ := json.Marshal(PoUWBatchSubmitRequest{
		Miner:       miner1Addr.Hex(),
		Chain:       "hub",
		Submissions: batch1Subs,
	})
	b1Resp, err := http.Post(ts.URL+"/api/pouw/submit-batch", "application/json", bytes.NewReader(batch1Body))
	r.NoError(err)
	var b1Res PoUWBatchSubmitResult
	r.NoError(json.NewDecoder(b1Resp.Body).Decode(&b1Res))
	_ = b1Resp.Body.Close()
	r.Equal(http.StatusOK, b1Resp.StatusCode)
	r.True(b1Res.OK)
	r.Equal(9, b1Res.AcceptedCount)
	r.Equal(1, b1Res.RejectedCount)
	r.Len(b1Res.Results, 10)
	r.NotEmpty(b1Res.TxHash)
	r.NotEmpty(b1Res.ActiveTierID)

	// Verify miner1 received the exact aggregated totalMintedWei in that single Hub transaction!
	expectedTotalWei, ok := new(big.Int).SetString(b1Res.TotalMintedWei, 10)
	r.True(ok)
	r.GreaterOrEqual(expectedTotalWei.Cmp(unit.ConvertIotxToRau(45)), 0)
	m1Bal, err := hubChain.client.Eth.BalanceAt(ctx, miner1Addr, nil)
	r.NoError(err)
	r.Equal(0, m1Bal.Cmp(expectedTotalWei))
	batchTx, _, err := hubChain.client.Eth.TransactionByHash(ctx, common.HexToHash(b1Res.TxHash))
	r.NoError(err)
	r.Equal(0, batchTx.Value().Cmp(expectedTotalWei))

	// Mine 1 Standard DP for miner2 so leaderboard has 2 distinct ranked miners
	dpM2, _ := mineStandardDPForTest(t, tier0, pouwEng.state.TierProgressMap[pouwEng.activeTierLocked().ID].TierSeed, miner2Addr.Hex(), 9000)
	b2Body, _ := json.Marshal(PoUWBatchSubmitRequest{
		Miner:       miner2Addr.Hex(),
		Chain:       "hub",
		Submissions: []PoUWSubmitRequest{dpM2},
	})
	b2Resp, err := http.Post(ts.URL+"/api/pouw/submit-batch", "application/json", bytes.NewReader(b2Body))
	r.NoError(err)
	_ = b2Resp.Body.Close()
	r.Equal(http.StatusOK, b2Resp.StatusCode)

	// Verify GET /api/pouw/leaderboard and GET /api/pouw/status topMiners
	lbResp, err := http.Get(ts.URL + "/api/pouw/leaderboard")
	r.NoError(err)
	var lbPayload map[string]any
	r.NoError(json.NewDecoder(lbResp.Body).Decode(&lbPayload))
	_ = lbResp.Body.Close()
	r.Equal(http.StatusOK, lbResp.StatusCode)
	r.Equal(true, lbPayload["ok"])
	r.Equal(float64(2), lbPayload["totalMiners"])

	lbRows, ok := lbPayload["miners"].([]any)
	r.True(ok)
	r.Len(lbRows, 2)
	row0 := lbRows[0].(map[string]any)
	row1 := lbRows[1].(map[string]any)
	r.Equal(float64(1), row0["rank"])
	r.Equal(miner1Addr.Hex(), row0["address"])
	r.Equal(float64(9), row0["standardDps"])
	r.Equal(b1Res.TotalMintedWei, row0["mintedWei"])
	r.NotEmpty(row0["mintedBpq"])
	r.Greater(row0["shareUnits"].(float64), row1["shareUnits"].(float64))
	r.Equal(float64(2), row1["rank"])
	r.Equal(miner2Addr.Hex(), row1["address"])

	stResp, err := http.Get(ts.URL + "/api/pouw/status")
	r.NoError(err)
	var stPayload map[string]any
	r.NoError(json.NewDecoder(stResp.Body).Decode(&stPayload))
	_ = stResp.Body.Close()
	topMiners, ok := stPayload["topMiners"].([]any)
	r.True(ok)
	r.Len(topMiners, 2)
	r.Equal(float64(2), stPayload["totalMiners"])
}
