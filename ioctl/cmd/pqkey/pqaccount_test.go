// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

func TestPQKey_AddressRegisterCalldataAndSignTx_SLHDSA(t *testing.T) {
	r := require.New(t)
	origFmt := output.Format
	output.Format = "json"
	defer func() { output.Format = origFmt }()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "slh192s.json")
	pwPath := filepath.Join(dir, "pw.txt")
	r.NoError(os.WriteFile(pwPath, []byte("test-pq-passphrase\n"), 0o600))

	opts := cmdOptions{
		scrypt: ScryptConfig{N: 1 << 12, R: 8, P: 1},
	}

	runCLI := func(args ...string) string {
		t.Helper()
		cmd := newPQKeyCmdWithOptions(opts)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		r.NoError(cmd.Execute(), "args=%v out=%s", args, out.String())
		return out.String()
	}

	// 1. Generate default SLH-DSA-SHA2-192s keyfile.
	runCLI("generate", "--out", keyPath, "--password-file", pwPath)

	// 2. Derive NATIVE_PQ 0x and io1 addresses.
	addrOut := runCLI("address", "--key", keyPath, "--evm-chain-id", "4689")
	var addrResp struct {
		Message addressResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(addrOut), &addrResp))
	r.Equal("SLH-DSA-SHA2-192s", addrResp.Message.Scheme)
	r.Equal("0x0012", addrResp.Message.AlgID)
	r.True(common.IsHexAddress(addrResp.Message.NativeAddress))
	r.True(strings.HasPrefix(addrResp.Message.IoAddress, "io1"))

	// Cross-check address derivation directly against evm helper.
	_, _, pubBytes, err := ReadKeyFile(keyPath)
	r.NoError(err)
	expectedBHash := evm.PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, pubBytes, 0, nil)
	expectedAddr := evm.DeriveNativePQAddress(4689, expectedBHash)
	r.Equal(expectedAddr.Hex(), addrResp.Message.NativeAddress)
	r.Equal(expectedBHash.Hex(), addrResp.Message.BundleHash)

	// 3. Build signed registerNativePQ calldata and verify ABI + SLH-DSA signature.
	calldataFile := filepath.Join(dir, "reg.hex")
	regOut := runCLI(
		"register-calldata",
		"--key", keyPath,
		"--deadline", "1000",
		"--evm-chain-id", "4689",
		"--password-file", pwPath,
		"--out", calldataFile,
	)
	var regResp struct {
		Message registerCalldataResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(regOut), &regResp))
	r.Equal(evm.PQKeyRegistryAddr.Hex(), regResp.Message.RegistryAddress)
	r.Equal(expectedAddr.Hex(), regResp.Message.NativeAddress)
	r.True(strings.HasPrefix(regResp.Message.Calldata, "0x"))

	calldataBytes, err := hex.DecodeString(strings.TrimPrefix(regResp.Message.Calldata, "0x"))
	r.NoError(err)
	regABI, err := abi.JSON(strings.NewReader(systemcontracts.PQKeyRegistryABI))
	r.NoError(err)
	method := regABI.Methods["registerNativePQ"]
	r.Equal(method.ID, calldataBytes[:4])
	args, err := method.Inputs.Unpack(calldataBytes[4:])
	r.NoError(err)
	r.Len(args, 4)
	r.Equal(uint16(pqcrypto.AlgSLHDSASHA2192s), args[0].(uint16))
	r.Equal(pubBytes, args[1].([]byte))
	r.Equal(uint64(1000), args[2].(uint64))
	sigBytes := args[3].([]byte)
	digest := evm.PQRegisterDigest(4689, evm.PQKeyRegistryAddr, expectedAddr, expectedBHash, false, true, 0, 1000)
	r.NoError(pqcrypto.Verify(pqcrypto.AlgSLHDSASHA2192s, pubBytes, digest.Bytes(), []byte(evm.PQDomainRegister), sigBytes))

	// 4. Sign a Type 0x05 transaction using DEFAULT --max-priority-fee (must be admissible >= 1 Rau)
	//    and verify raw EIP-2718 decode + stateless SLH-DSA verification.
	rawTxFile := filepath.Join(dir, "tx05.hex")
	recip := common.HexToAddress("0x1111111111111111111111111111111111111111")
	txOut := runCLI(
		"sign-tx",
		"--key", keyPath,
		"--nonce", "7",
		"--to", recip.Hex(),
		"--value", "123456789",
		"--gas-limit", "100000",
		"--max-fee", "2000000000000",
		"--evm-chain-id", "4689",
		"--password-file", pwPath,
		"--out", rawTxFile,
	)
	var txResp struct {
		Message signTxResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(txOut), &txResp))
	r.True(strings.HasPrefix(txResp.Message.RawTx, "0x05"))

	rawBytes, err := hex.DecodeString(strings.TrimPrefix(txResp.Message.RawTx, "0x"))
	r.NoError(err)
	decoded, err := action.DecodePQTx(rawBytes)
	r.NoError(err)
	r.Equal(uint64(4689), decoded.ChainID)
	r.Equal(uint64(7), decoded.Nonce)
	r.NotNil(decoded.To)
	r.Equal(recip, *decoded.To)
	r.Equal("123456789", decoded.Value.String())
	r.Equal("1", decoded.GasTipCap.String())
	r.Equal(uint16(pqcrypto.AlgSLHDSASHA2192s), decoded.PQAlgorithmID)
	r.NoError(decoded.VerifyStateless(4689))
	selp, err := action.NewPQSealedEnvelope(1, 4689, decoded)
	r.NoError(err)
	r.NoError(selp.SanityCheck())
}
