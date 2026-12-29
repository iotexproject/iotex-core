// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss10

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
)

func testSigner(t testing.TB, height uint32, workers int) *RAMTreeSigner {
	t.Helper()
	seed := make([]byte, 3*N)
	for i := range seed {
		seed[i] = byte(i)
	}
	s, err := GenerateTreeParallel(seed[:N], seed[N:2*N], seed[2*N:], height, workers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestParameters(t *testing.T) {
	if N != 24 || W != 16 || Len != 51 || PubKeySize != 52 || SigSize != 1636 || SigSizeH10 != 1492 {
		t.Fatal("parameters")
	}
	seed := make([]byte, N)
	for _, height := range []uint32{0, 9, 11, 15, 17, 32, ^uint32(0)} {
		if _, err := GenerateTreeParallel(seed, seed, seed, height, 1); !errors.Is(err, ErrInvalidParameters) {
			t.Fatal(height, err)
		}
		if _, err := GenerateRandomTreeParallel(height, 1); !errors.Is(err, ErrInvalidParameters) {
			t.Fatal(height, err)
		}
	}
	for i := range 3 {
		seeds := [][]byte{seed, seed, seed}
		seeds[i] = seed[:N-1]
		if _, err := GenerateTreeParallel(seeds[0], seeds[1], seeds[2], 10, 1); !errors.Is(err, ErrInvalidParameters) {
			t.Fatal(err)
		}
	}
	var zero RAMTreeSigner
	if _, err := zero.SignAt(0, nil); err == nil || zero.Remaining() != 0 {
		t.Fatal("zero signer")
	}
}

func TestTreeSignVerify(t *testing.T) {
	for _, height := range []uint32{10, 16} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			s := testSigner(t, height, 0)
			if s.Height() != height || s.OID() != oidForHeight(height) || s.LastSignedIndex() != -1 || s.Remaining() != 1<<height {
				t.Fatal("initial state")
			}
			pk := s.PublicKey()
			raw := s.PublicKeyBytes()
			parsed, err := ParsePublicKey(raw)
			if err != nil || !pk.Equal(parsed) || !bytes.Equal(parsed.Bytes(), raw) {
				t.Fatal("key round trip", err)
			}
			raw[4] ^= 1
			if !pk.Equal(s.PublicKey()) {
				t.Fatal("key alias")
			}
			msg := []byte("XMSS test message")
			idx, sig, err := s.SignNext(msg)
			if err != nil || idx != 0 || len(sig) != signatureSize(height) || !pk.Verify(msg, sig) || !VerifyRaw(pk.Bytes(), msg, sig) {
				t.Fatal("sign next", err)
			}
			testTampering(t, pk, msg, sig, height)
			raw = pk.Bytes()
			for name, check := range map[string]func() bool{
				"Verify":    func() bool { return Verify(pk, msg, sig) },
				"VerifyRaw": func() bool { return VerifyRaw(raw, msg, sig) },
			} {
				if allocs := testing.AllocsPerRun(20, func() {
					if !check() {
						panic("verification")
					}
				}); allocs != 0 {
					t.Fatalf("%s allocated %v", name, allocs)
				}
			}
			for _, idx := range []uint32{1, 2, 31, 32, (1 << height) - 1} {
				sig, err := s.SignAt(idx, nil)
				if err != nil || !Verify(pk, nil, sig) {
					t.Fatal("sign at", idx, err)
				}
				if _, err := s.SignAt(idx, msg); !errors.Is(err, ErrIndexUsed) {
					t.Fatal("duplicate", err)
				}
				if _, err := s.SignAt(idx-1, msg); !errors.Is(err, ErrIndexUsed) {
					t.Fatal("backwards", err)
				}
			}
			if s.Remaining() != 0 {
				t.Fatal("remaining")
			}
			if _, _, err := s.SignNext(msg); !errors.Is(err, ErrIndexOutOfRange) {
				t.Fatal("exhaustion", err)
			}
			if s.LastSignedIndex() != (1<<height)-1 {
				t.Fatal("bad reservation")
			}
		})
	}
}

