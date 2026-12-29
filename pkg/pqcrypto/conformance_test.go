// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqcrypto

import (
	"bytes"
	cryptorand "crypto/rand"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/stretchr/testify/require"
)

type standardsLeanFile struct {
	Source string `json:"source"`
	KeyGen []struct {
		ParameterSet string `json:"parameterSet"`
		Origin       string `json:"origin"`
		License      string `json:"license"`
		Seed         string `json:"seed"`
		SkSeed       string `json:"skSeed"`
		SkPrf        string `json:"skPrf"`
		PkSeed       string `json:"pkSeed"`
		Pk           string `json:"pk"`
		Sk           string `json:"sk"`
	} `json:"keygen"`
	Verify []struct {
		ParameterSet string `json:"parameterSet"`
		Origin       string `json:"origin"`
		License      string `json:"license"`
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

// TestWipeSLHPrivateKey guards wipeSLHPrivateKey against circl struct field
// renames by verifying that both secret backing slices (SK.seed and SK.prf,
// the first 2*n = 48 bytes of MarshalBinary for 192s) are zeroed in place.
func TestWipeSLHPrivateKey(t *testing.T) {
	t.Parallel()

	const secretPrefixLen = 48 // 2 * n for SLH-DSA-192s (n = 24)
	zeros := make([]byte, secretPrefixLen)

	for _, tc := range []struct {
		name string
		id   slhdsa.ID
	}{
		{"SLH-DSA-SHA2-192s", slhdsa.SHA2_192s},
		{"SLH-DSA-SHAKE-192s", slhdsa.SHAKE_192s},
	} {
		t.Run(tc.name+"/GenerateKey", func(t *testing.T) {
			t.Parallel()
			_, sk, err := slhdsa.GenerateKey(cryptorand.Reader, tc.id)
			require.NoError(t, err)
			// Shallow copy shares the backing arrays of seed and prfKey.
			alias := sk
			before, err := alias.MarshalBinary()
			require.NoError(t, err)
			require.NotEqual(t, zeros, before[:secretPrefixLen])

			wipeSLHPrivateKey(&sk)

			after, err := alias.MarshalBinary()
			require.NoError(t, err)
			require.Equal(t, zeros, after[:secretPrefixLen], "SK.seed and SK.prf backing slices must be zeroed")
		})

		t.Run(tc.name+"/UnmarshalBinary", func(t *testing.T) {
			t.Parallel()
			_, skGen, err := slhdsa.GenerateKey(cryptorand.Reader, tc.id)
			require.NoError(t, err)
			raw, err := skGen.MarshalBinary()
			require.NoError(t, err)
			wipeSLHPrivateKey(&skGen)
			defer clear(raw)

			sk := slhdsa.PrivateKey{ID: tc.id}
			require.NoError(t, sk.UnmarshalBinary(raw))
			alias := sk
			before, err := alias.MarshalBinary()
			require.NoError(t, err)
			require.NotEqual(t, zeros, before[:secretPrefixLen])

			wipeSLHPrivateKey(&sk)

			after, err := alias.MarshalBinary()
			require.NoError(t, err)
			require.Equal(t, zeros, after[:secretPrefixLen], "SK.seed and SK.prf backing slices must be zeroed")
		})
	}
}

type recordingRandReader struct {
	src       io.Reader
	buffers   [][]byte
	snapshots [][]byte
}

func (r *recordingRandReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 {
		r.buffers = append(r.buffers, p[:n])
		r.snapshots = append(r.snapshots, bytes.Clone(p[:n]))
	}
	return n, err
}

// TestGenerateKeyCallerWipesSeedBuffers verifies at the public GenerateKey
// caller level (rather than calling wipeSLHPrivateKey directly) that temporary
// seed buffers filled from rand are zeroed before GenerateKey returns:
//   - ML-DSA-65: the 32-byte seed ξ buffer read in mldsaGenerateKey is zeroed,
//     while the returned encoded key matches NewKeyFromSeed(ξ).
//   - SLH-DSA-192s: circl's slhdsa.GenerateKey passes its SK.seed and SK.prf
//     backing slices directly into rand.Read; defer wipeSLHPrivateKey(&sk) in
//     slhGenerateKey must zero both slices before returning (removing the
//     deferred wipe causes this test to fail).
func TestGenerateKeyCallerWipesSeedBuffers(t *testing.T) {
	t.Parallel()

	t.Run("ML-DSA-65", func(t *testing.T) {
		t.Parallel()
		rec := &recordingRandReader{src: cryptorand.Reader}
		pub, priv, err := GenerateKey(AlgMLDSA65, rec)
		require.NoError(t, err)
		defer clear(priv)

		require.Len(t, rec.buffers, 1)
		require.Len(t, rec.buffers[0], mldsa65.SeedSize)
		zeros := make([]byte, mldsa65.SeedSize)
		require.NotEqual(t, zeros, rec.snapshots[0])
		require.Equal(t, zeros, rec.buffers[0], "mldsaGenerateKey must zero its 32-byte seed buffer before returning")

		var seedArr [mldsa65.SeedSize]byte
		copy(seedArr[:], rec.snapshots[0])
		defer clear(seedArr[:])
		wantPK, wantSK := mldsa65.NewKeyFromSeed(&seedArr)
		defer func() { *wantSK = mldsa65.PrivateKey{} }()
		require.Equal(t, wantPK.Bytes(), pub)
		require.Equal(t, wantSK.Bytes(), priv)
	})

	for _, alg := range []uint16{AlgSLHDSASHA2192s, AlgSLHDSASHAKE192s} {
		info, err := Lookup(alg)
		require.NoError(t, err)
		t.Run(info.Name, func(t *testing.T) {
			t.Parallel()
			rec := &recordingRandReader{src: cryptorand.Reader}
			pub, priv, err := GenerateKey(alg, rec)
			require.NoError(t, err)
			defer clear(priv)

			// FIPS 205 Algorithm 21 reads SK.seed (24 B), SK.prf (24 B), PK.seed (24 B).
			require.Len(t, rec.buffers, 3)
			zeros24 := make([]byte, 24)
			// Verify the returned encoded private key captured the original random seeds
			// before slhGenerateKey wiped sk.seed and sk.prfKey on return.
			require.Equal(t, rec.snapshots[0], priv[:24])
			require.Equal(t, rec.snapshots[1], priv[24:48])
			require.Equal(t, rec.snapshots[2], pub[:24])
			require.NotEqual(t, zeros24, rec.snapshots[0])
			require.NotEqual(t, zeros24, rec.snapshots[1])

			// Both secret slices (SK.seed and SK.prf) must now be zeroed in place!
			require.Equal(t, zeros24, rec.buffers[0], "slhGenerateKey must zero SK.seed backing slice before returning")
			require.Equal(t, zeros24, rec.buffers[1], "slhGenerateKey must zero SK.prf backing slice before returning")
		})
	}
}

// TestStandardsLeanCrossVectors checks GenerateKey and Verify against five
// third-party vectors (NIST ACVP / BoringSSL, pyca/cryptography, Wycheproof)
// collected and cross-checked against a Lean 4 FIPS 204/205 specification in
// anthropics/crypto-notes (000014-standards). Note: this fixture contains no
// SLH-DSA verification vector (SLH-DSA verification is covered by ACVP tests).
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
		require.NotEmpty(t, tc.Origin, "keygen %d missing origin", i)
		require.NotEmpty(t, tc.License, "keygen %d missing license", i)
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
		require.NotEmpty(t, tc.Origin, "verify %d missing origin", i)
		require.NotEmpty(t, tc.License, "verify %d missing license", i)
		alg := algIDForParameterSet(t, tc.ParameterSet)
		pub := unhex(t, tc.Pk)
		msg := unhex(t, tc.Message)
		ctx := unhex(t, tc.Context)
		sig := unhex(t, tc.Signature)
		err := Verify(alg, pub, msg, ctx, sig)
		if tc.Valid {
			require.NoError(t, err, "verify %d (%s)", i, tc.ParameterSet)
		} else {
			// The invalid Wycheproof vector carries a truncated 1,951-byte
			// ML-DSA-65 public key and must be rejected on the length check.
			require.Len(t, pub, 1951, "verify %d (%s) expected 1951-byte truncated pk", i, tc.ParameterSet)
			require.ErrorIs(t, err, ErrInvalidPublicKey, "verify %d (%s) expected ErrInvalidPublicKey", i, tc.ParameterSet)
		}
	}
}

