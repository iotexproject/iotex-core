// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"crypto/sha3"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// IIP-64 §3.4 gas calibration benchmarks for the 0x64000B PQVerifier.
//
// The pricing benchmarks (CalibEcrecover, CalibValid, CalibInvalid,
// CalibCtx255, CalibEdge, CalibMalformed) time the complete call boundary the
// EVM uses: RequiredGas(frame) followed by Run(frame), for the precompile
// under test and for the ecrecover baseline alike, so ns/gas compares like
// with like. Each of them reports gas/op (RequiredGas under the current
// schedule) and ns/gas in addition to the usual Go metrics. CalibVerifyOnly
// and CalibRequiredGas are component timings: each times a single step and
// reports only the usual Go metrics. The benchmarks do not depend on
// pqverifier_bench_test.go (#5128); they repeat its valid 32 B and 64 KiB
// cases only because those must be measured at the same call boundary as the
// others.
//
// The matrix:
//
//	CalibEcrecover  the 0x01 baseline (3,000 gas)
//	CalibValid      valid signatures, 32 B / 1 KiB / 64 KiB, three samples each
//	                (different key, message and signature per sample)
//	CalibInvalid    well-formed frames that Run answers with 0, same sizes:
//	                FlippedSig  a valid signature with one bit flipped (right
//	                            length, wrong content), three samples
//	                WrongMsg    the last message byte flipped
//	                GarbageSig  an all-0xFF signature (fast-fail candidate)
//	CalibCtx255     the longest context (255 B) with 32 B and 64 KiB
//	                messages: valid, wrong message, flipped signature
//	CalibEdge       messages of 1, 31, 33, 1000 and 65,535 bytes (short and
//	                not a multiple of 32): valid and flipped signature
//	CalibMalformed  frames Run rejects with an error; each case asserts which
//	                check rejected it
//	CalibVerifyOnly the scheme's verifier alone, without parsing and Run
//	                (component timing, no gas metrics)
//	CalibRequiredGas RequiredGas alone on a 64 KiB frame (component timing,
//	                no gas metrics)
//
// The PQVerifier fixtures (keys, messages, contexts and signatures) are
// derived from fixed seeds and the deterministic FIPS 204 / FIPS 205 signers,
// so they are identical in every run. The ecrecover baseline is the exception:
// it uses a freshly generated random key. Signing the PQVerifier fixtures
// happens once per case, outside the timed region.

const pqCalibSamples = 3

var pqCalibSizes = []struct {
	name string
	n    int
}{
	{"32B", 32},
	{"1KiB", 1024},
	{"64KiB", PQVerifierMaxMsgBytes},
}

var pqCalibCtxDefault = len(pqTestCtx) // 16 bytes

// pqCalibKind selects how a fixture is turned into a frame.
type pqCalibKind int

const (
	pqCalibValid pqCalibKind = iota
	pqCalibWrongMsg
	pqCalibFlippedSig
	pqCalibGarbageSig
)

type pqCalibKey struct {
	algID  uint16
	sample int
	msgLen int
	ctxLen int
}

type pqCalibCase struct {
	algID             uint16
	pk, msg, ctx, sig []byte
}

var pqCalibCache = map[pqCalibKey]*pqCalibCase{}

// pqCalibStream returns n deterministic bytes derived from label and the
// integers in parts.
func pqCalibStream(label string, n int, parts ...int) []byte {
	h := sha3.NewSHAKE256()
	_, _ = h.Write([]byte(label))
	for _, p := range parts {
		_, _ = h.Write(binary.BigEndian.AppendUint64(nil, uint64(p)))
	}
	out := make([]byte, n)
	_, _ = io.ReadFull(h, out)
	return out
}

