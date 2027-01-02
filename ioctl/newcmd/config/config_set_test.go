package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"gopkg.in/yaml.v2"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_ioctlclient"
)

func TestConfigSetCommand(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	client := mock_ioctlclient.NewMockClient(ctrl)
	client.EXPECT().Config().Return(config.Config{}).AnyTimes()
	client.EXPECT().SelectTranslation(gomock.Any()).Return("config set", config.English).AnyTimes()
	client.EXPECT().Insecure().Return(false).AnyTimes()
	testInsecure := true
	callbackInsecure := func(cb func(*bool, string, bool, string)) {
		cb(&testInsecure, "insecure", !testInsecure, "insecure usage")
	}
	client.EXPECT().SetInsecureWithFlag(gomock.Any()).Do(callbackInsecure).AnyTimes()

	t.Run("set config value", func(t *testing.T) {
		client.EXPECT().ConfigFilePath().Return(fmt.Sprintf("%s/%s", t.TempDir(), "config.file"))
		cmd := NewConfigSetCmd(client)
		result, err := util.ExecuteCmd(cmd, "nsv2height", "44")
		require.NoError(err)
		require.Contains(result, "Nsv2height is set to 44\n")
	})

	t.Run("set custom link config value", func(t *testing.T) {
		client.EXPECT().ConfigFilePath().Return(fmt.Sprintf("%s/%s", t.TempDir(), "config.file"))
		client.EXPECT().ReadCustomLink().Return("http://custom-link.com", nil).Times(1)
		cmd := NewConfigSetCmd(client)
		result, err := util.ExecuteCmd(cmd, "explorer", "custom")
		require.NoError(err)
		require.Contains(result, "Explorer is set to custom\n")
	})

	t.Run("config set error", func(t *testing.T) {
		client.EXPECT().ConfigFilePath().Return(fmt.Sprintf("%s/%s", t.TempDir(), "config.file"))
		cmd := NewConfigSetCmd(client)
		_, err := util.ExecuteCmd(cmd, "explorer", "invalid explorer")
		require.Contains(err.Error(), "problem setting config fields [explorer invalid explorer]")
	})

	t.Run("config set too many arguments", func(t *testing.T) {
		cmd := NewConfigSetCmd(client)
		_, err := util.ExecuteCmd(cmd, "explorer", "iotxplorer", "arg2", "arg3", "arg4")
		require.Contains(err.Error(), "accepts 2 arg(s), received 5")
	})

	t.Run("config file path error", func(t *testing.T) {
		client.EXPECT().ConfigFilePath().Return("\x00")
		// use invalid file name to force error
		cmd := NewConfigSetCmd(client)
		_, err := util.ExecuteCmd(cmd, "explorer", "iotxplorer")
		require.Contains(err.Error(), "problem setting config fields [explorer iotxplorer]: failed to write to config file")
	})

	t.Run("endpoint defaults to TLS even when previous config was insecure", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			args       []string
			wantSecure bool
		}{
			{"without --insecure restores TLS", []string{"endpoint", "api.mainnet.iotex.one:443"}, true},
			{"with --insecure disables TLS", []string{"endpoint", "localhost:14014", "--insecure"}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfgPath := filepath.Join(t.TempDir(), "config.default")
				cli := mock_ioctlclient.NewMockClient(ctrl)
				cli.EXPECT().SelectTranslation(gomock.Any()).Return("config set", config.English).AnyTimes()
				cli.EXPECT().Config().Return(config.Config{SecureConnect: false}).Times(1)
				cli.EXPECT().ConfigFilePath().Return(cfgPath).Times(1)

				cmd := NewConfigSetCmd(cli)
				_, err := util.ExecuteCmd(cmd, tc.args...)
				require.NoError(err)

				raw, err := os.ReadFile(cfgPath)
				require.NoError(err)
				var saved config.Config
				require.NoError(yaml.Unmarshal(raw, &saved))
				require.Equal(tc.wantSecure, saved.SecureConnect)
			})
		}
	})
}