// TestMLDSA65StructuralRefusalVectors checks ML-DSA-65 refusal behavior around
// FIPS 204 Algorithm 21 (HintBitUnpack) and Algorithm 27 (sigDecode):
//
//   - Isolating checks (the mathematical (c_tilde, z, h) tuple is preserved so
//     removing the named HintBitUnpack check would make Verify pass):
//     hint_out_of_order_same_set_isolating, hint_duplicate_index_same_set_isolating,
//     hint_nonzero_trailing_padding_isolating.
//   - Fail-closed malformed-encoding and domain-separation checks (circl's
//     sig.Unpack rejects out-of-range z coefficients and malformed hint counts
//     before hashing mu or recomputing c_tilde; note that because these
//     mutations also alter the decoded (z, h) values, c_tilde recomputation
//     would likewise reject them if the early Unpack guard were removed, so
//     unlike the three isolating cases above they do not isolate a single check):
//     hint_count_overflow, hint_non_monotonic_cumulative_counts, z norm bound
//     (at or above gamma1 - beta) and extremal mutations, c_tilde bit flips,
//     all-zero/all-0xff inputs, and empty vs single-zero-byte context separation.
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

	// Find a valid ML-DSA-65 signature with at least one unused hint slot
	// (used < omega) and at least one polynomial holding >= 2 hints so we can
	// construct same-hint-set isolating mutations for HintBitUnpack.
	findMultiHintPoly := func(sig []byte) (poly, start, end, used int, ok bool) {
		used = int(sig[hOffset+omega+kPolys-1])
		if used >= omega {
			return 0, 0, 0, used, false
		}
		prev := 0
		for p := 0; p < kPolys; p++ {
			cur := int(sig[hOffset+omega+p])
			if cur-prev >= 2 {
				return p, prev, cur, used, true
			}
			prev = cur
		}
		return 0, 0, 0, used, false
	}

	v := loadACVP(t, AlgMLDSA65, "testdata/acvp-mldsa65.json.gz")
	var (
		basePub, baseMsg, baseCtx, baseSig []byte
		hintPoly, hintStart, hintEnd, used int
		found                              bool
	)
	for _, tc := range v.SigVer {
		if !tc.TestPassed {
			continue
		}
		sig := unhex(t, tc.Signature)
		if p, s, e, u, ok := findMultiHintPoly(sig); ok {
			basePub = unhex(t, tc.Pk)
			baseMsg = unhex(t, tc.Message)
			baseCtx = unhex(t, tc.Context)
			baseSig = sig
			hintPoly, hintStart, hintEnd, used = p, s, e, u
			found = true
			break
		}
	}
	require.True(t, found, "expected a valid ACVP ML-DSA-65 signature with used < omega and >= 2 hints in one polynomial")
	require.Len(t, baseSig, hOffset+omega+kPolys)
	require.GreaterOrEqual(t, hintEnd-hintStart, 2)
	require.Less(t, used, omega)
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

	// --- True isolating HintBitUnpack (Algorithm 21) refusal checks ---

	t.Run("hint_out_of_order_same_set_isolating", func(t *testing.T) {
		sig := cloneSig()
		// Swap two strictly increasing hint indices inside the same polynomial.
		// Without the strict-increase check in HintBitUnpack, the decoded hint
		// vector h is bit-for-bit identical and Verify would accept.
		i0, i1 := hOffset+hintStart, hOffset+hintStart+1
		require.Less(t, sig[i0], sig[i1], "baseline hint indices must be strictly increasing")
		sig[i0], sig[i1] = sig[i1], sig[i0]
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("hint_duplicate_index_same_set_isolating", func(t *testing.T) {
		sig := cloneSig()
		// Repeat an existing hint index inside hintPoly, shifting subsequent
		// hint indices right by 1 into the zero padding and bumping cumulative
		// counts from hintPoly onward by 1. Setting the same hint bit twice
		// yields the identical mathematical hint vector h, isolating the
		// strict-increase/no-duplicate check in HintBitUnpack.
		dupPos := hOffset + hintStart
		copy(sig[dupPos+2:hOffset+used+1], sig[dupPos+1:hOffset+used])
		sig[dupPos+1] = sig[dupPos]
		for p := hintPoly; p < kPolys; p++ {
			sig[hOffset+omega+p]++
		}
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("hint_nonzero_trailing_padding_isolating", func(t *testing.T) {
		sig := cloneSig()
		// Set the first unused padding byte to non-zero; the decoded hint
		// vector h is unchanged, isolating the zero-padding check.
		sig[hOffset+used] = 0x01
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	// --- Fail-closed malformed-encoding and domain-separation checks ---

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
		// Cumulative counts [2, 1, 1, 1, 1, 1]: k_1 < k_0 violates Algorithm 21.
		clear(sig[hOffset:])
		sig[hOffset+0] = 1
		sig[hOffset+1] = 2
		sig[hOffset+omega+0] = 2
		for i := 1; i < kPolys; i++ {
			sig[hOffset+omega+i] = 1
		}
		require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
	})

	t.Run("z_at_or_above_upper_norm_bound_gamma1_minus_beta", func(t *testing.T) {
		// FIPS 204 requires ||z||_inf < gamma1 - beta:
		//   z_0 = +(gamma1 - beta)     => packed = gamma1 - z_0 = beta (196)
		//   z_0 = +(gamma1 - beta + 1) => packed = beta - 1 (195)
		for _, packed := range []uint32{beta, beta - 1} {
			sig := cloneSig()
			setZCoeff0(sig, packed)
			require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
		}
	})

	t.Run("z_at_or_above_lower_norm_bound_neg_gamma1_plus_beta", func(t *testing.T) {
		//   z_0 = -(gamma1 - beta)     => packed = gamma1 - z_0 = 2*gamma1 - beta
		//   z_0 = -(gamma1 - beta + 1) => packed = 2*gamma1 - beta + 1
		for _, packed := range []uint32{2*gamma1 - beta, 2*gamma1 - beta + 1} {
			sig := cloneSig()
			setZCoeff0(sig, packed)
			require.ErrorIs(t, Verify(AlgMLDSA65, basePub, baseMsg, baseCtx, sig), ErrVerifyFailed)
		}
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

// TestSLHDSA192sDomainAndCrossFamilyRefusal verifies FIPS 205 empty-context vs
// single-zero-byte context separation and cross-hash-family rejection between
// SLH-DSA-SHA2-192s and SLH-DSA-SHAKE-192s.
func TestSLHDSA192sDomainAndCrossFamilyRefusal(t *testing.T) {
	t.Parallel()

	for _, alg := range []uint16{AlgSLHDSASHA2192s, AlgSLHDSASHAKE192s} {
		fx := getFixture(t, alg)

		t.Run(fx.info.Name, func(t *testing.T) {
			t.Parallel()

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
