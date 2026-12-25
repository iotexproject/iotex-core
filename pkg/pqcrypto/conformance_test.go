// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqcrypto

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type standardsLeanFile struct {
	Source string `json:"source"`
	KeyGen []struct {
		ParameterSet string `json:"parameterSet"`
		Seed         string `json:"seed"`
		SkSeed       string `json:"skSeed"`
		SkPrf        string `json:"skPrf"`
		PkSeed       string `json:"pkSeed"`
		Pk           string `json:"pk"`
		Sk           string `json:"sk"`
	} `json:"keygen"`
	Verify []struct {
		ParameterSet string `json:"parameterSet"`
		Pk           string `json:"pk"`
		Message      string `json:"message"`
		Signature    string `json:"signature"`
		Context      string `json:"context"`
		Valid        bool   `json:"valid"`
	} `json:"verify"`
}

func algIDForParameterSet(t *testing.T, name string) uint16 {
	t.Helper()
	switch name {
	case "ML-DSA-65":
		return AlgMLDSA65
	case "SLH-DSA-SHA2-192s":
		return AlgSLHDSASHA2192s
	case "SLH-DSA-SHAKE-192s":
		return AlgSLHDSASHAKE192s
	default:
		t.Fatalf("unexpected parameter set %q", name)
		return 0
	}
}

// TestStandardsLeanCrossVectors checks GenerateKey and Verify against
// independent vectors validated by the Lean 4 executable FIPS 204/205
// specifications in anthropics/crypto-notes (000014-standards).
func TestStandardsLeanCrossVectors(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/standards-lean-vectors.json")
	require.NoError(t, err)
	var f standardsLeanFile
	require.NoError(t, json.Unmarshal(raw, &f))
	require.True(t, strings.HasPrefix(f.Source, "anthropics/crypto-notes@"))
	require.NotEmpty(t, f.KeyGen)
	require.NotEmpty(t, f.Verify)

	for i, tc := range f.KeyGen {
		alg := algIDForParameterSet(t, tc.ParameterSet)
		seed := unhex(t, tc.Seed+tc.SkSeed+tc.SkPrf+tc.PkSeed)
		rd := bytes.NewReader(seed)
		pub, priv, err := GenerateKey(alg, rd)
		require.NoError(t, err, "keygen %d (%s)", i, tc.ParameterSet)
		require.Zero(t, rd.Len(), "keygen %d (%s): seed not fully consumed", i, tc.ParameterSet)
		require.Equal(t, unhex(t, tc.Pk), pub, "keygen %d (%s) pk", i, tc.ParameterSet)
		require.Equal(t, unhex(t, tc.Sk), priv, "keygen %d (%s) sk", i, tc.ParameterSet)
	}

	for i, tc := range f.Verify {
		alg := algIDForParameterSet(t, tc.ParameterSet)
		pub := unhex(t, tc.Pk)
		msg := unhex(t, tc.Message)
		ctx := unhex(t, tc.Context)
		sig := unhex(t, tc.Signature)
		err := Verify(alg, pub, msg, ctx, sig)
		if tc.Valid {
			require.NoError(t, err, "verify %d (%s)", i, tc.ParameterSet)
		} else {
			require.Error(t, err, "verify %d (%s) expected refusal", i, tc.ParameterSet)
		}
	}
}

