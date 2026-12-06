// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// NewRandomSLHDSAKey generates a fresh random SLH-DSA-SHA2-192s private key.
func NewRandomSLHDSAKey() (*signer.PrivateKey, error) {
	seeds := make([]byte, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	if _, err := io.ReadFull(rand.Reader, seeds); err != nil {
		return nil, err
	}
	return signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seeds)
}

// NewDeterministicSLHDSAKey derives an SLH-DSA-SHA2-192s key from label bytes.
func NewDeterministicSLHDSAKey(label string) (*signer.PrivateKey, error) {
	sz := signer.SeedSize(pqcrypto.AlgSLHDSA192s)
	seeds := make([]byte, 0, sz)
	ctr := byte(0)
	for len(seeds) < sz {
		h := sha256.Sum256(append([]byte(label), ctr))
		seeds = append(seeds, h[:]...)
		ctr++
	}
	return signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seeds[:sz])
}

// NewXMSSPubKey generates a real XMSS-SHA2_16_192 public key (52 bytes) via parallel tree build.
func NewXMSSPubKey() ([52]byte, *xmss.RAMTreeSigner, error) {
	var pk [52]byte
	tree, err := xmss.GenerateRandomTreeParallel(16, 0)
	if err != nil {
		return pk, nil, err
	}
	copy(pk[:], tree.PublicKeyBytes())
	return pk, tree, nil
}

// WOTSKeygen generates a WOTS+SHA256 keypair matching pkg/rv64im/testdata/wots_sha256.bin.
func WOTSKeygen(masterSeed [32]byte) (sk [67][32]byte, pk [32]byte) {
	pkHasher := sha256.New()
	pkHasher.Write([]byte("IoTeX-WOTS-PK-v1"))
	for i := 0; i < 67; i++ {
		h := sha256.New()
		h.Write([]byte{'W', 'O', 'T', 'S', '-', 'S', 'K', byte(i)})
		h.Write(masterSeed[:])
		copy(sk[i][:], h.Sum(nil))
		tip := wotsChain(sk[i], uint8(i), 0, 15)
		pkHasher.Write(tip[:])
	}
	copy(pk[:], pkHasher.Sum(nil))
	return sk, pk
}

// WOTSSign signs digest using a WOTS+SHA256 secret key.
func WOTSSign(sk [67][32]byte, digest [32]byte) []byte {
	digits := wotsDigits(digest)
	sig := make([]byte, 67*32)
	for i := 0; i < 67; i++ {
		val := wotsChain(sk[i], uint8(i), 0, digits[i])
		copy(sig[i*32:(i+1)*32], val[:])
	}
	return sig
}

func wotsChain(seed [32]byte, chainIdx, startStep, endStep uint8) [32]byte {
	cur := seed
	for step := startStep; step < endStep; step++ {
		h := sha256.New()
		h.Write([]byte{'W', 'O', 'T', 'S', chainIdx, step})
		h.Write(cur[:])
		copy(cur[:], h.Sum(nil))
	}
	return cur
}

func wotsDigits(digest [32]byte) [67]uint8 {
	var d [67]uint8
	var csum uint32
	for i := 0; i < 32; i++ {
		hi := (digest[i] >> 4) & 0x0f
		lo := digest[i] & 0x0f
		d[2*i] = hi
		d[2*i+1] = lo
		csum += uint32(15-hi) + uint32(15-lo)
	}
	d[64] = uint8((csum >> 8) & 0x0f)
	d[65] = uint8((csum >> 4) & 0x0f)
	d[66] = uint8(csum & 0x0f)
	return d
}

const toyQ = 257

func toyExpandA(seedA []byte) [16][32]int {
	var A [16][32]int
	for i := 0; i < 16; i++ {
		h0 := sha256.New()
		h0.Write([]byte("TOY-A"))
		h0.Write(seedA)
		h0.Write([]byte{byte(i), 0})
		r0 := h0.Sum(nil)

		h1 := sha256.New()
		h1.Write([]byte("TOY-A"))
		h1.Write(seedA)
		h1.Write([]byte{byte(i), 1})
		r1 := h1.Sum(nil)

		for j := 0; j < 16; j++ {
			A[i][j] = int(binary.LittleEndian.Uint16(r0[2*j:2*j+2])) % toyQ
			A[i][16+j] = int(binary.LittleEndian.Uint16(r1[2*j:2*j+2])) % toyQ
		}
	}
	return A
}

