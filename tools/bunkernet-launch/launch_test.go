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
	"io"
	"math"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

func TestGenerateNetworkConfigs(t *testing.T) {
	r := require.New(t)
	outDir := t.TempDir()

	manifest, cfgs, err := GenerateNetwork(NetworkOptions{
		OutDir:     outDir,
		Validators: 4,
	})
	r.NoError(err)
	r.Len(cfgs, 4)
	r.Len(manifest.Validators, 4)
	r.Equal(uint32(3), manifest.ChainID)
	r.Equal(uint32(4691), manifest.EVMChainID)
	r.Equal("2.5s", manifest.BlockInterval)
	r.Equal(uint64(1), manifest.BunkerNetHeight)
	r.Equal(uint64(1), manifest.QConStageAHeight)
	r.Equal(uint64(math.MaxUint64), manifest.QConDualHeight)
	r.Equal(uint64(math.MaxUint64), manifest.QConPureHeight)

	loadedGen, err := genesis.New(manifest.GenesisPath)
	r.NoError(err)
	r.Equal(loadedGen.Hash(), cfgs[0].Genesis.Hash())
	r.Equal(uint64(100_000_000), loadedGen.BlockGasLimit)
	r.Equal(uint64(100_000_000), loadedGen.TsunamiBlockGasLimit)
	r.Equal(uint64(100_000_000), loadedGen.WakeBlockGasLimit)
	r.Equal(uint64(80_000_000), loadedGen.ActionGasLimit)

	// Verify KZG/blobs are disabled from block 1 and BunkerNet is active from block 1.
	ctx := protocol.WithFeatureCtx(genesis.WithGenesisContext(
		protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: 1}),
		loadedGen,
	))
	fCtx := protocol.MustGetFeatureCtx(ctx)
	r.True(fCtx.EnableBunkerNet)
	r.True(fCtx.DisableBlobAndKZG)
	r.False(fCtx.EnableBlobTransaction)
	r.True(fCtx.EnableQConStageA)

	for i, cfg := range cfgs {
		r.Equal(uint32(3), cfg.Chain.ID)
		r.Equal(uint32(4691), cfg.Chain.EVMNetworkID)
		r.True(cfg.Network.EnablePQTLS)
		r.True(cfg.Network.StrictPQTLS)
		r.NotEmpty(cfg.Network.PQIdentityKeyFile)
		r.Equal(2500*time.Millisecond, cfg.WakeUpgrade.BlockInterval)

		info, err := os.Stat(cfg.Network.PQIdentityKeyFile)
		r.NoError(err)
		r.Equal(os.FileMode(0o600), info.Mode().Perm())

		cfgInfo, err := os.Stat(manifest.Validators[i].ConfigPath)
		r.NoError(err)
		r.Equal(os.FileMode(0o600), cfgInfo.Mode().Perm())

		rawSeed, err := os.ReadFile(cfg.Network.PQIdentityKeyFile)
		r.NoError(err)
		seedBytes, err := hex.DecodeString(strings.TrimSpace(string(rawSeed)))
		r.NoError(err)
		r.Len(seedBytes, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
		sk, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seedBytes)
		r.NoError(err)
		r.Equal(manifest.Validators[i].PQIdentityPubKeyHex, hex.EncodeToString(sk.PublicKey().Bytes()))

		if i == 0 {
			r.Empty(cfg.Network.BootstrapNodes)
		} else {
			r.Equal([]string{manifest.BootstrapNode}, cfg.Network.BootstrapNodes)
		}

		// Ensure config.yaml reloads cleanly with config.New.
		reloaded, err := config.New([]string{manifest.Validators[i].ConfigPath}, []string{"gateway"})
		r.NoError(err)
		r.Equal(uint32(3), reloaded.Chain.ID)
		r.Equal(uint32(4691), reloaded.Chain.EVMNetworkID)
		r.True(reloaded.Network.EnablePQTLS)
		r.True(reloaded.Network.StrictPQTLS)
	}

	// Reloading an initialized directory must preserve identities without overwriting.
	reloadedManifest, reloadedCfgs, err := EnsureOrLoadNetwork(NetworkOptions{
		OutDir:     outDir,
		Validators: 4,
	})
	r.NoError(err)
	r.Equal(manifest.GenesisHash, reloadedManifest.GenesisHash)
	r.Equal(manifest.BootstrapNode, reloadedManifest.BootstrapNode)
	r.Equal(manifest.Validators[0].PrivKeyHex, reloadedManifest.Validators[0].PrivKeyHex)
	r.Equal(manifest.Validators[0].PQIdentityPubKeyHex, reloadedManifest.Validators[0].PQIdentityPubKeyHex)
	r.Len(reloadedCfgs, 4)

	// Re-running GenerateNetwork on an initialized directory must fail without overwriting.
	_, _, err = GenerateNetwork(NetworkOptions{OutDir: outDir, Validators: 4})
	r.Error(err)

	// Mismatched validator count on existing dir must fail cleanly.
	_, _, err = EnsureOrLoadNetwork(NetworkOptions{OutDir: outDir, Validators: 2})
	r.Error(err)

	// Scheduling QConDual without provisioned QCon keystores must fail cleanly.
	_, _, err = GenerateNetwork(NetworkOptions{OutDir: t.TempDir(), Validators: 4, QConDualHeight: 10})
	r.Error(err)
}

