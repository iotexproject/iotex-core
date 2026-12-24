// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package bunkernet implements the standalone IIP-64 and IIP-67 engines.
// Activation and authenticated governance belong to the embedding protocol.
package bunkernet

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

var (
	AddrCipherRegistry = common.HexToAddress("0x0000000000000000000000000000000000670001")
	AddrBountyVault    = common.HexToAddress("0x0000000000000000000000000000000000670002")
	AddrSandbox        = common.HexToAddress("0x000000000000000000000000000000000067000C")
	AddrPQVerifier     = common.HexToAddress("0x000000000000000000000000000000000064000B")
	AddrBurnSink       = common.HexToAddress("0x000000000000000000000000000000000000dEaD")
	MinBountyStake     = rau(10000)
	ClaimBond          = rau(100)
	PromotionBond      = rau(50000)
	MinAttackTicketFee = rau(10)
	ExposureCapRau     = rau(3000000)
	ErrInvalidInput    = errors.New("bunkernet: invalid input")
	ErrUnauthorized    = errors.New("bunkernet: unauthorized")
	ErrReadOnly        = errors.New("bunkernet: write protection")
	ErrOverflow        = errors.New("bunkernet: arithmetic overflow")
	ErrOutOfBudget     = errors.New("bunkernet: sandbox block gas budget exceeded")
)

// IsPrecompileAddress reports whether addr is one of the BunkerNet / IIP-64
// EVM precompile singletons.
func IsPrecompileAddress(addr common.Address) bool {
	switch addr {
	case AddrCipherRegistry, AddrBountyVault, AddrSandbox, AddrPQVerifier:
		return true
	default:
		return false
	}
}

const (
	BunkerNetEVMChainID               = uint64(4691)
	BunkerNetNativeChainID            = uint32(3)
	MainnetEVMChainID                 = uint64(4689)
	SchemeSLHDSA192s                  = uint16(0x0012)
	SchemeXMSS16192                   = uint16(0x0030)
	NativeGasSLHDSA192s               = uint64(255000)
	AnchorDelayBlocks                 = 24
	MinRevealBlocks                   = 24
	MaxRevealBlocks                   = 1440
	MaxActiveCommitsPerVault          = 16
	MaxBackersPerVault                = 256
	MaxTranchesPerVault               = 256
	MaxActiveQualifiedVaultsPerScheme = 128
	MinLockBlocks                     = 1036800
	BlocksPerDay                      = 34560
	GraduationMinBlocks               = 6220800
	OptimisticPromotionWindow         = 403200
	CanaryQuarantineThreshold         = 8
	CanaryReadinessThreshold          = 17
	CircuitBreakerQuorum              = 17
	ActiveDelegateCount               = 24
	MinBountyDaysCombiner             = 180000000
	MinBountyDaysActive               = 540000000
)

const (
	AnchorRoleConsensusVote        uint8 = 1 << 0
	AnchorRoleSubRootAndCheckpoint uint8 = 1 << 1
	AnchorRoleColdRoot             uint8 = 1 << 2
)

type SchemeKind uint8

const (
	None SchemeKind = iota
	Signature
	Hash
)

type SchemeTier uint8

const (
	Unregistered SchemeTier = iota
	Tier0Shadow
	Tier1Combiner
	Tier2Active
	Tier2Anchor
	Tier3Quarantined
)

type ChallengeMode uint8

const (
	ModeNone ChallengeMode = iota
	SigEUFCMA
	HashCollision
	HashSecondPreimage
	CanonicalPreimage
)

type VaultStatus uint8

const (
	VaultNone VaultStatus = iota
	Active
	Broken
	Withdrawn
)

type CallContext struct {
	Caller      common.Address
	To          common.Address
	Value       *big.Int
	ReadOnly    bool
	HasGasLimit bool
	GasLimit    uint64
	CallDepth   int
	BreakLane   bool
	Budget      *SandboxBudget
	CallGuard   *SandboxCallGuard
}
type DelegateKeyInfo struct {
	OperatorAddr common.Address
	AuthAlgID    uint16
	AuthPubKey   []byte
}

