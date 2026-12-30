// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package config

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

const (
	overwritePath = "_overwritePath"
	secretPath    = "_secretPath"
	subChainPath  = "_subChainPath"
)

var (
	_overwritePath string
	_secretPath    string
	_subChainPath  string
)

func makePathAndWriteFile(cfgStr, flagForPath string) (err error) {
	switch flagForPath {
	case overwritePath:
		_overwritePath = filepath.Join(os.TempDir(), "config.yaml")
		err = os.WriteFile(_overwritePath, []byte(cfgStr), 0666)
	case secretPath:
		_secretPath = filepath.Join(os.TempDir(), "secret.yaml")
		err = os.WriteFile(_secretPath, []byte(cfgStr), 0666)
	case subChainPath:
		_subChainPath = filepath.Join(os.TempDir(), "config.yaml")
		err = os.WriteFile(_subChainPath, []byte(cfgStr), 0666)
	}
	return err
}

func resetPathValues(t *testing.T, flagForPath []string) {
	for _, pathValue := range flagForPath {
		switch pathValue {
		case overwritePath:
			err := os.Remove(_overwritePath)
			_overwritePath = ""
			require.NoError(t, err)
		case secretPath:
			err := os.Remove(_secretPath)
			_secretPath = ""
			require.NoError(t, err)
		case subChainPath:
			err := os.Remove(_subChainPath)
			_subChainPath = ""
			require.NoError(t, err)
		}
	}
}

func resetPathValuesWithLookupEnv(t *testing.T, oldEnv string, oldExist bool, flagForPath string) {
	switch flagForPath {
	case overwritePath:
		err := os.Remove(_overwritePath)
		require.NoError(t, err)
		_overwritePath = ""
		if oldExist {
			err = os.Setenv("IOTEX_TEST_NODE_TYPE", oldEnv)
		} else {
			err = os.Unsetenv("IOTEX_TEST_NODE_TYPE")
		}
		require.NoError(t, err)
	case subChainPath:
		err := os.Remove(_subChainPath)
		require.NoError(t, err)
		_subChainPath = ""
		if oldExist {
			err = os.Setenv("IOTEX_TEST_NODE_TYPE", oldEnv)
		} else {
			err = os.Unsetenv("IOTEX_TEST_NODE_TYPE")
		}
		require.NoError(t, err)
	}
}

func generateProducerPrivKey() (crypto.PrivateKey, string, error) {
	sk, err := crypto.GenerateKey()
	cfgStr := fmt.Sprintf(`
chain:
    producerPrivKey: "%s"
`,
		sk.HexString(),
	)
	return sk, cfgStr, err
}

func TestStrs_String(t *testing.T) {
	ss := strs{"test"}
	str := "TEST"
	require.Nil(t, ss.Set(str))
}

func TestNewDefaultConfig(t *testing.T) {
	cfg, err := New([]string{}, []string{})
	require.NoError(t, err)
	genesis.SetGenesisTimestamp(cfg.Genesis.Timestamp)
	require.Equal(t, cfg.Genesis.Timestamp, genesis.Timestamp())
}

func TestNewConfigWithoutValidation(t *testing.T) {
	cfg, err := New([]string{}, []string{}, DoNotValidate)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	exp := Default
	exp.Network.MasterKey = cfg.Chain.ProducerPrivKey
	require.Equal(t, exp, cfg)
}

func TestNewConfigWithWrongConfigPath(t *testing.T) {
	cfg, err := New([]string{"wrong_path", ""}, []string{})
	require.Error(t, err)
	require.Equal(t, Config{}, cfg)
	if strings.Contains(err.Error(),
		"open wrong_path: The system cannot find the file specified") == false { // for Windows
		require.Contains(t, err.Error(), "open wrong_path: no such file or directory")
	}
}

func TestNewConfigWithPlugins(t *testing.T) {
	_plugins := strs{
		"gateway",
	}
	cfg, err := New([]string{}, _plugins)

	require.Nil(t, cfg.Plugins[GatewayPlugin])
	require.NoError(t, err)

	_plugins = strs{
		"trick",
	}

	cfg, err = New([]string{}, _plugins)

	require.Equal(t, Config{}, cfg)
	require.Error(t, err)

	defer func() {
		_plugins = nil
	}()
}

