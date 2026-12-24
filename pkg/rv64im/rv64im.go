// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package rv64im implements a deterministic, metered RV64IM sandbox.
package rv64im

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

// Sandbox limits, memory layout and gas schedule.
const (
	MaxModuleBytes                        = 131072
	MaxSandboxMemBytes                    = 4194304
	MaxSandboxInputBytes                  = 12288
	CodeBaseAddr                          = 0x1000
	CodeLimitAddr                         = 0x21000
	InputBaseAddr                         = 0x21000
	InputLimitAddr                        = 0x24000
	DataBaseAddr                          = 0x24000
	MemLimitAddr                          = 0x400000
	InitialSP                             = 0x400000
	GasBase                               = 2500
	GasInst                               = 1
	GasMemOp                              = 2
	GasMul                                = 1
	GasDivRem                             = 8
	MaxVerifyGasMainnet                         = 5000000
	MaxVerifyGasBunkerNet                       = 25000000
	MaxSandboxGasPerBlockMainnet                = 5000000
	OrdinarySandboxGasPerBlockBunkerNet         = 100000000
	ReservedBreakSandboxGasPerBlockBunkerNet    = 50000000
	MaxSandboxGasPerBlockBunkerNet              = 150000000
	MaxModuleBytesSingleTx                      = 40960
	SelectorVerify                       uint64 = 1
	SelectorHash                         uint64 = 2
)

// Validation and execution errors. Execution faults also match ErrTrap with errors.Is.
var (
	ErrInvalidCode        = errors.New("invalid sandbox code")
	ErrInvalidInput       = errors.New("invalid sandbox input")
	ErrOutOfGas           = errors.New("sandbox out of gas")
	ErrTrap               = errors.New("sandbox trap")
	ErrIllegalInstruction = fmt.Errorf("%w: illegal instruction", ErrTrap)
	ErrMemoryFault        = fmt.Errorf("%w: memory fault", ErrTrap)
	ErrUnalignedAccess    = fmt.Errorf("%w: unaligned access", ErrTrap)
	ErrInvalidExitCode    = fmt.Errorf("%w: invalid exit code", ErrTrap)
)

// Result contains the outcome and exact metering of one invocation.
type Result struct {
	Success bool
	Valid   bool
	GasUsed uint64
	Output  [32]byte
	Steps   uint64
	Trap    error
}

// EncodeInputFrame encodes a 32-byte little-endian header followed by the payloads.
func EncodeInputFrame(selector uint64, pubKey, input, aux []byte) ([]byte, error) {
	if selector != SelectorVerify && selector != SelectorHash {
		return nil, ErrInvalidInput
	}
	remaining := MaxSandboxInputBytes - 32
	for _, p := range [][]byte{pubKey, input, aux} {
		if len(p) > remaining {
			return nil, ErrInvalidInput
		}
		remaining -= len(p)
	}
	frame := make([]byte, MaxSandboxInputBytes-remaining)
	for i, v := range []uint64{selector, uint64(len(pubKey)), uint64(len(input)), uint64(len(aux))} {
		binary.LittleEndian.PutUint64(frame[i*8:], v)
	}
	n := 32
	for _, p := range [][]byte{pubKey, input, aux} {
		n += copy(frame[n:], p)
	}
	return frame, nil
}

