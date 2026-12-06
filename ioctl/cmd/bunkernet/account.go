// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/spf13/cobra"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

func newAccountCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "account",
		Short: "Deploy and operate Ethereum-compatible PluggableCipherAccount smart wallets",
		Long: `Deploy CipherAccountFactory, derive deterministic CREATE2 smart account addresses,
and execute native IOTX transfers, Solidity contract calls, or cipher rotations
authorized by any custom RV64IM or native signature scheme via 0x64000B.`,
	}

	cmd.AddCommand(
		newAccountDeployFactoryCmd(),
		newAccountAddressCmd(),
		newAccountCreateCmd(),
		newAccountDigestCmd(),
		newAccountExecCmd(),
		newAccountRotateCmd(),
	)

	return cmd
}

func newAccountDeployFactoryCmd() *cobra.Command {
	var (
		offline bool
		dryRun  bool
	)
	cmd := &cobra.Command{
		Use:   "deploy-factory",
		Short: "Deploy CipherAccountFactory and its EIP-7702 PluggableCipherAccount singleton",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			var (
				client bncli.Client
				err    error
			)
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, err = clientFactory(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
			}

			res, err := bncli.DeployAccountFactory(isOffline, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	registerOfflineFlags(cmd, &offline, &dryRun)
	return cmd
}

func newAccountAddressCmd() *cobra.Command {
	var (
		factoryStr       string
		schemeIDRaw      string
		pubkeyHex        string
		abcSecret        string
		recSchemeIDRaw   string
		recPubkeyHex     string
		recPubkeyHashHex string
		saltHex          string
		useRPC           bool
	)

	cmd := &cobra.Command{
		Use:   "address",
		Short: "Compute the deterministic counterfactual CREATE2 address of a PluggableCipherAccount",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			factory, err := bncli.ParseCommonAddress(factoryStr)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}
			sid, err := bncli.ParseSchemeID(schemeIDRaw)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}
			pk, err := resolvePubKeyOrABCSecret(pubkeyHex, abcSecret)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}
			recSID, recHash, err := resolveRecoveryParams(recSchemeIDRaw, recPubkeyHex, recPubkeyHashHex)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}
			salt, err := decodeOptional32(saltHex, "salt")
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}

			var client bncli.Client
			if useRPC {
				client, err = clientFactory(false)
				if err != nil {
					return output.PrintError(err)
				}
			}

			res, err := bncli.ComputeAccountAddress(bncli.ComputeAccountAddressParams{
				Factory:            factory,
				SchemeID:           sid,
				PubKey:             pk,
				RecoverySchemeID:   recSID,
				RecoveryPubKeyHash: recHash,
				Salt:               salt,
				UseRPC:             useRPC,
			}, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	cmd.Flags().StringVar(&factoryStr, "factory", "", "CipherAccountFactory address (0x or io1)")
	cmd.Flags().StringVar(&schemeIDRaw, "scheme-id", "", "active cipher scheme ID")
	cmd.Flags().StringVar(&pubkeyHex, "pubkey", "", "active cipher public key hex")
	cmd.Flags().StringVar(&abcSecret, "abc-secret", "", "optional ABC secret (0x<hex> or UTF-8) to derive --pubkey")
	cmd.Flags().StringVar(&recSchemeIDRaw, "recovery-scheme-id", "0", "optional recovery cipher scheme ID (e.g. 0x0012)")
	cmd.Flags().StringVar(&recPubkeyHex, "recovery-pubkey", "", "optional recovery public key hex (hashed via keccak256)")
	cmd.Flags().StringVar(&recPubkeyHashHex, "recovery-pubkey-hash", "", "optional keccak256 hash of recovery public key")
	cmd.Flags().StringVar(&saltHex, "salt", "", "optional 32-byte CREATE2 user salt hex")
	cmd.Flags().BoolVar(&useRPC, "rpc", false, "verify counterfactual address against factory.computeAddress via RPC")
	_ = cmd.MarkFlagRequired("factory")
	_ = cmd.MarkFlagRequired("scheme-id")
	return cmd
}