func TestNewConfigWithOverride(t *testing.T) {
	sk, cfgStr, err := generateProducerPrivKey()
	require.NoError(t, err)

	require.NoError(t, makePathAndWriteFile(cfgStr, "_overwritePath"))

	defer resetPathValues(t, []string{"_overwritePath"})

	cfg, err := New([]string{_overwritePath, ""}, []string{})
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, sk.HexString(), cfg.Chain.ProducerPrivKey)
}

func TestNewConfigWithSecret(t *testing.T) {
	sk, cfgStr, err := generateProducerPrivKey()
	require.NoError(t, err)

	require.NoError(t, makePathAndWriteFile(cfgStr, "_overwritePath"))

	require.NoError(t, makePathAndWriteFile(cfgStr, "_secretPath"))

	defer resetPathValues(t, []string{"_overwritePath", "_secretPath"})

	cfg, err := New([]string{_overwritePath, _secretPath}, []string{})
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, sk.HexString(), cfg.Chain.ProducerPrivKey)
}

func TestNewConfigWithLookupEnv(t *testing.T) {
	oldEnv, oldExist := os.LookupEnv("IOTEX_TEST_NODE_TYPE")

	_, cfgStr, err := generateProducerPrivKey()
	require.NoError(t, err)
	require.NoError(t, makePathAndWriteFile(cfgStr, "_overwritePath"))

	defer resetPathValuesWithLookupEnv(t, oldEnv, oldExist, "_overwritePath")

	cfg, err := New([]string{_overwritePath, ""}, []string{})
	require.NoError(t, err)
	require.NotNil(t, cfg)

	err = os.Unsetenv("IOTEX_TEST_NODE_TYPE")
	require.NoError(t, err)

	cfg, err = New([]string{_overwritePath, ""}, []string{})
	require.NoError(t, err)
	require.NotNil(t, cfg)
}

func TestValidateDispatcher(t *testing.T) {
	cfg := Default
	require.NoError(t, ValidateDispatcher(cfg))
	cfg.Dispatcher.ActionChanSize = 0
	err := ValidateDispatcher(cfg)
	require.Error(t, err)
	require.Equal(t, ErrInvalidCfg, errors.Cause(err))
	require.True(
		t,
		strings.Contains(err.Error(), "dispatcher chan size should be greater than 0"),
	)
	cfg.Dispatcher.ActionChanSize = 100
	cfg.Dispatcher.BlockChanSize = 0
	err = ValidateDispatcher(cfg)
	require.Error(t, err)
	require.Equal(t, ErrInvalidCfg, errors.Cause(err))
	require.True(
		t,
		strings.Contains(err.Error(), "dispatcher chan size should be greater than 0"),
	)
	cfg.Dispatcher.BlockChanSize = 100
	cfg.Dispatcher.BlockSyncChanSize = 0
	err = ValidateDispatcher(cfg)
	require.Error(t, err)
	require.Equal(t, ErrInvalidCfg, errors.Cause(err))
	require.True(
		t,
		strings.Contains(err.Error(), "dispatcher chan size should be greater than 0"),
	)
}

func TestValidateRollDPoS(t *testing.T) {
	cfg := Default
	cfg.Consensus.Scheme = RollDPoSScheme

	cfg.Consensus.RollDPoS.FSM.EventChanSize = 0
	err := ValidateRollDPoS(cfg)
	require.Error(t, err)
	require.Equal(t, ErrInvalidCfg, errors.Cause(err))
	require.True(
		t,
		strings.Contains(err.Error(), "roll-DPoS event chan size should be greater than 0"),
	)
}

func TestValidateActPool(t *testing.T) {
	cfg := Default
	cfg.ActPool.MaxNumActsPerAcct = 0
	err := ValidateActPool(cfg)
	require.Error(t, err)
	require.Equal(t, ErrInvalidCfg, errors.Cause(err))
	require.True(
		t,
		strings.Contains(
			err.Error(),
			"maximum number of actions per pool or per account cannot be zero or negative",
		),
	)

	cfg.ActPool.MaxNumActsPerAcct = 100
	cfg.ActPool.MaxNumActsPerPool = 0
	err = ValidateActPool(cfg)
	require.Error(t, err)
	require.Equal(t, ErrInvalidCfg, errors.Cause(err))
	require.True(
		t,
		strings.Contains(
			err.Error(),
			"maximum number of actions per pool or per account cannot be zero or negative",
		),
	)

	cfg.ActPool.MaxNumActsPerPool = 99
	err = ValidateActPool(cfg)
	require.Error(t, err)
	require.Equal(t, ErrInvalidCfg, errors.Cause(err))
	require.True(
		t,
		strings.Contains(
			err.Error(),
			"maximum number of actions per pool cannot be less than maximum number of actions per account",
		),
	)
}

