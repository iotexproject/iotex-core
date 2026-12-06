// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

// ModuleSpec describes a compiled RV64IM verifier discovered on disk.
type ModuleSpec struct {
	Name           string
	Path           string
	Code           []byte
	CodeHash       common.Hash
	Kind           bunkernet.SchemeKind
	PubKeyMinBytes uint32
	PubKeyMaxBytes uint32
	SigMaxBytes    uint32
	MaxVerifyGas   uint64
	MetadataURI    string
}

// SeededScheme records an on-chain registered cipher scheme.
type SeededScheme struct {
	Name     string `json:"name"`
	SchemeID uint16 `json:"schemeId"`
	Kind     uint8  `json:"kind"`
	CodeHash string `json:"codeHash"`
}

// SeededVault records an on-chain seeded BountyVault.
type SeededVault struct {
	Name      string `json:"name"`
	VaultID   uint64 `json:"vaultId"`
	SchemeID  uint16 `json:"schemeId"`
	Mode      uint8  `json:"mode"`
	PubKeyHex string `json:"pubKeyHex,omitempty"`
	SeedHex   string `json:"seedHex,omitempty"`
}

// SeedResult summarizes all seeded schemes and vaults.
type SeedResult struct {
	Schemes []SeededScheme `json:"schemes"`
	Vaults  []SeededVault  `json:"vaults"`
}

// ResolveTestdataDir locates pkg/rv64im/testdata relative to cwd or executable.
func ResolveTestdataDir(explicit string) (string, error) {
	if explicit != "" {
		info, err := os.Stat(explicit)
		if err != nil || !info.IsDir() {
			return "", errors.Errorf("invalid testdata dir %q", explicit)
		}
		return explicit, nil
	}
	candidates := []string{
		filepath.Join("pkg", "rv64im", "testdata"),
		filepath.Join("..", "pkg", "rv64im", "testdata"),
		filepath.Join("..", "..", "pkg", "rv64im", "testdata"),
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "pkg", "rv64im", "testdata"),
			filepath.Join(dir, "..", "pkg", "rv64im", "testdata"),
			filepath.Join(dir, "..", "..", "pkg", "rv64im", "testdata"),
		)
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && info.IsDir() {
			abs, err := filepath.Abs(c)
			if err == nil {
				return abs, nil
			}
			return c, nil
		}
	}
	return "", errors.New("could not locate pkg/rv64im/testdata directory; pass --testdata-dir")
}

// DiscoverRV64IMModules loads all RV64IM *.bin modules present in testdataDir,
// applying exact Day-1 arsenal metadata when recognized, built-in demo defaults
// for legacy test modules, and sandbox auto-detection for custom modules.
func DiscoverRV64IMModules(testdataDir string) ([]ModuleSpec, error) {
	entries, err := os.ReadDir(testdataDir)
	if err != nil {
		return nil, errors.Wrapf(err, "read testdata dir %s", testdataDir)
	}
	var binNames []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".bin") {
			binNames = append(binNames, e.Name())
		}
	}
	sort.Strings(binNames)
	if len(binNames) == 0 {
		return nil, errors.Errorf("no .bin modules found in %s", testdataDir)
	}

	modules := make([]ModuleSpec, 0, len(binNames))
	for _, fname := range binNames {
		full := filepath.Join(testdataDir, fname)
		code, err := os.ReadFile(full)
		if err != nil {
			return nil, errors.Wrapf(err, "read %s", full)
		}
		if err := rv64im.ValidateCode(code); err != nil {
			return nil, errors.Wrapf(err, "validate RV64IM module %s", fname)
		}
		name := strings.TrimSuffix(fname, ".bin")
		sum := sha256.Sum256(code)
		spec := ModuleSpec{
			Name:         name,
			Path:         full,
			Code:         code,
			CodeHash:     crypto.Keccak256Hash(code),
			MaxVerifyGas: rv64im.MaxVerifyGasMainnet,
			MetadataURI:  fmt.Sprintf("sha256:%x name=%s", sum, name),
		}
		if desc, err := arsenal.GetCipher(arsenal.CipherID(name)); err == nil && spec.CodeHash == desc.CodeHash {
			spec.Kind = desc.Kind
			spec.PubKeyMinBytes = desc.PubKeySize
			spec.PubKeyMaxBytes = desc.PubKeySize
			spec.SigMaxBytes = desc.SigSize
			spec.MaxVerifyGas = desc.MaxVerifyGas
			spec.MetadataURI = desc.MetadataURI
		} else {
			switch name {
			case "wots_sha256":
				spec.Kind = bunkernet.Signature
				spec.PubKeyMinBytes = 32
				spec.PubKeyMaxBytes = 32
				spec.SigMaxBytes = 2144
			case "toy_lattice":
				spec.Kind = bunkernet.Signature
				spec.PubKeyMinBytes = 48
				spec.PubKeyMaxBytes = 48
				spec.SigMaxBytes = 96
			case "canary_hash":
				spec.Kind = bunkernet.Hash
			default:
				// Auto-detect hash vs signature module by probing SelectorHash in the RV64IM sandbox.
				hashFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorHash, nil, []byte("bunkernet-probe"), nil)
				if err == nil {
					res := rv64im.Execute(code, hashFrame, rv64im.MaxVerifyGasMainnet)
					if res.Success && res.Output != ([32]byte{}) {
						spec.Kind = bunkernet.Hash
					} else {
						spec.Kind = bunkernet.Signature
						spec.PubKeyMinBytes = 32
						spec.PubKeyMaxBytes = 4096
						spec.SigMaxBytes = 4096
					}
				} else {
					spec.Kind = bunkernet.Signature
					spec.PubKeyMinBytes = 32
					spec.PubKeyMaxBytes = 4096
					spec.SigMaxBytes = 4096
				}
			}
		}
		modules = append(modules, spec)
	}
	return modules, nil
}

