// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/spf13/cobra"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
)

const maxSecretFileBytes = 64 * 1024

func newAccountCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "account",
		Short: "Deploy and operate Ethereum-compatible PluggableCipherAccount smart wallets",
		Long: `Deploy CipherAccountFactory, derive verified EIP-1167 CREATE2 smart account addresses,
and execute transfers, atomic batches, contract deployments, or cipher/recovery rotations
authorized by any custom RV64IM or native signature scheme via 0x64000B.`,
	}

	cmd.AddCommand(
		newAccountDeployFactoryCmd(),
		newAccountAddressCmd(),
		newAccountCreateCmd(),
		newAccountDigestCmd(),
		newAccountExecCmd(),
		newAccountBatchCmd(),
		newAccountDeployCmd(),
		newAccountRotateCmd(),
		newAccountRotateRecoveryCmd(),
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
		Short: "Deploy CipherAccountFactory, its EIP-1167 clone implementation, and its EIP-7702 singleton",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			var (
				client      bncli.Client
				closeClient = func() {}
				err         error
			)
			if !isOffline {
				client, closeClient, err = openWriteClient(cmd)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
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
		cipherName       string
		seedFile         string
		recSchemeIDRaw   string
		recPubkeyHex     string
		recPubkeyHashHex string
		saltHex          string
		offline          bool
		dryRun           bool
	)

	cmd := &cobra.Command{
		Use:   "address",
		Short: "Compute and verify the counterfactual EIP-1167 CREATE2 address of a PluggableCipherAccount",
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

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				client, closeClient, err = openClient(false)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			pk, err := resolvePubKeyFromFlags(pubkeyHex, cipherName, seedFile, sid, client, cmd.InOrStdin())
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

			res, err := bncli.ComputeAccountAddress(bncli.ComputeAccountAddressParams{
				Factory:            factory,
				SchemeID:           sid,
				PubKey:             pk,
				RecoverySchemeID:   recSID,
				RecoveryPubKeyHash: recHash,
				Salt:               salt,
				Offline:            isOffline,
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
	cmd.Flags().StringVar(&cipherName, "cipher", "", "cipher name for --seed-file (abc, ml_dsa_44, xmss_10_192, lamport_ots_256, slh_dsa_192s)")
	cmd.Flags().StringVar(&seedFile, "seed-file", "", "path to 0600 seed/secret file (or '-' for stdin) to derive --pubkey")
	cmd.Flags().StringVar(&recSchemeIDRaw, "recovery-scheme-id", "0", "optional recovery cipher scheme ID (e.g. 0x0012)")
	cmd.Flags().StringVar(&recPubkeyHex, "recovery-pubkey", "", "optional recovery public key hex (hashed via keccak256)")
	cmd.Flags().StringVar(&recPubkeyHashHex, "recovery-pubkey-hash", "", "optional keccak256 hash of recovery public key")
	cmd.Flags().StringVar(&saltHex, "salt", "", "optional 32-byte CREATE2 user salt hex")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("factory")
	_ = cmd.MarkFlagRequired("scheme-id")
	return cmd
}

func newAccountCreateCmd() *cobra.Command {
	var (
		factoryStr       string
		schemeIDRaw      string
		pubkeyHex        string
		cipherName       string
		seedFile         string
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
		Short: "Deploy and initialize an EIP-1167 PluggableCipherAccount clone via CipherAccountFactory",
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

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				client, closeClient, err = openWriteClient(cmd)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			pk, err := resolvePubKeyFromFlags(pubkeyHex, cipherName, seedFile, sid, client, cmd.InOrStdin())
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
	cmd.Flags().StringVar(&cipherName, "cipher", "", "cipher name for --seed-file (abc, ml_dsa_44, xmss_10_192, lamport_ots_256, slh_dsa_192s)")
	cmd.Flags().StringVar(&seedFile, "seed-file", "", "path to 0600 seed/secret file (or '-' for stdin) to derive --pubkey")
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
		mode                string
		accountStr          string
		toStr               string
		amountStr           string
		dataHex             string
		callsJSON           string
		initCodeHex         string
		saltHex             string
		useCreate2          bool
		nonceVal            uint64
		deadline            uint64
		newSchemeIDRaw      string
		newPubkeyHex        string
		newRecSchemeIDRaw   string
		newRecPubkeyHashHex string
		ercHashHex          string
		userOpHashHex       string
		chainID             uint64
		offline             bool
	)

	cmd := &cobra.Command{
		Use:   "digest",
		Short: "Compute the 32-byte domain-separated digest for PluggableCipherAccount signing",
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
			var calls []account.Call
			if strings.TrimSpace(callsJSON) != "" {
				calls, err = parseCallsJSON(callsJSON)
				if err != nil {
					return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
				}
			}
			initCode, err := bncli.DecodeHex(initCodeHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --bytecode", err))
			}
			salt, err := decodeOptional32(saltHex, "salt")
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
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
			var newRecSID uint16
			if strings.TrimSpace(newRecSchemeIDRaw) != "" {
				newRecSID, err = bncli.ParseSchemeID(newRecSchemeIDRaw)
				if err != nil {
					return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
				}
			}
			newRecHash, err := decodeOptional32(newRecPubkeyHashHex, "new-recovery-pubkey-hash")
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}
			ercHash, err := decodeOptional32(ercHashHex, "hash")
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}
			userOpHash, err := decodeOptional32(userOpHashHex, "userop-hash")
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			hasNonce := cmd.Flags().Changed("account-nonce")
			if !offline && (!hasNonce || chainID == 0) {
				client, closeClient, err = openClient(false)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			res, err := bncli.ComputeAccountDigest(bncli.AccountDigestParams{
				Mode:                  mode,
				Account:               acct,
				To:                    to,
				ValueRau:              valRau,
				Data:                  data,
				Calls:                 calls,
				InitCode:              initCode,
				Salt:                  salt,
				UseCreate2:            useCreate2,
				Nonce:                 nonceVal,
				HasNonce:              hasNonce,
				Deadline:              deadline,
				NewSchemeID:           newSID,
				NewPubKey:             newPK,
				NewRecoverySchemeID:   newRecSID,
				NewRecoveryPubKeyHash: newRecHash,
				ERC1271Hash:           ercHash,
				UserOpHash:            userOpHash,
				ChainID:               chainID,
			}, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	cmd.Flags().StringVar(&mode, "mode", "intent", "digest mode: intent, batch, deploy, rotate, rotate-recovery, replace-recovery, erc1271, or userop")
	cmd.Flags().StringVar(&accountStr, "account", "", "PluggableCipherAccount address (0x or io1)")
	cmd.Flags().StringVar(&toStr, "to", "", "target address for intent mode")
	cmd.Flags().StringVar(&amountStr, "amount", "0", "IOTX value transferred by the account")
	cmd.Flags().StringVar(&dataHex, "data", "", "calldata hex for target call")
	cmd.Flags().StringVar(&callsJSON, "calls-json", "", "JSON array of {to,value,data} calls for batch mode")
	cmd.Flags().StringVar(&initCodeHex, "bytecode", "", "contract initCode hex for deploy mode")
	cmd.Flags().StringVar(&saltHex, "salt", "", "32-byte salt hex for deploy mode")
	cmd.Flags().BoolVar(&useCreate2, "create2", true, "use CREATE2 (false for CREATE) in deploy mode")
	cmd.Flags().Uint64Var(&nonceVal, "account-nonce", 0, "smart account internal nonce (auto-queried via RPC if omitted)")
	cmd.Flags().Uint64Var(&deadline, "deadline", 0, "optional unix timestamp deadline (0 = no expiry)")
	cmd.Flags().StringVar(&newSchemeIDRaw, "new-scheme-id", "", "new cipher scheme ID for rotate mode")
	cmd.Flags().StringVar(&newPubkeyHex, "new-pubkey", "", "new cipher public key hex for rotate mode")
	cmd.Flags().StringVar(&newRecSchemeIDRaw, "new-recovery-scheme-id", "", "new recovery scheme ID for rotate-recovery/replace-recovery mode")
	cmd.Flags().StringVar(&newRecPubkeyHashHex, "new-recovery-pubkey-hash", "", "new recovery key hash hex for rotate-recovery/replace-recovery mode")
	cmd.Flags().StringVar(&ercHashHex, "hash", "", "32-byte application hash hex for erc1271 mode")
	cmd.Flags().StringVar(&userOpHashHex, "userop-hash", "", "32-byte ERC-4337 userOpHash hex for userop mode")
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
		cipherName string
		seedFile   string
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
			seed, err := readSecretFile(seedFile, cmd.InOrStdin())
			if err != nil {
				return output.PrintError(output.NewError(output.ReadFileError, err.Error(), nil))
			}
			defer clear(seed)

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				client, closeClient, err = openWriteClient(cmd)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			res, err := bncli.ExecAccount(bncli.ExecAccountParams{
				Account:     acct,
				To:          to,
				ValueRau:    valRau,
				Data:        data,
				Nonce:       nonceVal,
				HasNonce:    cmd.Flags().Changed("account-nonce"),
				Deadline:    deadline,
				Sig:         sig,
				Cipher:      cipherName,
				Seed:        seed,
				OTSStateDir: walletOTSDir(),
				ChainID:     chainID,
				Offline:     isOffline,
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
	cmd.Flags().StringVar(&cipherName, "cipher", "", "cipher name for --seed-file (abc, ml_dsa_44, lamport_ots_256, slh_dsa_192s)")
	cmd.Flags().StringVar(&seedFile, "seed-file", "", "path to 0600 seed/secret file (or '-' for stdin) to auto-sign")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, "EVM chain ID (auto-queried or 4691 when --offline)")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("account")
	_ = cmd.MarkFlagRequired("to")
	return cmd
}

func newAccountBatchCmd() *cobra.Command {
	var (
		accountStr string
		callsJSON  string
		nonceVal   uint64
		deadline   uint64
		sigHex     string
		cipherName string
		seedFile   string
		chainID    uint64
		offline    bool
		dryRun     bool
	)

	cmd := &cobra.Command{
		Use:   "batch",
		Short: "Atomically execute a batch of calls via PluggableCipherAccount.executeBatchWithCipher",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			acct, err := bncli.ParseCommonAddress(accountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}
			calls, err := parseCallsJSON(callsJSON)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}
			sig, err := bncli.DecodeHex(sigHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig", err))
			}
			seed, err := readSecretFile(seedFile, cmd.InOrStdin())
			if err != nil {
				return output.PrintError(output.NewError(output.ReadFileError, err.Error(), nil))
			}
			defer clear(seed)

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				client, closeClient, err = openWriteClient(cmd)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			res, err := bncli.ExecBatchAccount(bncli.ExecBatchAccountParams{
				Account:     acct,
				Calls:       calls,
				Nonce:       nonceVal,
				HasNonce:    cmd.Flags().Changed("account-nonce"),
				Deadline:    deadline,
				Sig:         sig,
				Cipher:      cipherName,
				Seed:        seed,
				OTSStateDir: walletOTSDir(),
				ChainID:     chainID,
				Offline:     isOffline,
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
	cmd.Flags().StringVar(&callsJSON, "calls-json", "", "JSON array of calls: [{\"to\":\"0x...\",\"value\":\"0\",\"data\":\"0x...\"}]")
	cmd.Flags().Uint64Var(&nonceVal, "account-nonce", 0, "smart account internal nonce (auto-queried via RPC if omitted)")
	cmd.Flags().Uint64Var(&deadline, "deadline", 0, "optional unix timestamp deadline (0 = no expiry)")
	cmd.Flags().StringVar(&sigHex, "sig", "", "cipher signature hex over getBatchDigest")
	cmd.Flags().StringVar(&cipherName, "cipher", "", "cipher name for --seed-file (abc, ml_dsa_44, lamport_ots_256, slh_dsa_192s)")
	cmd.Flags().StringVar(&seedFile, "seed-file", "", "path to 0600 seed/secret file (or '-' for stdin) to auto-sign")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, "EVM chain ID (auto-queried or 4691 when --offline)")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("account")
	_ = cmd.MarkFlagRequired("calls-json")
	return cmd
}

func newAccountDeployCmd() *cobra.Command {
	var (
		accountStr  string
		amountStr   string
		initCodeHex string
		saltHex     string
		useCreate   bool
		nonceVal    uint64
		deadline    uint64
		sigHex      string
		cipherName  string
		seedFile    string
		chainID     uint64
		offline     bool
		dryRun      bool
	)

	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Deploy a contract directly from PluggableCipherAccount via CREATE2 (or CREATE)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			acct, err := bncli.ParseCommonAddress(accountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}
			valRau, err := bncli.ParseIOTXToRau(amountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --amount", err))
			}
			initCode, err := bncli.DecodeHex(initCodeHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --bytecode", err))
			}
			salt, err := decodeOptional32(saltHex, "salt")
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}
			sig, err := bncli.DecodeHex(sigHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig", err))
			}
			seed, err := readSecretFile(seedFile, cmd.InOrStdin())
			if err != nil {
				return output.PrintError(output.NewError(output.ReadFileError, err.Error(), nil))
			}
			defer clear(seed)

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				client, closeClient, err = openWriteClient(cmd)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			res, err := bncli.DeployContractAccount(bncli.DeployContractAccountParams{
				Account:     acct,
				ValueRau:    valRau,
				InitCode:    initCode,
				Salt:        salt,
				UseCreate2:  !useCreate,
				Nonce:       nonceVal,
				HasNonce:    cmd.Flags().Changed("account-nonce"),
				Deadline:    deadline,
				Sig:         sig,
				Cipher:      cipherName,
				Seed:        seed,
				OTSStateDir: walletOTSDir(),
				ChainID:     chainID,
				Offline:     isOffline,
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
	cmd.Flags().StringVar(&amountStr, "amount", "0", "IOTX endowment sent to the newly deployed contract")
	cmd.Flags().StringVar(&initCodeHex, "bytecode", "", "contract creation bytecode hex")
	cmd.Flags().StringVar(&saltHex, "salt", "", "32-byte CREATE2 salt hex")
	cmd.Flags().BoolVar(&useCreate, "create", false, "use CREATE instead of CREATE2")
	cmd.Flags().Uint64Var(&nonceVal, "account-nonce", 0, "smart account internal nonce (auto-queried via RPC if omitted)")
	cmd.Flags().Uint64Var(&deadline, "deadline", 0, "optional unix timestamp deadline (0 = no expiry)")
	cmd.Flags().StringVar(&sigHex, "sig", "", "cipher signature hex over getDeployDigest")
	cmd.Flags().StringVar(&cipherName, "cipher", "", "cipher name for --seed-file (abc, ml_dsa_44, lamport_ots_256, slh_dsa_192s)")
	cmd.Flags().StringVar(&seedFile, "seed-file", "", "path to 0600 seed/secret file (or '-' for stdin) to auto-sign")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, "EVM chain ID (auto-queried or 4691 when --offline)")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("account")
	_ = cmd.MarkFlagRequired("bytecode")
	return cmd
}

func newAccountRotateCmd() *cobra.Command {
	var (
		accountStr     string
		newSchemeIDRaw string
		newPubkeyHex   string
		newCipher      string
		newSeedFile    string
		nonceVal       uint64
		deadline       uint64
		recPubkeyHex   string
		sigHex         string
		recCipher      string
		recSeedFile    string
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
			recPK, err := bncli.DecodeHex(recPubkeyHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --recovery-pubkey", err))
			}
			sig, err := bncli.DecodeHex(sigHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig", err))
			}
			if strings.TrimSpace(newSeedFile) == "-" && strings.TrimSpace(recSeedFile) == "-" {
				return output.PrintError(output.NewError(output.FlagError, "cannot read both --new-seed-file and --recovery-seed-file from stdin", nil))
			}
			recSeed, err := readSecretFile(recSeedFile, cmd.InOrStdin())
			if err != nil {
				return output.PrintError(output.NewError(output.ReadFileError, err.Error(), nil))
			}
			defer clear(recSeed)

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				client, closeClient, err = openWriteClient(cmd)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			newPK, err := resolvePubKeyFromFlags(newPubkeyHex, newCipher, newSeedFile, newSID, client, cmd.InOrStdin())
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, err.Error(), nil))
			}

			res, err := bncli.RotateAccount(bncli.RotateAccountParams{
				Account:        acct,
				NewSchemeID:    newSID,
				NewPubKey:      newPK,
				Nonce:          nonceVal,
				HasNonce:       cmd.Flags().Changed("account-nonce"),
				Deadline:       deadline,
				RecoveryPubKey: recPK,
				RecoverySig:    sig,
				RecoveryCipher: recCipher,
				RecoverySeed:   recSeed,
				OTSStateDir:    walletOTSDir(),
				ChainID:        chainID,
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
	cmd.Flags().StringVar(&accountStr, "account", "", "PluggableCipherAccount address (0x or io1)")
	cmd.Flags().StringVar(&newSchemeIDRaw, "new-scheme-id", "", "new active cipher scheme ID")
	cmd.Flags().StringVar(&newPubkeyHex, "new-pubkey", "", "new active cipher public key hex")
	cmd.Flags().StringVar(&newCipher, "new-cipher", "", "cipher name for --new-seed-file")
	cmd.Flags().StringVar(&newSeedFile, "new-seed-file", "", "path to 0600 seed file to derive --new-pubkey")
	cmd.Flags().Uint64Var(&nonceVal, "account-nonce", 0, "smart account internal nonce (auto-queried via RPC if omitted)")
	cmd.Flags().Uint64Var(&deadline, "deadline", 0, "optional unix timestamp deadline (0 = no expiry)")
	cmd.Flags().StringVar(&recPubkeyHex, "recovery-pubkey", "", "recovery public key hex (for explicit --sig)")
	cmd.Flags().StringVar(&sigHex, "sig", "", "recovery signature hex over getRotateDigest")
	cmd.Flags().StringVar(&recCipher, "recovery-cipher", "", "recovery cipher name for --recovery-seed-file (default auto-detect or slh_dsa_192s)")
	cmd.Flags().StringVar(&recSeedFile, "recovery-seed-file", "", "path to 0600 recovery seed file (or '-' for stdin)")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, "EVM chain ID (auto-queried or 4691 when --offline)")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("account")
	_ = cmd.MarkFlagRequired("new-scheme-id")
	return cmd
}

func newAccountRotateRecoveryCmd() *cobra.Command {
	var (
		accountStr          string
		newRecSchemeIDRaw   string
		newRecPubkeyHex     string
		newRecPubkeyHashHex string
		replaceWithActive   bool
		nonceVal            uint64
		deadline            uint64
		currRecPubkeyHex    string
		sigHex              string
		cipherName          string
		seedFile            string
		chainID             uint64
		offline             bool
		dryRun              bool
	)

	cmd := &cobra.Command{
		Use:   "rotate-recovery",
		Short: "Rotate/revoke recovery key (or replace a quarantined recovery key with the active cipher)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			acct, err := bncli.ParseCommonAddress(accountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}
			newRecSID, newRecHash, err := resolveRecoveryParams(newRecSchemeIDRaw, newRecPubkeyHex, newRecPubkeyHashHex)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}
			currRecPK, err := bncli.DecodeHex(currRecPubkeyHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --recovery-pubkey", err))
			}
			sig, err := bncli.DecodeHex(sigHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig", err))
			}
			seed, err := readSecretFile(seedFile, cmd.InOrStdin())
			if err != nil {
				return output.PrintError(output.NewError(output.ReadFileError, err.Error(), nil))
			}
			defer clear(seed)

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				client, closeClient, err = openWriteClient(cmd)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			res, err := bncli.RotateRecoveryAccount(bncli.RotateRecoveryParams{
				Account:               acct,
				NewRecoverySchemeID:   newRecSID,
				NewRecoveryPubKeyHash: newRecHash,
				ReplaceWithActive:     replaceWithActive,
				Nonce:                 nonceVal,
				HasNonce:              cmd.Flags().Changed("account-nonce"),
				Deadline:              deadline,
				CurrentRecoveryPubKey: currRecPK,
				Sig:                   sig,
				Cipher:                cipherName,
				Seed:                  seed,
				OTSStateDir:           walletOTSDir(),
				ChainID:               chainID,
				Offline:               isOffline,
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
	cmd.Flags().StringVar(&newRecSchemeIDRaw, "new-recovery-scheme-id", "0", "new recovery scheme ID (0 to revoke recovery)")
	cmd.Flags().StringVar(&newRecPubkeyHex, "new-recovery-pubkey", "", "new recovery public key hex (hashed via keccak256)")
	cmd.Flags().StringVar(&newRecPubkeyHashHex, "new-recovery-pubkey-hash", "", "new keccak256 hash of recovery public key")
	cmd.Flags().BoolVar(&replaceWithActive, "quarantined-active", false, "authorize with active key when existing recovery scheme is quarantined")
	cmd.Flags().Uint64Var(&nonceVal, "account-nonce", 0, "smart account internal nonce (auto-queried via RPC if omitted)")
	cmd.Flags().Uint64Var(&deadline, "deadline", 0, "optional unix timestamp deadline (0 = no expiry)")
	cmd.Flags().StringVar(&currRecPubkeyHex, "recovery-pubkey", "", "current recovery public key hex (for explicit --sig)")
	cmd.Flags().StringVar(&sigHex, "sig", "", "signature hex over getRotateRecoveryDigest / getReplaceRecoveryDigest")
	cmd.Flags().StringVar(&cipherName, "cipher", "", "signer cipher name for --seed-file")
	cmd.Flags().StringVar(&seedFile, "seed-file", "", "path to 0600 seed file (or '-' for stdin)")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, "EVM chain ID (auto-queried or 4691 when --offline)")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("account")
	return cmd
}

func walletOTSDir() string {
	if w := strings.TrimSpace(config.ReadConfig.Wallet); w != "" {
		return filepath.Join(w, "bunkernet-ots")
	}
	return ""
}

func readSecretFile(path string, stdin io.Reader) ([]byte, error) {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return nil, nil
	}

	var (
		raw []byte
		err error
	)
	if trimmedPath == "-" {
		raw, err = io.ReadAll(io.LimitReader(stdin, maxSecretFileBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read secret from stdin: %w", err)
		}
	} else {
		clean := filepath.Clean(trimmedPath)
		f, err := openSecretFileNoFollow(clean)
		if err != nil {
			return nil, err
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil {
			return nil, fmt.Errorf("fstat secret file %s: %w", clean, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("secret path %s must be a regular file", clean)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("insecure permissions %04o on secret file %s (require 0600 / no group or world access)", info.Mode().Perm(), clean)
		}
		if info.Size() > maxSecretFileBytes {
			return nil, fmt.Errorf("secret file %s exceeds %d bytes", clean, maxSecretFileBytes)
		}
		raw, err = io.ReadAll(io.LimitReader(f, maxSecretFileBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read secret file %s: %w", clean, err)
		}
	}
	defer clear(raw)

	if len(raw) == 0 {
		return nil, fmt.Errorf("empty secret/seed input")
	}
	if len(raw) > maxSecretFileBytes {
		return nil, fmt.Errorf("secret input exceeds %d bytes", maxSecretFileBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("0x")) || bytes.HasPrefix(trimmed, []byte("0X")) {
		decoded, err := bncli.DecodeHex(string(trimmed))
		if err != nil {
			return nil, fmt.Errorf("invalid hex in secret file: %w", err)
		}
		if len(decoded) == 0 {
			return nil, fmt.Errorf("empty hex secret")
		}
		return decoded, nil
	}
	return bytes.Clone(raw), nil
}

func resolvePubKeyFromFlags(
	pubkeyHex string,
	cipherName string,
	seedFile string,
	schemeID uint16,
	client bncli.Client,
	stdin io.Reader,
) ([]byte, error) {
	hasPK := strings.TrimSpace(pubkeyHex) != ""
	hasSeed := strings.TrimSpace(seedFile) != ""
	if hasPK && hasSeed {
		return nil, fmt.Errorf("specify either --pubkey or --seed-file, not both")
	}
	if hasSeed {
		seed, err := readSecretFile(seedFile, stdin)
		if err != nil {
			return nil, err
		}
		defer clear(seed)

		resolvedCipher, err := bncli.ResolveCipherForScheme(cipherName, schemeID, client)
		if err != nil {
			return nil, err
		}
		return bncli.CipherPublicKey(resolvedCipher, seed)
	}
	if !hasPK {
		return nil, fmt.Errorf("--pubkey (or --seed-file) is required")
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
	if recHash == ([32]byte{}) && recSID != 0 {
		return 0, recHash, fmt.Errorf("--recovery-scheme-id must be 0 when recovery key is omitted")
	}
	return recSID, recHash, nil
}

func parseCallsJSON(raw string) ([]account.Call, error) {
	type callItem struct {
		To    string `json:"to"`
		Value string `json:"value"`
		Data  string `json:"data"`
	}
	var items []callItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, fmt.Errorf("invalid --calls-json: %w", err)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("--calls-json must contain at least one call")
	}
	calls := make([]account.Call, len(items))
	for i, it := range items {
		to, err := bncli.ParseCommonAddress(it.To)
		if err != nil {
			return nil, fmt.Errorf("calls[%d].to: %w", i, err)
		}
		val := big.NewInt(0)
		if strings.TrimSpace(it.Value) != "" {
			var ok bool
			val, ok = new(big.Int).SetString(strings.TrimSpace(it.Value), 0)
			if !ok || val.Sign() < 0 {
				return nil, fmt.Errorf("calls[%d].value: invalid amount %q", i, it.Value)
			}
		}
		data, err := bncli.DecodeHex(it.Data)
		if err != nil {
			return nil, fmt.Errorf("calls[%d].data: %w", i, err)
		}
		calls[i] = account.Call{To: to, Value: val, Data: data}
	}
	return calls, nil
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