func TestBlobConfig(t *testing.T) {
	r := require.New(t)
	cfg := Default
	blocks := uint32(time.Hour / cfg.DardanellesUpgrade.BlockInterval)
	blocks *= (cfg.Chain.BlobStoreRetentionDays - 1) * 24
	r.EqualValues(cfg.Genesis.MinBlocksForBlobRetention, blocks)
}

func TestValidateForkHeights(t *testing.T) {
	r := require.New(t)

	tests := []struct {
		fork   string
		err    error
		errMsg string
	}{
		{
			"Pacific", ErrInvalidCfg, "Pacific is heigher than Aleutian",
		},
		{
			"Aleutian", ErrInvalidCfg, "Aleutian is heigher than Bering",
		},
		{
			"Bering", ErrInvalidCfg, "Bering is heigher than Cook",
		},
		{
			"Cook", ErrInvalidCfg, "Cook is heigher than Dardanelles",
		},
		{
			"Dardanelles", ErrInvalidCfg, "Dardanelles is heigher than Daytona",
		},
		{
			"Daytona", ErrInvalidCfg, "Daytona is heigher than Easter",
		},
		{
			"Easter", ErrInvalidCfg, "Easter is heigher than FairbankMigration",
		},
		{
			"FbkMigration", ErrInvalidCfg, "FairbankMigration is heigher than Fairbank",
		},
		{
			"Fairbank", ErrInvalidCfg, "Fairbank is heigher than Greenland",
		},
		{
			"Greenland", ErrInvalidCfg, "Greenland is heigher than Iceland",
		},
		{
			"Iceland", ErrInvalidCfg, "Iceland is heigher than Jutland",
		},
		{
			"Jutland", ErrInvalidCfg, "Jutland is heigher than Kamchatka",
		},
		{
			"Kamchatka", ErrInvalidCfg, "Kamchatka is heigher than LordHowe",
		},
		{
			"LordHowe", ErrInvalidCfg, "LordHowe is heigher than Midway",
		},
		{
			"Midway", ErrInvalidCfg, "Midway is heigher than Newfoundland",
		},
		{
			"Newfoundland", ErrInvalidCfg, "Newfoundland is heigher than Okhotsk",
		},
		{
			"Okhotsk", ErrInvalidCfg, "Okhotsk is heigher than Palau",
		},
		{
			"Palau", ErrInvalidCfg, "Palau is heigher than Quebec",
		},
		{
			"Quebec", ErrInvalidCfg, "Quebec is heigher than Redsea",
		},
		{
			"Redsea", ErrInvalidCfg, "Redsea is heigher than Sumatra",
		},
		{
			"Sumatra", ErrInvalidCfg, "Sumatra is heigher than Tsunami",
		},
		{
			"Tsunami", ErrInvalidCfg, "Tsunami is heigher than Upernavik",
		},
		{
			"Upernavik", ErrInvalidCfg, "Upernavik is heigher than Vanuatu",
		},
		{
			"Vanuatu", ErrInvalidCfg, "Vanuatu is heigher than Wake",
		},
		{
			"Wake", ErrInvalidCfg, "Wake is heigher than Xingu",
		},
		{
			"Xingu", ErrInvalidCfg, "Xingu is heigher than XinguBeta",
		},
		{
			"XinguBeta", ErrInvalidCfg, "XinguBeta is heigher than Yap",
		},
		{
			"Yap", ErrInvalidCfg, "Yap is heigher than YapBeta",
		},
		{
			"", nil, "",
		},
	}

	for _, v := range tests {
		cfg := newTestCfg(v.fork)
		err := ValidateForkHeights(cfg)
		r.Equal(v.err, errors.Cause(err))
		if err != nil {
			r.Contains(err.Error(), v.errMsg)
		}
	}
}

