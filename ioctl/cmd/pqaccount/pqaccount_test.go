// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount_test

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/pqaccount"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/pqkey"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

var fastScrypt = pqkey.ScryptConfig{
	N: 1 << 10,
	R: 8,
	P: 1,
}

func writePasswordFile(t *testing.T, dir, name, pw string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, []byte(pw+"\n"), 0o600))
	return p
}

func writeTestPQKeyFile(t *testing.T, dir, name, schemeName, pw string) (string, pqaccount.AccountSchemeSpec, []byte) {
	t.Helper()
	spec, err := pqaccount.ParseAccountScheme(schemeName)
	require.NoError(t, err)
	pub, priv, err := spec.GenerateKeyPair(nil)
	require.NoError(t, err)
	defer clear(priv)

	kf, err := pqaccount.EncryptAccountKeyFile(spec, pub, priv, pw, fastScrypt)
	require.NoError(t, err)
	raw, err := json.MarshalIndent(kf, "", "  ")
	require.NoError(t, err)
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, raw, 0o600))
	return p, spec, pub
}

func writeECDSAKeyHexFile(t *testing.T, dir, name string) (string, *ecdsa.PrivateKey, common.Address) {
	t.Helper()
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)
	addr := crypto.PubkeyToAddress(sk.PublicKey)
	hexStr := "0x" + hex.EncodeToString(crypto.FromECDSA(sk))
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, []byte(hexStr+"\n"), 0o600))
	return p, sk, addr
}

func writeECDSAWeb3KeystoreFile(t *testing.T, dir, pw string) (string, *ecdsa.PrivateKey, common.Address) {
	t.Helper()
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)
	addr := crypto.PubkeyToAddress(sk.PublicKey)
	ks := keystore.NewKeyStore(filepath.Join(dir, "web3ks"), keystore.LightScryptN, keystore.LightScryptP)
	acct, err := ks.ImportECDSA(sk, pw)
	require.NoError(t, err)
	return acct.URL.Path, sk, addr
}

func execPQAccountCLI(t *testing.T, outFmt string, args ...string) (string, string, error) {
	t.Helper()
	prevFmt := output.Format
	prevNI := output.NonInteractive
	output.Format = outFmt
	output.NonInteractive = true
	t.Cleanup(func() {
		output.Format = prevFmt
		output.NonInteractive = prevNI
	})

	c := pqaccount.NewPQAccountCmd()
	var stdout, stderr bytes.Buffer
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SetArgs(args)
	err := c.Execute()
	return stdout.String(), stderr.String(), err
}

type jsonEnvelope struct {
	MessageType string         `json:"messageType"`
	Message     map[string]any `json:"message"`
}

func mustDecodeJSONEnvelope(t *testing.T, rawStdout string) jsonEnvelope {
	t.Helper()
	var env jsonEnvelope
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(rawStdout)), &env), "raw stdout: %s", rawStdout)
	return env
}