func modQ(x int) int {
	r := x % toyQ
	if r < 0 {
		r += toyQ
	}
	return r
}

func invModQ(a int) int {
	a = modQ(a)
	res, base, exp := 1, a, toyQ-2
	for exp > 0 {
		if exp&1 == 1 {
			res = (res * base) % toyQ
		}
		base = (base * base) % toyQ
		exp >>= 1
	}
	return res
}

// ToyKeygenAndSign produces a keypair and signature for pkg/rv64im/testdata/toy_lattice.bin.
func ToyKeygenAndSign(seed []byte, digest [32]byte) (pk []byte, sig []byte) {
	seedDigest := sha256.Sum256(seed)
	seedA := seedDigest[:16]
	A := toyExpandA(seedA)

	var s [32]int
	for j := 0; j < 32; j++ {
		s[j] = int(seedDigest[16+(j%16)]%3) - 1
	}
	var t [16]int
	pk = make([]byte, 48)
	copy(pk[:16], seedA)
	for i := 0; i < 16; i++ {
		acc := 0
		for j := 0; j < 32; j++ {
			acc += A[i][j] * s[j]
		}
		t[i] = modQ(acc)
		binary.LittleEndian.PutUint16(pk[16+2*i:], uint16(t[i]))
	}

	var y [32]int
	ySeed := sha256.Sum256(append(append([]byte(nil), seed...), digest[:]...))
	for j := 0; j < 32; j++ {
		y[j] = int(ySeed[j]%81) - 40
	}
	var wBytes [32]byte
	for i := 0; i < 16; i++ {
		acc := 0
		for j := 0; j < 32; j++ {
			acc += A[i][j] * y[j]
		}
		binary.LittleEndian.PutUint16(wBytes[2*i:], uint16(modQ(acc)))
	}

	ch := sha256.New()
	ch.Write([]byte("IoTeX-ToyLattice-v1"))
	ch.Write(pk)
	ch.Write(digest[:])
	ch.Write(wBytes[:])
	c := int(ch.Sum(nil)[0]%15) + 1

	sig = make([]byte, 96)
	copy(sig[:32], wBytes[:])
	for j := 0; j < 32; j++ {
		zj := int16(y[j] + c*s[j])
		binary.LittleEndian.PutUint16(sig[32+2*j:], uint16(zj))
	}
	return pk, sig
}

// ForgeToyLattice computes a valid forged signature for toy_lattice.bin without the secret key.
func ForgeToyLattice(pk []byte, digest [32]byte) []byte {
	A := toyExpandA(pk[:16])
	var t [16]int
	for i := 0; i < 16; i++ {
		t[i] = int(binary.LittleEndian.Uint16(pk[16+2*i:]))
	}
	for attempt := 0; attempt < 8192; attempt++ {
		var wBytes [32]byte
		var w [16]int
		for i := 0; i < 16; i++ {
			b := make([]byte, 4)
			binary.BigEndian.PutUint32(b, uint32(attempt*16+i))
			sample := sha256.Sum256(append(append([]byte(nil), digest[:]...), b...))
			w[i] = int(binary.LittleEndian.Uint16(sample[:2])) % toyQ
			binary.LittleEndian.PutUint16(wBytes[2*i:], uint16(w[i]))
		}
		ch := sha256.New()
		ch.Write([]byte("IoTeX-ToyLattice-v1"))
		ch.Write(pk)
		ch.Write(digest[:])
		ch.Write(wBytes[:])
		c := int(ch.Sum(nil)[0]%15) + 1

		var mat [16][17]int
		for i := 0; i < 16; i++ {
			for j := 0; j < 16; j++ {
				mat[i][j] = A[i][j]
			}
			mat[i][16] = modQ(w[i] + c*t[i])
		}
		rank := 0
		for col := 0; col < 16 && rank < 16; col++ {
			piv := -1
			for r := rank; r < 16; r++ {
				if mat[r][col] != 0 {
					piv = r
					break
				}
			}
			if piv == -1 {
				continue
			}
			mat[rank], mat[piv] = mat[piv], mat[rank]
			inv := invModQ(mat[rank][col])
			for j := col; j <= 16; j++ {
				mat[rank][j] = (mat[rank][j] * inv) % toyQ
			}
			for r := 0; r < 16; r++ {
				if r == rank || mat[r][col] == 0 {
					continue
				}
				f := mat[r][col]
				for j := col; j <= 16; j++ {
					mat[r][j] = modQ(mat[r][j] - f*mat[rank][j])
				}
			}
			rank++
		}
		if rank < 16 {
			continue
		}
		ok := true
		var z [32]int16
		for i := 0; i < 16; i++ {
			v := mat[i][16]
			if v > toyQ/2 {
				v -= toyQ
			}
			if v < -96 || v > 96 {
				ok = false
				break
			}
			z[i] = int16(v)
		}
		if !ok {
			continue
		}
		sig := make([]byte, 96)
		copy(sig[:32], wBytes[:])
		for j := 0; j < 32; j++ {
			binary.LittleEndian.PutUint16(sig[32+2*j:], uint16(z[j]))
		}
		return sig
	}
	return nil
}

