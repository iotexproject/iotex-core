// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"os"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/account"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

func main() {
	rootCmd := cmd.NewXctl()
	if err := output.Execute(rootCmd); err != nil {
		os.Exit(1)
	}
}

func init() {
	account.CryptoSm2 = true
}
