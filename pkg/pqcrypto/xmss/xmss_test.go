// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

const alg = pqcrypto.AlgXMSSSHA2_16_192

func TestParams(t *testing.T) {
	r := require.New(t)
	// IIP-66 §2 sizes.
	r.Equal(52, PublicKeySize)
	r.Equal(1636, SignatureSize)
	r.Equal(SignatureSize, sha2_16_192.sigSize())
	r.Equal(65536, NumLeaves)
	r.EqualValues(NumLeaves, sha2_16_192.leaves())
	r.Equal(1224, wotsLen*n)
	r.Equal(uint16(0x0030), sha2_16_192.algID)
	r.Equal(uint32(0x0E), sha2_16_192.oid)

	// The SHAKE256 set is reserved: recorded, but not implemented.
	r.Equal(uint16(0x0032), shake256_16_192.algID)
	r.Equal(uint32(0x14), shake256_16_192.oid)
	r.Equal(SignatureSize, shake256_16_192.sigSize())
	_, err := lookup(shake256_16_192.algID)
	r.ErrorIs(err, pqcrypto.ErrUnsupportedAlg)
}

func TestUnsupportedAlgorithms(t *testing.T) {
	for _, id := range []uint16{
		0, pqcrypto.AlgXMSSSHAKE256_16_192, pqcrypto.AlgMLDSA65, pqcrypto.AlgSLHDSASHA2192s,
		pqcrypto.AlgSLHDSASHAKE192s, 0x0031, 0x00ff, 0xffff,
	} {
		_, err := GenerateTreeParallel(context.Background(), id, nil)
		require.ErrorIs(t, err, pqcrypto.ErrUnsupportedAlg, "0x%04x", id)
		require.ErrorIs(t, Verify(id, make([]byte, PublicKeySize), nil, make([]byte, SignatureSize)), pqcrypto.ErrUnsupportedAlg)
		_, err = LeafIndex(id, make([]byte, SignatureSize))
		require.ErrorIs(t, err, pqcrypto.ErrUnsupportedAlg)
	}
	// The stateless pqcrypto API never dispatches the XMSS IDs.
	for _, id := range []uint16{pqcrypto.AlgXMSSSHA2_16_192, pqcrypto.AlgXMSSSHAKE256_16_192} {
		_, err := pqcrypto.Lookup(id)
		require.ErrorIs(t, err, pqcrypto.ErrUnsupportedAlg)
		_, _, err = pqcrypto.GenerateKey(id, nil)
		require.ErrorIs(t, err, pqcrypto.ErrUnsupportedAlg)
	}
}

func TestChainLengths(t *testing.T) {
	// All-zero digest: 48 zeros, checksum 720 = 0x2d0 -> 2, d, 0.
	l := chainLengths(&[n]byte{})
	for i := range len1 {
		require.Zero(t, l[i])
	}
	require.Equal(t, []uint8{2, 13, 0}, l[len1:])
	// All-0xff digest: 48 fifteens, checksum 0.
	var ff [n]byte
	for i := range ff {
		ff[i] = 0xff
	}
	l = chainLengths(&ff)
	for i := range len1 {
		require.EqualValues(t, 15, l[i])
	}
	require.Equal(t, []uint8{0, 0, 0}, l[len1:])
}

func TestSignVerifyRoundTrip(t *testing.T) {
	p := testParams(5, 20)
	k := newTestKey(t, p, nil, nil)
	pub := k.PublicKey()
	for i := range 8 {
		msg := bytes.Repeat([]byte{byte(i)}, i*13)
		sig, err := k.Sign(msg)
		require.NoError(t, err)
		require.Len(t, sig, p.sigSize())
		require.EqualValues(t, i, binary.BigEndian.Uint32(sig))
		require.NoError(t, p.verify(pub, msg, sig))
		require.ErrorIs(t, p.verify(pub, append(msg, 1), sig), pqcrypto.ErrVerifyFailed)
	}
	// nil and empty messages are the same message.
	sig, err := k.Sign(nil)
	require.NoError(t, err)
	require.NoError(t, p.verify(pub, []byte{}, sig))

	// A key generated from fresh entropy differs from the first.
	k2 := newTestKey(t, p, nil, nil)
	require.NotEqual(t, pub, k2.PublicKey())
	require.ErrorIs(t, p.verify(k2.PublicKey(), nil, sig), pqcrypto.ErrVerifyFailed)
}