func parseBlockInterval(manifest *Manifest) time.Duration {
	if manifest != nil && manifest.BlockInterval != "" {
		if d, err := time.ParseDuration(manifest.BlockInterval); err == nil && d > 0 {
			return d
		}
	}
	return 2500 * time.Millisecond
}

func txWaitTimeout(manifest *Manifest) time.Duration {
	d := parseBlockInterval(manifest) * 12
	if d < 60*time.Second {
		return 60 * time.Second
	}
	return d
}

func waitForTargetBlock(ctx context.Context, rpc *RPCClient, manifest *Manifest, targetHeight uint64) (uint64, error) {
	interval := parseBlockInterval(manifest)
	cur, err := rpc.BlockNumber(ctx)
	var remaining uint64
	if err != nil {
		remaining = targetHeight
	} else if targetHeight > cur {
		remaining = targetHeight - cur
	}
	// Allow 2x the expected interval per block plus 90s consensus slack (floor 180s).
	timeout := time.Duration(remaining)*interval*2 + 90*time.Second
	if timeout < 180*time.Second {
		timeout = 180 * time.Second
	}
	return rpc.WaitForBlock(ctx, targetHeight, timeout)
}

func arsenalPoolStakes(id arsenal.CipherID, isCanary bool) (shieldAmt, swordAmt int64) {
	switch id {
	case arsenal.CipherMLDSA44:
		return 2400, 300
	case arsenal.CipherXMSS10192:
		return 1800, 250
	case arsenal.CipherLamportOTS256:
		return 1200, 200
	case arsenal.CipherCanaryRung1Trunc:
		return 150, 1400
	case arsenal.CipherCanaryRung2Tiny:
		return 200, 1100
	case arsenal.CipherCanaryRung3Affine:
		return 300, 950
	default:
		if isCanary {
			return 200, 1000
		}
		return 1000, 250
	}
}

