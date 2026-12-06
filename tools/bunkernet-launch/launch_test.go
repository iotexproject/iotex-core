// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	gethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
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
		r.Greater(cfg.Chain.MintTimeout, time.Duration(0))
		r.Less(cfg.Chain.MintTimeout, cfg.Consensus.RollDPoS.FSM.AcceptBlockTTL)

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

	// Smart account & WOTS parity test vectors.
	factoryAddr := common.HexToAddress("0x3333333333333333333333333333333333333333")
	acctAddr := common.HexToAddress("0x4444444444444444444444444444444444444444")
	recipientAddr := common.HexToAddress("0x5555555555555555555555555555555555555555")
	abcSecret := []byte("parity-abc-secret-seed-01")
	abcPK := account.ABCPublicKey(abcSecret)
	recPKHash := gethcrypto.Keccak256Hash([]byte("recovery-key"))
	goCreate2Addr, err := account.ComputeCreate2Address(factoryAddr, 0x8000, abcPK, 0x0012, recPKHash, salt)
	r.NoError(err)
	goCreateAcctCall, err := account.PackFactoryCreateAccount(0x8000, abcPK, 0x0012, recPKHash, salt)
	r.NoError(err)
	intentVal := big.NewInt(123456789)
	intentData := []byte{0xde, 0xad, 0xbe, 0xef}
	goIntentDig, err := account.IntentDigest(4691, acctAddr, recipientAddr, intentVal, intentData, 7, 1700001000)
	r.NoError(err)
	goABCSig := account.ABCSign(abcSecret, goIntentDig)
	goExecCall, err := account.PackExecuteWithCipher(recipientAddr, intentVal, intentData, 1700001000, goABCSig)
	r.NoError(err)

	batchCalls := []account.Call{
		{To: recipientAddr, Value: big.NewInt(100), Data: []byte{0x01, 0x02}},
		{To: creator, Value: big.NewInt(0), Data: nil},
	}
	goBatchDig, err := account.BatchDigest(4691, acctAddr, batchCalls, 3, 1700002000)
	r.NoError(err)
	goBatchCall, err := account.PackExecuteBatchWithCipher(batchCalls, 1700002000, goABCSig)
	r.NoError(err)

	wotsMaster := sha256.Sum256([]byte("parity-legacy-wots-seed"))
	wotsSK, wotsPK := wotsKeygen(wotsMaster)
	goWotsSig := wotsSign(wotsSK, goIntentDig)

	script := fmt.Sprintf(`
import * as abi from "file://%s";
const s = abi.Registry.decodeGetScheme(%q);
const v = abi.Vault.decodeGetVault(%q);
const abcKP = await abi.wotsKeypairFromSecret(abi.hexToBytes(%q), "abc");
const abcSig = await abi.wotsSignDigest(abi.hexToBytes(%q), %q, "abc");
const legKP = await abi.wotsKeypairFromSecret(abi.hexToBytes(%q), "wots_sha256");
const legSig = await abi.wotsSignDigest(abi.hexToBytes(%q), %q, "wots_sha256");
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
  create2Addr: abi.computeCreate2Address(%q, 0x8000, abi.hexToBytes(%q), 0x0012, %q, %q),
  createAcctCall: abi.Factory.encodeCreateAccount(0x8000, abi.hexToBytes(%q), 0x0012, %q, %q),
  intentDig: abi.accountIntentDigest(4691n, %q, %q, 123456789n, abi.hexToBytes(%q), 7n, 1700001000n),
  execCall: abi.Account.encodeExecuteWithCipher(%q, 123456789n, abi.hexToBytes(%q), 1700001000n, abi.hexToBytes(%q)),
  batchDig: abi.accountBatchDigest(4691n, %q, [{to:%q, value:100n, data:"0x0102"}, {to:%q, value:0n, data:"0x"}], 3n, 1700002000n),
  batchCall: abi.Account.encodeExecuteBatchWithCipher([{to:%q, value:100n, data:"0x0102"}, {to:%q, value:0n, data:"0x"}], 1700002000n, abi.hexToBytes(%q)),
  abcPK: abcKP.publicKeyHex,
  abcSig: abcSig.sigHex,
  legPK: legKP.publicKeyHex,
  legSig: legSig.sigHex,
};
console.log(JSON.stringify(out));
`,
		abiJSPath,
		"0x"+hex.EncodeToString(packedScheme),
		"0x"+hex.EncodeToString(packedVault),
		hex.EncodeToString(abcSecret),
		hex.EncodeToString(abcSecret),
		"0x"+hex.EncodeToString(goIntentDig[:]),
		hex.EncodeToString(wotsMaster[:]),
		hex.EncodeToString(wotsMaster[:]),
		"0x"+hex.EncodeToString(goIntentDig[:]),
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
		factoryAddr.Hex(),
		hex.EncodeToString(abcPK),
		recPKHash.Hex(),
		"0x"+hex.EncodeToString(salt[:]),
		hex.EncodeToString(abcPK),
		recPKHash.Hex(),
		"0x"+hex.EncodeToString(salt[:]),
		acctAddr.Hex(),
		recipientAddr.Hex(),
		hex.EncodeToString(intentData),
		recipientAddr.Hex(),
		hex.EncodeToString(intentData),
		hex.EncodeToString(goABCSig),
		acctAddr.Hex(),
		recipientAddr.Hex(),
		creator.Hex(),
		recipientAddr.Hex(),
		creator.Hex(),
		hex.EncodeToString(goABCSig),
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
		Create2Addr    string            `json:"create2Addr"`
		CreateAcctCall string            `json:"createAcctCall"`
		IntentDig      string            `json:"intentDig"`
		ExecCall       string            `json:"execCall"`
		BatchDig       string            `json:"batchDig"`
		BatchCall      string            `json:"batchCall"`
		ABCPK          string            `json:"abcPK"`
		ABCSig         string            `json:"abcSig"`
		LegPK          string            `json:"legPK"`
		LegSig         string            `json:"legSig"`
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
	for name, m := range account.FactoryABI.Methods {
		if wantSel, ok := jsOut.Selectors[name]; ok {
			r.Equal("0x"+hex.EncodeToString(m.ID), strings.ToLower(wantSel), "factory selector %s", name)
		}
	}
	for name, m := range account.AccountABI.Methods {
		key := name
		switch name {
		case "nonce":
			key = "accountNonce"
		case "execute":
			key = "accountExecute"
		}
		if wantSel, ok := jsOut.Selectors[key]; ok {
			r.Equal("0x"+hex.EncodeToString(m.ID), strings.ToLower(wantSel), "account selector %s", name)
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

	r.Equal(strings.ToLower(goCreate2Addr.Hex()), strings.ToLower(jsOut.Create2Addr))
	r.Equal("0x"+hex.EncodeToString(goCreateAcctCall), strings.ToLower(jsOut.CreateAcctCall))
	r.Equal("0x"+hex.EncodeToString(goIntentDig[:]), strings.ToLower(jsOut.IntentDig))
	r.Equal("0x"+hex.EncodeToString(goExecCall), strings.ToLower(jsOut.ExecCall))
	r.Equal("0x"+hex.EncodeToString(goBatchDig[:]), strings.ToLower(jsOut.BatchDig))
	r.Equal("0x"+hex.EncodeToString(goBatchCall), strings.ToLower(jsOut.BatchCall))
	r.Equal("0x"+hex.EncodeToString(abcPK), strings.ToLower(jsOut.ABCPK))
	r.Equal("0x"+hex.EncodeToString(goABCSig), strings.ToLower(jsOut.ABCSig))
	r.Equal("0x"+hex.EncodeToString(wotsPK[:]), strings.ToLower(jsOut.LegPK))
	r.Equal("0x"+hex.EncodeToString(goWotsSig), strings.ToLower(jsOut.LegSig))
}

func TestLiveClusterSmokeTestAndArenaProxy(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 11*time.Minute)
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
		BlockInterval: 3200 * time.Millisecond,
	}, "127.0.0.1:0", arenaDir)
	r.NoError(err)
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		r.NoError(cluster.Stop(stopCtx))
	}()

	// Seed demo vaults with all Day-1 Arsenal, legacy RV64IM verifiers, abc_wots, and CipherAccountFactory.
	seedRes, err := SeedDemoVaults(ctx, cluster.RPC, cluster.Manifest, modules)
	r.NoError(err)
	cluster.SetSeedResult(seedRes)
	r.Len(seedRes.Schemes, len(modules)+1)
	r.Len(seedRes.Vaults, 9)
	r.True(common.IsHexAddress(seedRes.CipherAccountFactory))
	r.NotNil(seedRes.DemoSmartAccount)
	r.True(common.IsHexAddress(seedRes.DemoSmartAccount.AccountAddress))
	r.NotEmpty(seedRes.DemoSmartAccount.SaltHex)
	demoPK, err := hex.DecodeString(strings.TrimPrefix(seedRes.DemoSmartAccount.PubKeyHex, "0x"))
	r.NoError(err)
	demoPredicted, err := account.ComputeCreate2Address(
		common.HexToAddress(seedRes.CipherAccountFactory),
		seedRes.DemoSmartAccount.SchemeID,
		demoPK,
		seedRes.DemoSmartAccount.RecoverySchemeID,
		common.HexToHash(seedRes.DemoSmartAccount.RecoveryPubKeyHash),
		common.HexToHash(seedRes.DemoSmartAccount.SaltHex),
	)
	r.NoError(err)
	r.Equal(strings.ToLower(demoPredicted.Hex()), strings.ToLower(seedRes.DemoSmartAccount.AccountAddress))
	demoCode, err := cluster.RPC.CodeAt(ctx, common.HexToAddress(seedRes.DemoSmartAccount.AccountAddress))
	r.NoError(err)
	r.Len(demoCode, 45)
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

	// Run full Web3 smoke test (eth_chainId=0x1253, 0x67000C, 0x670001, 0x670002, Shield/Sword,
	// 20% burn, TIER_3_QUARANTINED, BN254/BLS12-381/KZG sunset, and PluggableCipherAccount E2E).
	r.NoError(RunSmokeTest(ctx, cluster.RPC, cluster.Manifest, modules))

	// Verify Arena static UI + /api/cluster + /api/network + proxied /rpc HTTP endpoints,
	// and ensure validator / faucet PrivKeyHex values are never exposed over HTTP.
	for _, path := range []string{"/", "/styles.css", "/abi.js", "/app.js", "/api/cluster", "/api/network"} {
		resp, err := http.Get(cluster.ArenaURL + path)
		r.NoError(err, "GET %s", path)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		r.NoError(err)
		r.Equal(http.StatusOK, resp.StatusCode, "GET %s", path)
		r.NotEmpty(body)
		if strings.HasPrefix(path, "/api/") {
			bodyStr := string(body)
			r.Contains(bodyStr, seedRes.CipherAccountFactory)
			for _, val := range cluster.Manifest.Validators {
				r.NotContains(bodyStr, val.PrivKeyHex)
			}
			for _, acc := range cluster.Manifest.FaucetAccounts {
				r.NotContains(bodyStr, acc.PrivKeyHex)
			}
		}
	}

	// Verify /api/relay-cipher-tx creates and executes an abc_wots PluggableCipherAccount live.
	var abcSchemeID uint16
	for _, sc := range seedRes.Schemes {
		if sc.Name == "abc_wots" {
			abcSchemeID = sc.SchemeID
			break
		}
	}
	r.NotZero(abcSchemeID)
	factoryAddr := common.HexToAddress(seedRes.CipherAccountFactory)
	relaySecret := []byte("live-relayer-abc-secret-v1")
	relayPK := account.ABCPublicKey(relaySecret)
	relaySalt := gethcrypto.Keccak256Hash([]byte("live-relayer-abc-salt-v1"))
	relayAcctAddr, err := account.ComputeCreate2Address(factoryAddr, abcSchemeID, relayPK, 0, [32]byte{}, relaySalt)
	r.NoError(err)
	createCall, err := account.PackFactoryCreateAccount(abcSchemeID, relayPK, 0, [32]byte{}, relaySalt)
	r.NoError(err)
	createReqBody, err := json.Marshal(relayTxRequest{
		To:       factoryAddr.Hex(),
		Data:     "0x" + hex.EncodeToString(createCall),
		ValueRau: unit.ConvertIotxToRau(10).String(),
	})
	r.NoError(err)
	relayCreateResp, err := http.Post(cluster.ArenaURL+"/api/relay-cipher-tx", "application/json", bytes.NewReader(createReqBody))
	r.NoError(err)
	relayCreateRaw, err := io.ReadAll(relayCreateResp.Body)
	_ = relayCreateResp.Body.Close()
	r.NoError(err)
	r.Equal(http.StatusOK, relayCreateResp.StatusCode, "relay createAccount failed: %s", string(relayCreateRaw))

	relayRecipient := common.HexToAddress("0x000000000000000000000000000000000000CAFE")
	recBalBefore, err := cluster.RPC.Balance(ctx, relayRecipient)
	r.NoError(err)
	relayXfer := unit.ConvertIotxToRau(2)
	relayDigest, err := account.IntentDigest(4691, relayAcctAddr, relayRecipient, relayXfer, nil, 0, 0)
	r.NoError(err)
	relaySig := account.ABCSign(relaySecret, relayDigest)
	execCall, err := account.PackExecuteWithCipher(relayRecipient, relayXfer, nil, 0, relaySig)
	r.NoError(err)
	execReqBody, err := json.Marshal(relayTxRequest{
		To:   relayAcctAddr.Hex(),
		Data: "0x" + hex.EncodeToString(execCall),
	})
	r.NoError(err)
	relayExecResp, err := http.Post(cluster.ArenaURL+"/api/relay-cipher-tx", "application/json", bytes.NewReader(execReqBody))
	r.NoError(err)
	relayExecRaw, err := io.ReadAll(relayExecResp.Body)
	_ = relayExecResp.Body.Close()
	r.NoError(err)
	r.Equal(http.StatusOK, relayExecResp.StatusCode, "relay executeWithCipher failed: %s", string(relayExecRaw))

	recBalAfter, err := cluster.RPC.Balance(ctx, relayRecipient)
	r.NoError(err)
	r.Equal(relayXfer, new(big.Int).Sub(recBalAfter, recBalBefore))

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

