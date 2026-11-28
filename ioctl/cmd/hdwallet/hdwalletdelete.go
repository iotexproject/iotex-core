// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package hdwallet

import (
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

// Multi-language support
var (
	_hdwalletDeleteCmdShorts = map[config.Language]string{
		config.English: "delete hdwallet",
		config.Chinese: "删除钱包",
	}
)

// _hdwalletDeleteCmd represents the hdwallet delete command
var _hdwalletDeleteCmd = &cobra.Command{
	Use:   "delete",
	Short: config.TranslateInLang(_hdwalletDeleteCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(0),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := hdwalletDelete()
		return output.PrintError(err)
	},
}

func hdwalletDelete() error {
	confirmed, err := output.Confirm("** This is an irreversible action!\n" +
		"Once an hdwallet is deleted, all the assets under this hdwallet may be lost!\n" +
		"Type 'YES' to continue, quit for anything else.")
	if err != nil {
		return output.NewError(output.InputError, "hdwallet delete requires interactive confirmation", err)
	}
	if !confirmed {
		return nil
	}

	return util.RemoveHdwallet(_hdWalletConfigFile)
}
