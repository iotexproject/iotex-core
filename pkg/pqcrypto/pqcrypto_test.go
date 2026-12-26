// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqcrypto

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/stretchr/testify/require"
)

var (
	testMsg = []byte("pkg/pqcrypto test message")
	testCtx = []byte("IoTeX-pqcrypto-test-v1")
)

// fixture is a key pair with signatures over testMsg, shared by the tests of
// one scheme because SLH-DSA signing is slow.
type fixture struct {
	info      SchemeInfo
	pub, priv []byte
	sig       []byte // over testMsg with testCtx
	sigNoCtx  []byte // over testMsg with an empty context
	sigMaxCtx []byte // over testMsg with maxCtx
	maxCtx    []byte // MaxContextSize bytes
}

// fixtures holds one lazily built fixture per scheme. The map is filled
// once here and only read afterwards; each entry builds independently, so
// parallel tests of different schemes do not wait on each other.
var fixtures = func() map[uint16]*lazyFixture {
	m := make(map[uint16]*lazyFixture)
	for _, info := range Schemes() {
		m[info.AlgID] = &lazyFixture{}
	}
	return m
}()

type lazyFixture struct {
	once sync.Once
	f    *fixture
	err  error
}

func getFixture(tb testing.TB, alg uint16) *fixture {
	tb.Helper()
	lf, ok := fixtures[alg]
	require.True(tb, ok, "no fixture for alg 0x%04x", alg)
	lf.once.Do(func() { lf.f, lf.err = newFixture(alg) })
	require.NoError(tb, lf.err)
	return lf.f
}

// allFixtures builds the fixtures of every scheme concurrently.
func allFixtures(tb testing.TB) []*fixture {
	tb.Helper()
	infos := Schemes()
	var wg sync.WaitGroup
	for _, info := range infos {
		lf := fixtures[info.AlgID]
		wg.Add(1)
		go func() {
			defer wg.Done()
			lf.once.Do(func() { lf.f, lf.err = newFixture(info.AlgID) })
		}()
	}
	wg.Wait()
	out := make([]*fixture, len(infos))
	for i, info := range infos {
		out[i] = getFixture(tb, info.AlgID)
	}
	return out
}

func newFixture(alg uint16) (*fixture, error) {
	info, err := Lookup(alg)
	if err != nil {
		return nil, err
	}
	f := &fixture{info: info, maxCtx: bytes.Repeat([]byte{0xA5}, MaxContextSize)}
	if f.pub, f.priv, err = GenerateKey(alg, nil); err != nil {
		return nil, err
	}
	// SLH-DSA signing is slow, so sign concurrently.
	jobs := []struct {
		ctx []byte
		out *[]byte
	}{{testCtx, &f.sig}, {nil, &f.sigNoCtx}, {f.maxCtx, &f.sigMaxCtx}}
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			*j.out, errs[i] = Sign(alg, f.priv, testMsg, j.ctx)
		}()
	}
	wg.Wait()
	return f, errors.Join(errs...)
}

func flipBit(b []byte, i int) []byte {
	c := bytes.Clone(b)
	c[i] ^= 0x01
	return c
}

func TestSchemeParameters(t *testing.T) {
	r := require.New(t)
	// Canonical values from IIP-64 §2.2.
	want := []SchemeInfo{
		{AlgID: 0x0002, Name: "ML-DSA-65", Family: FamilyLattice, NISTCategory: 3,
			PublicKeySize: 1952, PrivateKeySize: 4032, SignatureSize: 3309},
		{AlgID: 0x0012, Name: "SLH-DSA-SHA2-192s", Family: FamilyHash, NISTCategory: 3,
			PublicKeySize: 48, PrivateKeySize: 96, SignatureSize: 16224},
		{AlgID: 0x0022, Name: "SLH-DSA-SHAKE-192s", Family: FamilyHash, NISTCategory: 3,
			PublicKeySize: 48, PrivateKeySize: 96, SignatureSize: 16224},
	}
	r.Equal(want, Schemes())
	for _, w := range want {
		got, err := Lookup(w.AlgID)
		r.NoError(err)
		r.Equal(w, got)
	}
	r.Equal(AlgMLDSA65, want[0].AlgID)
	r.Equal(AlgSLHDSASHA2192s, want[1].AlgID)
	r.Equal(AlgSLHDSASHAKE192s, want[2].AlgID)

	// Schemes returns a copy.
	s := Schemes()
	s[0].Name = "mutated"
	r.Equal("ML-DSA-65", Schemes()[0].Name)

	r.Equal("Lattice", FamilyLattice.String())
	r.Equal("Hash", FamilyHash.String())
	r.Equal("Family(0)", Family(0).String())
}

