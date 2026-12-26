package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Keep the CLI's config initialization out of the test process.
func TestJSONOutput(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "ioctl.exe")
	build := exec.Command("go", "build", "-o", binary, "..")
	log, err := build.CombinedOutput()
	require.NoError(t, err, "%s", log)

	for _, tc := range []struct {
		name string
		args []string
		fail bool
	}{
		{"first run", []string{"alias", "list"}, false},
		{"version", []string{"version", "--quiet"}, false},
		{"invalid address", []string{"alias", "set", "example", "invalid"}, true},
		{"zero amount", []string{"action", "claim", "--amount", "0"}, true},
		{"explicit reset", []string{"config", "reset"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(binary, append(tc.args, "-o", "json")...)
			cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
			out, err := cmd.Output()
			var result struct {
				Type    string          `json:"messageType"`
				Message json.RawMessage `json:"message"`
			}
			require.NoError(t, json.Unmarshal(out, &result), "%s", out)
			if tc.fail {
				require.Equal(t, "error", result.Type)
				require.Error(t, err)
				require.Equal(t, 1, cmd.ProcessState.ExitCode())
				return
			}
			require.NoError(t, err)
			require.Equal(t, "result", result.Type)
			switch tc.name {
			case "version":
				var version struct {
					StandaloneVersion string `json:"standaloneVersion"`
				}
				require.NoError(t, json.Unmarshal(result.Message, &version))
				require.NotEmpty(t, version.StandaloneVersion)
			case "explicit reset":
				require.JSONEq(t, `"Config set to default values"`, string(result.Message))
			}
		})
	}
}
