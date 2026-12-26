// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqcrypto

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// acvpFile is one testdata/acvp-*.json.gz file: the NIST ACVP keyGen and
// external pure-interface sigVer cases of one parameter set (see
// testdata/README.md). Byte fields are hex.
type acvpFile struct {
	Source       string `json:"source"`
	ParameterSet string `json:"parameterSet"`
	KeyGen       []struct {
		TcID   int    `json:"tcId"`
		Seed   string `json:"seed"`   // ML-DSA ξ
		SkSeed string `json:"skSeed"` // SLH-DSA
		SkPrf  string `json:"skPrf"`  // SLH-DSA
		PkSeed string `json:"pkSeed"` // SLH-DSA
		Pk     string `json:"pk"`
		Sk     string `json:"sk"`
	} `json:"keyGen"`
	SigVer []struct {
		TcID       int    `json:"tcId"`
		Pk         string `json:"pk"`
		Message    string `json:"message"`
		Context    string `json:"context"`
		Signature  string `json:"signature"`
		TestPassed bool   `json:"testPassed"`
		Reason     string `json:"reason"`
	} `json:"sigVer"`
}

var acvpSuites = []struct {
	alg              uint16
	file             string
	keyGens, sigVers int
}{
	{AlgMLDSA65, "testdata/acvp-mldsa65.json.gz", 25, 15},
	{AlgSLHDSASHA2192s, "testdata/acvp-slhdsa-sha2-192s.json.gz", 10, 14},
	{AlgSLHDSASHAKE192s, "testdata/acvp-slhdsa-shake-192s.json.gz", 10, 14},
}

func loadACVP(t testing.TB, alg uint16, path string) *acvpFile {
	t.Helper()
	r := require.New(t)
	f, err := os.Open(path)
	r.NoError(err)
	defer f.Close()
	zr, err := gzip.NewReader(f)
	r.NoError(err)
	defer zr.Close()
	var v acvpFile
	r.NoError(json.NewDecoder(zr).Decode(&v))
	info, err := Lookup(alg)
	r.NoError(err)
	r.Equal(info.Name, v.ParameterSet)
	r.True(strings.HasPrefix(v.Source, "usnistgov/ACVP-Server@"))
	return &v
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// TestACVPKeyGen checks GenerateKey against the NIST ACVP keyGen vectors:
// the seed is read from rand in the order FIPS 204 / FIPS 205 specify and
// the keys use the FIPS encodings.
func TestACVPKeyGen(t *testing.T) {
	t.Parallel()
	for _, s := range acvpSuites {
		t.Run(s.file, func(t *testing.T) {
			t.Parallel()
			testACVPKeyGen(t, s.alg, s.file, s.keyGens)
		})
	}
}

func testACVPKeyGen(t *testing.T, alg uint16, file string, want int) {
	v := loadACVP(t, alg, file)
	require.Len(t, v.KeyGen, want, v.ParameterSet)
	for _, tc := range v.KeyGen {
		seed := unhex(t, tc.Seed+tc.SkSeed+tc.SkPrf+tc.PkSeed)
		rd := bytes.NewReader(seed)
		pub, priv, err := GenerateKey(alg, rd)
		require.NoError(t, err, "%s tc %d", v.ParameterSet, tc.TcID)
		require.Zero(t, rd.Len(), "%s tc %d: seed not fully consumed", v.ParameterSet, tc.TcID)
		require.Equal(t, unhex(t, tc.Pk), pub, "%s tc %d", v.ParameterSet, tc.TcID)
		require.Equal(t, unhex(t, tc.Sk), priv, "%s tc %d", v.ParameterSet, tc.TcID)
	}
}

// TestACVPSigVer checks Verify against the NIST ACVP sigVer vectors for the
// external, pure interface, the only one IoTeX uses (IIP-64 §3.2): valid
// signatures verify, and modified messages, modified signature components
// and wrong-length signatures are rejected with the expected error.
func TestACVPSigVer(t *testing.T) {
	for _, s := range acvpSuites {
		v := loadACVP(t, s.alg, s.file)
		require.Len(t, v.SigVer, s.sigVers, v.ParameterSet)
		var valid, invalid int
		for _, tc := range v.SigVer {
			pub, msg, ctx, sig := unhex(t, tc.Pk), unhex(t, tc.Message), unhex(t, tc.Context), unhex(t, tc.Signature)
			err := Verify(s.alg, pub, msg, ctx, sig)
			switch {
			case tc.TestPassed:
				valid++
				require.NoError(t, err, "%s tc %d", v.ParameterSet, tc.TcID)
				// The same vector under any other algorithm ID must fail.
				for _, other := range Schemes() {
					if other.AlgID != s.alg {
						require.Error(t, Verify(other.AlgID, pub, msg, ctx, sig), "%s tc %d as %s", v.ParameterSet, tc.TcID, other.Name)
					}
				}
			case strings.Contains(tc.Reason, "too small") || strings.Contains(tc.Reason, "too large"):
				invalid++
				require.ErrorIs(t, err, ErrInvalidSignature, "%s tc %d (%s)", v.ParameterSet, tc.TcID, tc.Reason)
			default:
				invalid++
				require.ErrorIs(t, err, ErrVerifyFailed, "%s tc %d (%s)", v.ParameterSet, tc.TcID, tc.Reason)
			}
		}
		require.Positive(t, valid, v.ParameterSet)
		require.Positive(t, invalid, v.ParameterSet)
	}
}
