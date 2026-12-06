// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

// BunkerNetCmd represents the `ioctl bunkernet` command group.
var BunkerNetCmd = NewBunkerNetCmd()

// clientFactory allows tests to inject an in-memory LocalBackend without touching RPC config.
var clientFactory = func(waitForReceipt bool) (bncli.Client, error) {
	return &rpcClient{wait: waitForReceipt}, nil
}

func openClient(waitForReceipt bool) (bncli.Client, func(), error) {
	client, err := clientFactory(waitForReceipt)
	if err != nil {
		return nil, func() {}, err
	}
	cleanup := func() {
		if closer, ok := client.(io.Closer); ok {
			_ = closer.Close()
		}
	}
	return client, cleanup, nil
}

func openWriteClient(cmd *cobra.Command) (bncli.Client, func(), error) {
	waitFlag := false
	if cmd != nil {
		waitFlag, _ = cmd.Flags().GetBool("wait")
	}
	client, cleanup, err := openClient(waitFlag)
	if err != nil {
		return nil, func() {}, err
	}
	if rc, ok := client.(*rpcClient); ok {
		rc.applyWriteFlags(cmd)
	}
	return client, cleanup, nil
}

// NewBunkerNetCmd constructs a fresh `ioctl bunkernet` command tree.
func NewBunkerNetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bunkernet",
		Short: "BunkerNet (IIP-67 / IIP-64) cipher sandbox, registry, and bounty vault CLI",
		Long: `BunkerNet post-quantum cipher arena and bounty vault CLI.

Contracts:
  0x67000C  SandboxPrecompile    Deterministic RV64IM module execution
  0x670001  CipherRegistry       Cipher registration, tiering & quarantine
  0x670002  BountyVaultRegistry  Bounty vaults, Shield/Sword pools & commit-reveal breaks
  0x64000B  PQVerifier           IIP-64 framed signature verification`,
	}

	cmd.AddCommand(
		newTestSandboxCmd(),
		newPublishCipherCmd(),
		newCreateVaultCmd(),
		newBackShieldCmd(),
		newBackSwordCmd(),
		newCommitBreakCmd(),
		newRevealBreakCmd(),
		newSubmitBreakCmd(),
		newReleaseAwardCmd(),
		newClaimCreditCmd(),
		newDigestsCmd(),
		newStatusCmd(),
		newAccountCmd(),
	)

	cmd.PersistentFlags().StringVar(&config.ReadConfig.Endpoint, "endpoint",
		config.ReadConfig.Endpoint, "set endpoint for once")
	cmd.PersistentFlags().BoolVar(&config.Insecure, "insecure",
		config.Insecure, "insecure connection for once")

	return cmd
}

type jsonEnvelopeMessage struct {
	v any
}

func (m jsonEnvelopeMessage) String() string               { return "" }
func (m jsonEnvelopeMessage) MarshalJSON() ([]byte, error) { return json.Marshal(m.v) }

func printCmdResult(cmd *cobra.Command, v interface{ String() string }) {
	if output.Format == "" {
		fmt.Fprintln(cmd.OutOrStdout(), v.String())
		return
	}
	fmt.Fprintln(cmd.OutOrStdout(), output.FormatString(output.Result, jsonEnvelopeMessage{v: v}))
}

func registerOfflineFlags(cmd *cobra.Command, offline, dryRun *bool) {
	cmd.Flags().BoolVar(offline, "offline", false, "output raw contract calldata without broadcasting")
	cmd.Flags().BoolVar(dryRun, "dry-run", false, "alias for --offline")
}

func resolveCallerAddress(explicit string, offline bool, client bncli.Client) (common.Address, error) {
	if offline {
		if explicit != "" {
			return bncli.ParseCommonAddress(explicit)
		}
		signer, err := action.Signer()
		if err == nil && signer != "" {
			return resolveSignerString(signer)
		}
		return common.Address{}, fmt.Errorf("address required in --offline mode (pass -s/--signer or override flag)")
	}
	if client == nil {
		return common.Address{}, fmt.Errorf("RPC client is required unless --offline is set")
	}
	signerAddr, err := client.CallerAddress()
	if err != nil {
		return common.Address{}, err
	}
	if explicit != "" {
		overrideAddr, err := bncli.ParseCommonAddress(explicit)
		if err != nil {
			return common.Address{}, err
		}
		if overrideAddr != signerAddr {
			return common.Address{}, fmt.Errorf("caller override %s does not match active signing account %s (overrides are only valid with --offline)", overrideAddr.Hex(), signerAddr.Hex())
		}
	}
	return signerAddr, nil
}