// StateBackend supplies serial execution state. Transfer is a primitive balance movement without callbacks and must fail without effects.
// The embedding EVM must snapshot/revert the whole call on an error, including
// transfers. Call value has already been deposited at CallContext.To by the EVM.
type StateBackend interface {
	GetState(common.Address, common.Hash) common.Hash
	SetState(common.Address, common.Hash, common.Hash)
	GetBalance(common.Address) *big.Int
	Transfer(common.Address, common.Address, *big.Int) error
	AddLog(common.Address, []common.Hash, []byte)
	BlockNumber() uint64
	BlockHash(uint64) common.Hash
	ChainID() uint64
	FinalizedHeight() uint64
	ActiveDelegateSnapshot() (uint64, [32]byte, [24]DelegateKeyInfo, bool)
}

func rau(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
}
func u64(n uint64) []byte                 { b := make([]byte, 8); binary.BigEndian.PutUint64(b, n); return b }
func u32(n uint32) []byte                 { b := make([]byte, 4); binary.BigEndian.PutUint32(b, n); return b }
func u16(n uint16) []byte                 { b := make([]byte, 2); binary.BigEndian.PutUint16(b, n); return b }
func SlotKey(parts ...[]byte) common.Hash { return crypto.Keccak256Hash(parts...) }
func EncodeUint64(n uint64) common.Hash   { return common.BytesToHash(u64(n)) }
func DecodeUint64(h common.Hash) uint64   { return binary.BigEndian.Uint64(h[24:]) }
func EncodeUint256(n *big.Int) (common.Hash, error) {
	if n == nil || n.Sign() < 0 || n.BitLen() > 256 {
		return common.Hash{}, ErrOverflow
	}
	return common.BigToHash(n), nil
}
func DecodeUint256(h common.Hash) *big.Int { return new(big.Int).SetBytes(h[:]) }
func EncodeBool(v bool) common.Hash {
	if v {
		return EncodeUint64(1)
	}
	return common.Hash{}
}
func DecodeBool(h common.Hash) bool              { return h != (common.Hash{}) }
func EncodeAddress(a common.Address) common.Hash { return common.BytesToHash(a[:]) }
func DecodeAddress(h common.Hash) common.Address { return common.BytesToAddress(h[12:]) }

// ReadBytes reads length-prefixed, chunked storage with an allocation bound.
func ReadBytes(s StateBackend, a common.Address, k common.Hash, limit uint64) ([]byte, error) {
	n := DecodeUint256(s.GetState(a, k))
	if !n.IsUint64() || n.Uint64() > limit || n.Uint64() > uint64(^uint(0)>>1) {
		return nil, ErrInvalidInput
	}
	b := make([]byte, int(n.Uint64()))
	for i := 0; i < len(b); i += 32 {
		w := s.GetState(a, SlotKey(k[:], u64(uint64(i/32))))
		copy(b[i:], w[:])
	}
	return b, nil
}
func WriteBytes(s StateBackend, a common.Address, k common.Hash, b []byte) {
	old := DecodeUint64(s.GetState(a, k))
	s.SetState(a, k, EncodeUint64(uint64(len(b))))
	for i := 0; i < len(b); i += 32 {
		var w common.Hash
		copy(w[:], b[i:min(i+32, len(b))])
		s.SetState(a, SlotKey(k[:], u64(uint64(i/32))), w)
	}
	for i := (uint64(len(b)) + 31) / 32; i < (old+31)/32; i++ {
		s.SetState(a, SlotKey(k[:], u64(i)), common.Hash{})
	}
}
func loadKey(s StateBackend, a common.Address, k common.Hash, limit uint64, v any) (bool, error) {
	b, e := ReadBytes(s, a, k, limit)
	if e != nil {
		return false, e
	}
	if len(b) == 0 {
		return false, nil
	}
	if e := json.Unmarshal(b, v); e != nil {
		return false, e
	}
	return true, nil
}
func saveKey(s StateBackend, a common.Address, k common.Hash, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	if uint64(len(b)) > maxRecordBytes {
		return ErrInvalidInput
	}
	WriteBytes(s, a, k, b)
	return nil
}
func addHeight(a, b uint64) (uint64, error) {
	if ^uint64(0)-a < b {
		return 0, ErrOverflow
	}
	return a + b, nil
}
func checked(n *big.Int) error { _, e := EncodeUint256(n); return e }