// TestSchemeSizesMatchCircl pins the canonical sizes to the parameter sets
// that actually run.
func TestSchemeSizesMatchCircl(t *testing.T) {
	r := require.New(t)
	ml, err := Lookup(AlgMLDSA65)
	r.NoError(err)
	r.Equal(mldsa65.PublicKeySize, ml.PublicKeySize)
	r.Equal(mldsa65.PrivateKeySize, ml.PrivateKeySize)
	r.Equal(mldsa65.SignatureSize, ml.SignatureSize)
	r.Equal(mldsa65.Scheme().Name(), ml.Name)

	for _, c := range []struct {
		alg uint16
		id  slhdsa.ID
	}{
		{AlgSLHDSASHA2192s, slhdsa.SHA2_192s},
		{AlgSLHDSASHAKE192s, slhdsa.SHAKE_192s},
	} {
		info, err := Lookup(c.alg)
		r.NoError(err)
		sch := c.id.Scheme()
		r.Equal(sch.Name(), info.Name)
		r.Equal(sch.PublicKeySize(), info.PublicKeySize)
		r.Equal(sch.PrivateKeySize(), info.PrivateKeySize)
		r.Equal(sch.SignatureSize(), info.SignatureSize)
	}
}

func TestUnsupportedAlg(t *testing.T) {
	// Well-sized SLH-DSA-192s inputs: the algorithm check must come first.
	pub, priv, sig := make([]byte, 48), make([]byte, 96), make([]byte, 16224)
	// Reserved, inactive, consensus-only, unassigned and experimental IDs.
	// 0x0013 is SLH-DSA-SHA2-192f in IIP-64, which this package does not
	// implement; it must never alias SLH-DSA-SHAKE-192s (0x0022).
	for _, alg := range []uint16{
		0x0000, 0x0001, 0x0003, 0x0010, 0x0011, 0x0013, 0x0014, 0x0015,
		0x0020, 0x0021, 0x0023, 0x0030, 0x0080, 0x0102, 0x1200, 0x8000, 0xFFFF,
	} {
		_, err := Lookup(alg)
		require.ErrorIs(t, err, ErrUnsupportedAlg, "alg 0x%04x", alg)
		require.ErrorIs(t, Verify(alg, pub, testMsg, testCtx, sig), ErrUnsupportedAlg)
		_, err = Sign(alg, priv, testMsg, testCtx)
		require.ErrorIs(t, err, ErrUnsupportedAlg)
		_, _, err = GenerateKey(alg, nil)
		require.ErrorIs(t, err, ErrUnsupportedAlg)
	}
}

func TestSignVerify(t *testing.T) {
	t.Parallel()
	for _, f := range allFixtures(t) {
		t.Run(f.info.Name, func(t *testing.T) {
			t.Parallel()
			t.Run("RoundTrip", func(t *testing.T) { testRoundTrip(t, f) })
			t.Run("Tampered", func(t *testing.T) { testTampered(t, f) })
			t.Run("MalformedInputs", func(t *testing.T) { testMalformed(t, f) })
		})
	}
}

func testRoundTrip(t *testing.T, f *fixture) {
	r := require.New(t)
	alg := f.info.AlgID
	r.Len(f.pub, f.info.PublicKeySize)
	r.Len(f.priv, f.info.PrivateKeySize)
	for _, sig := range [][]byte{f.sig, f.sigNoCtx, f.sigMaxCtx} {
		r.Len(sig, f.info.SignatureSize)
	}
	r.NoError(Verify(alg, f.pub, testMsg, testCtx, f.sig))
	r.NoError(Verify(alg, f.pub, testMsg, f.maxCtx, f.sigMaxCtx))
	// A nil and an empty context are the same context.
	r.NoError(Verify(alg, f.pub, testMsg, nil, f.sigNoCtx))
	r.NoError(Verify(alg, f.pub, testMsg, []byte{}, f.sigNoCtx))
	// Contexts are not interchangeable.
	r.ErrorIs(Verify(alg, f.pub, testMsg, nil, f.sig), ErrVerifyFailed)
	r.ErrorIs(Verify(alg, f.pub, testMsg, testCtx, f.sigNoCtx), ErrVerifyFailed)
	r.ErrorIs(Verify(alg, f.pub, testMsg, testCtx, f.sigMaxCtx), ErrVerifyFailed)

	if f.info.Family != FamilyLattice {
		return // SLH-DSA signing is slow; one scheme suffices for the rest
	}
	// Empty message.
	sig, err := Sign(alg, f.priv, nil, testCtx)
	r.NoError(err)
	r.NoError(Verify(alg, f.pub, []byte{}, testCtx, sig))
	r.ErrorIs(Verify(alg, f.pub, []byte{0}, testCtx, sig), ErrVerifyFailed)
	// Signing is hedged.
	sig2, err := Sign(alg, f.priv, testMsg, testCtx)
	r.NoError(err)
	r.NotEqual(f.sig, sig2)
	r.NoError(Verify(alg, f.pub, testMsg, testCtx, sig2))
}

