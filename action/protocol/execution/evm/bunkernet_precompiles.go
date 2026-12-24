// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

type (
	delegateSnapshotCtxKey    struct{}
	governanceAuthCtxKey      struct{}
	sandboxBudgetCtxKey       struct{}
	lightClientRegistryCtxKey struct{}
)

var (
	// Break-lane fraud-proof selectors on LightClientRegistry (IIP-67 §6.4 / §3.3).
	selSubmitFraudProof = func() [4]byte {
		var s [4]byte
		copy(s[:], crypto.Keccak256([]byte("submitFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes)"))[:4])
		return s
	}()
	selRevealFraudProof = func() [4]byte {
		var s [4]byte
		copy(s[:], crypto.Keccak256([]byte("revealFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes,bytes32)"))[:4])
		return s
	}()
)

// DelegateSnapshotFunc provides the epoch-start 24-delegate snapshot to 0x670001.
type DelegateSnapshotFunc func() (epoch uint64, setHash [32]byte, delegates [24]bunkernet.DelegateKeyInfo, ok bool)

// GovernanceAuthFunc authorizes constitutional scheme enactments on 0x670001.
type GovernanceAuthFunc func(bunkernet.CallContext, bunkernet.SchemeRecord) bool

// WithDelegateSnapshot attaches an epoch validator snapshot provider to ctx.
func WithDelegateSnapshot(ctx context.Context, fn DelegateSnapshotFunc) context.Context {
	return context.WithValue(ctx, delegateSnapshotCtxKey{}, fn)
}

// WithGovernanceAuth attaches a constitutional enactment authorizer to ctx.
func WithGovernanceAuth(ctx context.Context, fn GovernanceAuthFunc) context.Context {
	return context.WithValue(ctx, governanceAuthCtxKey{}, fn)
}

// WithSandboxBudget attaches a deterministic block-scoped sandbox gas budget to ctx.
func WithSandboxBudget(ctx context.Context, budget *bunkernet.SandboxBudget) context.Context {
	return context.WithValue(ctx, sandboxBudgetCtxKey{}, budget)
}

// WithLightClientRegistryAddr attaches the canonical LightClientRegistry contract
// address so calls to 0x67000C during submitFraudProof/revealFraudProof draw from
// the 50M reserved break-lane sandbox budget (IIP-67 §3.3).
func WithLightClientRegistryAddr(ctx context.Context, addr common.Address) context.Context {
	return context.WithValue(ctx, lightClientRegistryCtxKey{}, addr)
}

// GetLightClientRegistryAddr retrieves the canonical LightClientRegistry address from ctx.
func GetLightClientRegistryAddr(ctx context.Context) (common.Address, bool) {
	if ctx == nil {
		return common.Address{}, false
	}
	addr, ok := ctx.Value(lightClientRegistryCtxKey{}).(common.Address)
	return addr, ok && addr != (common.Address{})
}

// GetSandboxBudget retrieves the block-scoped sandbox gas budget from ctx, if present.
func GetSandboxBudget(ctx context.Context) (*bunkernet.SandboxBudget, bool) {
	if ctx == nil {
		return nil, false
	}
	b, ok := ctx.Value(sandboxBudgetCtxKey{}).(*bunkernet.SandboxBudget)
	return b, ok && b != nil
}

var bunkerNetPrecompileAddrs = []common.Address{
	bunkernet.AddrCipherRegistry,
	bunkernet.AddrBountyVault,
	bunkernet.AddrSandbox,
}

// IsBunkerNetPrecompile reports whether addr is a BunkerNet stateful or
// cryptographic precompile that accepts direct EOA contract executions when
// EnableBunkerNet is active.
func IsBunkerNetPrecompile(addr common.Address) bool {
	return addr == bunkernet.AddrCipherRegistry ||
		addr == bunkernet.AddrBountyVault ||
		addr == bunkernet.AddrSandbox ||
		addr == PQVerifierPrecompileAddr
}