// SeedDemoVaults registers all discovered RV64IM modules on 0x670001 and opens
// demo BountyVaults on 0x670002 with initial Shield & Sword pools.
func SeedDemoVaults(ctx context.Context, rpc *RPCClient, manifest *Manifest, modules []ModuleSpec) (*SeedResult, error) {
	supplier := findAccount(manifest, "supplier")
	shieldBacker := findAccount(manifest, "shield")
	swordBacker := findAccount(manifest, "sword")
	if supplier == nil || shieldBacker == nil || swordBacker == nil {
		return nil, errors.New("manifest missing required faucet accounts")
	}

	txTimeout := txWaitTimeout(manifest)
	res := &SeedResult{}
	schemeByName := make(map[string]uint16)
	codeHashByName := make(map[string]common.Hash)

	type pendingReg struct {
		mod    ModuleSpec
		txHash common.Hash
	}
	regPending := make([]pendingReg, 0, len(modules))
	for _, mod := range modules {
		calldata, err := bunkernet.PackRegistryCall(
			"registerArenaScheme",
			uint8(mod.Kind),
			mod.Code,
			mod.PubKeyMinBytes,
			mod.PubKeyMaxBytes,
			mod.SigMaxBytes,
			mod.MaxVerifyGas,
			mod.MetadataURI,
		)
		if err != nil {
			return nil, errors.Wrapf(err, "pack registerArenaScheme for %s", mod.Name)
		}
		txHash, err := rpc.SendTx(ctx, supplier.PrivKeyHex, bunkernet.AddrCipherRegistry, nil, calldata, 20_000_000)
		if err != nil {
			return nil, errors.Wrapf(err, "submit register %s", mod.Name)
		}
		regPending = append(regPending, pendingReg{mod: mod, txHash: txHash})
	}
	for _, pr := range regPending {
		rcpt, err := rpc.WaitReceipt(ctx, pr.txHash, txTimeout*2)
		if err != nil {
			return nil, errors.Wrapf(err, "register %s", pr.mod.Name)
		}
		schemeID, err := parseSchemeRegisteredID(rcpt)
		if err != nil {
			return nil, errors.Wrapf(err, "parse schemeId for %s", pr.mod.Name)
		}
		schemeByName[pr.mod.Name] = schemeID
		codeHashByName[pr.mod.Name] = pr.mod.CodeHash
		res.Schemes = append(res.Schemes, SeededScheme{
			Name:     pr.mod.Name,
			SchemeID: schemeID,
			Kind:     uint8(pr.mod.Kind),
			CodeHash: pr.mod.CodeHash.Hex(),
		})
	}

	tip, err := rpc.BlockNumber(ctx)
	if err != nil {
		return nil, err
	}
	lockUntil := tip + 120 + bunkernet.MinLockBlocks + 1000
	supplierAddr := common.HexToAddress(supplier.EthAddr)

	type pendingVault struct {
		name        string
		schemeID    uint16
		mode        bunkernet.ChallengeMode
		pk          []byte
		seed        []byte
		wotsSK      [67][32]byte
		arsenalDesc *arsenal.CipherDescriptor
		anchor      uint64
		uri         string
		shieldAmt   int64
		swordAmt    int64
	}
	var pending []pendingVault

	if sid, ok := schemeByName["wots_sha256"]; ok {
		masterSeed := sha256.Sum256([]byte("BunkerNet-Demo-WOTS-Vault-Seed-v1"))
		wotsSK, wotsPK := wotsKeygen(masterSeed)
		pending = append(pending, pendingVault{
			name:      "wots_sha256",
			schemeID:  sid,
			mode:      bunkernet.SigEUFCMA,
			pk:        wotsPK[:],
			wotsSK:    wotsSK,
			uri:       "sha256:1111111111111111111111111111111111111111111111111111111111111111 https://bunkernet.iotex.io/corpus/wots_sha256",
			shieldAmt: 800,
			swordAmt:  200,
		})
	}
	if sid, ok := schemeByName["toy_lattice"]; ok {
		latSeed := []byte("BunkerNet-Demo-ToyLattice-Seed-v1")
		latPK, _ := toyKeygenAndSign(latSeed, [32]byte{})
		pending = append(pending, pendingVault{
			name:      "toy_lattice",
			schemeID:  sid,
			mode:      bunkernet.SigEUFCMA,
			pk:        latPK,
			seed:      latSeed,
			uri:       "sha256:2222222222222222222222222222222222222222222222222222222222222222 https://bunkernet.iotex.io/corpus/toy_lattice",
			shieldAmt: 400,
			swordAmt:  650,
		})
	}
	if sid, ok := schemeByName["canary_hash"]; ok {
		hashSeed := []byte("IoTeX-Canary-Input-Block-0000001")
		pending = append(pending, pendingVault{
			name:      "canary_hash",
			schemeID:  sid,
			mode:      bunkernet.HashCollision,
			seed:      hashSeed,
			uri:       "sha256:3333333333333333333333333333333333333333333333333333333333333333 https://bunkernet.iotex.io/corpus/canary_hash",
			shieldAmt: 250,
			swordAmt:  900,
		})
	}

	day1Arsenal, err := arsenal.Day1Arsenal()
	if err != nil {
		return nil, errors.Wrap(err, "load Day-1 arsenal ciphers")
	}
	for i := range day1Arsenal {
		desc := day1Arsenal[i]
		sid, ok := schemeByName[string(desc.ID)]
		if !ok || codeHashByName[string(desc.ID)] != desc.CodeHash {
			continue
		}
		seed := []byte(fmt.Sprintf("BunkerNet-Demo-%s-Vault-Seed-v1", desc.ID))
		pk, err := desc.PublicKey(seed)
		if err != nil {
			return nil, errors.Wrapf(err, "derive public key for %s", desc.ID)
		}
		shieldAmt, swordAmt := arsenalPoolStakes(desc.ID, desc.IsCanary)
		descCopy := desc
		pending = append(pending, pendingVault{
			name:        string(desc.ID),
			schemeID:    sid,
			mode:        bunkernet.SigEUFCMA,
			pk:          pk,
			seed:        seed,
			arsenalDesc: &descCopy,
			uri:         desc.CorpusURI,
			shieldAmt:   shieldAmt,
			swordAmt:    swordAmt,
		})
	}

	resvHashes := make([]common.Hash, len(pending))
	for i := range pending {
		pv := &pending[i]
		var seedArg []byte
		if pv.mode != bunkernet.SigEUFCMA {
			seedArg = pv.seed
		}
		conf := bunkernet.ChallengeConfigHash(pv.schemeID, supplierAddr, lockUntil, pv.mode, pv.pk, seedArg)
		resvData, err := bunkernet.PackVaultCall("reserveChallenge", conf)
		if err != nil {
			return nil, err
		}
		txHash, err := rpc.SendTx(ctx, supplier.PrivKeyHex, bunkernet.AddrBountyVault, nil, resvData, 1_000_000)
		if err != nil {
			return nil, errors.Wrapf(err, "submit reserveChallenge for %s", pv.name)
		}
		resvHashes[i] = txHash
	}
	var maxAnchor uint64
	for i := range pending {
		pv := &pending[i]
		rcpt, err := rpc.WaitReceipt(ctx, resvHashes[i], txTimeout*2)
		if err != nil {
			return nil, errors.Wrapf(err, "reserveChallenge for %s", pv.name)
		}
		blkNum, err := rcpt.BlockNumberUint64()
		if err != nil {
			return nil, err
		}
		pv.anchor = blkNum + bunkernet.AnchorDelayBlocks
		if pv.anchor > maxAnchor {
			maxAnchor = pv.anchor
		}
	}

	if maxAnchor > 0 {
		if _, err := waitForTargetBlock(ctx, rpc, manifest, maxAnchor+1); err != nil {
			return nil, errors.Wrap(err, "wait for demo vault anchor blocks")
		}
	}

	type pendingPoolStake struct {
		label  string
		txHash common.Hash
	}
	var poolStakes []pendingPoolStake

	bountyStake := new(big.Int).Set(bunkernet.MinBountyStake)
	for _, pv := range pending {
		var createData []byte
		if pv.mode == bunkernet.SigEUFCMA {
			anchorHash, err := rpc.BlockHash(ctx, pv.anchor)
			if err != nil {
				return nil, err
			}
			da, db := bunkernet.SelfTestDigests(rpc.ChainIDN, pv.schemeID, anchorHash, pv.pk)
			var sigA, sigB []byte
			if pv.arsenalDesc != nil {
				var pk2 []byte
				pk2, sigA, sigB, err = pv.arsenalDesc.SignSelfTests(pv.seed, da, db)
				if err != nil {
					return nil, errors.Wrapf(err, "sign self-tests for %s", pv.name)
				}
				if !bytes.Equal(pk2, pv.pk) {
					return nil, errors.Errorf("derived pubkey mismatch for %s", pv.name)
				}
			} else if pv.name == "wots_sha256" {
				sigA = wotsSign(pv.wotsSK, da)
				sigB = wotsSign(pv.wotsSK, db)
			} else {
				_, sigA = toyKeygenAndSign(pv.seed, da)
				_, sigB = toyKeygenAndSign(pv.seed, db)
			}
			createData, err = bunkernet.PackVaultCall("createSignatureVault", pv.schemeID, lockUntil, pv.pk, [32]byte{}, pv.uri, pv.anchor, sigA, sigB)
			if err != nil {
				return nil, err
			}
		} else {
			createData, err = bunkernet.PackVaultCall("createHashVault", pv.schemeID, uint8(pv.mode), lockUntil, pv.anchor, pv.seed, pv.uri)
			if err != nil {
				return nil, err
			}
		}
		rcpt, err := rpc.SendAndWait(ctx, supplier.PrivKeyHex, bunkernet.AddrBountyVault, bountyStake, createData, 45_000_000, txTimeout)
		if err != nil {
			return nil, errors.Wrapf(err, "createVault for %s", pv.name)
		}
		vaultID, err := parseVaultCreatedID(rcpt)
		if err != nil {
			return nil, errors.Wrapf(err, "parse vaultId for %s", pv.name)
		}

		// Queue Shield and Sword pool stakes per vault; confirm batch once all vaults exist.
		if pv.shieldAmt > 0 {
			shieldData, _ := bunkernet.PackVaultCall("backShield", vaultID)
			h, err := rpc.SendTx(ctx, shieldBacker.PrivKeyHex, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(pv.shieldAmt), shieldData, 2_000_000)
			if err != nil {
				return nil, errors.Wrapf(err, "submit backShield vault %d", vaultID)
			}
			poolStakes = append(poolStakes, pendingPoolStake{label: fmt.Sprintf("backShield vault %d", vaultID), txHash: h})
		}
		if pv.swordAmt > 0 {
			swordData, _ := bunkernet.PackVaultCall("backSword", vaultID)
			h, err := rpc.SendTx(ctx, swordBacker.PrivKeyHex, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(pv.swordAmt), swordData, 2_000_000)
			if err != nil {
				return nil, errors.Wrapf(err, "submit backSword vault %d", vaultID)
			}
			poolStakes = append(poolStakes, pendingPoolStake{label: fmt.Sprintf("backSword vault %d", vaultID), txHash: h})
		}

		res.Vaults = append(res.Vaults, SeededVault{
			Name:      pv.name,
			VaultID:   vaultID,
			SchemeID:  pv.schemeID,
			Mode:      uint8(pv.mode),
			PubKeyHex: hex.EncodeToString(pv.pk),
			SeedHex:   hex.EncodeToString(pv.seed),
		})
	}
	for _, ps := range poolStakes {
		if _, err := rpc.WaitReceipt(ctx, ps.txHash, txTimeout*2); err != nil {
			return nil, errors.Wrap(err, ps.label)
		}
	}
	return res, nil
}

