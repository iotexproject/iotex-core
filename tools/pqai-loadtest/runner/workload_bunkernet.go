// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/tools/pqai-loadtest/fixtures"
)

// RunBunkerNetWorkload stresses 0x67000C (RV64IM sandbox), 0x670001 (CipherRegistry),
// 0x670002 (BountyVault), and 0x64000B (PQVerifier) including adversarial RV64IM bytecode,
// 40/40/20 burn conservation checks, and live break auto-quarantine.
func RunBunkerNetWorkload(
	ctx context.Context,
	pool *EndpointPool,
	wallets []*Wallet,
	stats *WorkloadStats,
	cfg Config,
) error {
	if stats != nil {
		stats.BunkerLifecycleRequired.Store(true)
	}
	if len(wallets) < 3 {
		return fmt.Errorf("bunkernet workload requires at least 3 funded wallets, got %d", len(wallets))
	}
	creator := wallets[0]
	attacker := wallets[1]
	backer := wallets[2]

	addrStr := func(a common.Address) string {
		ioa, _ := address.FromBytes(a.Bytes())
		return ioa.String()
	}
	sandboxIo := addrStr(bunkernet.AddrSandbox)
	registryIo := addrStr(bunkernet.AddrCipherRegistry)
	vaultIo := addrStr(bunkernet.AddrBountyVault)
	pqvIo := addrStr(bunkernet.AddrPQVerifier)
	burnIo := addrStr(bunkernet.AddrBurnSink)

	settleDur := AdvSettleDuration(cfg.BlockInterval)
	sendEVM := func(w *Wallet, to string, val *big.Int, data []byte, gasLimit uint64) (*iotextypes.Receipt, error) {
		if val == nil {
			val = big.NewInt(0)
		}
		act := action.NewExecution(to, val, data)
		return SubmitValid(ctx, pool, w, act, gasLimit, cfg.GasPrice, settleDur, stats, fmt.Sprintf("sendEVM(%s)", to))
	}
	sendAdvEVM := func(w *Wallet, to string, val *big.Int, data []byte, gasLimit uint64, expect AdversarialExpectation, unexpectedMsg string) {
		if val == nil {
			val = big.NewInt(0)
		}
		act := action.NewExecution(to, val, data)
		SubmitAdversarialExpect(ctx, pool, w, act, gasLimit, cfg.GasPrice, settleDur, stats, expect, unexpectedMsg)
	}
	expectProxyRevert := AdversarialExpectation{
		AllowSendReject:  false,
		AllowReceiptFail: true,
		ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrExecutionReverted},
	}
	expectPQVReject := AdversarialExpectation{
		AllowSendReject:  false,
		AllowReceiptFail: true,
		ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrUnknown},
	}

	// 1. Deploy EVM Precompile Proxy Contract to test CALL / STATICCALL / DELEGATECALL rules.
	var proxyAddr common.Address
	var proxyIo string
	rcpt, err := sendEVM(creator, action.EmptyAddress, nil, BuildPrecompileProxyInitCode(), 5_000_000)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("bunkernet proxy deploy: %w", err)
	}
	if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
		return fmt.Errorf("bunkernet proxy deploy failed status %d: %s", rcpt.GetStatus(), rcpt.GetExecutionRevertMsg())
	}
	proxyIo = rcpt.GetContractAddress()
	if ioa, perr := address.FromString(proxyIo); perr == nil {
		proxyAddr = common.BytesToAddress(ioa.Bytes())
		if werr := pool.WaitAllNodesHeight(ctx, rcpt.GetBlkHeight()); werr != nil {
			return fmt.Errorf("wait bunkernet proxy visibility (h=%d): %w", rcpt.GetBlkHeight(), werr)
		}
		if verr := VerifyPrecompileProxy(ctx, pool, creator.AddrStr, proxyAddr); verr != nil {
			return fmt.Errorf("bunkernet proxy self-check: %w", verr)
		}
	}
	_ = proxyAddr

	// 2. Register wots_sha256, toy_lattice, and canary_hash on 0x670001 (CipherRegistry).
	registerScheme := func(kind bunkernet.SchemeKind, code []byte, pkMin, pkMax, sigMax uint32, meta string) (uint16, uint64, error) {
		calldata, err := bunkernet.PackRegistryCall("registerArenaScheme", uint8(kind), code, pkMin, pkMax, sigMax, uint64(5_000_000), meta)
		if err != nil {
			return 0, 0, err
		}
		rcpt, err := sendEVM(creator, registryIo, nil, calldata, 5_000_000)
		if err != nil {
			return 0, 0, err
		}
		if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			return 0, 0, fmt.Errorf("registerArenaScheme(%s) failed status %d: %s", meta, rcpt.GetStatus(), rcpt.GetExecutionRevertMsg())
		}
		for _, lg := range rcpt.GetLogs() {
			if len(lg.GetTopics()) >= 2 {
				id := new(big.Int).SetBytes(lg.GetTopics()[1]).Uint64()
				return uint16(id), rcpt.GetBlkHeight(), nil
			}
		}
		return 0, rcpt.GetBlkHeight(), fmt.Errorf("registerArenaScheme(%s): SchemeRegistered log missing", meta)
	}

	tag := time.Now().UnixNano()
	wotsID, wotsRegBlk, err := registerScheme(bunkernet.Signature, fixtures.WOTSSHA256Code, 32, 32, 2144, fmt.Sprintf("wots-%d", tag))
	if err != nil {
		return err
	}
	latticeID, latRegBlk, err := registerScheme(bunkernet.Signature, fixtures.ToyLatticeCode, 48, 48, 96, fmt.Sprintf("toy-lattice-%d", tag))
	if err != nil {
		return err
	}
	canaryID, hashRegBlk, err := registerScheme(bunkernet.Hash, fixtures.CanaryHashCode, 0, 0, 0, fmt.Sprintf("canary-hash-%d", tag))
	if err != nil {
		return err
	}
	if err := pool.WaitAllNodesHeight(ctx, max(wotsRegBlk, max(latRegBlk, hashRegBlk))); err != nil {
		return fmt.Errorf("wait scheme registration visibility: %w", err)
	}

	// Prepare real crypto inputs for continuous sandbox/verifier stress.
	msgDigest := sha256.Sum256([]byte("IoTeX-PQAI-BunkerNet-LoadTest"))
	wotsSK, wotsPK := WOTSKeygen(msgDigest)
	wotsSig := WOTSSign(wotsSK, msgDigest)
	wotsFrame, _ := rv64im.EncodeInputFrame(rv64im.SelectorVerify, wotsPK[:], msgDigest[:], wotsSig)
	wotsSandboxIn, _ := bunkernet.PackSandboxCall("execute", fixtures.WOTSSHA256Code, wotsFrame, uint64(0))
	wotsPQVIn, _ := bunkernet.PackPQInput(wotsID, wotsPK[:], msgDigest[:], wotsSig)

	latPK, latSig := ToyKeygenAndSign([]byte("bunkernet-loadtest-lattice"), msgDigest)
	latFrame, _ := rv64im.EncodeInputFrame(rv64im.SelectorVerify, latPK, msgDigest[:], latSig)
	latSandboxIn, _ := bunkernet.PackSandboxCall("execute", fixtures.ToyLatticeCode, latFrame, uint64(0))
	latPQVIn, _ := bunkernet.PackPQInput(latticeID, latPK, msgDigest[:], latSig)

	canaryFrame, _ := rv64im.EncodeInputFrame(rv64im.SelectorHash, nil, []byte("hash-stress-input"), nil)
	canarySandboxIn, _ := bunkernet.PackSandboxCall("execute", fixtures.CanaryHashCode, canaryFrame, uint64(0))

	slhKey, err := NewRandomSLHDSAKey()
	if err != nil {
		return err
	}
	slhMsg := []byte("IoTeX-IIP64-SLH-DSA-LoadTest")
	slhSig, err := slhKey.SignDeterministic(nil, slhMsg)
	if err != nil {
		return err
	}
	slhPQVIn, _ := bunkernet.PackPQInput(bunkernet.SchemeSLHDSA192s, slhKey.PublicKey().Bytes(), slhMsg, slhSig)

	// Adversarial proxy checks: confirm each target-specific valid payload succeeds under ordinary CALL,
	// then verify STATICCALL mutation on 0x670001 and DELEGATECALL on 0x670001/0x670002/0x64000B revert!
	if proxyIo != "" {
		if regCall, perr := bunkernet.PackRegistryCall("registerArenaScheme", uint8(bunkernet.Hash), fixtures.CanaryHashCode, uint32(0), uint32(0), uint32(0), uint64(5_000_000), "static-fail"); perr == nil {
			sendAdvEVM(attacker, proxyIo, nil, PackProxyCall(1, bunkernet.AddrCipherRegistry, regCall), 5_000_000, expectProxyRevert, "ADVERSARIAL BUG: STATICCALL mutating 0x670001 succeeded")
		}
		finCall, _ := bunkernet.PackRegistryCall("finalizedBlock")
		acctCall, _ := bunkernet.PackVaultCall("accountingTotals")
		proxyTargets := []struct {
			target  common.Address
			payload []byte
		}{
			{bunkernet.AddrCipherRegistry, finCall},
			{bunkernet.AddrBountyVault, acctCall},
			{bunkernet.AddrPQVerifier, slhPQVIn},
		}
		for _, pt := range proxyTargets {
			if len(pt.payload) == 0 {
				continue
			}
			rcCtx, rcCancel := context.WithTimeout(ctx, 3*time.Second)
			_, rcpt, rerr := pool.ReadContract(rcCtx, attacker.AddrStr, proxyAddr, PackProxyCall(0, pt.target, pt.payload))
			rcCancel()
			if rerr != nil || rcpt == nil || rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				stats.InvariantFailures.Add(1)
				stats.RecordError(fmt.Errorf("ordinary CALL proxy probe failed for %s: err=%v status=%d", pt.target.Hex(), rerr, rcpt.GetStatus()))
				continue
			}
			sendAdvEVM(attacker, proxyIo, nil, PackProxyCall(2, pt.target, pt.payload), 2_000_000, expectProxyRevert, fmt.Sprintf("ADVERSARIAL BUG: DELEGATECALL on %s succeeded", pt.target.Hex()))
		}
	}

	assertSandboxRead := func(callerAddr string, in []byte, expectValid bool, label string) {
		if ctx.Err() != nil {
			return
		}
		rcCtx, rcCancel := context.WithTimeout(ctx, 3*time.Second)
		raw, rcpt, rerr := pool.ReadContract(rcCtx, callerAddr, bunkernet.AddrSandbox, in)
		rcCancel()
		if rerr != nil {
			if ctx.Err() != nil {
				return
			}
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("sandbox ReadContract(%s): %w", label, rerr))
			return
		}
		if rcpt != nil && rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("sandbox ReadContract(%s) status %d: %s", label, rcpt.GetStatus(), rcpt.GetExecutionRevertMsg()))
			return
		}
		vals, uerr := bunkernet.SandboxABI.Methods["execute"].Outputs.Unpack(raw)
		if uerr != nil || len(vals) < 3 {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("sandbox ReadContract(%s) unpack (len=%d): %v", label, len(raw), uerr))
			return
		}
		gotSuccess, _ := vals[0].(bool)
		gotValid, _ := vals[1].(bool)
		gotGas, _ := vals[2].(uint64)
		if !gotSuccess || gotValid != expectValid || gotGas == 0 {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("sandbox ReadContract(%s): got success=%v valid=%v gas=%d, want success=true valid=%v gas>0", label, gotSuccess, gotValid, gotGas, expectValid))
		}
	}
	assertPQVRead := func(callerAddr string, in []byte, expectValid bool, label string) bool {
		if ctx.Err() != nil {
			return false
		}
		rcCtx, rcCancel := context.WithTimeout(ctx, 3*time.Second)
		raw, rcpt, rerr := pool.ReadContract(rcCtx, callerAddr, bunkernet.AddrPQVerifier, in)
		rcCancel()
		if rerr != nil {
			if ctx.Err() != nil {
				return false
			}
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("pqVerifier ReadContract(%s): %w", label, rerr))
			return false
		}
		if rcpt != nil && rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("pqVerifier ReadContract(%s) status %d: %s", label, rcpt.GetStatus(), rcpt.GetExecutionRevertMsg()))
			return false
		}
		if len(raw) != 32 {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("pqVerifier ReadContract(%s) len=%d want 32", label, len(raw)))
			return false
		}
		gotValid := raw[31] == 1
		if gotValid != expectValid {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("pqVerifier ReadContract(%s): got valid=%v want=%v (raw[31]=%d)", label, gotValid, expectValid, raw[31]))
			return false
		}
		return true
	}

	// Verify positive and tampered signatures return the expected semantic validity bit (not merely receipt success).
	badWotsSig := append([]byte(nil), wotsSig...)
	badWotsSig[0] ^= 0xff
	badWotsFrame, _ := rv64im.EncodeInputFrame(rv64im.SelectorVerify, wotsPK[:], msgDigest[:], badWotsSig)
	badWotsSandboxIn, _ := bunkernet.PackSandboxCall("execute", fixtures.WOTSSHA256Code, badWotsFrame, uint64(0))
	badWotsPQVIn, _ := bunkernet.PackPQInput(wotsID, wotsPK[:], msgDigest[:], badWotsSig)
	badSlhSig := append([]byte(nil), slhSig...)
	badSlhSig[len(badSlhSig)-1] ^= 0xff
	badSlhPQVIn, _ := bunkernet.PackPQInput(bunkernet.SchemeSLHDSA192s, slhKey.PublicKey().Bytes(), slhMsg, badSlhSig)

	assertSandboxRead(creator.AddrStr, badWotsSandboxIn, false, "tampered-wots-sandbox")
	assertPQVRead(creator.AddrStr, badWotsPQVIn, false, "tampered-wots-pqv")
	assertPQVRead(creator.AddrStr, badSlhPQVIn, false, "tampered-slh-pqv")

	advRV64Cases := BuildAdversarialRV64IMCases()

	// Helper to read getScheme(id) tier.
	readSchemeTier := func(id uint16) (bunkernet.SchemeTier, error) {
		in, err := bunkernet.PackRegistryCall("getScheme", id)
		if err != nil {
			return 0, err
		}
		raw, rcpt, err := pool.ReadContract(ctx, creator.AddrStr, bunkernet.AddrCipherRegistry, in)
		if err != nil {
			return 0, err
		}
		if rcpt != nil && rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			return 0, fmt.Errorf("getScheme status %d", rcpt.GetStatus())
		}
		vals, err := bunkernet.RegistryABI.Methods["getScheme"].Outputs.Unpack(raw)
		if err != nil || len(vals) == 0 {
			return 0, fmt.Errorf("unpack getScheme: %w", err)
		}
		rec := vals[0].(struct {
			SchemeId         uint16         `json:"schemeId"`
			Kind             uint8          `json:"kind"`
			Tier             uint8          `json:"tier"`
			CodeHash         [32]byte       `json:"codeHash"`
			PubKeyMinBytes   uint32         `json:"pubKeyMinBytes"`
			PubKeyMaxBytes   uint32         `json:"pubKeyMaxBytes"`
			SigMaxBytes      uint32         `json:"sigMaxBytes"`
			MaxVerifyGas     uint64         `json:"maxVerifyGas"`
			Registrant       common.Address `json:"registrant"`
			RegisteredBlock  uint64         `json:"registeredBlock"`
			TierUpdatedBlock uint64         `json:"tierUpdatedBlock"`
			MetadataURI      string         `json:"metadataURI"`
		})
		return bunkernet.SchemeTier(rec.Tier), nil
	}

	// Track mandatory lifecycle milestones cleanly across coordinator exit paths.
	var latQuarantined atomic.Bool
	var hashQuarantined atomic.Bool

	// 3. Launch BountyVault full lifecycle + conservation + live-break coordinator goroutine.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var directBroken, hashRevealOK, latRevealOK bool
		defer func() {
			if stats == nil {
				return
			}
			ok := stats.BunkerVaultsCreated.Load() &&
				stats.BunkerConservationVerified.Load() &&
				directBroken &&
				hashRevealOK &&
				latRevealOK
			if ok {
				stats.BunkerLifecycleCompleted.Store(true)
			} else {
				stats.RecordError(fmt.Errorf(
					"bunkernet lifecycle incomplete: vaultsCreated=%v conservation=%v directBreak=%v hashReveal=%v latticeReveal=%v schemesBroken=%d",
					stats.BunkerVaultsCreated.Load(),
					stats.BunkerConservationVerified.Load(),
					directBroken,
					hashRevealOK,
					latRevealOK,
					stats.BunkerSchemesBroken.Load(),
				))
			}
		}()

		bal, berr := pool.GetAccountBalance(ctx, creator.AddrStr)
		if berr != nil || bal.Cmp(unit.ConvertIotxToRau(30_000)) < 0 {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("bunkernet lifecycle aborted: insufficient creator balance (err=%v, bal=%v)", berr, bal))
			return
		}

		// Reserve both challenges (SigEUFCMA on toy_lattice, HashCollision on canary_hash).
		meta, err := pool.GetChainMeta(ctx)
		if err != nil {
			stats.RecordError(err)
			return
		}
		tip := meta.GetHeight()
		latLock := tip + 30 + bunkernet.MinLockBlocks + 1000
		hashLock := latLock

		// Reserve 3 lattice challenge variants (same keypair cost=0, protects against toy_lattice's 1/15 4-bit challenge collision in selfTests).
		type latCandidate struct {
			seed   []byte
			pk     []byte
			anchor uint64
		}
		var latCands []latCandidate
		for k := 0; k < 3; k++ {
			cSeed := []byte(fmt.Sprintf("bunkernet-loadtest-lattice-%d", k))
			cPK, _ := ToyKeygenAndSign(cSeed, msgDigest)
			cCfg := bunkernet.ChallengeConfigHash(latticeID, creator.EVMAddr, latLock, bunkernet.SigEUFCMA, cPK, nil)
			resvLat, _ := bunkernet.PackVaultCall("reserveChallenge", cCfg)
			rcptLatRes, err := sendEVM(creator, vaultIo, nil, resvLat, 2_000_000)
			if err != nil || rcptLatRes.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
				stats.RecordError(fmt.Errorf("reserveChallenge lattice[%d] failed: %v", k, err))
				return
			}
			latCands = append(latCands, latCandidate{seed: cSeed, pk: cPK, anchor: rcptLatRes.GetBlkHeight() + 24})
		}

		hashSeed := []byte("IoTeX-Canary-Input-Block-0000001")
		hashCfg := bunkernet.ChallengeConfigHash(canaryID, creator.EVMAddr, hashLock, bunkernet.HashCollision, nil, hashSeed)
		resvHash, _ := bunkernet.PackVaultCall("reserveChallenge", hashCfg)
		rcptHashRes, err := sendEVM(creator, vaultIo, nil, resvHash, 2_000_000)
		if err != nil || rcptHashRes.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			stats.RecordError(fmt.Errorf("reserveChallenge hash failed: %v", err))
			return
		}
		hashAnchor := rcptHashRes.GetBlkHeight() + 24

		waitAnchor := max(hashAnchor, max(latRegBlk+24, hashRegBlk+24))
		for _, lc := range latCands {
			if lc.anchor > waitAnchor {
				waitAnchor = lc.anchor
			}
		}
		waitAnchor++
		if !waitForHeight(ctx, pool, waitAnchor) {
			stats.RecordError(fmt.Errorf("wait anchor height %d aborted: %v", waitAnchor, ctx.Err()))
			return
		}

		// Pick the first reserved lattice candidate that won't trip toy_lattice's 1/15 challenge collision on bad = da ^ 1.
		toyChal := func(pk, d, w []byte) byte {
			ch := sha256.New()
			ch.Write([]byte("IoTeX-ToyLattice-v1"))
			ch.Write(pk)
			ch.Write(d)
			ch.Write(w)
			return ch.Sum(nil)[0] % 15
		}
		var chosenLatPK, sigA, sigB []byte
		var latAnchor uint64
		for _, lc := range latCands {
			ah, err := pool.GetBlockHash(ctx, lc.anchor)
			if err != nil {
				continue
			}
			da, db := bunkernet.SelfTestDigests(uint64(pool.EVMNetworkID), latticeID, common.Hash(ah), lc.pk)
			_, sa := ToyKeygenAndSign(lc.seed, da)
			_, sb := ToyKeygenAndSign(lc.seed, db)
			bad := da
			bad[0] ^= 1
			if toyChal(lc.pk, da[:], sa[:32]) != toyChal(lc.pk, bad[:], sa[:32]) {
				chosenLatPK, sigA, sigB, latAnchor = lc.pk, sa, sb, lc.anchor
				break
			}
		}
		if len(chosenLatPK) == 0 {
			stats.RecordError(fmt.Errorf("all 3 reserved lattice candidates hit toy_lattice challenge collision"))
			return
		}
		createLatCall, err := bunkernet.PackVaultCall(
			"createSignatureVault",
			latticeID, latLock, chosenLatPK, [32]byte{},
			"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			latAnchor, sigA, sigB,
		)
		if err != nil {
			stats.RecordError(err)
			return
		}
		rcptLatVault, err := sendEVM(creator, vaultIo, unit.ConvertIotxToRau(10_000), createLatCall, 10_000_000)
		if err != nil || rcptLatVault.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("createSignatureVault failed: %v (status=%d msg=%s)", err, rcptLatVault.GetStatus(), rcptLatVault.GetExecutionRevertMsg()))
			return
		}
		var latVaultID uint64
		for _, lg := range rcptLatVault.GetLogs() {
			if len(lg.GetTopics()) >= 2 {
				latVaultID = new(big.Int).SetBytes(lg.GetTopics()[1]).Uint64()
				break
			}
		}

		createHashCall, err := bunkernet.PackVaultCall(
			"createHashVault",
			canaryID, uint8(bunkernet.HashCollision), hashLock, hashAnchor, hashSeed,
			"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		)
		if err != nil {
			stats.RecordError(err)
			return
		}
		rcptHashVault, err := sendEVM(creator, vaultIo, unit.ConvertIotxToRau(10_000), createHashCall, 10_000_000)
		if err != nil || rcptHashVault.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("createHashVault failed: %v (status=%d msg=%s)", err, rcptHashVault.GetStatus(), rcptHashVault.GetExecutionRevertMsg()))
			return
		}
		var hashVaultID uint64
		for _, lg := range rcptHashVault.GetLogs() {
			if len(lg.GetTopics()) >= 2 {
				hashVaultID = new(big.Int).SetBytes(lg.GetTopics()[1]).Uint64()
				break
			}
		}

		// Wait until all endpoints have materialized both vaults before capturing pre-ticket baseline.
		vaultVisH := max(rcptLatVault.GetBlkHeight(), rcptHashVault.GetBlkHeight())
		if err := pool.WaitAllNodesHeight(ctx, vaultVisH); err != nil {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("wait vault baseline visibility (h=%d): %w", vaultVisH, err))
			return
		}
		stats.BunkerVaultsCreated.Store(true)

		// Concurrent backShield, backSword, and failed attack tickets with exact 40/40/20 burn verification.
		burnBefore, err := pool.GetAccountBalance(ctx, burnIo)
		if err != nil {
			burnBefore = big.NewInt(0)
		}
		readVaultState := func(vID uint64) (uint8, *big.Int, error) {
			in, _ := bunkernet.PackVaultCall("getVault", vID)
			raw, _, rerr := pool.ReadContract(ctx, creator.AddrStr, bunkernet.AddrBountyVault, in)
			if rerr != nil {
				return 0, nil, rerr
			}
			vals, uerr := bunkernet.VaultABI.Methods["getVault"].Outputs.Unpack(raw)
			if uerr != nil {
				return 0, nil, uerr
			}
			rec := vals[0].(struct {
				VaultId                 uint64         `json:"vaultId"`
				SchemeId                uint16         `json:"schemeId"`
				Mode                    uint8          `json:"mode"`
				Status                  uint8          `json:"status"`
				Creator                 common.Address `json:"creator"`
				BountyBalance           *big.Int       `json:"bountyBalance"`
				CreatedBlock            uint64         `json:"createdBlock"`
				LockUntilBlock          uint64         `json:"lockUntilBlock"`
				PinnedCodeHash          [32]byte       `json:"pinnedCodeHash"`
				BrokenBlock             uint64         `json:"brokenBlock"`
				Winner                  common.Address `json:"winner"`
				WinnerEscrow            *big.Int       `json:"winnerEscrow"`
				QualificationCommitment [32]byte       `json:"qualificationCommitment"`
				ActiveUnrevealedCommits uint32         `json:"activeUnrevealedCommits"`
				ChallengePubKey         []byte         `json:"challengePubKey"`
				OracleCorpusRoot        [32]byte       `json:"oracleCorpusRoot"`
				TargetHash              [32]byte       `json:"targetHash"`
				SeedInputHash           [32]byte       `json:"seedInputHash"`
				CorpusURI               string         `json:"corpusURI"`
			})
			return rec.Status, rec.BountyBalance, nil
		}
		_, bountyBefore, err := readVaultState(latVaultID)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("readVaultState baseline (%d): %w", latVaultID, err))
			return
		}

		var ticketWG sync.WaitGroup
		ticketFee := unit.ConvertIotxToRau(100)
		numTickets := 4
		var succeededTickets atomic.Int64
		var maxTicketBlk atomic.Uint64
		recordMaxBlk := func(h uint64) {
			for {
				cur := maxTicketBlk.Load()
				if h <= cur || maxTicketBlk.CompareAndSwap(cur, h) {
					return
				}
			}
		}

		shieldCall, _ := bunkernet.PackVaultCall("backShield", latVaultID)
		swordCall, _ := bunkernet.PackVaultCall("backSword", latVaultID)
		badTicketCall, _ := bunkernet.PackVaultCall("submitAttackTicket", latVaultID, make([]byte, 96))

		ticketWG.Add(2)
		go func() {
			defer ticketWG.Done()
			if rcpt, serr := sendEVM(backer, vaultIo, unit.ConvertIotxToRau(200), shieldCall, 2_000_000); serr == nil && rcpt != nil {
				recordMaxBlk(rcpt.GetBlkHeight())
			}
		}()
		go func() {
			defer ticketWG.Done()
			if rcpt, serr := sendEVM(wallets[len(wallets)-1], vaultIo, unit.ConvertIotxToRau(150), swordCall, 2_000_000); serr == nil && rcpt != nil {
				recordMaxBlk(rcpt.GetBlkHeight())
			}
		}()
		for i := 0; i < numTickets; i++ {
			ticketWG.Add(1)
			go func(i int) {
				defer ticketWG.Done()
				w := wallets[1+(i%(len(wallets)-1))]
				if w == creator {
					w = attacker
				}
				rcpt, serr := sendEVM(w, vaultIo, ticketFee, badTicketCall, 5_000_000)
				if serr == nil && rcpt != nil {
					recordMaxBlk(rcpt.GetBlkHeight())
					if rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
						succeededTickets.Add(1)
					}
				}
			}(i)
		}
		ticketWG.Wait()
		if ctx.Err() != nil {
			return
		}

		if err := pool.WaitAllNodesHeight(ctx, maxTicketBlk.Load()); err != nil {
			if ctx.Err() != nil {
				return
			}
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("wait post-ticket visibility (h=%d): %w", maxTicketBlk.Load(), err))
			return
		}

		// Verify 40% / 40% / 20% conservation:
		burnAfter, burnAfterErr := pool.GetAccountBalance(ctx, burnIo)
		_, bountyAfter, bountyAfterErr := readVaultState(latVaultID)
		if ctx.Err() != nil {
			return
		}
		nTickets := succeededTickets.Load()
		if nTickets == 0 || burnBefore == nil || burnAfter == nil || burnAfterErr != nil || bountyBefore == nil || bountyAfter == nil || bountyAfterErr != nil {
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("bunkernet ticket/balance check failed: nTickets=%d burnAfterErr=%v bountyAfterErr=%v",
				nTickets, burnAfterErr, bountyAfterErr))
		} else {
			expectedBurnDelta := new(big.Int).Mul(unit.ConvertIotxToRau(20), big.NewInt(nTickets))
			actualBurnDelta := new(big.Int).Sub(burnAfter, burnBefore)
			expectedJackpotDelta := new(big.Int).Mul(unit.ConvertIotxToRau(40), big.NewInt(nTickets))
			actualJackpotDelta := new(big.Int).Sub(bountyAfter, bountyBefore)
			// Verify accountingTotals() vs 0x670002 balance.
			acctIn, _ := bunkernet.PackVaultCall("accountingTotals")
			acctRaw, _, aerr := pool.ReadContract(ctx, creator.AddrStr, bunkernet.AddrBountyVault, acctIn)
			vaultBal, vberr := pool.GetAccountBalance(ctx, vaultIo)
			conservationOK := actualBurnDelta.Cmp(expectedBurnDelta) == 0 && actualJackpotDelta.Cmp(expectedJackpotDelta) == 0
			if aerr != nil || vberr != nil {
				conservationOK = false
				stats.RecordError(fmt.Errorf("vault accountingTotals/balance query error: aerr=%v vberr=%v", aerr, vberr))
			} else {
				totals, uerr := bunkernet.VaultABI.Methods["accountingTotals"].Outputs.Unpack(acctRaw)
				if uerr != nil || len(totals) < 10 {
					conservationOK = false
					stats.RecordError(fmt.Errorf("vault accountingTotals unpack error: err=%v len=%d", uerr, len(totals)))
				} else {
					// accountingTotals: (0:D, 1:B, 2:E, 3:U, 4:PBond, 5:C, 6:P, 7:ShieldPool, 8:SwordPool, 9:DefenderYield)
					// Invariant 1 (accounting.go verify): sum(totals[1..9]) == D (totals[0])
					// Invariant 2 (external vault ETH balance): D - P == 0x670002 balance
					d := totals[0].(*big.Int)
					p := totals[6].(*big.Int)
					rhs := new(big.Int)
					for idx := 1; idx < 10; idx++ {
						rhs.Add(rhs, totals[idx].(*big.Int))
					}
					netVault := new(big.Int).Sub(d, p)
					if rhs.Cmp(d) != 0 || netVault.Cmp(vaultBal) != 0 {
						conservationOK = false
						stats.RecordError(fmt.Errorf("vault conservation mismatch: D=%s sum(1..9)=%s D-P=%s bal=%s",
							d.String(), rhs.String(), netVault.String(), vaultBal.String()))
					}
				}
			}
			stats.BunkerConservationVerified.Store(conservationOK)
			if !conservationOK {
				stats.InvariantFailures.Add(1)
				stats.RecordError(fmt.Errorf("40/40/20 conservation mismatch: burnDelta=%s want=%s jackpotDelta=%s want=%s",
					actualBurnDelta.String(), expectedBurnDelta.String(), actualJackpotDelta.String(), expectedJackpotDelta.String()))
			}
		}

		// Live witness break on toy_lattice (forged signature) + canary_hash (collision).
		target := bunkernet.TargetDigest(uint64(pool.EVMNetworkID), bunkernet.Vault{
			VaultId: latVaultID, SchemeId: latticeID, Mode: bunkernet.SigEUFCMA,
		}, attacker.EVMAddr)
		forgedSig := ForgeToyLattice(chosenLatPK, target)
		colProof, _ := bunkernet.PackCollisionProof(hashSeed, bytes.Repeat(hashSeed, 3))
		salt := [32]byte{0x42}

		var commitHeight uint64
		var latCommitID, hashCommitID uint64
		if forgedSig != nil {
			ch := bunkernet.CommitHash(uint64(pool.EVMNetworkID), bunkernet.Vault{
				VaultId: latVaultID, SchemeId: latticeID, Mode: bunkernet.SigEUFCMA,
			}, attacker.EVMAddr, salt, forgedSig)
			commitCall, _ := bunkernet.PackVaultCall("commitBreak", latVaultID, ch)
			if rcpt, cerr := sendEVM(attacker, vaultIo, bunkernet.ClaimBond, commitCall, 3_000_000); cerr == nil && rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
				if rcpt.GetBlkHeight() > commitHeight {
					commitHeight = rcpt.GetBlkHeight()
				}
				for _, lg := range rcpt.GetLogs() {
					if len(lg.GetTopics()) >= 3 {
						latCommitID = new(big.Int).SetBytes(lg.GetTopics()[2]).Uint64()
						break
					}
				}
			}
		}
		if len(colProof) > 0 {
			ch := bunkernet.CommitHash(uint64(pool.EVMNetworkID), bunkernet.Vault{
				VaultId: hashVaultID, SchemeId: canaryID, Mode: bunkernet.HashCollision,
			}, attacker.EVMAddr, salt, colProof)
			commitCall, _ := bunkernet.PackVaultCall("commitBreak", hashVaultID, ch)
			if rcpt, cerr := sendEVM(attacker, vaultIo, bunkernet.ClaimBond, commitCall, 3_000_000); cerr == nil && rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
				if rcpt.GetBlkHeight() > commitHeight {
					commitHeight = rcpt.GetBlkHeight()
				}
				for _, lg := range rcpt.GetLogs() {
					if len(lg.GetTopics()) >= 3 {
						hashCommitID = new(big.Int).SetBytes(lg.GetTopics()[2]).Uint64()
						break
					}
				}
			}
		}

		// Also proveHashCollision directly on 0x670001 for a fresh canary scheme!
		if colID, _, cerr := registerScheme(bunkernet.Hash, fixtures.CanaryHashCode, 0, 0, 0, fmt.Sprintf("canary-direct-%d", tag)); cerr == nil {
			proveCall, _ := bunkernet.PackRegistryCall("proveHashCollision", colID, hashSeed, bytes.Repeat(hashSeed, 3))
			if rcpt, perr := sendEVM(attacker, registryIo, nil, proveCall, 5_000_000); perr == nil && rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
				if werr := pool.WaitAllNodesHeight(ctx, rcpt.GetBlkHeight()); werr != nil {
					if ctx.Err() != nil {
						return
					}
					stats.InvariantFailures.Add(1)
					stats.RecordError(fmt.Errorf("wait canary-direct %d visibility (h=%d): %w", colID, rcpt.GetBlkHeight(), werr))
					return
				}
				if tier, terr := readSchemeTier(colID); terr == nil && tier == bunkernet.Tier3Quarantined {
					directBroken = true
					stats.BunkerSchemesBroken.Add(1)
				} else {
					stats.InvariantFailures.Add(1)
					stats.RecordError(fmt.Errorf("canary-direct %d expected Tier3Quarantined after proveHashCollision, got %v (err=%v)", colID, tier, terr))
				}
			}
		}

		if commitHeight > 0 {
			if !waitForHeight(ctx, pool, commitHeight+25) {
				stats.RecordError(fmt.Errorf("wait reveal height %d aborted: %v", commitHeight+25, ctx.Err()))
				return
			}
			if hashCommitID > 0 {
				revCall, _ := bunkernet.PackVaultCall("revealBreak", hashVaultID, hashCommitID, salt, colProof)
				if rcpt, rerr := sendEVM(attacker, vaultIo, nil, revCall, 5_000_000); rerr == nil && rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
					if werr := pool.WaitAllNodesHeight(ctx, rcpt.GetBlkHeight()); werr != nil {
						if ctx.Err() != nil {
							return
						}
						stats.InvariantFailures.Add(1)
						stats.RecordError(fmt.Errorf("wait canary_hash reveal visibility (h=%d): %w", rcpt.GetBlkHeight(), werr))
						return
					}
					if tier, terr := readSchemeTier(canaryID); terr == nil && tier == bunkernet.Tier3Quarantined {
						hashQuarantined.Store(true)
						hashRevealOK = true
						stats.BunkerSchemesBroken.Add(1)
					} else {
						stats.InvariantFailures.Add(1)
						stats.RecordError(fmt.Errorf("canary_hash %d expected Tier3Quarantined after revealBreak, got %v (err=%v)", canaryID, tier, terr))
					}
				} else if rerr != nil {
					stats.RecordError(fmt.Errorf("hash revealBreak err: %v", rerr))
				}
			}
			if latCommitID > 0 && forgedSig != nil {
				revCall, _ := bunkernet.PackVaultCall("revealBreak", latVaultID, latCommitID, salt, forgedSig)
				if rcpt, rerr := sendEVM(attacker, vaultIo, nil, revCall, 5_000_000); rerr == nil && rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
					if werr := pool.WaitAllNodesHeight(ctx, rcpt.GetBlkHeight()); werr != nil {
						if ctx.Err() != nil {
							return
						}
						stats.InvariantFailures.Add(1)
						stats.RecordError(fmt.Errorf("wait toy_lattice reveal visibility (h=%d): %w", rcpt.GetBlkHeight(), werr))
						return
					}
					// A single SigEUFCMA vault break sets Vault.Status=Broken without global Tier3Quarantined
					// (global signature quarantine requires canary quorum or governance).
					if vStatus, _, verr := readVaultState(latVaultID); verr == nil && bunkernet.VaultStatus(vStatus) == bunkernet.Broken {
						latRevealOK = true
						stats.BunkerSchemesBroken.Add(1)
						if tier, terr := readSchemeTier(latticeID); terr == nil && tier == bunkernet.Tier3Quarantined {
							latQuarantined.Store(true)
						}
					} else {
						stats.InvariantFailures.Add(1)
						stats.RecordError(fmt.Errorf("toy_lattice vault %d expected Broken after revealBreak, got %d (err=%v)", latVaultID, vStatus, verr))
					}
				} else if rerr != nil {
					stats.RecordError(fmt.Errorf("lattice revealBreak err: %v", rerr))
				}
			}
		}
	}()

	// Keep creator (wallets[0]) exclusive to BountyVault lifecycle coordinator when worker wallets exist.
	workerWallets := wallets
	if len(wallets) >= 5 {
		workerWallets = wallets[3:]
	} else if len(wallets) >= 4 {
		workerWallets = wallets[2:]
	}
	workers := cfg.Workers
	if workers > len(workerWallets) {
		workers = len(workerWallets)
	}
	if workers < 2 {
		workers = 2
	}
	for wID := 0; wID < workers; wID++ {
		wg.Add(1)
		go func(wID int) {
			defer wg.Done()
			w := workerWallets[wID%len(workerWallets)]
			if w == creator && len(workerWallets) > 1 {
				w = workerWallets[(wID+1)%len(workerWallets)]
			}
			step := 0
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				switch step % 6 {
				case 0: // 0x67000C WOTS+SHA256
					if _, err := sendEVM(w, sandboxIo, nil, wotsSandboxIn, 8_000_000); err == nil {
						assertSandboxRead(w.AddrStr, wotsSandboxIn, true, "wots-sandbox")
					}
				case 1: // 0x67000C ToyLattice
					if _, err := sendEVM(w, sandboxIo, nil, latSandboxIn, 3_000_000); err == nil {
						assertSandboxRead(w.AddrStr, latSandboxIn, true, "toy-lattice-sandbox")
					}
				case 2: // 0x67000C CanaryHash
					if _, err := sendEVM(w, sandboxIo, nil, canarySandboxIn, 2_000_000); err == nil {
						assertSandboxRead(w.AddrStr, canarySandboxIn, true, "canary-hash-sandbox")
					}
				case 3: // 0x64000B PQVerifier (WOTS + active ToyLattice + Native SLH-DSA + tampered sanity check)
					if _, err := sendEVM(w, pqvIo, nil, wotsPQVIn, 8_000_000); err == nil {
						assertPQVRead(w.AddrStr, wotsPQVIn, true, "wots-pqv")
					}
					if !latQuarantined.Load() {
						// Use a direct bounded Send/receipt check around the break boundary so
						// late in-flight quarantine hits are classified as expected quarantine transitions.
						act := action.NewExecution(pqvIo, big.NewInt(0), latPQVIn)
						if ctx.Err() == nil {
							stats.TxCreated.Add(1)
							sCtx, sCancel := context.WithTimeout(context.Background(), settleDur)
							_, r, lat, serr := SignAndSend(sCtx, pool, w, act, 3_000_000, cfg.GasPrice, true)
							sCancel()
							if serr != nil {
								if !latQuarantined.Load() {
									stats.TxFailed.Add(1)
									stats.InvariantFailures.Add(1)
									stats.RecordError(fmt.Errorf("sendEVM(toy-lattice-active): %w", serr))
								}
							} else {
								stats.TxAccepted.Add(1)
								stats.TotalGasConsumed.Add(r.GetGasConsumed())
								stats.RecordLatency(lat)
								if r.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
									stats.TxConfirmed.Add(1)
									if !latQuarantined.Load() {
										rcCtx, rcCancel := context.WithTimeout(ctx, 3*time.Second)
										raw, _, rerr := pool.ReadContract(rcCtx, w.AddrStr, bunkernet.AddrPQVerifier, latPQVIn)
										rcCancel()
										if rerr == nil && (len(raw) != 32 || raw[31] != 1) && !latQuarantined.Load() {
											stats.InvariantFailures.Add(1)
											stats.RecordError(fmt.Errorf("pqVerifier ReadContract(toy-lattice-active): got len=%d valid=%v", len(raw), len(raw) == 32 && raw[31] == 1))
										}
									}
								} else if latQuarantined.Load() {
									stats.TxConfirmed.Add(1)
								} else {
									stats.TxFailed.Add(1)
									stats.InvariantFailures.Add(1)
									stats.RecordError(fmt.Errorf("sendEVM(toy-lattice-active) status %d: %s", r.GetStatus(), r.GetExecutionRevertMsg()))
								}
							}
						}
					}
					if _, err := sendEVM(w, pqvIo, nil, slhPQVIn, 5_000_000); err == nil {
						assertPQVRead(w.AddrStr, slhPQVIn, true, "slh-pqv")
					}
					if (step/6)%4 == 0 {
						assertPQVRead(w.AddrStr, badWotsPQVIn, false, "tampered-wots-pqv-loop")
					}
				case 4: // Adversarial RV64IM bytecode via 0x67000C ReadContract + Execution
					tc := advRV64Cases[(step/6+wID)%len(advRV64Cases)]
					in, _ := bunkernet.PackSandboxCall("execute", tc.Code, tc.Frame, tc.GasLimit)
					stats.AdversarialSent.Add(1)
					raw, rcpt, rerr := pool.ReadContract(ctx, w.AddrStr, bunkernet.AddrSandbox, in)
					if rerr != nil {
						if isTransportOrCancelErr(rerr) {
							if ctx.Err() == nil {
								stats.AdversarialUnresolved.Add(1)
								stats.InvariantFailures.Add(1)
								stats.RecordError(fmt.Errorf("RV64IM ReadContract(%s) transport error: %w", tc.Name, rerr))
							}
						} else if isUnrelatedPreconditionErr(rerr) {
							stats.AdversarialMismatched.Add(1)
							stats.InvariantFailures.Add(1)
							stats.RecordError(fmt.Errorf("RV64IM ReadContract(%s) precondition error: %w", tc.Name, rerr))
						} else {
							stats.AdversarialRejected.Add(1)
						}
					} else if rcpt != nil && rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
						ClassifyReceiptFailure(stats, AdversarialExpectation{
							AllowReceiptFail: true,
							ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrExecutionReverted, iotextypes.ReceiptStatus_ErrUnknown},
						}, fmt.Sprintf("RV64IM ReadContract(%s)", tc.Name), rcpt, "unexpected RV64IM ReadContract pass")
					} else if len(raw) >= 32 {
						vals, uerr := bunkernet.SandboxABI.Methods["execute"].Outputs.Unpack(raw)
						if uerr == nil && len(vals) >= 1 {
							gotSuccess := vals[0].(bool)
							if gotSuccess != tc.WantSuccess {
								stats.AdversarialUnexpectedPass.Add(1)
								stats.RecordError(fmt.Errorf("RV64IM case %s: got success=%v want=%v", tc.Name, gotSuccess, tc.WantSuccess))
							} else {
								stats.AdversarialFailedOnChain.Add(1)
							}
						} else {
							stats.AdversarialMismatched.Add(1)
							stats.InvariantFailures.Add(1)
							stats.RecordError(fmt.Errorf("RV64IM ReadContract(%s) unpack error: %v", tc.Name, uerr))
						}
					}
					// Also submit on-chain Execution so every node executes the adversarial RV64IM program in a block,
					// and assert the accepted transaction settles cleanly without stalling block execution!
					if ctx.Err() == nil {
						stats.AdversarialSent.Add(1)
						act := action.NewExecution(sandboxIo, big.NewInt(0), in)
						rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
						h, epClient, _, _, oerr := signAndSendWithEndpoint(rpcCtx, pool, w, act, 2_000_000, cfg.GasPrice, false)
						rpcCancel()
						if oerr != nil {
							ClassifySendRejection(stats, AdversarialExpectation{AllowSendReject: false}, fmt.Sprintf("on-chain adversarial RV64IM (%s)", tc.Name), oerr)
						} else {
							wCtx, wCancel := context.WithTimeout(context.Background(), settleDur)
							orcpt, _, werr := pool.WaitReceiptFrom(wCtx, epClient, h, settleDur)
							wCancel()
							if werr != nil || orcpt == nil {
								stats.AdversarialUnresolved.Add(1)
								stats.InvariantFailures.Add(1)
								stats.RecordError(fmt.Errorf("on-chain adversarial RV64IM (%s) unresolved receipt (%s): %v", tc.Name, h, werr))
							} else if orcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
								stats.AdversarialMismatched.Add(1)
								stats.InvariantFailures.Add(1)
								stats.RecordError(fmt.Errorf("on-chain adversarial RV64IM (%s) failed with unexpected status=%d", tc.Name, orcpt.GetStatus()))
							} else {
								stats.TotalGasConsumed.Add(orcpt.GetGasConsumed())
								stats.AdversarialFailedOnChain.Add(1)
							}
						}
					}
				case 5: // Adversarial 0x64000B call with quarantined / unregistered scheme ID (must fail/return 0)
					if latQuarantined.Load() {
						sendAdvEVM(w, pqvIo, nil, latPQVIn, 2_000_000, expectPQVReject, fmt.Sprintf("ADVERSARIAL BUG: 0x64000B accepted quarantined scheme %d", latticeID))
					} else if hashQuarantined.Load() {
						badIn, _ := bunkernet.PackPQInput(canaryID, wotsPK[:], msgDigest[:], wotsSig)
						sendAdvEVM(w, pqvIo, nil, badIn, 2_000_000, expectPQVReject, fmt.Sprintf("ADVERSARIAL BUG: 0x64000B accepted quarantined/hash scheme %d", canaryID))
					} else {
						badIn, _ := bunkernet.PackPQInput(uint16(0x9999), wotsPK[:], msgDigest[:], wotsSig)
						sendAdvEVM(w, pqvIo, nil, badIn, 2_000_000, expectPQVReject, "ADVERSARIAL BUG: 0x64000B accepted unregistered scheme 0x9999")
					}
				}
				step++
			}
		}(wID)
	}

	wg.Wait()
	return nil
}

func waitForHeight(ctx context.Context, pool *EndpointPool, target uint64) bool {
	for {
		meta, err := pool.GetChainMeta(ctx)
		if err == nil && meta.GetHeight() >= target {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
}