type sandboxEntry struct {
	key      common.Hash
	result   rv64im.Result
	codeLen  int
	frameLen int
	set      bool
}

// SandboxCache is a bounded, concurrency-safe ring cache for one EVM call.
// Retaining one instance across RequiredGas and Run avoids re-executing RV64IM.
type SandboxCache struct {
	mu      sync.Mutex
	entries [8]sandboxEntry
	next    int
}

func (c *SandboxCache) Execute(code, frame []byte, gas uint64) rv64im.Result {
	if c == nil {
		return rv64im.Execute(code, frame, gas)
	}
	k := SlotKey(code, frame, u64(gas))
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.entries {
		e := &c.entries[i]
		if e.set && e.key == k && e.codeLen == len(code) && e.frameLen == len(frame) {
			return e.result
		}
	}
	res := rv64im.Execute(code, frame, gas)
	c.entries[c.next] = sandboxEntry{
		key:      k,
		result:   res,
		codeLen:  len(code),
		frameLen: len(frame),
		set:      true,
	}
	c.next = (c.next + 1) % len(c.entries)
	return res
}

func basePrecompileGas(readOnly bool, inputLen int) uint64 {
	if inputLen < 0 || uint64(inputLen) > (^uint64(0)-30000)/16 {
		return ^uint64(0)
	}
	if readOnly {
		return 5000 + uint64(inputLen)*16
	}
	return 30000 + uint64(inputLen)*16
}

// MaxSandboxGasPerBlockForChain returns the aggregate block sandbox gas cap.
func MaxSandboxGasPerBlockForChain(chainID uint64, isBunkerNet bool) uint64 {
	if isBunkerNet || chainID == BunkerNetEVMChainID {
		return rv64im.MaxSandboxGasPerBlockBunkerNet
	}
	return rv64im.MaxSandboxGasPerBlockMainnet
}

const (
	// GasSettleReserve is the mandatory EVM gas retained during revealBreak so a
	// failing sandbox execution cannot cause top-level OOG rollback of the 10%
	// failed-reveal slash and 12-block cooldown (IIP-67 §4.3).
	GasSettleReserve           uint64 = 250000
	FailedRevealCooldownBlocks uint64 = 12
	// MaxPubKeyBytesPerBlock caps fresh PubKey-ID cache storage writes per block (64 KiB, IIP-67 §3.5).
	MaxPubKeyBytesPerBlock uint64 = 65536
)

// SandboxBudget deterministically enforces an aggregate per-block sandbox gas cap
// with an optional reserved break-evidence lane (IIP-67 §3.2(5)):
//   - Ordinary traffic is bounded by ordinaryLimit (100M on BunkerNet) and can
//     never consume reservedBreakLimit (50M on BunkerNet).
//   - Break-evidence calls (revealBreak, proveHashCollision, LightClientRegistry.submitFraudProof)
//     draw from reservedBreakLimit first and may spill into unused ordinary pool up to limit (150M).
type SandboxBudget struct {
	mu                 sync.Mutex
	limit              uint64
	ordinaryLimit      uint64
	reservedBreakLimit uint64
	ordinaryUsed       uint64
	breakUsed          uint64
	pubKeyBytesUsed    uint64
}

// TryReservePubKeyBytes enforces the per-block 64 KiB PubKey-ID write cap (IIP-67 §3.5).
func (b *SandboxBudget) TryReservePubKeyBytes(n uint64) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > MaxPubKeyBytesPerBlock || b.pubKeyBytesUsed > MaxPubKeyBytesPerBlock-n {
		return false
	}
	b.pubKeyBytesUsed += n
	return true
}