func encodeBunkerNetRevertReason(msg string) []byte {
	msgBytes := []byte(msg)
	paddedLen := ((len(msgBytes) + 31) / 32) * 32
	out := make([]byte, 4+32+32+paddedLen)
	copy(out[:4], _revertSelector)
	binary.BigEndian.PutUint64(out[4+24:4+32], 32)
	binary.BigEndian.PutUint64(out[4+32+24:4+64], uint64(len(msgBytes)))
	copy(out[4+64:], msgBytes)
	return out
}

func wrapBunkerNetPrecompileResult(out []byte, err error) ([]byte, error) {
	if err == nil {
		return out, nil
	}
	if errors.Is(err, bunkernet.ErrReadOnly) {
		return nil, vm.ErrWriteProtection
	}
	return encodeBunkerNetRevertReason(err.Error()), vm.ErrExecutionReverted
}

// evmCallFrame records the active EVM call frame metadata for stateful
// BunkerNet precompiles (0x670001 CipherRegistry, 0x670002 BountyVaultRegistry).
type evmCallFrame struct {
	op          vm.OpCode
	caller      common.Address
	to          common.Address
	value       *big.Int
	gas         uint64
	readOnly    bool
	depth       int
	tracked     bool
	hasSelector bool
	selector    [4]byte
}

func (f evmCallFrame) isUnsupportedStatefulCall() bool {
	return f.op == vm.DELEGATECALL || f.op == vm.CALLCODE
}

type evmCallTracker struct {
	frames []evmCallFrame
	origin common.Address
}

func (t *evmCallTracker) push(depth int, typ byte, from, to common.Address, input []byte, gas uint64, value *big.Int) {
	ro := vm.OpCode(typ) == vm.STATICCALL
	if len(t.frames) > 0 && t.frames[len(t.frames)-1].readOnly {
		ro = true
	}
	var val *big.Int
	if value != nil {
		val = new(big.Int).Set(value)
	} else {
		val = big.NewInt(0)
	}
	var sel [4]byte
	hasSel := len(input) >= 4
	if hasSel {
		copy(sel[:], input[:4])
	}
	t.frames = append(t.frames, evmCallFrame{
		op:          vm.OpCode(typ),
		caller:      from,
		to:          to,
		value:       val,
		gas:         gas,
		readOnly:    ro,
		depth:       depth,
		tracked:     true,
		hasSelector: hasSel,
		selector:    sel,
	})
}

func (t *evmCallTracker) pop() {
	if len(t.frames) > 0 {
		t.frames = t.frames[:len(t.frames)-1]
	}
}

func (t *evmCallTracker) current(fallbackTo common.Address) evmCallFrame {
	if len(t.frames) > 0 {
		return t.frames[len(t.frames)-1]
	}
	return evmCallFrame{
		caller: t.origin,
		to:     fallbackTo,
		value:  big.NewInt(0),
	}
}

// isFraudProofBreakLane reports whether the current 0x67000C call was invoked
// directly from LightClientRegistry's submitFraudProof or revealFraudProof.
func (t *evmCallTracker) isFraudProofBreakLane(registryAddr common.Address) bool {
	if registryAddr == (common.Address{}) || len(t.frames) < 2 {
		return false
	}
	parent := t.frames[len(t.frames)-2]
	if parent.to != registryAddr || !parent.hasSelector {
		return false
	}
	return parent.selector == selSubmitFraudProof || parent.selector == selRevealFraudProof
}

