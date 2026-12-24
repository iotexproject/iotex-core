// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rv64im

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"
)

func ri(op, rd, f3, rs1 uint32, imm int32) uint32 {
	return uint32(imm)&4095<<20 | rs1<<15 | f3<<12 | rd<<7 | op
}
func rr(op, rd, f3, rs1, rs2, f7 uint32) uint32 {
	return f7<<25 | rs2<<20 | rs1<<15 | f3<<12 | rd<<7 | op
}
func st(f3, rs1, rs2 uint32, imm int32) uint32 {
	u := uint32(imm) & 4095
	return u>>5<<25 | rs2<<20 | rs1<<15 | f3<<12 | (u&31)<<7 | 0x23
}
func br(f3, rs1, rs2 uint32, imm int32) uint32 {
	u := uint32(imm)
	return (u>>12&1)<<31 | (u>>5&63)<<25 | rs2<<20 | rs1<<15 | f3<<12 | (u>>1&15)<<8 | (u>>11&1)<<7 | 0x63
}
func jal(rd uint32, imm int32) uint32 {
	u := uint32(imm)
	return (u>>20&1)<<31 | (u>>1&1023)<<21 | (u>>11&1)<<20 | (u>>12&255)<<12 | rd<<7 | 0x6f
}
func codeOf(words ...uint32) []byte {
	code := make([]byte, 4*len(words))
	for i, w := range words {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	return code
}
func rawFrame(selector uint64, values ...uint64) []byte {
	f := make([]byte, 8+8*len(values))
	binary.LittleEndian.PutUint64(f, selector)
	for i, v := range values {
		binary.LittleEndian.PutUint64(f[8+8*i:], v)
	}
	return f
}
func runOp(t *testing.T, w uint32, a, b, want uint64) {
	t.Helper()
	code := codeOf(ri(3, 5, 3, 10, 8), ri(3, 6, 3, 10, 16), w, st(3, 12, 7, 0), ri(0x13, 10, 0, 0, 1), 0x73)
	frame := rawFrame(SelectorHash, a, b)
	got := Execute(code, frame, 1000000)
	if !got.Success || !got.Valid || binary.LittleEndian.Uint64(got.Output[:]) != want {
		t.Fatalf("instruction %08x (%016x,%016x): %+v output=%x want=%016x", w, a, b, got, got.Output, want)
	}
}

func TestIntegerInstructions(t *testing.T) {
	const neg = ^uint64(0)
	tests := []struct {
		name       string
		w          uint32
		a, b, want uint64
	}{
		{"LUI", 0x800003b7, 0, 0, 0xffffffff80000000},
		{"AUIPC", 0xfffff397, 0, 0, 8},
		{"ADDI", ri(0x13, 7, 0, 5, -2), 1, 0, neg},
		{"SLTI", ri(0x13, 7, 2, 5, 0), neg, 0, 1},
		{"SLTI-false", ri(0x13, 7, 2, 5, -1), 0, 0, 0},
		{"SLTIU", ri(0x13, 7, 3, 5, -1), 1, 0, 1},
		{"SLTIU-false", ri(0x13, 7, 3, 5, 1), neg, 0, 0},
		{"XORI", ri(0x13, 7, 4, 5, -1), 0xff, 0, neg ^ 0xff},
		{"ORI", ri(0x13, 7, 6, 5, 0x123), 0x400, 0, 0x523},
		{"ANDI", ri(0x13, 7, 7, 5, 0x123), 0x103, 0, 0x103},
		{"SLLI", ri(0x13, 7, 1, 5, 63), 1, 0, 1 << 63},
		{"SRLI", ri(0x13, 7, 5, 5, 63), neg, 0, 1},
		{"SRAI", ri(0x13, 7, 5, 5, 0x400+63), 1 << 63, 0, neg},
		{"ADDIW", ri(0x1b, 7, 0, 5, 1), 0x7fffffff, 0, 0xffffffff80000000},
		{"SLLIW", ri(0x1b, 7, 1, 5, 31), 1, 0, 0xffffffff80000000},
		{"SRLIW", ri(0x1b, 7, 5, 5, 1), neg, 0, 0x7fffffff},
		{"SRAIW", ri(0x1b, 7, 5, 5, 0x41f), 0x80000000, 0, neg},
		{"ADD", rr(0x33, 7, 0, 5, 6, 0), neg, 2, 1},
		{"SUB", rr(0x33, 7, 0, 5, 6, 32), 1, 2, neg},
		{"SLL", rr(0x33, 7, 1, 5, 6, 0), 1, 127, 1 << 63},
		{"SLT", rr(0x33, 7, 2, 5, 6, 0), neg, 0, 1},
		{"SLTU", rr(0x33, 7, 3, 5, 6, 0), neg, 0, 0},
		{"XOR", rr(0x33, 7, 4, 5, 6, 0), 0xaa, 0x55, 0xff},
		{"SRL", rr(0x33, 7, 5, 5, 6, 0), neg, 127, 1},
		{"SRA", rr(0x33, 7, 5, 5, 6, 32), 1 << 63, 127, neg},
		{"OR", rr(0x33, 7, 6, 5, 6, 0), 0xa0, 0x55, 0xf5},
		{"AND", rr(0x33, 7, 7, 5, 6, 0), 0xaa, 0x55, 0},
		{"ADDW", rr(0x3b, 7, 0, 5, 6, 0), 0x7fffffff, 1, 0xffffffff80000000},
		{"SUBW", rr(0x3b, 7, 0, 5, 6, 32), 0x100000000, 1, neg},
		{"SLLW", rr(0x3b, 7, 1, 5, 6, 0), 1, 63, 0xffffffff80000000},
		{"SRLW", rr(0x3b, 7, 5, 5, 6, 0), neg, 33, 0x7fffffff},
		{"SRAW", rr(0x3b, 7, 5, 5, 6, 32), 0x80000000, 63, neg},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { runOp(t, tt.w, tt.a, tt.b, tt.want) })
	}
}

