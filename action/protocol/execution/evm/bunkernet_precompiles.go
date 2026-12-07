// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"context"
	"encoding/binary"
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
	"github.com/iotexproject/iotex-address/address"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

type (
	delegateSnapshotCtxKey struct{}
	governanceAuthCtxKey   struct{}
	sandboxBudgetCtxKey    struct{}
)

// DelegateSnapshotFunc provides the epoch-start 24-delegate snapshot to 0x670001.
type DelegateSnapshotFunc func() (epoch uint64, setHash [32]byte, delegates [24]bunkernet.DelegateKeyInfo, ok bool)

// GovernanceAuthFunc authorizes constitutional scheme enactments on 0x670001.
type GovernanceAuthFunc func(bunkernet.CallContext, bunkernet.SchemeRecord) bool

// WithDelegateSnapshot attaches an epoch validator snapshot provider to ctx.
func WithDelegateSnapshot(ctx context.Context, fn DelegateSnapshotFunc) context.Context {
	return context.WithValue(ctx, delegateSnapshotCtxKey{}, fn)
}

// DefaultDelegateSnapshot returns a DelegateSnapshotFunc backed by ctx and sr.
func DefaultDelegateSnapshot(ctx context.Context, sr protocol.StateReader) DelegateSnapshotFunc {
	return defaultDelegateSnapshotFunc(ctx, sr)
}

// WithGovernanceAuth attaches a constitutional enactment authorizer to ctx.
func WithGovernanceAuth(ctx context.Context, fn GovernanceAuthFunc) context.Context {
	return context.WithValue(ctx, governanceAuthCtxKey{}, fn)
}

// WithSandboxBudget attaches a deterministic block-scoped sandbox gas budget to ctx.
func WithSandboxBudget(ctx context.Context, budget *bunkernet.SandboxBudget) context.Context {
	return context.WithValue(ctx, sandboxBudgetCtxKey{}, budget)
}

// GetSandboxBudget retrieves the block-scoped sandbox gas budget from ctx, if present.
func GetSandboxBudget(ctx context.Context) (*bunkernet.SandboxBudget, bool) {
	if ctx == nil {
		return nil, false
	}
	b, ok := ctx.Value(sandboxBudgetCtxKey{}).(*bunkernet.SandboxBudget)
	return b, ok && b != nil
}

// EncodeRevertReason encodes an ABI Error(string) revert payload matching ExtractRevertMessage.
func EncodeRevertReason(msg string) []byte {
	msgBytes := []byte(msg)
	paddedLen := ((len(msgBytes) + 31) / 32) * 32
	out := make([]byte, 4+32+32+paddedLen)
	copy(out[:4], _revertSelector)
	binary.BigEndian.PutUint64(out[4+24:4+32], 32)
	binary.BigEndian.PutUint64(out[4+32+24:4+64], uint64(len(msgBytes)))
	copy(out[4+64:], msgBytes)
	return out
}