func newAccountCreateCmd() *cobra.Command {
	var (
		factoryStr       string
		schemeIDRaw      string
		pubkeyHex        string
		abcSecret        string
		recSchemeIDRaw   string
		recPubkeyHex     string
		recPubkeyHashHex string
		saltHex          string
		amountStr        string
		offline          bool
		dryRun           bool
	)

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Deploy and initialize a PluggableCipherAccount via CipherAccountFactory",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			factory, err := bncli.ParseCommonAddress(factoryStr)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}
			sid, err := bncli.ParseSchemeID(schemeIDRaw)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}
			pk, err := resolvePubKeyOrABCSecret(pubkeyHex, abcSecret)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}
			recSID, recHash, err := resolveRecoveryParams(recSchemeIDRaw, recPubkeyHex, recPubkeyHashHex)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}
			salt, err := decodeOptional32(saltHex, "salt")
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}
			amtRau, err := bncli.ParseIOTXToRau(amountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --amount", err))
			}

			var client bncli.Client
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, err = clientFactory(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
			}

			res, err := bncli.CreateAccount(bncli.CreateAccountParams{
				Factory:            factory,
				SchemeID:           sid,
				PubKey:             pk,
				RecoverySchemeID:   recSID,
				RecoveryPubKeyHash: recHash,
				Salt:               salt,
				AmountRau:          amtRau,
				Offline:            isOffline,
			}, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	cmd.Flags().StringVar(&factoryStr, "factory", "", "CipherAccountFactory address (0x or io1)")
	cmd.Flags().StringVar(&schemeIDRaw, "scheme-id", "", "active cipher scheme ID")
	cmd.Flags().StringVar(&pubkeyHex, "pubkey", "", "active cipher public key hex")
	cmd.Flags().StringVar(&abcSecret, "abc-secret", "", "optional ABC secret (0x<hex> or UTF-8) to derive --pubkey")
	cmd.Flags().StringVar(&recSchemeIDRaw, "recovery-scheme-id", "0", "optional recovery cipher scheme ID (e.g. 0x0012)")
	cmd.Flags().StringVar(&recPubkeyHex, "recovery-pubkey", "", "optional recovery public key hex (hashed via keccak256)")
	cmd.Flags().StringVar(&recPubkeyHashHex, "recovery-pubkey-hash", "", "optional keccak256 hash of recovery public key")
	cmd.Flags().StringVar(&saltHex, "salt", "", "optional 32-byte CREATE2 user salt hex")
	cmd.Flags().StringVar(&amountStr, "amount", "0", "optional initial IOTX funding transferred to the new account")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("factory")
	_ = cmd.MarkFlagRequired("scheme-id")
	return cmd
}

func newAccountDigestCmd() *cobra.Command {
	var (
		mode           string
		accountStr     string
		toStr          string
		amountStr      string
		dataHex        string
		nonceVal       uint64
		deadline       uint64
		newSchemeIDRaw string
		newPubkeyHex   string
		ercHashHex     string
		chainID        uint64
		offline        bool
	)

	cmd := &cobra.Command{
		Use:   "digest",
		Short: "Compute the 32-byte domain-separated digest for executeWithCipher, rotateCipher, or ERC-1271",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			acct, err := bncli.ParseCommonAddress(accountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}
			var to common.Address
			if strings.TrimSpace(toStr) != "" {
				to, err = bncli.ParseCommonAddress(toStr)
				if err != nil {
					return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
				}
			}
			valRau, err := bncli.ParseIOTXToRau(amountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --amount", err))
			}
			data, err := bncli.DecodeHex(dataHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --data", err))
			}
			var newSID uint16
			if strings.TrimSpace(newSchemeIDRaw) != "" {
				newSID, err = bncli.ParseSchemeID(newSchemeIDRaw)
				if err != nil {
					return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
				}
			}
			newPK, err := bncli.DecodeHex(newPubkeyHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --new-pubkey", err))
			}
			ercHash, err := decodeOptional32(ercHashHex, "hash")
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}

			var client bncli.Client
			hasNonce := cmd.Flags().Changed("account-nonce")
			if !offline && (!hasNonce || chainID == 0) {
				client, err = clientFactory(false)
				if err != nil {
					return output.PrintError(err)
				}
			}

			res, err := bncli.ComputeAccountDigest(bncli.AccountDigestParams{
				Mode:        mode,
				Account:     acct,
				To:          to,
				ValueRau:    valRau,
				Data:        data,
				Nonce:       nonceVal,
				HasNonce:    hasNonce,
				Deadline:    deadline,
				NewSchemeID: newSID,
				NewPubKey:   newPK,
				ERC1271Hash: ercHash,
				ChainID:     chainID,
			}, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	cmd.Flags().StringVar(&mode, "mode", "intent", "digest mode: intent, rotate, or erc1271")
	cmd.Flags().StringVar(&accountStr, "account", "", "PluggableCipherAccount address (0x or io1)")
	cmd.Flags().StringVar(&toStr, "to", "", "target address for intent mode")
	cmd.Flags().StringVar(&amountStr, "amount", "0", "IOTX value transferred by the account")
	cmd.Flags().StringVar(&dataHex, "data", "", "calldata hex for target call")
	cmd.Flags().Uint64Var(&nonceVal, "account-nonce", 0, "smart account internal nonce (auto-queried via RPC if omitted)")
	cmd.Flags().Uint64Var(&deadline, "deadline", 0, "optional unix timestamp deadline (0 = no expiry)")
	cmd.Flags().StringVar(&newSchemeIDRaw, "new-scheme-id", "", "new cipher scheme ID for rotate mode")
	cmd.Flags().StringVar(&newPubkeyHex, "new-pubkey", "", "new cipher public key hex for rotate mode")
	cmd.Flags().StringVar(&ercHashHex, "hash", "", "32-byte application hash hex for erc1271 mode")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, "EVM chain ID (auto-queried or 4691 when --offline)")
	cmd.Flags().BoolVar(&offline, "offline", false, "compute offline without RPC queries")
	_ = cmd.MarkFlagRequired("account")
	return cmd
}

