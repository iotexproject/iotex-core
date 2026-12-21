// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/core/vm"
)

// IIP-64 §3.4 gas calibration benchmarks for the 0x64000B PQVerifier.
//
// These benchmarks complete the matrix of the ns/gas benchmarks in
// pqverifier_bench_test.go (valid signatures over a 32-byte digest and over
// MAX_MSG_BYTES) with the cases that file does not cover:
//
//   - valid signatures over a 1 KiB message, and with a 255-byte context;
//   - invalid signatures: the worst-case rejection path (a well-formed frame
//     whose message was altered, so the whole verification runs and then
//     fails) and an all-0xFF signature (the fast-fail candidate);
//   - malformed frames, which Run rejects before any cryptography;
//   - the verifier alone, without frame parsing and the Run wrapper.
//
// Every benchmark reports gas/op (RequiredGas under the current schedule)
// and ns/gas. Signing the fixtures happens once per (scheme, message length,
// context length), outside the timed region; the small SLH-DSA variants take
// seconds to sign a 64 KiB message, so a full run spends most of its
// wall-clock time in setup, not in the measurement.

const (
	pqCalibCtxMax = 255 // the longest FIPS 204 / FIPS 205 context string
)

// pqCalibSizes are the message lengths of the calibration matrix.
var pqCalibSizes = []struct {
	name string
	n    int
}{
	{"32B", 32},
	{"1KiB", 1024},
	{"64KiB", PQVerifierMaxMsgBytes},
}

type pqCalibKey struct {
	algID  uint16
	msgLen int
	ctxLen int
}

type pqCalibCase struct {
	pk, msg, ctx, sig []byte
}

var pqCalibCache = map[pqCalibKey]*pqCalibCase{}

// pqCalibMsg returns the deterministic benchmark message of length n. The
// 32-byte message is pqTestMsg, so its checked-in vectors can be reused.
func pqCalibMsg(n int) []byte {
	if n == len(pqTestMsg) {
		return pqTestMsg
	}
	msg := make([]byte, n)
	for i := range msg {
		msg[i] = byte(i*31 + 7)
	}
	return msg
}

// pqCalibCtx returns the deterministic context string of length n; the
// 16-byte one is pqTestCtx.
func pqCalibCtx(n int) []byte {
	if n == len(pqTestCtx) {
		return pqTestCtx
	}
	ctx := make([]byte, n)
	for i := range ctx {
		ctx[i] = byte(i*17 + 3)
	}
	return ctx
}

// pqCalibFixture returns a valid (pk, msg, ctx, sig) of the given shape,
// signing it on first use.
func pqCalibFixture(b *testing.B, algID uint16, msgLen, ctxLen int) *pqCalibCase {
	b.Helper()
	key := pqCalibKey{algID, msgLen, ctxLen}
	if c, ok := pqCalibCache[key]; ok {
		return c
	}
	c := &pqCalibCase{msg: pqCalibMsg(msgLen), ctx: pqCalibCtx(ctxLen)}
	if msgLen == len(pqTestMsg) && ctxLen == len(pqTestCtx) {
		f := pqTestFixtures(b)[algID]
		c.pk, c.sig = f.pk, f.sig
	} else {
		var err error
		if c.pk, c.sig, err = pqDeterministicSign(algID, c.msg, c.ctx); err != nil {
			b.Fatal(err)
		}
	}
	pqCalibCache[key] = c
	return c
}

func (c *pqCalibCase) frame(algID uint16) []byte {
	return pqFrame(algID, c.ctx, c.pk, c.msg, c.sig)
}

// wrongMsgFrame is a well-formed frame whose message differs from the signed
// one in its last byte. No stage of verification can reject it early.
func (c *pqCalibCase) wrongMsgFrame(algID uint16) []byte {
	msg := bytes.Clone(c.msg)
	msg[len(msg)-1] ^= 1
	return pqFrame(algID, c.ctx, c.pk, msg, c.sig)
}