func TestMultiplyDivide(t *testing.T) {
	const neg = ^uint64(0)
	tests := []struct {
		name       string
		f3         uint32
		word       bool
		a, b, want uint64
	}{
		{"MUL", 0, false, neg, 2, neg - 1}, {"MULW", 0, true, 0x7fffffff, 2, neg - 1},
		{"DIV", 4, false, uint64(neg - 6), 3, neg - 1}, {"DIVU", 5, false, neg, 2, 0x7fffffffffffffff},
		{"REM", 6, false, neg - 6, 3, neg}, {"REMU", 7, false, neg, 2, 1},
		{"DIVW", 4, true, 0xfffffff9, 3, neg - 1}, {"DIVUW", 5, true, 0xffffffff, 1, neg},
		{"REMW", 6, true, 0xfffffff9, 3, neg}, {"REMUW", 7, true, 0x80000000, 0xffffffff, 0xffffffff80000000},
		{"DIV-overflow", 4, false, 1 << 63, neg, 1 << 63}, {"REM-overflow", 6, false, 1 << 63, neg, 0},
		{"DIVW-overflow", 4, true, 1 << 31, neg, 0xffffffff80000000}, {"REMW-overflow", 6, true, 1 << 31, neg, 0},
		{"DIVUW-low32", 5, true, 0x1ffffffff, 0x100000002, 0x7fffffff},
		{"REMUW-low32", 7, true, 0x180000000, 0x1ffffffff, 0xffffffff80000000},
	}
	for _, word := range []bool{false, true} {
		for f3 := uint32(4); f3 < 8; f3++ {
			want := neg
			if f3 >= 6 {
				want = 0x1234567880000001
				if word {
					want = 0xffffffff80000001
				}
			}
			tests = append(tests, struct {
				name       string
				f3         uint32
				word       bool
				a, b, want uint64
			}{fmt.Sprintf("zero-%v-%d", word, f3), f3, word, 0x1234567880000001, 0, want})
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := uint32(0x33)
			if tt.word {
				op = 0x3b
			}
			runOp(t, rr(op, 7, tt.f3, 5, 6, 1), tt.a, tt.b, tt.want)
		})
	}
	// An independent arbitrary-precision oracle covers all high-product sign combinations.
	values := []uint64{0, 1, 2, 1 << 31, 1 << 63, 1<<63 - 1, neg, neg - 1, 0x123456789abcdef0}
	for f3 := uint32(1); f3 <= 3; f3++ {
		for _, a := range values {
			for _, b := range values {
				x, y := new(big.Int).SetUint64(a), new(big.Int).SetUint64(b)
				if f3 <= 2 {
					x.SetInt64(int64(a))
				}
				if f3 == 1 {
					y.SetInt64(int64(b))
				}
				x.Mul(x, y).Rsh(x, 64)
				x.And(x, new(big.Int).SetUint64(neg))
				runOp(t, rr(0x33, 7, f3, 5, 6, 1), a, b, x.Uint64())
			}
		}
	}
}