// RunSmokeTest executes full end-to-end Web3 verification against a live BunkerNet
// (ChainID=4691) cluster over HTTP JSON-RPC.
func RunSmokeTest(ctx context.Context, rpc *RPCClient, manifest *Manifest, modules []ModuleSpec) error {
	// 1. Verify eth_chainId == "0x1253" (4691).
	chainIDHex, err := rpc.ChainIDHex(ctx)
	if err != nil {
		return errors.Wrap(err, "eth_chainId")
	}
	if !strings.EqualFold(chainIDHex, "0x1253") {
		return errors.Errorf("expected eth_chainId 0x1253 (4691), got %q", chainIDHex)
	}

	canaryMod, ok := findModule(modules, "canary_hash")
	if !ok {
		return errors.New("canary_hash.bin module not found")
	}

	// 2. Verify 0x67000C sandbox eth_call.
	hashFrame, err := rv64im.EncodeInputFrame(rv64im.SelectorHash, nil, []byte("BunkerNet-Sandbox-Probe"), nil)
	if err != nil {
		return err
	}
	sandboxInput, err := bunkernet.PackSandboxCall("execute", canaryMod.Code, hashFrame, uint64(0))
	if err != nil {
		return err
	}
	sandboxOut, err := rpc.Call(ctx, common.Address{}, bunkernet.AddrSandbox, sandboxInput, 10_000_000)
	if err != nil {
		return errors.Wrap(err, "0x67000C sandbox eth_call")
	}
	unpackedSB, err := bunkernet.SandboxABI.Methods["execute"].Outputs.Unpack(sandboxOut)
	if err != nil {
		return errors.Wrap(err, "unpack sandbox output")
	}
	if !unpackedSB[0].(bool) || !unpackedSB[1].(bool) || unpackedSB[2].(uint64) == 0 {
		return errors.Errorf("unexpected sandbox result: success=%v valid=%v gas=%v", unpackedSB[0], unpackedSB[1], unpackedSB[2])
	}

	// 3. Register a fresh supplier cipher on 0x670001.
	supplier := findAccount(manifest, "supplier")
	shieldBacker := findAccount(manifest, "shield")
	swordBacker := findAccount(manifest, "sword")
	attacker := findAccount(manifest, "attacker")
	if supplier == nil || shieldBacker == nil || swordBacker == nil || attacker == nil {
		return errors.New("manifest missing required accounts")
	}
	supplierAddr := common.HexToAddress(supplier.EthAddr)
	attackerAddr := common.HexToAddress(attacker.EthAddr)

	regCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Hash),
		canaryMod.Code,
		uint32(0),
		uint32(0),
		uint32(0),
		uint64(5_000_000),
		canaryMod.MetadataURI,
	)
	if err != nil {
		return err
	}
	txTimeout := txWaitTimeout(manifest)
	regRcpt, err := rpc.SendAndWait(ctx, supplier.PrivKeyHex, bunkernet.AddrCipherRegistry, nil, regCall, 20_000_000, txTimeout)
	if err != nil {
		return errors.Wrap(err, "registerArenaScheme smoke test")
	}
	schemeID, err := parseSchemeRegisteredID(regRcpt)
	if err != nil {
		return errors.Wrap(err, "parse smoke-test schemeId")
	}

	// Verify getScheme eth_call returns Tier0Shadow and matching codeHash.
	schemeRec, err := fetchScheme(ctx, rpc, schemeID)
	if err != nil {
		return errors.Wrap(err, "getScheme after registration")
	}
	if schemeRec.Tier != uint8(bunkernet.Tier0Shadow) {
		return errors.Errorf("expected initial tier Tier0Shadow (%d), got %d", bunkernet.Tier0Shadow, schemeRec.Tier)
	}
	if schemeRec.CodeHash != canaryMod.CodeHash {
		return errors.Errorf("codeHash mismatch: got %x want %s", schemeRec.CodeHash, canaryMod.CodeHash.Hex())
	}

	// 4. Open a BountyVault on 0x670002.
	tip, err := rpc.BlockNumber(ctx)
	if err != nil {
		return err
	}
	lockUntil := tip + 60 + bunkernet.MinLockBlocks + 1000
	hashSeed := []byte("IoTeX-Canary-Input-Block-0000001")
	conf := bunkernet.ChallengeConfigHash(schemeID, supplierAddr, lockUntil, bunkernet.HashCollision, nil, hashSeed)
	resvData, err := bunkernet.PackVaultCall("reserveChallenge", conf)
	if err != nil {
		return err
	}
	resvRcpt, err := rpc.SendAndWait(ctx, supplier.PrivKeyHex, bunkernet.AddrBountyVault, nil, resvData, 1_000_000, txTimeout)
	if err != nil {
		return errors.Wrap(err, "reserveChallenge smoke test")
	}
	resvBlock, err := resvRcpt.BlockNumberUint64()
	if err != nil {
		return err
	}
	anchorBlock := resvBlock + bunkernet.AnchorDelayBlocks
	if _, err := waitForTargetBlock(ctx, rpc, manifest, anchorBlock+1); err != nil {
		return errors.Wrap(err, "wait for smoke-test anchor block")
	}

	createData, err := bunkernet.PackVaultCall(
		"createHashVault",
		schemeID,
		uint8(bunkernet.HashCollision),
		lockUntil,
		anchorBlock,
		hashSeed,
		"sha256:4444444444444444444444444444444444444444444444444444444444444444",
	)
	if err != nil {
		return err
	}
	createRcpt, err := rpc.SendAndWait(ctx, supplier.PrivKeyHex, bunkernet.AddrBountyVault, bunkernet.MinBountyStake, createData, 20_000_000, txTimeout)
	if err != nil {
		return errors.Wrap(err, "createHashVault smoke test")
	}
	vaultID, err := parseVaultCreatedID(createRcpt)
	if err != nil {
		return errors.Wrap(err, "parse smoke-test vaultId")
	}

	// 5. Stake Shield & Sword.
	shieldData, _ := bunkernet.PackVaultCall("backShield", vaultID)
	if _, err := rpc.SendAndWait(ctx, shieldBacker.PrivKeyHex, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(250), shieldData, 2_000_000, txTimeout); err != nil {
		return errors.Wrap(err, "backShield smoke test")
	}
	swordData, _ := bunkernet.PackVaultCall("backSword", vaultID)
	if _, err := rpc.SendAndWait(ctx, swordBacker.PrivKeyHex, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(350), swordData, 2_000_000, txTimeout); err != nil {
		return errors.Wrap(err, "backSword smoke test")
	}

	// 6. Submit a paid attack ticket (100 IOTX) and verify exact 20% burn share (20 IOTX) sent to 0x...dEaD.
	burnBefore, err := rpc.Balance(ctx, bunkernet.AddrBurnSink)
	if err != nil {
		return errors.Wrap(err, "burn balance before")
	}
	ticketFee := unit.ConvertIotxToRau(100)
	expectedBurnDelta := unit.ConvertIotxToRau(20)
	ticketData, err := bunkernet.PackVaultCall("submitAttackTicket", vaultID, []byte("invalid-collision-probe"))
	if err != nil {
		return err
	}
	if _, err := rpc.SendAndWait(ctx, attacker.PrivKeyHex, bunkernet.AddrBountyVault, ticketFee, ticketData, 10_000_000, txTimeout); err != nil {
		return errors.Wrap(err, "submitAttackTicket smoke test")
	}
	burnAfter, err := rpc.Balance(ctx, bunkernet.AddrBurnSink)
	if err != nil {
		return errors.Wrap(err, "burn balance after")
	}
	burnDelta := new(big.Int).Sub(burnAfter, burnBefore)
	if burnDelta.Cmp(expectedBurnDelta) != 0 {
		return errors.Errorf("0x...dEaD burn delta mismatch: got %s, expected %s", burnDelta, expectedBurnDelta)
	}

	// 7. Execute paid commitBreak + revealBreak on the Canary vault.
	colProof, err := bunkernet.PackCollisionProof(hashSeed, bytes.Repeat(hashSeed, 3))
	if err != nil {
		return err
	}
	salt := [32]byte{0x42, 0x67}
	commitHash := bunkernet.CommitHash(
		rpc.ChainIDN,
		bunkernet.Vault{
			VaultId:  vaultID,
			SchemeId: schemeID,
			Mode:     bunkernet.HashCollision,
		},
		attackerAddr,
		salt,
		colProof,
	)
	commitData, err := bunkernet.PackVaultCall("commitBreak", vaultID, commitHash)
	if err != nil {
		return err
	}
	commitRcpt, err := rpc.SendAndWait(ctx, attacker.PrivKeyHex, bunkernet.AddrBountyVault, bunkernet.ClaimBond, commitData, 5_000_000, txTimeout)
	if err != nil {
		return errors.Wrap(err, "commitBreak smoke test")
	}
	commitBlock, err := commitRcpt.BlockNumberUint64()
	if err != nil {
		return err
	}
	commitID, err := parseBreakCommittedID(commitRcpt)
	if err != nil {
		return errors.Wrap(err, "parse commitId")
	}

	if _, err := waitForTargetBlock(ctx, rpc, manifest, commitBlock+bunkernet.MinRevealBlocks); err != nil {
		return errors.Wrap(err, "wait for MinRevealBlocks")
	}
	revealData, err := bunkernet.PackVaultCall("revealBreak", vaultID, commitID, salt, colProof)
	if err != nil {
		return err
	}
	if _, err := rpc.SendAndWait(ctx, attacker.PrivKeyHex, bunkernet.AddrBountyVault, nil, revealData, 10_000_000, txTimeout); err != nil {
		return errors.Wrap(err, "revealBreak smoke test")
	}

	// 8. Verify broken cipher transitioned to TIER_3_QUARANTINED.
	schemeAfter, err := fetchScheme(ctx, rpc, schemeID)
	if err != nil {
		return errors.Wrap(err, "getScheme after break")
	}
	if schemeAfter.Tier != uint8(bunkernet.Tier3Quarantined) {
		return errors.Errorf("expected broken cipher tier TIER_3_QUARANTINED (%d), got %d", bunkernet.Tier3Quarantined, schemeAfter.Tier)
	}

	// 9. Verify accounting conservation via accountingTotals().
	totalsCall, _ := bunkernet.PackVaultCall("accountingTotals")
	totalsRaw, err := rpc.Call(ctx, common.Address{}, bunkernet.AddrBountyVault, totalsCall, 1_000_000)
	if err != nil {
		return errors.Wrap(err, "accountingTotals")
	}
	totalsVals, err := bunkernet.VaultABI.Methods["accountingTotals"].Outputs.Unpack(totalsRaw)
	if err != nil {
		return errors.Wrap(err, "unpack accountingTotals")
	}
	totalD := totalsVals[0].(*big.Int)
	sumLiab := new(big.Int)
	for i := 1; i < len(totalsVals); i++ {
		sumLiab.Add(sumLiab, totalsVals[i].(*big.Int))
	}
	if totalD.Cmp(sumLiab) != 0 {
		return errors.Errorf("accounting conservation failure: D=%s sum=%s", totalD, sumLiab)
	}
	return nil
}