func testTampered(t *testing.T, f *fixture) {
	r := require.New(t)
	alg := f.info.AlgID
	fail := func(pub, msg, ctx, sig []byte) {
		t.Helper()
		r.ErrorIs(Verify(alg, pub, msg, ctx, sig), ErrVerifyFailed)
	}
	// Message.
	fail(f.pub, flipBit(testMsg, 0), testCtx, f.sig)
	fail(f.pub, flipBit(testMsg, len(testMsg)-1), testCtx, f.sig)
	fail(f.pub, testMsg[:len(testMsg)-1], testCtx, f.sig)
	fail(f.pub, append(bytes.Clone(testMsg), 0), testCtx, f.sig)
	fail(f.pub, nil, testCtx, f.sig)
	// Context, including moving a byte between ctx and msg.
	fail(f.pub, testMsg, flipBit(testCtx, 0), f.sig)
	fail(f.pub, testMsg, testCtx[:len(testCtx)-1], f.sig)
	fail(f.pub, testMsg, append(bytes.Clone(testCtx), 0), f.sig)
	fail(f.pub, append(testCtx[len(testCtx)-1:len(testCtx):len(testCtx)], testMsg...), testCtx[:len(testCtx)-1], f.sig)
	fail(f.pub, testMsg, flipBit(f.maxCtx, MaxContextSize-1), f.sigMaxCtx)
	// Public key.
	fail(flipBit(f.pub, 0), testMsg, testCtx, f.sig)
	fail(flipBit(f.pub, len(f.pub)-1), testMsg, testCtx, f.sig)
	fail(make([]byte, len(f.pub)), testMsg, testCtx, f.sig)
	// Signature.
	for _, i := range []int{0, len(f.sig) / 2, len(f.sig) - 1} {
		fail(f.pub, testMsg, testCtx, flipBit(f.sig, i))
	}
	fail(f.pub, testMsg, testCtx, make([]byte, len(f.sig)))
	// Algorithm ID: a signature only verifies under the algorithm that made it.
	for _, other := range Schemes() {
		if other.AlgID == alg {
			continue
		}
		err := Verify(other.AlgID, f.pub, testMsg, testCtx, f.sig)
		if other.PublicKeySize == f.info.PublicKeySize && other.SignatureSize == f.info.SignatureSize {
			r.ErrorIs(err, ErrVerifyFailed, "%s as %s", f.info.Name, other.Name)
		} else {
			r.ErrorIs(err, ErrInvalidPublicKey, "%s as %s", f.info.Name, other.Name)
		}
	}
}