func TestBranches(t *testing.T) {
	for _, tt := range []struct {
		f3   uint32
		a, b uint64
		take bool
	}{
		{0, 1, 1, true}, {0, 1, 2, false}, {1, 1, 2, true}, {1, 1, 1, false},
		{4, ^uint64(0), 0, true}, {4, 0, ^uint64(0), false}, {5, 0, ^uint64(0), true}, {5, ^uint64(0), 0, false},
		{6, 0, ^uint64(0), true}, {6, ^uint64(0), 0, false}, {7, ^uint64(0), 0, true}, {7, 0, ^uint64(0), false},
	} {
		code := codeOf(ri(3, 5, 3, 10, 8), ri(3, 6, 3, 10, 16), ri(0x13, 10, 0, 0, 0), br(tt.f3, 5, 6, 8), ri(0x13, 10, 0, 0, 1), 0x73)
		got := Execute(code, rawFrame(SelectorVerify, tt.a, tt.b), 1000000)
		if !got.Success || got.Valid == tt.take {
			t.Fatalf("branch %+v: %+v", tt, got)
		}
	}
	// A backwards branch terminates after exactly three iterations.
	code := codeOf(ri(0x13, 5, 0, 0, 3), ri(0x13, 5, 0, 5, -1), br(1, 5, 0, -4), ri(0x13, 10, 0, 0, 1), 0x73)
	got := Execute(code, nil, 1000000)
	if !got.Valid || got.Steps != 9 {
		t.Fatal(got)
	}
	// An unaligned target on an untaken branch must not fault.
	code = codeOf(br(1, 0, 0, 2), ri(0x13, 10, 0, 0, 1), 0x73)
	if got = Execute(code, nil, 1000000); !got.Success {
		t.Fatal(got)
	}
}

func TestJumpsAndRegisters(t *testing.T) {
	// JAL writes the return address and skips an illegal word.
	code := codeOf(jal(7, 8), 0, st(3, 12, 7, 0), ri(0x13, 10, 0, 0, 1), 0x73)
	got := Execute(code, rawFrame(SelectorHash), 1000000)
	if !got.Success || binary.LittleEndian.Uint64(got.Output[:]) != CodeBaseAddr+4 {
		t.Fatal(got)
	}
	// JALR reads its source before writing the same register and clears bit zero.
	code = codeOf(0x00000397, ri(0x13, 7, 0, 7, 17), ri(0x67, 7, 0, 7, 0), 0, st(3, 12, 7, 0), ri(0x13, 10, 0, 0, 1), 0x73)
	got = Execute(code, rawFrame(SelectorHash), 1000000)
	if !got.Success || binary.LittleEndian.Uint64(got.Output[:]) != CodeBaseAddr+12 {
		t.Fatal(got)
	}
	// A negative jump displacement returns from a forward jump.
	code = codeOf(jal(0, 12), ri(0x13, 10, 0, 0, 1), 0x73, jal(0, -8))
	if got = Execute(code, nil, 1000000); !got.Success || got.Steps != 4 {
		t.Fatal(got)
	}
	for r := uint32(0); r < 32; r++ {
		c := codeOf(st(3, 12, r, 0), ri(0x13, 10, 0, 0, 1), 0x73)
		f := rawFrame(SelectorHash)
		want := uint64(0)
		switch r {
		case 2:
			want = InitialSP
		case 10:
			want = InputBaseAddr
		case 11:
			want = uint64(len(f))
		case 12:
			want = DataBaseAddr
		}
		result := Execute(c, f, 1000000)
		if !result.Success || binary.LittleEndian.Uint64(result.Output[:]) != want {
			t.Fatalf("initial x%d: %+v", r, result)
		}
	}
	// RISC-V HINT encodings (rd == x0 with non-NOP ADDI) must trap per IIP-67 §3.2(2).
	code = codeOf(ri(0x13, 0, 0, 0, 99), st(3, 12, 0, 0), ri(0x13, 10, 0, 0, 1), 0x73)
	if got = Execute(code, rawFrame(SelectorHash), 1000000); got.Trap != ErrIllegalInstruction || got.Success {
		t.Fatal(got)
	}
	// Canonical NOP (ADDI x0, x0, 0 = 0x00000013) remains legal and x0 stays 0.
	code = codeOf(0x00000013, st(3, 12, 0, 0), ri(0x13, 10, 0, 0, 1), 0x73)
	if got = Execute(code, rawFrame(SelectorHash), 1000000); !got.Success || !got.Valid || got.Output != [32]byte{} {
		t.Fatal(got)
	}
}

