// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rv64im

type instruction struct {
	imm                      uint64
	gas                      uint64
	op, rd, rs1, rs2, f3, f7 uint8
}

func decode(w uint32) instruction {
	d := instruction{op: uint8(w & 127), rd: uint8(w >> 7 & 31), rs1: uint8(w >> 15 & 31), rs2: uint8(w >> 20 & 31), f3: uint8(w >> 12 & 7), f7: uint8(w >> 25), gas: GasInst}
	d.imm = uint64(int64(int32(w) >> 20))
	valid := true
	switch d.op {
	case 0x37, 0x17:
		valid = d.rd != 0
		d.imm = uint64(int64(int32(w & 0xfffff000)))
	case 0x6f:
		imm := w>>31<<20 | (w>>12&255)<<12 | (w>>20&1)<<11 | (w>>21&1023)<<1
		d.imm = uint64(int64(int32(imm<<11) >> 11))
	case 0x67:
		valid = d.f3 == 0
	case 0x63:
		imm := w>>31<<12 | (w>>7&1)<<11 | (w>>25&63)<<5 | (w>>8&15)<<1
		d.imm = uint64(int64(int32(imm<<19) >> 19))
		valid = d.f3 != 2 && d.f3 != 3
	case 0x03:
		d.gas = GasMemOp
		valid = d.f3 != 7
	case 0x23:
		d.gas = GasMemOp
		valid = d.f3 <= 3
		d.imm = uint64(int64(int32((w>>25<<5|w>>7&31)<<20) >> 20))
	case 0x13:
		valid = d.rd != 0 || w == 0x00000013
		if d.f3 == 1 {
			valid = valid && w>>26 == 0
			d.imm = uint64(w >> 20 & 63)
		}
		if d.f3 == 5 {
			valid = valid && (w>>26 == 0 || w>>26 == 16)
			d.imm = uint64(w >> 20 & 63)
		}
	case 0x1b:
		valid = d.rd != 0
		switch d.f3 {
		case 0:
		case 1:
			valid = valid && d.f7 == 0
			d.imm = uint64(d.rs2)
		case 5:
			valid = valid && (d.f7 == 0 || d.f7 == 32)
			d.imm = uint64(d.rs2)
		default:
			valid = false
		}
	case 0x33, 0x3b:
		valid = d.rd != 0
		if d.f7 == 1 {
			if d.f3 >= 4 {
				d.gas = GasDivRem
			} else {
				d.gas = GasMul
			}
			valid = valid && (d.op == 0x33 || d.f3 == 0 || d.f3 >= 4)
		} else {
			valid = valid && (d.f7 == 0 || (d.f7 == 32 && (d.f3 == 0 || d.f3 == 5)))
			if d.op == 0x3b {
				valid = valid && (d.f3 == 0 || d.f3 == 1 || d.f3 == 5)
			}
		}
	case 0x73:
		valid = w == 0x00000073
	default:
		valid = false
	}
	if !valid {
		d.op = 0
	}
	return d
}