// PubKeyBytesUsed returns aggregate fresh PubKey-ID bytes stored in this block.
func (b *SandboxBudget) PubKeyBytesUsed() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pubKeyBytesUsed
}

func NewSandboxBudget(limit uint64) *SandboxBudget {
	return &SandboxBudget{limit: limit, ordinaryLimit: limit}
}

func NewTwoLaneSandboxBudget(ordinaryLimit, reservedBreakLimit uint64) *SandboxBudget {
	return &SandboxBudget{
		limit:              ordinaryLimit + reservedBreakLimit,
		ordinaryLimit:      ordinaryLimit,
		reservedBreakLimit: reservedBreakLimit,
	}
}

func NewBunkerNetTwoLaneSandboxBudget() *SandboxBudget {
	return NewTwoLaneSandboxBudget(
		rv64im.OrdinarySandboxGasPerBlockBunkerNet,
		rv64im.ReservedBreakSandboxGasPerBlockBunkerNet,
	)
}

func (b *SandboxBudget) Limit() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limit
}

func (b *SandboxBudget) OrdinaryLimit() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ordinaryLimit
}

func (b *SandboxBudget) ReservedBreakLimit() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reservedBreakLimit
}

func (b *SandboxBudget) Used() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ordinaryUsed + b.breakUsed
}

func (b *SandboxBudget) Remaining() uint64 {
	return b.RemainingFor(false)
}

func (b *SandboxBudget) RemainingFor(breakLane bool) uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	total := b.ordinaryUsed + b.breakUsed
	if total >= b.limit {
		return 0
	}
	totalRem := b.limit - total
	if breakLane {
		return totalRem
	}
	if b.ordinaryUsed >= b.ordinaryLimit {
		return 0
	}
	ordRem := b.ordinaryLimit - b.ordinaryUsed
	if ordRem < totalRem {
		return ordRem
	}
	return totalRem
}

func (b *SandboxBudget) Snapshot() uint64 {
	return b.Used()
}

func (b *SandboxBudget) Restore(used uint64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if used > b.limit {
		used = b.limit
	}
	if used <= b.ordinaryLimit {
		b.ordinaryUsed = used
		b.breakUsed = 0
	} else {
		b.ordinaryUsed = b.ordinaryLimit
		b.breakUsed = used - b.ordinaryLimit
	}
}

func (b *SandboxBudget) TryReserve(ceiling uint64) bool {
	return b.TryReserveLane(ceiling, false)
}

func (b *SandboxBudget) TryReserveLane(ceiling uint64, breakLane bool) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	total := b.ordinaryUsed + b.breakUsed
	if ceiling > b.limit || total > b.limit-ceiling {
		return false
	}
	if breakLane {
		b.breakUsed += ceiling
		return true
	}
	if ceiling > b.ordinaryLimit || b.ordinaryUsed > b.ordinaryLimit-ceiling {
		return false
	}
	b.ordinaryUsed += ceiling
	return true
}

func (b *SandboxBudget) Refund(unused uint64) {
	b.RefundLane(unused, false)
}

func (b *SandboxBudget) RefundLane(unused uint64, breakLane bool) {
	if b == nil || unused == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if breakLane {
		if unused >= b.breakUsed {
			b.breakUsed = 0
		} else {
			b.breakUsed -= unused
		}
		return
	}
	if unused >= b.ordinaryUsed {
		b.ordinaryUsed = 0
	} else {
		b.ordinaryUsed -= unused
	}
}

type transcriptKind uint8

const (
	transcriptRV64IM transcriptKind = iota + 1
	transcriptSLHDSA
)

type transcriptEntry struct {
	kind transcriptKind
	key  common.Hash
	res  rv64im.Result
}

