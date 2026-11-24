// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math/bits"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
)

// This node bounds the memory and work of the scrypt precompile (0x8002) on
// paths whose result is not consensus: API simulations, trace replays, and
// the blocks it produces itself. Block validation and sync keep the stock
// precompile, so every block other nodes accept is still accepted here.
const (
	// _scryptMaxMemory bounds the 128·N·r + 128·r·p + keyLen bytes one call
	// allocates.
	_scryptMaxMemory = 64 << 20
	// _scryptMaxWork bounds the sum of N·r·p over all calls in one execution;
	// 2^20 takes about 0.3 s on one core.
	_scryptMaxWork = 1 << 20
)

var (
	_scryptAddress = common.BytesToAddress([]byte{128, 2})

	_scryptArguments = func() abi.Arguments {
		bytesTy, _ := abi.NewType("bytes", "", nil)
		uint64Ty, _ := abi.NewType("uint64", "", nil)
		uint32Ty, _ := abi.NewType("uint32", "", nil)
		return abi.Arguments{
			{Name: "password", Type: bytesTy},
			{Name: "salt", Type: bytesTy},
			{Name: "N", Type: uint64Ty},
			{Name: "r", Type: uint32Ty},
			{Name: "p", Type: uint32Ty},
			{Name: "keyLen", Type: uint32Ty},
			{Name: "mode", Type: uint32Ty},
		}
	}()

	errScryptOverBudget = errors.New("scrypt precompile call exceeds this node's execution budget")

	_scryptGuardMtc = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_evm_scrypt_guard_refusals",
			Help: "Number of scrypt precompile calls refused over the node's execution budget, by phase: mint (block production), simulate (API calls)",
		},
		[]string{"phase"},
	)
)

func init() {
	prometheus.MustRegister(_scryptGuardMtc)
}

// scryptGuard wraps the stock scrypt precompile with a per-call memory bound
// and a work budget shared by every call in one execution.
type scryptGuard struct {
	inner   vm.PrecompiledContract
	phase   string
	work    uint64
	tripped bool
}

func (g *scryptGuard) RequiredGas(input []byte) uint64 { return g.inner.RequiredGas(input) }

func (g *scryptGuard) Run(input []byte) ([]byte, error) {
	if g.tripped {
		return nil, errScryptOverBudget
	}
	values, err := _scryptArguments.Unpack(input)
	if err != nil || len(values) != len(_scryptArguments) {
		// the stock precompile fails the same way, before allocating
		return g.inner.Run(input)
	}
	n, _ := values[2].(uint64)
	r, _ := values[3].(uint32)
	p, _ := values[4].(uint32)
	keyLen, _ := values[5].(uint32)
	work, ok := scryptCost(n, uint64(r), uint64(p), uint64(keyLen))
	if !ok || work > _scryptMaxWork-g.work {
		g.tripped = true
		_scryptGuardMtc.WithLabelValues(g.phase).Inc()
		return nil, errScryptOverBudget
	}
	g.work += work
	return g.inner.Run(input)
}

// scryptCost returns N·r·p, and false when that or the memory the call
// allocates is over the bounds, or overflows.
func scryptCost(n, r, p, keyLen uint64) (uint64, bool) {
	nr, overflow := mul(n, r)
	if overflow {
		return 0, false
	}
	work, overflow := mul(nr, p)
	if overflow {
		return 0, false
	}
	rp, overflow := mul(r, p)
	if overflow {
		return 0, false
	}
	mem, overflow := mul(nr+rp, 128)
	if overflow || nr+rp < nr || mem+keyLen < mem || mem+keyLen > _scryptMaxMemory {
		return 0, false
	}
	return work, true
}

func mul(a, b uint64) (uint64, bool) {
	hi, lo := bits.Mul64(a, b)
	return lo, hi != 0
}

// guardScrypt installs a bounded scrypt precompile on evm when this execution
// is an API simulation or part of a block this node produces, and returns the
// guard, or nil when the stock precompile stays (block validation and sync).
func guardScrypt(ctx context.Context, evm *vm.EVM, ps *Params) *scryptGuard {
	var phase string
	switch {
	case isBlockProduction(ctx):
		phase = "mint"
	case ps.actionCtx.ReadOnly || ps.blkCtx.Simulate:
		phase = "simulate"
	default:
		return nil
	}
	return installScryptGuard(evm, phase)
}

func installScryptGuard(evm *vm.EVM, phase string) *scryptGuard {
	rules := evm.ChainConfig().Rules(evm.Context.BlockNumber, evm.Context.Random != nil, evm.Context.Time)
	precompiles := vm.ActivePrecompiledContracts(rules)
	inner, ok := precompiles[_scryptAddress]
	if !ok {
		return nil
	}
	g := &scryptGuard{inner: inner, phase: phase}
	precompiles[_scryptAddress] = g
	evm.SetPrecompiles(precompiles)
	return g
}