type schemeView struct {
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
}

func fetchScheme(ctx context.Context, rpc *RPCClient, id uint16) (*schemeView, error) {
	calldata, err := bunkernet.PackRegistryCall("getScheme", id)
	if err != nil {
		return nil, err
	}
	raw, err := rpc.Call(ctx, common.Address{}, bunkernet.AddrCipherRegistry, calldata, 1_000_000)
	if err != nil {
		return nil, err
	}
	vals, err := bunkernet.RegistryABI.Methods["getScheme"].Outputs.Unpack(raw)
	if err != nil {
		return nil, err
	}
	v := vals[0].(struct {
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
	rec := schemeView(v)
	return &rec, nil
}

func parseSchemeRegisteredID(rcpt *TxReceipt) (uint16, error) {
	sig := crypto.Keccak256Hash([]byte("SchemeRegistered(uint16,uint8,uint8,bytes32,address)"))
	for _, lg := range rcpt.Logs {
		if len(lg.Topics) >= 2 && strings.EqualFold(lg.Topics[0], sig.Hex()) {
			v, err := parseHexUint64(lg.Topics[1])
			if err == nil {
				return uint16(v), nil
			}
		}
	}
	return 0, errors.Errorf("SchemeRegistered (%s) log not found in receipt (tx=%s block=%s status=%s gas=%s logs=%+v)",
		sig.Hex(), rcpt.TransactionHash, rcpt.BlockNumber, rcpt.Status, rcpt.GasUsed, rcpt.Logs)
}

func parseVaultCreatedID(rcpt *TxReceipt) (uint64, error) {
	sig := crypto.Keccak256Hash([]byte("VaultCreated(uint64,uint16,uint8,address,uint256,uint64)"))
	for _, lg := range rcpt.Logs {
		if len(lg.Topics) >= 2 && strings.EqualFold(lg.Topics[0], sig.Hex()) {
			return parseHexUint64(lg.Topics[1])
		}
	}
	return 0, errors.New("VaultCreated log not found in receipt")
}

func parseBreakCommittedID(rcpt *TxReceipt) (uint64, error) {
	sig := crypto.Keccak256Hash([]byte("BreakCommitted(uint64,uint64,address,bytes32)"))
	for _, lg := range rcpt.Logs {
		if len(lg.Topics) >= 3 && strings.EqualFold(lg.Topics[0], sig.Hex()) {
			return parseHexUint64(lg.Topics[2])
		}
	}
	return 0, errors.New("BreakCommitted log not found in receipt")
}

func findAccount(m *Manifest, name string) *AccountInfo {
	for i := range m.FaucetAccounts {
		if m.FaucetAccounts[i].Name == name {
			return &m.FaucetAccounts[i]
		}
	}
	return nil
}

func findModule(modules []ModuleSpec, name string) (ModuleSpec, bool) {
	for _, m := range modules {
		if m.Name == name {
			return m, true
		}
	}
	return ModuleSpec{}, false
}

// --- WOTS-SHA256 reference keygen/signer matching pkg/rv64im/testdata/wots_sha256.bin ---

func wotsChain(seed [32]byte, chainIdx uint8, startStep, endStep uint8) [32]byte {
	cur := seed
	for step := startStep; step < endStep; step++ {
		h := sha256.New()
		h.Write([]byte{'W', 'O', 'T', 'S', chainIdx, step})
		h.Write(cur[:])
		copy(cur[:], h.Sum(nil))
	}
	return cur
}

func wotsDigits(digest [32]byte) [67]uint8 {
	var d [67]uint8
	var csum uint32
	for i := 0; i < 32; i++ {
		hi := (digest[i] >> 4) & 0x0f
		lo := digest[i] & 0x0f
		d[2*i] = hi
		d[2*i+1] = lo
		csum += uint32(15-hi) + uint32(15-lo)
	}
	d[64] = uint8((csum >> 8) & 0x0f)
	d[65] = uint8((csum >> 4) & 0x0f)
	d[66] = uint8(csum & 0x0f)
	return d
}

func wotsKeygen(masterSeed [32]byte) (sk [67][32]byte, pk [32]byte) {
	pkHasher := sha256.New()
	pkHasher.Write([]byte("IoTeX-WOTS-PK-v1"))
	for i := 0; i < 67; i++ {
		h := sha256.New()
		h.Write([]byte{'W', 'O', 'T', 'S', '-', 'S', 'K', byte(i)})
		h.Write(masterSeed[:])
		copy(sk[i][:], h.Sum(nil))
		tip := wotsChain(sk[i], uint8(i), 0, 15)
		pkHasher.Write(tip[:])
	}
	copy(pk[:], pkHasher.Sum(nil))
	return
}

func wotsSign(sk [67][32]byte, digest [32]byte) []byte {
	digits := wotsDigits(digest)
	sig := make([]byte, 67*32)
	for i := 0; i < 67; i++ {
		val := wotsChain(sk[i], uint8(i), 0, digits[i])
		copy(sig[i*32:(i+1)*32], val[:])
	}
	return sig
}

// --- ToyLattice reference keygen/signer matching pkg/rv64im/testdata/toy_lattice.bin ---

const toyQ = 257

func toyModQ(x int) int {
	r := x % toyQ
	if r < 0 {
		r += toyQ
	}
	return r
}

func toyExpandA(seedA []byte) [16][32]int {
	var A [16][32]int
	for i := 0; i < 16; i++ {
		h0 := sha256.New()
		h0.Write([]byte("TOY-A"))
		h0.Write(seedA)
		h0.Write([]byte{byte(i), 0})
		r0 := h0.Sum(nil)

		h1 := sha256.New()
		h1.Write([]byte("TOY-A"))
		h1.Write(seedA)
		h1.Write([]byte{byte(i), 1})
		r1 := h1.Sum(nil)

		for j := 0; j < 16; j++ {
			A[i][j] = int(binary.LittleEndian.Uint16(r0[2*j:2*j+2])) % toyQ
			A[i][16+j] = int(binary.LittleEndian.Uint16(r1[2*j:2*j+2])) % toyQ
		}
	}
	return A
}

func toyChallenge(pk []byte, digest [32]byte, wBytes [32]byte) int {
	ch := sha256.New()
	ch.Write([]byte("IoTeX-ToyLattice-v1"))
	ch.Write(pk)
	ch.Write(digest[:])
	ch.Write(wBytes[:])
	return int(ch.Sum(nil)[0]%15) + 1
}

func toyKeygenAndSign(seed []byte, digest [32]byte) (pk []byte, sig []byte) {
	seedDigest := sha256.Sum256(seed)
	seedA := seedDigest[:16]
	A := toyExpandA(seedA)

	var s [32]int
	for j := 0; j < 32; j++ {
		s[j] = int(seedDigest[16+(j%16)]%3) - 1
	}
	pk = make([]byte, 48)
	copy(pk[:16], seedA)
	for i := 0; i < 16; i++ {
		acc := 0
		for j := 0; j < 32; j++ {
			acc += A[i][j] * s[j]
		}
		binary.LittleEndian.PutUint16(pk[16+2*i:], uint16(toyModQ(acc)))
	}

	// Pick y such that flipping digest[0] yields a distinct challenge c so the
	// protocol's 1-bit-flip self-test rejects {digest^1, sig} deterministically
	// despite the 4-bit (mod 15) Fiat-Shamir challenge space.
	badDigest := digest
	badDigest[0] ^= 1

	var y [32]int
	var wBytes [32]byte
	var c int
	for attempt := 0; attempt < 256; attempt++ {
		h := sha256.New()
		h.Write(seed)
		h.Write(digest[:])
		if attempt > 0 {
			h.Write([]byte{'#', byte(attempt)})
		}
		ySeed := h.Sum(nil)
		for j := 0; j < 32; j++ {
			y[j] = int(ySeed[j]%81) - 40
		}
		for i := 0; i < 16; i++ {
			acc := 0
			for j := 0; j < 32; j++ {
				acc += A[i][j] * y[j]
			}
			binary.LittleEndian.PutUint16(wBytes[2*i:], uint16(toyModQ(acc)))
		}
		c = toyChallenge(pk, digest, wBytes)
		if c != toyChallenge(pk, badDigest, wBytes) {
			break
		}
	}

	sig = make([]byte, 96)
	copy(sig[:32], wBytes[:])
	for j := 0; j < 32; j++ {
		binary.LittleEndian.PutUint16(sig[32+2*j:], uint16(int16(y[j]+c*s[j])))
	}
	return pk, sig
}