func TestMemoryInstructions(t *testing.T) {
	for f3, want := range []uint64{0xffffffffffffff80, 0xffffffffffff8080, 0xffffffff80808080, 0x8080808080808080, 0x80, 0x8080, 0x80808080} {
		code := codeOf(ri(3, 5, uint32(f3), 10, 8), st(3, 12, 5, 0), ri(0x13, 10, 0, 0, 1), 0x73)
		got := Execute(code, rawFrame(SelectorHash, 0x8080808080808080), 1000000)
		if !got.Success || binary.LittleEndian.Uint64(got.Output[:]) != want {
			t.Fatalf("load %d: %+v", f3, got)
		}
	}
	for f3 := uint32(0); f3 < 4; f3++ {
		code := codeOf(ri(3, 5, 3, 10, 8), st(f3, 12, 5, 8), ri(0x13, 10, 0, 0, 1), 0x73)
		got := Execute(code, rawFrame(SelectorHash, 0x0123456789abcdef), 1000000)
		want := uint64(0x0123456789abcdef) & (^uint64(0) >> (64 - (8 << f3)))
		if !got.Success || binary.LittleEndian.Uint64(got.Output[8:]) != want || binary.LittleEndian.Uint64(got.Output[:]) != 0 || binary.LittleEndian.Uint64(got.Output[16:]) != 0 {
			t.Fatalf("store %d: %+v", f3, got)
		}
	}
	// Code padding and input padding remain readable and zero-filled.
	for _, addr := range []uint64{CodeLimitAddr - 8, InputLimitAddr - 8, DataBaseAddr, MemLimitAddr - 8} {
		code := codeOf(ri(3, 5, 3, 10, 8), ri(3, 7, 3, 5, 0), st(3, 12, 7, 0), ri(0x13, 10, 0, 0, 1), 0x73)
		got := Execute(code, rawFrame(SelectorHash, addr), 1000000)
		if !got.Success || got.Output != [32]byte{} {
			t.Fatalf("read %x: %+v", addr, got)
		}
	}
	// Negative offsets and the last stack slot are legal.
	code := codeOf(ri(0x13, 5, 0, 0, 42), st(3, 2, 5, -8), ri(3, 7, 3, 2, -8), st(3, 12, 7, 0), ri(0x13, 10, 0, 0, 1), 0x73)
	got := Execute(code, rawFrame(SelectorHash), 1000000)
	if !got.Success || got.Output[0] != 42 {
		t.Fatal(got)
	}
}

func TestMemoryTraps(t *testing.T) {
	for _, write := range []bool{false, true} {
		for _, addr := range []uint64{0, 8, CodeBaseAddr - 8, MemLimitAddr, MemLimitAddr + 8, ^uint64(7)} {
			testMemoryTrap(t, write, 3, addr, ErrMemoryFault)
		}
		for f3 := uint32(1); f3 <= 3; f3++ {
			for _, addr := range []uint64{DataBaseAddr + 1, CodeBaseAddr - 1, CodeLimitAddr - 1, InputLimitAddr - 1, MemLimitAddr - 1, ^uint64(0)} {
				testMemoryTrap(t, write, f3, addr, ErrUnalignedAccess)
			}
		}
	}
	for _, addr := range []uint64{CodeBaseAddr, CodeLimitAddr - 8, InputBaseAddr, InputLimitAddr - 8} {
		testMemoryTrap(t, true, 3, addr, ErrMemoryFault)
	}
	// Loads targeting x0 still fault.
	code := codeOf(ri(3, 0, 3, 0, 0))
	if got := Execute(code, nil, 1000000); got.Trap != ErrMemoryFault || got.Steps != 1 {
		t.Fatal(got)
	}
}
func testMemoryTrap(t *testing.T, write bool, f3 uint32, addr uint64, want error) {
	t.Helper()
	w := ri(3, 7, f3, 5, 0)
	if write {
		w = st(f3, 5, 6, 0)
	}
	code := codeOf(ri(3, 5, 3, 10, 8), w, 0x73)
	frame := rawFrame(SelectorVerify, addr)
	got := Execute(code, frame, 1000000)
	if got.Trap != want || got.GasUsed != SetupGas(len(code), len(frame))+4 || got.Steps != 2 {
		t.Fatalf("memory write=%v f3=%d addr=%x: %+v want=%v", write, f3, addr, got, want)
	}
}