// AdversarialRV64IMCase describes a malicious or edge-case RV64IM bytecode test.
type AdversarialRV64IMCase struct {
	Name        string
	Code        []byte
	Frame       []byte
	GasLimit    uint64
	WantSuccess bool
	WantTrap    error
}

func rvRI(op, rd, f3, rs1 uint32, imm int32) uint32 {
	return uint32(imm)&4095<<20 | rs1<<15 | f3<<12 | rd<<7 | op
}

func rvRR(op, rd, f3, rs1, rs2, f7 uint32) uint32 {
	return f7<<25 | rs2<<20 | rs1<<15 | f3<<12 | rd<<7 | op
}

func rvST(f3, rs1, rs2 uint32, imm int32) uint32 {
	u := uint32(imm) & 4095
	return u>>5<<25 | rs2<<20 | rs1<<15 | f3<<12 | (u&31)<<7 | 0x23
}

func rvJAL(rd uint32, imm int32) uint32 {
	u := uint32(imm)
	return (u>>20&1)<<31 | (u>>1&1023)<<21 | (u>>11&1)<<20 | (u>>12&255)<<12 | rd<<7 | 0x6f
}

func rvCodeOf(words ...uint32) []byte {
	code := make([]byte, 4*len(words))
	for i, w := range words {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	return code
}

func rvRawFrame(selector uint64, values ...uint64) []byte {
	f := make([]byte, 8+8*len(values))
	binary.LittleEndian.PutUint64(f, selector)
	for i, v := range values {
		binary.LittleEndian.PutUint64(f[8+8*i:], v)
	}
	return f
}

// BuildAdversarialRV64IMCases constructs adversarial RV64IM programs to stress 0x67000C.
func BuildAdversarialRV64IMCases() []AdversarialRV64IMCase {
	// 1. Infinite loop hitting gas cap (jal x0, 0).
	infLoop := rvCodeOf(rvJAL(0, 0))

	// 2. Out-of-bounds read at address 0x0 and >= MemLimitAddr (0x400000).
	oobReadZero := rvCodeOf(rvRI(3, 7, 3, 0, 0), 0x73)
	oobReadHigh := rvCodeOf(rvRI(3, 5, 3, 10, 8), rvRI(3, 7, 3, 5, 0), 0x73)

	// 3. Out-of-bounds write at address 0x0 and >= MemLimitAddr.
	oobWriteZero := rvCodeOf(rvST(3, 0, 0, 0), 0x73)
	oobWriteHigh := rvCodeOf(rvRI(3, 5, 3, 10, 8), rvST(3, 5, 6, 0), 0x73)

	// 4. W^X code-write attempt targeting CodeBaseAddr (0x1000) and InputBaseAddr (0x21000).
	wxCodeWrite := rvCodeOf(rvRI(3, 5, 3, 10, 8), rvST(3, 5, 6, 0), 0x73)

	// 5. Misaligned jump (jal x0, 2 and jalr to CodeBaseAddr+2).
	misalignedJal := rvCodeOf(rvJAL(0, 2))
	misalignedJalr := rvCodeOf(rvRI(3, 5, 3, 10, 8), rvRI(0x67, 0, 0, 5, 0))

	// 6. Division-by-zero & INT64_MIN / -1 (RISC-V spec: must NOT panic, must return deterministic values).
	// Reads a,b from frame[8], frame[16], executes DIV/REM/DIVW/REMW, stores result, exits cleanly.
	divZero := rvCodeOf(
		rvRI(3, 5, 3, 10, 8),
		rvRI(3, 6, 3, 10, 16),
		rvRR(0x33, 7, 4, 5, 6, 1), // div x7, x5, x6
		rvST(3, 12, 7, 0),
		rvRI(0x13, 10, 0, 0, 1),
		0x73,
	)
	remOverflow := rvCodeOf(
		rvRI(3, 5, 3, 10, 8),
		rvRI(3, 6, 3, 10, 16),
		rvRR(0x33, 7, 6, 5, 6, 1), // rem x7, x5, x6
		rvST(3, 12, 7, 0),
		rvRI(0x13, 10, 0, 0, 1),
		0x73,
	)

	return []AdversarialRV64IMCase{
		{
			Name:        "infinite-loop-oog",
			Code:        infLoop,
			Frame:       rvRawFrame(rv64im.SelectorHash),
			GasLimit:    200_000,
			WantSuccess: false,
			WantTrap:    rv64im.ErrOutOfGas,
		},
		{
			Name:        "oob-read-zero",
			Code:        oobReadZero,
			Frame:       rvRawFrame(rv64im.SelectorVerify),
			GasLimit:    500_000,
			WantSuccess: false,
			WantTrap:    rv64im.ErrMemoryFault,
		},
		{
			Name:        "oob-read-high",
			Code:        oobReadHigh,
			Frame:       rvRawFrame(rv64im.SelectorVerify, rv64im.MemLimitAddr),
			GasLimit:    500_000,
			WantSuccess: false,
			WantTrap:    rv64im.ErrMemoryFault,
		},
		{
			Name:        "oob-write-zero",
			Code:        oobWriteZero,
			Frame:       rvRawFrame(rv64im.SelectorVerify),
			GasLimit:    500_000,
			WantSuccess: false,
			WantTrap:    rv64im.ErrMemoryFault,
		},
		{
			Name:        "oob-write-high",
			Code:        oobWriteHigh,
			Frame:       rvRawFrame(rv64im.SelectorVerify, rv64im.MemLimitAddr+8),
			GasLimit:    500_000,
			WantSuccess: false,
			WantTrap:    rv64im.ErrMemoryFault,
		},
		{
			Name:        "wx-code-write",
			Code:        wxCodeWrite,
			Frame:       rvRawFrame(rv64im.SelectorVerify, rv64im.CodeBaseAddr),
			GasLimit:    500_000,
			WantSuccess: false,
			WantTrap:    rv64im.ErrMemoryFault,
		},
		{
			Name:        "wx-input-write",
			Code:        wxCodeWrite,
			Frame:       rvRawFrame(rv64im.SelectorVerify, rv64im.InputBaseAddr),
			GasLimit:    500_000,
			WantSuccess: false,
			WantTrap:    rv64im.ErrMemoryFault,
		},
		{
			Name:        "misaligned-jal",
			Code:        misalignedJal,
			Frame:       rvRawFrame(rv64im.SelectorVerify),
			GasLimit:    500_000,
			WantSuccess: false,
			WantTrap:    rv64im.ErrUnalignedAccess,
		},
		{
			Name:        "misaligned-jalr",
			Code:        misalignedJalr,
			Frame:       rvRawFrame(rv64im.SelectorVerify, rv64im.CodeBaseAddr+2),
			GasLimit:    500_000,
			WantSuccess: false,
			WantTrap:    rv64im.ErrUnalignedAccess,
		},
		{
			Name:        "div-by-zero",
			Code:        divZero,
			Frame:       rvRawFrame(rv64im.SelectorHash, 12345, 0),
			GasLimit:    500_000,
			WantSuccess: true,
		},
		{
			Name:        "int64min-div-neg1",
			Code:        divZero,
			Frame:       rvRawFrame(rv64im.SelectorHash, 1<<63, ^uint64(0)),
			GasLimit:    500_000,
			WantSuccess: true,
		},
		{
			Name:        "int64min-rem-neg1",
			Code:        remOverflow,
			Frame:       rvRawFrame(rv64im.SelectorHash, 1<<63, ^uint64(0)),
			GasLimit:    500_000,
			WantSuccess: true,
		},
	}
}

// BuildPrecompileProxyInitCode returns EVM initcode deploying a stateless proxy
// that forwards CALL/STATICCALL/DELEGATECALL based on calldata[0]:
//
//	byte 0: mode (0=CALL, 1=STATICCALL, 2=DELEGATECALL)
//	bytes 1..20: 20-byte target address
//	bytes 21..: inner calldata
//
// It forwards the inner call and reverts if calldata < 21 bytes or the inner call fails.
func BuildPrecompileProxyInitCode() []byte {
	// Runtime bytecode:
	// [0]  calldatasize < 21 => revert
	// We keep it ultra simple using standard EVM opcodes (compatible with London/Cancun):
	// Push target = byte 1..20 via calldataload(0) shifted right by 88 bits (0x58):
	// CALLDATALOAD(0) = [b0][b1..b20][b21..b31]
	// SHR(88, CALLDATALOAD(0)) -> low 160 bits? Wait: 256 - 8 - 160 = 88!
	// Wait: bit layout of word0: [b0 (8 bits)][b1..b20 (160 bits)][b21..b31 (88 bits)].
	// So SHR(88) puts b1..b20 in bits 0..159 and b0 in bits 160..167; AND with (1<<160)-1 or address mask!
	// Even simpler: copy calldata[21:] to mem[0..], read mode=byte(0, calldataload(0)), addr = and(shr(88, calldataload(0)), 0xffffffffffffffffffffffffffffffffffffffff).
	// Let's write exact assembled bytes and verify length!
	var rt []byte

	// If CALLDATASIZE < 21: revert(0,0)
	// 00: 60 15       PUSH1 21
	// 02: 36          CALLDATASIZE
	// 03: 10          LT (calldatasize < 21)
	// 04: 60 0c       PUSH1 0x0c (jump if not lt -> ok) -> wait JUMPI jumps if cond!=0
	// Actually: CALLDATASIZE < 21 -> JUMPI revert_label
	// Let's compute offsets cleanly using labels or simple structure:
	// Step 1: copy inner calldata calldata[21 .. calldatasize] to mem[0..]
	//   PUSH1 21; CALLDATASIZE; SUB (len); DUP1; PUSH1 21; PUSH1 0; CALLDATACOPY
	//   Wait: stack for CALLDATACOPY(destOffset, offset, size): push size, push offset, push destOffset -> CALLDATACOPY
	// Let's just check:
	//   PUSH1 21 (21)
	//   CALLDATASIZE (cs, 21)
	//   SUB (cs-21 = innerLen)
	//   DUP1 (innerLen, innerLen)
	//   PUSH1 21 (21, innerLen, innerLen)
	//   PUSH0 (0, 21, innerLen, innerLen)
	//   CALLDATACOPY (innerLen)
	// Store innerLen in mem[0x40]? Or keep on stack!
	// Let's read mode = BYTE(0, CALLDATALOAD(0)):
	//   PUSH0; CALLDATALOAD; PUSH0; BYTE -> (mode, innerLen)
	// Extract target = AND(SHR(88, CALLDATALOAD(0)), 0xfff...fff):
	//   PUSH0; CALLDATALOAD; PUSH1 88; SHR; PUSH20 0xffffffffffffffffffffffffffffffffffffffff; AND
	// Wait: stack has (target, mode, innerLen)
	// If mode == 1 -> STATICCALL, mode == 2 -> DELEGATECALL, else CALL!
	// Even simpler: just emit TWO separate contracts or keep 1 tiny contract that takes (target, innerCalldata) for STATICCALL and one for CALL!
	// Actually, let's build a clean minimal contract with two selectors or direct STATICCALL(gas, target, 0, innerLen, 0, 0) + REQUIRE(success)!
	// Let's support mode byte:
	// If mode == 0: CALL(gas, target, callvalue, 0, innerLen, 0, 0) -> require success, return(0, returndatasize)
	// If mode == 1: STATICCALL(gas, target, 0, innerLen, 0, 0) -> require success, return(0, returndatasize)
	// If mode == 2: DELEGATECALL(gas, target, 0, innerLen, 0, 0) -> require success, return(0, returndatasize)
	// Wait: assembly without manual jump offset math is error-prone unless we compute offsets programmatically! Let's compute jump offsets programmatically right here in Go!
	var buf []byte
	jumps := map[string]int{}
	patches := []struct {
		pos   int
		label string
	}{}
	emit := func(b ...byte) { buf = append(buf, b...) }
	mark := func(lbl string) {
		jumps[lbl] = len(buf)
		emit(0x5b) // JUMPDEST
	}
	pushLabel := func(lbl string) {
		emit(0x61) // PUSH2
		patches = append(patches, struct {
			pos   int
			label string
		}{len(buf), lbl})
		emit(0, 0)
	}

	// Check CALLDATASIZE >= 21
	emit(0x60, 21, 0x36, 0x10) // PUSH1 21, CALLDATASIZE, LT -> 1 if CALLDATASIZE < 21
	pushLabel("revert")
	emit(0x57) // JUMPI

	// Copy calldata[21:] to mem[0..]
	emit(0x60, 21, 0x36, 0x03) // PUSH1 21, CALLDATASIZE, SUB -> innerLen
	emit(0x80)                 // DUP1 -> (innerLen, innerLen)
	emit(0x60, 21, 0x5f, 0x37) // PUSH1 21, PUSH0, CALLDATACOPY -> stack: (innerLen)

	// Push target = SHR(88, CALLDATALOAD(0)) & 0xff..ff (actually PUSH20 mask)
	emit(0x5f, 0x35, 0x60, 88, 0x1c) // PUSH0, CALLDATALOAD, PUSH1 88, SHR
	emit(0x73)                       // PUSH20
	for i := 0; i < 20; i++ {
		emit(0xff)
	}
	emit(0x16) // AND -> stack: (target, innerLen)

	// Read mode = BYTE(0, CALLDATALOAD(0))
	emit(0x5f, 0x35, 0x5f, 0x1a) // PUSH0, CALLDATALOAD, PUSH0, BYTE -> (mode, target, innerLen)

	// mode == 1 => static
	emit(0x80, 0x60, 1, 0x14) // DUP1, PUSH1 1, EQ
	pushLabel("static")
	emit(0x57)

	// mode == 2 => delegate
	emit(0x80, 0x60, 2, 0x14) // DUP1, PUSH1 2, EQ
	pushLabel("delegate")
	emit(0x57)

	// default (CALL): drop mode -> stack (target, innerLen)
	emit(0x50)       // POP mode
	emit(0x5f, 0x5f) // retSize=0, retOffset=0 -> stack: (0, 0, target, innerLen)
	emit(0x83, 0x5f) // argSize=innerLen (DUP4), argOffset=0 -> stack: (0, innerLen, 0, 0, target, innerLen)
	emit(0x34)       // value=CALLVALUE
	emit(0x85)       // addr=target (DUP6)
	emit(0x5a, 0xf1) // GAS, CALL -> stack: (success, target, innerLen)
	pushLabel("done")
	emit(0x56) // JUMP

	mark("static")
	emit(0x50)       // POP mode -> (target, innerLen)
	emit(0x5f, 0x5f) // retSize=0, retOffset=0 -> stack: (0, 0, target, innerLen)
	emit(0x83, 0x5f) // argSize=innerLen (DUP4), argOffset=0 -> stack: (0, innerLen, 0, 0, target, innerLen)
	emit(0x84)       // addr=target (DUP5)
	emit(0x5a, 0xfa) // GAS, STATICCALL -> stack: (success, target, innerLen)
	pushLabel("done")
	emit(0x56)

	mark("delegate")
	emit(0x50)       // POP mode -> (target, innerLen)
	emit(0x5f, 0x5f) // retSize=0, retOffset=0 -> stack: (0, 0, target, innerLen)
	emit(0x83, 0x5f) // argSize=innerLen (DUP4), argOffset=0 -> stack: (0, innerLen, 0, 0, target, innerLen)
	emit(0x84)       // addr=target (DUP5)
	emit(0x5a, 0xf4) // GAS, DELEGATECALL -> stack: (success, target, innerLen)

	mark("done")
	// stack: (success, target, innerLen)
	// Require success != 0
	emit(0x15) // ISZERO -> 1 if failed
	pushLabel("revert")
	emit(0x57)
	// Copy returndata to mem[0..] and RETURN
	emit(0x3d, 0x5f, 0x5f, 0x3e) // RETURNDATASIZE, PUSH0, PUSH0, RETURNDATACOPY
	emit(0x3d, 0x5f, 0xf3)       // RETURNDATASIZE, PUSH0, RETURN

	mark("revert")
	emit(0x3d, 0x5f, 0x5f, 0x3e) // copy any revert data
	emit(0x3d, 0x5f, 0xfd)       // REVERT

	for _, p := range patches {
		off, ok := jumps[p.label]
		if !ok {
			panic(fmt.Sprintf("unknown label %s", p.label))
		}
		buf[p.pos] = byte(off >> 8)
		buf[p.pos+1] = byte(off)
	}
	rt = buf

	// Initcode (13 bytes): copy runtime of len(rt) to mem[0] and return(0, len(rt)).
	init := []byte{
		0x61, byte(len(rt) >> 8), byte(len(rt)), // PUSH2 len(rt)
		0x80,       // DUP1
		0x60, 0x0d, // PUSH1 13 (offset of runtime)
		0x5f,                                    // PUSH0
		0x39,                                    // CODECOPY
		0x61, byte(len(rt) >> 8), byte(len(rt)), // PUSH2 len(rt)
		0x5f, // PUSH0
		0xf3, // RETURN
	}
	init[5] = byte(len(init))
	return append(init, rt...)
}

// PackProxyCall encodes calldata for the deployed precompile proxy contract.
func PackProxyCall(mode byte, target common.Address, inner []byte) []byte {
	out := make([]byte, 0, 21+len(inner))
	out = append(out, mode)
	out = append(out, target.Bytes()...)
	out = append(out, inner...)
	return out
}

// VerifyPrecompileProxy verifies the deployed proxy contract against the EVM
// Identity precompile (0x04) across CALL, STATICCALL, DELEGATECALL, and short-calldata revert.
func VerifyPrecompileProxy(ctx context.Context, pool *EndpointPool, callerAddr string, proxyAddr common.Address) error {
	ident := common.BytesToAddress([]byte{0x04})
	msg := []byte("hello-pqai-proxy")
	for _, mode := range []byte{0, 1, 2} {
		out, rcpt, err := pool.ReadContract(ctx, callerAddr, proxyAddr, PackProxyCall(mode, ident, msg))
		if err != nil {
			return fmt.Errorf("proxy mode %d ReadContract: %w", mode, err)
		}
		if rcpt != nil && rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			return fmt.Errorf("proxy mode %d failed status %d: %s", mode, rcpt.GetStatus(), rcpt.GetExecutionRevertMsg())
		}
		if !bytes.Equal(out, msg) {
			return fmt.Errorf("proxy mode %d output mismatch: got %x want %x", mode, out, msg)
		}
	}
	_, shortRcpt, shortErr := pool.ReadContract(ctx, callerAddr, proxyAddr, []byte{0x00, 0x01, 0x02})
	if shortErr == nil && (shortRcpt == nil || shortRcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success)) {
		return fmt.Errorf("proxy accepted short (<21 bytes) calldata without reverting")
	}
	return nil
}

