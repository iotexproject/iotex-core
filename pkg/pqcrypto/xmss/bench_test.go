// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"context"
	"crypto/sha256"
	"fmt"
	"runtime"
	"testing"
)

// The benchmarks use the full XMSS-SHA2_16_192 parameter set and sign a
// 76-byte message, the size of an IIP-66 VOTE_MSG. Keygen builds a whole
// 65,536-leaf tree per iteration; run it with -benchtime=1x or a few x.

var benchMsg = func() []byte {
	d := sha256.Sum256([]byte("pkg/pqcrypto/xmss benchmark"))
	m := make([]byte, 0, 76)
	for len(m) < 76 {
		m = append(m, d[:]...)
	}
	return m[:76]
}()

func BenchmarkKeyGen(b *testing.B) {
	pars := []int{1, runtime.GOMAXPROCS(0)}
	if pars[1] == 1 {
		pars = pars[:1]
	}
	for _, par := range pars {
		b.Run(fmt.Sprintf("parallelism=%d", par), func(b *testing.B) {
			for b.Loop() {
				k, err := GenerateTreeParallel(context.Background(), alg, &Options{Parallelism: par})
				if err != nil {
					b.Fatal(err)
				}
				k.Zeroize()
			}
		})
	}
}

// BenchmarkSign includes the verify-before-release check that every Sign
// performs. It moves the shared key's counter, so it cannot run longer
// than NumLeaves signatures in total.
func BenchmarkSign(b *testing.B) {
	k := full16(b)
	defer k.next.Store(0)
	k.next.Store(0)
	b.ReportAllocs()
	for b.Loop() {
		if k.Exhausted() {
			k.next.Store(0)
		}
		if _, err := k.Sign(benchMsg); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVerify(b *testing.B) {
	k := full16(b)
	defer k.next.Store(0)
	sig, err := k.Sign(benchMsg)
	if err != nil {
		b.Fatal(err)
	}
	pub := k.PublicKey()
	b.ReportAllocs()
	for b.Loop() {
		if err := Verify(alg, pub, benchMsg, sig); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkVerifyParallel verifies on GOMAXPROCS goroutines at once; its
// ns/op is the per-signature cost at full throughput (an IIP-66 round
// verifies up to 24 votes).
func BenchmarkVerifyParallel(b *testing.B) {
	k := full16(b)
	defer k.next.Store(0)
	sig, err := k.Sign(benchMsg)
	if err != nil {
		b.Fatal(err)
	}
	pub := k.PublicKey()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := Verify(alg, pub, benchMsg, sig); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
