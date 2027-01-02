// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.
package alias

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_ioctlclient"
)

func TestNewAliasImportCmd(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	client := mock_ioctlclient.NewMockClient(ctrl)
	client.EXPECT().SelectTranslation(gomock.Any()).Return("mockTranslation", config.English).Times(30)
	client.EXPECT().WriteConfig().Return(nil).Times(3)
	client.EXPECT().Config().Return(config.Config{
		Aliases: map[string]string{
			"mhs2": "io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks",
			"yqr":  "io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng",
			"mhs":  "io1tyc2yt68qx7hmxl2rhssm99jxnhrccz9sneh08",
		},
	}).Times(2)

	t.Run("invalid flag", func(t *testing.T) {
		cmd := NewAliasImport(client)
		_, err := util.ExecuteCmd(cmd, "-f", "test", "test")
		require.Error(err)
		require.Contains(err.Error(), "invalid flag")
	})

	t.Run("import alias with json format", func(t *testing.T) {
		cmd := NewAliasImport(client)
		result, err := util.ExecuteCmd(cmd, `{"aliases":[{"name":"mhs2","address":"io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks"}]}`)
		require.NoError(err)
		require.Contains(result, "Existed aliases: mhs2")
	})

	t.Run("import alias with yaml format", func(t *testing.T) {
		cmd := NewAliasImport(client)
		result, err := util.ExecuteCmd(cmd, "-f", "yaml", `aliases:
- name: mhs2
  address: io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks
- name: yqr
  address: io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng
- name: mhs
  address: io1tyc2yt68qx7hmxl2rhssm99jxnhrccz9sneh08`)
		require.NoError(err)
		require.Contains(result, "Existed aliases: mhs2")
	})

	t.Run("force import", func(t *testing.T) {
		client.EXPECT().SetAlias(gomock.Any(), gomock.Any()).Times(1)

		cmd := NewAliasImport(client)
		result, err := util.ExecuteCmd(cmd, "-F", `{"aliases":[{"name":"mhs2","address":"io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks"}]}`)
		require.NoError(err)
		require.Contains(result, "1/1 aliases imported")
	})

	t.Run("failed to unmarshal json imported aliases", func(t *testing.T) {
		cmd := NewAliasImport(client)
		_, err := util.ExecuteCmd(cmd, `""{"name":"d","address":""}""`)
		require.Error(err)
		require.Contains(err.Error(), "failed to unmarshal imported aliases")
	})

	t.Run("failed to unmarshal yaml imported aliases", func(t *testing.T) {
		cmd := NewAliasImport(client)
		_, err := util.ExecuteCmd(cmd, "-f", "yaml", `aliases:
			name: mhs2
			address: io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks`)
		require.Error(err)
		require.Contains(err.Error(), "failed to unmarshal imported aliases")
	})
}

func TestAliasImportHijackAndValidation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	existingCfg := config.Config{
		Aliases: map[string]string{
			"victim": "io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks",
		},
	}

	t.Run("blocks two-step alias hijack without force-import", func(t *testing.T) {
		cli := mock_ioctlclient.NewMockClient(ctrl)
		cli.EXPECT().SelectTranslation(gomock.Any()).Return("mock", config.English).AnyTimes()
		cli.EXPECT().Config().Return(existingCfg).Times(1)
		cli.EXPECT().WriteConfig().Return(nil).Times(1)
		// SetAlias must NEVER be called for either entry.

		payload := `{"aliases":[` +
			`{"name":"decoy","address":"io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks"},` +
			`{"name":"victim","address":"io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng"}` +
			`]}`
		cmd := NewAliasImport(cli)
		res, err := util.ExecuteCmd(cmd, payload)
		require.NoError(t, err)
		require.Contains(t, res, "0/2 aliases imported")
	})

	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"empty alias", `{"aliases":[{"name":"","address":"io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks"}]}`},
		{"too long alias", `{"aliases":[{"name":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","address":"io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks"}]}`},
		{"invalid address", `{"aliases":[{"name":"good","address":"not-an-address"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := mock_ioctlclient.NewMockClient(ctrl)
			cli.EXPECT().SelectTranslation(gomock.Any()).Return("mock", config.English).AnyTimes()
			cmd := NewAliasImport(cli)
			_, err := util.ExecuteCmd(cmd, tc.payload)
			require.Error(t, err)
		})
	}
}