// SandboxCallGuard coordinates RequiredGas and Run for a single precompile call
// so SandboxBudget is debited once per logical call while replaying transcripts.
type SandboxCallGuard struct {
	mu         sync.Mutex
	inputHash  common.Hash
	hasLimit   bool
	gasLimit   uint64
	metered    bool
	budgetErr  error
	transcript []transcriptEntry
	replayHits atomic.Uint64
}

type execLimiter struct {
	guard         *SandboxCallGuard
	budget        *SandboxBudget
	breakLane     bool
	hasLimit      bool
	remainingCall uint64
	callLimit     uint64
	callExhausted bool
	budgetErr     error
	recording     bool
	replaying     bool
	replayIdx     int
	transcript    []transcriptEntry
}

func newExecLimiter(budget *SandboxBudget, hasLimit bool, gasLimit uint64, baseCost uint64) *execLimiter {
	rem := uint64(0)
	if hasLimit && gasLimit > baseCost {
		rem = gasLimit - baseCost
	}
	return &execLimiter{
		budget:        budget,
		hasLimit:      hasLimit,
		remainingCall: rem,
		callLimit:     gasLimit,
	}
}

func (l *execLimiter) record(kind transcriptKind, key common.Hash, res rv64im.Result) {
	if l == nil || !l.recording {
		return
	}
	l.transcript = append(l.transcript, transcriptEntry{kind: kind, key: key, res: res})
}

func (l *execLimiter) replay(kind transcriptKind, key common.Hash) (rv64im.Result, bool) {
	if l == nil || !l.replaying || l.replayIdx >= len(l.transcript) {
		return rv64im.Result{}, false
	}
	e := l.transcript[l.replayIdx]
	if e.kind != kind || e.key != key {
		return rv64im.Result{}, false
	}
	l.replayIdx++
	if l.guard != nil {
		l.guard.replayHits.Add(1)
	}
	if l.hasLimit {
		if e.res.GasUsed > l.remainingCall {
			l.remainingCall = 0
		} else {
			l.remainingCall -= e.res.GasUsed
		}
	}
	if e.res.Trap == ErrOutOfBudget {
		l.budgetErr = ErrOutOfBudget
	}
	if e.res.Trap == rv64im.ErrOutOfGas {
		l.callExhausted = true
	}
	return e.res, true
}

func (l *execLimiter) canAffordFixed(cost uint64) bool {
	if l == nil {
		return true
	}
	if l.hasLimit && l.remainingCall < cost {
		l.callExhausted = true
		return false
	}
	return true
}

func (l *execLimiter) consumeFixed(cost uint64) error {
	if l == nil {
		return nil
	}
	if !l.canAffordFixed(cost) {
		return rv64im.ErrOutOfGas
	}
	if l.budget != nil && !l.budget.TryReserveLane(cost, l.breakLane) {
		l.budgetErr = ErrOutOfBudget
		return ErrOutOfBudget
	}
	if l.hasLimit {
		l.remainingCall -= cost
	}
	return nil
}

func (g *SandboxCallGuard) beginRequiredGas(budget *SandboxBudget, input []byte, hasLimit bool, gasLimit uint64, baseCost uint64) *execLimiter {
	if g != nil {
		g.mu.Lock()
		g.inputHash = SlotKey(input)
		g.hasLimit = hasLimit
		g.gasLimit = gasLimit
		g.metered = false
		g.budgetErr = nil
		g.transcript = nil
		g.mu.Unlock()
	}
	lim := newExecLimiter(budget, hasLimit, gasLimit, baseCost)
	lim.guard = g
	lim.recording = true
	return lim
}

func (g *SandboxCallGuard) endRequiredGas(lim *execLimiter, returnedGas uint64) {
	if g == nil || lim == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !lim.callExhausted && (!lim.hasLimit || returnedGas <= lim.callLimit) {
		g.metered = true
		g.budgetErr = lim.budgetErr
		g.transcript = lim.transcript
	}
}