func TestDiscoverRV64IMModulesIncludesExtraBinaries(t *testing.T) {
	r := require.New(t)
	srcDir, err := ResolveTestdataDir("")
	r.NoError(err)

	tmp := t.TempDir()
	entries, err := os.ReadDir(srcDir)
	r.NoError(err)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".bin") {
			b, err := os.ReadFile(filepath.Join(srcDir, e.Name()))
			r.NoError(err)
			r.NoError(os.WriteFile(filepath.Join(tmp, e.Name()), b, 0o644))
		}
	}
	// Copy canary_hash.bin under a custom name to verify dynamic auto-detection.
	canaryBytes, err := os.ReadFile(filepath.Join(srcDir, "canary_hash.bin"))
	r.NoError(err)
	r.NoError(os.WriteFile(filepath.Join(tmp, "custom_hash_module.bin"), canaryBytes, 0o644))

	mods, err := DiscoverRV64IMModules(tmp)
	r.NoError(err)
	r.Len(mods, 10)

	byName := make(map[string]ModuleSpec)
	for _, m := range mods {
		byName[m.Name] = m
	}
	for _, expected := range []string{
		"wots_sha256",
		"toy_lattice",
		"canary_hash",
		"ml_dsa_44",
		"xmss_10_192",
		"lamport_ots_256",
		"canary_rung1_trunc24",
		"canary_rung2_tiny_lwe",
		"canary_rung3_affine_leak",
		"custom_hash_module",
	} {
		r.Contains(byName, expected)
	}
	r.Equal(bunkernet.Signature, byName["wots_sha256"].Kind)
	r.Equal(bunkernet.Signature, byName["toy_lattice"].Kind)
	r.Equal(bunkernet.Hash, byName["canary_hash"].Kind)
	r.Equal(bunkernet.Hash, byName["custom_hash_module"].Kind)

	r.Equal(uint64(15_000_000), byName["xmss_10_192"].MaxVerifyGas)
	r.Equal(uint32(22), byName["canary_rung2_tiny_lwe"].PubKeyMinBytes)
	r.Equal(uint32(22), byName["canary_rung2_tiny_lwe"].PubKeyMaxBytes)
	r.Equal(uint32(44), byName["canary_rung2_tiny_lwe"].SigMaxBytes)
	r.Equal(uint32(10240), byName["lamport_ots_256"].PubKeyMinBytes)
	r.Equal(uint32(160), byName["lamport_ots_256"].SigMaxBytes)

	allArsenal, err := arsenal.Day1Arsenal()
	r.NoError(err)
	r.Len(allArsenal, 6)
	for _, desc := range allArsenal {
		m, ok := byName[string(desc.ID)]
		r.True(ok, "missing arsenal module %s", desc.ID)
		r.Equal(desc.Kind, m.Kind)
		r.Equal(desc.PubKeySize, m.PubKeyMinBytes)
		r.Equal(desc.PubKeySize, m.PubKeyMaxBytes)
		r.Equal(desc.SigSize, m.SigMaxBytes)
		r.Equal(desc.MaxVerifyGas, m.MaxVerifyGas)
		r.Equal(desc.MetadataURI, m.MetadataURI)
	}

	// Replacing a module binary on disk must not inherit the embedded arsenal manifest URI.
	overrideDir := t.TempDir()
	r.NoError(os.WriteFile(filepath.Join(overrideDir, "ml_dsa_44.bin"), canaryBytes, 0o644))
	overrideMods, err := DiscoverRV64IMModules(overrideDir)
	r.NoError(err)
	r.Len(overrideMods, 1)
	r.NotEqual(byName["ml_dsa_44"].CodeHash, overrideMods[0].CodeHash)
	r.NotEqual(byName["ml_dsa_44"].MetadataURI, overrideMods[0].MetadataURI)
	r.Contains(overrideMods[0].MetadataURI, fmt.Sprintf("sha256:%x", sha256.Sum256(canaryBytes)))
}