func (t *evmCallTracker) install(evm *vm.EVM) {
	prev := evm.Config.Tracer
	hooks := &tracing.Hooks{}
	if prev != nil {
		*hooks = *prev
	}
	origEnter := hooks.OnEnter
	origEnterV2 := hooks.OnEnterV2
	origExit := hooks.OnExit
	origExitV2 := hooks.OnExitV2

	hooks.OnEnter = nil
	hooks.OnEnterV2 = func(depth int, typ byte, from, to common.Address, input []byte, gas tracing.Gas, value *big.Int) {
		t.push(depth, typ, from, to, input, gas.Execution, value)
		if origEnterV2 != nil {
			origEnterV2(depth, typ, from, to, input, gas, value)
		} else if origEnter != nil {
			origEnter(depth, typ, from, to, input, gas.Execution, value)
		}
	}
	hooks.OnExit = nil
	hooks.OnExitV2 = func(depth int, output []byte, gasLeft tracing.Gas, err error, reverted bool) {
		var enterGas uint64
		if len(t.frames) > 0 {
			enterGas = t.frames[len(t.frames)-1].gas
		}
		t.pop()
		if origExitV2 != nil {
			origExitV2(depth, output, gasLeft, err, reverted)
		} else if origExit != nil {
			var used uint64
			if enterGas > gasLeft.Execution {
				used = enterGas - gasLeft.Execution
			}
			origExit(depth, output, used, err, reverted)
		}
	}
	evm.Config.Tracer = hooks
}

type bunkerNetStateBackend struct {
	evm      *vm.EVM
	snapshot DelegateSnapshotFunc
}

func (b *bunkerNetStateBackend) GetState(addr common.Address, key common.Hash) common.Hash {
	return b.evm.StateDB.GetState(addr, key)
}

func (b *bunkerNetStateBackend) SetState(addr common.Address, key, val common.Hash) {
	b.evm.StateDB.SetState(addr, key, val)
}

func (b *bunkerNetStateBackend) GetBalance(addr common.Address) *big.Int {
	bal := b.evm.StateDB.GetBalance(addr)
	if bal == nil {
		return big.NewInt(0)
	}
	return bal.ToBig()
}

func (b *bunkerNetStateBackend) Transfer(from, to common.Address, amount *big.Int) error {
	if amount == nil || amount.Sign() <= 0 {
		return nil
	}
	amt, overflow := uint256.FromBig(amount)
	if overflow {
		return bunkernet.ErrInvalidInput
	}
	if b.evm.StateDB.GetBalance(from).Cmp(amt) < 0 {
		return bunkernet.ErrInvalidInput
	}
	b.evm.StateDB.SubBalance(from, amt, tracing.BalanceChangeTransfer)
	b.evm.StateDB.AddBalance(to, amt, tracing.BalanceChangeTransfer)
	return nil
}

func (b *bunkerNetStateBackend) AddLog(addr common.Address, topics []common.Hash, data []byte) {
	b.evm.StateDB.AddLog(&types.Log{
		Address: addr,
		Topics:  topics,
		Data:    data,
	})
}

func (b *bunkerNetStateBackend) BlockNumber() uint64 {
	if b.evm.Context.BlockNumber == nil {
		return 0
	}
	return b.evm.Context.BlockNumber.Uint64()
}

func (b *bunkerNetStateBackend) BlockHash(height uint64) common.Hash {
	if b.evm.Context.GetHash == nil {
		return common.Hash{}
	}
	return b.evm.Context.GetHash(height)
}

func (b *bunkerNetStateBackend) ChainID() uint64 {
	if b.evm.ChainConfig() == nil || b.evm.ChainConfig().ChainID == nil {
		return 0
	}
	return b.evm.ChainConfig().ChainID.Uint64()
}

func (b *bunkerNetStateBackend) FinalizedHeight() uint64 {
	if h := b.BlockNumber(); h > 0 {
		return h - 1
	}
	return 0
}

func (b *bunkerNetStateBackend) ActiveDelegateSnapshot() (uint64, [32]byte, [24]bunkernet.DelegateKeyInfo, bool) {
	if b.snapshot != nil {
		return b.snapshot()
	}
	return 0, [32]byte{}, [24]bunkernet.DelegateKeyInfo{}, false
}

type bunkerNetCipherRegistryPrecompile struct {
	backend *bunkerNetStateBackend
	tracker *evmCallTracker
	govAuth GovernanceAuthFunc
	cache   *bunkernet.SandboxCache
	budget  *bunkernet.SandboxBudget
	guard   *bunkernet.SandboxCallGuard
}

