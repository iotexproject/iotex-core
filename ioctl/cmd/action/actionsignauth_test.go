// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

func TestResolveEVMChainIDWithSource(t *testing.T) {
	r := require.New(t)

	t.Run("flag source", func(t *testing.T) {
		setEVMChainIDFlag(t, 4689)
		id, src, err := resolveEVMChainIDWithSource(1, func() (uint64, error) { return 9999, nil })
		r.NoError(err)
		r.Equal(uint64(4689), id)
		r.Equal(evmChainIDSourceFlag, src)
	})

	t.Run("rpc source", func(t *testing.T) {
		setEVMChainIDFlag(t, 0)
		id, src, err := resolveEVMChainIDWithSource(1, func() (uint64, error) { return 4689, nil })
		r.NoError(err)
		r.Equal(uint64(4689), id)
		r.Equal(evmChainIDSourceRPC, src)
	})

	t.Run("fallback source", func(t *testing.T) {
		setEVMChainIDFlag(t, 0)
		id, src, err := resolveEVMChainIDWithSource(2, func() (uint64, error) { return 0, fmt.Errorf("offline") })
		r.NoError(err)
		r.Equal(uint64(4690), id)
		r.Equal(evmChainIDSourceFallback, src)
	})
}

func TestCheckEVMChainIDMismatch(t *testing.T) {
	r := require.New(t)

	r.NoError(checkEVMChainIDMismatch(1, 4689))
	r.NoError(checkEVMChainIDMismatch(99, 12345))
	err := checkEVMChainIDMismatch(1, 4690)
	r.Error(err)
	r.Contains(err.Error(), "4690")
	r.Contains(err.Error(), "4689")
}

func TestParseDecimalsResultAndConfirmNote(t *testing.T) {
	r := require.New(t)

	cases := []struct {
		name    string
		hex     string
		want    uint8
		wantErr bool
	}{
		{"empty defaults to 0", "", 0, false},
		{"18 decimals", strings.Repeat("0", 62) + "12", 18, false},
		{"128 unsigned uint8", strings.Repeat("0", 62) + "80", 128, false},
		{"255 max uint8", strings.Repeat("0", 62) + "ff", 255, false},
		{"0x prefix accepted", "0x" + strings.Repeat("0", 62) + "06", 6, false},
		{"short hex rejected", "12", 0, true},
		{"high byte non-zero rejected", strings.Repeat("0", 60) + "0100", 0, true},
		{"invalid hex rejected", "zz", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDecimalsResult(tc.hex)
			if tc.wantErr {
				r.Error(err)
			} else {
				r.NoError(err)
				r.Equal(tc.want, got)
			}
		})
	}

	contractAddr, err := address.FromString("io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng")
	r.NoError(err)
	note := formatXrc20ConfirmNote("transfer", contractAddr, "1.5", 18, big.NewInt(1500000000000000000))
	r.Contains(note, "resolved decimals: 18")
	r.Contains(note, "raw base units: 1500000000000000000")
}

func TestPrintActionProtoSanitizesUnknownCore(t *testing.T) {
	r := require.New(t)
	sk, err := crypto.GenerateKey()
	r.NoError(err)
	defer sk.Zero()

	act := &iotextypes.Action{
		Core: &iotextypes.ActionCore{
			Version:  1,
			Nonce:    1,
			GasLimit: 10000,
			GasPrice: "1000000000000",
			Action: &iotextypes.ActionCore_StakeCreate{
				StakeCreate: &iotextypes.StakeCreate{
					CandidateName: "evil\x1b[31mname",
					StakedAmount:  "100",
					Payload:       []byte("\x1b]0;pwn\x07"),
				},
			},
		},
		SenderPubKey: sk.PublicKey().Bytes(),
		Signature:    []byte{0x01, 0x02},
	}

	out, err := printActionProto(act)
	r.NoError(err)
	r.Contains(out, "rawActionCore: ")
	r.NotContains(out, "\x1b")
	r.NotContains(out, "\x07")
}

