// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

type SchemeRecord struct {
	SchemeId         uint16
	Kind             SchemeKind
	Tier             SchemeTier
	CodeHash         [32]byte
	PubKeyMinBytes   uint32
	PubKeyMaxBytes   uint32
	SigMaxBytes      uint32
	MaxVerifyGas     uint64
	Registrant       common.Address
	RegisteredBlock  uint64
	TierUpdatedBlock uint64
	MetadataURI      string
}
type schemeState struct {
	Record          SchemeRecord
	Code            []byte
	Broken          bool
	BrokenBlock     uint64
	QuarantineNonce uint64
	CanonicalAnchor uint64
	CanonicalSeed   [32]byte
	Materialized    bool
	Promotion       *promotion
	ProposalNonce   uint64
	Canaries        []canary
	ScheduledTier   SchemeTier
	EffectiveBlock  uint64
}
type registryState struct {
	Next    uint32
	Schemes []schemeState
}

func seeded() schemeState {
	return schemeState{Record: SchemeRecord{SchemeId: SchemeSLHDSA192s, Kind: Signature, Tier: Tier2Anchor, CodeHash: crypto.Keccak256Hash([]byte("SLH-DSA-SHA2-192s")), PubKeyMinBytes: 48, PubKeyMaxBytes: 48, SigMaxBytes: 16224, MaxVerifyGas: NativeGasSLHDSA192s}}
}
func readRegistry(s StateBackend) (registryState, error) {
	var r registryState
	e := load(s, AddrCipherRegistry, "registry-v1", &r)
	if e != nil {
		return r, e
	}
	if r.Next == 0 {
		r.Next = 0x8000
		r.Schemes = append(r.Schemes, seeded())
	}
	for i := range r.Schemes {
		v := &r.Schemes[i]
		if v.EffectiveBlock != 0 && s.BlockNumber() >= v.EffectiveBlock && !v.Broken && v.Record.Tier != Tier3Quarantined {
			v.Record.Tier = v.ScheduledTier
			v.Record.TierUpdatedBlock = v.EffectiveBlock
			v.EffectiveBlock = 0
		}
	}
	return r, nil
}
func (r *registryState) find(id uint16) *schemeState {
	for i := range r.Schemes {
		if r.Schemes[i].Record.SchemeId == id {
			return &r.Schemes[i]
		}
	}
	return nil
}

// EnsureSeeded persists the native anchor. Read-only getters synthesize it instead.
func EnsureSeeded(s StateBackend) error {
	r, e := readRegistry(s)
	if e != nil {
		return e
	}
	return save(s, AddrCipherRegistry, "registry-v1", r)
}
func GetScheme(s StateBackend, id uint16) (SchemeRecord, error) {
	r, e := readRegistry(s)
	if e != nil {
		return SchemeRecord{}, e
	}
	v := r.find(id)
	if v == nil {
		return SchemeRecord{}, ErrInvalidInput
	}
	return v.Record, nil
}
func GetModuleCode(s StateBackend, id uint16) ([]byte, error) {
	r, e := readRegistry(s)
	if e != nil {
		return nil, e
	}
	v := r.find(id)
	if v == nil {
		return nil, ErrInvalidInput
	}
	return bytes.Clone(v.Code), nil
}
func SchemeBroken(s StateBackend, id uint16) bool {
	r, e := readRegistry(s)
	return e == nil && r.find(id) != nil && r.find(id).Broken
}

// CipherRegistry binds a backend and per-call context. Authorization is required
// for constitutional enactment; nil fails closed.
type CipherRegistry struct {
	Backend             StateBackend
	Context             CallContext
	IsBunkerNet         bool
	Cache               *SandboxCache
	AuthorizeGovernance func(CallContext, SchemeRecord) bool
}
type CipherRegistryPrecompile = CipherRegistry

