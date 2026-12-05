// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"encoding/binary"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// SandboxPrecompile implements IIP-67 sandbox execution with exact gas metering.
type SandboxPrecompile struct {
	MaxVerifyGas uint64
	Cache        *SandboxCache
	local        SandboxCache
}

var _ vm.PrecompiledContract = (*SandboxPrecompile)(nil)

func MaxVerifyGasForChain(chainID uint64, isBunkerNet bool) uint64 {
	if isBunkerNet || chainID == BunkerNetEVMChainID {
		return 25000000
	}
	return 5000000
}
func (p *SandboxPrecompile) execute(input []byte) (rv64im.Result, error) {
	var code, frame []byte
	var gas uint64
	if len(input) >= 4 && bytes.Equal(input[:4], SandboxABI.Methods["execute"].ID) {
		_, v, e := decodeCall(&SandboxABI, input)
		if e != nil {
			return rv64im.Result{}, e
		}
		code = v[0].([]byte)
		frame = v[1].([]byte)
		gas = v[2].(uint64)
	} else {
		if len(input) < 12 {
			return rv64im.Result{}, ErrInvalidInput
		}
		n := uint64(binary.BigEndian.Uint32(input))
		if n > uint64(len(input)-12) {
			return rv64im.Result{}, ErrInvalidInput
		}
		gas = binary.BigEndian.Uint64(input[4:12])
		code = input[12 : 12+n]
		frame = input[12+n:]
	}
	cap := p.MaxVerifyGas
	if cap == 0 {
		cap = rv64im.MaxVerifyGasMainnet
	}
	if gas == 0 {
		gas = cap
	}
	if gas > cap || rv64im.ValidateCode(code) != nil || len(frame) > rv64im.MaxSandboxInputBytes {
		return rv64im.Result{}, ErrInvalidInput
	}
	c := p.Cache
	if c == nil {
		c = &p.local
	}
	return c.Execute(code, frame, gas), nil
}
func (p *SandboxPrecompile) RequiredGas(input []byte) uint64 {
	r, e := p.execute(input)
	if e != nil {
		return rv64im.GasBase
	}
	return r.GasUsed
}
func (p *SandboxPrecompile) Run(input []byte) ([]byte, error) {
	r, e := p.execute(input)
	if e != nil {
		return nil, e
	}
	return SandboxABI.Methods["execute"].Outputs.Pack(r.Success, r.Valid, r.GasUsed, r.Output)
}