// pqCalibMLDSASigners sign with a key derived from a 32-byte seed.
var pqCalibMLDSASigners = map[uint16]func(seed *[32]byte, msg, ctx []byte) (pk, sig []byte, err error){
	0x0001: func(seed *[32]byte, msg, ctx []byte) ([]byte, []byte, error) {
		pub, priv := mldsa44.NewKeyFromSeed(seed)
		out := make([]byte, mldsa44.SignatureSize)
		return pub.Bytes(), out, mldsa44.SignTo(priv, msg, ctx, false, out)
	},
	0x0002: func(seed *[32]byte, msg, ctx []byte) ([]byte, []byte, error) {
		pub, priv := mldsa65.NewKeyFromSeed(seed)
		out := make([]byte, mldsa65.SignatureSize)
		return pub.Bytes(), out, mldsa65.SignTo(priv, msg, ctx, false, out)
	},
	0x0003: func(seed *[32]byte, msg, ctx []byte) ([]byte, []byte, error) {
		pub, priv := mldsa87.NewKeyFromSeed(seed)
		out := make([]byte, mldsa87.SignatureSize)
		return pub.Bytes(), out, mldsa87.SignTo(priv, msg, ctx, false, out)
	},
}

// pqCalibSign derives a key pair for (algID, sample) and signs msg with ctx,
// deterministically (FIPS 204 with rnd = 0^32, FIPS 205 with opt_rand = PK.seed).
func pqCalibSign(algID uint16, sample int, msg, ctx []byte) (pk, sig []byte, err error) {
	seed := sha3.NewSHAKE256()
	_, _ = seed.Write([]byte("IoTeX IIP-64 0x64000B calibration key"))
	_, _ = seed.Write(binary.BigEndian.AppendUint16(nil, algID))
	_, _ = seed.Write(binary.BigEndian.AppendUint64(nil, uint64(sample)))
	if sign, ok := pqCalibMLDSASigners[algID]; ok {
		var ksi [32]byte
		if _, err := io.ReadFull(seed, ksi[:]); err != nil {
			return nil, nil, err
		}
		return sign(&ksi, msg, ctx)
	}
	id, ok := pqTestSLHDSAIDs[algID]
	if !ok {
		return nil, nil, fmt.Errorf("no calibration signer for 0x%04x", algID)
	}
	pub, priv, err := slhdsa.GenerateKey(seed, id)
	if err != nil {
		return nil, nil, err
	}
	if pk, err = pub.MarshalBinary(); err != nil {
		return nil, nil, err
	}
	sig, err = slhdsa.SignDeterministic(&priv, slhdsa.NewMessage(msg), ctx)
	return pk, sig, err
}

// pqCalibFixture returns the valid fixture of the given shape, signing it on
// first use.
func pqCalibFixture(b *testing.B, algID uint16, sample, msgLen, ctxLen int) *pqCalibCase {
	b.Helper()
	key := pqCalibKey{algID, sample, msgLen, ctxLen}
	if c, ok := pqCalibCache[key]; ok {
		return c
	}
	c := &pqCalibCase{
		algID: algID,
		msg:   pqCalibStream("calibration message", msgLen, int(algID), sample, msgLen),
		ctx:   pqCalibStream("calibration context", ctxLen, int(algID), sample, ctxLen),
	}
	var err error
	if c.pk, c.sig, err = pqCalibSign(algID, sample, c.msg, c.ctx); err != nil {
		b.Fatal(err)
	}
	pqCalibCache[key] = c
	return c
}

// frame builds the frame of kind k. FlippedSig flips one bit of the first
// half of the signature (the position depends on the sample), which keeps the
// length valid and, for ML-DSA, leaves the signature decodable.
func (c *pqCalibCase) frame(k pqCalibKind, sample int) []byte {
	msg, sig := c.msg, c.sig
	switch k {
	case pqCalibWrongMsg:
		msg = bytes.Clone(c.msg)
		msg[len(msg)-1] ^= 1
	case pqCalibFlippedSig:
		sig = bytes.Clone(c.sig)
		pos := ((sample+1)*7919 + 13) % (len(sig) / 2)
		sig[pos] ^= 1 << (uint(sample) % 8)
	case pqCalibGarbageSig:
		sig = bytes.Repeat([]byte{0xFF}, len(c.sig))
	}
	return pqFrame(c.algID, c.ctx, c.pk, msg, sig)
}

var pqCalibSink uint64

