// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/qsb"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

// Multi-language support
var (
	_stake2GuardCmdShorts = map[config.Language]string{
		config.English: "Asset Shelter quantum-safe staking buckets (IIP-65): guard wallet, bind and guarded operations",
		config.Chinese: "抗量子质押桶（IIP-65）：守护密钥钱包、绑定与受守护操作",
	}
	_stake2GuardCmdLongs = map[config.Language]string{
		config.English: `Asset Shelter: Quantum-Safe Staking Buckets (IIP-65).

A guard is a post-quantum (SLH-DSA-SHA2-192s) key bound to an eligible native
staking bucket (with an optional expiring Scenario 2 SLH-DSA co-signer). Once
bound, only a CALL signed by the guard key (and COSIGN by an active co-signer,
when attached) can unstake, withdraw, transfer, restake, change candidate,
rotate the guard key, or manage the co-signer; any account may submit the
action and pay gas (the sponsor, -s).

Guard keys are derived under QSB-KDF-v1 from a dedicated BIP-39 shelter
mnemonic stored encrypted in --wallet-file. Keep it separate from your everyday
ECDSA keys and back the mnemonic up: losing the guard key locks the bucket.

Operations run online in one step, or offline in several: prepare with
--out FILE, sign / accept / cosign / coaccept on the offline signing device(s),
then submit from any account.`,
		config.Chinese: `抗量子质押桶（IIP-65）。守护密钥由独立的 BIP-39 助记词按 QSB-KDF-v1 派生，加密保存在 --wallet-file。`,
	}
	_stake2GuardFlagWalletFileUsages = map[config.Language]string{
		config.English: "guard wallet file (default <wallet>/guardwallet)",
		config.Chinese: "守护密钥钱包文件（默认 <wallet>/guardwallet）",
	}
	_stake2GuardFlagVaultIndexUsages = map[config.Language]string{
		config.English: "QSB-KDF-v1 vaultIndex parameter for guard key derivation",
		config.Chinese: "守护密钥派生的 QSB-KDF-v1 vaultIndex 参数",
	}
	_stake2GuardFlagWalletPasswordUsages = map[config.Language]string{
		config.English: "guard wallet password (for scripts; prompted if empty)",
		config.Chinese: "守护密钥钱包密码（脚本用；为空时提示输入）",
	}
)

var (
	_guardWalletFile     string
	_guardVaultIndex     uint32
	_guardWalletPassword string
)

// _stake2GuardCmd is the stake2 guard command group.
var _stake2GuardCmd = &cobra.Command{
	Use:   "guard",
	Short: config.TranslateInLang(_stake2GuardCmdShorts, config.UILanguage),
	Long:  config.TranslateInLang(_stake2GuardCmdLongs, config.UILanguage),
}

func init() {
	_stake2GuardCmd.AddCommand(_guardWalletCmd)
	pf := _stake2GuardCmd.PersistentFlags()
	pf.StringVar(&_guardWalletFile, "wallet-file", "", config.TranslateInLang(_stake2GuardFlagWalletFileUsages, config.UILanguage))
	pf.Uint32Var(&_guardVaultIndex, "vault-index", 0, config.TranslateInLang(_stake2GuardFlagVaultIndexUsages, config.UILanguage))
	pf.StringVar(&_guardWalletPassword, "wallet-password", "", config.TranslateInLang(_stake2GuardFlagWalletPasswordUsages, config.UILanguage))
}

func guardWalletFilePath() string {
	if _guardWalletFile != "" {
		return _guardWalletFile
	}
	return filepath.Join(config.ReadConfig.Wallet, "guardwallet")
}

func readSecret(prompt string) (string, error) {
	output.PrintQuery(prompt)
	s, err := util.ReadSecretFromStdin()
	if err != nil {
		return "", output.NewError(output.InputError, "failed to read input", err)
	}
	return s, nil
}

func readNewSecret(what, flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	s, err := readSecret(fmt.Sprintf("Set %s:", what))
	if err != nil {
		return "", err
	}
	again, err := readSecret(fmt.Sprintf("Enter %s again:", what))
	if err != nil {
		return "", err
	}
	if s != again {
		return "", output.NewError(output.ValidationError, what+" does not match", nil)
	}
	return s, nil
}

func unlockGuardWallet(path, password string, vaultIndex uint32) (*qsb.Keyring, error) {
	w, err := openGuardWallet(path, password)
	if err != nil {
		return nil, err
	}
	passphrase := ""
	if w.HasPassphrase {
		if passphrase, err = readSecret("Enter the BIP-39 passphrase of the guard wallet:"); err != nil {
			return nil, err
		}
	}
	k, err := w.Unlock(passphrase, vaultIndex)
	if err != nil {
		return nil, output.NewError(output.ValidationError, "failed to unlock guard wallet", err)
	}
	return k, nil
}

func openGuardWallet(path, password string) (*qsb.Wallet, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, output.NewError(output.ReadFileError,
				fmt.Sprintf("no guard wallet at %s; run 'ioctl stake2 guard wallet create' or 'wallet import'", path), nil)
		}
		return nil, output.NewError(output.ReadFileError, "failed to read guard wallet", err)
	}
	if password == "" {
		if password, err = readSecret(fmt.Sprintf("Enter the password of guard wallet %s:", path)); err != nil {
			return nil, err
		}
	}
	w, err := qsb.DecryptWallet(data, password)
	if err != nil {
		return nil, output.NewError(output.KeystoreError, "failed to decrypt guard wallet", err)
	}
	return w, nil
}

type rawMessage struct{ v any }

func (m rawMessage) String() string               { return "" }
func (m rawMessage) MarshalJSON() ([]byte, error) { return json.Marshal(m.v) }

func printGuardResult(text string, data any) {
	if output.Format == "" {
		fmt.Println(text)
		return
	}
	fmt.Println(output.FormatString(output.Result, rawMessage{data}))
}
