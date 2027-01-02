// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package alias

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	yaml "gopkg.in/yaml.v2"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/validator"
)

// Multi-language support
var (
	_importCmdShorts = map[config.Language]string{
		config.English: "Import aliases",
		config.Chinese: "导入别名",
	}
	_importCmdUses = map[config.Language]string{
		config.English: "import 'DATA'",
		config.Chinese: "import '数据'",
	}
	_flagImportFormatUsages = map[config.Language]string{
		config.English: "set format: json/yaml",
		config.Chinese: "设置格式：json / yaml",
	}
	_flagForceImportUsages = map[config.Language]string{
		config.English: "override existing aliases",
		config.Chinese: "覆盖现有别名",
	}
)

// _aliasImportCmd represents the alias import command
var _aliasImportCmd = &cobra.Command{
	Use:   config.TranslateInLang(_importCmdUses, config.UILanguage),
	Short: config.TranslateInLang(_importCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := aliasImport(cmd, args)
		return output.PrintError(err)
	},
}

type importMessage struct {
	ImportedNumber int     `json:"importedNumber"`
	TotalNumber    int     `json:"totalNumber"`
	Imported       []alias `json:"imported"`
	Unimported     []alias `json:"unimported"`
}

func init() {
	_aliasImportCmd.Flags().StringVarP(&_format,
		"format=", "f", "json", config.TranslateInLang(_flagImportFormatUsages, config.UILanguage))
	_aliasImportCmd.Flags().BoolVarP(&_forceImport,
		"force-import", "F", false, config.TranslateInLang(_flagForceImportUsages, config.UILanguage))
}

func parseImportedAliases(format, raw string) (aliases, error) {
	var importedAliases aliases
	switch format {
	default:
		return importedAliases, output.NewError(output.FlagError, fmt.Sprintf("invalid format flag %s", format), nil)
	case "json":
		if err := json.Unmarshal([]byte(raw), &importedAliases); err != nil {
			return importedAliases, output.NewError(output.SerializationError, "failed to unmarshal imported aliases", err)
		}
	case "yaml":
		if err := yaml.Unmarshal([]byte(raw), &importedAliases); err != nil {
			return importedAliases, output.NewError(output.SerializationError, "failed to unmarshal imported aliases", err)
		}
	}
	return importedAliases, nil
}

func validateImportedAliases(entries []alias) error {
	for _, importedAlias := range entries {
		if importedAlias.Name == "" {
			return output.NewError(output.ValidationError, "alias name cannot be empty", nil)
		}
		if err := validator.ValidateAlias(importedAlias.Name); err != nil {
			return output.NewError(output.ValidationError, fmt.Sprintf("invalid alias %q", importedAlias.Name), err)
		}
		if err := validator.ValidateAddress(importedAlias.Address); err != nil {
			return output.NewError(output.ValidationError, fmt.Sprintf("invalid address %q for alias %q", importedAlias.Address, importedAlias.Name), err)
		}
	}
	return nil
}

func aliasImport(cmd *cobra.Command, args []string) error {
	importedAliases, err := parseImportedAliases(_format, args[0])
	if err != nil {
		return err
	}
	if err := validateImportedAliases(importedAliases.Aliases); err != nil {
		return err
	}
	if config.ReadConfig.Aliases == nil {
		config.ReadConfig.Aliases = make(map[string]string)
	}
	aliases := GetAliasMap()
	message := importMessage{TotalNumber: len(importedAliases.Aliases), ImportedNumber: 0}
	for _, importedAlias := range importedAliases.Aliases {
		if !_forceImport && (config.ReadConfig.Aliases[importedAlias.Name] != "" || aliases[importedAlias.Address] != "") {
			message.Unimported = append(message.Unimported, importedAlias)
			continue
		}
		if oldAddr := config.ReadConfig.Aliases[importedAlias.Name]; oldAddr != "" {
			delete(aliases, oldAddr)
		}
		for aliases[importedAlias.Address] != "" {
			delete(config.ReadConfig.Aliases, aliases[importedAlias.Address])
			aliases = GetAliasMap()
		}
		config.ReadConfig.Aliases[importedAlias.Name] = importedAlias.Address
		aliases[importedAlias.Address] = importedAlias.Name
		message.Imported = append(message.Imported, importedAlias)
		message.ImportedNumber++
	}
	out, err := yaml.Marshal(&config.ReadConfig)
	if err != nil {
		return output.NewError(output.SerializationError, "failed to marshal config", err)
	}
	if err := os.WriteFile(config.DefaultConfigFile, out, 0600); err != nil {
		return output.NewError(output.WriteFileError,
			fmt.Sprintf("failed to write to config file %s", config.DefaultConfigFile), err)
	}
	fmt.Println(message.String())
	return nil
}

func (m *importMessage) String() string {
	if output.Format == "" {
		line := fmt.Sprintf("%d/%d aliases imported\nExisted aliases:", m.ImportedNumber, m.TotalNumber)
		for _, alias := range m.Unimported {
			line += fmt.Sprint(" " + alias.Name)
		}
		return line
	}
	return output.FormatString(output.Result, m)
}