// pqCalibRun times RequiredGas(frame) + Run(frame). want is the expected
// 32-byte word, or nil if Run must fail with an error that wraps wantErr and,
// if wantMsg is not empty, mentions it, which pins down the check that
// rejected the frame.
func pqCalibRun(b *testing.B, p vm.PrecompiledContract, frame, want []byte, wantErr error, wantMsg string) {
	b.Helper()
	gas := p.RequiredGas(frame)
	out, err := p.Run(frame)
	if want != nil {
		if err != nil || !bytes.Equal(out, want) {
			b.Fatalf("Run: out=%x err=%v, want %x", out, err, want)
		}
	} else if !errors.Is(err, wantErr) || !strings.Contains(fmt.Sprint(err), wantMsg) {
		b.Fatalf("Run: err=%v, want an error wrapping %v mentioning %q", err, wantErr, wantMsg)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink uint64
	for i := 0; i < b.N; i++ {
		sink += p.RequiredGas(frame)
		_, _ = p.Run(frame)
	}
	b.StopTimer()
	pqCalibSink += sink
	if gas > 0 && b.N > 0 {
		nsPerOp := float64(b.Elapsed().Nanoseconds()) / float64(b.N)
		b.ReportMetric(float64(gas), "gas/op")
		b.ReportMetric(nsPerOp/float64(gas), "ns/gas")
	}
}

func pqCalibRunWord(b *testing.B, frame, want []byte) {
	b.Helper()
	pqCalibRun(b, pqVerifierPrecompile{}, frame, want, nil, "")
}

func pqCalibRunErr(b *testing.B, frame []byte, wantErr error, wantMsg string) {
	b.Helper()
	pqCalibRun(b, pqVerifierPrecompile{}, frame, nil, wantErr, wantMsg)
}

// BenchmarkPQVerifierCalibEcrecover is the 0x01 ecrecover baseline (3,000
// gas) at the same call boundary as the other pricing benchmarks in this file.
// Its key is random, unlike the fixed-seed PQVerifier fixtures.
func BenchmarkPQVerifierCalibEcrecover(b *testing.B) {
	key, err := crypto.GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	digest := pqCalibStream("ecrecover baseline", 32)
	sig, err := crypto.Sign(digest, key)
	if err != nil {
		b.Fatal(err)
	}
	input := make([]byte, 128)
	copy(input[0:32], digest)
	input[63] = sig[64] + 27
	copy(input[64:96], sig[0:32])
	copy(input[96:128], sig[32:64])
	p := vm.ActivePrecompiledContracts(params.Rules{IsIstanbul: true})[common.BytesToAddress([]byte{0x01})]
	want := common.LeftPadBytes(crypto.PubkeyToAddress(key.PublicKey).Bytes(), 32)
	pqCalibRun(b, p, input, want, nil, "")
}

// BenchmarkPQVerifierCalibValid measures valid signatures, three samples per
// (scheme, message length).
func BenchmarkPQVerifierCalibValid(b *testing.B) {
	for _, spec := range pqSpec {
		b.Run(spec.name, func(b *testing.B) {
			for _, size := range pqCalibSizes {
				b.Run(size.name, func(b *testing.B) {
					for s := 0; s < pqCalibSamples; s++ {
						b.Run(fmt.Sprintf("s%d", s), func(b *testing.B) {
							c := pqCalibFixture(b, spec.algID, s, size.n, pqCalibCtxDefault)
							pqCalibRunWord(b, c.frame(pqCalibValid, s), pqVerifierTrue)
						})
					}
				})
			}
		})
	}
}

// BenchmarkPQVerifierCalibInvalid measures well-formed frames with an invalid
// signature, which Run answers with the word 0.
func BenchmarkPQVerifierCalibInvalid(b *testing.B) {
	for _, spec := range pqSpec {
		b.Run(spec.name, func(b *testing.B) {
			for _, size := range pqCalibSizes {
				b.Run(size.name, func(b *testing.B) {
					for s := 0; s < pqCalibSamples; s++ {
						b.Run(fmt.Sprintf("FlippedSig/s%d", s), func(b *testing.B) {
							c := pqCalibFixture(b, spec.algID, s, size.n, pqCalibCtxDefault)
							pqCalibRunWord(b, c.frame(pqCalibFlippedSig, s), pqVerifierFalse)
						})
					}
					c := pqCalibFixture(b, spec.algID, 0, size.n, pqCalibCtxDefault)
					b.Run("WrongMsg/s0", func(b *testing.B) {
						pqCalibRunWord(b, c.frame(pqCalibWrongMsg, 0), pqVerifierFalse)
					})
					b.Run("GarbageSig/s0", func(b *testing.B) {
						pqCalibRunWord(b, c.frame(pqCalibGarbageSig, 0), pqVerifierFalse)
					})
				})
			}
		})
	}
}

// BenchmarkPQVerifierCalibCtx255 measures the longest context string with a
// short and with the maximum message, valid and invalid.
func BenchmarkPQVerifierCalibCtx255(b *testing.B) {
	for _, spec := range pqSpec {
		b.Run(spec.name, func(b *testing.B) {
			for _, size := range []struct {
				name string
				n    int
			}{{"32B", 32}, {"64KiB", PQVerifierMaxMsgBytes}} {
				b.Run(size.name, func(b *testing.B) {
					c := pqCalibFixture(b, spec.algID, 0, size.n, 255)
					b.Run("Valid", func(b *testing.B) {
						pqCalibRunWord(b, c.frame(pqCalibValid, 0), pqVerifierTrue)
					})
					b.Run("WrongMsg", func(b *testing.B) {
						pqCalibRunWord(b, c.frame(pqCalibWrongMsg, 0), pqVerifierFalse)
					})
					b.Run("FlippedSig", func(b *testing.B) {
						pqCalibRunWord(b, c.frame(pqCalibFlippedSig, 0), pqVerifierFalse)
					})
				})
			}
		})
	}
}

// BenchmarkPQVerifierCalibEdge measures message lengths that are short or not
// a multiple of 32 bytes, valid and with a flipped signature bit.
func BenchmarkPQVerifierCalibEdge(b *testing.B) {
	for _, spec := range pqSpec {
		b.Run(spec.name, func(b *testing.B) {
			for _, n := range []int{1, 31, 33, 1000, PQVerifierMaxMsgBytes - 1} {
				b.Run(fmt.Sprintf("%dB", n), func(b *testing.B) {
					c := pqCalibFixture(b, spec.algID, 0, n, pqCalibCtxDefault)
					b.Run("Valid", func(b *testing.B) {
						pqCalibRunWord(b, c.frame(pqCalibValid, 0), pqVerifierTrue)
					})
					b.Run("FlippedSig", func(b *testing.B) {
						pqCalibRunWord(b, c.frame(pqCalibFlippedSig, 0), pqVerifierFalse)
					})
				})
			}
		})
	}
}

// BenchmarkPQVerifierCalibMalformed measures frames that Run rejects with an
// error, i.e. without running any cryptography, and asserts which check
// rejected each. Per scheme and message length it covers the rejections that
// happen last, after the whole frame has been walked, which is the most
// parsing work a malformed frame can cost:
//
//	LengthMismatch  the frame is one byte short of what its header declares
//	WrongPkSize     consistent header, public key one byte short
//	WrongSigSize    consistent header, signature one byte short
//
// The Early cases are scheme-independent rejections at each earlier check,
// built on a maximum-size ML-DSA-44 frame by truncating it or editing one
// header field, to show that rejection cost does not grow with the payload.
func BenchmarkPQVerifierCalibMalformed(b *testing.B) {
	for _, spec := range pqSpec {
		b.Run(spec.name, func(b *testing.B) {
			for _, size := range pqCalibSizes {
				b.Run(size.name, func(b *testing.B) {
					c := pqCalibFixture(b, spec.algID, 0, size.n, pqCalibCtxDefault)
					valid := c.frame(pqCalibValid, 0)
					b.Run("LengthMismatch", func(b *testing.B) {
						pqCalibRunErr(b, valid[:len(valid)-1], ErrPQVerifierMalformedInput, "header declares")
					})
					b.Run("WrongPkSize", func(b *testing.B) {
						short := *c
						short.pk = c.pk[:len(c.pk)-1]
						pqCalibRunErr(b, short.frame(pqCalibValid, 0), ErrPQVerifierMalformedInput, "public key must be")
					})
					b.Run("WrongSigSize", func(b *testing.B) {
						short := *c
						short.sig = c.sig[:len(c.sig)-1]
						pqCalibRunErr(b, short.frame(pqCalibValid, 0), ErrPQVerifierMalformedInput, "signature must be")
					})
				})
			}
		})
	}

	const algID = 0x0001
	c := pqCalibFixture(b, algID, 0, PQVerifierMaxMsgBytes, pqCalibCtxDefault)
	valid := c.frame(pqCalibValid, 0)
	ctxEnd := 4 + len(c.ctx)
	pkEnd := ctxEnd + 2 + len(c.pk)
	msgStart := pkEnd + 4
	raw := func(version byte, alg uint16, msgLen uint32) []byte {
		return pqRawFrame(version, alg, uint8(len(c.ctx)), c.ctx, uint16(len(c.pk)), c.pk, msgLen, c.msg, uint32(len(c.sig)), c.sig)
	}
	n := uint32(len(c.msg))
	for _, tc := range []struct {
		name    string
		frame   []byte
		wantErr error
		wantMsg string
	}{
		{"Early/ShortInput", valid[:pqVerifierFixedSize-1], ErrPQVerifierMalformedInput, "need at least"},
		{"Early/BadVersion", raw(0x01, algID, n), ErrPQVerifierMalformedInput, "version"},
		{"Early/DisallowedAlg", raw(PQVerifierFrameVersion, 0x0004, n), ErrPQVerifierDisallowedAlg, "disallowed"},
		// The input holds the whole context but only one byte of the 2-byte
		// public key length that follows it, which the "truncated ctx" check
		// rejects: it requires ctxLen + 2 bytes after the 4-byte header.
		{"Early/CtxTruncated", valid[:ctxEnd+1], ErrPQVerifierMalformedInput, "truncated ctx"},
		{"Early/PkTruncated", valid[:ctxEnd+2+100], ErrPQVerifierMalformedInput, "truncated public key"},
		{"Early/MsgLenZero", raw(PQVerifierFrameVersion, algID, 0), ErrPQVerifierMalformedInput, "msgLen"},
		{"Early/MsgLenTooLarge", raw(PQVerifierFrameVersion, algID, PQVerifierMaxMsgBytes+1), ErrPQVerifierMalformedInput, "msgLen"},
		{"Early/MsgTruncated", valid[:msgStart+1000], ErrPQVerifierMalformedInput, "truncated message"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			pqCalibRunErr(b, tc.frame, tc.wantErr, tc.wantMsg)
		})
	}
}

