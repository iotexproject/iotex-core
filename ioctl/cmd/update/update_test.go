// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package update

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

func TestUpdateConfirmationAndValidation(t *testing.T) {
	r := require.New(t)

	origVersion := _versionType
	origAssumeYes := _assumeYes
	origNonInteractive := output.NonInteractive
	origStdin := os.Stdin
	t.Cleanup(func() {
		_versionType = origVersion
		_assumeYes = origAssumeYes
		output.NonInteractive = origNonInteractive
		os.Stdin = origStdin
	})

	_assumeYes = false
	_versionType = "invalid"
	err := update()
	r.Error(err)
	var outErr output.ErrorMessage
	r.True(errors.As(err, &outErr))
	r.Equal(output.FlagError, outErr.Code)

	_versionType = "stable"
	output.NonInteractive = true
	err = update()
	r.Error(err)
	r.Contains(err.Error(), "use -y flag to skip confirmation")
	r.True(errors.As(err, &outErr))
	r.Equal(output.InputError, outErr.Code)

	// Declining confirmation returns nil without running the external script.
	output.NonInteractive = false
	stdinR, stdinW, err := os.Pipe()
	r.NoError(err)
	_, err = stdinW.WriteString("no\n")
	r.NoError(err)
	r.NoError(stdinW.Close())
	os.Stdin = stdinR
	t.Cleanup(func() { _ = stdinR.Close() })

	r.NoError(update())
}

func TestUpdateUsesPipefail(t *testing.T) {
	r := require.New(t)

	origVersion := _versionType
	origAssumeYes := _assumeYes
	origExec := _execCommand
	t.Cleanup(func() {
		_versionType = origVersion
		_assumeYes = origAssumeYes
		_execCommand = origExec
	})

	_assumeYes = true
	for _, version := range []string{"stable", "unstable"} {
		t.Run(version, func(t *testing.T) {
			_versionType = version
			var gotName string
			var gotArgs []string
			_execCommand = func(name string, args ...string) *exec.Cmd {
				gotName = name
				gotArgs = append([]string(nil), args...)
				// Verify pipefail actually propagates upstream pipeline failures.
				return exec.Command("bash", "-c", "set -o pipefail; false | sh")
			}

			err := update()
			r.Error(err)
			var outErr output.ErrorMessage
			r.True(errors.As(err, &outErr))
			r.Equal(output.UpdateError, outErr.Code)

			r.Equal("bash", gotName)
			r.Len(gotArgs, 2)
			r.Equal("-c", gotArgs[0])
			r.True(strings.HasPrefix(gotArgs[1], "set -o pipefail; curl -fsSL "))
		})
	}
}