func testTampering(t *testing.T, pk *PublicKey, msg, sig []byte, height uint32) {
	t.Helper()
	for _, offset := range []int{0, 3, 4, 4 + N, 4 + N + Len*N, len(sig) - 1} {
		bad := bytes.Clone(sig)
		bad[offset] ^= 1
		if Verify(pk, msg, bad) {
			t.Fatal("signature tamper", offset)
		}
	}
	for _, offset := range []int{0, 3, 4, 4 + N} {
		bad := pk.Bytes()
		bad[offset] ^= 1
		if VerifyRaw(bad, msg, sig) {
			t.Fatal("public key tamper", offset)
		}
	}
	bad := bytes.Clone(sig)
	binary.BigEndian.PutUint32(bad, 1<<height)
	if Verify(pk, msg, bad) || Verify(pk, []byte("wrong message"), sig) || Verify(nil, msg, sig) || Verify(&PublicKey{}, msg, sig) {
		t.Fatal("invalid input")
	}
	for _, size := range []int{0, 1, 4, len(sig) - 1, len(sig) + 1, signatureSize(26 - height)} {
		bad := make([]byte, size)
		copy(bad, sig)
		if Verify(pk, msg, bad) {
			t.Fatal("signature length", size)
		}
	}
	for _, size := range []int{0, 1, PubKeySize - 1, PubKeySize + 1} {
		bad := make([]byte, size)
		copy(bad, pk.Bytes())
		if _, err := ParsePublicKey(bad); !errors.Is(err, ErrInvalidPublicKey) {
			t.Fatal("key length", size)
		}
	}
	raw := pk.Bytes()
	binary.BigEndian.PutUint32(raw, 0x13)
	if _, err := ParsePublicKey(raw); err == nil {
		t.Fatal("invalid OID")
	}
	if pk.Equal(nil) || (*PublicKey)(nil).Equal(pk) || (*PublicKey)(nil).Bytes() != nil {
		t.Fatal("nil key")
	}
}