func (*bunkerNetCipherRegistryPrecompile) Name() string { return "bunkernet-cipher-registry" }

func (p *bunkerNetCipherRegistryPrecompile) engine() *bunkernet.CipherRegistry {
	f := p.tracker.current(bunkernet.AddrCipherRegistry)
	return &bunkernet.CipherRegistry{
		Backend:     p.backend,
		IsBunkerNet: true,
		Cache:       p.cache,
		Context: bunkernet.CallContext{
			Caller:      f.caller,
			To:          f.to,
			Value:       f.value,
			ReadOnly:    f.readOnly,
			CallDepth:   f.depth,
			HasGasLimit: f.tracked,
			GasLimit:    f.gas,
			Budget:      p.budget,
			CallGuard:   p.guard,
		},
		AuthorizeGovernance: p.govAuth,
	}
}

func (p *bunkerNetCipherRegistryPrecompile) RequiredGas(input []byte) uint64 {
	return p.engine().RequiredGas(input)
}

func (p *bunkerNetCipherRegistryPrecompile) Run(input []byte) ([]byte, error) {
	if p.tracker.current(bunkernet.AddrCipherRegistry).isUnsupportedStatefulCall() {
		return encodeBunkerNetRevertReason("bunkernet: delegatecall/callcode not permitted on stateful precompile"), vm.ErrExecutionReverted
	}
	return wrapBunkerNetPrecompileResult(p.engine().Run(input))
}

type bunkerNetBountyVaultPrecompile struct {
	backend *bunkerNetStateBackend
	tracker *evmCallTracker
	cache   *bunkernet.SandboxCache
	budget  *bunkernet.SandboxBudget
	guard   *bunkernet.SandboxCallGuard
}

func (*bunkerNetBountyVaultPrecompile) Name() string { return "bunkernet-bounty-vault" }

func (p *bunkerNetBountyVaultPrecompile) engine() *bunkernet.BountyVaultRegistry {
	f := p.tracker.current(bunkernet.AddrBountyVault)
	return &bunkernet.BountyVaultRegistry{
		Backend:     p.backend,
		IsBunkerNet: true,
		Cache:       p.cache,
		Context: bunkernet.CallContext{
			Caller:      f.caller,
			To:          f.to,
			Value:       f.value,
			ReadOnly:    f.readOnly,
			CallDepth:   f.depth,
			HasGasLimit: f.tracked,
			GasLimit:    f.gas,
			Budget:      p.budget,
			CallGuard:   p.guard,
		},
	}
}

func (p *bunkerNetBountyVaultPrecompile) RequiredGas(input []byte) uint64 {
	return p.engine().RequiredGas(input)
}

func (p *bunkerNetBountyVaultPrecompile) Run(input []byte) ([]byte, error) {
	if p.tracker.current(bunkernet.AddrBountyVault).isUnsupportedStatefulCall() {
		return encodeBunkerNetRevertReason("bunkernet: delegatecall/callcode not permitted on stateful precompile"), vm.ErrExecutionReverted
	}
	return wrapBunkerNetPrecompileResult(p.engine().Run(input))
}

type bunkerNetSandboxPrecompile struct {
	backend             *bunkerNetStateBackend
	tracker             *evmCallTracker
	cache               *bunkernet.SandboxCache
	budget              *bunkernet.SandboxBudget
	guard               *bunkernet.SandboxCallGuard
	lightClientRegistry common.Address
}

func (*bunkerNetSandboxPrecompile) Name() string { return "bunkernet-rv64im-sandbox" }

func (p *bunkerNetSandboxPrecompile) engine() *bunkernet.SandboxPrecompile {
	f := p.tracker.current(bunkernet.AddrSandbox)
	return &bunkernet.SandboxPrecompile{
		MaxVerifyGas: bunkernet.MaxVerifyGasForChain(p.backend.ChainID(), true),
		Cache:        p.cache,
		Budget:       p.budget,
		BreakLane:    p.tracker.isFraudProofBreakLane(p.lightClientRegistry),
		HasGasLimit:  f.tracked,
		GasLimit:     f.gas,
		CallGuard:    p.guard,
	}
}

