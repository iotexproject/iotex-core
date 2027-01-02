// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contract

import (
	"github.com/pkg/errors"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

// Multi-language support
var (
	_prepareCmdShorts = map[config.Language]string{
		config.English: "Prepare solidity compiler",
		config.Chinese: "准备solidity编译器",
	}
	_prepareInfoWarn = map[config.Language]string{
		config.English: "This will download and execute an external installer script to install solc.\nType 'YES' to continue, quit for anything else.",
		config.Chinese: "这将下载并执行外部安装脚本来安装 solc。\n输入 'YES' 以继续, 否则退出",
	}
	_prepareInfoQuit = map[config.Language]string{
		config.English: "quit",
		config.Chinese: "退出",
	}
)

// NewContractPrepareCmd represents the contract prepare command
func NewContractPrepareCmd(client ioctl.Client) *cobra.Command {
	short, _ := client.SelectTranslation(_prepareCmdShorts)

	return &cobra.Command{
		Use:   "prepare",
		Short: short,
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			_, err := util.SolidityVersion(_solCompiler)
			if err != nil {
				cmdString := "curl --proto '=https' --tlsv1.2 -fsSL https://raw.githubusercontent.com/iotexproject/iotex-core/master/install-solc.sh | sh"
				infoWarn, _ := client.SelectTranslation(_prepareInfoWarn)
				infoQuit, _ := client.SelectTranslation(_prepareInfoQuit)
				confirmed, confirmErr := client.AskToConfirm(infoWarn + "\n" + cmdString)
				if confirmErr != nil {
					return errors.Wrap(confirmErr, "failed to ask confirm")
				}
				if !confirmed {
					cmd.Println(infoQuit)
					return nil
				}
				cmd.Println("Preparing solidity compiler ...")

				if err = client.Execute(cmdString); err != nil {
					return errors.Wrap(err, "failed to prepare solc")
				}
			}
			solc, err := util.SolidityVersion(_solCompiler)
			if err != nil {
				return errors.Wrap(err, "solidity compiler not ready")
			}
			if !checkCompilerVersion(solc) {
				return errors.Errorf("unsupported solc version %d.%d.%d, expects solc version 0.8.17\n",
					solc.Major, solc.Minor, solc.Patch)
			}

			cmd.Println("Solidity compiler is ready now.")
			return nil
		},
	}
}