func wrapPrecompileResult(out []byte, err error) ([]byte, error) {
	if err == nil {
		return out, nil
	}
	if errors.Is(err, bunkernet.ErrReadOnly) {
		// Exact geth sentinel for state writes inside STATICCALL.
		return nil, vm.ErrWriteProtection
	}
	// Geth compares err == vm.ErrExecutionReverted directly (not errors.Is);
	// encode diagnostics in ABI Error(string) returndata while returning exact sentinel.
	return EncodeRevertReason(err.Error()), vm.ErrExecutionReverted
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

// ActivePrecompileAddrs returns the active precompile addresses for the given rules and BunkerNet toggle.
func ActivePrecompileAddrs(rules params.Rules, enableBunkerNet bool) []common.Address {
	return activePrecompileAddrs(rules, enableBunkerNet)
}

// IsPotentialExecutionPrecompile reports whether addr is a standard EVM precompile (0x01..0x11)
// or one of the BunkerNet singletons.
func IsPotentialExecutionPrecompile(addr common.Address) bool {
	if bunkernet.IsPrecompileAddress(addr) {
		return true
	}
	for i := 0; i < 19; i++ {
		if addr[i] != 0 {
			return false
		}
	}
	return addr[19] >= 0x01 && addr[19] <= 0x11
}

// IsExecutionTarget reports whether to should route as an execution target (active or sunset
// precompile) at height, strictly preserving pre-fork mainnet/testnet replay behavior.
func IsExecutionTarget(g genesis.Genesis, height uint64, to common.Address) bool {
	return IsExecutionTargetWithFlags(
		g.Blockchain,
		height,
		g.IsToBeEnabled(height) || g.IsQConStageA(height) || g.IsBunkerNet(height),
		g.IsBunkerNet(height),
		g.IsBunkerNet(height) || g.IsPairingSunset(height),
		to,
	)
}

// IsExecutionTargetWithFeatureCtx classifies execution targets using an already-resolved FeatureCtx.
func IsExecutionTargetWithFeatureCtx(fCtx protocol.FeatureCtx, g genesis.Blockchain, height uint64, to common.Address) bool {
	return IsExecutionTargetWithFlags(
		g,
		height,
		fCtx.DisableBlobAndKZG,
		fCtx.EnableBunkerNet,
		fCtx.DisablePairingPrecompiles,
		to,
	)
}

// IsExecutionTargetWithFlags classifies precompile/sunset execution targets behind active feature gates.
func IsExecutionTargetWithFlags(g genesis.Blockchain, height uint64, disableBlobAndKZG, enableBunkerNet, disablePairingPrecompiles bool, to common.Address) bool {
	if !disableBlobAndKZG && !enableBunkerNet && !disablePairingPrecompiles {
		return false
	}
	if enableBunkerNet && bunkernet.IsPrecompileAddress(to) {
		return true
	}
	if disableBlobAndKZG && to == kzgPrecompileAddr && g.IsVanuatu(height) {
		return true
	}
	if disablePairingPrecompiles {
		if slices.Contains(bn254PrecompileAddrs, to) {
			return true
		}
		if slices.Contains(bls12381PrecompileAddrs, to) && g.IsYap(height) {
			return true
		}
	}
	if enableBunkerNet {
		var isStd1To9 bool
		for i := 0; i < 19; i++ {
			if to[i] != 0 {
				return false
			}
		}
		if to[19] >= 0x01 && to[19] <= 0x09 {
			isStd1To9 = true
		}
		if isStd1To9 || (to == kzgPrecompileAddr && g.IsVanuatu(height)) || (slices.Contains(bls12381PrecompileAddrs, to) && g.IsYap(height)) {
			return true
		}
	}
	return false
}

type evmCallFrame struct {
	ctx       bunkernet.CallContext
	op        vm.OpCode
	callGuard *bunkernet.SandboxCallGuard
}

type evmCallTracker struct {
	stack         []evmCallFrame
	budget        *bunkernet.SandboxBudget
	fallbackGuard bunkernet.SandboxCallGuard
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
		guard := &bunkernet.SandboxCallGuard{}
		t.stack = append(t.stack, evmCallFrame{
			ctx: bunkernet.CallContext{
				Caller:      from,
				To:          to,
				Value:       val,
				ReadOnly:    ro,
				HasGasLimit: true,
				GasLimit:    gas,
				Budget:      t.budget,
				CallGuard:   guard,
			},
			op:        op,
			callGuard: guard,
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
			To:        fallbackTo,
			Value:     new(big.Int),
			Budget:    t.budget,
			CallGuard: &t.fallbackGuard,
		},
		op:        vm.CALL,
		callGuard: &t.fallbackGuard,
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

type (
	epochNumberProvider interface {
		GetEpochNum(uint64) uint64
	}
	pollDelegateProvider interface {
		Delegates(context.Context, protocol.StateReader) (state.CandidateList, error)
		NextDelegates(context.Context, protocol.StateReader) (state.CandidateList, error)
	}
	stakingStateReader interface {
		ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error)
	}
)

func withDefaultDelegateSnapshot(ctx context.Context, sr protocol.StateReader) context.Context {
	if ctx == nil || sr == nil {
		return ctx
	}
	if ctx.Value(delegateSnapshotCtxKey{}) != nil {
		return ctx
	}
	fCtx, ok := protocol.GetFeatureCtx(ctx)
	if !ok || !fCtx.EnableBunkerNet {
		return ctx
	}
	fn := defaultDelegateSnapshotFunc(ctx, sr)
	if fn == nil {
		return ctx
	}
	return WithDelegateSnapshot(ctx, fn)
}

func defaultDelegateSnapshotFunc(ctx context.Context, sr protocol.StateReader) DelegateSnapshotFunc {
	reg, ok := protocol.GetRegistry(ctx)
	if !ok || reg == nil {
		return nil
	}
	if _, ok := protocol.GetFeatureWithHeightCtx(ctx); !ok {
		return nil
	}
	rpAny, ok := reg.Find("rolldpos")
	if !ok {
		return nil
	}
	rp, ok := rpAny.(epochNumberProvider)
	if !ok {
		return nil
	}
	ppAny, ok := reg.Find("poll")
	if !ok {
		return nil
	}
	pp, ok := ppAny.(pollDelegateProvider)
	if !ok {
		return nil
	}
	var sp stakingStateReader
	if spAny, ok := reg.Find("staking"); ok {
		sp, _ = spAny.(stakingStateReader)
	}
	blkCtx, ok := protocol.GetBlockCtx(ctx)
	if !ok {
		return nil
	}

	var (
		computed bool
		cachedEp uint64
		cachedH  [32]byte
		cachedDS [24]bunkernet.DelegateKeyInfo
		cachedOK bool
	)
	return func() (uint64, [32]byte, [24]bunkernet.DelegateKeyInfo, bool) {
		if computed {
			return cachedEp, cachedH, cachedDS, cachedOK
		}
		computed = true

		epoch := rp.GetEpochNum(blkCtx.BlockHeight)
		var ds [24]bunkernet.DelegateKeyInfo
		seenOps := make(map[common.Address]struct{}, bunkernet.ActiveDelegateCount)
		validCount := 0
		ec, present, ecErr := readFrozenEpochCommittee(sr, epoch)
		if present {
			if ecErr != nil || ec == nil || ec.epoch != epoch || len(ec.members) < bunkernet.CircuitBreakerQuorum {
				return 0, [32]byte{}, cachedDS, false
			}
			limit := min(len(ec.members), bunkernet.ActiveDelegateCount)
			for i := 0; i < limit; i++ {
				m := ec.members[i]
				op := common.BytesToAddress(m.operatorAddr[:])
				if op == (common.Address{}) {
					if m.hasGuard {
						return 0, [32]byte{}, cachedDS, false
					}
					continue
				}
				if _, dup := seenOps[op]; dup {
					return 0, [32]byte{}, cachedDS, false
				}
				seenOps[op] = struct{}{}
				var guard *candguard.Guard
				if m.hasGuard {
					guard = &m.guard
				}
				populateDelegateSlot(&ds[i], op, guard)
				validCount++
			}
			if validCount < bunkernet.CircuitBreakerQuorum {
				return 0, [32]byte{}, cachedDS, false
			}
			setHash := bunkernet.DelegateSetHash(epoch, ds)
			cachedEp, cachedH, cachedDS, cachedOK = epoch, setHash, ds, true
			return cachedEp, cachedH, cachedDS, true
		}

		var (
			cands state.CandidateList
			err   error
		)
		if srHeight, hErr := sr.Height(); hErr == nil && srHeight > 0 && epoch == rp.GetEpochNum(srHeight)+1 {
			cands, err = pp.NextDelegates(ctx, sr)
		} else {
			cands, err = pp.Delegates(ctx, sr)
		}
		if err != nil || len(cands) < bunkernet.CircuitBreakerQuorum {
			return 0, [32]byte{}, cachedDS, false
		}
		limit := min(len(cands), bunkernet.ActiveDelegateCount)
		for i := 0; i < limit; i++ {
			c := cands[i]
			if c == nil || c.Address == "" {
				continue
			}
			opAddr, err := address.FromString(c.Address)
			if err != nil {
				return 0, [32]byte{}, cachedDS, false
			}
			op := common.BytesToAddress(opAddr.Bytes())
			if op == (common.Address{}) {
				continue
			}
			if _, dup := seenOps[op]; dup {
				return 0, [32]byte{}, cachedDS, false
			}
			seenOps[op] = struct{}{}
			var candID [20]byte
			if c.Identity != "" {
				idAddr, idErr := address.FromString(c.Identity)
				if idErr != nil {
					return 0, [32]byte{}, cachedDS, false
				}
				copy(candID[:], idAddr.Bytes())
			} else {
				copy(candID[:], opAddr.Bytes())
			}
			var guard *candguard.Guard
			if sp != nil {
				if data, _, rErr := sp.ReadState(ctx, sr, []byte("CandidateGuard"), candID[:]); rErr == nil && len(data) > 0 {
					var g candguard.Guard
					if g.Deserialize(data) == nil {
						guard = &g
					}
				}
			}
			populateDelegateSlot(&ds[i], op, guard)
			validCount++
		}
		if validCount < bunkernet.CircuitBreakerQuorum {
			return 0, [32]byte{}, cachedDS, false
		}
		setHash := bunkernet.DelegateSetHash(epoch, ds)
		cachedEp, cachedH, cachedDS, cachedOK = epoch, setHash, ds, true
		return cachedEp, cachedH, cachedDS, true
	}
}

func populateDelegateSlot(dst *bunkernet.DelegateKeyInfo, op common.Address, guard *candguard.Guard) {
	dst.OperatorAddr = op
	if guard != nil && guard.IsGuarded() && guard.RootAlgID == pqcrypto.AlgSLHDSA192s && len(guard.RootPubKey) == 48 {
		dst.AuthAlgID = bunkernet.SchemeSLHDSA192s
		dst.AuthPubKey = bytes.Clone(guard.RootPubKey)
		return
	}
	// Unguarded delegate slot carries a 65-byte zero placeholder; ECDSA quorum
	// signatures authenticate against OperatorAddr.
	dst.AuthAlgID = 0
	dst.AuthPubKey = make([]byte, 65)
}

const stakingEpochCommitteePrefix = byte(18)

type epochCommitteeMemberSnapshot struct {
	candidateID          [20]byte
	operatorAddr         [20]byte
	rewardAddr           [20]byte
	rewardAddressUpdated bool
	hasGuard             bool
	guard                candguard.Guard
}

type epochCommitteeSnapshot struct {
	epoch          uint64
	startHeight    uint64
	endHeight      uint64
	members        []epochCommitteeMemberSnapshot
	snapshotHeight uint64
}

func (m *epochCommitteeMemberSnapshot) marshal() ([]byte, error) {
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendBytes(b, m.candidateID[:])
	b = protowire.AppendTag(b, 2, protowire.BytesType)
	b = protowire.AppendBytes(b, m.operatorAddr[:])
	b = protowire.AppendTag(b, 3, protowire.BytesType)
	b = protowire.AppendBytes(b, m.rewardAddr[:])
	if m.rewardAddressUpdated {
		b = protowire.AppendTag(b, 4, protowire.VarintType)
		b = protowire.AppendVarint(b, 1)
	}
	if m.hasGuard {
		gRaw, err := m.guard.Serialize()
		if err != nil {
			return nil, err
		}
		b = protowire.AppendTag(b, 5, protowire.VarintType)
		b = protowire.AppendVarint(b, 1)
		b = protowire.AppendTag(b, 6, protowire.BytesType)
		b = protowire.AppendBytes(b, gRaw)
	}
	return b, nil
}

func (m *epochCommitteeMemberSnapshot) unmarshal(b []byte) error {
	var out epochCommitteeMemberSnapshot
	var guardRaw []byte
	var last protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num <= last || num > 6 {
			return fmt.Errorf("epoch committee member: invalid field")
		}
		last = num
		b = b[n:]
		switch num {
		case 1, 2, 3, 6:
			if typ != protowire.BytesType {
				return fmt.Errorf("epoch committee member: bad wire type")
			}
			v, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			switch num {
			case 1:
				if len(v) != 20 {
					return candguard.ErrGuardScope
				}
				copy(out.candidateID[:], v)
			case 2:
				if len(v) != 20 {
					return candguard.ErrGuardScope
				}
				copy(out.operatorAddr[:], v)
			case 3:
				if len(v) != 20 {
					return candguard.ErrGuardScope
				}
				copy(out.rewardAddr[:], v)
			case 6:
				guardRaw = bytes.Clone(v)
			}
		case 4, 5:
			if typ != protowire.VarintType {
				return fmt.Errorf("epoch committee member: bad wire type")
			}
			v, vn := protowire.ConsumeVarint(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			if v != 1 {
				return candguard.ErrGuardScope
			}
			if num == 4 {
				out.rewardAddressUpdated = true
			} else {
				out.hasGuard = true
			}
		}
	}
	if out.hasGuard != (len(guardRaw) > 0) {
		return candguard.ErrGuardScope
	}
	if out.hasGuard {
		if err := out.guard.Deserialize(guardRaw); err != nil {
			return err
		}
	}
	*m = out
	return nil
}

func (r *epochCommitteeSnapshot) serialize() ([]byte, error) {
	if r.epoch == 0 || r.startHeight > r.endHeight {
		return nil, candguard.ErrGuardScope
	}
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.VarintType)
	b = protowire.AppendVarint(b, r.epoch)
	if r.startHeight != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, r.startHeight)
	}
	if r.endHeight != 0 {
		b = protowire.AppendTag(b, 3, protowire.VarintType)
		b = protowire.AppendVarint(b, r.endHeight)
	}
	for i := range r.members {
		mb, err := r.members[i].marshal()
		if err != nil {
			return nil, err
		}
		b = protowire.AppendTag(b, 4, protowire.BytesType)
		b = protowire.AppendBytes(b, mb)
	}
	if r.snapshotHeight != 0 {
		b = protowire.AppendTag(b, 5, protowire.VarintType)
		b = protowire.AppendVarint(b, r.snapshotHeight)
	}
	return b, nil
}