type testDisabledPrecompile struct {
	orig vm.PrecompiledContract
}

func (d testDisabledPrecompile) RequiredGas(in []byte) uint64 { return d.orig.RequiredGas(in) }
func (d testDisabledPrecompile) Run([]byte) ([]byte, error) {
	return nil, fmt.Errorf("sunset disabled")
}

func TestSunsetProbeContractAndVectors(t *testing.T) {
	r := require.New(t)
	caller := common.HexToAddress("0x1000000000000000000000000000000000000001")
	vectors, err := buildSunsetProbeVectors()
	r.NoError(err)
	r.Len(vectors, 6)

	newProbeEVM := func(disableSunset bool) (*vm.EVM, *state.StateDB, common.Address, common.Address) {
		sdb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		r.NoError(err)
		sdb.AddBalance(caller, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
		chainCfg := *params.AllDevChainProtocolChanges
		blockCtx := vm.BlockContext{
			BlockNumber: big.NewInt(10),
			Time:        1700000000,
			Random:      &common.Hash{},
			BlobBaseFee: big.NewInt(1),
			CanTransfer: func(db vm.StateDB, addr common.Address, amt *uint256.Int) bool {
				return db.GetBalance(addr).Cmp(amt) >= 0
			},
			Transfer: func(db vm.StateDB, from, to common.Address, amt *uint256.Int) {
				db.SubBalance(from, amt, tracing.BalanceChangeTransfer)
				db.AddBalance(to, amt, tracing.BalanceChangeTransfer)
			},
		}
		evm := vm.NewEVM(blockCtx, sdb, &chainCfg, vm.Config{})
		precompiles := vm.PrecompiledContracts{}
		for k, v := range vm.PrecompiledContractsPrague {
			precompiles[k] = v
		}
		if disableSunset {
			for _, addr := range []common.Address{
				common.BytesToAddress([]byte{0x06}),
				common.BytesToAddress([]byte{0x07}),
				common.BytesToAddress([]byte{0x08}),
				common.BytesToAddress([]byte{0x0a}),
				common.BytesToAddress([]byte{0x0b}),
			} {
				precompiles[addr] = testDisabledPrecompile{orig: precompiles[addr]}
			}
		}
		evm.SetPrecompiles(precompiles)

		_, probeAddr, _, err := evm.Create(caller, BuildSunsetProbeInitCode(), 1_000_000, new(uint256.Int))
		r.NoError(err)
		_, targetAddr, _, err := evm.Create(caller, BuildStateTargetInitCode(), 1_000_000, new(uint256.Int))
		r.NoError(err)
		return evm, sdb, probeAddr, targetAddr
	}

	// Pre-sunset: every known-valid cryptographic vector must succeed (ok == true) across direct & nested probes.
	evmPre, _, probePre, targetPre := newProbeEVM(false)
	for _, vec := range vectors {
		out, _, err := evmPre.StaticCall(caller, probePre, buildSunsetProbeCalldata(sunsetProbeModeStaticCall, vec), 1_000_000)
		r.NoError(err, vec.name)
		res, derr := decodeSunsetProbeOutput(out)
		r.NoError(derr, vec.name)
		r.True(res.ok, "pre-sunset %s valid vector failed (gasUsed=%d)", vec.name, res.gasUsed)

		nestedOut, _, err := evmPre.StaticCall(caller, probePre, buildSunsetProbeCalldata(sunsetProbeModeNestedCall, vec), 1_000_000)
		r.NoError(err, vec.name)
		nestedRes, derr := decodeSunsetProbeOutput(nestedOut)
		r.NoError(derr, vec.name)
		r.True(nestedRes.ok, "pre-sunset nested %s valid vector failed", vec.name)
	}

	// Post-sunset: 0x06, 0x07, 0x08, 0x0a, 0x0b fail (ok == false, 0 return, 200k burned), while 0x02 succeeds.
	evmPost, sdbPost, probePost, _ := newProbeEVM(true)
	for _, vec := range vectors {
		out, _, err := evmPost.StaticCall(caller, probePost, buildSunsetProbeCalldata(sunsetProbeModeStaticCall, vec), 1_000_000)
		r.NoError(err, vec.name)
		res, derr := decodeSunsetProbeOutput(out)
		r.NoError(derr, vec.name)
		r.NoError(assertSunsetProbeResult("unit-static-"+vec.name, vec, res))

		nestedOut, _, err := evmPost.StaticCall(caller, probePost, buildSunsetProbeCalldata(sunsetProbeModeNestedCall, vec), 1_000_000)
		r.NoError(err, vec.name)
		nestedRes, derr := decodeSunsetProbeOutput(nestedOut)
		r.NoError(derr, vec.name)
		r.NoError(assertSunsetProbeResult("unit-nested-"+vec.name, vec, nestedRes))

		logOut, _, err := evmPost.Call(caller, probePost, buildSunsetProbeCalldata(sunsetProbeModeCallAndLog, vec), 1_000_000, new(uint256.Int))
		r.NoError(err, vec.name)
		logRes, derr := decodeSunsetProbeOutput(logOut)
		r.NoError(derr, vec.name)
		r.NoError(assertSunsetProbeResult("unit-call-log-"+vec.name, vec, logRes))

		if !vec.wantStatus {
			revOut, _, revErr := evmPost.Call(caller, probePost, buildSunsetProbeCalldata(sunsetProbeModeCallOrRevert, vec), 1_000_000, new(uint256.Int))
			r.ErrorIs(revErr, vm.ErrExecutionReverted, vec.name)
			revRes, derr := decodeSunsetProbeOutput(revOut)
			r.NoError(derr, vec.name)
			r.NoError(assertSunsetProbeResult("unit-call-revert-"+vec.name, vec, revRes))
		}
	}
	r.Len(sdbPost.Logs(), len(vectors))

	// Short calldata (<21 bytes) must cleanly revert.
	_, _, shortErr := evmPost.StaticCall(caller, probePost, []byte{0x00, 0x01}, 100_000)
	r.ErrorIs(shortErr, vm.ErrExecutionReverted)

	// Verify StateTarget contract stores and returns 32-byte sentinel and accepts value.
	sentinel := gethcrypto.Keccak256Hash([]byte("state-target-check"))
	_, _, err = evmPre.Call(caller, targetPre, sentinel[:], 500_000, uint256.NewInt(42))
	r.NoError(err)
	got, _, err := evmPre.StaticCall(caller, targetPre, nil, 100_000)
	r.NoError(err)
	r.Equal(sentinel[:], got)
}

func TestArenaSecurityMiddlewareAndRelayValidation(t *testing.T) {
	r := require.New(t)

	// Loopback defaults and non-loopback rejections.
	addr, lb, err := normalizeArenaServeAddr(":8088", false)
	r.NoError(err)
	r.Equal("127.0.0.1:8088", addr)
	r.True(lb)

	_, _, err = normalizeArenaServeAddr("0.0.0.0:8088", false)
	r.Error(err)

	addrRemote, lbRemote, err := normalizeArenaServeAddr("0.0.0.0:8088", true)
	r.NoError(err)
	r.Equal("0.0.0.0:8088", addrRemote)
	r.False(lbRemote)

	_, err = parseAllowedCORSOrigins([]string{"*"})
	r.Error(err)

	// Spin up an upstream RPC mock that emits wildcard CORS to verify Arena strips it.
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		upstreamHits.Add(1)
		_, _ = io.ReadAll(req.Body)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1253"}`))
	}))
	defer upstream.Close()

	arenaDir, err := ResolveArenaDir("")
	r.NoError(err)

	manifest := &Manifest{
		ChainID:    3,
		EVMChainID: 4691,
		Validators: []ValidatorInfo{{
			Index:      0,
			PrivKeyHex: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		}},
		FaucetAccounts: []AccountInfo{{
			Name:       "relayer",
			EthAddr:    "0x1111111111111111111111111111111111111111",
			PrivKeyHex: "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		}},
	}
	c := &Cluster{
		Manifest: manifest,
		RPC:      NewRPCClient(upstream.URL, 4691),
		factory:  common.HexToAddress("0x7777777777777777777777777777777777777777"),
	}
	err = c.startArenaServerWithOpts(ArenaOptions{
		ServeAddr:        "127.0.0.1:0",
		ArenaDir:         arenaDir,
		AllowCORSOrigins: []string{"https://arena.example.org"},
		BodyReadTimeout:  150 * time.Millisecond,
	}, upstream.URL)
	r.NoError(err)
	defer func() {
		_ = c.arenaSvr.Shutdown(context.Background())
	}()

	client := &http.Client{Timeout: 5 * time.Second}

	// 1. DNS rebinding Host header rejected with 403.
	reqEvilHost, _ := http.NewRequest(http.MethodGet, c.ArenaURL+"/api/cluster", nil)
	reqEvilHost.Host = "evil.example:8088"
	respEvilHost, err := client.Do(reqEvilHost)
	r.NoError(err)
	_ = respEvilHost.Body.Close()
	r.Equal(http.StatusForbidden, respEvilHost.StatusCode)

	// 2. Disallowed cross-origin Origin rejected with 403 and no wildcard CORS.
	reqEvilOrigin, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
	reqEvilOrigin.Header.Set("Origin", "https://evil.example")
	respEvilOrigin, err := client.Do(reqEvilOrigin)
	r.NoError(err)
	_ = respEvilOrigin.Body.Close()
	r.Equal(http.StatusForbidden, respEvilOrigin.StatusCode)
	r.Empty(respEvilOrigin.Header.Get("Access-Control-Allow-Origin"))

	// 3. Explicit allowed Origin succeeds, emits exactly one Access-Control-Allow-Origin header, and strips upstream *.
	reqAllowedOrigin, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`))
	reqAllowedOrigin.Header.Set("Origin", "https://arena.example.org")
	reqAllowedOrigin.Header.Set("Content-Type", "application/json")
	respAllowedOrigin, err := client.Do(reqAllowedOrigin)
	r.NoError(err)
	_ = respAllowedOrigin.Body.Close()
	r.Equal(http.StatusOK, respAllowedOrigin.StatusCode)
	r.Equal([]string{"https://arena.example.org"}, respAllowedOrigin.Header.Values("Access-Control-Allow-Origin"))

	// 4. Localhost origin succeeds without duplicate or wildcard CORS.
	reqLocalOrigin, _ := http.NewRequest(http.MethodGet, c.ArenaURL+"/api/network", nil)
	reqLocalOrigin.Header.Set("Origin", "http://localhost:8088")
	respLocalOrigin, err := client.Do(reqLocalOrigin)
	r.NoError(err)
	netBody, err := io.ReadAll(respLocalOrigin.Body)
	_ = respLocalOrigin.Body.Close()
	r.NoError(err)
	r.Equal(http.StatusOK, respLocalOrigin.StatusCode)
	r.Equal([]string{"http://localhost:8088"}, respLocalOrigin.Header.Values("Access-Control-Allow-Origin"))
	r.NotContains(string(netBody), manifest.Validators[0].PrivKeyHex)
	r.NotContains(string(netBody), manifest.FaucetAccounts[0].PrivKeyHex)

	// 5. Request exceeding 4 MiB on /rpc is rejected with 413.
	oversizedRPC := make([]byte, maxArenaRequestBodyBytes+1024)
	for i := range oversizedRPC {
		oversizedRPC[i] = 'a'
	}
	reqBigRPC, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/rpc", bytes.NewReader(oversizedRPC))
	respBigRPC, err := client.Do(reqBigRPC)
	r.NoError(err)
	_ = respBigRPC.Body.Close()
	r.Equal(http.StatusRequestEntityTooLarge, respBigRPC.StatusCode)

	// 6. Relayer rejects oversized (>256 KiB) and unauthorized selectors.
	oversizedRelay := make([]byte, maxRelayRequestBodyBytes+1024)
	reqBigRelay, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/api/relay-cipher-tx", bytes.NewReader(oversizedRelay))
	respBigRelay, err := client.Do(reqBigRelay)
	r.NoError(err)
	_ = respBigRelay.Body.Close()
	r.Equal(http.StatusRequestEntityTooLarge, respBigRelay.StatusCode)

	reqBadSel, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/api/relay-cipher-tx", strings.NewReader(`{"to":"0x7777777777777777777777777777777777777777","data":"0xdeadbeef0000"}`))
	respBadSel, err := client.Do(reqBadSel)
	r.NoError(err)
	_ = respBadSel.Body.Close()
	r.Equal(http.StatusForbidden, respBadSel.StatusCode)

	// 7. Relayer rate limiter enforces burst limit.
	lim := newRelayRateLimiter(2, time.Minute, 2)
	rel1, ok1 := lim.tryAcquire()
	r.True(ok1)
	rel2, ok2 := lim.tryAcquire()
	r.True(ok2)
	_, ok3 := lim.tryAcquire()
	r.False(ok3)
	rel1()
	rel2()

	// 8. Four slow-loris partial uploads to /api/relay-cipher-tx must time out cleanly without holding relay slots.
	parsedArenaURL, err := url.Parse(c.ArenaURL)
	r.NoError(err)
	stalledResps := make(chan int, 4)
	var stallConns []net.Conn
	for i := 0; i < 4; i++ {
		conn, derr := net.DialTimeout("tcp", parsedArenaURL.Host, time.Second)
		r.NoError(derr)
		stallConns = append(stallConns, conn)
		_, werr := fmt.Fprintf(conn, "POST /api/relay-cipher-tx HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: 64\r\n\r\n{\"to\":\"0x77", parsedArenaURL.Host)
		r.NoError(werr)
		go func(cn net.Conn) {
			_ = cn.SetReadDeadline(time.Now().Add(3 * time.Second))
			resp, rerr := http.ReadResponse(bufio.NewReader(cn), nil)
			if rerr != nil {
				stalledResps <- -1
				return
			}
			_ = resp.Body.Close()
			stalledResps <- resp.StatusCode
		}(conn)
	}
	defer func() {
		for _, cn := range stallConns {
			_ = cn.Close()
		}
	}()

	// Verify a 5th request completes promptly while the 4 uploads are stalled mid-body.
	time.Sleep(30 * time.Millisecond)
	fastStart := time.Now()
	reqFast, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/api/relay-cipher-tx", strings.NewReader(`{"to":"0x7777777777777777777777777777777777777777","data":"0xdeadbeef0000"}`))
	respFast, err := client.Do(reqFast)
	r.NoError(err)
	_ = respFast.Body.Close()
	r.Equal(http.StatusForbidden, respFast.StatusCode)
	r.Less(time.Since(fastStart), time.Second, "5th relay request must not block behind stalled uploads")

	for i := 0; i < 4; i++ {
		code := <-stalledResps
		r.Equal(http.StatusRequestTimeout, code, "stalled upload must expire cleanly with 408 Request Timeout")
	}

	// Verify /rpc slow-loris partial upload also times out with 408 without draining forever.
	rpcConn, err := net.DialTimeout("tcp", parsedArenaURL.Host, time.Second)
	r.NoError(err)
	defer func() { _ = rpcConn.Close() }()
	_, err = fmt.Fprintf(rpcConn, "POST /rpc HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: 64\r\n\r\n{\"jsonrpc\":", parsedArenaURL.Host)
	r.NoError(err)
	_ = rpcConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	rpcResp, err := http.ReadResponse(bufio.NewReader(rpcConn), nil)
	r.NoError(err)
	_ = rpcResp.Body.Close()
	r.Equal(http.StatusRequestTimeout, rpcResp.StatusCode)

	// Verify complete JSON object followed by stalled trailing body also times out cleanly with 408.
	trailConn, err := net.DialTimeout("tcp", parsedArenaURL.Host, time.Second)
	r.NoError(err)
	defer func() { _ = trailConn.Close() }()
	completePrefix := `{"to":"0x7777777777777777777777777777777777777777","data":"0xdeadbeef0000"}`
	_, err = fmt.Fprintf(trailConn, "POST /api/relay-cipher-tx HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", parsedArenaURL.Host, len(completePrefix)+64, completePrefix)
	r.NoError(err)
	_ = trailConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	trailResp, err := http.ReadResponse(bufio.NewReader(trailConn), nil)
	r.NoError(err)
	_ = trailResp.Body.Close()
	r.Equal(http.StatusRequestTimeout, trailResp.StatusCode)

	// Verify trailing non-whitespace tokens after valid JSON are rejected with 400.
	reqTrailGarbage, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/api/relay-cipher-tx", strings.NewReader(completePrefix+` {"extra":1}`))
	respTrailGarbage, err := client.Do(reqTrailGarbage)
	r.NoError(err)
	_ = respTrailGarbage.Body.Close()
	r.Equal(http.StatusBadRequest, respTrailGarbage.StatusCode)

	// 9. Reject 240 KiB executeBatchWithCipher payload with 1,800 aliased Call tuples with 400 Bad Request,
	// 0 heap allocations in ABI validation, and 0 upstream RPC calls (no Unpack/Pack amplification).
	execBatchMethod := account.AccountABI.Methods["executeBatchWithCipher"]
	buildRelayBatchBomb := func(tupleCount int, sharedBytes []byte) []byte {
		w64 := func(v uint64) []byte {
			w := make([]byte, 32)
			binary.BigEndian.PutUint64(w[24:], v)
			return w
		}
		paddedData := ((len(sharedBytes) + 31) / 32) * 32
		sigOff := 96 + 32 + tupleCount*32 + 96 + 32 + paddedData
		cd := make([]byte, 0, 4+sigOff+64)
		cd = append(cd, execBatchMethod.ID...)
		cd = append(cd, w64(96)...)         // calls offset
		cd = append(cd, w64(1700002000)...) // deadline
		cd = append(cd, w64(uint64(sigOff))...)
		cd = append(cd, w64(uint64(tupleCount))...)
		aliasOff := w64(uint64(tupleCount) * 32)
		for i := 0; i < tupleCount; i++ {
			cd = append(cd, aliasOff...)
		}
		cd = append(cd, common.LeftPadBytes([]byte{0x33}, 32)...) // Call.to
		cd = append(cd, w64(0)...)                                // Call.value
		cd = append(cd, w64(96)...)                               // Call.data offset
		cd = append(cd, w64(uint64(len(sharedBytes)))...)
		cd = append(cd, sharedBytes...)
		cd = append(cd, make([]byte, paddedData-len(sharedBytes))...)
		cd = append(cd, w64(32)...) // trailing sig
		cd = append(cd, make([]byte, 32)...)
		return cd
	}

	sharedCallData := bytes.Repeat([]byte{0x42}, 60<<10)
	bomb1800 := buildRelayBatchBomb(1800, sharedCallData)
	bombJSON := fmt.Sprintf(`{"to":"0x8888888888888888888888888888888888888888","data":"0x%x"}`, bomb1800)
	r.Greater(len(bombJSON), 230<<10)
	r.Less(len(bombJSON), maxRelayRequestBodyBytes)
	r.Zero(testing.AllocsPerRun(20, func() {
		if vErr := bunkernet.ValidateCanonicalABI(execBatchMethod.Inputs, bomb1800[4:]); vErr == nil {
			t.Fatal("expected ValidateCanonicalABI to reject 1800-tuple aliased bomb")
		}
	}))

	hitsBefore := upstreamHits.Load()
	reqBatchBomb, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/api/relay-cipher-tx", strings.NewReader(bombJSON))
	respBatchBomb, err := client.Do(reqBatchBomb)
	r.NoError(err)
	_ = respBatchBomb.Body.Close()
	r.Equal(http.StatusBadRequest, respBatchBomb.StatusCode)
	r.Equal(hitsBefore, upstreamHits.Load(), "rejected aliased ABI bomb must not reach upstream RPC")

	// Also reject a 24-tuple aliased executeBatchWithCipher bomb with 400 and 0 RPC hits.
	bomb24 := buildRelayBatchBomb(bunkernet.ActiveDelegateCount, sharedCallData)
	bomb24JSON := fmt.Sprintf(`{"to":"0x8888888888888888888888888888888888888888","data":"0x%x"}`, bomb24)
	r.Zero(testing.AllocsPerRun(20, func() {
		if vErr := bunkernet.ValidateCanonicalABI(execBatchMethod.Inputs, bomb24[4:]); vErr == nil {
			t.Fatal("expected ValidateCanonicalABI to reject 24-tuple aliased bomb")
		}
	}))
	reqBomb24, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/api/relay-cipher-tx", strings.NewReader(bomb24JSON))
	respBomb24, err := client.Do(reqBomb24)
	r.NoError(err)
	_ = respBomb24.Body.Close()
	r.Equal(http.StatusBadRequest, respBomb24.StatusCode)
	r.Equal(hitsBefore, upstreamHits.Load())

	// Valid canonical executeBatchWithCipher (>24 calls) passes ABI check and reaches CodeAt target verification (403 on mock code).
	largeBatchCalls := make([]account.Call, 30)
	for i := range largeBatchCalls {
		largeBatchCalls[i] = account.Call{
			To:    common.BigToAddress(big.NewInt(int64(i + 0x100))),
			Value: big.NewInt(0),
			Data:  []byte{0x01, byte(i)},
		}
	}
	validBatchCD, err := account.PackExecuteBatchWithCipher(largeBatchCalls, 1700002000, bytes.Repeat([]byte{0x11}, 64))
	r.NoError(err)
	r.Zero(testing.AllocsPerRun(20, func() {
		if vErr := bunkernet.ValidateCanonicalABI(execBatchMethod.Inputs, validBatchCD[4:]); vErr != nil {
			t.Fatal(vErr)
		}
	}))
	validBatchJSON := fmt.Sprintf(`{"to":"0x8888888888888888888888888888888888888888","data":"0x%x"}`, validBatchCD)
	reqValidBatch, _ := http.NewRequest(http.MethodPost, c.ArenaURL+"/api/relay-cipher-tx", strings.NewReader(validBatchJSON))
	respValidBatch, err := client.Do(reqValidBatch)
	r.NoError(err)
	_ = respValidBatch.Body.Close()
	r.Equal(http.StatusForbidden, respValidBatch.StatusCode)
	r.Greater(upstreamHits.Load(), hitsBefore)
}