func TestFetchTraps(t *testing.T) {
	for _, addr := range []uint64{0, CodeBaseAddr - 4, CodeBaseAddr + 8, CodeLimitAddr - 4, InputBaseAddr, DataBaseAddr, MemLimitAddr - 4, MemLimitAddr, ^uint64(3), CodeBaseAddr + 2} {
		code := codeOf(ri(3, 5, 3, 10, 8), ri(0x67, 0, 0, 5, 0))
		frame := rawFrame(SelectorVerify, addr)
		want := ErrMemoryFault
		if addr&3 != 0 {
			want = ErrUnalignedAccess
		}
		got := Execute(code, frame, 1000000)
		if got.Trap != want || got.Steps != 2 || got.GasUsed != SetupGas(len(code), len(frame))+3 {
			t.Fatalf("fetch %x: %+v", addr, got)
		}
	}
	for _, w := range []uint32{jal(0, 2), br(0, 0, 0, 2)} {
		code := codeOf(w)
		got := Execute(code, nil, 1000000)
		if got.Trap != ErrUnalignedAccess || got.Steps != 1 || got.GasUsed != SetupGas(4, 0)+1 {
			t.Fatal(got)
		}
	}
	code := codeOf(ri(0x13, 0, 0, 0, 0))
	got := Execute(code, nil, SetupGas(4, 0)+1)
	if got.Trap != ErrMemoryFault || got.Steps != 1 || got.GasUsed != SetupGas(4, 0)+1 {
		t.Fatal(got)
	}
}

func TestIllegalInstructions(t *testing.T) {
	words := []uint32{0, 1, 0x00100073, 0x10500073, 0x30200073, 0x00001073, 0x00002073, 0x00003073, 0x00005073, 0x00006073, 0x00007073, 0x0000002f, 0x00000053, 0x00000007, 0x00000027, 0x00000043, 0x0000100f,
		ri(0x67, 7, 1, 5, 0), br(2, 0, 0, 4), br(3, 0, 0, 4), ri(3, 7, 7, 5, 0), st(4, 5, 6, 0),
		ri(0x13, 7, 1, 5, 0x40), ri(0x13, 7, 5, 5, 0x80), ri(0x1b, 7, 1, 5, 32), ri(0x1b, 7, 5, 5, 32), ri(0x1b, 7, 2, 5, 0),
		rr(0x33, 7, 0, 5, 6, 2), rr(0x33, 7, 1, 5, 6, 32), rr(0x3b, 7, 2, 5, 6, 0), rr(0x3b, 7, 1, 5, 6, 1), rr(0x3b, 7, 2, 5, 6, 1), rr(0x3b, 7, 3, 5, 6, 1),
	}
	for _, w := range words {
		got := Execute(codeOf(w), nil, 1000000)
		if got.Trap != ErrIllegalInstruction || !errors.Is(got.Trap, ErrTrap) || got.Steps != 1 {
			t.Fatalf("%08x: %+v", w, got)
		}
	}
	// FENCE (0x0f) and non-NOP RISC-V HINT encodings (rd == 0 on ALU/LUI/AUIPC)
	// must trap with ErrIllegalInstruction per IIP-67 §3.2(2).
	for _, w := range []uint32{
		0xf, 0xffff8f8f,
		ri(0x13, 0, 0, 0, 1),     // ADDI x0, x0, 1 (HINT)
		ri(0x13, 0, 1, 5, 1),     // SLLI x0, x5, 1 (HINT)
		ri(0x1b, 0, 0, 5, 1),     // ADDIW x0, x5, 1 (HINT)
		rr(0x33, 0, 0, 5, 6, 0),  // ADD x0, x5, x6 (HINT)
		rr(0x3b, 0, 0, 5, 6, 0),  // ADDW x0, x5, x6 (HINT)
		0x00001037,               // LUI x0, 1 (HINT)
		0x00001017,               // AUIPC x0, 1 (HINT)
	} {
		code := codeOf(w, ri(0x13, 10, 0, 0, 1), 0x73)
		if got := Execute(code, nil, 1000000); got.Trap != ErrIllegalInstruction || got.Success {
			t.Fatalf("%08x: %+v", w, got)
		}
	}
	code := codeOf(ri(0x13, 17, 0, 0, 1), 0x73)
	if got := Execute(code, nil, 1000000); got.Trap != ErrTrap || got.Steps != 2 {
		t.Fatal(got)
	}
	// Embedded data is not eagerly rejected.
	code = codeOf(ri(0x13, 10, 0, 0, 1), 0x73, 0xffffffff)
	if got := Execute(code, nil, 1000000); !got.Success {
		t.Fatal(got)
	}
}

