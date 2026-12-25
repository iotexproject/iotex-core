package action

import (
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestParseXrc20AmountDecimals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result string
		amount string
		want   string
	}{
		{"empty", "", "5", "5"},
		{"ordinary", strings.Repeat("0", 62) + "12", "0.5", "500000000000000000"},
		{"128 decimals", strings.Repeat("0", 62) + "80", "0." + strings.Repeat("0", 127) + "1", "1"},
		{"255 decimals", strings.Repeat("0", 62) + "ff", "0." + strings.Repeat("0", 254) + "1", "1"},
		{"malformed", "nope", "1", ""},
		{"out of range", strings.Repeat("0", 61) + "100", "1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patch := gomonkey.ApplyFunc(Read, func(ioctl.Client, address.Address, string, []byte, string, uint64) (string, error) {
				return tc.result, nil
			})
			t.Cleanup(patch.Reset)
			cmd := &cobra.Command{}
			cmd.Flags().String(signerFlagLabel, "", "")
			cmd.Flags().Uint64(gasLimitFlagLabel, 0, "")
			got, err := parseAmount(nil, cmd, identityset.Address(0), tc.amount)
			if tc.want == "" {
				require.ErrorContains(t, err, "failed to convert string into uint8")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.String())
		})
	}
}
