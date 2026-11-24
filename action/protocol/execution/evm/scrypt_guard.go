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
	// _scryptMaxWork bounds the work of all calls in one execution (see
	// scryptCost); 2^20 N·r·p steps take about 0.3 s on one core.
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
	password, _ := values[0].([]byte)
	salt, _ := values[1].([]byte)
	n, _ := values[2].(uint64)
	r, _ := values[3].(uint32)
	p, _ := values[4].(uint32)
	keyLen, _ := values[5].(uint32)
	work, ok := scryptCost(uint64(len(password)), uint64(len(salt)), n, uint64(r), uint64(p), uint64(keyLen))
	if !ok || work > _scryptMaxWork-g.work {
		g.tripped = true
		_scryptGuardMtc.WithLabelValues(g.phase).Inc()
		return nil, errScryptOverBudget
	}
	g.work += work
	return g.inner.Run(input)
}

// scryptCost returns the work of one call, in units of one N·r·p step of the
// mix (about one SHA-256 block): N·r·p plus the two single-iteration PBKDF2
// passes Key runs, the first over salt into 128·r·p bytes, the second over
// those bytes into keyLen bytes. It returns false when the call would
// allocate more than _scryptMaxMemory (v, b, xy and the rounded output), or
// on overflow.
func scryptCost(passwordLen, saltLen, n, r, p, keyLen uint64) (uint64, bool) {
	var c checked
	nr := c.mul(n, r)
	rp := c.mul(r, p)
	blen := c.mul(rp, 128)
	outLen := c.mul(c.add(keyLen, 31)/32, 32)
	mem := c.add(c.add(c.mul(nr, 128), blen), c.add(c.mul(r, 256), outLen))
	work := c.add(c.mul(nr, p), c.add(pbkdf2Cost(&c, passwordLen, saltLen, blen), pbkdf2Cost(&c, passwordLen, blen, keyLen)))
	if c.overflow || mem > _scryptMaxMemory {
		return 0, false
	}
	return work, true
}

// pbkdf2Cost is the SHA-256 blocks of a one-iteration PBKDF2-HMAC-SHA256
// deriving outLen bytes from a message of msgLen bytes: hashing a long key
// twice, then per 32-byte output block the inner hash of key pad, message and
// counter, and the outer hash of key pad and digest.
func pbkdf2Cost(c *checked, keyLen, msgLen, outLen uint64) uint64 {
	blocks := c.add(outLen, 31) / 32
	inner := 1 + c.add(msgLen, 4+9+63)/64
	return c.add(2*(keyLen/64+1), c.mul(blocks, inner+2))
}

type checked struct{ overflow bool }

func (c *checked) mul(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	c.overflow = c.overflow || hi != 0
	return lo
}

func (c *checked) add(a, b uint64) uint64 {
	sum, carry := bits.Add64(a, b, 0)
	c.overflow = c.overflow || carry != 0
	return sum
}

type apiSimulationCtxKey struct{}

// WithAPISimulationCtx marks ctx as an API simulation (eth_call, gas
// estimation, trace replay): its result is not consensus, so the scrypt
// precompile is bounded. Protocol code that reads contracts while validating
// a block must not carry this mark.
func WithAPISimulationCtx(ctx context.Context) context.Context {
	return context.WithValue(ctx, apiSimulationCtxKey{}, struct{}{})
}

func isAPISimulation(ctx context.Context) bool {
	_, ok := ctx.Value(apiSimulationCtxKey{}).(struct{})
	return ok
}

// guardScrypt installs a bounded scrypt precompile on evm when this execution
// is an API simulation or part of a block this node produces, and returns the
// guard, or nil when the stock precompile stays (block validation, sync, and
// protocol contract reads, which also run as read-only simulations).
func guardScrypt(ctx context.Context, evm *vm.EVM) *scryptGuard {
	var phase string
	switch {
	case isBlockProduction(ctx):
		phase = "mint"
	case isAPISimulation(ctx):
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
