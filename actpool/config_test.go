// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	uconfig "go.uber.org/config"
	"gopkg.in/yaml.v2"

	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

func TestDefaultConfigBlackList(t *testing.T) {
	r := require.New(t)
	r.Equal(genesis.MainnetSetCodeAuthorityBlackList(), DefaultConfig.BlackList)
	r.Equal(genesis.MainnetSetCodeAuthorityBlackListActiveHeight, DefaultConfig.BlackListActiveHeight)
	r.Equal(genesis.MainnetSetCodeAuthorityBlackListRemoval(), DefaultConfig.BlackListRemoval)
}

func TestConfigRejectBlobTxYAML(t *testing.T) {
	r := require.New(t)
	r.False(DefaultConfig.RejectBlobTx)

	var cfg Config
	r.NoError(yaml.Unmarshal([]byte("rejectBlobTx: true\n"), &cfg))
	r.True(cfg.RejectBlobTx)

	provider, err := uconfig.NewYAML(
		uconfig.Static(DefaultConfig),
		uconfig.Source(strings.NewReader("rejectBlobTx: true\n")),
	)
	r.NoError(err)
	var populated Config
	r.NoError(provider.Get(uconfig.Root).Populate(&populated))
	r.True(populated.RejectBlobTx)
}

func TestConfigFrameTxAdmissionMode(t *testing.T) {
	r := require.New(t)
	r.Equal(FrameTxAdmissionModeAll, DefaultConfig.FrameTxAdmissionMode)

	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", FrameTxAdmissionModeAll},
		{"all", FrameTxAdmissionModeAll},
		{"ALL", FrameTxAdmissionModeAll},
		{"official", FrameTxAdmissionModeOfficial},
		{"Official", FrameTxAdmissionModeOfficial},
		{"off", FrameTxAdmissionModeOff},
		{" OFF ", FrameTxAdmissionModeOff},
	} {
		cfg := DefaultConfig
		cfg.FrameTxAdmissionMode = tc.raw
		mode, err := cfg.ParseFrameTxAdmissionMode()
		r.NoError(err, "raw=%q", tc.raw)
		r.Equal(tc.want, string(mode))
	}

	bad := DefaultConfig
	bad.FrameTxAdmissionMode = "custom"
	_, err := bad.ParseFrameTxAdmissionMode()
	r.Error(err)
	r.Contains(err.Error(), "invalid frameTxAdmissionMode")

	var ycfg Config
	r.NoError(yaml.Unmarshal([]byte("frameTxAdmissionMode: official\n"), &ycfg))
	r.Equal(FrameTxAdmissionModeOfficial, ycfg.FrameTxAdmissionMode)

	provider, err := uconfig.NewYAML(
		uconfig.Static(DefaultConfig),
		uconfig.Source(strings.NewReader("frameTxAdmissionMode: \"off\"\n")),
	)
	r.NoError(err)
	var populated Config
	r.NoError(provider.Get(uconfig.Root).Populate(&populated))
	r.Equal(FrameTxAdmissionModeOff, populated.FrameTxAdmissionMode)
	mode, err := populated.ParseFrameTxAdmissionMode()
	r.NoError(err)
	r.Equal(FrameTxAdmissionModeOff, string(mode))

	// Unquoted YAML 1.1 `off` parses as boolean false -> "false" in uconfig;
	// ParseFrameTxAdmissionMode must reject it with a clear YAML quoting hint.
	unquotedProvider, err := uconfig.NewYAML(
		uconfig.Static(DefaultConfig),
		uconfig.Source(strings.NewReader("frameTxAdmissionMode: off\n")),
	)
	r.NoError(err)
	var unquoted Config
	r.NoError(unquotedProvider.Get(uconfig.Root).Populate(&unquoted))
	_, err = unquoted.ParseFrameTxAdmissionMode()
	r.Error(err)
	r.Contains(err.Error(), `quote "off" in YAML`)
}