// BuildTPSStorageContractInitCode builds a tiny EVM contract that increments a
// counter in slot 0 and emits a LOG1 event on every call (for TPS EVM stress).
func BuildTPSStorageContractInitCode() []byte {
	// Runtime:
	//   PUSH0 SLOAD PUSH1 1 ADD DUP1 PUSH0 SSTORE PUSH0 MSTORE PUSH1 32 PUSH0 LOG1?
	//   Even simpler:
	//   PUSH0 (0) SLOAD (val) PUSH1 1 ADD (val+1) DUP1 (val+1, val+1) PUSH0 SSTORE (val+1)
	//   PUSH0 MSTORE PUSH32 topic0 PUSH1 32 PUSH0 LOG1 STOP
	//   5f 54 60 01 01 80 5f 55 5f 52 7f <32-byte topic> 60 20 5f a1 00
	topic := sha256.Sum256([]byte("PQAI-TPS-Tick"))
	rt := []byte{0x5f, 0x54, 0x60, 0x01, 0x01, 0x80, 0x5f, 0x55, 0x5f, 0x52, 0x7f}
	rt = append(rt, topic[:]...)
	rt = append(rt, 0x60, 0x20, 0x5f, 0xa1, 0x00)
	init := []byte{
		0x60, byte(len(rt)),
		0x80,
		0x60, 0x09, // init len = 2 + 1 + 2 + 1 + 1 + 2 + 1 + 1 = 11 (0x0b)
		0x5f,
		0x39,
		0x60, byte(len(rt)),
		0x5f,
		0xf3,
	}
	init[4] = byte(len(init))
	return append(init, rt...)
}