func testMalformed(t *testing.T, f *fixture) {
	r := require.New(t)
	alg := f.info.AlgID
	longCtx := make([]byte, MaxContextSize+1)
	pk, sig := f.pub, f.sig
	for _, c := range []struct {
		pub, ctx, sig []byte
		want          error
	}{
		{pk, longCtx, sig, ErrContextTooLong},
		{pk, make([]byte, 1<<16), sig, ErrContextTooLong},
		{nil, testCtx, sig, ErrInvalidPublicKey},
		{[]byte{}, testCtx, sig, ErrInvalidPublicKey},
		{pk[:len(pk)-1], testCtx, sig, ErrInvalidPublicKey},
		{append(bytes.Clone(pk), 0), testCtx, sig, ErrInvalidPublicKey},
		{pk, testCtx, nil, ErrInvalidSignature},
		{pk, testCtx, []byte{}, ErrInvalidSignature},
		{pk, testCtx, sig[:len(sig)-1], ErrInvalidSignature},
		{pk, testCtx, append(bytes.Clone(sig), 0), ErrInvalidSignature},
		{pk, testCtx, make([]byte, 1<<20), ErrInvalidSignature},
		// Checks run in a fixed order: context, public key, signature.
		{nil, longCtx, nil, ErrContextTooLong},
		{nil, testCtx, nil, ErrInvalidPublicKey},
	} {
		err := Verify(alg, c.pub, testMsg, c.ctx, c.sig)
		r.ErrorIs(err, c.want, "pub %d B, ctx %d B, sig %d B", len(c.pub), len(c.ctx), len(c.sig))
		for _, other := range []error{
			ErrUnsupportedAlg, ErrContextTooLong, ErrInvalidPublicKey, ErrInvalidSignature, ErrVerifyFailed,
		} {
			if other != c.want {
				r.False(errors.Is(err, other), "%v also matches %v", err, other)
			}
		}
	}
	// A valid signature over a context longer than 255 bytes cannot exist;
	// the over-long context must be rejected, not truncated.
	r.ErrorIs(Verify(alg, f.pub, testMsg, append(bytes.Clone(f.maxCtx), 0), f.sigMaxCtx), ErrContextTooLong)

	// Sign rejects bad inputs before doing any work.
	for _, c := range []struct {
		priv, ctx []byte
		want      error
	}{
		{f.priv, longCtx, ErrContextTooLong},
		{nil, testCtx, ErrInvalidPrivateKey},
		{[]byte{}, testCtx, ErrInvalidPrivateKey},
		{f.priv[:len(f.priv)-1], testCtx, ErrInvalidPrivateKey},
		{append(bytes.Clone(f.priv), 0), testCtx, ErrInvalidPrivateKey},
		{f.pub, testCtx, ErrInvalidPrivateKey},
	} {
		got, err := Sign(alg, c.priv, testMsg, c.ctx)
		r.ErrorIs(err, c.want)
		r.Nil(got)
	}
}

// TestGenerateKey complements TestACVPKeyGen, which pins the output for
// fixed seeds.
func TestGenerateKey(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	for _, f := range allFixtures(t) {
		info := f.info
		// A nil source means crypto/rand.
		r.Len(f.pub, info.PublicKeySize)
		r.Len(f.priv, info.PrivateKeySize)
		r.NotEqual(make([]byte, info.PrivateKeySize), f.priv)

		// A short entropy source is an error, never a weak key.
		for _, n := range []int{0, 16, 31} {
			pub, priv, err := GenerateKey(info.AlgID, bytes.NewReader(make([]byte, n)))
			r.Error(err, "%s with %d seed bytes", info.Name, n)
			r.Nil(pub)
			r.Nil(priv)
		}
	}
}

func TestVerifyDoesNotModifyInputs(t *testing.T) {
	t.Parallel()
	for _, f := range allFixtures(t) {
		info := f.info
		pub, msg, ctx, sig := bytes.Clone(f.pub), bytes.Clone(testMsg), bytes.Clone(testCtx), bytes.Clone(f.sig)
		require.NoError(t, Verify(info.AlgID, pub, msg, ctx, sig))
		require.Equal(t, f.pub, pub)
		require.Equal(t, testMsg, msg)
		require.Equal(t, testCtx, ctx)
		require.Equal(t, f.sig, sig)
	}
}

