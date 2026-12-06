// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

type delegateSnapshotCtxKey struct{}

// DelegateSnapshotFunc provides the epoch-start 24-delegate snapshot to 0x670001.
type DelegateSnapshotFunc func() (epoch uint64, setHash [32]byte, delegates [24]bunkernet.DelegateKeyInfo, ok bool)

// WithDelegateSnapshot attaches an epoch validator snapshot provider to ctx.
func WithDelegateSnapshot(ctx context.Context, fn DelegateSnapshotFunc) context.Context {
	return context.WithValue(ctx, delegateSnapshotCtxKey{}, fn)
}

func wrapPrecompileErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, bunkernet.ErrReadOnly) {
		return fmt.Errorf("%w: %v", vm.ErrWriteProtection, err)
	}
	return fmt.Errorf("%w: %v", vm.ErrExecutionReverted, err)
}

var bunkerNetPrecompileAddrs = []common.Address{
	bunkernet.AddrPQVerifier,
	bunkernet.AddrCipherRegistry,
	bunkernet.AddrBountyVault,
	bunkernet.AddrSandbox,
}

func activePrecompileAddrs(rules params.Rules, enableBunkerNet bool) []common.Address {
	base := vm.ActivePrecompiles(rules)
	if !enableBunkerNet {
		return base
	}
	out := make([]common.Address, len(base), len(base)+len(bunkerNetPrecompileAddrs))
	copy(out, base)
	return append(out, bunkerNetPrecompileAddrs...)
}

type evmCallFrame struct {
	ctx bunkernet.CallContext
	op  vm.OpCode
}

type evmCallTracker struct {
	stack []evmCallFrame
}

func (t *evmCallTracker) install(evm *vm.EVM) {
	orig := evm.Config.Tracer
	var hooks tracing.Hooks
	if orig != nil {
		hooks = *orig
	}
	origEnter := hooks.OnEnter
	origExit := hooks.OnExit
	hooks.OnEnter = func(depth int, typ byte, from common.Address, to common.Address, input []byte, gas uint64, value *big.Int) {
		op := vm.OpCode(typ)
		ro := op == vm.STATICCALL
		if len(t.stack) > 0 && t.stack[len(t.stack)-1].ctx.ReadOnly {
			ro = true
		}
		val := new(big.Int)
		if value != nil {
			val.Set(value)
		}
		t.stack = append(t.stack, evmCallFrame{
			ctx: bunkernet.CallContext{
				Caller:   from,
				To:       to,
				Value:    val,
				ReadOnly: ro,
			},
			op: op,
		})
		if origEnter != nil {
			origEnter(depth, typ, from, to, input, gas, value)
		}
	}
	hooks.OnExit = func(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
		if len(t.stack) > 0 {
			t.stack = t.stack[:len(t.stack)-1]
		}
		if origExit != nil {
			origExit(depth, output, gasUsed, err, reverted)
		}
	}
	evm.Config.Tracer = &hooks
}

func (t *evmCallTracker) current(fallbackTo common.Address) evmCallFrame {
	if len(t.stack) > 0 {
		return t.stack[len(t.stack)-1]
	}
	return evmCallFrame{
		ctx: bunkernet.CallContext{
			To:    fallbackTo,
			Value: new(big.Int),
		},
		op: vm.CALL,
	}
}

type evmStateBackend struct {
	evm        *vm.EVM
	snapshotFn DelegateSnapshotFunc
}

func (b *evmStateBackend) GetState(addr common.Address, key common.Hash) common.Hash {
	return b.evm.StateDB.GetState(addr, key)
}

func (b *evmStateBackend) SetState(addr common.Address, key, val common.Hash) {
	b.evm.StateDB.SetState(addr, key, val)
}

func (b *evmStateBackend) GetBalance(addr common.Address) *big.Int {
	return b.evm.StateDB.GetBalance(addr).ToBig()
}

func (b *evmStateBackend) Transfer(from, to common.Address, amount *big.Int) error {
	if amount == nil || amount.Sign() == 0 {
		return nil
	}
	u256, overflow := uint256.FromBig(amount)
	if overflow {
		return bunkernet.ErrOverflow
	}
	if b.evm.StateDB.GetBalance(from).Cmp(u256) < 0 {
		return bunkernet.ErrInvalidInput
	}
	MakeTransfer(b.evm.StateDB, from, to, u256)
	return nil
}

func (b *evmStateBackend) AddLog(addr common.Address, topics []common.Hash, data []byte) {
	b.evm.StateDB.AddLog(&types.Log{
		Address:     addr,
		Topics:      slices.Clone(topics),
		Data:        slices.Clone(data),
		BlockNumber: b.BlockNumber(),
	})
}

func (b *evmStateBackend) BlockNumber() uint64 {
	if b.evm.Context.BlockNumber == nil {
		return 0
	}
	return b.evm.Context.BlockNumber.Uint64()
}

func (b *evmStateBackend) BlockHash(height uint64) common.Hash {
	cur := b.BlockNumber()
	if height >= cur || cur-height > 256 || b.evm.Context.GetHash == nil {
		return common.Hash{}
	}
	return b.evm.Context.GetHash(height)
}

func (b *evmStateBackend) ChainID() uint64 {
	if cfg := b.evm.ChainConfig(); cfg != nil && cfg.ChainID != nil {
		return cfg.ChainID.Uint64()
	}
	return 0
}

func (b *evmStateBackend) FinalizedHeight() uint64 {
	cur := b.BlockNumber()
	if cur == 0 {
		return 0
	}
	return cur - 1
}

