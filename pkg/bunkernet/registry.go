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
	"strings"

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

type schemeMeta struct {
	Record          SchemeRecord
	Broken          bool
	BrokenBlock     uint64
	QuarantineNonce uint64
	CanonicalAnchor uint64
	CanonicalSeed   [32]byte
	Materialized    bool
	Promotion       *promotion
	ProposalNonce   uint64
	ScheduledTier   SchemeTier
	EffectiveBlock  uint64
}

func seededMeta() *schemeMeta {
	return &schemeMeta{
		Record: SchemeRecord{
			SchemeId:       SchemeSLHDSA192s,
			Kind:           Signature,
			Tier:           Tier2Anchor,
			CodeHash:       crypto.Keccak256Hash([]byte("SLH-DSA-SHA2-192s")),
			PubKeyMinBytes: 48,
			PubKeyMaxBytes: 48,
			SigMaxBytes:    16224,
			MaxVerifyGas:   NativeGasSLHDSA192s,
		},
	}
}

func applyEffectiveTier(v *schemeMeta, blockNum uint64) {
	if v != nil && v.EffectiveBlock != 0 && blockNum >= v.EffectiveBlock && !v.Broken && v.Record.Tier != Tier3Quarantined {
		v.Record.Tier = v.ScheduledTier
		v.Record.TierUpdatedBlock = v.EffectiveBlock
		v.EffectiveBlock = 0
	}
}

func loadScheme(s StateBackend, id uint16) (*schemeMeta, error) {
	if s == nil {
		return nil, ErrInvalidInput
	}
	var out schemeMeta
	found, e := loadKey(s, AddrCipherRegistry, keyScheme(id), maxRecordBytes, &out)
	if e != nil {
		return nil, e
	}
	if !found {
		if id == SchemeSLHDSA192s {
			return seededMeta(), nil
		}
		return nil, nil
	}
	applyEffectiveTier(&out, s.BlockNumber())
	return &out, nil
}

func loadModuleCode(s StateBackend, id uint16) ([]byte, error) {
	if s == nil {
		return nil, ErrInvalidInput
	}
	return ReadBytes(s, AddrCipherRegistry, keyCode(id), rv64im.MaxModuleBytes)
}

// EnsureSeeded persists the native anchor. Read-only getters synthesize it instead.
func EnsureSeeded(s StateBackend) error {
	if s == nil {
		return ErrInvalidInput
	}
	if DecodeUint64(s.GetState(AddrCipherRegistry, keyRegNext)) == 0 {
		s.SetState(AddrCipherRegistry, keyRegNext, EncodeUint64(0x8000))
	}
	var existing schemeMeta
	found, e := loadKey(s, AddrCipherRegistry, keyScheme(SchemeSLHDSA192s), maxRecordBytes, &existing)
	if e != nil {
		return e
	}
	if !found {
		if e := saveKey(s, AddrCipherRegistry, keyScheme(SchemeSLHDSA192s), seededMeta()); e != nil {
			return e
		}
	}
	if DecodeUint64(s.GetState(AddrCipherRegistry, keyAnchorCount)) == 0 {
		s.SetState(AddrCipherRegistry, keyAnchorCount, EncodeUint64(1))
		s.SetState(AddrCipherRegistry, keyAnchorIdx(0), EncodeUint64(uint64(SchemeSLHDSA192s)))
	}
	return nil
}

func GetScheme(s StateBackend, id uint16) (SchemeRecord, error) {
	v, e := loadScheme(s, id)
	if e != nil {
		return SchemeRecord{}, e
	}
	if v == nil {
		return SchemeRecord{}, ErrInvalidInput
	}
	return v.Record, nil
}

func GetModuleCode(s StateBackend, id uint16) ([]byte, error) {
	v, e := loadScheme(s, id)
	if e != nil {
		return nil, e
	}
	if v == nil {
		return nil, ErrInvalidInput
	}
	if v.Record.SchemeId == SchemeSLHDSA192s {
		return nil, nil
	}
	code, e := loadModuleCode(s, id)
	if e != nil {
		return nil, e
	}
	return bytes.Clone(code), nil
}

func SchemeBroken(s StateBackend, id uint16) bool {
	v, e := loadScheme(s, id)
	return e == nil && v != nil && v.Broken
}

// CipherRegistry binds a backend and per-call context. Authorization is required
// for constitutional enactment; nil fails closed.
type CipherRegistry struct {
	Backend             StateBackend
	Context             CallContext
	IsBunkerNet         bool
	Cache               *SandboxCache
	AuthorizeGovernance func(CallContext, SchemeRecord) bool
	localGuard          SandboxCallGuard
}

func (*CipherRegistry) Name() string { return "bunkernet-cipher-registry" }

type CipherRegistryPrecompile = CipherRegistry

func (p *CipherRegistry) guard() *SandboxCallGuard {
	if p.Context.CallGuard != nil {
		return p.Context.CallGuard
	}
	return &p.localGuard
}

