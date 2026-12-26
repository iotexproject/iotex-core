// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package integration

import (
	"bytes"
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
		{"version", []string{"version"}, false},
		{"quiet version", []string{"version", "--quiet"}, false},
		{"invalid address", []string{"alias", "set", "example", "invalid"}, true},
		{"zero amount", []string{"action", "claim", "--amount", "0"}, true},
		{"explicit reset", []string{"config", "reset"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(binary, append(tc.args, "-o", "json")...)
			cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			require.Empty(t, stderr.String())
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
			case "version", "quiet version":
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

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"text error", []string{"alias", "set", "example", "invalid"}, "invalid address"},
		{"unknown flag", []string{"version", "-o", "json", "--bad-flag"}, "unknown flag"},
		{"unknown command", []string{"-o", "json", "bad-command"}, "unknown command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(binary, tc.args...)
			cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			require.Error(t, cmd.Run())
			require.Contains(t, stderr.String(), tc.want)
		})
	}
}