// TestPredictIIP64ConformanceVector pins the exact IIP-64 Rev 19 §10.1
// ML-DSA-65 deterministic CREATE2 conformance vector across --keyfile,
// --pubkey-file (raw & hex), and --pubkey + decimal --salt, in both text and JSON modes.
func TestPredictIIP64ConformanceVector(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()

	// NIST FIPS 204 ML-DSA-65 seed ξ = 0x000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f
	var seed [mldsa65.SeedSize]byte
	for i := range seed {
		seed[i] = byte(i)
	}
	pub, priv := mldsa65.NewKeyFromSeed(&seed)
	pubBytes, err := pub.MarshalBinary()
	r.NoError(err)
	privBytes, err := priv.MarshalBinary()
	r.NoError(err)
	defer clear(privBytes)

	spec, err := pqaccount.ParseAccountScheme("ML-DSA-65")
	r.NoError(err)
	kf, err := pqaccount.EncryptAccountKeyFile(spec, pubBytes, privBytes, "conformance-pw", fastScrypt)
	r.NoError(err)
	kfBytes, err := json.Marshal(kf)
	r.NoError(err)

	kfPath := filepath.Join(dir, "vector-mldsa65.json")
	rawPubPath := filepath.Join(dir, "vector-mldsa65.pub")
	hexPubPath := filepath.Join(dir, "vector-mldsa65.hex")
	r.NoError(os.WriteFile(kfPath, kfBytes, 0o600))
	r.NoError(os.WriteFile(rawPubPath, pubBytes, 0o600))
	r.NoError(os.WriteFile(hexPubPath, []byte("0x"+hex.EncodeToString(pubBytes)+"\n"), 0o600))

	const (
		wantPredicted = "0xc82D69522293812a238752E44d3cE98eC7017FAa"
		wantPkHash    = "0x837ee9749c5976bf15efe169c04e7e8933966eac97dfbe95a89c125095cf27c9"
		wantKeyHash   = "0x7c357b32164a626deb91cdfc7a692570696a564c1d35aff50d8a511782221fa5"
		wantSalt      = "0x6fa97e43591667ccaf2118820c183b78468cfd09d06f1f53da37dc52bbc2f953"
	)

	// 1. JSON mode via --keyfile + bytes32 hex salt.
	stdout, stderr, err := execPQAccountCLI(t, "json",
		"predict",
		"--keyfile", kfPath,
		"--salt", "0x0000000000000000000000000000000000000000000000000000000000000001",
	)
	r.NoError(err)
	r.Empty(stderr)
	env := mustDecodeJSONEnvelope(t, stdout)
	r.Equal("result", env.MessageType)
	msgMap := env.Message
	r.Equal(wantPredicted, msgMap["predicted_address"])
	r.Equal(wantPkHash, msgMap["primary_pubkey_hash"])
	r.Equal(wantKeyHash, msgMap["primary_key_hash"])
	r.Equal(wantSalt, msgMap["factory_salt"])
	r.Equal("0x0002", msgMap["primary_alg_id"])
	r.Equal("ML-DSA-65", msgMap["primary_scheme"])
	r.Equal(pq.IoTeXPQAccountFactoryAddr, msgMap["factory_address"])
	r.Equal(pq.CanonicalAccountInitCodeHash, msgMap["account_init_code_hash"])

	// 2. Text mode via raw --pubkey-file + --scheme + decimal salt "1".
	stdoutText, stderrText, err := execPQAccountCLI(t, "",
		"predict",
		"--pubkey-file", rawPubPath,
		"--scheme", "ml-dsa-65",
		"--salt", "1",
	)
	r.NoError(err)
	r.Empty(stderrText)
	r.Contains(stdoutText, wantPredicted)
	r.Contains(stdoutText, wantSalt)

	// 3. JSON mode via hex --pubkey-file + hex algID "0x0002".
	stdoutHex, stderrHex, err := execPQAccountCLI(t, "json",
		"predict",
		"--pubkey-file", hexPubPath,
		"--alg", "0x0002",
		"--salt", "0x01",
	)
	r.NoError(err)
	r.Empty(stderrHex)
	envHex := mustDecodeJSONEnvelope(t, stdoutHex)
	r.Equal(wantPredicted, envHex.Message["predicted_address"])
}

