// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqcrypto

import (
	"crypto/sha256"
	"testing"
)

// The benchmarks sign and verify a 32-byte digest with a short context, the
// shape of protocol transaction signatures (IIP-64 §3.2).
var (
	benchMsg = sha256.Sum256([]byte("pkg/pqcrypto benchmark"))
	benchCtx = []byte("IoTeX-PQ-Bench-v1")
)

func BenchmarkVerify(b *testing.B) {
	for _, info := range Schemes() {
		b.Run(info.Name, func(b *testing.B) {
			pub, priv, err := GenerateKey(info.AlgID, nil)
			if err != nil {
				b.Fatal(err)
			}
			sig, err := Sign(info.AlgID, priv, benchMsg[:], benchCtx)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := Verify(info.AlgID, pub, benchMsg[:], benchCtx, sig); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkSign(b *testing.B) {
	for _, info := range Schemes() {
		b.Run(info.Name, func(b *testing.B) {
			_, priv, err := GenerateKey(info.AlgID, nil)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := Sign(info.AlgID, priv, benchMsg[:], benchCtx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkGenerateKey(b *testing.B) {
	for _, info := range Schemes() {
		b.Run(info.Name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, _, err := GenerateKey(info.AlgID, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
