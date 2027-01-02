// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"

	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/alias"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

// Multi-language support
var (
	_xrc20CmdShorts = map[config.Language]string{
		config.English: "Support ERC20 standard command-line",
		config.Chinese: "使ioctl命令行支持ERC20标准",
	}
	_flagContractAddressUsages = map[config.Language]string{
		config.English: "set contract address",
		config.Chinese: "设定合约地址",
	}
	_flagXrc20EndPointUsages = map[config.Language]string{
		config.English: "set endpoint for once",
		config.Chinese: "一次设置端点",
	}
	_flagXrc20InsecureUsages = map[config.Language]string{
		config.English: "insecure connection for once (default false)",
		config.Chinese: "一次不安全的连接（默认为false）",
	}
)

// Xrc20Cmd represent xrc20 standard command-line
var Xrc20Cmd = &cobra.Command{
	Use:   "xrc20",
	Short: config.TranslateInLang(_xrc20CmdShorts, config.UILanguage),
}

var _xrc20ContractAddress string

func xrc20Contract() (address.Address, error) {
	addr, err := alias.IOAddress(_xrc20ContractAddress)
	if err != nil {
		return nil, output.NewError(output.FlagError, "invalid xrc20 address flag", err)
	}
	return addr, nil
}

type amountMessage struct {
	RawData string `json:"rawData"`
	Decimal string `json:"decimal"`
}

func (m *amountMessage) String() string {
	if output.Format == "" {
		return fmt.Sprintf("Raw output: %s\nOutput in decimal: %s", m.RawData, m.Decimal)
	}
	return output.FormatString(output.Result, m)
}

func init() {
	Xrc20Cmd.AddCommand(_xrc20TotalSupplyCmd)
	Xrc20Cmd.AddCommand(_xrc20BalanceOfCmd)
	Xrc20Cmd.AddCommand(_xrc20TransferCmd)
	Xrc20Cmd.AddCommand(_xrc20TransferFromCmd)
	Xrc20Cmd.AddCommand(_xrc20ApproveCmd)
	Xrc20Cmd.AddCommand(_xrc20AllowanceCmd)
	Xrc20Cmd.PersistentFlags().StringVarP(&_xrc20ContractAddress, "contract-address", "c", "",
		config.TranslateInLang(_flagContractAddressUsages, config.UILanguage))
	Xrc20Cmd.PersistentFlags().StringVar(&config.ReadConfig.Endpoint, "endpoint",
		config.ReadConfig.Endpoint, config.TranslateInLang(_flagXrc20EndPointUsages, config.UILanguage))
	Xrc20Cmd.PersistentFlags().BoolVar(&config.Insecure, "insecure", config.Insecure,
		config.TranslateInLang(_flagXrc20InsecureUsages, config.UILanguage))
	if err := cobra.MarkFlagRequired(Xrc20Cmd.PersistentFlags(), "contract-address"); err != nil {
		fmt.Printf("failed to mark flag: %v\n", err)
	}
}

func parseDecimalsResult(resultHex string) (uint8, error) {
	clean := strings.TrimSpace(resultHex)
	clean = strings.TrimPrefix(strings.TrimPrefix(clean, "0x"), "0X")
	if clean == "" {
		return 0, nil
	}
	raw, err := hex.DecodeString(clean)
	if err != nil {
		return 0, output.NewError(output.ConvertError, "failed to decode decimals() result hex", err)
	}
	if len(raw) != 32 {
		return 0, output.NewError(output.ConvertError,
			fmt.Sprintf("invalid decimals() ABI return length: got %d bytes, want 32", len(raw)), nil)
	}
	for _, b := range raw[:31] {
		if b != 0 {
			return 0, output.NewError(output.ConvertError, "decimals() value exceeds uint8 range (0-255)", nil)
		}
	}
	return raw[31], nil
}

func formatXrc20ConfirmNote(actionName string, contract address.Address, humanAmount string, decimals uint8, rawAmount *big.Int) string {
	return fmt.Sprintf(
		"XRC20 %s:\n  contract: %s\n  amount: %s\n  resolved decimals: %d\n  raw base units: %s",
		actionName, contract.String(), humanAmount, decimals, rawAmount.String(),
	)
}

func parseAmount(contract address.Address, amount string) (*big.Int, uint8, error) {
	decimalBytecode, err := hex.DecodeString("313ce567")
	if err != nil {
		return nil, 0, output.NewError(output.ConvertError, "failed to decode 313ce567", err)
	}
	result, err := Read(contract, "0", decimalBytecode)
	if err != nil {
		return nil, 0, output.NewError(0, "failed to read contract", err)
	}

	decimals, err := parseDecimalsResult(result)
	if err != nil {
		return nil, 0, err
	}

	rawAmount, err := util.StringToRau(amount, int(decimals))
	if err != nil {
		return nil, 0, err
	}
	return rawAmount, decimals, nil
}