func TestPredictHybridAndNegativeValidation(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()

	ml44Path, _, _ := writeTestPQKeyFile(t, dir, "ml44.json", "ML-DSA-44", "pw123")
	ml87Path, _, _ := writeTestPQKeyFile(t, dir, "ml87.json", "ML-DSA-87", "pw123")
	slh128Path, _, _ := writeTestPQKeyFile(t, dir, "slh128s.json", "SLH-DSA-SHA2-128s", "pw123")
	slh192Path, _, _ := writeTestPQKeyFile(t, dir, "slh192s.json", "SLH-DSA-SHA2-192s", "pw123")

	// Valid 2-of-2 hybrid prediction (unlocked vs locked produce distinct addresses).
	outUnlocked, _, err := execPQAccountCLI(t, "json",
		"predict", "--primary-keyfile", ml87Path, "--secondary-keyfile", slh192Path,
	)
	r.NoError(err)
	addrUnlocked := mustDecodeJSONEnvelope(t, outUnlocked).Message["predicted_address"].(string)

	outLocked, _, err := execPQAccountCLI(t, "json",
		"predict", "--primary-keyfile", ml87Path, "--secondary-keyfile", slh192Path, "--lock-hybrid",
	)
	r.NoError(err)
	lockedMap := mustDecodeJSONEnvelope(t, outLocked).Message
	addrLocked := lockedMap["predicted_address"].(string)
	r.NotEqual(addrUnlocked, addrLocked, "--lock-hybrid must commit into HybridFactorySalt")
	r.Equal(true, lockedMap["is_hybrid"])
	r.Equal(true, lockedMap["is_hybrid_required"])

	// Negative 1: ML-DSA-44 prohibited as primary hybrid key.
	errOut, errStderr, err := execPQAccountCLI(t, "json",
		"predict", "--primary-keyfile", ml44Path, "--secondary-keyfile", slh192Path,
	)
	r.Error(err)
	r.Empty(errStderr)
	errEnv := mustDecodeJSONEnvelope(t, errOut)
	r.Equal("error", errEnv.MessageType)
	r.Contains(errEnv.Message["info"].(string), "ML-DSA-65")

	// Negative 2: SLH-DSA-SHA2-128s prohibited as secondary hybrid anchor.
	errOut, errStderr, err = execPQAccountCLI(t, "json",
		"predict", "--primary-keyfile", ml87Path, "--secondary-keyfile", slh128Path,
	)
	r.Error(err)
	r.Empty(errStderr)
	r.Contains(mustDecodeJSONEnvelope(t, errOut).Message["info"].(string), "SLH-DSA-SHA2-192s")

	// Negative 3: non-rotatable scheme SLH-DSA-SHA2-256s rejected.
	errOut, errStderr, err = execPQAccountCLI(t, "json",
		"predict", "--pubkey", "0x1122", "--scheme", "SLH-DSA-SHA2-256s",
	)
	r.Error(err)
	r.Empty(errStderr)
	r.Contains(mustDecodeJSONEnvelope(t, errOut).Message["info"].(string), "not a rotatable")
}