func TestGenerateTreeParallel(t *testing.T) {
	for _, par := range []int{-1, MaxParallelism + 1} {
		_, err := GenerateTreeParallel(context.Background(), alg, &Options{Parallelism: par})
		require.ErrorIs(t, err, ErrInvalidParallelism)
	}
	// Cancelled before it starts: no key, no work.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	k, err := GenerateTreeParallel(ctx, alg, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, k)
	// Cancelled while building (h = 12 on one goroutine takes about a
	// second): the workers stop and no key is returned.
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	k, err = newKey(ctx, testParams(12, 4000), rand.Reader, &Options{Parallelism: 1})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, k)

	// The tree does not depend on the parallelism.
	p := testParams(9, 500)
	seed := seq72()
	var pub []byte
	for _, par := range []int{1, 2, 7, MaxParallelism} {
		k := newTestKey(t, p, seed, &Options{Parallelism: par})
		if pub == nil {
			pub = k.PublicKey()
		}
		require.Equal(t, pub, k.PublicKey(), "parallelism %d", par)
	}
}

func TestGenerateTreeParallelFull(t *testing.T) {
	skipFullTree(t)
	k, err := GenerateTreeParallel(context.Background(), alg, nil)
	require.NoError(t, err)
	defer k.Close()
	require.Equal(t, alg, k.AlgID())
	pub := k.PublicKey()
	require.Len(t, pub, PublicKeySize)
	require.Equal(t, OIDSHA2_16_192, binary.BigEndian.Uint32(pub))
	msg := []byte("IoTeX-PQ-Consensus vote")
	sig, err := k.Sign(msg)
	require.NoError(t, err)
	require.NoError(t, Verify(alg, pub, msg, sig))
	t.Logf("memory locked: %v", k.MemoryLocked())
}

func TestZeroize(t *testing.T) {
	p := testParams(4, 10)
	k := newTestKey(t, p, seq72(), nil)
	pub := k.PublicKey()
	sig, err := k.Sign([]byte("a"))
	require.NoError(t, err)

	k.Zeroize()
	require.Nil(t, k.st().sec)
	_, err = k.Sign([]byte("b"))
	require.ErrorIs(t, err, ErrKeyDestroyed)
	require.False(t, k.MemoryLocked())
	require.Equal(t, pub, k.PublicKey(), "public key survives Zeroize")
	require.NoError(t, p.verify(pub, []byte("a"), sig), "old signatures stay valid")
	// Idempotent, and Close after Zeroize is fine.
	k.Zeroize()
	require.NoError(t, k.Close())

	// Close alone also destroys the key.
	k2 := newTestKey(t, p, seq72(), nil)
	require.NoError(t, k2.Close())
	_, err = k2.Sign(nil)
	require.ErrorIs(t, err, ErrKeyDestroyed)
}

// TestZeroizeClearsHeapMemory checks the heap fallback path (used where
// mmap is unavailable) really clears the bytes.
func TestZeroizeClearsHeapMemory(t *testing.T) {
	m := &secretMem{b: bytes.Repeat([]byte{0xaa}, 64)}
	b := m.b
	m.free()
	require.Equal(t, make([]byte, 64), b)
	require.Nil(t, m.b)
	m.free() // idempotent
}

func TestSelfCheckFailureRetiresKey(t *testing.T) {
	p := testParams(4, 10)
	k := newTestKey(t, p, seq72(), nil)
	_, err := k.Sign([]byte("ok"))
	require.NoError(t, err)

	// Corrupt one stored tree node so the next signature carries a wrong
	// authentication path, as a memory fault would.
	k.st().sec.tree.b[0] ^= 1 // leaf 0, the sibling of leaf 1
	sig, err := k.Sign([]byte("faulty"))
	require.ErrorIs(t, err, ErrSelfCheckFailed)
	require.Nil(t, sig)
	require.Nil(t, k.st().sec, "a failed self-check zeroizes the tree")
	_, err = k.Sign([]byte("next"))
	require.ErrorIs(t, err, ErrKeyRetired)
	require.EqualValues(t, 2, nextLeaf(k), "the failed leaf stays burned")
}

