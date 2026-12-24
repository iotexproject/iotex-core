// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rv64im

import "math/bits"

type machine struct {
	reg    [32]uint64
	pc     uint64
	mem    []byte
	result Result
}

func (v *machine) step(d instruction) (bool, error) {
	a, b := v.reg[d.rs1], v.reg[d.rs2]
	next := v.pc + 4
	var out uint64
	switch d.op {
	case 0x37:
		out = d.imm
	case 0x17:
		out = v.pc + d.imm
	case 0x6f:
		out = next
		next = v.pc + d.imm
	case 0x67:
		out = next
		next = (a + d.imm) &^ 1
	case 0x63:
		take := false
		switch d.f3 {
		case 0:
			take = a == b
		case 1:
			take = a != b
		case 4:
			take = int64(a) < int64(b)
		case 5:
			take = int64(a) >= int64(b)
		case 6:
			take = a < b
		case 7:
			take = a >= b
		}
		if take {
			next = v.pc + d.imm
		}
	case 0x03:
		var err error
		out, err = v.load(a+d.imm, d.f3)
		if err != nil {
			return false, err
		}
	case 0x23:
		if err := v.store(a+d.imm, b, d.f3); err != nil {
			return false, err
		}
	case 0x13:
		switch d.f3 {
		case 0:
			out = a + d.imm
		case 1:
			out = a << d.imm
		case 2:
			out = boolUint(int64(a) < int64(d.imm))
		case 3:
			out = boolUint(a < d.imm)
		case 4:
			out = a ^ d.imm
		case 5:
			if d.f7&32 != 0 {
				out = uint64(int64(a) >> d.imm)
			} else {
				out = a >> d.imm
			}
		case 6:
			out = a | d.imm
		case 7:
			out = a & d.imm
		}
	case 0x1b:
		switch d.f3 {
		case 0:
			out = a + d.imm
		case 1:
			out = a << d.imm
		case 5:
			if d.f7 == 32 {
				out = uint64(int64(int32(a)) >> d.imm)
			} else {
				out = uint64(uint32(a)) >> d.imm
			}
		}
		out = sext32(out)
	case 0x33, 0x3b:
		if d.f7 == 1 {
			out = multiplyDivide(a, b, d.f3, d.op == 0x3b)
		} else {
			shift := b & 63
			if d.op == 0x3b {
				shift = b & 31
			}
			switch d.f3 {
			case 0:
				if d.f7 == 32 {
					out = a - b
				} else {
					out = a + b
				}
			case 1:
				out = a << shift
			case 2:
				out = boolUint(int64(a) < int64(b))
			case 3:
				out = boolUint(a < b)
			case 4:
				out = a ^ b
			case 5:
				if d.op == 0x3b {
					a = sext32(a)
					if d.f7 == 0 {
						a = uint64(uint32(a))
					}
				}
				if d.f7 == 32 {
					out = uint64(int64(a) >> shift)
				} else {
					out = a >> shift
				}
			case 6:
				out = a | b
			case 7:
				out = a & b
			}
			if d.op == 0x3b {
				out = sext32(out)
			}
		}
	case 0x0f:
	case 0x73:
		if v.reg[17] != 0 {
			return false, ErrTrap
		}
		return true, nil
	default:
		return false, ErrIllegalInstruction
	}
	// Branches, stores and fences have no destination register.
	if d.op != 0x63 && d.op != 0x23 && d.op != 0x0f && d.rd != 0 {
		v.reg[d.rd] = out
	}
	v.pc = next
	return false, nil
}

func multiplyDivide(a, b uint64, f3 uint8, word bool) uint64 {
	if word {
		if f3 == 5 || f3 == 7 {
			a = uint64(uint32(a))
			b = uint64(uint32(b))
		} else {
			a = sext32(a)
			b = sext32(b)
		}
	}
	var out uint64
	switch f3 {
	case 0:
		out = a * b
	case 1, 2, 3:
		out, _ = bits.Mul64(a, b)
		if f3 <= 2 && int64(a) < 0 {
			out -= b
		}
		if f3 == 1 && int64(b) < 0 {
			out -= a
		}
	case 4:
		// Go defines signed minimum / -1 as minimum, but handle it explicitly
		// to make the architectural overflow rule independent of host division.
		if b == 0 {
			out = ^uint64(0)
		} else if a == 1<<63 && b == ^uint64(0) {
			out = a
		} else {
			out = uint64(int64(a) / int64(b))
		}
	case 5:
		if b == 0 {
			out = ^uint64(0)
		} else {
			out = a / b
		}
	case 6:
		if b == 0 {
			out = a
		} else if a == 1<<63 && b == ^uint64(0) {
			out = 0
		} else {
			out = uint64(int64(a) % int64(b))
		}
	case 7:
		if b == 0 {
			out = a
		} else {
			out = a % b
		}
	}
	if word {
		return sext32(out)
	}
	return out
}