func (g *SandboxCallGuard) beginRun(budget *SandboxBudget, input []byte, hasLimit bool, gasLimit uint64) (*execLimiter, error) {
	if g == nil {
		return newExecLimiter(budget, hasLimit, gasLimit, 0), nil
	}
	h := SlotKey(input)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.metered && g.inputHash == h && g.hasLimit == hasLimit && g.gasLimit == gasLimit {
		g.metered = false
		err := g.budgetErr
		transcript := g.transcript
		g.budgetErr = nil
		g.transcript = nil
		// Budget was already metered and results recorded during RequiredGas.
		lim := newExecLimiter(nil, hasLimit, gasLimit, 0)
		lim.guard = g
		lim.replaying = true
		lim.transcript = transcript
		return lim, err
	}
	g.metered = false
	g.budgetErr = nil
	g.transcript = nil
	return newExecLimiter(budget, hasLimit, gasLimit, 0), nil
}

func runSandboxMetered(lim *execLimiter, code, frame []byte, naturalCap uint64, cache *SandboxCache) rv64im.Result {
	if len(code) == 0 || len(code) > rv64im.MaxModuleBytes || len(code)%4 != 0 || len(frame) > rv64im.MaxSandboxInputBytes {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: ErrInvalidInput}
	}
	setupGas := rv64im.SetupGas(len(code), len(frame))
	floorGas := max(setupGas, uint64(rv64im.GasBase))
	if naturalCap < setupGas {
		return rv64im.Result{GasUsed: floorGas, Trap: ErrInvalidInput}
	}
	var tKey common.Hash
	if lim != nil && (lim.recording || lim.replaying) {
		tKey = SlotKey([]byte("rv64:"), u32(uint32(len(code))), code, u32(uint32(len(frame))), frame, u64(naturalCap))
		if res, ok := lim.replay(transcriptRV64IM, tKey); ok {
			return res
		}
	}
	if lim != nil && lim.hasLimit && lim.remainingCall < floorGas {
		lim.callExhausted = true
		res := rv64im.Result{GasUsed: floorGas, Trap: rv64im.ErrOutOfGas}
		lim.record(transcriptRV64IM, tKey, res)
		return res
	}
	if err := rv64im.ValidateCode(code); err != nil {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: err}
	}
	execCap := naturalCap
	callCapped := false
	if lim != nil && lim.hasLimit && lim.remainingCall < execCap {
		execCap = lim.remainingCall
		callCapped = true
	}
	budgetCapped := false
	if lim != nil && lim.budget != nil {
		rem := lim.budget.RemainingFor(lim.breakLane)
		if rem < floorGas || rem == 0 {
			lim.budgetErr = ErrOutOfBudget
			res := rv64im.Result{GasUsed: floorGas, Trap: ErrOutOfBudget}
			lim.record(transcriptRV64IM, tKey, res)
			return res
		}
		if rem < execCap {
			execCap = rem
			budgetCapped = true
		}
		if !lim.budget.TryReserveLane(execCap, lim.breakLane) {
			lim.budgetErr = ErrOutOfBudget
			res := rv64im.Result{GasUsed: floorGas, Trap: ErrOutOfBudget}
			lim.record(transcriptRV64IM, tKey, res)
			return res
		}
	}
	res := cache.Execute(code, frame, execCap)
	if lim != nil && lim.budget != nil {
		used := min(res.GasUsed, execCap)
		if execCap > used {
			lim.budget.RefundLane(execCap-used, lim.breakLane)
		}
	}
	if lim != nil && lim.hasLimit {
		if res.GasUsed > lim.remainingCall {
			lim.remainingCall = 0
		} else {
			lim.remainingCall -= res.GasUsed
		}
	}
	if res.Trap == rv64im.ErrOutOfGas {
		if budgetCapped {
			if lim != nil {
				lim.budgetErr = ErrOutOfBudget
			}
			res.Trap = ErrOutOfBudget
			lim.record(transcriptRV64IM, tKey, res)
			return res
		}
		if callCapped && lim != nil {
			lim.callExhausted = true
		}
	}
	lim.record(transcriptRV64IM, tKey, res)
	return res
}