func TestConcurrentVerify(t *testing.T) {
	t.Parallel()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for _, f := range allFixtures(t) {
		for i := 0; i < 8; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				errs <- Verify(f.info.AlgID, f.pub, testMsg, testCtx, f.sig)
			}()
			go func() {
				defer wg.Done()
				if err := Verify(f.info.AlgID, f.pub, testMsg, nil, f.sig); !errors.Is(err, ErrVerifyFailed) {
					errs <- fmt.Errorf("%s: want ErrVerifyFailed, got %v", f.info.Name, err)
					return
				}
				errs <- nil
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

// FuzzVerify checks the Verify contract for arbitrary inputs, at both
// arbitrary and exact lengths: it never panics, never modifies its inputs,
// is deterministic, and returns either nil or exactly one sentinel error.
//
// The oracle does not assume that fuzzed inputs are invalid: the corpus is
// seeded with valid NIST ACVP signatures, which must pass. An accepted input
// must satisfy every length precondition, and must stop verifying once a
// signature bit is flipped.
func FuzzVerify(f *testing.F) {
	f.Add(AlgMLDSA65, []byte{}, []byte{}, []byte{}, []byte{})
	f.Add(AlgSLHDSASHA2192s, make([]byte, 48), []byte("m"), []byte("c"), make([]byte, 16224))
	f.Add(AlgSLHDSASHAKE192s, bytes.Repeat([]byte{0xFF}, 48), []byte{}, make([]byte, 255), []byte{0xFF})
	f.Add(uint16(0x0013), []byte{1}, []byte{2}, []byte{3}, []byte{4})
	// One valid ACVP signature per scheme.
	for _, s := range acvpSuites {
		v := loadACVP(f, s.alg, s.file)
		seeded := false
		for _, tc := range v.SigVer {
			if tc.TestPassed {
				f.Add(s.alg, unhex(f, tc.Pk), unhex(f, tc.Message), unhex(f, tc.Context), unhex(f, tc.Signature))
				seeded = true
				break
			}
		}
		require.True(f, seeded, "no valid ACVP sigVer case in %s", s.file)
	}
	f.Fuzz(func(t *testing.T, alg uint16, pub, msg, ctx, sig []byte) {
		checkVerifyContract(t, alg, pub, msg, ctx, sig)

		// Resize to the exact lengths so the cryptographic path runs.
		info := Schemes()[int(alg)%len(Schemes())]
		checkVerifyContract(t, info.AlgID, resize(pub, info.PublicKeySize), msg, ctx, resize(sig, info.SignatureSize))
	})
}

// TestFuzzVerifyOracleAcceptsValidSignatures runs the fuzz oracle on valid
// signatures, so that seeding the fuzz corpus with them can never fail.
func TestFuzzVerifyOracleAcceptsValidSignatures(t *testing.T) {
	t.Parallel()
	for _, s := range acvpSuites {
		v := loadACVP(t, s.alg, s.file)
		for _, tc := range v.SigVer {
			checkVerifyContract(t, s.alg, unhex(t, tc.Pk), unhex(t, tc.Message), unhex(t, tc.Context), unhex(t, tc.Signature))
		}
	}
	for _, fx := range allFixtures(t) {
		checkVerifyContract(t, fx.info.AlgID, fx.pub, testMsg, testCtx, fx.sig)
		checkVerifyContract(t, fx.info.AlgID, fx.pub, testMsg, nil, fx.sigNoCtx)
		checkVerifyContract(t, fx.info.AlgID, fx.pub, testMsg, fx.maxCtx, fx.sigMaxCtx)
	}
}

var verifySentinels = []error{
	ErrUnsupportedAlg, ErrContextTooLong, ErrInvalidPublicKey, ErrInvalidSignature, ErrVerifyFailed,
}

// verifySentinel returns the single sentinel that err wraps, or nil for a
// nil err. It fails the test if err wraps no sentinel or more than one.
func verifySentinel(t *testing.T, err error) error {
	t.Helper()
	if err == nil {
		return nil
	}
	var found error
	for _, s := range verifySentinels {
		if errors.Is(err, s) {
			if found != nil {
				t.Fatalf("error %q matches both %q and %q", err, found, s)
			}
			found = s
		}
	}
	if found == nil {
		t.Fatalf("error %q wraps no pqcrypto sentinel", err)
	}
	return found
}

// checkVerifyContract checks the properties of Verify that hold for every
// input, valid or not.
func checkVerifyContract(t *testing.T, alg uint16, pub, msg, ctx, sig []byte) {
	t.Helper()
	inputs := [][]byte{pub, msg, ctx, sig}
	saved := make([][]byte, len(inputs))
	for i, b := range inputs {
		saved[i] = bytes.Clone(b)
	}

	err := Verify(alg, pub, msg, ctx, sig)
	got := verifySentinel(t, err)
	for i, b := range inputs {
		if !bytes.Equal(saved[i], b) {
			t.Fatalf("Verify modified input %d (alg 0x%04x)", i, alg)
		}
	}
	if again := verifySentinel(t, Verify(alg, pub, msg, ctx, sig)); again != got {
		t.Fatalf("Verify is not deterministic (alg 0x%04x): %v, then %v", alg, got, again)
	}
	if err != nil {
		return
	}

	// Accepted: every precondition must hold, and the signature must be
	// bound to its bytes.
	info, lookupErr := Lookup(alg)
	if lookupErr != nil {
		t.Fatalf("unsupported alg 0x%04x verified", alg)
	}
	if len(ctx) > MaxContextSize || len(pub) != info.PublicKeySize || len(sig) != info.SignatureSize {
		t.Fatalf("%s verified with ctx %d B, pub %d B, sig %d B", info.Name, len(ctx), len(pub), len(sig))
	}
	if flipped := Verify(alg, pub, msg, ctx, flipBit(sig, 0)); !errors.Is(flipped, ErrVerifyFailed) {
		t.Fatalf("%s: signature with a flipped bit gave %v, want ErrVerifyFailed", info.Name, flipped)
	}
}

func resize(b []byte, n int) []byte {
	out := make([]byte, n)
	if len(b) == 0 {
		return out
	}
	for i := 0; i < n; i += len(b) {
		copy(out[i:], b)
	}
	return out
}