func TestConcurrencyAndClose(t *testing.T) {
	s := testSigner(t, 10, 2)
	msg := []byte("concurrent")
	pk := s.PublicKey()
	var wg sync.WaitGroup
	var mu sync.Mutex
	successes := 0
	for range 16 {
		wg.Go(func() {
			sig, err := s.SignAt(7, msg)
			if err == nil {
				if !Verify(pk, msg, sig) {
					t.Error("bad concurrent signature")
				}
				mu.Lock()
				successes++
				mu.Unlock()
			} else if !errors.Is(err, ErrIndexUsed) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if successes != 1 || s.LastSignedIndex() != 7 || s.Remaining() != 1016 {
		t.Fatal("reservation")
	}
	seen := make(map[uint32]bool)
	for range 16 {
		wg.Go(func() {
			idx, sig, err := s.SignNext(msg)
			if err != nil || !Verify(pk, msg, sig) {
				t.Error("concurrent next", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if seen[idx] {
				t.Error("duplicate next")
			}
			seen[idx] = true
		})
	}
	wg.Wait()
	if len(seen) != 16 || s.LastSignedIndex() != 23 {
		t.Fatal("concurrent next indices")
	}
	s.Close()
	s.Close()
	if s.skSeed != [N]byte{} || s.skPRF != [N]byte{} || !bytes.Equal(s.tree, make([]byte, len(s.tree))) || !s.closed || s.Remaining() != 0 {
		t.Fatal("zeroization")
	}
	if _, err := s.SignAt(24, msg); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, _, err := s.SignNext(msg); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if !s.PublicKey().Equal(pk) {
		t.Fatal("public key after close")
	}
}

func TestSelfVerificationRetiresSigner(t *testing.T) {
	s := testSigner(t, 10, 2)
	// Corrupt the sibling of leaf zero to exercise the fail-closed path.
	s.tree[((1<<10)+1)*N] ^= 1
	sig, err := s.SignAt(0, []byte("fault"))
	if !errors.Is(err, ErrSelfVerify) || sig != nil || !s.closed || s.LastSignedIndex() != 0 {
		t.Fatal("self verify", err)
	}
	if s.skSeed != [N]byte{} || s.skPRF != [N]byte{} || !bytes.Equal(s.tree, make([]byte, len(s.tree))) {
		t.Fatal("retirement zeroization")
	}
	if _, _, err := s.SignNext(nil); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestBatch(t *testing.T) {
	s := testSigner(t, 10, 1)
	msg := []byte("batch")
	_, sig, err := s.SignNext(msg)
	if err != nil {
		t.Fatal(err)
	}
	good := VerifyItem{s.PublicKey(), msg, sig}
	items := []VerifyItem{good, {good.PK, []byte("bad"), sig}, {nil, msg, sig}, good, {good.PK, msg, nil}}
	for _, workers := range []int{-1, 0, 1, 2, 100} {
		got := VerifyBatch(items, workers)
		for i, want := range []bool{true, false, false, true, false} {
			if got[i] != want {
				t.Fatal(i, got)
			}
		}
		if VerifyBatchAll(items, workers) || !VerifyBatchAll([]VerifyItem{good, good}, workers) ||
			!VerifyBatchAll(nil, workers) || len(VerifyBatch(nil, workers)) != 0 {
			t.Fatal("batch all")
		}
	}
}

func TestRandomTree(t *testing.T) {
	s, err := GenerateRandomTreeParallel(10, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, sig, err := s.SignNext(nil)
	if err != nil || !Verify(s.PublicKey(), nil, sig) {
		t.Fatal("random signer", err)
	}
}

// referenceHash deliberately uses a separate concatenation-based implementation
// of the NIST SP 800-208 §5.2 domains to check the fixed-buffer primitives.
func referenceHash(domain byte, parts ...[]byte) node {
	b := []byte{0, 0, 0, domain}
	for _, p := range parts {
		b = append(b, p...)
	}
	sum := sha256.Sum256(b)
	return node(sum[:N])
}
func TestHashPrimitives(t *testing.T) {
	var key, left, right node
	var a address
	for i := range N {
		key[i] = byte(i)
		left[i] = byte(i + 24)
		right[i] = byte(i + 48)
	}
	for i := range a {
		a[i] = byte(i + 72)
	}
	if f(key, left) != referenceHash(0, key[:], left[:]) ||
		h(key, left, right) != referenceHash(1, key[:], left[:], right[:]) ||
		prf(key, a) != referenceHash(3, key[:], a[:]) ||
		prfKeygen(key, left, a) != referenceHash(4, key[:], left[:], a[:]) {
		t.Fatal("hash domains")
	}
	var idx [N]byte
	binary.BigEndian.PutUint32(idx[N-4:], 0x12345678)
	for _, size := range []int{0, 1, 55, 56, 64, 1000} {
		msg := bytes.Repeat([]byte{0xa5}, size)
		if hMsg(left, right, 0x12345678, msg) != referenceHash(2, left[:], right[:], idx[:], msg) {
			t.Fatal("message hash", size)
		}
	}
	for _, b := range []byte{0, 0xff, 0x12} {
		var msg node
		for i := range msg {
			msg[i] = b
		}
		lengths := chainLengths(msg)
		checksum := uint32(48*(15-int(b>>4))/2 + 48*(15-int(b&15))/2)
		if lengths[48]*256+lengths[49]*16+lengths[50] != checksum {
			t.Fatal("checksum")
		}
	}
}

func BenchmarkXMSSVerifySingle(b *testing.B) {
	s := testSigner(b, 16, 0)
	msg := []byte("vote")
	_, sig, err := s.SignNext(msg)
	if err != nil {
		b.Fatal(err)
	}
	pk := s.PublicKey()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !Verify(pk, msg, sig) {
			b.Fatal("verify")
		}
	}
}
func BenchmarkXMSSVerify24VotesParallel(b *testing.B) {
	s := testSigner(b, 16, 0)
	msg := []byte("vote")
	pk := s.PublicKey()
	items := make([]VerifyItem, 24)
	for i := range items {
		_, sig, err := s.SignNext(msg)
		if err != nil {
			b.Fatal(err)
		}
		items[i] = VerifyItem{pk, msg, sig}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !VerifyBatchAll(items, 0) {
			b.Fatal("verify batch")
		}
	}
}
func BenchmarkXMSSSign(b *testing.B) {
	s := testSigner(b, 16, 0)
	msg := []byte("vote")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if s.Remaining() == 0 {
			b.StopTimer()
			s.Close()
			s = testSigner(b, 16, 0)
			b.StartTimer()
		}
		if _, _, err := s.SignNext(msg); err != nil {
			b.Fatal(err)
		}
	}
}
func BenchmarkXMSSTreeGenH10(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		s, err := GenerateRandomTreeParallel(10, 1)
		if err != nil {
			b.Fatal(err)
		}
		s.Close()
	}
}
func BenchmarkXMSSTreeGenH16Parallel(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		s, err := GenerateRandomTreeParallel(16, 0)
		if err != nil {
			b.Fatal(err)
		}
		s.Close()
	}
}

// TestKnownAnswer uses an independently generated NIST SP 800-208 / RFC 8391
// vector with seeds 00..17, 18..2f, 30..47 and leaf index 37.
func TestKnownAnswer(t *testing.T) {
	s := testSigner(t, 10, 3)
	sig, err := s.SignAt(37, []byte("XMSS independent vector"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(sig)
	const wantPK = "0000000db8e84793033b07d3e37a24cdff2b9636d47e85b35e074ec1303132333435363738393a3b3c3d3e3f4041424344454647"
	const wantSigHash = "adcd0a58bb960799806b81144b903011af43b9ae8e2b6b3b364eca3ce6ce7e03"
	if hex.EncodeToString(s.PublicKeyBytes()) != wantPK || hex.EncodeToString(sum[:]) != wantSigHash {
		t.Fatalf("pk=%x\nsigHash=%x", s.PublicKeyBytes(), sum)
	}
}

// failingRandom exercises partial reads as well as propagation of entropy errors.
type failingRandom struct{}

func (failingRandom) Read(p []byte) (int, error) {
	if len(p) > 0 {
		p[0] = 1
		return 1, io.ErrUnexpectedEOF
	}
	return 0, io.ErrUnexpectedEOF
}
func TestRandomFailure(t *testing.T) {
	original := rand.Reader
	rand.Reader = failingRandom{}
	defer func() { rand.Reader = original }()
	s, err := GenerateRandomTreeParallel(10, 1)
	if s != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("entropy failure", err)
	}
}

func TestSeedOwnershipAndWorkerDeterminism(t *testing.T) {
	seed := make([]byte, 3*N)
	for i := range seed {
		seed[i] = byte(i)
	}
	serial, err := GenerateTreeParallel(seed[:N], seed[N:2*N], seed[2*N:], 10, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer serial.Close()
	parallel := testSigner(t, 10, 4)
	clear(seed)
	if !serial.PublicKey().Equal(parallel.PublicKey()) || !bytes.Equal(serial.tree, parallel.tree) {
		t.Fatal("parallel tree differs")
	}
	msg := []byte("seed ownership")
	a, err := serial.SignAt(100, msg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := parallel.SignAt(100, msg)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("seed alias or nondeterministic signature")
	}
	if _, err := serial.SignAt(1<<10, msg); !errors.Is(err, ErrIndexOutOfRange) || serial.LastSignedIndex() != 100 {
		t.Fatal("invalid reservation")
	}
}