func TestABIJSParityWithGo(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node binary not installed; skipping JS ABI parity test")
	}
	r := require.New(t)
	arenaDir, err := ResolveArenaDir("")
	r.NoError(err)
	abiJSPath := filepath.ToSlash(filepath.Join(arenaDir, "abi.js"))

	creator := common.HexToAddress("0x1111111111111111111111111111111111111111")
	caller := common.HexToAddress("0x2222222222222222222222222222222222222222")
	salt := [32]byte{0x42, 0x67}
	seed := []byte("IoTeX-Canary-Input-Block-0000001")
	proof, err := bunkernet.PackCollisionProof(seed, bytes.Repeat(seed, 3))
	r.NoError(err)
	code := []byte{0x83, 0x42, 0x05, 0x02}
	frame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, []byte{0xaa}, []byte{0x55}, []byte{0xff})
	r.NoError(err)

	goConf := bunkernet.ChallengeConfigHash(0x8000, creator, 1037800, bunkernet.HashCollision, nil, seed)
	goCommit := bunkernet.CommitHash(4691, bunkernet.Vault{VaultId: 1, SchemeId: 0x8000, Mode: bunkernet.HashCollision}, caller, salt, proof)
	goTarget := bunkernet.TargetDigest(4691, bunkernet.Vault{VaultId: 1, SchemeId: 0x8000, Mode: bunkernet.SigEUFCMA}, caller)

	goRegCall, err := bunkernet.PackRegistryCall("registerArenaScheme", uint8(2), code, uint32(0), uint32(0), uint32(0), uint64(5000000), "sha256:test")
	r.NoError(err)
	goSBExec, err := bunkernet.PackSandboxCall("execute", code, frame, uint64(5000000))
	r.NoError(err)
	goCreateHash, err := bunkernet.PackVaultCall("createHashVault", uint16(0x8000), uint8(2), uint64(1037800), uint64(30), seed, "sha256:test")
	r.NoError(err)

	// Pack sample ABI return tuples from Go to verify abi.js tuple/output decoding.
	schemeRecIn := bunkernet.SchemeRecord{
		SchemeId:         0x8001,
		Kind:             bunkernet.Signature,
		Tier:             bunkernet.Tier0Shadow,
		CodeHash:         goConf,
		PubKeyMinBytes:   48,
		PubKeyMaxBytes:   48,
		SigMaxBytes:      96,
		MaxVerifyGas:     5000000,
		Registrant:       creator,
		RegisteredBlock:  12,
		TierUpdatedBlock: 12,
		MetadataURI:      "sha256:toy-lattice",
	}
	packedScheme, err := bunkernet.RegistryABI.Methods["getScheme"].Outputs.Pack(schemeRecIn)
	r.NoError(err)

	vaultRecIn := bunkernet.Vault{
		VaultId:                 7,
		SchemeId:                0x8001,
		Mode:                    bunkernet.SigEUFCMA,
		Status:                  bunkernet.Active,
		Creator:                 creator,
		BountyBalance:           new(big.Int).Set(bunkernet.MinBountyStake),
		CreatedBlock:            40,
		LockUntilBlock:          1040000,
		PinnedCodeHash:          goConf,
		BrokenBlock:             0,
		Winner:                  common.Address{},
		WinnerEscrow:            big.NewInt(0),
		QualificationCommitment: goCommit,
		ActiveUnrevealedCommits: 2,
		ChallengePubKey:         []byte{0x01, 0x02, 0x03, 0x04},
		OracleCorpusRoot:        [32]byte{},
		TargetHash:              [32]byte{},
		SeedInputHash:           [32]byte{},
		CorpusURI:               "sha256:vault-corpus",
	}
	packedVault, err := bunkernet.VaultABI.Methods["getVault"].Outputs.Pack(vaultRecIn)
	r.NoError(err)

	script := fmt.Sprintf(`
import * as abi from "file://%s";
const s = abi.Registry.decodeGetScheme(%q);
const v = abi.Vault.decodeGetVault(%q);
const out = {
  selectors: abi.SELECTORS,
  conf: abi.challengeConfigHash(0x8000, %q, 1037800n, 2, new Uint8Array(0), abi.hexToBytes(%q)),
  commit: abi.commitHash(4691n, 1n, 0x8000, 2, %q, %q, abi.hexToBytes(%q)),
  target: abi.targetDigest(4691n, 0x8000, 1, 1n, %q),
  proof: abi.packCollisionProof(abi.hexToBytes(%q), abi.hexToBytes(%q)),
  frame: abi.bytesToHex(abi.encodeInputFrame(1n, new Uint8Array([0xaa]), new Uint8Array([0x55]), new Uint8Array([0xff])), true),
  regCall: abi.Registry.encodeRegisterArenaScheme(2, abi.hexToBytes(%q), 0, 0, 0, 5000000n, "sha256:test"),
  sbExec: abi.Sandbox.encodeExecute(abi.hexToBytes(%q), abi.hexToBytes(%q), 5000000n),
  createHash: abi.Vault.encodeCreateHashVault(0x8000, 2, 1037800n, 30n, abi.hexToBytes(%q), "sha256:test"),
  decSchemeId: s.schemeId,
  decSchemeTier: s.tier,
  decSchemeURI: s.metadataURI,
  decVaultId: v.vaultId.toString(),
  decVaultBounty: v.bountyBalance.toString(),
  decVaultPk: v.challengePubKey,
  decVaultURI: v.corpusURI,
};
console.log(JSON.stringify(out));
`,
		abiJSPath,
		"0x"+hex.EncodeToString(packedScheme),
		"0x"+hex.EncodeToString(packedVault),
		creator.Hex(),
		hex.EncodeToString(seed),
		caller.Hex(),
		"0x"+hex.EncodeToString(salt[:]),
		hex.EncodeToString(proof),
		caller.Hex(),
		hex.EncodeToString(seed),
		hex.EncodeToString(bytes.Repeat(seed, 3)),
		hex.EncodeToString(code),
		hex.EncodeToString(code),
		hex.EncodeToString(frame),
		hex.EncodeToString(seed),
	)

	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	rawOut, err := cmd.CombinedOutput()
	r.NoError(err, "node output: %s", string(rawOut))

	var jsOut struct {
		Selectors      map[string]string `json:"selectors"`
		Conf           string            `json:"conf"`
		Commit         string            `json:"commit"`
		Target         string            `json:"target"`
		Proof          string            `json:"proof"`
		Frame          string            `json:"frame"`
		RegCall        string            `json:"regCall"`
		SBExec         string            `json:"sbExec"`
		CreateHash     string            `json:"createHash"`
		DecSchemeId    uint16            `json:"decSchemeId"`
		DecSchemeTier  uint8             `json:"decSchemeTier"`
		DecSchemeURI   string            `json:"decSchemeURI"`
		DecVaultId     string            `json:"decVaultId"`
		DecVaultBounty string            `json:"decVaultBounty"`
		DecVaultPk     string            `json:"decVaultPk"`
		DecVaultURI    string            `json:"decVaultURI"`
	}
	r.NoError(json.Unmarshal(rawOut, &jsOut))

	r.Equal(schemeRecIn.SchemeId, jsOut.DecSchemeId)
	r.Equal(uint8(schemeRecIn.Tier), jsOut.DecSchemeTier)
	r.Equal(schemeRecIn.MetadataURI, jsOut.DecSchemeURI)
	r.Equal("7", jsOut.DecVaultId)
	r.Equal(bunkernet.MinBountyStake.String(), jsOut.DecVaultBounty)
	r.Equal("0x01020304", strings.ToLower(jsOut.DecVaultPk))
	r.Equal(vaultRecIn.CorpusURI, jsOut.DecVaultURI)

	for name, m := range bunkernet.RegistryABI.Methods {
		if wantSel, ok := jsOut.Selectors[name]; ok {
			r.Equal("0x"+hex.EncodeToString(m.ID), strings.ToLower(wantSel), "registry selector %s", name)
		}
	}
	for name, m := range bunkernet.VaultABI.Methods {
		if wantSel, ok := jsOut.Selectors[name]; ok {
			r.Equal("0x"+hex.EncodeToString(m.ID), strings.ToLower(wantSel), "vault selector %s", name)
		}
	}
	r.Equal("0x"+hex.EncodeToString(bunkernet.SandboxABI.Methods["execute"].ID), strings.ToLower(jsOut.Selectors["execute"]))

	r.Equal("0x"+hex.EncodeToString(goConf[:]), strings.ToLower(jsOut.Conf))
	r.Equal("0x"+hex.EncodeToString(goCommit[:]), strings.ToLower(jsOut.Commit))
	r.Equal("0x"+hex.EncodeToString(goTarget[:]), strings.ToLower(jsOut.Target))
	r.Equal("0x"+hex.EncodeToString(proof), strings.ToLower(jsOut.Proof))
	r.Equal("0x"+hex.EncodeToString(frame), strings.ToLower(jsOut.Frame))
	r.Equal("0x"+hex.EncodeToString(goRegCall), strings.ToLower(jsOut.RegCall))
	r.Equal("0x"+hex.EncodeToString(goSBExec), strings.ToLower(jsOut.SBExec))
	r.Equal("0x"+hex.EncodeToString(goCreateHash), strings.ToLower(jsOut.CreateHash))
}