func TestFormatSignAuthSummary(t *testing.T) {
	r := require.New(t)
	delegate := common.HexToAddress("0x000000000000000000000000000000000000dEaD")

	summary := formatSignAuthSummary("io1test", delegate, 7, 4690, evmChainIDSourceRPC, 1)
	r.Contains(summary, "io1test")
	r.Contains(summary, delegate.Hex())
	r.Contains(summary, "nonce: 7")
	r.Contains(summary, "evmChainID: 4690")
	r.Contains(summary, evmChainIDSourceRPC)
	r.Contains(summary, "iotexChainID: 1")
	r.Contains(summary, "WARNING")
}

func TestEVMChainIDToNetworkID(t *testing.T) {
	r := require.New(t)

	got, err := evmChainIDToNetworkID(4689)
	r.NoError(err)
	r.Equal(uint32(4689), got)

	got, err = evmChainIDToNetworkID(math.MaxUint32)
	r.NoError(err)
	r.Equal(uint32(math.MaxUint32), got)

	_, err = evmChainIDToNetworkID(uint64(math.MaxUint32) + 1)
	r.Error(err)
	r.Contains(err.Error(), "exceeds maximum supported uint32")
}

func setupSignAuthFlags(t *testing.T, chainID uint64, signer, nonce string) {
	t.Helper()
	r := require.New(t)
	setEVMChainIDFlag(t, chainID)

	cmd := &cobra.Command{Use: "test"}
	_yesFlag.RegisterCommand(cmd)
	_signerFlag.RegisterCommand(cmd)
	_signAuthNonceFlag.RegisterCommand(cmd)
	r.NoError(cmd.Flags().Set("signer", signer))
	r.NoError(cmd.Flags().Set("nonce", nonce))
	t.Cleanup(func() {
		_yesFlag.RegisterCommand(&cobra.Command{Use: "cleanup"})
		_signerFlag.RegisterCommand(&cobra.Command{Use: "cleanup"})
		_signAuthNonceFlag.RegisterCommand(&cobra.Command{Use: "cleanup"})
	})
}

func TestSignAuthRequiresConfirmation(t *testing.T) {
	r := require.New(t)

	origNonInteractive := output.NonInteractive
	output.NonInteractive = true
	t.Cleanup(func() { output.NonInteractive = origNonInteractive })

	setupSignAuthFlags(t, 4689, "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r", "1")

	err := signAuth([]string{"0x000000000000000000000000000000000000dEaD"})
	r.Error(err)
	r.Contains(err.Error(), "use -y flag to skip confirmation")
}

func TestSignAuthConfirmationWritesToStderrNotStdout(t *testing.T) {
	r := require.New(t)

	origNonInteractive := output.NonInteractive
	origFormat := output.Format
	origStdin, origStdout, origStderr := os.Stdin, os.Stdout, os.Stderr
	output.NonInteractive = false
	output.Format = ""
	t.Cleanup(func() {
		output.NonInteractive = origNonInteractive
		output.Format = origFormat
		os.Stdin, os.Stdout, os.Stderr = origStdin, origStdout, origStderr
	})

	stdinR, stdinW, err := os.Pipe()
	r.NoError(err)
	_, err = stdinW.WriteString("no\n")
	r.NoError(err)
	r.NoError(stdinW.Close())
	os.Stdin = stdinR
	t.Cleanup(func() { _ = stdinR.Close() })

	stdoutR, stdoutW, err := os.Pipe()
	r.NoError(err)
	stderrR, stderrW, err := os.Pipe()
	r.NoError(err)
	os.Stdout = stdoutW
	os.Stderr = stderrW

	setupSignAuthFlags(t, 4689, "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r", "1")

	err = signAuth([]string{"0x000000000000000000000000000000000000dEaD"})
	r.NoError(stdoutW.Close())
	r.NoError(stderrW.Close())
	r.NoError(err)

	outBytes, err := io.ReadAll(stdoutR)
	r.NoError(err)
	errBytes, err := io.ReadAll(stderrR)
	r.NoError(err)
	r.NoError(stdoutR.Close())
	r.NoError(stderrR.Close())

	r.Empty(string(outBytes), "confirmation prompt must not be written to stdout")
	r.Contains(string(errBytes), "EIP-7702 SetCode authorization")
	r.Contains(string(errBytes), "Please confirm signing")
}
