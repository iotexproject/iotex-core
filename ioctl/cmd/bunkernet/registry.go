// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

func newPublishCipherCmd() *cobra.Command {
	var (
		elfPath     string
		witnessMode string
		pkSize      uint32
		pkMinSize   uint32
		pkMaxSize   uint32
		sigSize     uint32
		maxGas      uint64
		corpusURI   string
		depositStr  string
		pubkeyHex   string
		sigAHex     string
		sigBHex     string
		digestHex   string
		offline     bool
		dryRun      bool
	)

	cmd := &cobra.Command{
		Use:   "publish-cipher",
		Short: "Register an RV64IM cipher module on CipherRegistry (0x670001)",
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

			if kind == bn.Signature {
				if pkMinSize == 0 && pkMaxSize == 0 {
					pkMinSize = pkSize
					pkMaxSize = pkSize
				} else if pkSize != 0 {
					if pkMinSize == 0 {
						pkMinSize = pkSize
					}
					if pkMaxSize == 0 {
						pkMaxSize = pkSize
					}
				}
			} else if !cmd.Flags().Changed("pubkey-size") && !cmd.Flags().Changed("sig-size") {
				pkMinSize, pkMaxSize, sigSize = 0, 0, 0
			} else if cmd.Flags().Changed("pubkey-size") && pkSize > 0 {
				pkMinSize, pkMaxSize = pkSize, pkSize
			}

			depositRau, err := bncli.ParseIOTXToRau(depositStr)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --deposit", err))
			}

			pk, err := bncli.DecodeHex(pubkeyHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --pubkey", err))
			}
			sigA, err := bncli.DecodeHex(sigAHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig-a", err))
			}
			sigB, err := bncli.DecodeHex(sigBHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig-b", err))
			}
			dig, err := bncli.DecodeHex(digestHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --digest", err))
			}

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, closeClient, err = openClient(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			res, err := bncli.PublishCipher(bncli.PublishCipherParams{
				Code:           code,
				WitnessMode:    witnessMode,
				PubKeyMinBytes: pkMinSize,
				PubKeyMaxBytes: pkMaxSize,
				SigMaxBytes:    sigSize,
				MaxVerifyGas:   maxGas,
				CorpusURI:      corpusURI,
				DepositRau:     depositRau,
				PubKey:         pk,
				SigA:           sigA,
				SigB:           sigB,
				Digest:         dig,
				Offline:        isOffline,
			}, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	cmd.Flags().StringVar(&elfPath, "elf", "", "path to compiled RV64IM flat binary (.bin)")
	cmd.Flags().StringVar(&witnessMode, "witness-mode", "forgery", "witness mode: forgery (signature) or collision/second-preimage/canonical-preimage (hash)")
	cmd.Flags().Uint32Var(&pkSize, "pubkey-size", 32, "fixed public key byte length for signature schemes")
	cmd.Flags().Uint32Var(&pkMinSize, "pubkey-min-size", 0, "minimum public key byte length (overrides --pubkey-size)")
	cmd.Flags().Uint32Var(&pkMaxSize, "pubkey-max-size", 0, "maximum public key byte length (overrides --pubkey-size)")
	cmd.Flags().Uint32Var(&sigSize, "sig-size", 64, "maximum signature byte length for signature schemes")
	cmd.Flags().Uint64Var(&maxGas, "max-gas", rv64im.MaxVerifyGasMainnet, "maximum verify gas budget")
	cmd.Flags().StringVar(&corpusURI, "corpus-uri", "", "content-addressed metadata URI (e.g. sha256:<64hex>)")
	cmd.Flags().StringVar(&depositStr, "deposit", "0", "IOTX deposit (must be 0; CipherRegistry.registerArenaScheme is nonpayable)")
	cmd.Flags().StringVar(&pubkeyHex, "pubkey", "", "optional public key hex for pre-flight local self-test")
	cmd.Flags().StringVar(&sigAHex, "sig-a", "", "optional signature A hex for pre-flight local self-test")
	cmd.Flags().StringVar(&sigBHex, "sig-b", "", "optional signature B hex")
	cmd.Flags().StringVar(&digestHex, "digest", "", "optional 32-byte digest hex for pre-flight local self-test with --sig-a")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("elf")

	return cmd
}