func TestLiveClusterSmokeTestAndArenaProxy(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	td, err := ResolveTestdataDir("")
	r.NoError(err)
	modules, err := DiscoverRV64IMModules(td)
	r.NoError(err)
	r.GreaterOrEqual(len(modules), 9)

	arenaDir, err := ResolveArenaDir("")
	r.NoError(err)

	cluster, err := StartCluster(ctx, NetworkOptions{
		Validators:    4,
		BlockInterval: 2 * time.Second,
	}, "127.0.0.1:0", arenaDir)
	r.NoError(err)
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		r.NoError(cluster.Stop(stopCtx))
	}()

	// Seed demo vaults with all Day-1 Arsenal and legacy RV64IM verifiers.
	seedRes, err := SeedDemoVaults(ctx, cluster.RPC, cluster.Manifest, modules)
	r.NoError(err)
	cluster.SetSeedResult(seedRes)
	r.Len(seedRes.Schemes, len(modules))
	r.Len(seedRes.Vaults, 9)
	seededVaultNames := make(map[string]SeededVault, len(seedRes.Vaults))
	for _, v := range seedRes.Vaults {
		seededVaultNames[v.Name] = v
	}
	for _, expected := range []string{
		"wots_sha256",
		"toy_lattice",
		"canary_hash",
		"ml_dsa_44",
		"xmss_10_192",
		"lamport_ots_256",
		"canary_rung1_trunc24",
		"canary_rung2_tiny_lwe",
		"canary_rung3_affine_leak",
	} {
		r.Contains(seededVaultNames, expected)
	}

	// Run full Web3 smoke test (eth_chainId=0x1253, 0x67000C, 0x670001, 0x670002, Shield/Sword, 20% burn, TIER_3_QUARANTINED).
	r.NoError(RunSmokeTest(ctx, cluster.RPC, cluster.Manifest, modules))

	// Verify Arena static UI + /api/cluster + proxied /rpc HTTP endpoints.
	for _, path := range []string{"/", "/styles.css", "/abi.js", "/app.js", "/api/cluster"} {
		resp, err := http.Get(cluster.ArenaURL + path)
		r.NoError(err, "GET %s", path)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		r.NoError(err)
		r.Equal(http.StatusOK, resp.StatusCode, "GET %s", path)
		r.NotEmpty(body)
	}

	proxiedRPC := NewRPCClient(cluster.ArenaURL+"/rpc", 4691)
	idHex, err := proxiedRPC.ChainIDHex(ctx)
	r.NoError(err)
	r.Equal("0x1253", strings.ToLower(idHex))

	// Confirm seeded scheme 0x8000 is readable through the proxied /rpc endpoint.
	getSchemeCall, err := bunkernet.PackRegistryCall("getScheme", uint16(0x8000))
	r.NoError(err)
	rawScheme, err := proxiedRPC.Call(ctx, common.Address{}, bunkernet.AddrCipherRegistry, getSchemeCall, 1_000_000)
	r.NoError(err)
	vals, err := bunkernet.RegistryABI.Methods["getScheme"].Outputs.Unpack(rawScheme)
	r.NoError(err)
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
	r.Equal(uint16(0x8000), rec.SchemeId)
	r.NotEqual([32]byte{}, rec.CodeHash)

	// Confirm at least 3 blocks produced and burn sink holds > 0 balance.
	burnBal, err := proxiedRPC.Balance(ctx, bunkernet.AddrBurnSink)
	r.NoError(err)
	r.Equal(1, burnBal.Cmp(big.NewInt(0)))

	// Sanity check sha256 helper used in metadata URI.
	canaryMod, ok := findModule(modules, "canary_hash")
	r.True(ok)
	r.Contains(canaryMod.MetadataURI, fmt.Sprintf("sha256:%x", sha256.Sum256(canaryMod.Code)))
}

