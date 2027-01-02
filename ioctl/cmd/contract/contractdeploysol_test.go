// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contract

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common/compiler"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestExpandSolSources(t *testing.T) {
	r := require.New(t)

	dir := t.TempDir()
	a := filepath.Join(dir, "A.sol")
	b := filepath.Join(dir, "B.sol")
	other := filepath.Join(dir, "notes.txt")
	r.NoError(os.WriteFile(a, []byte("// A"), 0o600))
	r.NoError(os.WriteFile(b, []byte("// B"), 0o600))
	r.NoError(os.WriteFile(other, []byte("x"), 0o600))
	// a nested directory should NOT be recursed into
	sub := filepath.Join(dir, "sub")
	r.NoError(os.Mkdir(sub, 0o755))
	r.NoError(os.WriteFile(filepath.Join(sub, "C.sol"), []byte("// C"), 0o600))

	t.Run("directory expands to its .sol files only", func(t *testing.T) {
		got, err := expandSolSources([]string{dir})
		r.NoError(err)
		r.ElementsMatch([]string{a, b}, got)
	})

	t.Run("explicit files are passed through unchanged (backward compatible)", func(t *testing.T) {
		got, err := expandSolSources([]string{a, b})
		r.NoError(err)
		r.Equal([]string{a, b}, got)
	})

	t.Run("mixed files and directories", func(t *testing.T) {
		got, err := expandSolSources([]string{a, sub})
		r.NoError(err)
		r.ElementsMatch([]string{a, filepath.Join(sub, "C.sol")}, got)
	})

	t.Run("missing source errors", func(t *testing.T) {
		_, err := expandSolSources([]string{filepath.Join(dir, "does-not-exist.sol")})
		r.Error(err)
	})
}

func TestAliasInitAmount(t *testing.T) {
	r := require.New(t)

	cmd := &cobra.Command{Use: "deploy"}
	_initialAmountFlag.RegisterCommand(cmd)
	aliasInitAmount(cmd)

	// --amount is accepted as an alias and writes through to the init-amount flag.
	r.NoError(cmd.Flags().Set("amount", "5"))
	r.Equal("5", _initialAmountFlag.Value().(string))

	// the historical --init-amount spelling keeps working.
	r.NoError(cmd.Flags().Set("init-amount", "7"))
	r.Equal("7", _initialAmountFlag.Value().(string))
}

func TestSelectCompiledContract(t *testing.T) {
	r := require.New(t)
	contracts := map[string]*compiler.Contract{
		"A.sol:Token":   {Code: "0x01"},
		"B.sol:Token":   {Code: "0x02"},
		"C.sol:MyToken": {Code: "0x03"},
		"Solo.sol:Solo": {Code: "0x04"},
	}

	// Exact file:name match succeeds.
	name, c, err := selectCompiledContract(contracts, "A.sol:Token")
	r.NoError(err)
	r.Equal("A.sol:Token", name)
	r.Equal("0x01", c.Code)

	// Unambiguous :ContractName match succeeds and does not match partial suffix "MyToken".
	name, c, err = selectCompiledContract(contracts, "Solo")
	r.NoError(err)
	r.Equal("Solo.sol:Solo", name)
	r.Equal("0x04", c.Code)

	// Ambiguous contract name across files is deterministically rejected.
	_, _, err = selectCompiledContract(contracts, "Token")
	r.Error(err)
	r.Contains(err.Error(), "A.sol:Token, B.sol:Token")

	// Partial suffix ("MyToken" should not match "oken").
	_, _, err = selectCompiledContract(contracts, "oken")
	r.Error(err)
}

func TestPackConstructorArguments(t *testing.T) {
	r := require.New(t)
	ctorWithInputs := []map[string]interface{}{
		{
			"type": "constructor",
			"inputs": []map[string]interface{}{
				{"name": "supply", "type": "uint256"},
			},
		},
	}
	ctorNoInputs := []map[string]interface{}{
		{"type": "constructor", "inputs": []map[string]interface{}{}},
	}

	// Missing --with-arguments when constructor requires inputs must error.
	_, err := packConstructorArguments(ctorWithInputs, "")
	r.Error(err)
	r.Contains(err.Error(), "constructor requires 1 argument")

	// Supplying arguments packs cleanly.
	packed, err := packConstructorArguments(ctorWithInputs, `{"supply":"100"}`)
	r.NoError(err)
	r.Len(packed, 32)

	// No-arg constructor with empty arguments succeeds.
	packed, err = packConstructorArguments(ctorNoInputs, "")
	r.NoError(err)
	r.Empty(packed)
}