func (p *bunkerNetSandboxPrecompile) RequiredGas(input []byte) uint64 {
	return p.engine().RequiredGas(input)
}

func (p *bunkerNetSandboxPrecompile) Run(input []byte) ([]byte, error) {
	return wrapBunkerNetPrecompileResult(p.engine().Run(input))
}

// bunkerNetUnifiedPQVerifier extends 0x64000B strictly on BunkerNet so:
//   - Version 0x02 with algID < 0x8000 delegates to the canonical Mainnet NIST
//     fast-path (pqVerifierPrecompile, FIPS 204 ML-DSA & FIPS 205 SLH-DSA).
//   - Version 0x02 with algID >= 0x8000 (BunkerNet Arena RV64IM schemes) parses
//     the version 0x02 frame and dispatches into CipherRegistry + RV64IM sandbox,
//     allowing Hegota EIP-8141/7851 accounts to use community RV64IM ciphers.
//   - Version 0x01 delegates directly to bunkernet.PQVerifier (backward
//     compatibility with PluggableCipherAccount and PubKey-ID cache).
type bunkerNetUnifiedPQVerifier struct {
	native  pqVerifierPrecompile
	backend *bunkerNetStateBackend
	tracker *evmCallTracker
	cache   *bunkernet.SandboxCache
	budget  *bunkernet.SandboxBudget
	guard   *bunkernet.SandboxCallGuard
}

func (*bunkerNetUnifiedPQVerifier) Name() string { return "bunkernet-pq-verifier" }

func (p *bunkerNetUnifiedPQVerifier) engine() *bunkernet.PQVerifier {
	f := p.tracker.current(PQVerifierPrecompileAddr)
	return &bunkernet.PQVerifier{
		Backend:     p.backend,
		IsBunkerNet: true,
		Cache:       p.cache,
		Budget:      p.budget,
		HasGasLimit: f.tracked,
		GasLimit:    f.gas,
		CallGuard:   p.guard,
	}
}

// parseV2ArenaFrame parses a version 0x02 0x64000B frame targeting any non-native
// BunkerNet RV64IM algorithm ID (0x0100..0xFFFF) and converts it into a bunkernet v1 frame.
func parseV2ArenaFrame(input []byte) ([]byte, bool, error) {
	if len(input) < 3 || input[0] != PQVerifierFrameVersion {
		return nil, false, nil
	}
	algID := binary.BigEndian.Uint16(input[1:3])
	if algID < 0x0100 {
		return nil, false, nil
	}
	if _, err := lookupPQScheme(algID); err == nil {
		return nil, false, nil
	}
	if len(input) < pqVerifierFixedSize {
		return nil, true, ErrPQVerifierMalformedInput
	}
	ctxLen := int(input[3])
	pos := 4
	if pos+ctxLen+2 > len(input) {
		return nil, true, ErrPQVerifierMalformedInput
	}
	ctxBytes := input[pos : pos+ctxLen]
	pos += ctxLen

	pkLen := int(binary.BigEndian.Uint16(input[pos : pos+2]))
	pos += 2
	if pos+pkLen+4 > len(input) {
		return nil, true, ErrPQVerifierMalformedInput
	}
	pk := input[pos : pos+pkLen]
	pos += pkLen

	msgLen := int(binary.BigEndian.Uint32(input[pos : pos+4]))
	pos += 4
	if msgLen == 0 || msgLen > PQVerifierMaxMsgBytes || pos+msgLen+4 > len(input) {
		return nil, true, ErrPQVerifierMalformedInput
	}
	msg := input[pos : pos+msgLen]
	pos += msgLen

	sigLen := int(binary.BigEndian.Uint32(input[pos : pos+4]))
	pos += 4
	if pos+sigLen != len(input) {
		return nil, true, ErrPQVerifierMalformedInput
	}
	sig := input[pos:]

	// Domain-separate non-empty ctx into a 32-byte digest for RV64IM verifiers
	// (which always take a 32-byte message hash). When ctx is empty and msg is
	// already 32 bytes, pass msg verbatim.
	msgForRV := msg
	if len(ctxBytes) > 0 {
		h := sha256.New()
		h.Write([]byte("IoTeX-BunkerNet-V2-Ctx:"))
		h.Write([]byte{byte(len(ctxBytes))})
		h.Write(ctxBytes)
		h.Write(msg)
		sum := h.Sum(nil)
		msgForRV = sum
	}
	packed, err := bunkernet.PackPQInput(algID, pk, msgForRV, sig)
	if err != nil {
		return nil, true, ErrPQVerifierMalformedInput
	}
	return packed, true, nil
}

