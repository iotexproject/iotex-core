// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

type acvpPQVerifierBundle struct {
	Source string `json:"source"`
	Suites []struct {
		AlgID        uint16 `json:"algId"`
		ParameterSet string `json:"parameterSet"`
		Cases        []struct {
			TcID       int    `json:"tcId"`
			Pk         string `json:"pk"`
			Message    string `json:"message"`
			Context    string `json:"context"`
			Signature  string `json:"signature"`
			TestPassed bool   `json:"testPassed"`
			Reason     string `json:"reason"`
		} `json:"cases"`
	} `json:"suites"`
}

func loadACVPPQVerifierBundle(t testing.TB) *acvpPQVerifierBundle {
	t.Helper()
	r := require.New(t)
	f, err := os.Open("testdata/acvp-pqverifier.json.gz")
	r.NoError(err)
	defer f.Close()
	zr, err := gzip.NewReader(f)
	r.NoError(err)
	defer zr.Close()
	var b acvpPQVerifierBundle
	r.NoError(json.NewDecoder(zr).Decode(&b))
	r.True(strings.HasPrefix(b.Source, "usnistgov/ACVP-Server@"))
	return &b
}

func decodeACVPHex(t testing.TB, s string) []byte {
	t.Helper()
	out, err := hex.DecodeString(s)
	require.NoError(t, err)
	return out
}

// TestPQVerifierNISTACVP verifies all nine active 0x64000B PQVerifier
// algorithms against official NIST FIPS 204 / FIPS 205 ACVP external
// pure-interface sigVer vectors (21 valid, 84 canonical-length invalid,
// 24 non-canonical-length), ensuring CIRCL is independently checked against
// NIST-generated signatures rather than only self-generated ones.
func TestPQVerifierNISTACVP(t *testing.T) {
	t.Parallel()
	b := loadACVPPQVerifierBundle(t)
	require.Len(t, b.Suites, len(pqSpec))

	var totalValid, totalInvalidWord, totalBadSize int
	seen := make(map[uint16]bool, len(pqSpec))
	p := &pqVerifierPrecompile{}

	for _, suite := range b.Suites {
		require.False(t, seen[suite.AlgID], "duplicate suite for algID 0x%04x", suite.AlgID)
		seen[suite.AlgID] = true
		scheme, err := lookupPQScheme(suite.AlgID)
		require.NoError(t, err, "algID 0x%04x", suite.AlgID)
		require.Equal(t, scheme.name, suite.ParameterSet)

		var valid, invalidWord, badSize int
		for _, tc := range suite.Cases {
			pk := decodeACVPHex(t, tc.Pk)
			msg := decodeACVPHex(t, tc.Message)
			ctx := decodeACVPHex(t, tc.Context)
			sig := decodeACVPHex(t, tc.Signature)
			frame := pqFrame(suite.AlgID, ctx, pk, msg, sig)

			reqGas := p.RequiredGas(frame)
			out, remaining, runErr := vm.RunPrecompiledContract(nil, p, PQVerifierPrecompileAddr, frame, vm.GasBudget{ExecutionGas: reqGas}, nil, params.Rules{}, nil)

			switch {
			case tc.TestPassed:
				valid++
				require.NoError(t, runErr, "%s tc %d", suite.ParameterSet, tc.TcID)
				require.Zero(t, remaining.ExecutionGas, "%s tc %d: must consume RequiredGas", suite.ParameterSet, tc.TcID)
				require.Equal(t, pqVerifierTrue, out, "%s tc %d", suite.ParameterSet, tc.TcID)

				// Cross-algorithm confusion check: all nine active schemes have distinct
				// signature sizes, so every mismatched algID must fail closed with
				// ErrPQVerifierMalformedInput and nil output.
				for _, other := range pqSpec {
					if other.algID == suite.AlgID {
						continue
					}
					otherFrame := pqFrame(other.algID, ctx, pk, msg, sig)
					otherOut, otherErr := p.Run(otherFrame)
					require.ErrorIs(t, otherErr, ErrPQVerifierMalformedInput, "%s tc %d under 0x%04x", suite.ParameterSet, tc.TcID, other.algID)
					require.Nil(t, otherOut, "%s tc %d under 0x%04x", suite.ParameterSet, tc.TcID, other.algID)
				}
			case uint64(len(pk)) != scheme.pkSize || uint64(len(sig)) != scheme.sigSize:
				badSize++
				require.ErrorIs(t, runErr, ErrPQVerifierMalformedInput, "%s tc %d (%s)", suite.ParameterSet, tc.TcID, tc.Reason)
				require.Nil(t, out)
			default:
				invalidWord++
				require.NoError(t, runErr, "%s tc %d (%s)", suite.ParameterSet, tc.TcID, tc.Reason)
				require.Zero(t, remaining.ExecutionGas, "%s tc %d", suite.ParameterSet, tc.TcID)
				require.Equal(t, pqVerifierFalse, out, "%s tc %d (%s)", suite.ParameterSet, tc.TcID, tc.Reason)
			}
		}
		require.Positive(t, valid, suite.ParameterSet)
		require.Positive(t, invalidWord, suite.ParameterSet)
		totalValid += valid
		totalInvalidWord += invalidWord
		totalBadSize += badSize
	}
	for _, spec := range pqSpec {
		require.True(t, seen[spec.algID], "missing ACVP suite for algID 0x%04x (%s)", spec.algID, spec.name)
	}
	require.Equal(t, 21, totalValid)
	require.Equal(t, 84, totalInvalidWord)
	require.Equal(t, 24, totalBadSize)
}
