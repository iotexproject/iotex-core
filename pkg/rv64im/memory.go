// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rv64im

import "encoding/binary"

// checkMemory bounds each access within a single region before slicing memory.
func checkMemory(addr, size uint64, write bool) error {
	if addr&(size-1) != 0 {
		return ErrUnalignedAccess
	}
	if addr < CodeBaseAddr || addr >= MemLimitAddr {
		return ErrMemoryFault
	}
	limit := uint64(MemLimitAddr)
	if addr < CodeLimitAddr {
		if write {
			return ErrMemoryFault
		}
		limit = CodeLimitAddr
	} else if addr < InputLimitAddr {
		if write {
			return ErrMemoryFault
		}
		limit = InputLimitAddr
	}
	if size > limit-addr {
		return ErrMemoryFault
	}
	return nil
}

func (v *machine) load(addr uint64, f3 uint8) (uint64, error) {
	size := uint64(1) << (f3 & 3)
	if err := checkMemory(addr, size, false); err != nil {
		return 0, err
	}
	p := v.mem[addr : addr+size]
	switch f3 {
	case 0:
		return uint64(int64(int8(p[0]))), nil
	case 1:
		return uint64(int64(int16(binary.LittleEndian.Uint16(p)))), nil
	case 2:
		return sext32(uint64(binary.LittleEndian.Uint32(p))), nil
	case 3:
		return binary.LittleEndian.Uint64(p), nil
	case 4:
		return uint64(p[0]), nil
	case 5:
		return uint64(binary.LittleEndian.Uint16(p)), nil
	default:
		return uint64(binary.LittleEndian.Uint32(p)), nil
	}
}

func (v *machine) store(addr, value uint64, f3 uint8) error {
	size := uint64(1) << f3
	if err := checkMemory(addr, size, true); err != nil {
		return err
	}
	p := v.mem[addr : addr+size]
	switch f3 {
	case 0:
		p[0] = byte(value)
	case 1:
		binary.LittleEndian.PutUint16(p, uint16(value))
	case 2:
		binary.LittleEndian.PutUint32(p, uint32(value))
	case 3:
		binary.LittleEndian.PutUint64(p, value)
	}
	return nil
}
