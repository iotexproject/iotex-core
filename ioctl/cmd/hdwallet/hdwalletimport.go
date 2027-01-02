// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package hdwallet

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyler-smith/go-bip39"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/pkg/util/fileutil"
)

// Multi-language support
var (
	_importCmdShorts = map[config.Language]string{
		config.English: "import hdwallet using mnemonic",
		config.Chinese: "通过助记词导入钱包",
	}
	_readSecret = util.ReadSecretFromStdin
)

// _hdwalletImportCmd represents the hdwallet import command
var _hdwalletImportCmd = &cobra.Command{
	Use:   "import",
	Short: config.TranslateInLang(_importCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(0),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := hdwalletImport()
		return output.PrintError(err)
	},
}

func hdwalletImport() error {
	if fileutil.FileExists(_hdWalletConfigFile) {
		output.PrintResult("Please run 'ioctl hdwallet delete' before import")
		return nil
	}

	output.PrintQuery("Enter 12 mnemonic words you saved, separated by space\n")

	line, err := _readSecret()
	if err != nil {
		return output.NewError(output.InputError, "failed to get mnemonic", err)
	}
	mnemonic := strings.TrimSpace(line)
	if _, err = bip39.MnemonicToByteArray(mnemonic); err != nil {
		return err
	}

	output.PrintQuery("Set password\n")
	password, err := _readSecret()
	if err != nil {
		return output.NewError(output.InputError, "failed to get password", err)
	}
	output.PrintQuery("Enter password again\n")
	passwordAgain, err := _readSecret()
	if err != nil {
		return output.NewError(output.InputError, "failed to get password", err)
	}
	if password != passwordAgain {
		return output.NewError(output.ValidationError, ErrPasswdNotMatch.Error(), nil)
	}

	out, err := util.EncryptMnemonic(mnemonic, password)
	if err != nil {
		return output.NewError(output.ValidationError, "failed to encrypting mnemonic", err)
	}

	if err := util.WriteHdwallet(_hdWalletConfigFile, out); err != nil {
		return output.NewError(output.WriteFileError,
			fmt.Sprintf("failed to write to config file %s", _hdWalletConfigFile), err)
	}

	output.PrintResult("HDWallet imported successfully. Keep your mnemonic phrase stored in a safe place.")

	return nil
}
