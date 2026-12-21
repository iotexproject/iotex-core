// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// BenchmarkPQVerifierBaselineEcrecover measures the 0x01 ecrecover precompile
// (3,000 gas) as the ns/gas calibration baseline for IIP-64 §3.4.
func BenchmarkPQVerifierBaselineEcrecover(b *testing.B) {
	key, err := crypto.GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	digest := sha256.Sum256([]byte("IIP-64 ecrecover baseline"))
	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		b.Fatal(err)
	}
	// ecrecover input: hash(32) || v(32, right-aligned 27/28) || r(32) || s(32)
	input := make([]byte, 128)
	copy(input[0:32], digest[:])
	input[63] = sig[64] + 27
	copy(input[64:96], sig[0:32])
	copy(input[96:128], sig[32:64])

	ecrecover := vm.ActivePrecompiledContracts(params.Rules{IsIstanbul: true})[common.BytesToAddress([]byte{0x01})]
	gas := ecrecover.RequiredGas(input)
	want := common.LeftPadBytes(crypto.PubkeyToAddress(key.PublicKey).Bytes(), 32)
	out, err := ecrecover.Run(input)
	if err != nil || !bytes.Equal(out, want) {
		b.Fatalf("ecrecover setup check failed: err=%v out=%x want=%x", err, out, want)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err = ecrecover.Run(input)
		if err != nil || len(out) != 32 {
			b.Fatalf("ecrecover failed: %v", err)
		}
	}
	b.StopTimer()
	if gas > 0 && b.N > 0 {
		nsPerOp := float64(b.Elapsed().Nanoseconds()) / float64(b.N)
		b.ReportMetric(float64(gas), "gas/op")
		b.ReportMetric(nsPerOp/float64(gas), "ns/gas")
	}
}

// BenchmarkPQVerifierShortMsg benchmarks 0x64000B verification for all 9 active
// IIP-64 §2.2 schemes at the 32-byte transaction digest size, reporting both
// ns/op and ns/gas under the current RequiredGas schedule.
func BenchmarkPQVerifierShortMsg(b *testing.B) {
	fixtures := pqTestFixtures(b)
	p := pqVerifierPrecompile{}
	for _, spec := range pqSpec {
		spec := spec
		frame := fixtures[spec.algID].frame()
		gas := p.RequiredGas(frame)
		b.Run(spec.name, func(b *testing.B) {
			out, err := p.Run(frame)
			if err != nil || !bytes.Equal(out, pqVerifierTrue) {
				b.Fatalf("%s setup check failed: err=%v out=%x", spec.name, err, out)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err = p.Run(frame)
				if err != nil || len(out) != 32 || out[31] != 1 {
					b.Fatalf("%s verify failed: %v", spec.name, err)
				}
			}
			b.StopTimer()
			if gas > 0 && b.N > 0 {
				nsPerOp := float64(b.Elapsed().Nanoseconds()) / float64(b.N)
				b.ReportMetric(float64(gas), "gas/op")
				b.ReportMetric(nsPerOp/float64(gas), "ns/gas")
			}
		})
	}
}

// BenchmarkPQVerifierMaxMsg benchmarks 0x64000B verification at MAX_MSG_BYTES
// (65,536 bytes) across all 9 active schemes to verify per-word hashing gas
// (PQVerifierWordGas) at the worst-case message bound.
func BenchmarkPQVerifierMaxMsg(b *testing.B) {
	msg := make([]byte, PQVerifierMaxMsgBytes)
	for i := range msg {
		msg[i] = byte(i*31 + 7)
	}
	p := pqVerifierPrecompile{}
	for _, spec := range pqSpec {
		spec := spec
		b.Run(spec.name, func(b *testing.B) {
			pk, sig, err := pqDeterministicSign(spec.algID, msg, pqTestCtx)
			if err != nil {
				b.Fatal(err)
			}
			frame := pqFrame(spec.algID, pqTestCtx, pk, msg, sig)
			gas := p.RequiredGas(frame)
			out, err := p.Run(frame)
			if err != nil || !bytes.Equal(out, pqVerifierTrue) {
				b.Fatalf("%s max-msg setup check failed: err=%v out=%x", spec.name, err, out)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err = p.Run(frame)
				if err != nil || len(out) != 32 || out[31] != 1 {
					b.Fatalf("%s max-msg verify failed: %v", spec.name, err)
				}
			}
			b.StopTimer()
			if gas > 0 && b.N > 0 {
				nsPerOp := float64(b.Elapsed().Nanoseconds()) / float64(b.N)
				b.ReportMetric(float64(gas), "gas/op")
				b.ReportMetric(nsPerOp/float64(gas), "ns/gas")
			}
		})
	}
}