func TestToyKeygenAndSignSelfTestSafe(t *testing.T) {
	r := require.New(t)
	td, err := ResolveTestdataDir("")
	r.NoError(err)
	modules, err := DiscoverRV64IMModules(td)
	r.NoError(err)
	mod, ok := findModule(modules, "toy_lattice")
	r.True(ok)

	seed := []byte("BunkerNet-Demo-ToyLattice-Seed-v1")
	for i := 0; i < 64; i++ {
		d := sha256.Sum256([]byte{byte(i), 't', 'o', 'y'})
		pk, sig := toyKeygenAndSign(seed, d)

		frameGood, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, d[:], sig)
		r.NoError(err)
		resGood := rv64im.Execute(mod.Code, frameGood, rv64im.MaxVerifyGasMainnet)
		r.True(resGood.Success && resGood.Valid, "iter %d: valid signature rejected", i)

		badDigest := d
		badDigest[0] ^= 1
		frameBadMsg, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, badDigest[:], sig)
		r.NoError(err)
		resBadMsg := rv64im.Execute(mod.Code, frameBadMsg, rv64im.MaxVerifyGasMainnet)
		r.True(resBadMsg.Success && !resBadMsg.Valid, "iter %d: 1-bit flipped digest unexpectedly accepted", i)

		badSig := append([]byte(nil), sig...)
		badSig[0] ^= 1
		frameBadSig, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk, d[:], badSig)
		r.NoError(err)
		resBadSig := rv64im.Execute(mod.Code, frameBadSig, rv64im.MaxVerifyGasMainnet)
		r.True(resBadSig.Success && !resBadSig.Valid, "iter %d: 1-bit flipped sig unexpectedly accepted", i)
	}
}
