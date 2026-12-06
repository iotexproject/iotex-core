// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

func newTestSandboxCmd() *cobra.Command {
	var (
		elfPath     string
		digestHex   string
		pubkeyHex   string
		sigHex      string
		inputHex    string
		witnessMode string
		maxGas      uint64
		local       bool
		offline     bool
		dryRun      bool
	)

	cmd := &cobra.Command{
		Use:   "test-sandbox",
		Short: "Execute positive and 1-bit-flipped negative self-tests in RV64IM sandbox (local or 0x67000C)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			code, err := os.ReadFile(filepath.Clean(elfPath))
			if err != nil {
				return output.PrintError(output.NewError(output.ReadFileError, "failed to read --elf module", err))
			}

			kind, _, err := bncli.ParseWitnessMode(witnessMode)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}

			params := bncli.SandboxTestParams{
				Code:        code,
				WitnessMode: witnessMode,
				MaxGas:      maxGas,
				Local:       local,
				Offline:     isOffline,
			}

			if kind == bn.Hash {
				inBytes, err := bncli.DecodeHex(inputHex)
				if err != nil {
					return output.PrintError(output.NewError(output.ConvertError, "invalid --input hex", err))
				}
				params.HashInput = inBytes
			} else {
				d, err := bncli.DecodeHex(digestHex)
				if err != nil {
					return output.PrintError(output.NewError(output.ConvertError, "invalid --digest hex", err))
				}
				pk, err := bncli.DecodeHex(pubkeyHex)
				if err != nil {
					return output.PrintError(output.NewError(output.ConvertError, "invalid --pubkey hex", err))
				}
				sig, err := bncli.DecodeHex(sigHex)
				if err != nil {
					return output.PrintError(output.NewError(output.ConvertError, "invalid --sig hex", err))
				}
				params.Digest = d
				params.PubKey = pk
				params.Sig = sig
			}

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !local && !isOffline {
				client, closeClient, err = openClient(false)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			report, err := bncli.RunSandboxTest(params, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, report)
			if report.Status == "SELF_TEST_FAILED" {
				return output.PrintError(output.NewError(output.ValidationError, "sandbox self-test failed", nil))
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&elfPath, "elf", "", "path to compiled RV64IM flat binary (.bin)")
	cmd.Flags().StringVar(&digestHex, "digest", "", "32-byte message digest hex (signature mode)")
	cmd.Flags().StringVar(&pubkeyHex, "pubkey", "", "public key hex (signature mode)")
	cmd.Flags().StringVar(&sigHex, "sig", "", "signature hex (signature mode)")
	cmd.Flags().StringVar(&inputHex, "input", "", "input bytes hex (hash/collision mode)")
	cmd.Flags().StringVar(&witnessMode, "witness-mode", "forgery", "witness mode: forgery or collision")
	cmd.Flags().Uint64Var(&maxGas, "max-gas", rv64im.MaxVerifyGasMainnet, "sandbox execution gas limit")
	cmd.Flags().BoolVar(&local, "local", false, "run locally in pkg/rv64im without RPC")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("elf")

	return cmd
}

func newDigestsCmd() *cobra.Command {
	var (
		schemeIDRaw   string
		vaultID       uint64
		anchor        uint64
		anchorHashHex string
		pubkeyHex     string
		challengerStr string
		chainID       uint64
	)

	cmd := &cobra.Command{
		Use:   "digests",
		Short: "Compute IIP-67 SelfTestDigests (A/B) or EUF-CMA TargetDigest",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if vaultID > 0 {
				var (
					client      bncli.Client
					closeClient = func() {}
					err         error
				)
				if chainID == 0 || schemeIDRaw == "" {
					client, closeClient, err = openClient(false)
					if err != nil {
						return output.PrintError(err)
					}
					defer closeClient()
				}
				cid := chainID
				var v bn.Vault
				if client != nil {
					info, err := client.ChainInfo()
					if err != nil {
						return output.PrintError(err)
					}
					if cid == 0 {
						cid = info.EVMChainID
					}
					v, err = bncli.QueryVault(client, vaultID)
					if err != nil {
						return output.PrintError(err)
					}
				} else {
					sid, err := bncli.ParseSchemeID(schemeIDRaw)
					if err != nil {
						return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
					}
					v = bn.Vault{VaultId: vaultID, SchemeId: sid, Mode: bn.SigEUFCMA}
				}
				challenger, err := resolveCallerAddress(challengerStr, true, nil)
				if err != nil {
					return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
				}
				rep := bncli.ComputeTargetDigest(cid, v, challenger)
				printCmdResult(cmd, &rep)
				return nil
			}

			if schemeIDRaw == "" {
				return output.PrintError(output.NewError(output.FlagError, "specify either --vault-id or --scheme-id", nil))
			}
			sid, err := bncli.ParseSchemeID(schemeIDRaw)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}
			pk, err := bncli.DecodeHex(pubkeyHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --pubkey", err))
			}
			if len(pk) == 0 {
				return output.PrintError(output.NewError(output.FlagError, "--pubkey is required", nil))
			}

			var ah [32]byte
			cid := chainID
			if anchorHashHex != "" {
				ah, err = bncli.DecodeHex32(anchorHashHex)
				if err != nil {
					return output.PrintError(output.NewError(output.ConvertError, "invalid --anchor-hash", err))
				}
			} else if anchor > 0 {
				client, closeClient, err := openClient(false)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
				ah, err = client.BlockHash(anchor)
				if err != nil {
					return output.PrintError(err)
				}
				if cid == 0 {
					info, err := client.ChainInfo()
					if err == nil {
						cid = info.EVMChainID
					}
				}
			} else {
				return output.PrintError(output.NewError(output.FlagError, "specify --anchor or --anchor-hash", nil))
			}
			if cid == 0 {
				cid = bn.BunkerNetEVMChainID
			}
			rep := bncli.ComputeSelfTestDigests(cid, sid, common.Hash(ah), pk)
			rep.AnchorBlock = anchor
			printCmdResult(cmd, &rep)
			return nil
		},
	}

	cmd.Flags().StringVar(&schemeIDRaw, "scheme-id", "", "cipher scheme ID (decimal or 0x hex)")
	cmd.Flags().Uint64Var(&vaultID, "vault-id", 0, "vault ID for TargetDigest computation")
	cmd.Flags().Uint64Var(&anchor, "anchor", 0, "anchor block height (fetches block hash via RPC)")
	cmd.Flags().StringVar(&anchorHashHex, "anchor-hash", "", "32-byte anchor block hash hex (offline)")
	cmd.Flags().StringVar(&pubkeyHex, "pubkey", "", "public key hex for SelfTestDigests")
	cmd.Flags().StringVar(&challengerStr, "challenger", "", "challenger address (0x or io1) for TargetDigest")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, fmt.Sprintf("EVM chain ID override (default RPC or %d)", bn.BunkerNetEVMChainID))

	return cmd
}