func newAccountExecCmd() *cobra.Command {
	var (
		accountStr string
		toStr      string
		amountStr  string
		dataHex    string
		nonceVal   uint64
		deadline   uint64
		sigHex     string
		abcSecret  string
		chainID    uint64
		offline    bool
		dryRun     bool
	)

	cmd := &cobra.Command{
		Use:   "exec",
		Short: "Execute a native IOTX transfer or Solidity call via PluggableCipherAccount.executeWithCipher",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			acct, err := bncli.ParseCommonAddress(accountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}
			to, err := bncli.ParseCommonAddress(toStr)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}
			valRau, err := bncli.ParseIOTXToRau(amountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --amount", err))
			}
			data, err := bncli.DecodeHex(dataHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --data", err))
			}
			sig, err := bncli.DecodeHex(sigHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig", err))
			}
			secretBytes, err := decodeSecretFlag(abcSecret)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}

			var client bncli.Client
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, err = clientFactory(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
			}

			res, err := bncli.ExecAccount(bncli.ExecAccountParams{
				Account:   acct,
				To:        to,
				ValueRau:  valRau,
				Data:      data,
				Nonce:     nonceVal,
				HasNonce:  cmd.Flags().Changed("account-nonce"),
				Deadline:  deadline,
				Sig:       sig,
				ABCSecret: secretBytes,
				ChainID:   chainID,
				Offline:   isOffline,
			}, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	cmd.Flags().StringVar(&accountStr, "account", "", "PluggableCipherAccount address (0x or io1)")
	cmd.Flags().StringVar(&toStr, "to", "", "destination EOA or Solidity contract address (0x or io1)")
	cmd.Flags().StringVar(&amountStr, "amount", "0", "IOTX value transferred from the smart account")
	cmd.Flags().StringVar(&dataHex, "data", "", "ABI-encoded calldata hex for contract calls")
	cmd.Flags().Uint64Var(&nonceVal, "account-nonce", 0, "smart account internal nonce (auto-queried via RPC if omitted)")
	cmd.Flags().Uint64Var(&deadline, "deadline", 0, "optional unix timestamp deadline (0 = no expiry)")
	cmd.Flags().StringVar(&sigHex, "sig", "", "cipher signature hex over getIntentDigest")
	cmd.Flags().StringVar(&abcSecret, "abc-secret", "", "optional ABC secret (0x<hex> or UTF-8) to auto-sign the intent")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, "EVM chain ID (auto-queried or 4691 when --offline)")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("account")
	_ = cmd.MarkFlagRequired("to")
	return cmd
}

