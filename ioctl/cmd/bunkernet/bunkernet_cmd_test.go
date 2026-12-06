// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
)

func runBunkerNetCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return util.ExecuteCmd(NewBunkerNetCmd(), args...)
}

func TestBunkerNetCLIOfflineAndJSON(t *testing.T) {
	r := require.New(t)
	origFmt := output.Format
	defer func() { output.Format = origFmt }()

	hashELF := filepath.Clean("../../../pkg/rv64im/testdata/canary_hash.bin")
	output.Format = "json"

	out, err := runBunkerNetCLI(t,
		"test-sandbox",
		"--elf", hashELF,
		"--witness-mode", "collision",
		"--input", "0x68656c6c6f",
		"--offline",
	)
	r.NoError(err)

	var env struct {
		MessageType string                  `json:"messageType"`
		Message     bncli.SandboxTestReport `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &env))
	r.Equal("result", env.MessageType)
	r.Equal("OFFLINE_CALLDATA", env.Message.Status)
	r.Len(env.Message.OfflineCalls, 2)

	// publish-cipher --offline
	out, err = runBunkerNetCLI(t,
		"publish-cipher",
		"--elf", hashELF,
		"--witness-mode", "collision",
		"--corpus-uri", "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		"--offline",
	)
	r.NoError(err)
	var pubEnv struct {
		MessageType string                    `json:"messageType"`
		Message     bncli.PublishCipherResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &pubEnv))
	r.Equal("registerArenaScheme", pubEnv.Message.Action.Method)
	r.Equal(bn.AddrCipherRegistry.Hex(), pubEnv.Message.Action.ContractEVM)
	r.True(pubEnv.Message.Action.Offline)

	// back-shield / back-sword / submit-break / release-award / claim-credit --offline
	output.Format = ""
	out, err = runBunkerNetCLI(t, "back-shield", "--vault-id", "1", "--amount", "250", "--offline")
	r.NoError(err)
	r.Contains(out, "BunkerNet Pool Stake (shield)")

	out, err = runBunkerNetCLI(t, "back-sword", "--vault-id", "1", "--amount", "300", "--offline")
	r.NoError(err)
	r.Contains(out, "BunkerNet Pool Stake (sword)")

	out, err = runBunkerNetCLI(t, "submit-break", "--vault-id", "1", "--fee", "10", "--collision-a", "0x61", "--collision-b", "0x62", "--offline")
	r.NoError(err)
	r.Contains(out, "jackpot=+4 IOTX")
	r.Contains(out, "shieldYield=+4 IOTX")
	r.Contains(out, "burned(0x000000000000000000000000000000000000dEaD)=2 IOTX")

	out, err = runBunkerNetCLI(t, "release-award", "--vault-id", "1", "--offline")
	r.NoError(err)
	r.Contains(out, "BunkerNet releaseAward")

	out, err = runBunkerNetCLI(t, "claim-credit", "--offline")
	r.NoError(err)
	r.Contains(out, "BunkerNet claimCredit")
}

func TestBunkerNetCLIEndToEndWithMockBackend(t *testing.T) {
	r := require.New(t)
	origFactory := clientFactory
	origFmt := output.Format
	defer func() {
		clientFactory = origFactory
		output.Format = origFmt
	}()

	creator := common.HexToAddress("0xcafe")
	challenger := common.HexToAddress("0xbeef")
	backend := bncli.NewLocalBackend(creator, 200000)
	backend.Balances[challenger] = new(big.Int).Set(bn.MinBountyStake)

	clientFactory = func(bool) (bncli.Client, error) {
		return backend, nil
	}

	hashELF := filepath.Clean("../../../pkg/rv64im/testdata/canary_hash.bin")
	output.Format = ""

	// 1. test-sandbox via 0x67000C
	out, err := runBunkerNetCLI(t,
		"test-sandbox",
		"--elf", hashELF,
		"--witness-mode", "collision",
		"--input", "0x496f546558",
	)
	r.NoError(err)
	r.Contains(out, "SELF_TEST_READY")

	// 2. publish-cipher
	out, err = runBunkerNetCLI(t,
		"publish-cipher",
		"--elf", hashELF,
		"--witness-mode", "collision",
		"--corpus-uri", "sha256:2222222222222222222222222222222222222222222222222222222222222222",
		"-y",
	)
	r.NoError(err)
	r.Contains(out, "SchemeID : 32768")

	// 3. create-vault reserve -> advance 25 -> create-vault create
	seedHex := bncli.EncodeHex([]byte("IoTeX-Canary-Input-Block-0000001"))
	out, err = runBunkerNetCLI(t,
		"create-vault",
		"--phase", "reserve",
		"--scheme-id", "32768",
		"--witness-mode", "collision",
		"--creator", creator.Hex(),
		"--seed", seedHex,
		"--duration", "1036900",
	)
	r.NoError(err)
	r.Contains(out, "AnchorBlock   : 124")

	backend.AdvanceBlocks(25)

	output.Format = "json"
	out, err = runBunkerNetCLI(t,
		"create-vault",
		"--phase", "create",
		"--scheme-id", "32768",
		"--witness-mode", "collision",
		"--creator", creator.Hex(),
		"--anchor", "124",
		"--lock-until", "1037000",
		"--bounty", "10000",
		"--seed", seedHex,
		"--corpus-uri", "sha256:2222222222222222222222222222222222222222222222222222222222222222",
	)
	r.NoError(err)
	var cvEnv struct {
		Message bncli.CreateVaultResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &cvEnv))
	r.Equal(uint64(1), cvEnv.Message.VaultID)

	// 4. back-shield & back-sword
	output.Format = ""
	_, err = runBunkerNetCLI(t, "back-shield", "--vault-id", "1", "--amount", "50")
	r.NoError(err)

	backend.Caller = challenger
	_, err = runBunkerNetCLI(t, "back-sword", "--vault-id", "1", "--amount", "75")
	r.NoError(err)
	backend.AdvanceBlocks(1)

	// 5a. Mismatched online --challenger override must be rejected.
	output.Format = ""
	_, err = runBunkerNetCLI(t,
		"commit-break",
		"--vault-id", "1",
		"--challenger", "0x0000000000000000000000000000000000001111",
		"--proof", "0x1234",
	)
	r.Error(err)

	// 5. commit-break
	colA := []byte("IoTeX-Canary-Input-Block-0000001")
	colB := bytes.Repeat(colA, 3)
	output.Format = "json"
	out, err = runBunkerNetCLI(t,
		"commit-break",
		"--vault-id", "1",
		"--challenger", challenger.Hex(),
		"--collision-a", bncli.EncodeHex(colA),
		"--collision-b", bncli.EncodeHex(colB),
	)
	r.NoError(err)
	var cbEnv struct {
		Message bncli.CommitBreakResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &cbEnv))
	r.Equal(uint64(1), cbEnv.Message.CommitID)
	r.Equal("100", cbEnv.Message.BondIOTX)

	// 6. advance 24 blocks -> reveal-break
	backend.AdvanceBlocks(24)
	output.Format = ""
	_, err = runBunkerNetCLI(t,
		"reveal-break",
		"--vault-id", "1",
		"--commit-id", "1",
		"--salt", cbEnv.Message.Salt,
		"--collision-a", bncli.EncodeHex(colA),
		"--collision-b", bncli.EncodeHex(colB),
	)
	r.NoError(err)

	// 7. status (text and JSON)
	out, err = runBunkerNetCLI(t, "status", "--scheme-id", "32768", "--vault-id", "1", "--account", challenger.Hex())
	r.NoError(err)
	r.Contains(out, "Tier3Quarantined (quarantined=true)")
	r.Contains(out, "Status             : Broken")

	output.Format = "json"
	out, err = runBunkerNetCLI(t, "status", "--scheme-id", "32768", "--vault-id", "1", "--account", challenger.Hex())
	r.NoError(err)
	var stEnv struct {
		MessageType string             `json:"messageType"`
		Message     bncli.StatusReport `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &stEnv))
	r.Equal("result", stEnv.MessageType)
	r.True(stEnv.Message.Scheme.Quarantined)
	r.Equal("Broken", stEnv.Message.Vault.Status)
	r.Equal("100", stEnv.Message.PendingCreditIOTX)
}