func (p *CipherRegistry) RequiredGas(input []byte) uint64 {
	m, a, e := decodeCall(&RegistryABI, input)
	if e != nil {
		return rv64im.GasBase
	}
	gas := basePrecompileGas(m.StateMutability == "view", len(input))
	if p.Backend == nil || m.StateMutability == "view" {
		return gas
	}
	switch m.Name {
	case "proveHashCollision":
		r, err := readRegistry(p.Backend)
		if err != nil {
			return gas
		}
		s := r.find(a[0].(uint16))
		if s == nil || s.Record.Kind != Hash {
			return gas
		}
		m1, m2 := a[1].([]byte), a[2].([]byte)
		if len(m1) >= 1 && len(m1) <= 4096 && len(m2) >= 1 && len(m2) <= 4096 {
			ra := hashModuleCached(s.Record, s.Code, m1, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
			rb := hashModuleCached(s.Record, s.Code, m2, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
			gas += ra.GasUsed + rb.GasUsed
		}
	case "quarantineScheme", "vetoPromotion":
		_, _, ds, err := snapshot(p.Backend)
		if err == nil && ds[0].AuthAlgID == 0 {
			gas += 17 * 3000
		} else {
			gas += 17 * NativeGasSLHDSA192s
		}
	case "registerDelegateCanaryKey":
		r, err := readRegistry(p.Backend)
		if err != nil {
			return gas
		}
		s := r.find(a[0].(uint16))
		if s != nil {
			gas += 4 * min(s.Record.MaxVerifyGas, MaxVerifyGasForChain(p.Backend.ChainID(), p.IsBunkerNet))
			if s.Record.SchemeId == SchemeSLHDSA192s {
				gas -= 4*min(s.Record.MaxVerifyGas, MaxVerifyGasForChain(p.Backend.ChainID(), p.IsBunkerNet)) - 4*NativeGasSLHDSA192s
			}
		}
	case "revealCanaryBreak":
		r, err := readRegistry(p.Backend)
		if err != nil {
			return gas
		}
		if s := r.find(a[0].(uint16)); s != nil {
			gas += s.Record.MaxVerifyGas
		}
	}
	return gas
}
func (p *CipherRegistry) Run(input []byte) ([]byte, error) {
	m, a, e := decodeCall(&RegistryABI, input)
	if e != nil {
		return nil, e
	}
	if p.Context.To != AddrCipherRegistry {
		return nil, ErrInvalidInput
	}
	if p.Context.ReadOnly && m.StateMutability != "view" {
		return nil, ErrReadOnly
	}
	val := value(p.Context)
	if checked(val) != nil || (m.StateMutability != "payable" && val.Sign() != 0) {
		return nil, ErrInvalidInput
	}
	t, e := newTransition(p.Backend, p.Context)
	if e != nil {
		return nil, e
	}
	t.isBunkerNet = p.IsBunkerNet
	t.cache = p.Cache
	var out []any
	switch m.Name {
	case "finalizedBlock":
		out = []any{p.Backend.FinalizedHeight()}
	case "getScheme":
		v := t.r.find(a[0].(uint16))
		if v == nil {
			return nil, ErrInvalidInput
		}
		out = []any{v.Record}
	case "getModuleCode":
		v := t.r.find(a[0].(uint16))
		if v == nil {
			return nil, ErrInvalidInput
		}
		out = []any{v.Code}
	case "registerArenaScheme":
		if p.Backend.ChainID() == MainnetEVMChainID || (!p.IsBunkerNet && p.Backend.ChainID() != BunkerNetEVMChainID) || t.r.Next > 65535 {
			return nil, ErrUnauthorized
		}
		rec := SchemeRecord{SchemeId: uint16(t.r.Next), Kind: SchemeKind(a[0].(uint8)), Tier: Tier0Shadow, PubKeyMinBytes: a[2].(uint32), PubKeyMaxBytes: a[3].(uint32), SigMaxBytes: a[4].(uint32), MaxVerifyGas: a[5].(uint64), Registrant: p.Context.Caller, RegisteredBlock: p.Backend.BlockNumber(), TierUpdatedBlock: p.Backend.BlockNumber(), MetadataURI: a[6].(string)}
		if e = t.register(rec, a[1].([]byte), p.IsBunkerNet); e != nil {
			return nil, e
		}
		t.r.Next++
		out = []any{rec.SchemeId}
	case "enactGovernedScheme":
		rec := SchemeRecord{SchemeId: a[0].(uint16), Kind: SchemeKind(a[1].(uint8)), Tier: SchemeTier(a[2].(uint8)), PubKeyMinBytes: a[4].(uint32), PubKeyMaxBytes: a[5].(uint32), SigMaxBytes: a[6].(uint32), MaxVerifyGas: a[7].(uint64), Registrant: p.Context.Caller, RegisteredBlock: p.Backend.BlockNumber(), TierUpdatedBlock: a[8].(uint64), MetadataURI: a[9].(string)}
		rec.CodeHash = crypto.Keccak256Hash(a[3].([]byte))
		if rec.SchemeId < 0x100 || rec.SchemeId >= 0x8000 || (rec.Tier != Tier2Anchor && rec.Tier != Tier0Shadow) || rec.TierUpdatedBlock < p.Backend.BlockNumber() || p.AuthorizeGovernance == nil || !p.AuthorizeGovernance(p.Context, rec) {
			return nil, ErrUnauthorized
		}
		target, effective := rec.Tier, rec.TierUpdatedBlock
		if effective > p.Backend.BlockNumber() {
			rec.Tier = Tier0Shadow
			rec.TierUpdatedBlock = p.Backend.BlockNumber()
		}
		if e = t.register(rec, a[3].([]byte), p.IsBunkerNet); e != nil {
			return nil, e
		}
		if effective > p.Backend.BlockNumber() {
			entry := t.r.find(rec.SchemeId)
			entry.ScheduledTier = target
			entry.EffectiveBlock = effective
		}
	case "proveHashCollision":
		s := t.r.find(a[0].(uint16))
		if s == nil || s.Record.Kind != Hash || !collisionCached(s.Record, s.Code, a[1].([]byte), a[2].([]byte), p.Backend.ChainID(), p.IsBunkerNet, p.Cache) {
			return nil, ErrInvalidInput
		}
		e = t.markBroken(s, true, p.Context.Caller, 0)
	case "quarantineScheme":
		e = t.quarantine(a)
	case "reserveCanonicalPreimage":
		s := t.r.find(a[0].(uint16))
		if s == nil || s.Record.Kind != Hash || s.CanonicalAnchor != 0 || s.Record.Tier == Tier3Quarantined || p.Backend.BlockNumber() <= s.Record.RegisteredBlock {
			return nil, ErrInvalidInput
		}
		s.CanonicalAnchor, e = addHeight(p.Backend.BlockNumber(), AnchorDelayBlocks)
		out = []any{s.CanonicalAnchor}
	case "materializeCanonicalPreimage":
		s := t.r.find(a[0].(uint16))
		if s == nil || s.CanonicalAnchor == 0 {
			return nil, ErrInvalidInput
		}
		if !s.Materialized {
			if e = anchorValid(p.Backend, s.CanonicalAnchor, s.Record.RegisteredBlock); e != nil {
				return nil, e
			}
			h := p.Backend.BlockHash(s.CanonicalAnchor)
			s.CanonicalSeed = digest([]byte("IoTeX-IIP67-CanonPreimage-v4"), h[:], u64(p.Backend.ChainID()), AddrCipherRegistry[:], u16(s.Record.SchemeId), s.Record.CodeHash[:])
			s.Materialized = true
		}
		out = []any{s.CanonicalSeed}
	case "registerDelegateCanaryKey":
		e = t.registerCanary(a[0].(uint16), a[1].([]byte))
	case "revealCanaryBreak":
		e = t.canaryBreak(a[0].(uint16), a[1].([]byte))
	case "proposePromotion":
		e = t.propose(a[0].(uint16), SchemeTier(a[1].(uint8)), a[2].([32]byte))
	case "vetoPromotion":
		e = t.veto(a[0].(uint16), a[1].([]byte))
	case "finalizePromotion":
		e = t.finalize(a[0].(uint16), false)
	case "expirePromotion":
		e = t.finalize(a[0].(uint16), true)
	default:
		return nil, ErrInvalidInput
	}
	if e != nil {
		return nil, e
	}
	b, e := m.Outputs.Pack(out...)
	if e != nil {
		return nil, e
	}
	if m.StateMutability != "view" {
		e = t.commit()
	}
	return b, e
}
func (t *transition) register(r SchemeRecord, code []byte, isBunkerNet bool) error {
	if t.r.find(r.SchemeId) != nil || (r.Kind != Signature && r.Kind != Hash) || rv64im.ValidateCode(code) != nil || r.MaxVerifyGas < rv64im.SetupGas(len(code), rv64im.MaxSandboxInputBytes) || r.MaxVerifyGas > MaxVerifyGasForChain(t.s.ChainID(), isBunkerNet) || len(r.MetadataURI) > 4096 {
		return ErrInvalidInput
	}
	if r.Kind == Signature && (r.PubKeyMinBytes == 0 || r.PubKeyMinBytes > r.PubKeyMaxBytes || r.SigMaxBytes == 0 || uint64(r.PubKeyMaxBytes)+uint64(r.SigMaxBytes)+64 > rv64im.MaxSandboxInputBytes) {
		return ErrInvalidInput
	}
	if r.Kind == Hash && (r.PubKeyMinBytes != 0 || r.PubKeyMaxBytes != 0 || r.SigMaxBytes != 0) {
		return ErrInvalidInput
	}
	r.CodeHash = crypto.Keccak256Hash(code)
	t.r.Schemes = append(t.r.Schemes, schemeState{Record: r, Code: bytes.Clone(code)})
	t.event(AddrCipherRegistry, "SchemeRegistered(uint16,uint8,uint8,bytes32,address)", []common.Hash{EncodeUint64(uint64(r.SchemeId)), r.CodeHash, EncodeAddress(r.Registrant)}, arguments("uint8", "uint8"), uint8(r.Kind), uint8(r.Tier))
	return nil
}
func digest(parts ...[]byte) [32]byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	var d [32]byte
	copy(d[:], h.Sum(nil))
	return d
}
func hashModule(r SchemeRecord, code, input []byte, chain uint64, isBunkerNet bool) rv64im.Result {
	return hashModuleCached(r, code, input, chain, isBunkerNet, nil)
}
func hashModuleCached(r SchemeRecord, code, input []byte, chain uint64, isBunkerNet bool, cache *SandboxCache) rv64im.Result {
	f, e := rv64im.EncodeInputFrame(rv64im.SelectorHash, nil, input, nil)
	if e != nil {
		return rv64im.Result{Trap: e}
	}
	return cache.Execute(code, f, min(r.MaxVerifyGas, MaxVerifyGasForChain(chain, isBunkerNet)))
}
func collision(r SchemeRecord, code, m1, m2 []byte, chain uint64, isBunkerNet bool) bool {
	return collisionCached(r, code, m1, m2, chain, isBunkerNet, nil)
}
func collisionCached(r SchemeRecord, code, m1, m2 []byte, chain uint64, isBunkerNet bool, cache *SandboxCache) bool {
	if len(m1) < 1 || len(m2) < 1 || len(m1) > 4096 || len(m2) > 4096 || crypto.Keccak256Hash(m1) == crypto.Keccak256Hash(m2) {
		return false
	}
	a := hashModuleCached(r, code, m1, chain, isBunkerNet, cache)
	b := hashModuleCached(r, code, m2, chain, isBunkerNet, cache)
	return a.Success && b.Success && a.Output == b.Output
}
func (t *transition) quarantineTier(s *schemeState, automatic bool) error {
	if s.Record.Tier == Tier3Quarantined {
		return nil
	}
	if s.Record.Tier == Tier2Anchor {
		n := 0
		for i := range t.r.Schemes {
			r := &t.r.Schemes[i]
			if r.Record.SchemeId != s.Record.SchemeId && !r.Broken && r.Record.Tier == Tier2Anchor && r.Record.RegisteredBlock <= t.s.BlockNumber() {
				n++
			}
		}
		if n == 0 {
			if !automatic {
				return ErrInvalidInput
			}
			t.event(AddrCipherRegistry, "CriticalAnchorBreakAlert(uint16)", []common.Hash{EncodeUint64(uint64(s.Record.SchemeId))}, nil)
			return nil
		}
	}
	old := s.Record.Tier
	s.Record.Tier = Tier3Quarantined
	s.Record.TierUpdatedBlock = t.s.BlockNumber()
	t.event(AddrCipherRegistry, "SchemeTierChanged(uint16,uint8,uint8,uint64)", []common.Hash{EncodeUint64(uint64(s.Record.SchemeId))}, arguments("uint8", "uint8", "uint64"), uint8(old), uint8(s.Record.Tier), t.s.BlockNumber())
	return nil
}
func (t *transition) markBroken(s *schemeState, wide bool, winner common.Address, lock uint64) error {
	if !s.Broken {
		s.Broken = true
		s.BrokenBlock = t.s.BlockNumber()
	}
	if wide {
		if e := t.quarantineTier(s, true); e != nil {
			return e
		}
	}
	if s.Promotion != nil && !s.Promotion.Resolved {
		p := s.Promotion
		p.Cancelled = true
		if wide {
			p.Resolved = true
			t.l.PBond.Sub(t.l.PBond, p.Bond)
			t.award(winner, p.Bond, lock)
		}
	}
	return nil
}

// MarkSchemeBrokenAndQuarantine records scheme-wide evidence atomically with
// the caller's enclosing state transaction.
func MarkSchemeBrokenAndQuarantine(s StateBackend, id uint16, winner common.Address) error {
	t, e := newTransition(s, CallContext{Caller: winner, To: AddrCipherRegistry})
	if e != nil {
		return e
	}
	v := t.r.find(id)
	if v == nil {
		return ErrInvalidInput
	}
	if e = t.markBroken(v, true, winner, 0); e != nil {
		return e
	}
	return t.commit()
}

// QuarantineDigest returns the exact IIP-67 v3 signing transcript digest.
func QuarantineDigest(chain uint64, r SchemeRecord, epoch uint64, set [32]byte, nonce, deadline uint64, reason [32]byte) [32]byte {
	return digest([]byte("IoTeX-IIP67-Quarantine-v3"), u64(chain), AddrCipherRegistry[:], u16(r.SchemeId), r.CodeHash[:], u64(epoch), set[:], u64(nonce), u64(deadline), reason[:])
}
func snapshot(s StateBackend) (uint64, [32]byte, [24]DelegateKeyInfo, error) {
	epoch, set, ds, ok := s.ActiveDelegateSnapshot()
	if !ok {
		return 0, set, ds, ErrUnauthorized
	}
	b := append([]byte("IoTeX-IIP66-EpochValidatorSet-v1"), u64(epoch)...)
	b = append(b, 24)
	for i, d := range ds {
		if d.OperatorAddr == (common.Address{}) {
			return 0, set, ds, ErrUnauthorized
		}
		for j := 0; j < i; j++ {
			if ds[j].OperatorAddr == d.OperatorAddr {
				return 0, set, ds, ErrUnauthorized
			}
		}
		if (d.AuthAlgID == 0 && len(d.AuthPubKey) != 65) || (d.AuthAlgID == SchemeSLHDSA192s && len(d.AuthPubKey) != 48) || (d.AuthAlgID != 0 && d.AuthAlgID != SchemeSLHDSA192s) {
			return 0, set, ds, ErrUnauthorized
		}
		h := crypto.Keccak256Hash(d.AuthPubKey)
		b = append(b, byte(i))
		b = append(b, d.OperatorAddr[:]...)
		b = append(b, u16(d.AuthAlgID)...)
		b = append(b, h[:]...)
	}
	if crypto.Keccak256Hash(b) != set {
		return 0, set, ds, ErrUnauthorized
	}
	return epoch, set, ds, nil
}

// Delegate signatures are one-byte snapshot slot followed by canonical signature.
func verifyQuorum(s StateBackend, d [32]byte, sigs [][]byte) error {
	_, _, ds, e := snapshot(s)
	if e != nil {
		return e
	}
	if len(sigs) < CircuitBreakerQuorum || len(sigs) > 24 {
		return ErrUnauthorized
	}
	var seen [24]bool
	for _, v := range sigs {
		if len(v) < 2 || v[0] >= 24 || seen[v[0]] {
			return ErrUnauthorized
		}
		slot := v[0]
		seen[slot] = true
		k := ds[slot]
		sig := v[1:]
		switch k.AuthAlgID {
		case SchemeSLHDSA192s:
			pk, e := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, k.AuthPubKey)
			if e != nil || !pk.Verify([]byte("IoTeX-PQ-Quarantine-v1"), d[:], sig) {
				return ErrUnauthorized
			}
		case 0:
			if len(sig) != 65 || sig[64] < 27 || sig[64] > 28 || !crypto.ValidateSignatureValues(sig[64]-27, new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:64]), true) {
				return ErrUnauthorized
			}
			v := bytes.Clone(sig)
			v[64] -= 27
			h := crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), d[:])
			pk, e := crypto.SigToPub(h, v)
			if e != nil || crypto.PubkeyToAddress(*pk) != k.OperatorAddr || !bytes.Equal(crypto.FromECDSAPub(pk), k.AuthPubKey) {
				return ErrUnauthorized
			}
		default:
			return ErrUnauthorized
		}
	}
	return nil
}
func (t *transition) quarantine(a []any) error {
	s := t.r.find(a[0].(uint16))
	if s == nil || s.Record.Tier == Tier3Quarantined {
		return ErrInvalidInput
	}
	epoch, set, _, e := snapshot(t.s)
	if e != nil {
		return e
	}
	if epoch != a[1].(uint64) || set != a[2].([32]byte) || s.QuarantineNonce != a[3].(uint64) || t.s.BlockNumber() > a[4].(uint64) {
		return ErrUnauthorized
	}
	d := QuarantineDigest(t.s.ChainID(), s.Record, epoch, set, s.QuarantineNonce, a[4].(uint64), a[5].([32]byte))
	if e = verifyQuorum(t.s, d, a[6].([][]byte)); e != nil {
		return e
	}
	if s.QuarantineNonce == ^uint64(0) {
		return ErrOverflow
	}
	if e = t.quarantineTier(s, false); e != nil {
		return e
	}
	s.QuarantineNonce++
	if s.Promotion != nil {
		s.Promotion.Cancelled = true
	}
	return nil
}
func anchorValid(s StateBackend, anchor, registered uint64) error {
	delay, e := addHeight(registered, 24)
	if e != nil {
		return e
	}
	h := s.BlockNumber()
	if anchor < delay || h <= anchor || h-anchor > 256 || anchor > s.FinalizedHeight() || s.BlockHash(anchor) == (common.Hash{}) {
		return fmt.Errorf("%w: anchor", ErrInvalidInput)
	}
	return nil
}