func TestStandbyThreshold(t *testing.T) {
	p := testParams(4, 10)
	var calls atomic.Int32
	fired := make(chan struct{}, 16)
	var k *PrivateKey
	k = newTestKey(t, p, seq72(), &Options{OnStandbyThreshold: func() {
		calls.Add(1)
		// The callback runs outside the key locks, so it may use the key.
		_ = k.MemoryLocked()
		fired <- struct{}{}
	}})
	for i := range 16 {
		require.Equal(t, i > 10, k.StandbyThresholdReached(), "leaf %d", i)
		_, err := k.Sign(nil)
		require.NoError(t, err)
		require.Equal(t, i >= 10, k.StandbyThresholdReached(), "leaf %d", i)
		if i < 10 {
			require.Zero(t, calls.Load())
		}
	}
	waitFor(t, fired, "the standby callback")
	require.True(t, k.Exhausted())
	require.EqualValues(t, 1, calls.Load(), "the callback runs once")
}

// TestStandbyThresholdBeforeSignature checks that the standby notification
// is sent when leaf StandbyThreshold is reserved, not when its signature
// completes: it arrives while that signature is held up.
func TestStandbyThresholdBeforeSignature(t *testing.T) {
	p := testParams(4, 10)
	fired := make(chan struct{})
	k := newTestKey(t, p, seq72(), &Options{OnStandbyThreshold: func() { close(fired) }})
	setNext(k, 10)
	bar := newBarrier()
	defer bar.open()
	k.st().testHookBeforeRelease = func(idx uint64) {
		if idx == 10 {
			bar.hold()
		}
	}
	done := signAsync(k, "threshold leaf")
	waitFor(t, bar.held, "the threshold signature to reach the barrier")
	waitFor(t, fired, "the standby notification while the threshold signature is held")
	require.True(t, k.StandbyThresholdReached())
	bar.open()
	require.NoError(t, waitFor(t, done, "the threshold signature").err)
}

// TestStandbyThresholdFull checks the IIP-66 value 60,000 on the real
// parameter set: the signal is raised by reserving leaf 60,000, not 59,999.
func TestStandbyThresholdFull(t *testing.T) {
	skipFullTree(t)
	k := full16(t)
	s := k.st()
	defer func(on func()) { s.onStandby = on; setNext(k, 0) }(s.onStandby)
	fired := make(chan struct{}, 4)
	s.onStandby = func() { fired <- struct{}{} }
	setNext(k, StandbyThreshold-1)
	_, err := k.Sign(nil)
	require.NoError(t, err)
	require.False(t, k.StandbyThresholdReached())
	require.Empty(t, fired)
	sig, err := k.Sign(nil)
	require.NoError(t, err)
	require.True(t, k.StandbyThresholdReached())
	waitFor(t, fired, "the standby callback")
	idx, err := LeafIndex(alg, sig)
	require.NoError(t, err)
	require.EqualValues(t, StandbyThreshold, idx)
	require.Empty(t, fired)
}

func TestErrorsDoNotEchoInput(t *testing.T) {
	vs := loadVectors(t, vectors16)
	sig := mustHex(t, vs.sigs[0].Sig)
	badPK := bytes.Clone(vs.pk)
	binary.BigEndian.PutUint32(badPK, 0xdeadbeef)
	badSig := bytes.Clone(sig)
	binary.BigEndian.PutUint32(badSig, 0xcafebabe)
	for _, err := range []error{
		Verify(0xbeef, vs.pk, nil, sig),
		Verify(alg, badPK, nil, sig),
		Verify(alg, append(bytes.Clone(vs.pk), 0xee), nil, sig),
		Verify(alg, vs.pk, nil, badSig),
		Verify(alg, vs.pk, nil, sig[:100]),
		Verify(alg, vs.pk, []byte("x"), sig),
	} {
		require.Error(t, err)
		s := err.Error()
		for _, needle := range []string{"beef", "deadbeef", "cafebabe", "48879", "ee", "0x"} {
			require.False(t, strings.Contains(strings.ToLower(s), needle), "%q echoes input", s)
		}
	}
}