func (b *evmStateBackend) ActiveDelegateSnapshot() (uint64, [32]byte, [24]bunkernet.DelegateKeyInfo, bool) {
	if b.snapshotFn != nil {
		return b.snapshotFn()
	}
	return 0, [32]byte{}, [24]bunkernet.DelegateKeyInfo{}, false
}

type cipherRegistryPrecompile struct {
	backend     *evmStateBackend
	tracker     *evmCallTracker
	cache       *bunkernet.SandboxCache
	isBunkerNet bool
}

func (p *cipherRegistryPrecompile) engine() *bunkernet.CipherRegistry {
	f := p.tracker.current(bunkernet.AddrCipherRegistry)
	return &bunkernet.CipherRegistry{
		Backend:     p.backend,
		Context:     f.ctx,
		IsBunkerNet: p.isBunkerNet,
		Cache:       p.cache,
	}
}

func (p *cipherRegistryPrecompile) RequiredGas(input []byte) uint64 {
	return p.engine().RequiredGas(input)
}

func (p *cipherRegistryPrecompile) Run(input []byte) ([]byte, error) {
	f := p.tracker.current(bunkernet.AddrCipherRegistry)
	if f.op == vm.DELEGATECALL || f.op == vm.CALLCODE {
		return nil, wrapPrecompileErr(bunkernet.ErrUnauthorized)
	}
	out, err := p.engine().Run(input)
	return out, wrapPrecompileErr(err)
}

type bountyVaultPrecompile struct {
	backend     *evmStateBackend
	tracker     *evmCallTracker
	cache       *bunkernet.SandboxCache
	isBunkerNet bool
}

func (p *bountyVaultPrecompile) engine() *bunkernet.BountyVaultRegistry {
	f := p.tracker.current(bunkernet.AddrBountyVault)
	return &bunkernet.BountyVaultRegistry{
		Backend:     p.backend,
		Context:     f.ctx,
		IsBunkerNet: p.isBunkerNet,
		Cache:       p.cache,
	}
}

func (p *bountyVaultPrecompile) RequiredGas(input []byte) uint64 {
	return p.engine().RequiredGas(input)
}

func (p *bountyVaultPrecompile) Run(input []byte) ([]byte, error) {
	f := p.tracker.current(bunkernet.AddrBountyVault)
	if f.op == vm.DELEGATECALL || f.op == vm.CALLCODE {
		return nil, wrapPrecompileErr(bunkernet.ErrUnauthorized)
	}
	out, err := p.engine().Run(input)
	return out, wrapPrecompileErr(err)
}

type pqVerifierPrecompile struct {
	backend     *evmStateBackend
	tracker     *evmCallTracker
	cache       *bunkernet.SandboxCache
	isBunkerNet bool
}

func (p *pqVerifierPrecompile) engine() *bunkernet.PQVerifier {
	return &bunkernet.PQVerifier{
		Backend:     p.backend,
		IsBunkerNet: p.isBunkerNet,
		Cache:       p.cache,
	}
}

func (p *pqVerifierPrecompile) RequiredGas(input []byte) uint64 {
	return p.engine().RequiredGas(input)
}

func (p *pqVerifierPrecompile) Run(input []byte) ([]byte, error) {
	f := p.tracker.current(bunkernet.AddrPQVerifier)
	if f.op == vm.DELEGATECALL || f.op == vm.CALLCODE {
		return nil, wrapPrecompileErr(bunkernet.ErrUnauthorized)
	}
	out, err := p.engine().Run(input)
	return out, wrapPrecompileErr(err)
}

type sandboxPrecompileWrapper struct {
	inner *bunkernet.SandboxPrecompile
}

func (p *sandboxPrecompileWrapper) RequiredGas(input []byte) uint64 {
	return p.inner.RequiredGas(input)
}

func (p *sandboxPrecompileWrapper) Run(input []byte) ([]byte, error) {
	out, err := p.inner.Run(input)
	return out, wrapPrecompileErr(err)
}

func installBunkerNetPrecompiles(ctx context.Context, evm *vm.EVM, precompiles vm.PrecompiledContracts, enableBunkerNet bool) {
	if !enableBunkerNet {
		return
	}
	var snapshotFn DelegateSnapshotFunc
	if ctx != nil {
		snapshotFn, _ = ctx.Value(delegateSnapshotCtxKey{}).(DelegateSnapshotFunc)
	}
	backend := &evmStateBackend{evm: evm, snapshotFn: snapshotFn}
	tracker := &evmCallTracker{}
	tracker.install(evm)
	cache := &bunkernet.SandboxCache{}

	precompiles[bunkernet.AddrSandbox] = &sandboxPrecompileWrapper{
		inner: &bunkernet.SandboxPrecompile{
			MaxVerifyGas: bunkernet.MaxVerifyGasForChain(backend.ChainID(), true),
			Cache:        cache,
		},
	}
	precompiles[bunkernet.AddrCipherRegistry] = &cipherRegistryPrecompile{
		backend:     backend,
		tracker:     tracker,
		cache:       cache,
		isBunkerNet: true,
	}
	precompiles[bunkernet.AddrBountyVault] = &bountyVaultPrecompile{
		backend:     backend,
		tracker:     tracker,
		cache:       cache,
		isBunkerNet: true,
	}
	precompiles[bunkernet.AddrPQVerifier] = &pqVerifierPrecompile{
		backend:     backend,
		tracker:     tracker,
		cache:       cache,
		isBunkerNet: true,
	}
}

func warmBunkerNetPrecompiles(stateDB stateDB, enableBunkerNet bool) {
	if !enableBunkerNet {
		return
	}
	for _, addr := range bunkerNetPrecompileAddrs {
		stateDB.AddAddressToAccessList(addr)
	}
}
