package action

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_ioctlclient"
)

func TestNewXrc20Cmd(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	client := mock_ioctlclient.NewMockClient(ctrl)
	client.EXPECT().SelectTranslation(gomock.Any()).Return("xrc20", config.English).AnyTimes()
	client.EXPECT().SetEndpointWithFlag(gomock.Any())
	client.EXPECT().SetInsecureWithFlag(gomock.Any())

	cmd := NewXrc20Cmd(client)
	result, err := util.ExecuteCmd(cmd)
	require.NoError(err)
	require.Contains(result, "Available Commands")
}

func TestParseXrc20Decimals(t *testing.T) {
	z31 := strings.Repeat("00", 31)
	tests := []struct {
		name    string
		raw     string
		want    int
		wantErr bool
	}{
		{"empty defaults to 0", "", 0, false},
		{"18 decimals", z31 + "12", 18, false},
		{"0x prefix", "0x" + z31 + "06", 6, false},
		{"unsigned >= 128", z31 + "80", 128, false},
		{"max uint8 255", z31 + "ff", 255, false},
		{"negative string rejected", "-1", 0, true},
		{"short response rejected", "2F", 0, true},
		{"non-zero upper byte rejected", strings.Repeat("00", 30) + "0100", 0, true},
		{"invalid hex rejected", "xxx", 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseXrc20Decimals(tc.raw)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