func TestAllRotatableSchemesKeyFileRoundtripAndCLIHygiene(t *testing.T) {
	r := require.New(t)
	msg := crypto.Keccak256([]byte("test-frame-tx-sighash"))
	ctx := []byte(pqaccount.CtxFrameTx)

	for _, name := range pqaccount.RotatableSchemeNames() {
		t.Run(name, func(t *testing.T) {
			spec, err := pqaccount.ParseAccountScheme(name)
			r.NoError(err)
			pub, priv, err := spec.GenerateKeyPair(nil)
			r.NoError(err)

			kf, err := pqaccount.EncryptAccountKeyFile(spec, pub, priv, "secret-pass", fastScrypt)
			r.NoError(err)
			clear(priv)

			// Wrong password rejected cleanly.
			_, _, _, err = pqaccount.DecryptAccountKeyFile(kf, "wrong-pass")
			r.Error(err)

			decSpec, decPriv, decPub, err := pqaccount.DecryptAccountKeyFile(kf, "secret-pass")
			r.NoError(err)
			defer clear(decPriv)
			r.Equal(spec.AlgID, decSpec.AlgID)
			r.Equal(pub, decPub)

			sig, err := decSpec.Sign(decPriv, msg, ctx)
			r.NoError(err)
			r.NoError(decSpec.Verify(decPub, msg, ctx, sig))

			sig[len(sig)-1] ^= 0x01
			r.Error(decSpec.Verify(decPub, msg, ctx, sig))
		})
	}

	// Secret flag hygiene: no --password, --private-key, or --seed flag anywhere in pqaccount tree.
	forbidden := map[string]bool{
		"password":    true,
		"passphrase":  true,
		"private-key": true,
		"privkey":     true,
		"secret-key":  true,
		"seed":        true,
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		c.Flags().VisitAll(func(fl *pflag.Flag) {
			r.False(forbidden[fl.Name], "forbidden secret CLI flag --%s on %s", fl.Name, c.CommandPath())
		})
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(pqaccount.NewPQAccountCmd())
}

// TestInfoAllFiveAccountClassifications tests `ioctl pqaccount info` against a
// mock JSON-RPC server across LEGACY_EOA, EIP7702_EOA, PQ_LOCKED_EOA,
// NATIVE_PQ_CONTRACT, and OTHER_CONTRACT (for both 0x and io1 addresses).
func TestInfoAllFiveAccountClassifications(t *testing.T) {
	r := require.New(t)
	acctABI := pq.IoTeXPQAccountABI()

	legacyAddr := common.HexToAddress("0x1111111111111111111111111111111111111111")
	eip7702Addr := common.HexToAddress("0x2222222222222222222222222222222222222222")
	pqLockedAddr := common.HexToAddress("0x3333333333333333333333333333333333333333")
	nativePQAddr := common.HexToAddress("0x4444444444444444444444444444444444444444")
	otherContractAddr := common.HexToAddress("0x5555555555555555555555555555555555555555")
	custom7702Target := common.HexToAddress("0x9999999999999999999999999999999999999999")

	pkHash1 := crypto.Keccak256Hash([]byte("ml-dsa-65-pk"))
	pkHash2 := crypto.Keccak256Hash([]byte("slh-dsa-192s-pk"))
	keyHash1 := pqaccount.KeyHashFromPubKeyHash(pqaccount.AlgMLDSA65, pkHash1)
	keyHash2 := pqaccount.KeyHashFromPubKeyHash(pqaccount.AlgSLHDSASHA2192s, pkHash2)
	hybBundle := pqaccount.BundleHash(pqaccount.AlgMLDSA65, pkHash1, pqaccount.AlgSLHDSASHA2192s, pkHash2)
	singleBundle := pqaccount.SingleBundleHash(pqaccount.AlgMLDSA44, pkHash1)
	singleKeyHash := pqaccount.KeyHashFromPubKeyHash(pqaccount.AlgMLDSA44, pkHash1)

	getCfgSel := hex.EncodeToString(acctABI.Methods["getAccountConfig"].ID)
	curBundleSel := hex.EncodeToString(acctABI.Methods["currentBundleHash"].ID)
	pvSel := hex.EncodeToString(acctABI.Methods["proofVerifier"].ID)
	foSel := hex.EncodeToString(acctABI.Methods["frameOps"].ID)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var rpcReq struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		require.NoError(t, json.NewDecoder(req.Body).Decode(&rpcReq))
		reply := func(res any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result":  res,
			})
		}
		replyRevert := func() {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"error":   map[string]any{"code": -32000, "message": "execution reverted"},
			})
		}

		switch rpcReq.Method {
		case "eth_chainId":
			reply("0x1251")
		case "eth_blockNumber":
			reply("0x100")
		case "eth_getBalance":
			reply("0xde0b6b3a7640000") // 1 IOTX
		case "eth_getTransactionCount":
			reply("0x5")
		case "eth_getCode":
			target := common.HexToAddress(rpcReq.Params[0].(string))
			switch target {
			case legacyAddr:
				reply("0x")
			case eip7702Addr:
				reply("0x" + hex.EncodeToString(types.AddressToDelegation(custom7702Target)))
			case pqLockedAddr:
				reply("0x" + hex.EncodeToString(types.AddressToEIP7851Delegation(pqaccount.CanonicalSingletonAddr)))
			case nativePQAddr:
				reply("0x" + pq.IoTeXPQAccountRuntimeBin[:64])
			default:
				reply("0x608060405200")
			}
		case "eth_call":
			callObj := rpcReq.Params[0].(map[string]any)
			to := common.HexToAddress(callObj["to"].(string))
			data := strings.TrimPrefix(callObj["data"].(string), "0x")
			if to == pqLockedAddr {
				switch data {
				case getCfgSel:
					out, _ := acctABI.Methods["getAccountConfig"].Outputs.Pack(
						pqaccount.AlgMLDSA65, pqaccount.AlgSLHDSASHA2192s, true, uint64(3),
						[32]byte(pkHash1), [32]byte(pkHash2), [32]byte(keyHash1), [32]byte(keyHash2),
					)
					reply("0x" + hex.EncodeToString(out))
				case curBundleSel:
					reply(hybBundle.Hex())
				case pvSel:
					out, _ := acctABI.Methods["proofVerifier"].Outputs.Pack(pqaccount.CanonicalAdapterAddr)
					reply("0x" + hex.EncodeToString(out))
				case foSel:
					out, _ := acctABI.Methods["frameOps"].Outputs.Pack(pqaccount.CanonicalFrameOpsAddr)
					reply("0x" + hex.EncodeToString(out))
				default:
					replyRevert()
				}
				return
			}
			if to == nativePQAddr {
				switch data {
				case getCfgSel:
					out, _ := acctABI.Methods["getAccountConfig"].Outputs.Pack(
						pqaccount.AlgMLDSA44, uint16(0), false, uint64(1),
						[32]byte(pkHash1), [32]byte(pqaccount.EmptyBytesHash), [32]byte(singleKeyHash), [32]byte{},
					)
					reply("0x" + hex.EncodeToString(out))
				case curBundleSel:
					reply(singleBundle.Hex())
				case pvSel:
					out, _ := acctABI.Methods["proofVerifier"].Outputs.Pack(pqaccount.CanonicalAdapterAddr)
					reply("0x" + hex.EncodeToString(out))
				case foSel:
					out, _ := acctABI.Methods["frameOps"].Outputs.Pack(pqaccount.CanonicalFrameOpsAddr)
					reply("0x" + hex.EncodeToString(out))
				default:
					replyRevert()
				}
				return
			}
			replyRevert()
		default:
			t.Fatalf("unexpected RPC method %s", rpcReq.Method)
		}
	}))
	defer srv.Close()

	checkState := func(addrStr, wantState string) map[string]any {
		out, errStr, err := execPQAccountCLI(t, "json", "--endpoint", srv.URL, "info", addrStr)
		r.NoError(err)
		r.Empty(errStr)
		env := mustDecodeJSONEnvelope(t, out)
		r.Equal("result", env.MessageType)
		m := env.Message
		r.Equal(wantState, m["account_state"])
		return m
	}

	checkState(legacyAddr.Hex(), pqaccount.AccountStateLegacyEOA)

	m7702 := checkState(eip7702Addr.Hex(), pqaccount.AccountStateEIP7702EOA)
	r.Equal("0xef0100", m7702["delegation_prefix"])
	r.Equal(custom7702Target.Hex(), m7702["delegation_target"])
	r.Equal(false, m7702["canonical_singleton"])

	// Query PQ_LOCKED_EOA using its bech32 io1... address!
	pqLockedIo, err := address.FromBytes(pqLockedAddr.Bytes())
	r.NoError(err)
	mLocked := checkState(pqLockedIo.String(), pqaccount.AccountStatePQLockedEOA)
	r.Equal("0xef0101", mLocked["delegation_prefix"])
	r.Equal(pqaccount.CanonicalSingletonAddr.Hex(), mLocked["delegation_target"])
	r.Equal(true, mLocked["canonical_singleton"])
	r.Equal("ML-DSA-65", mLocked["primary_scheme"])
	r.Equal("SLH-DSA-SHA2-192s", mLocked["secondary_scheme"])
	r.Equal(float64(3), mLocked["key_nonce"])
	r.Equal(hybBundle.Hex(), mLocked["bundle_hash"])

	mNative := checkState(nativePQAddr.Hex(), pqaccount.AccountStateNativePQContract)
	r.Equal("ML-DSA-44", mNative["primary_scheme"])
	r.Equal(false, mNative["is_hybrid"])
	r.Equal(singleBundle.Hex(), mNative["bundle_hash"])

	checkState(otherContractAddr.Hex(), pqaccount.AccountStateOtherContract)
}