func TestVerifyRejectsMalformed(t *testing.T) {
	vs := loadVectors(t, vectors16)
	v := vs.sigs[len(vs.sigs)/2]
	msg, sig, pk := mustHex(t, v.Msg), mustHex(t, v.Sig), vs.pk
	require.NoError(t, Verify(alg, pk, msg, sig))

	is := func(err, target error) {
		t.Helper()
		require.True(t, errors.Is(err, target), "got %v, want %v", err, target)
	}
	// Signature lengths: every length but the exact one is rejected before
	// any hashing.
	for _, l := range []int{0, 1, 4, 28, SignatureSize - n, SignatureSize - 1, SignatureSize + 1, 2 * SignatureSize, 1 << 16} {
		s := make([]byte, l)
		copy(s, sig)
		is(Verify(alg, pk, msg, s), pqcrypto.ErrInvalidSignature)
		_, err := LeafIndex(alg, s)
		is(err, pqcrypto.ErrInvalidSignature)
	}
	is(Verify(alg, pk, msg, nil), pqcrypto.ErrInvalidSignature)
	// Public key lengths.
	for _, l := range []int{0, 4, PublicKeySize - 1, PublicKeySize + 1, 1952} {
		k := make([]byte, l)
		copy(k, pk)
		is(Verify(alg, k, msg, sig), pqcrypto.ErrInvalidPublicKey)
	}
	is(Verify(alg, nil, msg, sig), pqcrypto.ErrInvalidPublicKey)
	// OIDs: the SHAKE256, other SP 800-208 and RFC 8391 OIDs, and garbage.
	for _, oid := range []uint32{0, 1, 2, 0x0D, 0x0F, 0x14, 0x0100000E, 0x0E000000, 0xffffffff} {
		k := bytes.Clone(pk)
		binary.BigEndian.PutUint32(k, oid)
		is(Verify(alg, k, msg, sig), ErrInvalidOID)
	}
	// Leaf indexes outside [0, 65535], including ones whose low 16 bits are
	// the real index (the reference implementation masks them).
	for _, idx := range []uint32{NumLeaves, NumLeaves + v.Idx, 1<<24 | v.Idx, 1 << 31, 0xffffffff} {
		s := bytes.Clone(sig)
		binary.BigEndian.PutUint32(s, idx)
		is(Verify(alg, pk, msg, s), ErrInvalidLeafIndex)
		_, err := LeafIndex(alg, s)
		is(err, ErrInvalidLeafIndex)
	}
	// Other in-range indexes, wrong message, wrong key.
	for _, idx := range []uint32{0, v.Idx ^ 1, NumLeaves - 1} {
		if idx == v.Idx {
			continue
		}
		s := bytes.Clone(sig)
		binary.BigEndian.PutUint32(s, idx)
		is(Verify(alg, pk, msg, s), pqcrypto.ErrVerifyFailed)
	}
	is(Verify(alg, pk, append(bytes.Clone(msg), 0), sig), pqcrypto.ErrVerifyFailed)
	other := loadVectors(t, vectors4)
	otherPK := bytes.Clone(other.pk)
	binary.BigEndian.PutUint32(otherPK, OIDSHA2_16_192)
	is(Verify(alg, otherPK, msg, sig), pqcrypto.ErrVerifyFailed)
	// Each signature of one key fails for the other signatures' messages.
	for _, w := range vs.sigs {
		if w.Msg != v.Msg {
			is(Verify(alg, pk, mustHex(t, w.Msg), sig), pqcrypto.ErrVerifyFailed)
		}
	}
}

// TestVerifyRejectsEveryBitFlip flips every bit of a signature and of the
// public key: no other encoding is accepted (single accepted encoding).
// In -short mode it flips one bit per byte, rotating the bit position.
func TestVerifyRejectsEveryBitFlip(t *testing.T) {
	vs := loadVectors(t, vectors16)
	v := vs.sigs[2] // leaf 2: a 32-byte message, so message bits are flipped too
	msg, sig, pk := mustHex(t, v.Msg), mustHex(t, v.Sig), vs.pk
	require.Len(t, msg, 32)
	flip := func(b []byte, check func([]byte)) {
		for i := range b {
			for bit := range 8 {
				if testing.Short() && bit != i%8 {
					continue
				}
				c := bytes.Clone(b)
				c[i] ^= 1 << bit
				check(c)
			}
		}
	}
	flip(sig, func(s []byte) { require.Error(t, Verify(alg, pk, msg, s)) })
	flip(pk, func(k []byte) { require.Error(t, Verify(alg, k, msg, sig)) })
	flip(msg, func(m []byte) { require.Error(t, Verify(alg, pk, m, sig)) })
}

