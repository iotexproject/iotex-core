// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contract

import (
	"fmt"
	"os/exec"

	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

// Multi-language support
var (
	_prepareCmdShorts = map[config.Language]string{
		config.English: "Prepare solidity compiler",
		config.Chinese: "准备solidity编译器",
	}
)

var (
	_prepareAssumeYes  bool
	_solVersionChecker = util.SolidityVersion
	_prepareExecCmd    = exec.Command
)

// ContractPrepareCmd represents the contract prepare command
var ContractPrepareCmd = &cobra.Command{
	Use:   "prepare",
	Short: config.TranslateInLang(_prepareCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(0),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := prepare()
		return err
	},
}

func init() {
	ContractPrepareCmd.Flags().BoolVarP(&_prepareAssumeYes, "assume-yes", "y", false,
		"answer yes for all confirmations")
}

func prepare() error {
	_, err := _solVersionChecker(_solCompiler)
	if err != nil {
		cmdString := "curl -fsSL https://raw.githubusercontent.com/iotexproject/iotex-core/master/install-solc.sh | sh"
		if !_prepareAssumeYes {
			confirmed, confirmErr := output.Confirm(fmt.Sprintf(
				"This will download and execute an external install script:\n  %s\nPlease confirm your action.\n",
				cmdString,
			))
			if confirmErr != nil {
				return output.NewError(output.InputError, "use -y flag to skip confirmation", confirmErr)
			}
			if !confirmed {
				return nil
			}
		}
		cmd := _prepareExecCmd("bash", "-c", "set -o pipefail; "+cmdString)
		output.PrintResult("Preparing solidity compiler ...\n")

		err = cmd.Run()
		if err != nil {
			return output.NewError(output.UpdateError, "failed to prepare solc", err)
		}
	}
	solc, err := _solVersionChecker(_solCompiler)
	if err != nil {
		return output.NewError(output.CompilerError, "solidity compiler not ready", err)
	}
	if !checkCompilerVersion(solc) {
		return output.NewError(output.CompilerError,
			fmt.Sprintf("unsupported solc version %d.%d.%d, expects solc version 0.5.17",
				solc.Major, solc.Minor, solc.Patch), nil)
	}

	output.PrintResult("Solidity compiler is ready now.")
	return nil
}