func (r *epochCommitteeSnapshot) Deserialize(b []byte) error {
	orig := b
	var out epochCommitteeSnapshot
	var last protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num > 5 || (num < last) || (num == last && num != 4) {
			return fmt.Errorf("epoch committee record: invalid field")
		}
		last = num
		b = b[n:]
		switch num {
		case 1, 2, 3, 5:
			if typ != protowire.VarintType {
				return fmt.Errorf("epoch committee record: bad wire type")
			}
			v, vn := protowire.ConsumeVarint(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			switch num {
			case 1:
				out.epoch = v
			case 2:
				out.startHeight = v
			case 3:
				out.endHeight = v
			case 5:
				out.snapshotHeight = v
			}
		case 4:
			if typ != protowire.BytesType {
				return fmt.Errorf("epoch committee record: bad wire type")
			}
			v, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			var m epochCommitteeMemberSnapshot
			if err := m.unmarshal(v); err != nil {
				return err
			}
			out.members = append(out.members, m)
		}
	}
	enc, err := out.serialize()
	if err != nil {
		return err
	}
	if !bytes.Equal(orig, enc) {
		return fmt.Errorf("epoch committee record: non-canonical encoding")
	}
	*r = out
	return nil
}

var _ systemcontracts.GenericValueContainer = (*epochCommitteeSnapshot)(nil)

