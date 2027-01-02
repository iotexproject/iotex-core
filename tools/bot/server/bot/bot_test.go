// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bot

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/tools/bot/config"
)

func TestCapGasLimit(t *testing.T) {
	tests := []struct {
		name      string
		estimated uint64
		maxLimit  uint64
		want      uint64
	}{
		{"below cap", 100000, 5000000, 100000},
		{"equal to cap", 5000000, 5000000, 5000000},
		{"above cap is clamped", 99999999, 5000000, 5000000},
		{"zero cap leaves estimate", 100000, 0, 100000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, capGasLimit(tc.estimated, tc.maxLimit))
		})
	}
}

func TestSignerSelectionAndConfigHygiene(t *testing.T) {
	t.Run("transfer uses Transfer.Signer, not Xrc20.Signer", func(t *testing.T) {
		cfg := config.Config{}
		cfg.Xrc20.Signer = "1111111111111111111111111111111111111111111111111111111111111111"
		cfg.Transfer.Signer = "not-a-valid-hex-key"
		svc := &Transfer{cfg: cfg}
		require.Error(t, svc.startTransfer())
	})

	t.Run("execution uses Execution.Signer, not Xrc20.Signer", func(t *testing.T) {
		cfg := config.Config{}
		cfg.Xrc20.Signer = "1111111111111111111111111111111111111111111111111111111111111111"
		cfg.Execution.Signer = "not-a-valid-hex-key"
		svc := &Execution{cfg: cfg}
		require.Error(t, svc.start())
	})

	t.Run("config.yaml has no committed private key", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("..", "..", "config.yaml"))
		require.NoError(t, err)
		require.NotContains(t, string(raw), "0d4d9b248110257c575ef2e8d93dd53471d9178984482817dcbd6edb607f8cc5")
		require.False(t, config.Default.API.Insecure)
	})
}