func (p *CipherRegistry) RequiredGas(input []byte) uint64 {
	minAdmission, admErr := checkPrecompileInputGas(p.Context.HasGasLimit, p.Context.GasLimit, len(input))
	if admErr != nil {
		return minAdmission
	}
	if len(input) < 4 {
		return rv64im.GasBase
	}
	m, a, e := decodeCall(&RegistryABI, input)
	if e != nil {
		return minAdmission
	}
	gas := basePrecompileGas(m.StateMutability == "view", len(input))
	if p.Backend != nil {
		switch m.Name {
		case "proposePromotion", "finalizePromotion", "expirePromotion":
			gas += activeQualifiedVaultCount(p.Backend, a[0].(uint16)) * exposureVaultReadGas
		case "registerPubKey":
			gas += registerPubKeyGas(p.Backend, a[0].(uint16), a[1].([]byte))
		case "getPubKey", "verifyByKeyId":
			gas += pubKeyLoadGasFor(p.Backend, a[0].([32]byte))
		case "getPubKeyInfo":
			gas += GasPubKeyLoadBase
		}
	}
	if p.Context.HasGasLimit && p.Context.GasLimit < gas {
		return gas
	}
	g := p.guard()
	lim := g.beginRequiredGas(p.Context.Budget, input, p.Context.HasGasLimit, p.Context.GasLimit, gas)
	if p.Backend != nil && m.Name == "verifyByKeyId" {
		r := p.verifyByKeyId(lim, a[0].([32]byte), a[1].([32]byte), a[2].([]byte))
		gas += r.GasUsed
		if lim.callExhausted {
			gas = p.Context.GasLimit + 1
		}
		g.endRequiredGas(lim, gas)
		return gas
	}
	if p.Backend == nil || m.StateMutability == "view" {
		g.endRequiredGas(lim, gas)
		return gas
	}
	switch m.Name {
	case "proveHashCollision":
		if p.Context.CallDepth != 0 {
			break
		}
		lim.breakLane = true
		id := a[0].(uint16)
		m1, m2 := a[1].([]byte), a[2].([]byte)
		if len(m1) < 1 || len(m1) > 4096 || len(m2) < 1 || len(m2) > 4096 || crypto.Keccak256Hash(m1) == crypto.Keccak256Hash(m2) {
			break
		}
		s, err := loadScheme(p.Backend, id)
		if err != nil || s == nil || s.Record.Kind != Hash {
			break
		}
		minFrame := max(rv64im.SetupGas(4, 32+len(m1)), uint64(rv64im.GasBase))
		if !lim.canAffordFixed(minFrame) {
			gas += minFrame
			break
		}
		code, err := loadModuleCode(p.Backend, id)
		if err != nil || len(code) == 0 {
			break
		}
		ra := hashModuleMetered(lim, s.Record, code, m1, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
		gas += ra.GasUsed
		if !lim.callExhausted && lim.budgetErr == nil {
			rb := hashModuleMetered(lim, s.Record, code, m2, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
			gas += rb.GasUsed
		}
	case "quarantineScheme", "vetoPromotion", "enactGovernedSchemeByQuorum":
		var sigs [][]byte
		switch m.Name {
		case "quarantineScheme":
			sigs = a[6].([][]byte)
		case "enactGovernedSchemeByQuorum":
			sigs = a[13].([][]byte)
		default:
			if args, err := unpack(vetoArgs, a[1].([]byte)); err == nil {
				sigs = args[5].([][]byte)
			}
		}
		_, _, ds, err := snapshot(p.Backend)
		extra, slhCost := quorumGasEstimate(ds, err == nil, sigs)
		if !lim.canAffordFixed(extra) {
			gas += extra
			break
		}
		_ = lim.consumeFixed(slhCost)
		gas += extra
	case "registerDelegateCanaryKey":
		args, err := unpack(canaryRegistrationArgs, a[1].([]byte))
		if err != nil || args[0].(uint8) != 1 || args[1].(uint8) != 1 {
			break
		}
		id := a[0].(uint16)
		s, err := loadScheme(p.Backend, id)
		if err != nil || s == nil || s.Record.Kind != Signature || s.Record.Tier == Tier3Quarantined {
			break
		}
		key, sa, sb := args[4].([]byte), args[6].([]byte), args[7].([]byte)
		anchor := args[5].(uint64)
		if len(key) < int(s.Record.PubKeyMinBytes) || len(key) > int(s.Record.PubKeyMaxBytes) ||
			len(sa) == 0 || len(sa) > int(s.Record.SigMaxBytes) || len(sb) == 0 || len(sb) > int(s.Record.SigMaxBytes) {
			break
		}
		if err := anchorValid(p.Backend, anchor, s.Record.RegisteredBlock); err != nil {
			break
		}
		var code []byte
		if s.Record.SchemeId >= 0x100 {
			minFrame := max(rv64im.SetupGas(4, 32+len(key)+32+len(sa)), uint64(rv64im.GasBase))
			if !lim.canAffordFixed(minFrame) {
				gas += minFrame
				break
			}
			code, err = loadModuleCode(p.Backend, id)
			if err != nil || len(code) == 0 {
				break
			}
		} else if !lim.canAffordFixed(NativeGasSLHDSA192s) {
			gas += NativeGasSLHDSA192s
			break
		}
		_, gUsed := selfTestsMetered(lim, p.Backend, s.Record, code, key, sa, sb, anchor, p.IsBunkerNet, p.Cache)
		gas += gUsed
	case "revealCanaryBreak":
		args, err := unpack(canaryProofArgs, a[1].([]byte))
		if err != nil || args[0].(uint8) != 1 || args[1].(uint8) != 1 {
			break
		}
		id := a[0].(uint16)
		s, err := loadScheme(p.Backend, id)
		if err != nil || s == nil || s.Record.Kind != Signature {
			break
		}
		epoch, set, _, err := snapshot(p.Backend)
		if err != nil || args[2].(uint64) != epoch {
			break
		}
		slot := args[3].(uint64)
		commitID := args[4].(uint64)
		salt := args[6].([32]byte)
		proof := args[7].([]byte)
		if args[5].([32]byte) != ([32]byte{}) || len(proof) == 0 || len(proof) > int(s.Record.SigMaxBytes) {
			break
		}
		var c canary
		found, err := loadKey(p.Backend, AddrCipherRegistry, keyCanary(id, epoch, slot), maxRecordBytes, &c)
		if err != nil || !found || !c.Ready || c.Broken || c.SetHash != set {
			break
		}
		b, _ := findCommit(&c.Slots, commitID)
		target := CanaryTarget(p.Backend.ChainID(), s.Record, epoch, set, c.Slot, p.Context.Caller)
		now := p.Backend.BlockNumber()
		if b == nil || b.Owner != p.Context.Caller || now < b.Block || now-b.Block < MinRevealBlocks || now-b.Block > MaxRevealBlocks ||
			b.Hash != CanaryCommit(target, salt, proof) || target == c.TestA || target == c.TestB {
			break
		}
		var code []byte
		if s.Record.SchemeId >= 0x100 {
			minFrame := max(rv64im.SetupGas(4, 32+len(c.Key)+32+len(proof)), uint64(rv64im.GasBase))
			if !lim.canAffordFixed(minFrame) {
				gas += minFrame
				break
			}
			code, err = loadModuleCode(p.Backend, id)
			if err != nil || len(code) == 0 {
				break
			}
		} else if !lim.canAffordFixed(NativeGasSLHDSA192s) {
			gas += NativeGasSLHDSA192s
			break
		}
		r := verifySignatureMetered(lim, s.Record, code, c.Key, target[:], proof, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
		gas += r.GasUsed
	}
	if lim.callExhausted {
		gas = p.Context.GasLimit + 1
	}
	g.endRequiredGas(lim, gas)
	return gas
}

func quorumGasEstimate(ds [24]DelegateKeyInfo, snapshotOK bool, sigs [][]byte) (total uint64, slhCost uint64) {
	if !snapshotOK {
		return 17 * NativeGasSLHDSA192s, 17 * NativeGasSLHDSA192s
	}
	if len(sigs) < CircuitBreakerQuorum || len(sigs) > ActiveDelegateCount {
		return 17 * 3000, 0
	}
	var seen [24]bool
	for _, v := range sigs {
		if len(v) < 2 || v[0] >= 24 || seen[v[0]] || ds[v[0]].OperatorAddr == (common.Address{}) {
			return max(total, 3000), slhCost
		}
		seen[v[0]] = true
		switch ds[v[0]].AuthAlgID {
		case SchemeSLHDSA192s:
			total += NativeGasSLHDSA192s
			slhCost += NativeGasSLHDSA192s
		case 0:
			total += 3000
		default:
			total += 3000
		}
	}
	return total, slhCost
}

func (p *CipherRegistry) Run(input []byte) ([]byte, error) {
	if _, admErr := checkPrecompileInputGas(p.Context.HasGasLimit, p.Context.GasLimit, len(input)); admErr != nil {
		return nil, admErr
	}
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
	baseGas := basePrecompileGas(m.StateMutability == "view", len(input))
	if p.Context.HasGasLimit && p.Context.GasLimit < baseGas {
		return nil, rv64im.ErrOutOfGas
	}
	lim, preErr := p.guard().beginRun(p.Context.Budget, input, p.Context.HasGasLimit, p.Context.GasLimit)
	if preErr != nil {
		return nil, preErr
	}
	if lim.hasLimit {
		if lim.remainingCall >= baseGas {
			lim.remainingCall -= baseGas
		} else {
			lim.remainingCall = 0
		}
	}
	t, e := newTransition(p.Backend, p.Context)
	if e != nil {
		return nil, e
	}
	t.isBunkerNet = p.IsBunkerNet
	t.cache = p.Cache
	t.limiter = lim
	var out []any
	switch m.Name {
	case "finalizedBlock":
		out = []any{p.Backend.FinalizedHeight()}
	case "getScheme":
		v, err := t.findScheme(a[0].(uint16))
		if err != nil || v == nil {
			return nil, ErrInvalidInput
		}
		out = []any{v.Record}
	case "getModuleCode":
		v, err := t.findScheme(a[0].(uint16))
		if err != nil || v == nil {
			return nil, ErrInvalidInput
		}
		if v.Record.SchemeId == SchemeSLHDSA192s {
			out = []any{[]byte(nil)}
		} else {
			code, err := t.loadCode(v.Record.SchemeId)
			if err != nil {
				return nil, err
			}
			out = []any{bytes.Clone(code)}
		}
	case "registerPubKey":
		id, err := t.registerPubKey(a[0].(uint16), a[1].([]byte))
		if err != nil {
			return nil, err
		}
		out = []any{[32]byte(id)}
	case "getPubKey":
		rec, pk, err := GetPubKey(p.Backend, a[0].([32]byte))
		if err != nil {
			return nil, ErrInvalidInput
		}
		out = []any{rec.SchemeId, pk}
	case "getPubKeyInfo":
		rec, found, err := GetPubKeyRecord(p.Backend, a[0].([32]byte))
		if err != nil || !found {
			return nil, ErrInvalidInput
		}
		out = []any{rec.SchemeId, rec.Length, rec.RegisteredBlock}
	case "verifyByKeyId":
		keyId := common.Hash(a[0].([32]byte))
		if lim.hasLimit {
			lim.remainingCall -= min(lim.remainingCall, pubKeyLoadGasFor(p.Backend, keyId))
		}
		r := p.verifyByKeyId(lim, keyId, a[1].([32]byte), a[2].([]byte))
		if r.Trap != nil {
			return nil, r.Trap
		}
		if !r.Success {
			return nil, ErrInvalidInput
		}
		out = []any{r.Valid}
	case "registerArenaScheme":
		next := t.ensureRegNext()
		if p.Backend.ChainID() == MainnetEVMChainID || (!p.IsBunkerNet && p.Backend.ChainID() != BunkerNetEVMChainID) || next > 65535 {
			return nil, ErrUnauthorized
		}
		code := a[1].([]byte)
		if len(code) > rv64im.MaxModuleBytesSingleTx {
			return nil, ErrInvalidInput
		}
		rec := SchemeRecord{
			SchemeId:         uint16(next),
			Kind:             SchemeKind(a[0].(uint8)),
			Tier:             Tier0Shadow,
			PubKeyMinBytes:   a[2].(uint32),
			PubKeyMaxBytes:   a[3].(uint32),
			SigMaxBytes:      a[4].(uint32),
			MaxVerifyGas:     a[5].(uint64),
			Registrant:       p.Context.Caller,
			RegisteredBlock:  p.Backend.BlockNumber(),
			TierUpdatedBlock: p.Backend.BlockNumber(),
			MetadataURI:      a[6].(string),
		}
		if e = t.register(rec, code, p.IsBunkerNet); e != nil {
			return nil, e
		}
		t.regNext = next + 1
		t.regNextDirty = true
		out = []any{rec.SchemeId}
	case "enactGovernedScheme":
		rec := SchemeRecord{
			SchemeId:         a[0].(uint16),
			Kind:             SchemeKind(a[1].(uint8)),
			Tier:             SchemeTier(a[2].(uint8)),
			PubKeyMinBytes:   a[4].(uint32),
			PubKeyMaxBytes:   a[5].(uint32),
			SigMaxBytes:      a[6].(uint32),
			MaxVerifyGas:     a[7].(uint64),
			Registrant:       p.Context.Caller,
			RegisteredBlock:  p.Backend.BlockNumber(),
			TierUpdatedBlock: a[8].(uint64),
			MetadataURI:      a[9].(string),
		}
		code := a[3].([]byte)
		rec.CodeHash = crypto.Keccak256Hash(code)
		if rec.SchemeId < 0x100 || rec.SchemeId >= 0x8000 || (rec.Tier != Tier2Anchor && rec.Tier != Tier0Shadow) ||
			rec.TierUpdatedBlock < p.Backend.BlockNumber() || p.AuthorizeGovernance == nil || !p.AuthorizeGovernance(p.Context, rec) {
			return nil, ErrUnauthorized
		}
		e = t.enactScheme(rec, code, p.IsBunkerNet)
	case "enactGovernedSchemeByQuorum":
		rec := SchemeRecord{
			SchemeId:         a[0].(uint16),
			Kind:             SchemeKind(a[1].(uint8)),
			Tier:             SchemeTier(a[2].(uint8)),
			PubKeyMinBytes:   a[4].(uint32),
			PubKeyMaxBytes:   a[5].(uint32),
			SigMaxBytes:      a[6].(uint32),
			MaxVerifyGas:     a[7].(uint64),
			Registrant:       p.Context.Caller,
			RegisteredBlock:  p.Backend.BlockNumber(),
			TierUpdatedBlock: a[8].(uint64),
			MetadataURI:      a[9].(string),
		}
		code := a[3].([]byte)
		rec.CodeHash = crypto.Keccak256Hash(code)
		allowBunkerNetGas := p.IsBunkerNet || p.Backend.ChainID() == BunkerNetEVMChainID
		if len(code) == 0 || !ValidateGovernedSchemeRecord(p.Backend, rec, allowBunkerNetGas) {
			return nil, ErrUnauthorized
		}
		epoch, set, _, snapErr := t.snapshotAndFreeze()
		if snapErr != nil {
			return nil, snapErr
		}
		reqEpoch := a[10].(uint64)
		reqSet := a[11].([32]byte)
		deadline := a[12].(uint64)
		if reqEpoch != epoch || reqSet != set || p.Backend.BlockNumber() > deadline {
			return nil, ErrUnauthorized
		}
		d := GovernedEnactDigest(p.Backend.ChainID(), rec, rec.TierUpdatedBlock, epoch, set, deadline)
		if t.dirtyGovDigests[d] || DecodeBool(t.s.GetState(AddrCipherRegistry, keyGovDigest(d))) {
			return nil, ErrUnauthorized
		}
		if qErr := verifyQuorum(t.s, t.limiter, d, a[13].([][]byte)); qErr != nil {
			return nil, qErr
		}
		t.dirtyGovDigests[d] = true
		e = t.enactScheme(rec, code, p.IsBunkerNet)
	case "proveHashCollision":
		if p.Context.CallDepth != 0 {
			return nil, ErrUnauthorized
		}
		lim.breakLane = true
		id := a[0].(uint16)
		s, err := t.findScheme(id)
		if err != nil || s == nil || s.Record.Kind != Hash {
			return nil, ErrInvalidInput
		}
		m1, m2 := a[1].([]byte), a[2].([]byte)
		if len(m1) < 1 || len(m2) < 1 || len(m1) > 4096 || len(m2) > 4096 || crypto.Keccak256Hash(m1) == crypto.Keccak256Hash(m2) {
			return nil, ErrInvalidInput
		}
		code, err := t.loadCode(id)
		if err != nil || len(code) == 0 {
			return nil, ErrInvalidInput
		}
		ok, colErr := collisionMetered(lim, s.Record, code, m1, m2, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
		if colErr != nil {
			return nil, colErr
		}
		if !ok {
			return nil, ErrInvalidInput
		}
		e = t.markBroken(s, true, p.Context.Caller, 0)
	case "quarantineScheme":
		e = t.quarantine(a)
	case "reserveCanonicalPreimage":
		s, err := t.findScheme(a[0].(uint16))
		if err != nil || s == nil || s.Record.Kind != Hash || s.CanonicalAnchor != 0 || s.Record.Tier == Tier3Quarantined || p.Backend.BlockNumber() <= s.Record.RegisteredBlock {
			return nil, ErrInvalidInput
		}
		s.CanonicalAnchor, e = addHeight(p.Backend.BlockNumber(), AnchorDelayBlocks)
		if e == nil {
			t.markSchemeDirty(s.Record.SchemeId)
			out = []any{s.CanonicalAnchor}
		}
	case "materializeCanonicalPreimage":
		s, err := t.findScheme(a[0].(uint16))
		if err != nil || s == nil || s.CanonicalAnchor == 0 {
			return nil, ErrInvalidInput
		}
		if !s.Materialized {
			if e = anchorValid(p.Backend, s.CanonicalAnchor, s.Record.RegisteredBlock); e != nil {
				return nil, e
			}
			h := p.Backend.BlockHash(s.CanonicalAnchor)
			s.CanonicalSeed = digest([]byte("IoTeX-IIP67-CanonPreimage-v4"), h[:], u64(p.Backend.ChainID()), AddrCipherRegistry[:], u16(s.Record.SchemeId), s.Record.CodeHash[:])
			s.Materialized = true
			t.markSchemeDirty(s.Record.SchemeId)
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

// ValidateGovernedSchemeRecord checks security floors for governed cipher enactment.
func ValidateGovernedSchemeRecord(s StateBackend, r SchemeRecord, isBunkerNet bool) bool {
	if s == nil || r.CodeHash == ([32]byte{}) || r.SchemeId < 0x100 || r.SchemeId >= 0x8000 {
		return false
	}
	if r.Tier != Tier2Anchor && r.Tier != Tier0Shadow {
		return false
	}
	if r.TierUpdatedBlock < s.BlockNumber() {
		return false
	}
	if r.Kind == Signature {
		if r.PubKeyMinBytes < 32 || r.PubKeyMaxBytes < r.PubKeyMinBytes || r.SigMaxBytes < 64 {
			return false
		}
	} else if r.Kind != Hash {
		return false
	}
	if r.Tier == Tier2Anchor && r.MaxVerifyGas > 5000000 {
		return false
	}
	return r.MaxVerifyGas <= MaxVerifyGasForChain(s.ChainID(), isBunkerNet)
}

// GovernedEnactDigest returns the IIP-67 delegate-quorum enactment signing digest.
func GovernedEnactDigest(chain uint64, r SchemeRecord, effectiveBlock, epoch uint64, set [32]byte, deadline uint64) [32]byte {
	return digest(
		[]byte("IoTeX-IIP67-GovernedEnact-v4"),
		u64(chain),
		AddrCipherRegistry[:],
		u16(r.SchemeId),
		[]byte{byte(r.Kind), byte(r.Tier)},
		r.CodeHash[:],
		u32(r.PubKeyMinBytes),
		u32(r.PubKeyMaxBytes),
		u32(r.SigMaxBytes),
		u64(r.MaxVerifyGas),
		u64(effectiveBlock),
		u64(uint64(len(r.MetadataURI))),
		[]byte(r.MetadataURI),
		u64(epoch),
		set[:],
		u64(deadline),
	)
}

func (t *transition) enactScheme(rec SchemeRecord, code []byte, isBunkerNet bool) error {
	target, effective := rec.Tier, rec.TierUpdatedBlock
	if effective > t.s.BlockNumber() {
		rec.Tier = Tier0Shadow
		rec.TierUpdatedBlock = t.s.BlockNumber()
	}
	if e := t.register(rec, code, isBunkerNet); e != nil {
		return e
	}
	entry, err := t.findScheme(rec.SchemeId)
	if err != nil {
		return err
	}
	if effective > t.s.BlockNumber() {
		entry.ScheduledTier = target
		entry.EffectiveBlock = effective
		t.markSchemeDirty(rec.SchemeId)
	}
	if target == Tier2Anchor {
		t.addAnchorID(rec.SchemeId)
	}
	return nil
}

func (t *transition) register(r SchemeRecord, code []byte, isBunkerNet bool) error {
	existing, e := t.findScheme(r.SchemeId)
	if e != nil {
		return e
	}
	if existing != nil || (r.Kind != Signature && r.Kind != Hash) || rv64im.ValidateCode(code) != nil ||
		r.MaxVerifyGas < rv64im.SetupGas(len(code), rv64im.MaxSandboxInputBytes) ||
		r.MaxVerifyGas > MaxVerifyGasForChain(t.s.ChainID(), isBunkerNet) || len(r.MetadataURI) > 4096 {
		return ErrInvalidInput
	}
	if r.Kind == Signature && (r.PubKeyMinBytes == 0 || r.PubKeyMinBytes > r.PubKeyMaxBytes || r.SigMaxBytes == 0 || uint64(r.PubKeyMaxBytes)+uint64(r.SigMaxBytes)+64 > rv64im.MaxSandboxInputBytes) {
		return ErrInvalidInput
	}
	if r.Kind == Hash && (r.PubKeyMinBytes != 0 || r.PubKeyMaxBytes != 0 || r.SigMaxBytes != 0) {
		return ErrInvalidInput
	}
	r.CodeHash = crypto.Keccak256Hash(code)
	t.schemes[r.SchemeId] = &schemeMeta{Record: r}
	t.dirtySchemes[r.SchemeId] = true
	t.codes[r.SchemeId] = bytes.Clone(code)
	t.dirtyCodes[r.SchemeId] = true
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
	return hashModuleMetered(nil, r, code, input, chain, isBunkerNet, cache)
}

func hashModuleMetered(lim *execLimiter, r SchemeRecord, code, input []byte, chain uint64, isBunkerNet bool, cache *SandboxCache) rv64im.Result {
	f, e := rv64im.EncodeInputFrame(rv64im.SelectorHash, nil, input, nil)
	if e != nil {
		return rv64im.Result{Trap: e}
	}
	return runSandboxMetered(lim, code, f, min(r.MaxVerifyGas, MaxVerifyGasForChain(chain, isBunkerNet)), cache)
}

func collision(r SchemeRecord, code, m1, m2 []byte, chain uint64, isBunkerNet bool) bool {
	return collisionCached(r, code, m1, m2, chain, isBunkerNet, nil)
}

func collisionCached(r SchemeRecord, code, m1, m2 []byte, chain uint64, isBunkerNet bool, cache *SandboxCache) bool {
	ok, _ := collisionMetered(nil, r, code, m1, m2, chain, isBunkerNet, cache)
	return ok
}

func collisionMetered(lim *execLimiter, r SchemeRecord, code, m1, m2 []byte, chain uint64, isBunkerNet bool, cache *SandboxCache) (bool, error) {
	if len(m1) < 1 || len(m2) < 1 || len(m1) > 4096 || len(m2) > 4096 || crypto.Keccak256Hash(m1) == crypto.Keccak256Hash(m2) {
		return false, nil
	}
	a := hashModuleMetered(lim, r, code, m1, chain, isBunkerNet, cache)
	if a.Trap == ErrOutOfBudget {
		return false, ErrOutOfBudget
	}
	b := hashModuleMetered(lim, r, code, m2, chain, isBunkerNet, cache)
	if b.Trap == ErrOutOfBudget {
		return false, ErrOutOfBudget
	}
	return a.Success && a.Valid && b.Success && b.Valid && a.Output == b.Output, nil
}

func parseAnchorRolesFromMetadata(uri string) uint8 {
	if uri == "" {
		return 0
	}
	var roles uint8
	fields := strings.FieldsFunc(uri, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', ';', '&', '?', '#':
			return true
		default:
			return false
		}
	})
	for _, field := range fields {
		expectRole := false
		parts := strings.FieldsFunc(field, func(r rune) bool {
			return r == ',' || r == '|' || r == '+'
		})
		for _, part := range parts {
			if val, ok := strings.CutPrefix(part, "role="); ok {
				expectRole = true
				part = val
			} else if strings.ContainsRune(part, '=') {
				expectRole = false
				continue
			} else if !expectRole {
				continue
			}
			switch part {
			case "consensus_vote":
				roles |= AnchorRoleConsensusVote
			case "subroot", "subroot_and_checkpoint":
				roles |= AnchorRoleSubRootAndCheckpoint
			case "cold_root":
				roles |= AnchorRoleColdRoot
			}
		}
	}
	return roles
}

func anchorRolesForScheme(r SchemeRecord) uint8 {
	if r.Kind != Signature {
		return 0
	}
	switch {
	case r.SchemeId == SchemeSLHDSA192s:
		return AnchorRoleSubRootAndCheckpoint | AnchorRoleColdRoot
	case r.SchemeId >= 0x0030 && r.SchemeId <= 0x003F:
		return AnchorRoleConsensusVote
	case r.SchemeId >= 0x0010 && r.SchemeId <= 0x002F, r.SchemeId >= 0x0100 && r.SchemeId < 0x8000:
		if roles := parseAnchorRolesFromMetadata(r.MetadataURI); roles != 0 {
			return roles
		}
		return AnchorRoleSubRootAndCheckpoint | AnchorRoleColdRoot
	default:
		return 0
	}
}

func (t *transition) quarantineTier(s *schemeMeta, automatic bool) error {
	if s.Record.Tier == Tier3Quarantined {
		return nil
	}
	if s.Record.Tier == Tier2Anchor {
		neededRoles := anchorRolesForScheme(s.Record)
		var coveredRoles uint8
		now := t.s.BlockNumber()
		for _, id := range t.ensureAnchors() {
			if id == s.Record.SchemeId {
				continue
			}
			other, err := t.findScheme(id)
			if err != nil {
				return err
			}
			if other != nil && !other.Broken && other.Record.Tier == Tier2Anchor && other.Record.RegisteredBlock <= now {
				coveredRoles |= anchorRolesForScheme(other.Record)
			}
		}
		if neededRoles&^coveredRoles != 0 {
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
	t.markSchemeDirty(s.Record.SchemeId)
	t.event(AddrCipherRegistry, "SchemeTierChanged(uint16,uint8,uint8,uint64)", []common.Hash{EncodeUint64(uint64(s.Record.SchemeId))}, arguments("uint8", "uint8", "uint64"), uint8(old), uint8(s.Record.Tier), t.s.BlockNumber())
	return nil
}

func (t *transition) markBroken(s *schemeMeta, wide bool, winner common.Address, lock uint64) error {
	// Creator-keyed / creator-seeded vault modes (SigEUFCMA, HashSecondPreimage) invoke markBroken with wide=false
	// and must stay vault-local: never mark the scheme globally broken, quarantine it, or cancel promotion.
	if !wide {
		return nil
	}
	if !s.Broken {
		s.Broken = true
		s.BrokenBlock = t.s.BlockNumber()
		t.markSchemeDirty(s.Record.SchemeId)
	}
	if e := t.quarantineTier(s, true); e != nil {
		return e
	}
	if s.Promotion != nil && !s.Promotion.Resolved {
		p := s.Promotion
		p.Cancelled = true
		p.Resolved = true
		t.markTotalsDirty()
		t.totals.PBond.Sub(t.totals.PBond, p.Bond)
		if e := t.award(winner, p.Bond, lock); e != nil {
			return e
		}
		t.markSchemeDirty(s.Record.SchemeId)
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
	v, e := t.findScheme(id)
	if e != nil || v == nil {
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
	var frozen epochSnapshotRecord
	if found, err := loadKey(s, AddrCipherRegistry, keyEpochSnapshot(epoch), maxRecordBytes, &frozen); err == nil && found {
		return epoch, frozen.SetHash, frozen.Delegates, nil
	}
	if !validateDelegateSnapshot(epoch, set, ds) {
		return 0, set, ds, ErrUnauthorized
	}
	return epoch, set, ds, nil
}

func validateDelegateSnapshot(epoch uint64, set [32]byte, ds [24]DelegateKeyInfo) bool {
	b := append([]byte("IoTeX-IIP66-EpochValidatorSet-v1"), u64(epoch)...)
	b = append(b, 24)
	validCount := 0
	for i, d := range ds {
		if d.OperatorAddr == (common.Address{}) {
			if d.AuthAlgID != 0 || len(d.AuthPubKey) != 0 {
				return false
			}
		} else {
			for j := 0; j < i; j++ {
				if ds[j].OperatorAddr == d.OperatorAddr {
					return false
				}
			}
			if (d.AuthAlgID == 0 && len(d.AuthPubKey) != 0 && len(d.AuthPubKey) != 65) || (d.AuthAlgID == SchemeSLHDSA192s && len(d.AuthPubKey) != 48) || (d.AuthAlgID != 0 && d.AuthAlgID != SchemeSLHDSA192s) {
				return false
			}
			validCount++
		}
		h := crypto.Keccak256Hash(d.AuthPubKey)
		b = append(b, byte(i))
		b = append(b, d.OperatorAddr[:]...)
		b = append(b, u16(d.AuthAlgID)...)
		b = append(b, h[:]...)
	}
	if validCount < CircuitBreakerQuorum {
		return false
	}
	return crypto.Keccak256Hash(b) == set
}

func (t *transition) snapshotAndFreeze() (uint64, [32]byte, [24]DelegateKeyInfo, error) {
	epoch, _, _, ok := t.s.ActiveDelegateSnapshot()
	if !ok {
		var zeroDS [24]DelegateKeyInfo
		return 0, [32]byte{}, zeroDS, ErrUnauthorized
	}
	if rec, exists := t.epochSnapshots[epoch]; exists && rec != nil {
		return epoch, rec.SetHash, rec.Delegates, nil
	}
	var stored epochSnapshotRecord
	if found, err := loadKey(t.s, AddrCipherRegistry, keyEpochSnapshot(epoch), maxRecordBytes, &stored); err != nil {
		var zeroDS [24]DelegateKeyInfo
		return 0, [32]byte{}, zeroDS, err
	} else if found {
		t.epochSnapshots[epoch] = &stored
		return epoch, stored.SetHash, stored.Delegates, nil
	}
	ep, set, ds, err := snapshot(t.s)
	if err != nil {
		return 0, [32]byte{}, ds, err
	}
	rec := &epochSnapshotRecord{SetHash: set, Delegates: ds}
	t.epochSnapshots[ep] = rec
	t.dirtyEpochSnapshots[ep] = true
	return ep, set, ds, nil
}

func isZeroBytes(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// Delegate signatures are one-byte snapshot slot followed by canonical signature.
func verifyQuorum(s StateBackend, lim *execLimiter, d [32]byte, sigs [][]byte) error {
	_, _, ds, e := snapshot(s)
	if e != nil {
		return e
	}
	if len(sigs) < CircuitBreakerQuorum || len(sigs) > ActiveDelegateCount {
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
		if k.OperatorAddr == (common.Address{}) {
			return ErrUnauthorized
		}
		sig := v[1:]
		switch k.AuthAlgID {
		case SchemeSLHDSA192s:
			if err := lim.consumeFixed(NativeGasSLHDSA192s); err != nil {
				return err
			}
			if err := pqcrypto.Verify(pqcrypto.AlgSLHDSASHA2192s, k.AuthPubKey, d[:], []byte("IoTeX-PQ-Quarantine-v1"), sig); err != nil {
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
			if e != nil || crypto.PubkeyToAddress(*pk) != k.OperatorAddr {
				return ErrUnauthorized
			}
			if !isZeroBytes(k.AuthPubKey) && !bytes.Equal(crypto.FromECDSAPub(pk), k.AuthPubKey) {
				return ErrUnauthorized
			}
		default:
			return ErrUnauthorized
		}
	}
	return nil
}

func (t *transition) quarantine(a []any) error {
	id := a[0].(uint16)
	s, err := t.findScheme(id)
	if err != nil || s == nil || s.Record.Tier == Tier3Quarantined {
		return ErrInvalidInput
	}
	epoch, set, _, e := t.snapshotAndFreeze()
	if e != nil {
		return e
	}
	if epoch != a[1].(uint64) || set != a[2].([32]byte) || s.QuarantineNonce != a[3].(uint64) || t.s.BlockNumber() > a[4].(uint64) {
		return ErrUnauthorized
	}
	d := QuarantineDigest(t.s.ChainID(), s.Record, epoch, set, s.QuarantineNonce, a[4].(uint64), a[5].([32]byte))
	if e = verifyQuorum(t.s, t.limiter, d, a[6].([][]byte)); e != nil {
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
	t.markSchemeDirty(id)
	return nil
}

func anchorValid(s StateBackend, anchor, registered uint64) error {
	delay, e := addHeight(registered, AnchorDelayBlocks)
	if e != nil {
		return e
	}
	h := s.BlockNumber()
	if anchor < delay || h <= anchor || h-anchor > 256 || anchor > s.FinalizedHeight() || s.BlockHash(anchor) == (common.Hash{}) {
		return fmt.Errorf("%w: anchor", ErrInvalidInput)
	}
	return nil
}