// BenchmarkPQVerifierCalibVerifyOnly times the scheme's verifier alone,
// without frame parsing, RequiredGas and the Run wrapper, for every scheme
// and message length (sample 0). Unlike the benchmarks above it reports no
// gas/op or ns/gas. Its difference to BenchmarkPQVerifierCalibValid is the
// precompile overhead around the cryptography.
func BenchmarkPQVerifierCalibVerifyOnly(b *testing.B) {
	for _, spec := range pqSpec {
		scheme, err := lookupPQScheme(spec.algID)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(spec.name, func(b *testing.B) {
			for _, size := range pqCalibSizes {
				b.Run(size.name, func(b *testing.B) {
					c := pqCalibFixture(b, spec.algID, 0, size.n, pqCalibCtxDefault)
					if ok, err := scheme.verify(c.pk, c.msg, c.ctx, c.sig); err != nil || !ok {
						b.Fatalf("setup check: ok=%v err=%v", ok, err)
					}
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						_, _ = scheme.verify(c.pk, c.msg, c.ctx, c.sig)
					}
				})
			}
		})
	}
}

// BenchmarkPQVerifierCalibRequiredGas times RequiredGas alone, which parses
// the frame, on a maximum-size frame. It reports no gas/op or ns/gas.
func BenchmarkPQVerifierCalibRequiredGas(b *testing.B) {
	var p vm.PrecompiledContract = pqVerifierPrecompile{}
	c := pqCalibFixture(b, 0x0001, 0, PQVerifierMaxMsgBytes, pqCalibCtxDefault)
	frame := c.frame(pqCalibValid, 0)
	if want := pqVerifierGas(pqMLDSA44, PQVerifierMaxMsgBytes); p.RequiredGas(frame) != want {
		b.Fatalf("RequiredGas != %d", want)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink uint64
	for i := 0; i < b.N; i++ {
		sink += p.RequiredGas(frame)
	}
	pqCalibSink += sink
}