// TestPrivateKeyRedacted checks that no fmt verb, JSON or gob encoding of
// a key, alone or inside another struct, contains any byte of the seeds or
// the tree, or the leaf counter, and that reflection stops at the handle.
func TestPrivateKeyRedacted(t *testing.T) {
	p := testParams(4, 10)
	k := newTestKey(t, p, nil, nil)
	for range 7 {
		_, err := k.Sign(nil)
		require.NoError(t, err)
	}
	s := k.st()
	secretBytes := append(bytes.Clone(s.sec.seed.b), s.sec.tree.b[:4*n]...)

	type outer struct {
		Exported   PrivateKey
		Pointer    *PrivateKey
		unexported PrivateKey
	}
	o := outer{*k, k, *k}
	want := "xmss.PrivateKey(test-SHA2_4_192, redacted)"
	var outputs []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%X", "%q", "%d"} {
		for _, arg := range []any{k, *k} {
			out := fmt.Sprintf(verb, arg)
			require.Equal(t, want, out, "verb %s on %T", verb, arg)
		}
		outputs = append(outputs, fmt.Sprintf(verb, o), fmt.Sprintf(verb, &o))
	}
	outputs = append(outputs, k.String(), k.GoString(), fmt.Sprint(k), fmt.Sprintln(*k))

	_, err := json.Marshal(k)
	require.Error(t, err)
	_, err = json.Marshal(o)
	require.Error(t, err)
	var buf bytes.Buffer
	require.Error(t, gob.NewEncoder(&buf).Encode(k))
	require.Error(t, gob.NewEncoder(&buf).Encode(o))
	// A struct holding the key only in an unexported field encodes as {}.
	j, err := json.Marshal(struct{ k PrivateKey }{*k})
	require.NoError(t, err)
	outputs = append(outputs, string(j))

	for _, out := range outputs {
		lower := strings.ToLower(out)
		for i := 0; i+4 <= len(secretBytes); i += 4 {
			chunk := secretBytes[i : i+4]
			require.NotContains(t, lower, hex.EncodeToString(chunk), "%q leaks secret bytes", out)
			require.NotContains(t, out, strings.Trim(fmt.Sprint(chunk), "[]"), "%q leaks secret bytes", out)
		}
		require.NotContains(t, out, "state:7", "%q leaks the counter", out)
	}

	// Reflection sees one func-typed field and cannot look inside it.
	rv := reflect.ValueOf(*k)
	require.Equal(t, 1, rv.NumField())
	require.Equal(t, reflect.Func, rv.Field(0).Kind())

	k.Zeroize()
	require.Equal(t, want, fmt.Sprintf("%v", k), "redacted after Zeroize too")
	require.Equal(t, "xmss.PrivateKey(destroyed, redacted)", PrivateKey{}.String())
}

// lateCancelCtx reports cancellation only after its first `after` calls
// to Err, to cancel key generation at an exact point.
type lateCancelCtx struct {
	context.Context
	after int32
	calls atomic.Int32
}

func (c *lateCancelCtx) Err() error {
	if c.calls.Add(1) > c.after {
		return context.Canceled
	}
	return nil
}

// TestGenerateCancelledAfterLastLayer cancels key generation after every
// leaf and subtree is done, while the top layers are hashed: the key must
// not be published. For h = 4, newKey checks ctx once, the workers once
// per leaf (16) and buildTree once after the workers; the 19th check, made
// before the key is published, sees the cancellation.
func TestGenerateCancelledAfterLastLayer(t *testing.T) {
	p := testParams(4, 10)
	ctx := &lateCancelCtx{Context: context.Background(), after: 18}
	k, err := newKey(ctx, p, bytes.NewReader(seq72()), &Options{Parallelism: 2})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, k)
	require.EqualValues(t, 19, ctx.calls.Load())

	ctx = &lateCancelCtx{Context: context.Background(), after: 19}
	k, err = newKey(ctx, p, bytes.NewReader(seq72()), &Options{Parallelism: 2})
	require.NoError(t, err)
	k.Zeroize()
}

