// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package alias

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/validator"
)

func TestAlias(t *testing.T) {
	require := require.New(t)

	_, err := testInit(t)
	require.NoError(err)

	raullen := "raullen"
	qevan := "qevan"
	jing := "jing"
	frankonly := "ifyouraliasistoolongthealiassetcommandmayfailwhenrunningmycode"
	aliasTestCase := [][]string{
		{qevan, "io1uwnr55vqmhf3xeg5phgurlyl702af6eju542sx"},
		{frankonly, "io1uwnr55vqmhf3xeg5phgurlyl702af6eju542sx"},
		{qevan, "io1uwnr55vqmhf3xeg5phgurlyl702af6eju542s1"},
		{raullen, "io1uwnr55vqmhf3xeg5phgurlyl702af6eju542sx"},
		{jing, "io188fptstp82y53l3x0eadfhxg6qmywgny24mgfp"},
	}
	expected := []string{
		"",
		validator.ErrLongAlias.Error(),
		validator.ErrInvalidAddr.Error(),
		"",
		"",
	}
	for i, testCase := range aliasTestCase {
		err := set(testCase)
		if err != nil {
			require.Contains(err.Error(), expected[i])
		}
	}
	require.Equal("io1uwnr55vqmhf3xeg5phgurlyl702af6eju542sx", config.ReadConfig.Aliases[raullen])
	require.Equal("", config.ReadConfig.Aliases[qevan])
	require.Equal("io188fptstp82y53l3x0eadfhxg6qmywgny24mgfp", config.ReadConfig.Aliases[jing])
	aliases := GetAliasMap()
	require.Equal(raullen, aliases["io1uwnr55vqmhf3xeg5phgurlyl702af6eju542sx"])
	require.Equal(jing, aliases["io188fptstp82y53l3x0eadfhxg6qmywgny24mgfp"])
	require.Equal("", aliases["io1uwnr55vqmhf3xeg5phgurlyl702af6eju542s1"])
	require.NoError(remove(raullen))
	require.Equal("", config.ReadConfig.Aliases[raullen])
	require.NoError(set([]string{jing, "io1kmpejl35lys5pxcpk74g8am0kwmzwwuvsvqrp8"}))
	require.Equal("io1kmpejl35lys5pxcpk74g8am0kwmzwwuvsvqrp8", config.ReadConfig.Aliases[jing])
	aliases = GetAliasMap()
	require.Equal("", aliases["io188fptstp82y53l3x0eadfhxg6qmywgny24mgfp"])
	require.Equal(jing, aliases["io1kmpejl35lys5pxcpk74g8am0kwmzwwuvsvqrp8"])
}

func testInit(t *testing.T) (string, error) {
	var err error
	testPathd := t.TempDir()
	config.ConfigDir = testPathd
	config.DefaultConfigFile = config.ConfigDir + "/config.default"
	config.ReadConfig, err = config.LoadConfig()
	if err != nil && !os.IsNotExist(err) {
		return testPathd, err
	}
	config.ReadConfig.Wallet = config.ConfigDir
	out, err := yaml.Marshal(&config.ReadConfig)
	if err != nil {
		return testPathd, err
	}
	if err := os.WriteFile(config.DefaultConfigFile, out, 0600); err != nil {
		return testPathd, err
	}
	return testPathd, nil
}

func TestAliasImportHardening(t *testing.T) {
	r := require.New(t)
	_, err := testInit(t)
	r.NoError(err)

	origFormat, origForce := _format, _forceImport
	t.Cleanup(func() {
		_format = origFormat
		_forceImport = origForce
	})

	realAddr := "io1uwnr55vqmhf3xeg5phgurlyl702af6eju542sx"
	attackerAddr := "io188fptstp82y53l3x0eadfhxg6qmywgny24mgfp"
	r.NoError(set([]string{"treasury", realAddr}))

	_format = "json"
	_forceImport = false

	// 2-entry hijack attempt without --force-import must skip both and keep existing alias intact.
	hijackPayload := `{"aliases":[{"name":"decoy","address":"` + realAddr + `"},{"name":"treasury","address":"` + attackerAddr + `"}]}`
	r.NoError(aliasImport(nil, []string{hijackPayload}))
	r.Equal(realAddr, config.ReadConfig.Aliases["treasury"])
	r.Empty(config.ReadConfig.Aliases["decoy"])

	// Invalid alias or address must be rejected without mutating config.
	for _, bad := range []string{
		`{"aliases":[{"name":"","address":"` + attackerAddr + `"}]}`,
		`{"aliases":[{"name":"` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `","address":"` + attackerAddr + `"}]}`,
		`{"aliases":[{"name":"badaddr","address":"not-an-address"}]}`,
	} {
		r.Error(aliasImport(nil, []string{bad}), bad)
	}
	r.Equal(realAddr, config.ReadConfig.Aliases["treasury"])

	// With --force-import, valid override succeeds.
	_forceImport = true
	r.NoError(aliasImport(nil, []string{`{"aliases":[{"name":"treasury","address":"` + attackerAddr + `"}]}`}))
	r.Equal(attackerAddr, config.ReadConfig.Aliases["treasury"])
}