func newTestCfg(fork string) Config {
	cfg := Default
	switch fork {
	case "Pacific":
		cfg.Genesis.PacificBlockHeight = cfg.Genesis.AleutianBlockHeight + 1
	case "Aleutian":
		cfg.Genesis.AleutianBlockHeight = cfg.Genesis.BeringBlockHeight + 1
	case "Bering":
		cfg.Genesis.BeringBlockHeight = cfg.Genesis.CookBlockHeight + 1
	case "Cook":
		cfg.Genesis.CookBlockHeight = cfg.Genesis.DardanellesBlockHeight + 1
	case "Dardanelles":
		cfg.Genesis.DardanellesBlockHeight = cfg.Genesis.DaytonaBlockHeight + 1
	case "Daytona":
		cfg.Genesis.DaytonaBlockHeight = cfg.Genesis.EasterBlockHeight + 1
	case "Easter":
		cfg.Genesis.EasterBlockHeight = cfg.Genesis.FbkMigrationBlockHeight + 1
	case "FbkMigration":
		cfg.Genesis.FbkMigrationBlockHeight = cfg.Genesis.FairbankBlockHeight + 1
	case "Fairbank":
		cfg.Genesis.FairbankBlockHeight = cfg.Genesis.GreenlandBlockHeight + 1
	case "Greenland":
		cfg.Genesis.GreenlandBlockHeight = cfg.Genesis.IcelandBlockHeight + 1
	case "Iceland":
		cfg.Genesis.IcelandBlockHeight = cfg.Genesis.JutlandBlockHeight + 1
	case "Jutland":
		cfg.Genesis.JutlandBlockHeight = cfg.Genesis.KamchatkaBlockHeight + 1
	case "Kamchatka":
		cfg.Genesis.KamchatkaBlockHeight = cfg.Genesis.LordHoweBlockHeight + 1
	case "LordHowe":
		cfg.Genesis.LordHoweBlockHeight = cfg.Genesis.MidwayBlockHeight + 1
	case "Midway":
		cfg.Genesis.MidwayBlockHeight = cfg.Genesis.NewfoundlandBlockHeight + 1
	case "Newfoundland":
		cfg.Genesis.NewfoundlandBlockHeight = cfg.Genesis.OkhotskBlockHeight + 1
	case "Okhotsk":
		cfg.Genesis.OkhotskBlockHeight = cfg.Genesis.PalauBlockHeight + 1
	case "Palau":
		cfg.Genesis.PalauBlockHeight = cfg.Genesis.QuebecBlockHeight + 1
	case "Quebec":
		cfg.Genesis.QuebecBlockHeight = cfg.Genesis.RedseaBlockHeight + 1
	case "Redsea":
		cfg.Genesis.RedseaBlockHeight = cfg.Genesis.SumatraBlockHeight + 1
	case "Sumatra":
		cfg.Genesis.SumatraBlockHeight = cfg.Genesis.TsunamiBlockHeight + 1
	case "Tsunami":
		cfg.Genesis.TsunamiBlockHeight = cfg.Genesis.UpernavikBlockHeight + 1
	case "Upernavik":
		cfg.Genesis.UpernavikBlockHeight = cfg.Genesis.VanuatuBlockHeight + 1
	case "Vanuatu":
		cfg.Genesis.VanuatuBlockHeight = cfg.Genesis.WakeBlockHeight + 1
	case "Wake":
		cfg.Genesis.WakeBlockHeight = cfg.Genesis.XinguBlockHeight + 1
	case "Xingu":
		cfg.Genesis.XinguBlockHeight = cfg.Genesis.XinguBetaBlockHeight + 1
	case "XinguBeta":
		cfg.Genesis.XinguBetaBlockHeight = cfg.Genesis.YapBlockHeight + 1
	case "Yap":
		cfg.Genesis.YapBlockHeight = cfg.Genesis.YapBetaBlockHeight + 1
	}
	return cfg
}