func TestBunkerNetCLIWithABCTemplateBinary(t *testing.T) {
	abcPath := filepath.Clean("../../../sdk/bunkernet-supplier-template/testdata/abc.bin")
	_, err := os.Stat(abcPath)
	require.NoError(t, err)

	r := require.New(t)
	origFactory := clientFactory
	origFmt := output.Format
	defer func() {
		clientFactory = origFactory
		output.Format = origFmt
	}()

	creator := common.HexToAddress("0xcafe")
	challenger := common.HexToAddress("0xbeef")
	backend := bncli.NewLocalBackend(creator, 200000)
	backend.Balances[challenger] = new(big.Int).Set(bn.MinBountyStake)
	clientFactory = func(bool) (bncli.Client, error) {
		return backend, nil
	}

	secret := []byte("bunkernet-abc-demo-secret-key-01")
	pk := account.ABCPublicKey(secret)
	digest := sha256.Sum256([]byte("hello-bunkernet-abc"))
	sig := account.ABCSign(secret, digest)

	// 1. Local sandbox test
	output.Format = ""
	out, err := runBunkerNetCLI(t,
		"test-sandbox",
		"--local",
		"--elf", abcPath,
		"--digest", bncli.EncodeHex(digest[:]),
		"--pubkey", bncli.EncodeHex(pk),
		"--sig", bncli.EncodeHex(sig),
	)
	r.NoError(err)
	r.Contains(out, "SELF_TEST_READY")

	// 2. Publish cipher via CLI
	output.Format = "json"
	out, err = runBunkerNetCLI(t,
		"publish-cipher",
		"--elf", abcPath,
		"--pubkey-size", strconv.Itoa(account.ABCPubKeySize),
		"--sig-size", strconv.Itoa(account.ABCSigSize),
		"--witness-mode", "forgery",
		"--pubkey", bncli.EncodeHex(pk),
		"--sig-a", bncli.EncodeHex(sig),
		"--digest", bncli.EncodeHex(digest[:]),
		"--corpus-uri", "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	)
	r.NoError(err)
	var pubEnv struct {
		Message bncli.PublishCipherResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &pubEnv))
	r.Equal(uint16(0x8000), pubEnv.Message.SchemeID)

	// 3. Reserve vault -> advance 25 -> digests -> create-vault (with dedicated OTS key)
	vaultSecret := []byte("bunkernet-abc-vault-secret-key-02")
	vaultPK := account.ABCPublicKey(vaultSecret)
	out, err = runBunkerNetCLI(t,
		"create-vault",
		"--phase", "reserve",
		"--scheme-id", strconv.Itoa(int(pubEnv.Message.SchemeID)),
		"--witness-mode", "forgery",
		"--creator", creator.Hex(),
		"--pubkey", bncli.EncodeHex(vaultPK),
		"--duration", "1036900",
	)
	r.NoError(err)
	var resEnv struct {
		Message bncli.CreateVaultResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &resEnv))

	backend.AdvanceBlocks(25)

	out, err = runBunkerNetCLI(t,
		"digests",
		"--scheme-id", strconv.Itoa(int(pubEnv.Message.SchemeID)),
		"--anchor", strconv.FormatUint(resEnv.Message.AnchorBlock, 10),
		"--pubkey", bncli.EncodeHex(vaultPK),
	)
	r.NoError(err)
	var digEnv struct {
		Message bncli.DigestsReport `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &digEnv))
	digA, err := bncli.DecodeHex32(digEnv.Message.SelfTestA)
	r.NoError(err)
	digB, err := bncli.DecodeHex32(digEnv.Message.SelfTestB)
	r.NoError(err)

	out, err = runBunkerNetCLI(t,
		"create-vault",
		"--phase", "create",
		"--scheme-id", strconv.Itoa(int(pubEnv.Message.SchemeID)),
		"--witness-mode", "forgery",
		"--creator", creator.Hex(),
		"--anchor", strconv.FormatUint(resEnv.Message.AnchorBlock, 10),
		"--lock-until", strconv.FormatUint(resEnv.Message.LockUntilBlock, 10),
		"--bounty", "10000",
		"--pubkey", bncli.EncodeHex(vaultPK),
		"--sig-a", bncli.EncodeHex(account.ABCSign(vaultSecret, digA)),
		"--sig-b", bncli.EncodeHex(account.ABCSign(vaultSecret, digB)),
		"--corpus-uri", "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	)
	r.NoError(err)
	var cvEnv struct {
		Message bncli.CreateVaultResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &cvEnv))
	r.Equal(uint64(1), cvEnv.Message.VaultID)

	// 4. Challenger attempts to forge without secret seed: submit-break returns BreakSucceeded=false.
	backend.Caller = challenger
	forgedGuess := bytes.Repeat([]byte{0x77}, account.ABCSigSize)
	out, err = runBunkerNetCLI(t,
		"submit-break",
		"--vault-id", "1",
		"--fee", "10",
		"--proof", bncli.EncodeHex(forgedGuess),
	)
	r.NoError(err)
	var ticketEnv struct {
		Message bncli.SubmitBreakResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &ticketEnv))
	r.False(ticketEnv.Message.BreakSucceeded)

	output.Format = ""
	out, err = runBunkerNetCLI(t, "status", "--vault-id", "1")
	r.NoError(err)
	r.Contains(out, "Status             : Active")
}
