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
	Budget       *SandboxBudget
	HasGasLimit  bool
	GasLimit     uint64
	CallGuard    *SandboxCallGuard
	local        SandboxCache
	localGuard   SandboxCallGuard
}

var _ vm.PrecompiledContract = (*SandboxPrecompile)(nil)

func MaxVerifyGasForChain(chainID uint64, isBunkerNet bool) uint64 {
	if isBunkerNet || chainID == BunkerNetEVMChainID {
		return 25000000
	}
	return 5000000
}

func parseSandboxInput(input []byte) (code, frame []byte, gas uint64, err error) {
	if len(input) >= 4 && bytes.Equal(input[:4], SandboxABI.Methods["execute"].ID) {
		_, v, e := decodeCall(&SandboxABI, input)
		if e != nil {
			return nil, nil, 0, e
		}
		return v[0].([]byte), v[1].([]byte), v[2].(uint64), nil
	}
	if len(input) < 12 {
		return nil, nil, 0, ErrInvalidInput
	}
	n := uint64(binary.BigEndian.Uint32(input))
	if n > uint64(len(input)-12) {
		return nil, nil, 0, ErrInvalidInput
	}
	gas = binary.BigEndian.Uint64(input[4:12])
	code = input[12 : 12+n]
	frame = input[12+n:]
	return code, frame, gas, nil
}

func (p *SandboxPrecompile) guard() *SandboxCallGuard {
	if p.CallGuard != nil {
		return p.CallGuard
	}
	return &p.localGuard
}

func (p *SandboxPrecompile) execute(lim *execLimiter, input []byte) (rv64im.Result, error) {
	code, frame, gas, e := parseSandboxInput(input)
	if e != nil {
		return rv64im.Result{}, e
	}
	cap := p.MaxVerifyGas
	if cap == 0 {
		cap = rv64im.MaxVerifyGasMainnet
	}
	if gas == 0 {
		gas = cap
	}
	if gas > cap {
		return rv64im.Result{}, ErrInvalidInput
	}
	c := p.Cache
	if c == nil {
		c = &p.local
	}
	res := runSandboxMetered(lim, code, frame, gas, c)
	if res.Trap == ErrOutOfBudget {
		return res, ErrOutOfBudget
	}
	if res.Trap == ErrInvalidInput || res.Trap == rv64im.ErrInvalidCode {
		return rv64im.Result{}, ErrInvalidInput
	}
	return res, nil
}

func (p *SandboxPrecompile) RequiredGas(input []byte) uint64 {
	if p.HasGasLimit && p.GasLimit < rv64im.GasBase {
		return rv64im.GasBase
	}
	g := p.guard()
	lim := g.beginRequiredGas(p.Budget, input, p.HasGasLimit, p.GasLimit, 0)
	r, e := p.execute(lim, input)
	var outGas uint64
	switch {
	case lim.callExhausted:
		outGas = p.GasLimit + 1
	case e != nil && r.GasUsed == 0:
		outGas = rv64im.GasBase
	default:
		outGas = r.GasUsed
	}
	g.endRequiredGas(lim, outGas)
	return outGas
}

func (p *SandboxPrecompile) Run(input []byte) ([]byte, error) {
	lim, preErr := p.guard().beginRun(p.Budget, input, p.HasGasLimit, p.GasLimit)
	if preErr != nil {
		return nil, preErr
	}
	r, e := p.execute(lim, input)
	if e != nil {
		return nil, e
	}
	return SandboxABI.Methods["execute"].Outputs.Pack(r.Success, r.Valid, r.GasUsed, r.Output)
}
