// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"fmt"
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"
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

	r.Empty(checkEVMChainIDMismatch(1, 4689))
	r.Empty(checkEVMChainIDMismatch(99, 12345))
	warn := checkEVMChainIDMismatch(1, 4690)
	r.Contains(warn, "WARNING")
	r.Contains(warn, "4690")
	r.Contains(warn, "4689")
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

func TestSignAuthRequiresConfirmation(t *testing.T) {
	r := require.New(t)

	origNonInteractive := output.NonInteractive
	output.NonInteractive = true
	t.Cleanup(func() { output.NonInteractive = origNonInteractive })

	setEVMChainIDFlag(t, 4689)

	cmd := &cobra.Command{Use: "test"}
	_yesFlag.RegisterCommand(cmd)
	_signerFlag.RegisterCommand(cmd)
	_signAuthNonceFlag.RegisterCommand(cmd)
	r.NoError(cmd.Flags().Set("signer", "io1cjh35tq9k8fu0gqcsat4px7yr8trh75c95hc5r"))
	r.NoError(cmd.Flags().Set("nonce", "1"))
	t.Cleanup(func() {
		_yesFlag.RegisterCommand(&cobra.Command{Use: "cleanup"})
		_signerFlag.RegisterCommand(&cobra.Command{Use: "cleanup"})
		_signAuthNonceFlag.RegisterCommand(&cobra.Command{Use: "cleanup"})
	})

	err := signAuth([]string{"0x000000000000000000000000000000000000dEaD"})
	r.Error(err)
	r.Contains(err.Error(), "use -y flag to skip confirmation")
}