// TestOfflineTransactionSigningAndFrameDecoding exercises offline transaction
// construction and RLP/ABI structural verification across create, upgrade, send,
// rotate (all 4 transitions), bump-nonce, and recover-anchor, plus root ioctl JSON envelope handling.
func TestOfflineTransactionSigningAndFrameDecoding(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()
	pwFile := writePasswordFile(t, dir, "pw.txt", "offline-test-pw")

	ml65A, ml65Spec, ml65PubA := writeTestPQKeyFile(t, dir, "ml65_a.json", "ML-DSA-65", "offline-test-pw")
	ml87B, _, _ := writeTestPQKeyFile(t, dir, "ml87_b.json", "ML-DSA-87", "offline-test-pw")
	slh192A, slh192Spec, slh192PubA := writeTestPQKeyFile(t, dir, "slh192_a.json", "SLH-DSA-SHA2-192s", "offline-test-pw")
	slh192B, _, _ := writeTestPQKeyFile(t, dir, "slh192_b.json", "SLH-DSA-SHA2-192s", "offline-test-pw")
	eoaKeyPath, _, eoaAddr := writeECDSAKeyHexFile(t, dir, "eoa.hex")
	payerKeyPath, _, payerAddr := writeECDSAWeb3KeystoreFile(t, dir, "offline-test-pw")

	decodeFrameTx := func(rawHex string) *types.Transaction {
		rawBytes, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(rawHex), "0x"))
		r.NoError(err)
		r.Equal(byte(types.FrameTxType), rawBytes[0])
		var tx types.Transaction
		r.NoError(tx.UnmarshalBinary(rawBytes))
		r.Equal(uint8(types.FrameTxType), tx.Type())
		return &tx
	}

	// 1. Offline upgrade (EOA -> 0xef0101 || IoTeXPQAccount, sponsored by Web3 keystore ECDSA payer + --expiry).
	upgOut, upgErr, err := execPQAccountCLI(t, "json",
		"upgrade",
		"--ecdsa-key", eoaKeyPath,
		"--keyfile", ml65A,
		"--password-file", pwFile,
		"--payer-ecdsa-key", payerKeyPath,
		"--payer-ecdsa-password-file", pwFile,
		"--offline",
		"--chain-id", "4689",
		"--nonce", "7",
		"--deadline-block", "500",
		"--expiry", "1900000000",
	)
	r.NoError(err)
	r.Empty(upgErr)
	upgRes := mustDecodeJSONEnvelope(t, upgOut).Message
	r.Equal(eoaAddr.Hex(), upgRes["account"])
	r.Equal(payerAddr.Hex(), upgRes["payer"])
	upgTx := decodeFrameTx(upgRes["raw_tx"].(string))
	r.Equal(uint64(7), upgTx.Nonce())
	frames := upgTx.Frames()
	// 2 PROOF frames (sender 0x81a1 + payer 0x81a1) + 3 VERIFY frames (sender ApproveExecution, payer ApprovePayment, ExpiryVerifier) + 2 SENDER frames (SET_DELEGATE + initializeSingle)
	r.Len(frames, 7)
	r.Equal(uint64(types.ModeProof), frames[0].Mode)
	r.Equal(uint64(types.ModeProof), frames[1].Mode)
	r.Equal(uint64(types.ModeVerify), frames[2].Mode)
	r.Equal(uint64(types.ApproveExecution), frames[2].Flags)
	r.Equal(uint64(types.ModeVerify), frames[3].Mode)
	r.Equal(uint64(types.ApprovePayment), frames[3].Flags)
	r.Equal(payerAddr, *frames[3].Target)
	r.Equal(uint64(types.ModeVerify), frames[4].Mode)
	r.Equal(pqaccount.FrameTxExpiryVerifierAddr, *frames[4].Target)
	r.Equal(uint64(1900000000), binary.BigEndian.Uint64(frames[4].Data))
	r.Equal(uint64(types.ModeSender), frames[5].Mode)
	r.Equal(uint64(types.AtomicBatchFlag), frames[5].Flags)
	r.Equal(pqaccount.BuildSetDelegateCalldata(pqaccount.CanonicalSingletonAddr), frames[5].Data)
	r.Equal(uint64(types.ModeSender), frames[6].Mode)
	r.Equal(uint64(0), frames[6].Flags, "AtomicBatchFlag must not be set on last frame")

	// Verify 0x81a1 secp256k1 signature recovery for both sender and external payer!
	sigHash := common.HexToHash(upgRes["sig_hash"].(string))
	for i, wantSigner := range []common.Address{eoaAddr, payerAddr} {
		var sig65 [65]byte
		copy(sig65[:64], frames[i].Data[65:129])
		sig65[64] = frames[i].Data[64]
		pub, recErr := crypto.SigToPub(sigHash.Bytes(), sig65[:])
		r.NoError(recErr)
		r.Equal(wantSigner, crypto.PubkeyToAddress(*pub))
	}

	// 2. Offline send (--raw-only and JSON multi-call atomic batch from 2-of-2 hybrid PQ account).
	recip1 := "0x000000000000000000000000000000000000b0b1"
	recip2 := "0x000000000000000000000000000000000000b0b2"
	rawSend, sendErr, err := execPQAccountCLI(t, "",
		"send",
		"--from", eoaAddr.Hex(),
		"--primary-keyfile", ml65A,
		"--secondary-keyfile", slh192A,
		"--password-file", pwFile,
		"--call", fmt.Sprintf("%s:1000:0x", recip1),
		"--call", fmt.Sprintf("%s:0:0x12345678", recip2),
		"--offline",
		"--raw-only",
		"--chain-id", "4689",
		"--nonce", "8",
	)
	r.NoError(err)
	r.Empty(sendErr)
	r.True(strings.HasPrefix(strings.TrimSpace(rawSend), "0x06"))
	_ = decodeFrameTx(rawSend)

	jsonSendOut, jsonSendErr, err := execPQAccountCLI(t, "json",
		"send",
		"--from", eoaAddr.Hex(),
		"--primary-keyfile", ml65A,
		"--secondary-keyfile", slh192A,
		"--password-file", pwFile,
		"--call", fmt.Sprintf("%s:1000:0x", recip1),
		"--call", fmt.Sprintf("%s:0:0x12345678", recip2),
		"--offline",
		"--chain-id", "4689",
		"--nonce", "8",
	)
	r.NoError(err)
	r.Empty(jsonSendErr)
	sendMap := mustDecodeJSONEnvelope(t, jsonSendOut).Message
	sendSigHash := common.HexToHash(sendMap["sig_hash"].(string))
	sendTx := decodeFrameTx(sendMap["raw_tx"].(string))
	sendFrames := sendTx.Frames()
	// 2 PQ PROOF frames + 1 validateFrame VERIFY frame + 2 SENDER frames
	r.Len(sendFrames, 5)
	r.Equal(pqaccount.CanonicalAdapterAddr, *sendFrames[0].Target)
	r.Equal(pqaccount.CanonicalAdapterAddr, *sendFrames[1].Target)
	r.Equal(uint64(types.AtomicBatchFlag), sendFrames[3].Flags)
	r.Equal(uint64(0), sendFrames[4].Flags)
	// Verify both PQ PROOF frame signatures cryptographically!
	for i, tc := range []struct {
		spec pqaccount.AccountSchemeSpec
		pub  []byte
	}{
		{ml65Spec, ml65PubA},
		{slh192Spec, slh192PubA},
	} {
		fd := sendFrames[i].Data
		pkLen := int(binary.BigEndian.Uint16(fd[66:68]))
		sigOff := 68 + pkLen + 4
		r.NoError(tc.spec.Verify(tc.pub, sendSigHash.Bytes(), []byte(pqaccount.CtxFrameTx), fd[sigOff:]))
	}

	// 3. Offline create (PQ sponsor Type 0x06 FrameTx).
	createOut, _, err := execPQAccountCLI(t, "json",
		"create",
		"--primary-keyfile", ml65A,
		"--secondary-keyfile", slh192A,
		"--password-file", pwFile,
		"--lock-hybrid",
		"--sponsor-pq-account", eoaAddr.Hex(),
		"--sponsor-pq-keyfile", ml65A,
		"--sponsor-pq-password-file", pwFile,
		"--offline",
		"--chain-id", "4689",
		"--nonce", "9",
		"--deadline-block", "600",
	)
	r.NoError(err)
	createMap := mustDecodeJSONEnvelope(t, createOut).Message
	r.Equal("0x06", createMap["tx_type"])
	_ = decodeFrameTx(createMap["raw_tx"].(string))

	// 4. Offline rotate (all 4 transitions: single->single, single->hybrid, hybrid->hybrid, hybrid->single).
	for _, tc := range []struct {
		name   string
		args   []string
		wantOp string
	}{
		{
			name:   "rotateKey",
			args:   []string{"--current-keyfile", ml65A, "--new-keyfile", ml87B},
			wantOp: "rotate_key",
		},
		{
			name:   "upgradeToHybridBundle",
			args:   []string{"--current-keyfile", ml65A, "--new-primary-keyfile", ml87B, "--new-secondary-keyfile", slh192A, "--lock-hybrid"},
			wantOp: "upgrade_to_hybrid_bundle",
		},
		{
			name:   "rotateHybridBundle",
			args:   []string{"--current-primary-keyfile", ml65A, "--current-secondary-keyfile", slh192A, "--new-primary-keyfile", ml87B, "--new-secondary-keyfile", slh192B, "--currently-locked"},
			wantOp: "rotate_hybrid_bundle",
		},
		{
			name:   "downgradeToSingleKey",
			args:   []string{"--current-primary-keyfile", ml65A, "--current-secondary-keyfile", slh192A, "--new-keyfile", ml87B},
			wantOp: "downgrade_to_single_key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseArgs := []string{
				"rotate",
				"--account", eoaAddr.Hex(),
				"--password-file", pwFile,
				"--offline",
				"--chain-id", "4689",
				"--nonce", "10",
				"--key-nonce", "2",
				"--deadline-block", "700",
			}
			rotOut, rotErr, err := execPQAccountCLI(t, "json", append(baseArgs, tc.args...)...)
			r.NoError(err)
			r.Empty(rotErr)
			rotMap := mustDecodeJSONEnvelope(t, rotOut).Message
			r.Equal(tc.wantOp, rotMap["operation"])
			_ = decodeFrameTx(rotMap["raw_tx"].(string))
		})
	}

	// 5. Offline bump-nonce.
	bumpOut, bumpErr, err := execPQAccountCLI(t, "json",
		"bump-nonce",
		"--account", eoaAddr.Hex(),
		"--keyfile", ml65A,
		"--password-file", pwFile,
		"--offline",
		"--chain-id", "4689",
		"--nonce", "11",
	)
	r.NoError(err)
	r.Empty(bumpErr)
	bumpMap := mustDecodeJSONEnvelope(t, bumpOut).Message
	r.Equal("bump_key_nonce", bumpMap["operation"])
	_ = decodeFrameTx(bumpMap["raw_tx"].(string))

	// 6. Offline recover-anchor (using --current-primary-scheme + --current-primary-pubkey-hash without needing lost primary keyfile!).
	ml65PkHash := crypto.Keccak256Hash(ml65PubA)
	recOut, recErr, err := execPQAccountCLI(t, "json",
		"recover-anchor",
		"--account", eoaAddr.Hex(),
		"--anchor-keyfile", slh192A,
		"--current-primary-scheme", "ML-DSA-65",
		"--current-primary-pubkey-hash", ml65PkHash.Hex(),
		"--new-primary-keyfile", ml87B,
		"--new-secondary-keyfile", slh192B,
		"--lock-hybrid",
		"--password-file", pwFile,
		"--sponsor-ecdsa-key", eoaKeyPath,
		"--offline",
		"--chain-id", "4689",
		"--nonce", "12",
		"--key-nonce", "3",
		"--deadline-block", "800",
	)
	r.NoError(err)
	r.Empty(recErr)
	recMap := mustDecodeJSONEnvelope(t, recOut).Message
	r.Equal("recover_disabled_lattice_hybrid", recMap["operation"])
	r.Equal("0x06", recMap["tx_type"])
	_ = decodeFrameTx(recMap["raw_tx"].(string))

	// Also test emergency single-anchor fallback calldata-only mode.
	recFallbackOut, _, err := execPQAccountCLI(t, "json",
		"recover-anchor",
		"--account", eoaAddr.Hex(),
		"--anchor-keyfile", slh192A,
		"--current-primary-keyfile", ml65A,
		"--new-keyfile", slh192B,
		"--password-file", pwFile,
		"--offline",
		"--chain-id", "4689",
		"--key-nonce", "3",
		"--deadline-block", "800",
	)
	r.NoError(err)
	recFallbackMap := mustDecodeJSONEnvelope(t, recFallbackOut).Message
	r.Equal("recover_disabled_lattice_to_anchor", recFallbackMap["operation"])
	r.Equal("calldata_only", recFallbackMap["tx_type"])

	// 7. Root `ioctl -o json pqaccount ...` single-envelope test across success and error paths.
	prevFmt := output.Format
	t.Cleanup(func() { output.Format = prevFmt })
	rootCmd := cmd.NewIoctl()
	var rootOut, rootErr bytes.Buffer
	rootCmd.SetOut(&rootOut)
	rootCmd.SetErr(&rootErr)
	rootCmd.SetArgs([]string{"-o", "json", "pqaccount", "predict", "--keyfile", ml65A})
	r.NoError(rootCmd.Execute())
	r.Empty(rootErr.String())
	r.Equal("result", mustDecodeJSONEnvelope(t, rootOut.String()).MessageType)

	rootOut.Reset()
	rootErr.Reset()
	rootCmdErr := cmd.NewIoctl()
	rootCmdErr.SetOut(&rootOut)
	rootCmdErr.SetErr(&rootErr)
	rootCmdErr.SetArgs([]string{"-o", "json", "pqaccount", "send", "--from", eoaAddr.Hex()})
	r.Error(rootCmdErr.Execute())
	r.Empty(rootErr.String())
	r.Equal("error", mustDecodeJSONEnvelope(t, rootOut.String()).MessageType)
}
