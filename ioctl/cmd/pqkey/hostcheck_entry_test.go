// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

// TestHostCheckFlagErrorsFromRealEntry drives the real `ioctl` root command, as
// tools/ioctl does, and checks that flag parse errors, including a missing
// --timeout value, come out as a single structured JSON error.
func TestHostCheckFlagErrorsFromRealEntry(t *testing.T) {
	origFormat, origNonInteractive := output.Format, output.NonInteractive
	t.Cleanup(func() { output.Format, output.NonInteractive = origFormat, origNonInteractive })

	cases := map[string][]string{
		"missing value": {"pqkey", "host-check", "--output-format", "json", "--timeout"},
		"unknown flag":  {"pqkey", "host-check", "--output-format", "json", "--nope"},
		"bad duration":  {"pqkey", "host-check", "--output-format", "json", "--timeout", "bogus"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			root := cmd.NewIoctl()
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs(args)
			require.Error(t, root.Execute(), "must exit non-zero")

			var env map[string]any
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &env), "stdout must be exactly one JSON document: %q", stdout.String())
			require.Equal(t, "error", env["messageType"])
			require.Empty(t, stderr.String(), "no cobra text error or usage in JSON mode")
		})
	}
}
