package contract

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPackIntegerArguments(t *testing.T) {
	for _, tc := range []struct {
		name    string
		abiType string
		literal string
		want    any
	}{
		{"wide unsigned", "uint256", "9007199254740993", big.NewInt(9007199254740993)},
		{"wide signed", "int256", "-9007199254740993", big.NewInt(-9007199254740993)},
		{"quoted", "uint256", `"9007199254740993"`, big.NewInt(9007199254740993)},
		{"uint64 max", "uint64", "18446744073709551615", uint64(18446744073709551615)},
		{"signed min", "int8", "-128", int8(-128)},
		{"ordinary unsigned", "uint8", "42", uint8(42)},
		{"non-native width", "uint24", "16777215", big.NewInt(16777215)},
		{"signed overflow", "int8", "128", nil},
		{"signed underflow", "int8", "-129", nil},
		{"negative unsigned", "uint8", "-1", nil},
		{"unsigned overflow", "uint24", "16777216", nil},
		{"invalid width", "uint7", "1", nil},
		{"fractional", "uint256", "1.5", nil},
		{"missing", "uint256", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := parseAbi([]byte(`[{"type":"function","name":"setValue","inputs":[{"name":"value","type":"` + tc.abiType + `"}]}]`))
			require.NoError(t, err)
			input := "{}"
			if tc.literal != "" {
				input = `{"value":` + tc.literal + `}`
			}
			got, err := packArguments(target, "setValue", input)
			if tc.want == nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			want, err := target.Pack("setValue", tc.want)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestParseInputRejectsTrailingData(t *testing.T) {
	_, err := parseInput("{} \n\t")
	require.NoError(t, err)

	for _, input := range []string{"{} {}", "{} x", "{} null"} {
		_, err := parseInput(input)
		require.Error(t, err, "%q", input)
	}
}
