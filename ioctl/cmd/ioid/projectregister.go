package ioid

import (
	"bytes"
	_ "embed" // used to embed contract abi
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/ws"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

// Multi-language support
var (
	_registerUsages = map[config.Language]string{
		config.English: "register [PROJECT_NAME]",
		config.Chinese: "register [项目名称]",
	}
	_registerShorts = map[config.Language]string{
		config.English: "Register project",
		config.Chinese: "注册项目",
	}
	_projectRegisterUsages = map[config.Language]string{
		config.English: "project registry contract address",
		config.Chinese: "项目注册合约地址",
	}
	_projectTypeUsages = map[config.Language]string{
		config.English: "project type, 0 represents hardware, and 1 represents virtual.",
		config.Chinese: "项目类型，0代表硬件，1代表虚拟",
	}
)

// _projectRegisterCmd represents the project register command
var _projectRegisterCmd = &cobra.Command{
	Use:   config.TranslateInLang(_registerUsages, config.UILanguage),
	Short: config.TranslateInLang(_registerShorts, config.UILanguage),
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		err := register(args)
		return output.PrintError(err)
	},
}

var (
	projectRegistry string
	projectType     uint8
	//go:embed contracts/abis/ProjectRegistry.json
	projectRegistryJSON []byte
	projectRegistryABI  abi.ABI
)

func init() {
	var err error
	projectRegistryABI, err = abi.JSON(bytes.NewReader(projectRegistryJSON))
	if err != nil {
		panic(err)
	}

	_projectRegisterCmd.Flags().StringVarP(
		&projectRegistry, "projectRegistry", "p",
		config.ReadConfig.IoidProjectRegisterContract,
		config.TranslateInLang(_projectRegisterUsages, config.UILanguage),
	)
	_projectRegisterCmd.Flags().Uint8VarP(
		&projectType, "projectType", "t",
		0,
		config.TranslateInLang(_projectTypeUsages, config.UILanguage),
	)
}

func register(args []string) error {
	name := args[0]

	caller, err := ws.NewContractCaller(projectRegistryABI, projectRegistry)
	if err != nil {
		return output.NewError(output.SerializationError, "failed to create contract caller", err)
	}

	tx, err := caller.CallAndRetrieveResult("register0", []any{
		name,
		projectType,
	})
	if err != nil {
		if errors.Is(err, ws.ErrUserCancelled) {
			return nil
		}
		return wrapContractCallError(err)
	}

	receipt, err := waitReceiptByActionHash(tx)
	if err != nil {
		return output.NewError(output.UpdateError, "failed to register project", err)
	}

	logs := receipt.ReceiptInfo.Receipt.Logs
	if len(logs) == 0 || len(logs[0].Topics) < 4 {
		return output.NewError(output.APIError,
			fmt.Sprintf("project registration tx %s was mined but no project-id log was found; "+
				"the registration may have reverted, please check the receipt on the explorer", tx), nil)
	}
	projectId := new(big.Int).SetBytes(logs[0].Topics[3])
	fmt.Printf("Registered ioID project id is %s\n", projectId.String())

	return nil
}