func TestInputFrames(t *testing.T) {
	for _, selector := range []uint64{SelectorVerify, SelectorHash} {
		pk, in, aux := []byte{1, 2}, []byte{3, 4, 5}, []byte{6}
		f, err := EncodeInputFrame(selector, pk, in, aux)
		if err != nil {
			t.Fatal(err)
		}
		want := append(rawFrame(selector, 2, 3, 1), 1, 2, 3, 4, 5, 6)
		if !bytes.Equal(f, want) {
			t.Fatalf("frame %x want %x", f, want)
		}
		s, pn, inn, an, p, i, a, err := DecodeInputFrame(f)
		if err != nil || s != selector || pn != 2 || inn != 3 || an != 1 || !bytes.Equal(p, pk) || !bytes.Equal(i, in) || !bytes.Equal(a, aux) {
			t.Fatalf("decode %d %d %d %d %x %x %x %v", s, pn, inn, an, p, i, a, err)
		}
		p[0] = 9
		if f[32] != 9 {
			t.Fatal("decoder must return views")
		}
		if pk[0] != 1 {
			t.Fatal("encoder aliased caller input")
		}
	}
	for _, n := range []int{0, MaxSandboxInputBytes - 32} {
		f, err := EncodeInputFrame(SelectorVerify, make([]byte, n), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, _, _, _, err = DecodeInputFrame(f); err != nil {
			t.Fatal(err)
		}
	}
	for _, parts := range [][3]int{{MaxSandboxInputBytes - 31, 0, 0}, {0, MaxSandboxInputBytes, 0}, {0, 0, MaxSandboxInputBytes}, {4000, 4000, 4257}} {
		if _, err := EncodeInputFrame(SelectorVerify, make([]byte, parts[0]), make([]byte, parts[1]), make([]byte, parts[2])); err != ErrInvalidInput {
			t.Fatal(parts, err)
		}
	}
	for _, selector := range []uint64{0, 3, ^uint64(0)} {
		if _, err := EncodeInputFrame(selector, nil, nil, nil); err != ErrInvalidInput {
			t.Fatal(err)
		}
	}
	bad := [][]byte{nil, make([]byte, 31), make([]byte, MaxSandboxInputBytes+1), rawFrame(0, 0, 0, 0), rawFrame(3, 0, 0, 0), rawFrame(1, 1, 0, 0), rawFrame(1, ^uint64(0), 1, 0), rawFrame(1, 0, ^uint64(0), 0), rawFrame(1, 0, 0, ^uint64(0)), append(rawFrame(1, 0, 0, 0), 0)}
	for _, f := range bad {
		if _, _, _, _, _, _, _, err := DecodeInputFrame(f); err != ErrInvalidInput {
			t.Fatalf("accepted %x", f)
		}
	}
}

func TestValidation(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 5, MaxModuleBytes + 4} {
		code := make([]byte, n)
		if err := ValidateCode(code); err != ErrInvalidCode {
			t.Fatal(n, err)
		}
		if got := Execute(code, nil, 1000000); got.Trap != ErrInvalidCode || got.GasUsed != 0 || got.Steps != 0 {
			t.Fatal(got)
		}
	}
	for _, n := range []int{4, MaxModuleBytes} {
		if err := ValidateCode(make([]byte, n)); err != nil {
			t.Fatal(err)
		}
	}
	code := codeOf(ri(0x13, 10, 0, 0, 1), 0x73)
	if got := Execute(code, make([]byte, MaxSandboxInputBytes+1), 1000000); got.Trap != ErrInvalidInput || got.GasUsed != 0 {
		t.Fatal(got)
	}
	if got := Execute(code, make([]byte, MaxSandboxInputBytes), 1000000); !got.Success {
		t.Fatal(got)
	}
}

