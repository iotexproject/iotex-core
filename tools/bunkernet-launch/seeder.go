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

	bls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
	"github.com/consensys/gnark-crypto/ecc/bls12-381/fp"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/bn256"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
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

// SeededSmartAccount summarizes a deployed demo PluggableCipherAccount (public fields only).
type SeededSmartAccount struct {
	FactoryAddress     string `json:"factoryAddress"`
	AccountAddress     string `json:"accountAddress"`
	SchemeID           uint16 `json:"schemeId"`
	SchemeName         string `json:"schemeName"`
	PubKeyHex          string `json:"pubKeyHex"`
	SaltHex            string `json:"saltHex,omitempty"`
	RecoverySchemeID   uint16 `json:"recoverySchemeId,omitempty"`
	RecoveryPubKeyHash string `json:"recoveryPubKeyHash,omitempty"`
	CreateTxHash       string `json:"createTxHash,omitempty"`
}

// SeedResult summarizes all seeded schemes, vaults, and smart account infrastructure.
type SeedResult struct {
	Schemes              []SeededScheme      `json:"schemes"`
	Vaults               []SeededVault       `json:"vaults"`
	CipherAccountFactory string              `json:"cipherAccountFactory,omitempty"`
	DemoSmartAccount     *SeededSmartAccount `json:"demoSmartAccount,omitempty"`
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

	// Ensure canonical WOTS-w16 template (abc.bin) is also available in 0x670001 if not present in testdata.
	hasABCTemplate := false
	for _, ch := range codeHashByName {
		if ch == account.ABCTemplateCodeHash {
			hasABCTemplate = true
			break
		}
	}
	if !hasABCTemplate {
		abcCode := account.ABCTemplateBytecode()
		abcSum := sha256.Sum256(abcCode)
		abcMeta := fmt.Sprintf("sha256:%x name=abc_wots", abcSum)
		abcCall, err := bunkernet.PackRegistryCall(
			"registerArenaScheme",
			uint8(bunkernet.Signature),
			abcCode,
			uint32(account.ABCPubKeySize),
			uint32(account.ABCPubKeySize),
			uint32(account.ABCSigSize),
			uint64(rv64im.MaxVerifyGasMainnet),
			abcMeta,
		)
		if err != nil {
			return nil, errors.Wrap(err, "pack registerArenaScheme for abc_wots")
		}
		abcRcpt, err := rpc.SendAndWait(ctx, supplier.PrivKeyHex, bunkernet.AddrCipherRegistry, nil, abcCall, 20_000_000, txTimeout*2)
		if err != nil {
			return nil, errors.Wrap(err, "register abc_wots")
		}
		abcID, err := parseSchemeRegisteredID(abcRcpt)
		if err != nil {
			return nil, errors.Wrap(err, "parse schemeId for abc_wots")
		}
		schemeByName["abc_wots"] = abcID
		codeHashByName["abc_wots"] = account.ABCTemplateCodeHash
		res.Schemes = append(res.Schemes, SeededScheme{
			Name:     "abc_wots",
			SchemeID: abcID,
			Kind:     uint8(bunkernet.Signature),
			CodeHash: account.ABCTemplateCodeHash.Hex(),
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
		label     string
		shieldAmt int64
		swordAmt  int64
		vaultID   uint64
	}
	var poolStakes []pendingPoolStake

	const vaultBatchSize = 3
	type submittedVault struct {
		pv     pendingVault
		txHash common.Hash
	}
	bountyStake := new(big.Int).Set(bunkernet.MinBountyStake)
	for start := 0; start < len(pending); start += vaultBatchSize {
		end := start + vaultBatchSize
		if end > len(pending) {
			end = len(pending)
		}
		batch := make([]submittedVault, 0, end-start)
		for _, pv := range pending[start:end] {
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
				var perr error
				createData, perr = bunkernet.PackVaultCall("createHashVault", pv.schemeID, uint8(pv.mode), lockUntil, pv.anchor, pv.seed, pv.uri)
				if perr != nil {
					return nil, perr
				}
			}
			txHash, err := rpc.SendTx(ctx, supplier.PrivKeyHex, bunkernet.AddrBountyVault, bountyStake, createData, 45_000_000)
			if err != nil {
				return nil, errors.Wrapf(err, "submit createVault for %s", pv.name)
			}
			batch = append(batch, submittedVault{pv: pv, txHash: txHash})
		}
		for _, sv := range batch {
			rcpt, err := rpc.WaitReceipt(ctx, sv.txHash, txTimeout*3)
			if err != nil {
				return nil, errors.Wrapf(err, "createVault for %s", sv.pv.name)
			}
			vaultID, err := parseVaultCreatedID(rcpt)
			if err != nil {
				return nil, errors.Wrapf(err, "parse vaultId for %s", sv.pv.name)
			}

			if sv.pv.shieldAmt > 0 || sv.pv.swordAmt > 0 {
				poolStakes = append(poolStakes, pendingPoolStake{
					label:     sv.pv.name,
					shieldAmt: sv.pv.shieldAmt,
					swordAmt:  sv.pv.swordAmt,
					vaultID:   vaultID,
				})
			}

			res.Vaults = append(res.Vaults, SeededVault{
				Name:      sv.pv.name,
				VaultID:   vaultID,
				SchemeID:  sv.pv.schemeID,
				Mode:      uint8(sv.pv.mode),
				PubKeyHex: hex.EncodeToString(sv.pv.pk),
				SeedHex:   hex.EncodeToString(sv.pv.seed),
			})
		}
	}
	// Submit Shield and Sword pool stakes after all vaults exist so they never compete with createVault in Mint.
	type submittedPoolStake struct {
		label  string
		txHash common.Hash
	}
	var poolTxHashes []submittedPoolStake
	for _, ps := range poolStakes {
		if ps.shieldAmt > 0 {
			shieldData, _ := bunkernet.PackVaultCall("backShield", ps.vaultID)
			h, err := rpc.SendTx(ctx, shieldBacker.PrivKeyHex, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(ps.shieldAmt), shieldData, 2_000_000)
			if err != nil {
				return nil, errors.Wrapf(err, "submit backShield vault %d (%s)", ps.vaultID, ps.label)
			}
			poolTxHashes = append(poolTxHashes, submittedPoolStake{label: fmt.Sprintf("backShield vault %d", ps.vaultID), txHash: h})
		}
		if ps.swordAmt > 0 {
			swordData, _ := bunkernet.PackVaultCall("backSword", ps.vaultID)
			h, err := rpc.SendTx(ctx, swordBacker.PrivKeyHex, bunkernet.AddrBountyVault, unit.ConvertIotxToRau(ps.swordAmt), swordData, 2_000_000)
			if err != nil {
				return nil, errors.Wrapf(err, "submit backSword vault %d (%s)", ps.vaultID, ps.label)
			}
			poolTxHashes = append(poolTxHashes, submittedPoolStake{label: fmt.Sprintf("backSword vault %d", ps.vaultID), txHash: h})
		}
	}
	for _, pt := range poolTxHashes {
		if _, err := rpc.WaitReceipt(ctx, pt.txHash, txTimeout*2); err != nil {
			return nil, errors.Wrap(err, pt.label)
		}
	}

	// Deploy CipherAccountFactory and seed a funded PluggableCipherAccount demo.
	factoryAddr, err := deployAndVerifyCipherFactory(ctx, rpc, supplier.PrivKeyHex, txTimeout*2)
	if err != nil {
		return nil, errors.Wrap(err, "deploy CipherAccountFactory")
	}
	res.CipherAccountFactory = factoryAddr.Hex()

	demoSchemeName := "ml_dsa_44"
	demoSchemeID, ok := schemeByName[demoSchemeName]
	var demoPubKey []byte
	if ok {
		desc, derr := arsenal.GetCipher(arsenal.CipherMLDSA44)
		if derr != nil {
			return nil, errors.Wrap(derr, "load ml_dsa_44 descriptor")
		}
		demoPubKey, err = desc.PublicKey([]byte("BunkerNet-Demo-SmartAccount-Seed-v1"))
		if err != nil {
			return nil, errors.Wrap(err, "derive ml_dsa_44 demo account pubkey")
		}
	} else if abcID, okABC := schemeByName["abc_wots"]; okABC {
		demoSchemeName = "abc_wots"
		demoSchemeID = abcID
		demoPubKey = account.ABCPublicKey([]byte("BunkerNet-Demo-SmartAccount-ABC-v1"))
	}
	if demoSchemeID != 0 && len(demoPubKey) > 0 {
		demoSalt := crypto.Keccak256Hash([]byte("bunkernet-demo-smart-account-v1"))
		createData, err := account.PackFactoryCreateAccount(demoSchemeID, demoPubKey, 0, [32]byte{}, demoSalt)
		if err != nil {
			return nil, errors.Wrap(err, "pack demo createAccount")
		}
		expectedAcct, err := account.ComputeCreate2Address(factoryAddr, demoSchemeID, demoPubKey, 0, [32]byte{}, demoSalt)
		if err != nil {
			return nil, errors.Wrap(err, "compute demo smart account CREATE2 address")
		}
		createRcpt, err := rpc.SendAndWait(ctx, supplier.PrivKeyHex, factoryAddr, unit.ConvertIotxToRau(50), createData, 5_000_000, txTimeout*2)
		if err != nil {
			return nil, errors.Wrap(err, "create demo PluggableCipherAccount")
		}
		code, err := rpc.CodeAt(ctx, expectedAcct)
		if err != nil {
			return nil, errors.Wrap(err, "fetch demo PluggableCipherAccount code")
		}
		if len(code) != 45 {
			return nil, errors.Errorf("expected 45-byte EIP-1167 proxy for demo smart account, got %d bytes", len(code))
		}
		res.DemoSmartAccount = &SeededSmartAccount{
			FactoryAddress:     factoryAddr.Hex(),
			AccountAddress:     expectedAcct.Hex(),
			SchemeID:           demoSchemeID,
			SchemeName:         demoSchemeName,
			PubKeyHex:          hex.EncodeToString(demoPubKey),
			SaltHex:            demoSalt.Hex(),
			RecoverySchemeID:   0,
			RecoveryPubKeyHash: common.Hash{}.Hex(),
			CreateTxHash:       createRcpt.TransactionHash,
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

	// 10. Verify BN254 (0x06, 0x08), KZG (0x0a), and BLS12-381 (0x0b) cryptographic sunset
	// using valid cryptographic inputs via an inline EVM STATICCALL probe contract,
	// while confirming SHA-256 (0x02) remains enabled.
	if err := verifySunsetPrecompilesLive(ctx, rpc, supplier.PrivKeyHex, txTimeout); err != nil {
		return errors.Wrap(err, "cryptographic sunset verification")
	}

	// 11. Deploy CipherAccountFactory and verify end-to-end PluggableCipherAccount
	// lifecycle (abc_wots IOTX transfer + ml_dsa_44 contract call & multi-tx nonce)
	// via relayer submission on live BunkerNet (4691).
	if err := verifyPluggableCipherAccountsLive(ctx, rpc, supplier.PrivKeyHex, attacker.PrivKeyHex, modules, txTimeout); err != nil {
		return errors.Wrap(err, "pluggable cipher account E2E verification")
	}
	return nil
}

func deployAndVerifyCipherFactory(ctx context.Context, rpc *RPCClient, deployerKeyHex string, timeout time.Duration) (common.Address, error) {
	factoryAddr, _, err := rpc.DeployContract(ctx, deployerKeyHex, nil, account.FactoryBytecode, 15_000_000, timeout)
	if err != nil {
		return common.Address{}, err
	}
	acctImplCall, err := account.PackFactoryAccountImplementation()
	if err != nil {
		return common.Address{}, err
	}
	acctImplRaw, err := rpc.Call(ctx, common.Address{}, factoryAddr, acctImplCall, 1_000_000)
	if err != nil {
		return common.Address{}, errors.Wrap(err, "query accountImplementation")
	}
	acctImpl, err := account.UnpackFactoryAddress("accountImplementation", acctImplRaw)
	if err != nil {
		return common.Address{}, err
	}
	if want := crypto.CreateAddress(factoryAddr, 1); acctImpl != want {
		return common.Address{}, errors.Errorf("accountImplementation mismatch: got %s want %s", acctImpl.Hex(), want.Hex())
	}
	implCall, err := account.PackFactoryImplementation()
	if err != nil {
		return common.Address{}, err
	}
	implRaw, err := rpc.Call(ctx, common.Address{}, factoryAddr, implCall, 1_000_000)
	if err != nil {
		return common.Address{}, errors.Wrap(err, "query implementation")
	}
	implAddr, err := account.UnpackFactoryAddress("implementation", implRaw)
	if err != nil {
		return common.Address{}, err
	}
	if want := crypto.CreateAddress(factoryAddr, 2); implAddr != want {
		return common.Address{}, errors.Errorf("implementation mismatch: got %s want %s", implAddr.Hex(), want.Hex())
	}
	return factoryAddr, nil
}

type sunsetEVMBuilder struct {
	code   []byte
	labels map[string]int
	fixups []struct {
		pos   int
		label string
	}
}

func newSunsetEVMBuilder() *sunsetEVMBuilder {
	return &sunsetEVMBuilder{labels: make(map[string]int)}
}

func (b *sunsetEVMBuilder) emit(ops ...byte) {
	b.code = append(b.code, ops...)
}

func (b *sunsetEVMBuilder) mark(label string) {
	b.labels[label] = len(b.code)
	b.emit(0x5b) // JUMPDEST
}

func (b *sunsetEVMBuilder) pushLabel(label string) {
	b.emit(0x61) // PUSH2
	b.fixups = append(b.fixups, struct {
		pos   int
		label string
	}{pos: len(b.code), label: label})
	b.emit(0x00, 0x00)
}

func (b *sunsetEVMBuilder) buildRuntime() []byte {
	out := append([]byte(nil), b.code...)
	for _, f := range b.fixups {
		off, ok := b.labels[f.label]
		if !ok {
			panic("unknown evm label: " + f.label)
		}
		out[f.pos] = byte(off >> 8)
		out[f.pos+1] = byte(off)
	}
	return out
}

const (
	sunsetProbeModeStaticCall   byte = 0x00
	sunsetProbeModeNestedCall   byte = 0x01
	sunsetProbeModeCallAndLog   byte = 0x02
	sunsetProbeModeCallOrRevert byte = 0x03
)

// BuildSunsetProbeInitCode builds an EVM probe contract accepting
// calldata = mode(1 byte) || target(20 bytes) || innerCalldata.
// Modes:
//   - 0x00: direct STATICCALL(200_000, target, inner) returning (ok, gasUsed, retSize, retWord0)
//   - 0x01: nested STATICCALL(400_000, address(this), 0x00 || target || inner) returning 128 bytes
//   - 0x02: CALL(200_000, target, 0, inner), emits LOG1(mem[0:128], topic=target), returns 128 bytes
//   - 0x03: CALL(200_000, target, 0, inner), REVERT(mem[0:128]) if ok==0, else returns 128 bytes
func BuildSunsetProbeInitCode() []byte {
	b := newSunsetEVMBuilder()

	// Guard: if CALLDATASIZE < 21 => REVERT(0, 0)
	b.emit(0x60, 0x15, 0x36, 0x10) // PUSH1 21, CALLDATASIZE, LT
	b.pushLabel("revert_empty")
	b.emit(0x57) // JUMPI

	// Load mode = calldata[0] -> [mode]
	b.emit(0x5f, 0x35, 0x60, 0xf8, 0x1c) // PUSH0, CALLDATALOAD, PUSH1 248, SHR

	// If mode == 1 -> jump to nested contract-to-contract call
	b.emit(0x80, 0x60, sunsetProbeModeNestedCall, 0x14) // DUP1, PUSH1 1, EQ
	b.pushLabel("nested")
	b.emit(0x57) // JUMPI

	// Extract target (calldata[1..21]) and copy inner input to mem[0..]
	// Stack: [innerLen, target, mode]
	b.emit(0x60, 0x01, 0x35, 0x60, 0x60, 0x1c) // PUSH1 1, CALLDATALOAD, PUSH1 96, SHR
	b.emit(0x60, 0x15, 0x36, 0x03)             // PUSH1 21, CALLDATASIZE, SUB
	b.emit(0x80, 0x60, 0x15, 0x5f, 0x37)       // DUP1, PUSH1 21, PUSH0, CALLDATACOPY
	b.emit(0x82, 0x15)                         // DUP3 (mode), ISZERO
	b.pushLabel("do_static")
	b.emit(0x57) // JUMPI

	// CALL(gas=200_000, addr=target, val=0, argsOff=0, argsLen=innerLen, retOff=0, retLen=0)
	b.emit(0x5a, 0x5f, 0x5f, 0x83, 0x5f, 0x5f, 0x87) // GAS, PUSH0, PUSH0, DUP4, PUSH0, PUSH0, DUP8
	b.emit(0x62, 0x03, 0x0d, 0x40, 0xf1)             // PUSH3 200000, CALL
	b.pushLabel("after_call")
	b.emit(0x56) // JUMP

	// STATICCALL(gas=200_000, addr=target, argsOff=0, argsLen=innerLen, retOff=0, retLen=0)
	b.mark("do_static")
	b.emit(0x5a, 0x5f, 0x5f, 0x83, 0x5f, 0x86) // GAS, PUSH0, PUSH0, DUP4, PUSH0, DUP7
	b.emit(0x62, 0x03, 0x0d, 0x40, 0xfa)       // PUSH3 200000, STATICCALL

	// Record (ok, gasUsed, retSize, retWord0) in mem[0:128]
	b.mark("after_call")
	b.emit(0x5a, 0x90, 0x91, 0x03)       // GAS, SWAP1, SWAP2, SUB -> [gasUsed, ok, innerLen, target, mode]
	b.emit(0x60, 0x20, 0x52)             // PUSH1 32, MSTORE
	b.emit(0x80, 0x5f, 0x52)             // DUP1, PUSH0, MSTORE (ok)
	b.emit(0x3d, 0x80, 0x60, 0x40, 0x52) // RETURNDATASIZE, DUP1, PUSH1 64, MSTORE
	b.emit(0x5f, 0x60, 0x60, 0x52)       // PUSH0, PUSH1 96, MSTORE
	b.emit(0x80, 0x60, 0x20, 0x11)       // DUP1, PUSH1 32, GT (32 > rds)
	b.pushLabel("copy_ret")
	b.emit(0x57)             // JUMPI
	b.emit(0x50, 0x60, 0x20) // POP, PUSH1 32
	b.mark("copy_ret")
	b.emit(0x5f, 0x60, 0x60, 0x3e) // PUSH0, PUSH1 96, RETURNDATACOPY

	// Mode 2: emit LOG1(0, 128, target) and return 128 bytes
	b.emit(0x83, 0x60, sunsetProbeModeCallAndLog, 0x14, 0x15) // DUP4, PUSH1 2, EQ, ISZERO
	b.pushLabel("check_mode3")
	b.emit(0x57)                         // JUMPI
	b.emit(0x82, 0x60, 0x80, 0x5f, 0xa1) // DUP3 (target), PUSH1 128, PUSH0, LOG1
	b.pushLabel("ret_mem")
	b.emit(0x56) // JUMP

	// Mode 3: if ok == 0 => REVERT(0, 128)
	b.mark("check_mode3")
	b.emit(0x83, 0x60, sunsetProbeModeCallOrRevert, 0x14, 0x15) // DUP4, PUSH1 3, EQ, ISZERO
	b.pushLabel("ret_mem")
	b.emit(0x57)       // JUMPI
	b.emit(0x80, 0x15) // DUP1 (ok), ISZERO
	b.pushLabel("revert_mem")
	b.emit(0x57) // JUMPI

	b.mark("ret_mem")
	b.emit(0x60, 0x80, 0x5f, 0xf3) // PUSH1 128, PUSH0, RETURN

	b.mark("revert_mem")
	b.emit(0x60, 0x80, 0x5f, 0xfd) // PUSH1 128, PUSH0, REVERT

	// Nested contract-to-contract call: STATICCALL(400_000, address(this), 0x00 || calldata[1:])
	b.mark("nested")
	b.emit(0x50)                         // POP (mode)
	b.emit(0x5f, 0x5f, 0x52)             // PUSH0, PUSH0, MSTORE (mem[0] = 0x00)
	b.emit(0x60, 0x01, 0x36, 0x03)       // PUSH1 1, CALLDATASIZE, SUB
	b.emit(0x60, 0x01, 0x60, 0x01, 0x37) // PUSH1 1, PUSH1 1, CALLDATACOPY
	b.emit(0x5f, 0x5f, 0x36, 0x5f, 0x30) // PUSH0, PUSH0, CALLDATASIZE, PUSH0, ADDRESS
	b.emit(0x62, 0x06, 0x1a, 0x80, 0xfa) // PUSH3 400000, STATICCALL
	b.emit(0x15)                         // ISZERO
	b.pushLabel("revert_empty")
	b.emit(0x57)                         // JUMPI
	b.emit(0x3d, 0x80, 0x5f, 0x5f, 0x3e) // RETURNDATASIZE, DUP1, PUSH0, PUSH0, RETURNDATACOPY
	b.emit(0x5f, 0xf3)                   // PUSH0, RETURN

	b.mark("revert_empty")
	b.emit(0x5f, 0x5f, 0xfd) // PUSH0, PUSH0, REVERT

	rt := b.buildRuntime()
	init := []byte{
		0x61, byte(len(rt) >> 8), byte(len(rt)),
		0x80,
		0x60, 0x0a,
		0x5f,
		0x39,
		0x5f,
		0xf3,
	}
	return append(init, rt...)
}

func buildSunsetProbeCalldata(mode byte, vec sunsetProbeVector) []byte {
	out := make([]byte, 0, 1+20+len(vec.input))
	out = append(out, mode)
	out = append(out, vec.addr.Bytes()...)
	out = append(out, vec.input...)
	return out
}

type sunsetProbeResult struct {
	ok       bool
	gasUsed  uint64
	retSize  uint64
	retWord0 [32]byte
}

func decodeSunsetProbeOutput(raw []byte) (sunsetProbeResult, error) {
	if len(raw) != 128 {
		return sunsetProbeResult{}, errors.Errorf("probe output length %d, expected 128", len(raw))
	}
	var word0 [32]byte
	copy(word0[:], raw[96:128])
	return sunsetProbeResult{
		ok:       new(big.Int).SetBytes(raw[0:32]).Sign() != 0,
		gasUsed:  new(big.Int).SetBytes(raw[32:64]).Uint64(),
		retSize:  new(big.Int).SetBytes(raw[64:96]).Uint64(),
		retWord0: word0,
	}, nil
}

func assertSunsetProbeResult(label string, vec sunsetProbeVector, res sunsetProbeResult) error {
	if res.ok != vec.wantStatus {
		return errors.Errorf("%s: ok=%v, expected ok=%v (gasUsed=%d retSize=%d)", label, res.ok, vec.wantStatus, res.gasUsed, res.retSize)
	}
	if vec.wantStatus {
		want := sha256.Sum256(vec.input)
		if res.retSize != 32 || res.retWord0 != want {
			return errors.Errorf("%s: unexpected control output retSize=%d word0=%x want=%x", label, res.retSize, res.retWord0, want)
		}
		if res.gasUsed >= 10_000 {
			return errors.Errorf("%s: control SHA-256 consumed suspicious gas=%d", label, res.gasUsed)
		}
		return nil
	}
	if res.retSize != 0 {
		return errors.Errorf("%s: disabled precompile unexpectedly returned %d bytes", label, res.retSize)
	}
	if res.gasUsed < 199_000 {
		return errors.Errorf("%s: disabled precompile burned gas=%d (<199000), expected disabled precompile error consuming forwarded 200k gas", label, res.gasUsed)
	}
	return nil
}

// BuildStateTargetInitCode builds a minimal payable EVM state target contract:
// - calldata >= 32 bytes: stores calldata[0..32] into storage slot 0
// - calldata < 32 bytes: returns storage slot 0 (32 bytes)
func BuildStateTargetInitCode() []byte {
	rt := []byte{
		0x60, 0x20, // PUSH1 32
		0x36,       // CALLDATASIZE
		0x10,       // LT (1 if cs < 32)
		0x60, 0x0c, // PUSH1 12 (read JUMPDEST)
		0x57,       // JUMPI
		0x5f,       // PUSH0
		0x35,       // CALLDATALOAD
		0x5f,       // PUSH0
		0x55,       // SSTORE
		0x00,       // STOP
		0x5b,       // JUMPDEST (offset 12)
		0x5f,       // PUSH0
		0x54,       // SLOAD
		0x5f,       // PUSH0
		0x52,       // MSTORE
		0x60, 0x20, // PUSH1 32
		0x5f, // PUSH0
		0xf3, // RETURN
	}
	init := []byte{
		0x60, byte(len(rt)),
		0x80,
		0x60, 0x0a,
		0x5f,
		0x39,
		0x60, byte(len(rt)),
		0x5f,
		0xf3,
	}
	init[4] = byte(len(init))
	return append(init, rt...)
}

type sunsetProbeVector struct {
	name       string
	addr       common.Address
	input      []byte
	wantStatus bool
}

func buildSunsetProbeVectors() ([]sunsetProbeVector, error) {
	// 1. Control: 0x02 SHA-256 must succeed.
	shaIn := []byte("BunkerNet-Sunset-Probe-SHA256-Control")

	// 2. 0x06 BN254 Add: G1=(1,2) + G1=(1,2) (128 bytes).
	bnAddIn := make([]byte, 128)
	bnAddIn[31] = 1
	bnAddIn[63] = 2
	bnAddIn[95] = 1
	bnAddIn[127] = 2

	// 3. 0x07 BN254 ScalarMul: G1=(1,2) * 2 (96 bytes).
	bnMulIn := make([]byte, 96)
	bnMulIn[31] = 1
	bnMulIn[63] = 2
	bnMulIn[95] = 2

	// 4. 0x08 BN254 Pairing: e(G1, G2) * e(-G1, G2) == 1 (384 bytes).
	g1 := new(bn256.G1).ScalarBaseMult(big.NewInt(1))
	negG1 := new(bn256.G1).Neg(g1)
	g2 := new(bn256.G2).ScalarBaseMult(big.NewInt(1))
	bnPairIn := make([]byte, 0, 384)
	bnPairIn = append(bnPairIn, g1.Marshal()...)
	bnPairIn = append(bnPairIn, g2.Marshal()...)
	bnPairIn = append(bnPairIn, negG1.Marshal()...)
	bnPairIn = append(bnPairIn, g2.Marshal()...)

	// 5. 0x0a KZG Point Evaluation: valid zero-polynomial proof at point 0 (192 bytes).
	blob := new(kzg4844.Blob)
	commitment, err := kzg4844.BlobToCommitment(blob)
	if err != nil {
		return nil, errors.Wrap(err, "kzg BlobToCommitment")
	}
	var point kzg4844.Point
	proof, claim, err := kzg4844.ComputeProof(blob, point)
	if err != nil {
		return nil, errors.Wrap(err, "kzg ComputeProof")
	}
	versionedHash := kzg4844.CalcBlobHashV1(sha256.New(), &commitment)
	kzgIn := make([]byte, 0, 192)
	kzgIn = append(kzgIn, versionedHash[:]...)
	kzgIn = append(kzgIn, point[:]...)
	kzgIn = append(kzgIn, claim[:]...)
	kzgIn = append(kzgIn, commitment[:]...)
	kzgIn = append(kzgIn, proof[:]...)

	// 6. 0x0b BLS12-381 G1Add: G1 + G1 (256 bytes per EIP-2537).
	_, _, blsG1, _ := bls12381.Generators()
	encG1 := make([]byte, 128)
	fp.BigEndian.PutElement((*[fp.Bytes]byte)(encG1[16:64]), blsG1.X)
	fp.BigEndian.PutElement((*[fp.Bytes]byte)(encG1[80:128]), blsG1.Y)
	blsAddIn := append(append([]byte(nil), encG1...), encG1...)

	return []sunsetProbeVector{
		{name: "sha256_0x02", addr: common.BytesToAddress([]byte{0x02}), input: shaIn, wantStatus: true},
		{name: "bn254_add_0x06", addr: common.BytesToAddress([]byte{0x06}), input: bnAddIn, wantStatus: false},
		{name: "bn254_mul_0x07", addr: common.BytesToAddress([]byte{0x07}), input: bnMulIn, wantStatus: false},
		{name: "bn254_pairing_0x08", addr: common.BytesToAddress([]byte{0x08}), input: bnPairIn, wantStatus: false},
		{name: "kzg_eval_0x0a", addr: common.BytesToAddress([]byte{0x0a}), input: kzgIn, wantStatus: false},
		{name: "bls12381_g1add_0x0b", addr: common.BytesToAddress([]byte{0x0b}), input: blsAddIn, wantStatus: false},
	}, nil
}

func verifySunsetPrecompilesLive(ctx context.Context, rpc *RPCClient, senderKeyHex string, timeout time.Duration) error {
	probeAddr, _, err := rpc.DeployContract(ctx, senderKeyHex, nil, BuildSunsetProbeInitCode(), 1_000_000, timeout)
	if err != nil {
		return errors.Wrap(err, "deploy sunset probe contract")
	}
	vectors, err := buildSunsetProbeVectors()
	if err != nil {
		return err
	}

	for _, vec := range vectors {
		// 1. Direct Web3 eth_call to precompile address.
		directOut, directErr := rpc.Call(ctx, common.Address{}, vec.addr, vec.input, 500_000)
		if vec.wantStatus {
			if directErr != nil {
				return errors.Wrapf(directErr, "direct eth_call control %s", vec.name)
			}
			wantSHA := sha256.Sum256(vec.input)
			if !bytes.Equal(directOut, wantSHA[:]) {
				return errors.Errorf("direct eth_call %s returned %x, want %x", vec.name, directOut, wantSHA)
			}
		} else if directErr == nil && len(directOut) > 0 {
			return errors.Errorf("direct eth_call %s unexpectedly returned %d bytes", vec.name, len(directOut))
		}

		// 2. Contract-to-precompile STATICCALL (mode 0x00) checking status, return len, and 200k burned gas.
		directProbeRaw, err := rpc.Call(ctx, common.Address{}, probeAddr, buildSunsetProbeCalldata(sunsetProbeModeStaticCall, vec), 1_000_000)
		if err != nil {
			return errors.Wrapf(err, "probe STATICCALL %s", vec.name)
		}
		directProbeRes, err := decodeSunsetProbeOutput(directProbeRaw)
		if err != nil {
			return errors.Wrapf(err, "decode probe STATICCALL %s", vec.name)
		}
		if err := assertSunsetProbeResult("probe STATICCALL "+vec.name, vec, directProbeRes); err != nil {
			return err
		}

		// 3. Nested contract-to-contract-to-precompile STATICCALL (mode 0x01).
		nestedProbeRaw, err := rpc.Call(ctx, common.Address{}, probeAddr, buildSunsetProbeCalldata(sunsetProbeModeNestedCall, vec), 1_000_000)
		if err != nil {
			return errors.Wrapf(err, "nested probe STATICCALL %s", vec.name)
		}
		nestedProbeRes, err := decodeSunsetProbeOutput(nestedProbeRaw)
		if err != nil {
			return errors.Wrapf(err, "decode nested probe STATICCALL %s", vec.name)
		}
		if err := assertSunsetProbeResult("nested probe STATICCALL "+vec.name, vec, nestedProbeRes); err != nil {
			return err
		}
	}

	// 4. Batched live on-chain CALL + LOG1 transactions for every vector (verifies state-changing tx path).
	type submittedProbeTx struct {
		vec    sunsetProbeVector
		txHash common.Hash
	}
	probeTxs := make([]submittedProbeTx, 0, len(vectors))
	for _, vec := range vectors {
		h, err := rpc.SendTx(ctx, senderKeyHex, probeAddr, nil, buildSunsetProbeCalldata(sunsetProbeModeCallAndLog, vec), 450_000)
		if err != nil {
			return errors.Wrapf(err, "submit on-chain probe tx %s", vec.name)
		}
		probeTxs = append(probeTxs, submittedProbeTx{vec: vec, txHash: h})
	}
	for _, pt := range probeTxs {
		rcpt, err := rpc.WaitReceipt(ctx, pt.txHash, timeout*2)
		if err != nil {
			return errors.Wrapf(err, "on-chain probe tx %s", pt.vec.name)
		}
		wantTopic := common.BytesToHash(pt.vec.addr.Bytes())
		matched := false
		for _, lg := range rcpt.Logs {
			if len(lg.Topics) == 1 && strings.EqualFold(lg.Topics[0], wantTopic.Hex()) {
				logData, derr := hex.DecodeString(strings.TrimPrefix(strings.TrimPrefix(lg.Data, "0x"), "0X"))
				if derr != nil {
					return errors.Wrapf(derr, "decode probe log data %s", pt.vec.name)
				}
				loggedRes, derr := decodeSunsetProbeOutput(logData)
				if derr != nil {
					return errors.Wrapf(derr, "parse probe log payload %s", pt.vec.name)
				}
				if err := assertSunsetProbeResult("on-chain probe tx "+pt.vec.name, pt.vec, loggedRes); err != nil {
					return err
				}
				matched = true
				break
			}
		}
		if !matched {
			return errors.Errorf("on-chain probe tx %s missing LOG1 verification event", pt.vec.name)
		}
	}

	// 5. On-chain assert-revert tx calling 0x0a KZG via probeAddr (mode 0x03): must mine as ErrExecutionReverted.
	var kzgVec sunsetProbeVector
	for _, v := range vectors {
		if v.addr == common.BytesToAddress([]byte{0x0a}) {
			kzgVec = v
			break
		}
	}
	revertTxHash, err := rpc.SendTx(ctx, senderKeyHex, probeAddr, nil, buildSunsetProbeCalldata(sunsetProbeModeCallOrRevert, kzgVec), 450_000)
	if err != nil {
		return errors.Wrap(err, "submit on-chain 0x0a assert-revert probe")
	}
	revertRcpt, rerr := rpc.WaitReceipt(ctx, revertTxHash, timeout*2)
	if revertRcpt == nil || revertRcpt.BlockNumber == "" {
		return errors.Wrap(rerr, "wait for 0x0a assert-revert receipt")
	}
	revertStatus, serr := parseHexUint64(revertRcpt.Status)
	if serr != nil || revertStatus != uint64(iotextypes.ReceiptStatus_ErrExecutionReverted) {
		return errors.Errorf("expected ErrExecutionReverted (%d) for 0x0a revert probe, got status %q", iotextypes.ReceiptStatus_ErrExecutionReverted, revertRcpt.Status)
	}

	// 6. EIP-4844 type-3 BlobTx ingress must be explicitly rejected as disabled on BunkerNet.
	priv, err := crypto.HexToECDSA(strings.TrimPrefix(strings.TrimSpace(senderKeyHex), "0x"))
	if err != nil {
		return errors.Wrap(err, "parse sender key for BlobTx check")
	}
	senderAddr := crypto.PubkeyToAddress(priv.PublicKey)
	nonce, err := rpc.PendingNonce(ctx, senderAddr)
	if err != nil {
		return errors.Wrap(err, "pending nonce for BlobTx check")
	}
	gp, err := rpc.GasPrice(ctx)
	if err != nil {
		return errors.Wrap(err, "gasPrice for BlobTx check")
	}
	var blob kzg4844.Blob
	blob[0] = 0x42
	blobCommit, err := kzg4844.BlobToCommitment(&blob)
	if err != nil {
		return errors.Wrap(err, "kzg BlobToCommitment for BlobTx")
	}
	blobProof, err := kzg4844.ComputeBlobProof(&blob, blobCommit)
	if err != nil {
		return errors.Wrap(err, "kzg ComputeBlobProof for BlobTx")
	}
	sidecar := &types.BlobTxSidecar{
		Blobs:       []kzg4844.Blob{blob},
		Commitments: []kzg4844.Commitment{blobCommit},
		Proofs:      []kzg4844.Proof{blobProof},
	}
	rawBlobTx := types.NewTx(&types.BlobTx{
		ChainID:    uint256.MustFromBig(new(big.Int).SetUint64(rpc.ChainIDN)),
		Nonce:      nonce,
		Value:      new(uint256.Int),
		Gas:        50_000,
		GasTipCap:  uint256.MustFromBig(gp),
		GasFeeCap:  uint256.MustFromBig(new(big.Int).Mul(gp, big.NewInt(2))),
		To:         senderAddr,
		BlobFeeCap: uint256.MustFromBig(gp),
		BlobHashes: sidecar.BlobHashes(),
		Sidecar:    sidecar,
	})
	signedBlobTx, err := types.SignTx(rawBlobTx, types.LatestSignerForChainID(new(big.Int).SetUint64(rpc.ChainIDN)), priv)
	if err != nil {
		return errors.Wrap(err, "sign BlobTx")
	}
	if _, berr := rpc.SendSignedTxRaw(ctx, signedBlobTx); berr == nil {
		return errors.New("EIP-4844 BlobTx unexpectedly accepted over live Web3 RPC")
	} else if !strings.Contains(strings.ToLower(berr.Error()), "blob transaction is disabled") {
		return errors.Errorf("BlobTx failed with unexpected reason (expected 'blob transaction is disabled'): %v", berr)
	}
	return nil
}

func verifyPluggableCipherAccountsLive(
	ctx context.Context,
	rpc *RPCClient,
	sponsorKeyHex string,
	relayerKeyHex string,
	modules []ModuleSpec,
	timeout time.Duration,
) error {
	// 1. Resolve or register WOTS-w16 ABC verifier template on 0x670001.
	abcSchemeID, foundABC := findSchemeByCodeHash(ctx, rpc, bunkernet.Signature, account.ABCTemplateCodeHash)
	if !foundABC {
		abcCode := account.ABCTemplateBytecode()
		abcSum := sha256.Sum256(abcCode)
		regABCCall, err := bunkernet.PackRegistryCall(
			"registerArenaScheme",
			uint8(bunkernet.Signature),
			abcCode,
			uint32(account.ABCPubKeySize),
			uint32(account.ABCPubKeySize),
			uint32(account.ABCSigSize),
			uint64(rv64im.MaxVerifyGasMainnet),
			fmt.Sprintf("sha256:%x name=abc_wots", abcSum),
		)
		if err != nil {
			return err
		}
		regRcpt, err := rpc.SendAndWait(ctx, sponsorKeyHex, bunkernet.AddrCipherRegistry, nil, regABCCall, 20_000_000, timeout*2)
		if err != nil {
			return errors.Wrap(err, "register abc_wots for smart account test")
		}
		abcSchemeID, err = parseSchemeRegisteredID(regRcpt)
		if err != nil {
			return errors.Wrap(err, "parse abc_wots schemeId")
		}
	}

	// 2. Deploy CipherAccountFactory.
	factoryAddr, err := deployAndVerifyCipherFactory(ctx, rpc, sponsorKeyHex, timeout*2)
	if err != nil {
		return errors.Wrap(err, "deploy CipherAccountFactory")
	}

	// 3. Create, fund, and drive an abc_wots PluggableCipherAccount via relayer (executeWithCipher IOTX transfer).
	abcSecret := []byte("BunkerNet-SmokeTest-ABC-SmartAccount-Secret-v1")
	abcPK := account.ABCPublicKey(abcSecret)
	abcSalt := crypto.Keccak256Hash([]byte("bunkernet-smoketest-abc-v1"))

	compCall, err := account.PackFactoryComputeAddress(abcSchemeID, abcPK, 0, [32]byte{}, abcSalt)
	if err != nil {
		return err
	}
	compRaw, err := rpc.Call(ctx, common.Address{}, factoryAddr, compCall, 500_000)
	if err != nil {
		return errors.Wrap(err, "computeAddress eth_call")
	}
	onChainPredicted, err := account.UnpackFactoryAddress("computeAddress", compRaw)
	if err != nil {
		return err
	}
	localPredicted, err := account.ComputeCreate2Address(factoryAddr, abcSchemeID, abcPK, 0, [32]byte{}, abcSalt)
	if err != nil {
		return err
	}
	if onChainPredicted != localPredicted {
		return errors.Errorf("CREATE2 mismatch: onchain=%s local=%s", onChainPredicted.Hex(), localPredicted.Hex())
	}

	createABCCall, err := account.PackFactoryCreateAccount(abcSchemeID, abcPK, 0, [32]byte{}, abcSalt)
	if err != nil {
		return err
	}
	abcFunding := unit.ConvertIotxToRau(25)
	if _, err := rpc.SendAndWait(ctx, sponsorKeyHex, factoryAddr, abcFunding, createABCCall, 5_000_000, timeout*2); err != nil {
		return errors.Wrap(err, "createAccount abc_wots")
	}
	abcCodeDeployed, err := rpc.CodeAt(ctx, onChainPredicted)
	if err != nil {
		return err
	}
	if len(abcCodeDeployed) != 45 {
		return errors.Errorf("expected 45-byte EIP-1167 proxy, got %d", len(abcCodeDeployed))
	}

	recipient := common.HexToAddress("0x000000000000000000000000000000000000bEEF")
	recBalBefore, err := rpc.Balance(ctx, recipient)
	if err != nil {
		return err
	}
	transferAmt := unit.ConvertIotxToRau(5)
	intentDigest, err := account.IntentDigest(rpc.ChainIDN, onChainPredicted, recipient, transferAmt, nil, 0, 0)
	if err != nil {
		return err
	}
	onChainDigestCall, err := account.PackGetIntentDigest(recipient, transferAmt, nil, 0, 0)
	if err != nil {
		return err
	}
	onChainDigestRaw, err := rpc.Call(ctx, common.Address{}, onChainPredicted, onChainDigestCall, 500_000)
	if err != nil {
		return errors.Wrap(err, "getIntentDigest")
	}
	onChainDigest, err := account.UnpackBytes32Output("getIntentDigest", onChainDigestRaw)
	if err != nil {
		return err
	}
	if onChainDigest != intentDigest {
		return errors.Errorf("intentDigest mismatch: got %x want %x", onChainDigest, intentDigest)
	}

	abcSig := account.ABCSign(abcSecret, intentDigest)
	execABCCall, err := account.PackExecuteWithCipher(recipient, transferAmt, nil, 0, abcSig)
	if err != nil {
		return err
	}
	// Submit via separate relayer key (relayer has no ownership authority over smart account).
	if _, err := rpc.SendAndWait(ctx, relayerKeyHex, onChainPredicted, nil, execABCCall, 10_000_000, timeout*2); err != nil {
		return errors.Wrap(err, "executeWithCipher abc_wots via relayer")
	}
	recBalAfter, err := rpc.Balance(ctx, recipient)
	if err != nil {
		return err
	}
	if delta := new(big.Int).Sub(recBalAfter, recBalBefore); delta.Cmp(transferAmt) != 0 {
		return errors.Errorf("abc_wots smart account transfer delta=%s, want %s", delta, transferAmt)
	}
	acctBalAfter, err := rpc.Balance(ctx, onChainPredicted)
	if err != nil {
		return err
	}
	if wantBal := new(big.Int).Sub(abcFunding, transferAmt); acctBalAfter.Cmp(wantBal) != 0 {
		return errors.Errorf("abc_wots smart account remaining balance=%s, want %s", acctBalAfter, wantBal)
	}
	nonceCall, err := account.PackAccountView("nonce")
	if err != nil {
		return err
	}
	nonceRaw, err := rpc.Call(ctx, common.Address{}, onChainPredicted, nonceCall, 200_000)
	if err != nil {
		return err
	}
	nonceVal, err := account.UnpackUint64Output("nonce", nonceRaw)
	if err != nil {
		return err
	}
	if nonceVal != 1 {
		return errors.Errorf("abc_wots smart account nonce=%d, want 1", nonceVal)
	}

	// 4. Resolve or register ml_dsa_44 (if present), create a many-time PluggableCipherAccount,
	// call a live EVM contract (mutating state & balance), and run a second tx (nonce 1 -> 2).
	if mldsaMod, ok := findModule(modules, string(arsenal.CipherMLDSA44)); ok {
		mldsaDesc, err := arsenal.GetCipher(arsenal.CipherMLDSA44)
		if err != nil {
			return err
		}
		mlSchemeID, foundML := findSchemeByCodeHash(ctx, rpc, mldsaMod.Kind, mldsaMod.CodeHash)
		if !foundML {
			regMLCall, err := bunkernet.PackRegistryCall(
				"registerArenaScheme",
				uint8(mldsaMod.Kind),
				mldsaMod.Code,
				mldsaMod.PubKeyMinBytes,
				mldsaMod.PubKeyMaxBytes,
				mldsaMod.SigMaxBytes,
				mldsaMod.MaxVerifyGas,
				mldsaMod.MetadataURI,
			)
			if err != nil {
				return err
			}
			regMLRcpt, err := rpc.SendAndWait(ctx, sponsorKeyHex, bunkernet.AddrCipherRegistry, nil, regMLCall, 20_000_000, timeout*2)
			if err != nil {
				return errors.Wrap(err, "register ml_dsa_44 for smart account test")
			}
			mlSchemeID, err = parseSchemeRegisteredID(regMLRcpt)
			if err != nil {
				return err
			}
		}

		targetAddr, _, err := rpc.DeployContract(ctx, sponsorKeyHex, nil, BuildStateTargetInitCode(), 1_000_000, timeout)
		if err != nil {
			return errors.Wrap(err, "deploy StateTarget contract")
		}

		mlSeed := []byte("BunkerNet-SmokeTest-MLDSA44-SmartAccount-v1")
		mlPK, err := mldsaDesc.PublicKey(mlSeed)
		if err != nil {
			return err
		}
		mlSalt := crypto.Keccak256Hash([]byte("bunkernet-smoketest-mldsa-v1"))
		mlAcct, err := account.ComputeCreate2Address(factoryAddr, mlSchemeID, mlPK, 0, [32]byte{}, mlSalt)
		if err != nil {
			return err
		}
		createMLCall, err := account.PackFactoryCreateAccount(mlSchemeID, mlPK, 0, [32]byte{}, mlSalt)
		if err != nil {
			return err
		}
		if _, err := rpc.SendAndWait(ctx, sponsorKeyHex, factoryAddr, unit.ConvertIotxToRau(15), createMLCall, 5_000_000, timeout*2); err != nil {
			return errors.Wrap(err, "createAccount ml_dsa_44")
		}

		// Tx #1 (nonce 0): call StateTarget with 3 IOTX + 32-byte sentinel.
		sentinel := crypto.Keccak256Hash([]byte("BunkerNet-PQ-SmartAccount-ContractCall-v1"))
		callVal := unit.ConvertIotxToRau(3)
		d0, err := account.IntentDigest(rpc.ChainIDN, mlAcct, targetAddr, callVal, sentinel[:], 0, 0)
		if err != nil {
			return err
		}
		_, sig0, err := mldsaDesc.Sign(mlSeed, d0)
		if err != nil {
			return err
		}
		exec0, err := account.PackExecuteWithCipher(targetAddr, callVal, sentinel[:], 0, sig0)
		if err != nil {
			return err
		}
		if _, err := rpc.SendAndWait(ctx, relayerKeyHex, mlAcct, nil, exec0, 15_000_000, timeout*2); err != nil {
			return errors.Wrap(err, "executeWithCipher ml_dsa_44 contract call")
		}
		targetBal, err := rpc.Balance(ctx, targetAddr)
		if err != nil {
			return err
		}
		if targetBal.Cmp(callVal) != 0 {
			return errors.Errorf("StateTarget balance=%s, want %s", targetBal, callVal)
		}
		storedOut, err := rpc.Call(ctx, common.Address{}, targetAddr, nil, 200_000)
		if err != nil {
			return err
		}
		if !bytes.Equal(storedOut, sentinel[:]) {
			return errors.Errorf("StateTarget slot0=%x, want %x", storedOut, sentinel[:])
		}

		// Tx #2 (nonce 1): second transfer from same ml_dsa_44 account proving multi-tx nonce advancement.
		amt1 := unit.ConvertIotxToRau(2)
		d1, err := account.IntentDigest(rpc.ChainIDN, mlAcct, recipient, amt1, nil, 1, 0)
		if err != nil {
			return err
		}
		_, sig1, err := mldsaDesc.Sign(mlSeed, d1)
		if err != nil {
			return err
		}
		exec1, err := account.PackExecuteWithCipher(recipient, amt1, nil, 0, sig1)
		if err != nil {
			return err
		}
		if _, err := rpc.SendAndWait(ctx, relayerKeyHex, mlAcct, nil, exec1, 15_000_000, timeout*2); err != nil {
			return errors.Wrap(err, "executeWithCipher ml_dsa_44 second tx")
		}
		mlNonceRaw, err := rpc.Call(ctx, common.Address{}, mlAcct, nonceCall, 200_000)
		if err != nil {
			return err
		}
		mlNonce, err := account.UnpackUint64Output("nonce", mlNonceRaw)
		if err != nil {
			return err
		}
		if mlNonce != 2 {
			return errors.Errorf("ml_dsa_44 smart account nonce=%d, want 2", mlNonce)
		}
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

func findSchemeByCodeHash(ctx context.Context, rpc *RPCClient, kind bunkernet.SchemeKind, codeHash common.Hash) (uint16, bool) {
	for id := uint32(0x8000); id <= 0xffff; id++ {
		rec, err := fetchScheme(ctx, rpc, uint16(id))
		if err != nil {
			return 0, false
		}
		if rec.Kind == uint8(kind) && rec.CodeHash == codeHash && rec.Tier != uint8(bunkernet.Tier3Quarantined) {
			return rec.SchemeId, true
		}
	}
	return 0, false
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