func (p *bunkerNetUnifiedPQVerifier) RequiredGas(input []byte) uint64 {
	if len(input) > 0 && input[0] == 1 {
		return p.engine().RequiredGas(input)
	}
	if f := p.tracker.current(PQVerifierPrecompileAddr); f.tracked && f.gas < PQVerifierMalformedInputGas {
		return PQVerifierMalformedInputGas
	}
	if packed, isArena, err := parseV2ArenaFrame(input); isArena {
		if err != nil {
			return PQVerifierMalformedInputGas
		}
		return p.engine().RequiredGas(packed)
	}
	return p.native.RequiredGas(input)
}

func (p *bunkerNetUnifiedPQVerifier) Run(input []byte) ([]byte, error) {
	if len(input) > 0 && input[0] == 1 {
		return wrapBunkerNetPrecompileResult(p.engine().Run(input))
	}
	if packed, isArena, err := parseV2ArenaFrame(input); isArena {
		if err != nil {
			return nil, err
		}
		return wrapBunkerNetPrecompileResult(p.engine().Run(packed))
	}
	return p.native.Run(input)
}

func installBunkerNetPrecompiles(ctx context.Context, evm *vm.EVM, precompiles vm.PrecompiledContracts) {
	if evm == nil {
		return
	}
	var snap DelegateSnapshotFunc
	if ctx != nil {
		if fn, ok := ctx.Value(delegateSnapshotCtxKey{}).(DelegateSnapshotFunc); ok {
			snap = fn
		}
	}
	var govAuth GovernanceAuthFunc
	if ctx != nil {
		if fn, ok := ctx.Value(governanceAuthCtxKey{}).(GovernanceAuthFunc); ok {
			govAuth = fn
		}
	}
	budget, _ := GetSandboxBudget(ctx)
	if budget == nil {
		budget = bunkernet.NewBunkerNetTwoLaneSandboxBudget()
	}
	lcRegistry, _ := GetLightClientRegistryAddr(ctx)
	cache := &bunkernet.SandboxCache{}
	guard := &bunkernet.SandboxCallGuard{}
	tracker := &evmCallTracker{origin: evm.Origin}
	tracker.install(evm)
	backend := &bunkerNetStateBackend{evm: evm, snapshot: snap}

	precompiles[bunkernet.AddrCipherRegistry] = &bunkerNetCipherRegistryPrecompile{
		backend: backend,
		tracker: tracker,
		govAuth: govAuth,
		cache:   cache,
		budget:  budget,
		guard:   guard,
	}
	precompiles[bunkernet.AddrBountyVault] = &bunkerNetBountyVaultPrecompile{
		backend: backend,
		tracker: tracker,
		cache:   cache,
		budget:  budget,
		guard:   guard,
	}
	precompiles[bunkernet.AddrSandbox] = &bunkerNetSandboxPrecompile{
		backend:             backend,
		tracker:             tracker,
		cache:               cache,
		budget:              budget,
		guard:               guard,
		lightClientRegistry: lcRegistry,
	}
	precompiles[PQVerifierPrecompileAddr] = &bunkerNetUnifiedPQVerifier{
		backend: backend,
		tracker: tracker,
		cache:   cache,
		budget:  budget,
		guard:   guard,
	}
}
