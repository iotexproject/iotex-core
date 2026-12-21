// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqcrypto

import (
	"bytes"
	"errors"
	"testing"
)

// IIP-64 §3.4 gas calibration benchmarks for Verify. BenchmarkVerify measures
// a 32-byte message under a short context; these cover the rest of the
// calibration matrix for the schemes this package implements: message
// lengths of 32 B, 1 KiB and 64 KiB (IIP-64 MAX_MSG_BYTES), a 255-byte
// (maximum) context, and invalid signatures.
//
// SLH-DSA-SHAKE-192s is reserved in the 0x64000B precompile but is
// implemented here; it is a data point for a Keccak-based SLH-DSA, which
// SHA-256 hardware does not accelerate.

var calibSizes = []struct {
	name string
	n    int
}{
	{"32B", 32},
	{"1KiB", 1024},
	{"64KiB", 65536},
}

func calibMsg(n int) []byte {
	msg := make([]byte, n)
	for i := range msg {
		msg[i] = byte(i*31 + 7)
	}
	return msg
}

func calibCtx(n int) []byte {
	ctx := make([]byte, n)
	for i := range ctx {
		ctx[i] = byte(i*17 + 3)
	}
	return ctx
}

// BenchmarkVerifyCalib measures Verify for every scheme and message length
// with a valid signature, with a valid signature under a 255-byte context
// (32-byte message), and with an invalid one. The invalid cases are
//
//	WrongMsg    the message differs from the signed one; the whole
//	            verification runs and fails (worst-case rejection)
//	GarbageSig  an all-0xFF signature of the right length (fast-fail candidate)
func BenchmarkVerifyCalib(b *testing.B) {
	for _, info := range Schemes() {
		b.Run(info.Name, func(b *testing.B) {
			pub, priv, err := GenerateKey(info.AlgID, nil)
			if err != nil {
				b.Fatal(err)
			}
			run := func(b *testing.B, msg, ctx, sig []byte, wantErr error) {
				b.Helper()
				if err := Verify(info.AlgID, pub, msg, ctx, sig); !errors.Is(err, wantErr) {
					b.Fatalf("Verify: %v, want %v", err, wantErr)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					_ = Verify(info.AlgID, pub, msg, ctx, sig)
				}
			}
			for _, size := range calibSizes {
				msg, ctx := calibMsg(size.n), calibCtx(16)
				sig, err := Sign(info.AlgID, priv, msg, ctx)
				if err != nil {
					b.Fatal(err)
				}
				b.Run("Valid/"+size.name, func(b *testing.B) {
					run(b, msg, ctx, sig, nil)
				})
				b.Run("Invalid/WrongMsg/"+size.name, func(b *testing.B) {
					wrong := bytes.Clone(msg)
					wrong[len(wrong)-1] ^= 1
					run(b, wrong, ctx, sig, ErrVerifyFailed)
				})
				b.Run("Invalid/GarbageSig/"+size.name, func(b *testing.B) {
					run(b, msg, ctx, bytes.Repeat([]byte{0xFF}, len(sig)), ErrVerifyFailed)
				})
			}
			b.Run("Valid/32B-ctx255", func(b *testing.B) {
				msg, ctx := calibMsg(32), calibCtx(MaxContextSize)
				sig, err := Sign(info.AlgID, priv, msg, ctx)
				if err != nil {
					b.Fatal(err)
				}
				run(b, msg, ctx, sig, nil)
			})
		})
	}
}