// garbageSigFrame is a well-formed frame whose signature is all 0xFF.
func (c *pqCalibCase) garbageSigFrame(algID uint16) []byte {
	sig := bytes.Repeat([]byte{0xFF}, len(c.sig))
	return pqFrame(algID, c.ctx, c.pk, c.msg, sig)
}

// pqCalibRun times p.Run(frame). want is the expected 32-byte word, or nil
// if Run must fail with an error wrapping wantErr.
func pqCalibRun(b *testing.B, frame, want []byte, wantErr error) {
	b.Helper()
	p := pqVerifierPrecompile{}
	gas := p.RequiredGas(frame)
	check := func() {
		out, err := p.Run(frame)
		if want != nil {
			if err != nil || !bytes.Equal(out, want) {
				b.Fatalf("Run: out=%x err=%v, want %x", out, err, want)
			}
			return
		}
		if !errors.Is(err, wantErr) {
			b.Fatalf("Run: err=%v, want %v", err, wantErr)
		}
	}
	check()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = p.Run(frame)
	}
	b.StopTimer()
	if gas > 0 && b.N > 0 {
		nsPerOp := float64(b.Elapsed().Nanoseconds()) / float64(b.N)
		b.ReportMetric(float64(gas), "gas/op")
		b.ReportMetric(nsPerOp/float64(gas), "ns/gas")
	}
}

// BenchmarkPQVerifierCalibValid covers the valid-signature cells that
// BenchmarkPQVerifierShortMsg and BenchmarkPQVerifierMaxMsg do not: a 1 KiB
// message, and a 32-byte message with a 255-byte context.
func BenchmarkPQVerifierCalibValid(b *testing.B) {
	for _, spec := range pqSpec {
		b.Run(spec.name, func(b *testing.B) {
			for _, tc := range []struct {
				name           string
				msgLen, ctxLen int
			}{
				{"1KiB", 1024, len(pqTestCtx)},
				{"32B-ctx255", 32, pqCalibCtxMax},
			} {
				b.Run(tc.name, func(b *testing.B) {
					c := pqCalibFixture(b, spec.algID, tc.msgLen, tc.ctxLen)
					pqCalibRun(b, c.frame(spec.algID), pqVerifierTrue, nil)
				})
			}
		})
	}
}

// BenchmarkPQVerifierCalibInvalid measures well-formed frames that Run
// answers with the word 0, for every scheme and message length:
//
//	WrongMsg    the signature does not match the message; the whole
//	            verification runs and fails at the final comparison, the
//	            worst-case rejection path an attacker can force at full price
//	GarbageSig  an all-0xFF signature, which a verifier may reject while
//	            decoding it, before the expensive part
func BenchmarkPQVerifierCalibInvalid(b *testing.B) {
	for _, spec := range pqSpec {
		b.Run(spec.name, func(b *testing.B) {
			for _, size := range pqCalibSizes {
				b.Run(size.name, func(b *testing.B) {
					c := pqCalibFixture(b, spec.algID, size.n, len(pqTestCtx))
					b.Run("WrongMsg", func(b *testing.B) {
						pqCalibRun(b, c.wrongMsgFrame(spec.algID), pqVerifierFalse, nil)
					})
					b.Run("GarbageSig", func(b *testing.B) {
						pqCalibRun(b, c.garbageSigFrame(spec.algID), pqVerifierFalse, nil)
					})
				})
			}
		})
	}
}