// TestMLDSA65StructuralRefusalVectors exercises FIPS 204 Algorithm 8 and
// Algorithm 29 (HintBitUnpack / sigDecode) boundary refusal conditions on
// ML-DSA-65 signatures: hint count overflow, non-monotonic cumulative counts,
// duplicate/decreasing hint indices, non-zero trailing hint padding bytes,
// exact ||z||_inf == gamma1 - beta norm violations, c_tilde corruption, and
// pure-mode context separation.
func TestMLDSA65StructuralRefusalVectors(t *testing.T) {
	t.Parallel()

	// ML-DSA-65 FIPS 204 Table 1 layout:
	//   c_tilde: 48 bytes ([0:48])
	//   z:       l=5 polynomials * 256 coeffs * 20 bits = 3200 bytes ([48:3248])
	//   h:       omega=55 hint indices + k=6 cumulative counts = 61 bytes ([3248:3309])
	const (
		cTildeLen = 48
		zOffset   = cTildeLen
		zLen      = 3200
		hOffset   = zOffset + zLen // 3248
		omega     = 55
		kPolys    = 6
		gamma1    = 1 << 19 // 524288
		beta      = 196     // tau * eta = 49 * 4
	)

	// Load a valid NIST ACVP ML-DSA-65 signature as baseline.
	v := loadACVP(t, AlgMLDSA65, "testdata/acvp-mldsa65.json.gz")
	var basePub, baseMsg, baseCtx, baseSig []byte
	for _, tc := range v.SigVer {
		if tc.TestPassed {
			basePub = unhex(t, tc.Pk)
			baseMsg = unhex(t, tc.Message)
			baseCtx = unhex(t, tc.Context)
			baseSig = unhex(t, tc.Signature)
			break
		}
	}
	require.Len(t, baseSig, hOffset+omega+kPolys)
	require.NoError(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, baseSig))

	cloneSig := func() []byte {
		return bytes.Clone(baseSig)
	}

	// setZCoeff0 overwrites the first 20-bit packed coefficient of z[0]
	// (FIPS 204 Algorithm 17 BitPack: packed = gamma1 - z_0, little-endian 20 bits).
	setZCoeff0 := func(sig []byte, packed uint32) {
		sig[zOffset] = byte(packed)
		sig[zOffset+1] = byte(packed >> 8)
		sig[zOffset+2] = (sig[zOffset+2] & 0xF0) | byte((packed>>16)&0x0F)
	}

	t.Run("hint_count_overflow_omega_plus_1", func(t *testing.T) {
		sig := cloneSig()
		sig[hOffset+omega+kPolys-1] = omega + 1
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("hint_count_overflow_0xff", func(t *testing.T) {
		sig := cloneSig()
		sig[hOffset+omega+kPolys-1] = 0xFF
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("hint_non_monotonic_cumulative_counts", func(t *testing.T) {
		sig := cloneSig()
		// Set cumulative counts [2, 1, 1, 1, 1, 1]: k_1 < k_0 violates FIPS 204 Alg 29.
		clear(sig[hOffset:])
		sig[hOffset+0] = 1
		sig[hOffset+1] = 2
		sig[hOffset+omega+0] = 2
		for i := 1; i < kPolys; i++ {
			sig[hOffset+omega+i] = 1
		}
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("hint_duplicate_index_within_polynomial", func(t *testing.T) {
		sig := cloneSig()
		clear(sig[hOffset:])
		// Polynomial 0 has two identical hint indices [5, 5] (not strictly increasing).
		sig[hOffset+0] = 5
		sig[hOffset+1] = 5
		for i := 0; i < kPolys; i++ {
			sig[hOffset+omega+i] = 2
		}
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("hint_decreasing_index_within_polynomial", func(t *testing.T) {
		sig := cloneSig()
		clear(sig[hOffset:])
		// Polynomial 0 has decreasing hint indices [10, 3].
		sig[hOffset+0] = 10
		sig[hOffset+1] = 3
		for i := 0; i < kPolys; i++ {
			sig[hOffset+omega+i] = 2
		}
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("hint_nonzero_trailing_padding", func(t *testing.T) {
		sig := cloneSig()
		used := int(sig[hOffset+omega+kPolys-1])
		require.Less(t, used, omega, "baseline signature should have unused hint padding slots")
		sig[hOffset+used] = 0x01
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("z_exact_upper_norm_bound_gamma1_minus_beta", func(t *testing.T) {
		// z_0 = +(gamma1 - beta) => packed = gamma1 - z_0 = beta (196).
		sig := cloneSig()
		setZCoeff0(sig, beta)
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("z_exact_lower_norm_bound_neg_gamma1_plus_beta", func(t *testing.T) {
		// z_0 = -(gamma1 - beta) => packed = gamma1 - z_0 = 2*gamma1 - beta.
		sig := cloneSig()
		setZCoeff0(sig, 2*gamma1-beta)
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("z_extremal_packed_zero_and_max", func(t *testing.T) {
		sigZero := cloneSig()
		setZCoeff0(sigZero, 0)
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sigZero), ErrVerifyFailed)

		sigMax := cloneSig()
		setZCoeff0(sigMax, (1<<20)-1)
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sigMax), ErrVerifyFailed)
	})

	t.Run("c_tilde_bit_flips", func(t *testing.T) {
		for _, off := range []int{0, cTildeLen / 2, cTildeLen - 1} {
			sig := cloneSig()
			sig[off] ^= 0x01
			require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
		}
	})

	t.Run("all_zero_and_all_ff_inputs", func(t *testing.T) {
		zeroPub := make([]byte, len(basePub))
		zeroSig := make([]byte, len(baseSig))
		ffPub := bytes.Repeat([]byte{0xFF}, len(basePub))
		ffSig := bytes.Repeat([]byte{0xFF}, len(baseSig))
		require.ErrorIs(t, Verify(AlgMLDSA65, zeroPub, baseMsg, baseCtx, zeroSig), ErrVerifyFailed)
		require.ErrorIs(t, Verify(AlgMLDSA65, ffPub, baseMsg, baseCtx, ffSig), ErrVerifyFailed)
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, zeroSig), ErrVerifyFailed)
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, ffSig), ErrVerifyFailed)
	})

	t.Run("empty_ctx_vs_single_zero_byte_ctx_domain_separation", func(t *testing.T) {
		fx := getFixture(t, AlgMLDSA65)
		require.NoError(t, Verify(AlgMLDSA65, fx.pub, testMsg, nil, fx.sigNoCtx))
		require.NoError(t, Verify(AlgMLDSA65, fx.pub, testMsg, []byte{}, fx.sigNoCtx))
		require.ErrorIs(t, Verify(AlgMLDSA65, fx.pub, testMsg, []byte{0x00}, fx.sigNoCtx), ErrVerifyFailed)
	})
}

// TestSLHDSA192sStructuralRefusalVectors verifies that mutating any structural
// region of an SLH-DSA-192s signature (randomizer R, FORS, or hypertree layers)
// or public key (PK.seed / PK.root), or changing the FIPS 205 context from
// empty to a single zero byte, fails closed with ErrVerifyFailed.
func TestSLHDSA192sStructuralRefusalVectors(t *testing.T) {
	t.Parallel()

	// SLH-DSA-192s FIPS 205 Table 2 layout (n=24):
	//   PK:  PK.seed ([0:24]) || PK.root ([24:48]) = 48 bytes
	//   SIG: R ([0:24]) || FORS (k=17, a=14 => 17*(1+14)*24 = 6120 B, [24:6144])
	//        || HT (d=7 layers * (51+9)*24 = 10080 B, [6144:16224]) = 16224 bytes.
	const (
		nBytes   = 24
		forsOff  = nBytes
		htOff    = 24 + 17*15*24 // 6144
		sigBytes = 16224
	)

	for _, alg := range []uint16{AlgSLHDSASHA2192s, AlgSLHDSASHAKE192s} {
		fx := getFixture(t, alg)
		require.Len(t, fx.pub, 2*nBytes)
		require.Len(t, fx.sig, sigBytes)

		t.Run(fx.info.Name, func(t *testing.T) {
			t.Parallel()

			// Signature region mutations: R, FORS start/end, HT start/mid/end.
			for _, off := range []int{0, nBytes - 1, forsOff, htOff - 1, htOff, (htOff + sigBytes) / 2, sigBytes - 1} {
				sig := bytes.Clone(fx.sig)
				sig[off] ^= 0x80
				require.ErrorIs(t, Verify(alg, fx.pub, testMsg, testCtx, sig), ErrVerifyFailed, "sig flip at %d", off)
			}

			// Public key mutations: PK.seed and PK.root.
			for _, off := range []int{0, nBytes - 1, nBytes, 2*nBytes - 1} {
				pub := bytes.Clone(fx.pub)
				pub[off] ^= 0x01
				require.ErrorIs(t, Verify(alg, pub, testMsg, testCtx, fx.sig), ErrVerifyFailed, "pub flip at %d", off)
			}

			// Empty context vs single 0x00 byte context separation.
			require.NoError(t, Verify(alg, fx.pub, testMsg, nil, fx.sigNoCtx))
			require.NoError(t, Verify(alg, fx.pub, testMsg, []byte{}, fx.sigNoCtx))
			require.ErrorIs(t, Verify(alg, fx.pub, testMsg, []byte{0x00}, fx.sigNoCtx), ErrVerifyFailed)

			// Cross-hash-family rejection (SHA2-192s vs SHAKE-192s).
			other := AlgSLHDSASHAKE192s
			if alg == AlgSLHDSASHAKE192s {
				other = AlgSLHDSASHA2192s
			}
			require.ErrorIs(t, Verify(other, fx.pub, testMsg, testCtx, fx.sig), ErrVerifyFailed)
		})
	}
}
