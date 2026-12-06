// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

func newStatusCmd() *cobra.Command {
	var (
		schemeIDRaw string
		vaultID     uint64
		accountStr  string
	)

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Query cipher tier, bounty vault jackpot, Shield/Sword pools, and accounting from 0x670001/0x670002",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true

			var (
				schemePtr  *uint16
				vaultPtr   *uint64
				accountPtr *common.Address
			)
			if schemeIDRaw != "" {
				sid, err := bncli.ParseSchemeID(schemeIDRaw)
				if err != nil {
					return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
				}
				schemePtr = &sid
			}
			if vaultID > 0 {
				vaultPtr = &vaultID
			}
			if accountStr != "" {
				addr, err := bncli.ParseCommonAddress(accountStr)
				if err != nil {
					return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
				}
				accountPtr = &addr
			}

			client, closeClient, err := openClient(false)
			if err != nil {
				return output.PrintError(err)
			}
			defer closeClient()

			rep, err := bncli.QueryStatus(client, schemePtr, vaultPtr, accountPtr)
			if err != nil {
				return output.PrintError(output.NewError(output.APIError, err.Error(), nil))
			}
			printCmdResult(cmd, rep)
			return nil
		},
	}

	cmd.Flags().StringVar(&schemeIDRaw, "scheme-id", "", "cipher scheme ID (decimal or 0x hex)")
	cmd.Flags().Uint64Var(&vaultID, "vault-id", 0, "bounty vault ID")
	cmd.Flags().StringVar(&accountStr, "account", "", "account address (0x or io1) to query pendingCredit")

	return cmd
}