func TestExit(t *testing.T) {
	for _, frame := range [][]byte{nil, make([]byte, 7), rawFrame(SelectorVerify), rawFrame(SelectorHash)} {
		for _, exit := range []int32{0, 1, 2, -1} {
			code := codeOf(ri(0x13, 5, 0, 0, 123), st(0, 12, 5, 0), ri(0x13, 10, 0, 0, exit), 0x73)
			got := Execute(code, frame, 1000000)
			if exit != 0 && exit != 1 {
				if got.Trap != ErrInvalidExitCode || got.Success || got.Valid {
					t.Fatal(got)
				}
				continue
			}
			// IIP-67 §3.2(3): Valid is strictly determined by a0 == 1 regardless of
			// frame[0..8], and Output is copied from DataBaseAddr iff Valid is true.
			// Never override Valid=true when frame[0..8] == SelectorHash.
			wantValid := exit == 1
			if !got.Success || got.Valid != wantValid || got.Trap != nil {
				t.Fatal(got)
			}
			want := [32]byte{}
			if wantValid {
				want[0] = 123
			}
			if got.Output != want {
				t.Fatal(got)
			}
		}
	}
}

func TestGas(t *testing.T) {
	for _, tt := range []struct {
		c, f int
		want uint64
	}{{0, 0, 133572}, {1, 0, 133573}, {16, 16, 133573}, {32, 1, 133574}, {MaxModuleBytes, MaxSandboxInputBytes, 138052}} {
		if got := SetupGas(tt.c, tt.f); got != tt.want {
			t.Fatalf("setup(%d,%d)=%d want %d", tt.c, tt.f, got, tt.want)
		}
	}
	if SetupGas(-1, 0) != ^uint64(0) || SetupGas(0, -1) != ^uint64(0) {
		t.Fatal("negative lengths")
	}
	code := codeOf(ri(0x13, 10, 0, 0, 1), 0x73)
	setup := SetupGas(len(code), 0)
	for _, limit := range []uint64{0, setup - 1, setup, setup + 1, setup + 2, ^uint64(0)} {
		got := Execute(code, nil, limit)
		if limit < setup+2 {
			steps := uint64(0)
			if limit > setup {
				steps = limit - setup
			}
			if got.Trap != ErrOutOfGas || got.GasUsed != limit || got.Steps != steps {
				t.Fatal(limit, got)
			}
		} else if !got.Success || got.GasUsed != setup+2 || got.Steps != 2 {
			t.Fatal(limit, got)
		}
	}
	// Every expensive opcode must precharge its full cost, including faulting accesses.
	words := []struct {
		w   uint32
		gas uint64
	}{{ri(3, 0, 3, 12, 0), 2}, {st(3, 12, 0, 0), 2}, {ri(3, 0, 3, 0, 0), 2}, {st(3, 0, 0, 0), 2}, {0xffffffff, 1}}
	for _, op := range []uint32{0x33, 0x3b} {
		for f3 := uint32(0); f3 < 8; f3++ {
			if op == 0x3b && f3 > 0 && f3 < 4 {
				continue
			}
			gas := uint64(1)
			if f3 >= 4 {
				gas = 8
			}
			words = append(words, struct {
				w   uint32
				gas uint64
			}{rr(op, 7, f3, 0, 0, 1), gas})
		}
	}
	for _, tt := range words {
		code = codeOf(tt.w)
		setup = SetupGas(4, 0)
		got := Execute(code, nil, setup+tt.gas-1)
		if got.Trap != ErrOutOfGas || got.Steps != 0 || got.GasUsed != setup+tt.gas-1 {
			t.Fatalf("precharge %08x: %+v", tt.w, got)
		}
		got = Execute(code, nil, setup+tt.gas)
		if got.Trap == ErrOutOfGas || got.Steps != 1 || got.GasUsed != setup+tt.gas {
			t.Fatalf("cost %08x: %+v", tt.w, got)
		}
	}
	// A loop exhausts even a large budget with an exact count.
	code = codeOf(jal(0, 0))
	setup = SetupGas(4, 0)
	got := Execute(code, nil, setup+10000)
	if got.Trap != ErrOutOfGas || got.Steps != 10000 || got.GasUsed != setup+10000 {
		t.Fatal(got)
	}
}