// Encode implements systemcontracts.GenericValueContainer (read-only snapshot).
func (r *epochCommitteeSnapshot) Encode() (systemcontracts.GenericValue, error) {
	return systemcontracts.GenericValue{}, errors.New("epoch committee snapshot is read-only")
}

// Decode implements systemcontracts.GenericValueContainer for Erigon-backed StateReaders.
func (r *epochCommitteeSnapshot) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

func readFrozenEpochCommittee(sr protocol.StateReader, epoch uint64) (*epochCommitteeSnapshot, bool, error) {
	key := binary.BigEndian.AppendUint64([]byte{stakingEpochCommitteePrefix}, epoch)
	var rec epochCommitteeSnapshot
	if _, err := sr.State(&rec, protocol.NamespaceOption(state.StakingNamespace), protocol.KeyOption(key)); err != nil {
		if errors.Is(err, state.ErrStateNotExist) {
			return nil, false, nil
		}
		return nil, true, err
	}
	return &rec, true, nil
}

func defaultGovernanceAuthFunc(backend *evmStateBackend) GovernanceAuthFunc {
	return func(c bunkernet.CallContext, r bunkernet.SchemeRecord) bool {
		if c.ReadOnly || c.To != bunkernet.AddrCipherRegistry || c.Caller != params.SystemAddress {
			return false
		}
		if !bunkernet.ValidateGovernedSchemeRecord(backend, r, true) {
			return false
		}
		// Replay guard: reject scheme IDs that are already registered.
		if _, err := bunkernet.GetScheme(backend, r.SchemeId); err == nil {
			return false
		}
		return true
	}
}

