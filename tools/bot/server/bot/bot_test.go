// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bot

import (
	"path/filepath"
	"testing"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/stretchr/testify/require"
	uconfig "go.uber.org/config"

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

	t.Run("transfer rejects negative or invalid amount", func(t *testing.T) {
		sk, err := crypto.GenerateKey()
		require.NoError(t, err)
		defer sk.Zero()

		for _, amount := range []string{"-1", "-1000000", "not-a-number", ""} {
			cfg := config.Config{}
			cfg.Transfer.AmountInRau = amount
			svc := &Transfer{cfg: cfg}
			_, err := svc.transfer(sk)
			require.ErrorContains(t, err, "amount convert error")
		}
	})

	t.Run("config.yaml has no committed private keys and enforces TLS", func(t *testing.T) {
		provider, err := uconfig.NewYAML(uconfig.File(filepath.Join("..", "..", "config.yaml")))
		require.NoError(t, err)
		var cfg config.Config
		require.NoError(t, provider.Get(uconfig.Root).Populate(&cfg))
		require.Empty(t, cfg.Transfer.Signer)
		require.Empty(t, cfg.Xrc20.Signer)
		require.Empty(t, cfg.Execution.Signer)
		require.False(t, cfg.API.Insecure)
		require.False(t, config.Default.API.Insecure)
	})
}