// BenchmarkPQVerifierCalibMalformed measures frames that Run rejects with an
// error, i.e. without running any cryptography. Per scheme and message
// length it covers the two rejections that happen last, after the whole
// frame has been walked, which is the most parsing work a malformed frame
// can cost:
//
//	LengthMismatch  the frame is one byte short of what its header declares
//	WrongSigSize    consistent header, but the signature is one byte short
//
// The Early cases are scheme-independent rejections at each earlier check,
// built on a maximum-size ML-DSA-44 frame to show that rejection cost does
// not grow with the payload.
func BenchmarkPQVerifierCalibMalformed(b *testing.B) {
	for _, spec := range pqSpec {
		b.Run(spec.name, func(b *testing.B) {
			for _, size := range pqCalibSizes {
				b.Run(size.name, func(b *testing.B) {
					c := pqCalibFixture(b, spec.algID, size.n, len(pqTestCtx))
					valid := c.frame(spec.algID)
					b.Run("LengthMismatch", func(b *testing.B) {
						pqCalibRun(b, valid[:len(valid)-1], nil, ErrPQVerifierMalformedInput)
					})
					b.Run("WrongSigSize", func(b *testing.B) {
						short := *c
						short.sig = c.sig[:len(c.sig)-1]
						pqCalibRun(b, short.frame(spec.algID), nil, ErrPQVerifierMalformedInput)
					})
				})
			}
		})
	}

	const algID = 0x0001
	c := pqCalibFixture(b, algID, PQVerifierMaxMsgBytes, len(pqTestCtx))
	valid := c.frame(algID)
	raw := func(version byte, alg uint16, ctxLen uint8, msgLen uint32) []byte {
		return pqRawFrame(version, alg, ctxLen, c.ctx, uint16(len(c.pk)), c.pk, msgLen, c.msg, uint32(len(c.sig)), c.sig)
	}
	n := uint32(len(c.msg))
	for _, tc := range []struct {
		name    string
		frame   []byte
		wantErr error
	}{
		{"Early/ShortInput", valid[:pqVerifierFixedSize-1], ErrPQVerifierMalformedInput},
		{"Early/BadVersion", raw(0x01, algID, uint8(len(c.ctx)), n), ErrPQVerifierMalformedInput},
		{"Early/DisallowedAlg", raw(PQVerifierFrameVersion, 0x0004, uint8(len(c.ctx)), n), ErrPQVerifierDisallowedAlg},
		{"Early/CtxOverrun", raw(PQVerifierFrameVersion, algID, 0xFF, n), ErrPQVerifierMalformedInput},
		{"Early/MsgLenZero", raw(PQVerifierFrameVersion, algID, uint8(len(c.ctx)), 0), ErrPQVerifierMalformedInput},
		{"Early/MsgLenTooLarge", raw(PQVerifierFrameVersion, algID, uint8(len(c.ctx)), PQVerifierMaxMsgBytes+1), ErrPQVerifierMalformedInput},
	} {
		b.Run(tc.name, func(b *testing.B) {
			pqCalibRun(b, tc.frame, nil, tc.wantErr)
		})
	}
}

// BenchmarkPQVerifierCalibVerifyOnly times the scheme's verifier alone,
// without frame parsing and the Run wrapper, for every scheme and message
// length. Its difference to BenchmarkPQVerifierCalibValid (1 KiB) and to the
// ns/op of the benchmarks in pqverifier_bench_test.go is the precompile
// overhead around the cryptography.
func BenchmarkPQVerifierCalibVerifyOnly(b *testing.B) {
	for _, spec := range pqSpec {
		scheme, err := lookupPQScheme(spec.algID)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(spec.name, func(b *testing.B) {
			for _, size := range pqCalibSizes {
				b.Run(size.name, func(b *testing.B) {
					c := pqCalibFixture(b, spec.algID, size.n, len(pqTestCtx))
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

// BenchmarkPQVerifierCalibRequiredGas times RequiredGas, which the EVM calls
// before Run and which parses the frame as well, on a maximum-size frame.
func BenchmarkPQVerifierCalibRequiredGas(b *testing.B) {
	var p vm.PrecompiledContract = pqVerifierPrecompile{}
	c := pqCalibFixture(b, 0x0001, PQVerifierMaxMsgBytes, len(pqTestCtx))
	frame := c.frame(0x0001)
	if want := pqVerifierGas(pqMLDSA44, PQVerifierMaxMsgBytes); p.RequiredGas(frame) != want {
		b.Fatalf("RequiredGas != %d", want)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = p.RequiredGas(frame)
	}
}
