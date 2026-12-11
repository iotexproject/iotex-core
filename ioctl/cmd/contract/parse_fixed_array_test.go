package contract

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPackFixedArrayArguments(t *testing.T) {
	target, err := parseAbi([]byte(`[{"type":"function","name":"setPair","inputs":[{"name":"pair","type":"uint8[2]"}]}]`))
	require.NoError(t, err)
	want, err := target.Pack("setPair", [2]uint8{1, 2})
	require.NoError(t, err)
	got, err := packArguments(target, "setPair", `{"pair":[1,2]}`)
	require.NoError(t, err)
	require.Equal(t, want, got)

	for _, input := range []string{`{"pair":[1]}`, `{"pair":[1,2,3]}`, `{"pair":[]}`, `{"pair":null}`} {
		_, err := packArguments(target, "setPair", input)
		require.ErrorContains(t, err, `failed to parse argument "pair"`, "%s", input)
	}
}