type cipherRegistryPrecompile struct {
	backend     *evmStateBackend
	tracker     *evmCallTracker
	cache       *bunkernet.SandboxCache
	authGov     GovernanceAuthFunc
	isBunkerNet bool
}

func (p *cipherRegistryPrecompile) engine() *bunkernet.CipherRegistry {
	f := p.tracker.current(bunkernet.AddrCipherRegistry)
	return &bunkernet.CipherRegistry{
		Backend:             p.backend,
		Context:             f.ctx,
		IsBunkerNet:         p.isBunkerNet,
		Cache:               p.cache,
		AuthorizeGovernance: p.authGov,
	}
}

func (p *cipherRegistryPrecompile) RequiredGas(input []byte) uint64 {
	return p.engine().RequiredGas(input)
}

func (p *cipherRegistryPrecompile) Run(input []byte) ([]byte, error) {
	f := p.tracker.current(bunkernet.AddrCipherRegistry)
	if f.op == vm.DELEGATECALL || f.op == vm.CALLCODE {
		return wrapPrecompileResult(nil, bunkernet.ErrUnauthorized)
	}
	out, err := p.engine().Run(input)
	return wrapPrecompileResult(out, err)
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
		return wrapPrecompileResult(nil, bunkernet.ErrUnauthorized)
	}
	out, err := p.engine().Run(input)
	return wrapPrecompileResult(out, err)
}