func TestStakingPatchHeights(t *testing.T) {
	r := require.New(t)

	// the heights moved from chain config to genesis, the values must not change
	r.Equal(uint64(19778037), Default.Genesis.PersistStakingPatchBlock)
	r.Equal(uint64(19778036), Default.Genesis.FixAliasForNonStopHeight)

	// the deprecated chain keys are unset by default
	r.Zero(Default.Chain.PersistStakingPatchBlock)
	r.Zero(Default.Chain.FixAliasForNonStopHeight)

	// a config still carrying the deprecated keys loads and validates, whatever they hold. the
	// published testnet config sets persistStakingPatchBlock to MaxUint64
	for _, v := range []struct {
		persist  uint64
		fixAlias uint64
	}{
		{math.MaxUint64, 0},
		{math.MaxUint64, math.MaxUint64},
		{Default.Genesis.PersistStakingPatchBlock, Default.Genesis.FixAliasForNonStopHeight},
		{100, 100},
	} {
		cfg := Default
		cfg.Chain.PersistStakingPatchBlock = v.persist
		cfg.Chain.FixAliasForNonStopHeight = v.fixAlias
		for _, validate := range Validates {
			r.NoError(validate(cfg))
		}
	}
}

func TestDeprecatedStakingPatchHeightsFromYAML(t *testing.T) {
	r := require.New(t)

	// a testnet-style config file carrying the deprecated keys must still load
	cfgFile, err := os.CreateTemp("", "config")
	r.NoError(err)
	name := cfgFile.Name()
	defer func() {
		r.NoError(cfgFile.Close())
		r.NoError(os.Remove(name))
	}()
	_, err = cfgFile.WriteString("chain:\n  persistStakingPatchBlock: 18446744073709551615\n  fixAliasForNonStopHeight: 18446744073709551615\n")
	r.NoError(err)

	cfg, err := New([]string{name}, nil)
	r.NoError(err)
	r.Equal(uint64(math.MaxUint64), cfg.Chain.PersistStakingPatchBlock)
	// the genesis value is the one in effect
	r.Equal(uint64(19778037), cfg.Genesis.PersistStakingPatchBlock)
	r.Equal(uint64(19778036), cfg.Genesis.FixAliasForNonStopHeight)
}

func TestRemovedIOSwarmSectionFromYAML(t *testing.T) {
	r := require.New(t)

	// a config file that still carries the removed ioswarm section must load,
	// and the rest of the file must still take effect
	name := filepath.Join(t.TempDir(), "config.yaml")
	r.NoError(os.WriteFile(name, []byte(`chain:
  producerPrivKey: "a000000000000000000000000000000000000000000000000000000000000000"
ioswarm:
  enabled: true
  grpcPort: 14689
  swarmApiPort: 14690
  maxAgents: 100
  taskLevel: "L4"
  shadowMode: true
  pollIntervalMs: 1000
  masterSecret: "secret"
  epochRewardIOTX: 0.5
  diffStoreEnabled: true
  diffStorePath: "/var/data/statediffs.db"
  rewardContract: "0x236CBF52125E68Db8fA88b893CcaFB2EE542F2d9"
  reward:
    delegateCutPct: 10
    bonusAccuracyPct: 99.5
api:
  port: 14015
`), 0600))

	for _, load := range []func() (Config, error){
		func() (Config, error) { return New([]string{name}, nil) },
		func() (Config, error) { return NewSub([]string{"", name}) },
	} {
		cfg, err := load()
		r.NoError(err)
		r.Equal("a000000000000000000000000000000000000000000000000000000000000000", cfg.Chain.ProducerPrivKey)
		r.Equal(14015, cfg.API.GRPCPort)
	}
	// a config file without the section loads as before
	cfg, err := New(nil, nil)
	r.NoError(err)
	r.Empty(cfg.IOSwarm)
}

func TestNewSubConfigWithWrongConfigPath(t *testing.T) {
	cfg, err := NewSub([]string{"", "wrong_path"})
	require.Error(t, err)
	require.Equal(t, Config{}, cfg)
	if strings.Contains(err.Error(),
		"open wrong_path: The system cannot find the file specified") == false { // for Windows
		require.Contains(t, err.Error(), "open wrong_path: no such file or directory")
	}
}

func TestNewSubConfigWithSubChainPath(t *testing.T) {
	sk, cfgStr, err := generateProducerPrivKey()
	require.NoError(t, err)
	require.NoError(t, makePathAndWriteFile(cfgStr, "_subChainPath"))

	defer resetPathValues(t, []string{"_subChainPath"})
	cfg, err := NewSub([]string{"", _subChainPath})
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, sk.HexString(), cfg.Chain.ProducerPrivKey)
}