// TestVerifyRejectionsDoNotAllocate checks that every structural rejection
// is allocation-free in any build (the errors are preallocated), so
// malformed inputs cannot drive allocation.
func TestVerifyRejectionsDoNotAllocate(t *testing.T) {
	vs := loadVectors(t, vectors16)
	sig, pk := mustHex(t, vs.sigs[2].Sig), vs.pk
	badOID := bytes.Clone(pk)
	binary.BigEndian.PutUint32(badOID, OIDSHAKE256_16_192)
	badIdx := bytes.Clone(sig)
	binary.BigEndian.PutUint32(badIdx, NumLeaves)
	for name, args := range map[string][3][]byte{
		"public key length": {pk[:PublicKeySize-1], nil, sig},
		"OID":               {badOID, nil, sig},
		"signature length":  {pk, nil, sig[:SignatureSize-1]},
		"leaf index":        {pk, nil, badIdx},
	} {
		allocs := testing.AllocsPerRun(50, func() { _ = Verify(alg, args[0], args[1], args[2]) })
		require.Zero(t, allocs, name)
	}
	require.Zero(t, testing.AllocsPerRun(50, func() { _ = Verify(0x0032, pk, nil, sig) }))
	require.Zero(t, testing.AllocsPerRun(50, func() { _, _ = LeafIndex(alg, badIdx) }))
}

// TestNilKeyHandle calls every operation on a nil *PrivateKey: it behaves
// like the zero PrivateKey, a destroyed key, and nothing panics in this
// package. (encoding/gob itself panics on any nil top-level pointer before
// calling a method; that is gob's documented behavior.)
func TestNilKeyHandle(t *testing.T) {
	var k *PrivateKey
	require.NotPanics(t, func() {
		sig, err := k.Sign([]byte("x"))
		require.ErrorIs(t, err, ErrKeyDestroyed)
		require.Nil(t, sig)
		k.Zeroize()
		require.NoError(t, k.Close())
		require.Zero(t, k.AlgID())
		require.Nil(t, k.PublicKey())
		require.False(t, k.Exhausted())
		require.False(t, k.StandbyThresholdReached())
		require.False(t, k.MemoryLocked())
		require.Equal(t, "<nil>", fmt.Sprintf("%v", k))
		j, err := json.Marshal(k)
		require.NoError(t, err)
		require.Equal(t, "null", string(j))
	})
	require.PanicsWithValue(t, "gob: cannot encode nil pointer of type *xmss.PrivateKey", func() {
		_ = gob.NewEncoder(io.Discard).Encode(k)
	})

	// The zero value, through a pointer, matches.
	var z PrivateKey
	_, err := z.Sign(nil)
	require.ErrorIs(t, err, ErrKeyDestroyed)
	require.Nil(t, z.PublicKey())
	require.False(t, z.MemoryLocked())
	require.NoError(t, z.Close())
}

// recordingReader stands in for a replaced crypto/rand.Reader: it fills
// every buffer it is given with 0x5a and keeps a reference to it.
type recordingReader struct{ bufs [][]byte }

func (r *recordingReader) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = 0x5a
	}
	r.bufs = append(r.bufs, b)
	return len(b), nil
}

// TestSystemEntropyNotGivenLockedBuffer replaces crypto/rand.Reader and
// generates a key through the production path. The reader must not be
// handed the long-lived locked buffer: writing through every buffer it was
// given afterwards must not change the key's seeds.
func TestSystemEntropyNotGivenLockedBuffer(t *testing.T) {
	rec := &recordingReader{}
	orig := rand.Reader
	rand.Reader = rec
	defer func() { rand.Reader = orig }()

	p := testParams(4, 10)
	k, err := newKey(context.Background(), p, nil, nil)
	require.NoError(t, err)
	defer k.Zeroize()
	rand.Reader = orig

	// With a replaced Reader, Go 1.26's crypto/rand.Read reads through it.
	require.NotEmpty(t, rec.bufs, "the replaced Reader was consulted")
	want := newTestKey(t, p, bytes.Repeat([]byte{0x5a}, 3*n), nil)
	require.Equal(t, want.PublicKey(), k.PublicKey(), "the key comes from the reader's bytes")

	seed := bytes.Clone(k.st().sec.seed.b)
	for _, b := range rec.bufs {
		for i := range b {
			b[i] = 0xa5
		}
	}
	require.Equal(t, seed, k.st().sec.seed.b, "the reader never held the locked seed buffer")
	require.Equal(t, want.PublicKey(), k.PublicKey(), "nor the public seed")
}