func TestSetupBeforeMemory(t *testing.T) {
	// An empty pool with a failing allocator proves no memory acquisition occurs.
	memoryPool = sync.Pool{New: func() any { t.Fatal("memory acquired before setup precharge"); return nil }}
	defer func() { memoryPool = sync.Pool{New: func() any { b := make([]byte, MaxSandboxMemBytes); return &b }} }()
	got := Execute(codeOf(0x73), nil, SetupGas(4, 0)-1)
	if got.Trap != ErrOutOfGas {
		t.Fatal(got)
	}
}

func TestNoLeakage(t *testing.T) {
	// Force reuse of a poisoned buffer and inspect it immediately after execution.
	// Holding the buffer also makes the test independent of sync.Pool eviction.
	buf := bytes.Repeat([]byte{0xa5}, MaxSandboxMemBytes)
	memoryPool = sync.Pool{New: func() any { return &buf }}
	defer func() { memoryPool = sync.Pool{New: func() any { b := make([]byte, MaxSandboxMemBytes); return &b }} }()
	code := codeOf(ri(0x13, 10, 0, 0, 1), 0x73)
	frame := rawFrame(SelectorHash)
	got := Execute(code, frame, 1000000)
	if !got.Success || got.Output != [32]byte{} {
		t.Fatal(got)
	}
	for i, b := range buf {
		want := byte(0)
		if i >= CodeBaseAddr && i < CodeBaseAddr+len(code) {
			want = code[i-CodeBaseAddr]
		}
		if i >= InputBaseAddr && i < InputBaseAddr+len(frame) {
			want = frame[i-InputBaseAddr]
		}
		if b != want {
			t.Fatalf("uncleared memory at %x: %x", i, b)
		}
	}
	writer := codeOf(ri(0x13, 5, 0, 0, -1), st(3, 12, 5, 0), st(3, 2, 5, -8), ri(0x13, 10, 0, 0, 1), 0x73)
	if result := Execute(writer, frame, 1000000); !result.Success || result.Output[0] != 255 {
		t.Fatal(result)
	}
	reader := codeOf(ri(3, 5, 3, 2, -8), st(3, 12, 5, 8), ri(0x13, 10, 0, 0, 1), 0x73)
	if result := Execute(reader, frame, 1000000); !result.Success || result.Output != [32]byte{} {
		t.Fatal(result)
	}
}

func TestConcurrentExecution(t *testing.T) {
	code := codeOf(ri(3, 5, 3, 10, 8), st(3, 12, 5, 0), ri(0x13, 10, 0, 0, 1), 0x73)
	var wg sync.WaitGroup
	for i := uint64(0); i < 8; i++ {
		wg.Add(1)
		go func(value uint64) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				r := Execute(code, rawFrame(SelectorHash, value), 1000000)
				if !r.Success || binary.LittleEndian.Uint64(r.Output[:]) != value {
					t.Errorf("concurrent: %+v", r)
				}
			}
		}(i)
	}
	wg.Wait()
}

func BenchmarkExecuteLoop(b *testing.B) {
	// Two guest instructions per iteration; include setup and decoding in timing.
	code := codeOf(ri(3, 5, 3, 10, 8), ri(0x13, 5, 0, 5, -1), br(1, 5, 0, -4), ri(0x13, 10, 0, 0, 1), 0x73)
	frame := rawFrame(SelectorVerify, 100000)
	const steps = 200003
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := Execute(code, frame, 1000000)
		if !r.Success || r.Steps != steps {
			b.Fatal(r)
		}
	}
	b.ReportMetric(float64(b.N)*steps/b.Elapsed().Seconds()/1e6, "MIPS")
}