func TestNewSubConfigWithSecret(t *testing.T) {
	sk, cfgStr, err := generateProducerPrivKey()
	require.NoError(t, err)
	require.NoError(t, makePathAndWriteFile(cfgStr, "_subChainPath"))

	require.NoError(t, makePathAndWriteFile(cfgStr, "_secretPath"))

	defer resetPathValues(t, []string{"_subChainPath", "_secretPath"})

	cfg, err := NewSub([]string{"", _subChainPath})
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, sk.HexString(), cfg.Chain.ProducerPrivKey)
}

func TestNewSubConfigWithLookupEnv(t *testing.T) {
	oldEnv, oldExist := os.LookupEnv("IOTEX_TEST_NODE_TYPE")

	_, cfgStr, err := generateProducerPrivKey()
	require.NoError(t, err)

	require.NoError(t, makePathAndWriteFile(cfgStr, "_subChainPath"))

	defer resetPathValuesWithLookupEnv(t, oldEnv, oldExist, "_subChainPath")

	cfg, err := NewSub([]string{"", _subChainPath})
	require.NoError(t, err)
	require.NotNil(t, cfg)

	err = os.Unsetenv("IOTEX_TEST_NODE_TYPE")
	require.NoError(t, err)

	cfg, err = NewSub([]string{"", _subChainPath})
	require.NoError(t, err)
	require.NotNil(t, cfg)
}

func TestNetworkGossipSubFromYAML(t *testing.T) {
	load := func(t *testing.T, network string) (Config, error) {
		name := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(name, []byte("network:\n"+network), 0600))
		return New([]string{name}, nil)
	}
	t.Run("absent", func(t *testing.T) {
		r := require.New(t)
		cfg, err := load(t, "  port: 4689\n")
		r.NoError(err)
		r.False(cfg.Network.GossipSub.IsSet())
		r.Equal(Default.Network.GossipSub, cfg.Network.GossipSub)
	})
	t.Run("tuned", func(t *testing.T) {
		r := require.New(t)
		cfg, err := load(t, "  gossipSub:\n    d: 6\n    dlo: 4\n    dhi: 8\n    heartbeatInterval: 700ms\n")
		r.NoError(err)
		g := cfg.Network.GossipSub
		r.Equal(6, *g.D)
		r.Equal(4, *g.Dlo)
		r.Equal(8, *g.Dhi)
		r.Equal(700*time.Millisecond, *g.HeartbeatInterval)
		r.Nil(g.Dout)
		r.Nil(g.Dlazy)
	})
	for _, tc := range []struct {
		name, yaml, errMsg string
	}{
		// an explicit zero is a value, not "unset"
		{"d zero", "    d: 0\n", "network.gossipSub.d=0 is out of range [1, 16]"},
		{"d negative", "    d: -1\n", "network.gossipSub.d=-1 is out of range"},
		{"dlo above d", "    d: 6\n    dlo: 7\n    dhi: 8\n", "Dlo=7 must not exceed D=6"},
		{"d above dhi", "    d: 9\n    dlo: 4\n    dhi: 8\n", "D=9 must not exceed Dhi=8"},
		{"dout not below d/2", "    d: 4\n    dlo: 3\n    dhi: 8\n", "Dout=2 must be less than D/2=2"},
		{"d too large", "    d: 100\n    dhi: 100\n", "network.gossipSub.d=100 is out of range [1, 16]"},
		{"heartbeat zero", "    heartbeatInterval: 0s\n", "network.gossipSub.heartbeatInterval=0s is out of range"},
		{"heartbeat too long", "    heartbeatInterval: 10s\n", "network.gossipSub.heartbeatInterval=10s is out of range [500ms, 2s]"},
		// values decoding would silently convert
		{"fractional degree", "    dhi: 12.9\n", "network.gossipSub.dhi must be an integer, got 12.9"},
		{"heartbeat without unit", "    heartbeatInterval: 1000000000\n", "network.gossipSub.heartbeatInterval must be a duration with a unit"},
		{"heartbeat quoted without unit", "    heartbeatInterval: \"1000\"\n", "cannot unmarshal !!str `1000` into time.Duration"},
		{"unknown key", "    dscore: 4\n", "dscore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(t, "  gossipSub:\n"+tc.yaml)
			require.ErrorContains(t, err, tc.errMsg)
		})
	}
}