type pqVerifierPrecompile struct {
	backend     *evmStateBackend
	tracker     *evmCallTracker
	cache       *bunkernet.SandboxCache
	isBunkerNet bool
}

func (p *pqVerifierPrecompile) engine() *bunkernet.PQVerifier {
	f := p.tracker.current(bunkernet.AddrPQVerifier)
	return &bunkernet.PQVerifier{
		Backend:     p.backend,
		IsBunkerNet: p.isBunkerNet,
		Cache:       p.cache,
		Budget:      f.ctx.Budget,
		HasGasLimit: f.ctx.HasGasLimit,
		GasLimit:    f.ctx.GasLimit,
		CallGuard:   f.callGuard,
	}
}

func (p *pqVerifierPrecompile) RequiredGas(input []byte) uint64 {
	return p.engine().RequiredGas(input)
}

func (p *pqVerifierPrecompile) Run(input []byte) ([]byte, error) {
	f := p.tracker.current(bunkernet.AddrPQVerifier)
	if f.op == vm.DELEGATECALL || f.op == vm.CALLCODE {
		return wrapPrecompileResult(nil, bunkernet.ErrUnauthorized)
	}
	out, err := p.engine().Run(input)
	return wrapPrecompileResult(out, err)
}

type sandboxPrecompileWrapper struct {
	backend *evmStateBackend
	tracker *evmCallTracker
	cache   *bunkernet.SandboxCache
}

func (p *sandboxPrecompileWrapper) engine() *bunkernet.SandboxPrecompile {
	f := p.tracker.current(bunkernet.AddrSandbox)
	return &bunkernet.SandboxPrecompile{
		MaxVerifyGas: bunkernet.MaxVerifyGasForChain(p.backend.ChainID(), true),
		Cache:        p.cache,
		Budget:       f.ctx.Budget,
		HasGasLimit:  f.ctx.HasGasLimit,
		GasLimit:     f.ctx.GasLimit,
		CallGuard:    f.callGuard,
	}
}

func (p *sandboxPrecompileWrapper) RequiredGas(input []byte) uint64 {
	return p.engine().RequiredGas(input)
}

func (p *sandboxPrecompileWrapper) Run(input []byte) ([]byte, error) {
	out, err := p.engine().Run(input)
	return wrapPrecompileResult(out, err)
}

func installBunkerNetPrecompiles(ctx context.Context, evm *vm.EVM, precompiles vm.PrecompiledContracts, enableBunkerNet bool) {
	if !enableBunkerNet {
		return
	}
	var snapshotFn DelegateSnapshotFunc
	var authGov GovernanceAuthFunc
	var budget *bunkernet.SandboxBudget
	if ctx != nil {
		snapshotFn, _ = ctx.Value(delegateSnapshotCtxKey{}).(DelegateSnapshotFunc)
		authGov, _ = ctx.Value(governanceAuthCtxKey{}).(GovernanceAuthFunc)
		budget, _ = GetSandboxBudget(ctx)
	}
	backend := &evmStateBackend{evm: evm, snapshotFn: snapshotFn}
	if budget == nil {
		budget = bunkernet.NewSandboxBudget(bunkernet.MaxSandboxGasPerBlockForChain(backend.ChainID(), true))
	}
	if authGov == nil {
		authGov = defaultGovernanceAuthFunc(backend)
	}
	tracker := &evmCallTracker{budget: budget}
	tracker.install(evm)
	cache := &bunkernet.SandboxCache{}

	precompiles[bunkernet.AddrSandbox] = &sandboxPrecompileWrapper{
		backend: backend,
		tracker: tracker,
		cache:   cache,
	}
	precompiles[bunkernet.AddrCipherRegistry] = &cipherRegistryPrecompile{
		backend:     backend,
		tracker:     tracker,
		cache:       cache,
		authGov:     authGov,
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