// DecodeInputFrame validates a frame and returns payload slices aliasing frame.
func DecodeInputFrame(frame []byte) (selector, pkLen, inLen, auxLen uint64, pubKey, input, aux []byte, err error) {
	if len(frame) < 32 || len(frame) > MaxSandboxInputBytes {
		err = ErrInvalidInput
		return
	}
	selector = binary.LittleEndian.Uint64(frame)
	pkLen = binary.LittleEndian.Uint64(frame[8:])
	inLen = binary.LittleEndian.Uint64(frame[16:])
	auxLen = binary.LittleEndian.Uint64(frame[24:])
	if selector != SelectorVerify && selector != SelectorHash {
		err = ErrInvalidInput
		return
	}
	remaining := uint64(len(frame) - 32)
	for _, n := range []uint64{pkLen, inLen, auxLen} {
		if n > remaining {
			err = ErrInvalidInput
			return
		}
		remaining -= n
	}
	if remaining != 0 {
		err = ErrInvalidInput
		return
	}
	pubKey = frame[32 : 32+pkLen]
	input = frame[32+pkLen : 32+pkLen+inLen]
	aux = frame[32+pkLen+inLen:]
	return
}

// ValidateCode checks module size and instruction alignment, not embedded rodata.
func ValidateCode(code []byte) error {
	if len(code) == 0 || len(code) > MaxModuleBytes || len(code)%4 != 0 {
		return ErrInvalidCode
	}
	return nil
}

// SetupGas returns setup cost for nonnegative byte lengths. Invalid lengths return
// the largest uint64, so callers cannot accidentally obtain a discounted setup.
func SetupGas(codeLen, frameLen int) uint64 {
	if codeLen < 0 || frameLen < 0 {
		return ^uint64(0)
	}
	n := uint64(codeLen) + uint64(frameLen)
	return GasBase + n/32 + boolUint(n%32 != 0) + MaxSandboxMemBytes/32
}

var memoryPool = sync.Pool{New: func() any { b := make([]byte, MaxSandboxMemBytes); return &b }}

// Execute runs a module with raw frame bytes. Frame parsing is optional for
// callers; execution bounds its size and uses its first word as the selector.
func Execute(code, frame []byte, gasLimit uint64) Result {
	if err := ValidateCode(code); err != nil {
		return Result{Trap: err}
	}
	if len(frame) > MaxSandboxInputBytes {
		return Result{Trap: ErrInvalidInput}
	}
	setup := SetupGas(len(code), len(frame))
	if gasLimit < setup {
		return Result{GasUsed: gasLimit, Trap: ErrOutOfGas}
	}
	buf := memoryPool.Get().(*[]byte)
	defer memoryPool.Put(buf)
	mem := *buf
	clear(mem)
	copy(mem[CodeBaseAddr:], code)
	copy(mem[InputBaseAddr:], frame)
	program := make([]instruction, len(code)/4)
	for i := range program {
		program[i] = decode(binary.LittleEndian.Uint32(code[i*4:]))
	}
	v := machine{mem: mem, pc: CodeBaseAddr, result: Result{GasUsed: setup}}
	v.reg[2] = InitialSP
	v.reg[10] = InputBaseAddr
	v.reg[11] = uint64(len(frame))
	v.reg[12] = DataBaseAddr
	for {
		if v.pc&3 != 0 {
			v.result.Trap = ErrUnalignedAccess
			return v.result
		}
		if v.pc < CodeBaseAddr || v.pc >= CodeBaseAddr+uint64(len(code)) {
			v.result.Trap = ErrMemoryFault
			return v.result
		}
		d := program[(v.pc-CodeBaseAddr)/4]
		if d.gas > gasLimit-v.result.GasUsed {
			v.result.GasUsed = gasLimit
			v.result.Trap = ErrOutOfGas
			return v.result
		}
		v.result.GasUsed += d.gas
		v.result.Steps++
		halt, err := v.step(d)
		if err != nil {
			v.result.Trap = err
			return v.result
		}
		if halt {
			if v.reg[10] > 1 {
				v.result.Trap = ErrInvalidExitCode
				return v.result
			}
			v.result.Success = true
			v.result.Valid = v.reg[10] == 1
			if v.result.Valid {
				copy(v.result.Output[:], mem[DataBaseAddr:DataBaseAddr+32])
			}
			return v.result
		}
	}
}

func boolUint(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}
func sext32(x uint64) uint64 { return uint64(int64(int32(x))) }