func newAccountRotateCmd() *cobra.Command {
	var (
		accountStr     string
		newSchemeIDRaw string
		newPubkeyHex   string
		nonceVal       uint64
		deadline       uint64
		recPubkeyHex   string
		sigHex         string
		recSLHSeedHex  string
		chainID        uint64
		offline        bool
		dryRun         bool
	)

	cmd := &cobra.Command{
		Use:   "rotate",
		Short: "Rotate a PluggableCipherAccount to a new cipher schemeId/pubKey using its recovery key",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			acct, err := bncli.ParseCommonAddress(accountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}
			newSID, err := bncli.ParseSchemeID(newSchemeIDRaw)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}
			newPK, err := bncli.DecodeHex(newPubkeyHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --new-pubkey", err))
			}
			recPK, err := bncli.DecodeHex(recPubkeyHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --recovery-pubkey", err))
			}
			sig, err := bncli.DecodeHex(sigHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig", err))
			}
			slhSeed, err := bncli.DecodeHex(recSLHSeedHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --recovery-slh-seed", err))
			}

			var client bncli.Client
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, err = clientFactory(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
			}

			res, err := bncli.RotateAccount(bncli.RotateAccountParams{
				Account:         acct,
				NewSchemeID:     newSID,
				NewPubKey:       newPK,
				Nonce:           nonceVal,
				HasNonce:        cmd.Flags().Changed("account-nonce"),
				Deadline:        deadline,
				RecoveryPubKey:  recPK,
				RecoverySig:     sig,
				RecoverySLHSeed: slhSeed,
				ChainID:         chainID,
				Offline:         isOffline,
			}, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	cmd.Flags().StringVar(&accountStr, "account", "", "PluggableCipherAccount address (0x or io1)")
	cmd.Flags().StringVar(&newSchemeIDRaw, "new-scheme-id", "", "new active cipher scheme ID")
	cmd.Flags().StringVar(&newPubkeyHex, "new-pubkey", "", "new active cipher public key hex")
	cmd.Flags().Uint64Var(&nonceVal, "account-nonce", 0, "smart account internal nonce (auto-queried via RPC if omitted)")
	cmd.Flags().Uint64Var(&deadline, "deadline", 0, "optional unix timestamp deadline (0 = no expiry)")
	cmd.Flags().StringVar(&recPubkeyHex, "recovery-pubkey", "", "recovery public key hex (for explicit --sig)")
	cmd.Flags().StringVar(&sigHex, "sig", "", "recovery signature hex over getRotateDigest")
	cmd.Flags().StringVar(&recSLHSeedHex, "recovery-slh-seed", "", "optional 72-byte SLH-DSA-SHA2-192s (0x0012) recovery seed hex")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, "EVM chain ID (auto-queried or 4691 when --offline)")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("account")
	_ = cmd.MarkFlagRequired("new-scheme-id")
	_ = cmd.MarkFlagRequired("new-pubkey")
	return cmd
}

func resolvePubKeyOrABCSecret(pubkeyHex, abcSecret string) ([]byte, error) {
	hasPK := strings.TrimSpace(pubkeyHex) != ""
	hasABC := strings.TrimSpace(abcSecret) != ""
	if hasPK && hasABC {
		return nil, fmt.Errorf("specify either --pubkey or --abc-secret, not both")
	}
	if hasABC {
		sec, err := decodeSecretFlag(abcSecret)
		if err != nil {
			return nil, err
		}
		return bncli.ABCPublicKey(sec), nil
	}
	if !hasPK {
		return nil, fmt.Errorf("--pubkey (or --abc-secret) is required")
	}
	pk, err := bncli.DecodeHex(pubkeyHex)
	if err != nil {
		return nil, fmt.Errorf("invalid --pubkey: %w", err)
	}
	if len(pk) == 0 {
		return nil, fmt.Errorf("--pubkey must be non-empty")
	}
	return pk, nil
}

func resolveRecoveryParams(recSchemeIDRaw, recPubkeyHex, recPubkeyHashHex string) (uint16, [32]byte, error) {
	var recHash [32]byte
	recSID, err := bncli.ParseSchemeID(recSchemeIDRaw)
	if err != nil {
		return 0, recHash, fmt.Errorf("invalid --recovery-scheme-id: %w", err)
	}
	hasPK := strings.TrimSpace(recPubkeyHex) != ""
	hasHash := strings.TrimSpace(recPubkeyHashHex) != ""
	if hasPK && hasHash {
		return 0, recHash, fmt.Errorf("specify either --recovery-pubkey or --recovery-pubkey-hash, not both")
	}
	if hasPK {
		pk, err := bncli.DecodeHex(recPubkeyHex)
		if err != nil {
			return 0, recHash, fmt.Errorf("invalid --recovery-pubkey: %w", err)
		}
		recHash = crypto.Keccak256Hash(pk)
	} else if hasHash {
		recHash, err = bncli.DecodeHex32(recPubkeyHashHex)
		if err != nil {
			return 0, recHash, fmt.Errorf("invalid --recovery-pubkey-hash: %w", err)
		}
	}
	if recHash != ([32]byte{}) && recSID == 0 {
		return 0, recHash, fmt.Errorf("--recovery-scheme-id must be non-zero when recovery key is configured")
	}
	return recSID, recHash, nil
}

func decodeOptional32(raw, name string) ([32]byte, error) {
	var out [32]byte
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	out, err := bncli.DecodeHex32(raw)
	if err != nil {
		return out, fmt.Errorf("invalid --%s: %w", name, err)
	}
	return out, nil
}

func decodeSecretFlag(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		b, err := bncli.DecodeHex(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid --abc-secret hex: %w", err)
		}
		return b, nil
	}
	return []byte(trimmed), nil
}
