// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"fmt"
	"math/big"
	"slices"
	"sort"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type creditKey struct {
	Owner  common.Address
	Unlock uint64
}
type exposureCheckpoint struct {
	Height      uint64
	Blocks0     uint64
	Integral0   *big.Int
	TierSince   uint64
	BlocksTier  uint64
	ActiveAmt   *big.Int
	ActiveCount uint64
}
type creditCompact struct {
	oldCount  uint64
	newCount  uint64
	newCursor uint64
	slots     map[uint64]uint64
}
type reservation struct {
	Creator common.Address
	Config  [32]byte
	Anchor  uint64
	Used    bool
}
type tranche struct {
	Amount *big.Int
	Start  uint64
}
type bondCommit struct {
	Id    uint64
	Owner common.Address
	Hash  [32]byte
	Block uint64
	Bond  *big.Int
}
type backer struct {
	Owner        common.Address
	Amount       *big.Int
	DepositBlock uint64
}
type vaultState struct {
	Record        Vault
	Pinned        SchemeRecord
	Slots         [16]*bondCommit
	NextCommit    uint64
	Shield        []backer
	Sword         []backer
	ShieldPool    *big.Int
	SwordPool     *big.Int
	DefenderYield *big.Int
	Tranches      []tranche
	Qualified     bool
}

type resvKey struct {
	Creator common.Address
	Config  [32]byte
}

type canaryKey struct {
	SchemeId uint16
	Epoch    uint64
	Slot     uint64
}

type counterKey struct {
	SchemeId uint16
	Epoch    uint64
	SetHash  [32]byte
}

type epochSnapshotRecord struct {
	SetHash   [32]byte
	Delegates [ActiveDelegateCount]DelegateKeyInfo
}

type AccountingTotals struct{ D, B, E, U, PBond, C, P, ShieldPool, SwordPool, DefenderYield *big.Int }

const (
	maxRecordBytes       = 1 << 20
	maxClaimScanBatch    = 1024
	creditScanGasPerSlot = 2000
	exposureVaultReadGas = 4000
)

var (
	keyRegNext     = SlotKey([]byte("bn:reg:next"))
	keyAnchorCount = SlotKey([]byte("bn:anchor:count"))
	keyVaultNext   = SlotKey([]byte("bn:vault:next"))
)

func keyAnchorIdx(i uint64) common.Hash { return SlotKey([]byte("bn:anchor:idx:"), u64(i)) }
func keyScheme(id uint16) common.Hash   { return SlotKey([]byte("bn:scheme:"), u16(id)) }
func keyCode(id uint16) common.Hash     { return SlotKey([]byte("bn:code:"), u16(id)) }
func keyCanary(id uint16, epoch, slot uint64) common.Hash {
	return SlotKey([]byte("bn:canary:"), u16(id), u64(epoch), u64(slot))
}
func keyCanaryUniqueHash(key []byte) common.Hash {
	return SlotKey([]byte("bn:canarykey:"), key)
}
func keyCanaryReady(id uint16, epoch uint64, set [32]byte) common.Hash {
	return SlotKey([]byte("bn:cready:"), u16(id), u64(epoch), set[:])
}
func keyCanaryBroken(id uint16, epoch uint64, set [32]byte) common.Hash {
	return SlotKey([]byte("bn:cbroken:"), u16(id), u64(epoch), set[:])
}
func keyEpochSnapshot(epoch uint64) common.Hash {
	return SlotKey([]byte("bn:epochds:"), u64(epoch))
}
func keySchemeActiveQVCount(id uint16) common.Hash {
	return SlotKey([]byte("bn:exp:aqvcnt:"), u16(id))
}
func keySchemeActiveQV(id uint16) common.Hash {
	return SlotKey([]byte("bn:exp:aqv:"), u16(id))
}
func keyExposureCP(id uint16) common.Hash {
	return SlotKey([]byte("bn:exp:cp:"), u16(id))
}
func keyGovDigest(d [32]byte) common.Hash {
	return SlotKey([]byte("bn:gov:"), d[:])
}
func keyVault(id uint64) common.Hash { return SlotKey([]byte("bn:vault:"), u64(id)) }
func keyVaultMeta(id uint64) common.Hash {
	return SlotKey([]byte("bn:vault:meta:"), u64(id))
}
func keyResv(creator common.Address, config [32]byte) common.Hash {
	return SlotKey([]byte("bn:resv:"), creator[:], config[:])
}
func keyCreditAmt(owner common.Address, unlock uint64) common.Hash {
	return SlotKey([]byte("bn:cramt:"), owner[:], u64(unlock))
}
func keyCreditUnlockCount(owner common.Address) common.Hash {
	return SlotKey([]byte("bn:crhcnt:"), owner[:])
}
func keyCreditUnlockIdx(owner common.Address, idx uint64) common.Hash {
	return SlotKey([]byte("bn:crhidx:"), owner[:], u64(idx))
}
func keyCreditCursor(owner common.Address) common.Hash {
	return SlotKey([]byte("bn:crhcur:"), owner[:])
}
func keyAcctSlot(idx uint64) common.Hash { return SlotKey([]byte("bn:acct:"), u64(idx)) }

func zero() *big.Int { return new(big.Int) }
func value(c CallContext) *big.Int {
	if c.Value == nil {
		return zero()
	}
	return new(big.Int).Set(c.Value)
}

func zeroTotals() AccountingTotals {
	return AccountingTotals{zero(), zero(), zero(), zero(), zero(), zero(), zero(), zero(), zero(), zero()}
}

func readTotals(s StateBackend) AccountingTotals {
	a := zeroTotals()
	ptrs := []*big.Int{a.D, a.B, a.E, a.U, a.PBond, a.C, a.P, a.ShieldPool, a.SwordPool, a.DefenderYield}
	for i, dst := range ptrs {
		dst.SetBytes(s.GetState(AddrBountyVault, keyAcctSlot(uint64(i))).Bytes())
	}
	return a
}

func writeTotals(s StateBackend, a AccountingTotals) error {
	vals := a.values()
	for i, v := range vals {
		h, e := EncodeUint256(v.(*big.Int))
		if e != nil {
			return e
		}
		s.SetState(AddrBountyVault, keyAcctSlot(uint64(i)), h)
	}
	return nil
}

func (a AccountingTotals) values() []any {
	return []any{a.D, a.B, a.E, a.U, a.PBond, a.C, a.P, a.ShieldPool, a.SwordPool, a.DefenderYield}
}
func (a AccountingTotals) verify() error {
	sum := zero()
	for i, v := range a.values() {
		n := v.(*big.Int)
		if checked(n) != nil {
			return ErrOverflow
		}
		if i > 0 {
			sum.Add(sum, n)
		}
	}
	if sum.Cmp(a.D) != 0 {
		return fmt.Errorf("bunkernet: conservation failure: deposits %s, liabilities/payments %s", a.D, sum)
	}
	return nil
}
func VerifyConservation(s StateBackend) error {
	if s == nil {
		return ErrInvalidInput
	}
	return readTotals(s).verify()
}
func GetAccountingTotals(s StateBackend) (AccountingTotals, error) {
	if s == nil {
		return AccountingTotals{}, ErrInvalidInput
	}
	return readTotals(s), nil
}

type pendingLog struct {
	Addr   common.Address
	Topics []common.Hash
	Data   []byte
}
type payment struct {
	From, To common.Address
	Amount   *big.Int
}
type transition struct {
	s           StateBackend
	ctx         CallContext
	isBunkerNet bool
	cache       *SandboxCache
	limiter     *execLimiter

	regNext             uint32
	regNextLoaded       bool
	regNextDirty        bool
	anchors             []uint16
	anchorsLoaded       bool
	anchorsDirty        bool
	schemes             map[uint16]*schemeMeta
	dirtySchemes        map[uint16]bool
	codes               map[uint16][]byte
	dirtyCodes          map[uint16]bool
	canaries            map[canaryKey]*canary
	dirtyCanaries       map[canaryKey]bool
	canaryKeyAdds       map[common.Hash]bool
	cready              map[counterKey]uint64
	dirtyCReady         map[counterKey]bool
	cbroken             map[counterKey]uint64
	dirtyCBroken        map[counterKey]bool
	epochSnapshots      map[uint64]*epochSnapshotRecord
	dirtyEpochSnapshots map[uint64]bool
	dirtyGovDigests     map[[32]byte]bool
	nextVault           uint64
	nextVaultInit       bool
	nextVaultDirty      bool
	totals              AccountingTotals
	totalsLoaded        bool
	totalsDirty         bool
	vaults              map[uint64]*vaultState
	dirtyVaults         map[uint64]bool
	resvs               map[resvKey]*reservation
	dirtyResvs          map[resvKey]bool
	creditAmts          map[creditKey]*big.Int
	dirtyCreditAmts     map[creditKey]bool
	creditIdxAdds       map[common.Address][]uint64
	creditCompacts      map[common.Address]creditCompact
	activeQVs           map[uint16][]uint64
	dirtyActiveQVs      map[uint16]bool
	expCPs              map[uint16]*exposureCheckpoint
	dirtyExpCPs         map[uint16]bool
	pubKeys             []pendingPubKey

	logs     []pendingLog
	payments []payment
}

func newTransition(s StateBackend, c CallContext) (*transition, error) {
	if s == nil {
		return nil, ErrInvalidInput
	}
	return &transition{
		s:                   s,
		ctx:                 c,
		schemes:             make(map[uint16]*schemeMeta),
		dirtySchemes:        make(map[uint16]bool),
		codes:               make(map[uint16][]byte),
		dirtyCodes:          make(map[uint16]bool),
		canaries:            make(map[canaryKey]*canary),
		dirtyCanaries:       make(map[canaryKey]bool),
		canaryKeyAdds:       make(map[common.Hash]bool),
		cready:              make(map[counterKey]uint64),
		dirtyCReady:         make(map[counterKey]bool),
		cbroken:             make(map[counterKey]uint64),
		dirtyCBroken:        make(map[counterKey]bool),
		epochSnapshots:      make(map[uint64]*epochSnapshotRecord),
		dirtyEpochSnapshots: make(map[uint64]bool),
		dirtyGovDigests:     make(map[[32]byte]bool),
		vaults:              make(map[uint64]*vaultState),
		dirtyVaults:         make(map[uint64]bool),
		resvs:               make(map[resvKey]*reservation),
		dirtyResvs:          make(map[resvKey]bool),
		creditAmts:          make(map[creditKey]*big.Int),
		dirtyCreditAmts:     make(map[creditKey]bool),
		creditIdxAdds:       make(map[common.Address][]uint64),
		creditCompacts:      make(map[common.Address]creditCompact),
		activeQVs:           make(map[uint16][]uint64),
		dirtyActiveQVs:      make(map[uint16]bool),
		expCPs:              make(map[uint16]*exposureCheckpoint),
		dirtyExpCPs:         make(map[uint16]bool),
	}, nil
}

func (t *transition) ensureTotals() {
	if !t.totalsLoaded {
		t.totals = readTotals(t.s)
		t.totalsLoaded = true
	}
}

func (t *transition) markTotalsDirty() {
	t.ensureTotals()
	t.totalsDirty = true
}

func (t *transition) ensureRegNext() uint32 {
	if !t.regNextLoaded {
		n := DecodeUint64(t.s.GetState(AddrCipherRegistry, keyRegNext))
		if n == 0 {
			n = 0x8000
		}
		t.regNext = uint32(n)
		t.regNextLoaded = true
	}
	return t.regNext
}

func (t *transition) ensureNextVault() uint64 {
	if !t.nextVaultInit {
		n := DecodeUint64(t.s.GetState(AddrBountyVault, keyVaultNext))
		if n == 0 {
			n = 1
		}
		t.nextVault = n
		t.nextVaultInit = true
	}
	return t.nextVault
}

func (t *transition) ensureAnchors() []uint16 {
	if t.anchorsLoaded {
		return t.anchors
	}
	count := DecodeUint64(t.s.GetState(AddrCipherRegistry, keyAnchorCount))
	if count == 0 {
		t.anchors = []uint16{SchemeSLHDSA192s}
	} else {
		t.anchors = make([]uint16, 0, count)
		for i := uint64(0); i < count; i++ {
			id := uint16(DecodeUint64(t.s.GetState(AddrCipherRegistry, keyAnchorIdx(i))))
			t.anchors = append(t.anchors, id)
		}
	}
	t.anchorsLoaded = true
	return t.anchors
}

func (t *transition) addAnchorID(id uint16) {
	anchors := t.ensureAnchors()
	if slices.Contains(anchors, id) {
		return
	}
	t.anchors = append(anchors, id)
	t.anchorsDirty = true
}

func (t *transition) findScheme(id uint16) (*schemeMeta, error) {
	if s, ok := t.schemes[id]; ok {
		return s, nil
	}
	s, e := loadScheme(t.s, id)
	if e != nil {
		return nil, e
	}
	t.schemes[id] = s
	return s, nil
}

func (t *transition) markSchemeDirty(id uint16) {
	t.dirtySchemes[id] = true
}

func (t *transition) loadCode(id uint16) ([]byte, error) {
	if c, ok := t.codes[id]; ok {
		return c, nil
	}
	c, e := loadModuleCode(t.s, id)
	if e != nil {
		return nil, e
	}
	t.codes[id] = c
	return c, nil
}

func (t *transition) loadVault(id uint64) (*vaultState, error) {
	if v, ok := t.vaults[id]; ok {
		return v, nil
	}
	var v vaultState
	found, e := loadKey(t.s, AddrBountyVault, keyVault(id), maxRecordBytes, &v)
	if e != nil || !found {
		return nil, e
	}
	if v.Record.BountyBalance == nil {
		v.Record.BountyBalance = zero()
	}
	if v.Record.WinnerEscrow == nil {
		v.Record.WinnerEscrow = zero()
	}
	if v.ShieldPool == nil {
		v.ShieldPool = zero()
	}
	if v.SwordPool == nil {
		v.SwordPool = zero()
	}
	if v.DefenderYield == nil {
		v.DefenderYield = zero()
	}
	t.vaults[id] = &v
	return &v, nil
}

func (t *transition) loadResv(creator common.Address, config [32]byte) (*reservation, error) {
	rk := resvKey{Creator: creator, Config: config}
	if r, ok := t.resvs[rk]; ok {
		return r, nil
	}
	var r reservation
	found, e := loadKey(t.s, AddrBountyVault, keyResv(creator, config), 4096, &r)
	if e != nil || !found {
		return nil, e
	}
	t.resvs[rk] = &r
	return &r, nil
}

func (t *transition) loadCanary(id uint16, epoch, slot uint64) (*canary, error) {
	ck := canaryKey{SchemeId: id, Epoch: epoch, Slot: slot}
	if c, ok := t.canaries[ck]; ok {
		return c, nil
	}
	var c canary
	found, e := loadKey(t.s, AddrCipherRegistry, keyCanary(id, epoch, slot), maxRecordBytes, &c)
	if e != nil || !found {
		return nil, e
	}
	t.canaries[ck] = &c
	return &c, nil
}

func (t *transition) getCanaryReady(id uint16, epoch uint64, set [32]byte) uint64 {
	ck := counterKey{SchemeId: id, Epoch: epoch, SetHash: set}
	if v, ok := t.cready[ck]; ok {
		return v
	}
	v := DecodeUint64(t.s.GetState(AddrCipherRegistry, keyCanaryReady(id, epoch, set)))
	t.cready[ck] = v
	return v
}

func (t *transition) incCanaryReady(id uint16, epoch uint64, set [32]byte) uint64 {
	v := t.getCanaryReady(id, epoch, set) + 1
	ck := counterKey{SchemeId: id, Epoch: epoch, SetHash: set}
	t.cready[ck] = v
	t.dirtyCReady[ck] = true
	return v
}

func (t *transition) getCanaryBroken(id uint16, epoch uint64, set [32]byte) uint64 {
	ck := counterKey{SchemeId: id, Epoch: epoch, SetHash: set}
	if v, ok := t.cbroken[ck]; ok {
		return v
	}
	v := DecodeUint64(t.s.GetState(AddrCipherRegistry, keyCanaryBroken(id, epoch, set)))
	t.cbroken[ck] = v
	return v
}

func (t *transition) incCanaryBroken(id uint16, epoch uint64, set [32]byte) uint64 {
	v := t.getCanaryBroken(id, epoch, set) + 1
	ck := counterKey{SchemeId: id, Epoch: epoch, SetHash: set}
	t.cbroken[ck] = v
	t.dirtyCBroken[ck] = true
	return v
}

func (t *transition) getCreditAmt(owner common.Address, unlock uint64) *big.Int {
	ck := creditKey{Owner: owner, Unlock: unlock}
	if amt, ok := t.creditAmts[ck]; ok {
		return new(big.Int).Set(amt)
	}
	amt := DecodeUint256(t.s.GetState(AddrBountyVault, keyCreditAmt(owner, unlock)))
	t.creditAmts[ck] = new(big.Int).Set(amt)
	return amt
}

func activeQualifiedVaultCount(s StateBackend, id uint16) uint64 {
	if s == nil {
		return 0
	}
	return DecodeUint64(s.GetState(AddrCipherRegistry, keySchemeActiveQVCount(id)))
}

func (t *transition) loadActiveQV(id uint16) ([]uint64, error) {
	if ids, ok := t.activeQVs[id]; ok {
		return ids, nil
	}
	var ids []uint64
	found, e := loadKey(t.s, AddrCipherRegistry, keySchemeActiveQV(id), maxRecordBytes, &ids)
	if e != nil {
		return nil, e
	}
	if !found {
		ids = nil
	}
	t.activeQVs[id] = ids
	return ids, nil
}

func (t *transition) loadExposureCP(id uint16) (*exposureCheckpoint, error) {
	if cp, ok := t.expCPs[id]; ok {
		return cp, nil
	}
	var cp exposureCheckpoint
	found, e := loadKey(t.s, AddrCipherRegistry, keyExposureCP(id), maxRecordBytes, &cp)
	if e != nil {
		return nil, e
	}
	if !found {
		cp = exposureCheckpoint{}
	}
	if cp.Integral0 == nil {
		cp.Integral0 = zero()
	}
	if cp.ActiveAmt == nil {
		cp.ActiveAmt = zero()
	}
	t.expCPs[id] = &cp
	return &cp, nil
}

func (t *transition) event(addr common.Address, sig string, topics []common.Hash, args abi.Arguments, v ...any) {
	b, e := args.Pack(v...)
	if e != nil {
		panic(e)
	}
	t.logs = append(t.logs, pendingLog{addr, append([]common.Hash{crypto.Keccak256Hash([]byte(sig))}, topics...), b})
}

func (t *transition) deposit() error {
	v := value(t.ctx)
	if v.Sign() <= 0 || checked(v) != nil {
		return ErrInvalidInput
	}
	t.markTotalsDirty()
	t.totals.D.Add(t.totals.D, v)
	if checked(t.totals.D) != nil {
		return ErrOverflow
	}
	if t.ctx.To != AddrBountyVault {
		t.payments = append(t.payments, payment{t.ctx.To, AddrBountyVault, v})
	}
	return nil
}

func (t *transition) award(owner common.Address, amount *big.Int, unlock uint64) error {
	if amount == nil || amount.Sign() == 0 {
		return nil
	}
	if unlock <= t.s.BlockNumber() {
		unlock = 0
	}
	ck := creditKey{Owner: owner, Unlock: unlock}
	cur := t.getCreditAmt(owner, unlock)
	next := new(big.Int).Add(cur, amount)
	if checked(next) != nil {
		return ErrOverflow
	}
	t.markTotalsDirty()
	if unlock == 0 {
		t.totals.C.Add(t.totals.C, amount)
	} else {
		t.totals.E.Add(t.totals.E, amount)
		if cur.Sign() == 0 {
			t.creditIdxAdds[owner] = append(t.creditIdxAdds[owner], unlock)
		}
	}
	t.creditAmts[ck] = next
	t.dirtyCreditAmts[ck] = true
	return nil
}

func (t *transition) burn(amount *big.Int) {
	if amount == nil || amount.Sign() == 0 {
		return
	}
	t.markTotalsDirty()
	t.totals.P.Add(t.totals.P, amount)
	for i := range t.payments {
		p := &t.payments[i]
		if p.From == AddrBountyVault && p.To == AddrBurnSink {
			p.Amount.Add(p.Amount, amount)
			return
		}
	}
	t.payments = append(t.payments, payment{AddrBountyVault, AddrBurnSink, new(big.Int).Set(amount)})
}

func (t *transition) refundCommit(owner common.Address, bond *big.Int) error {
	t.markTotalsDirty()
	t.totals.U.Sub(t.totals.U, bond)
	return t.award(owner, bond, 0)
}

func (t *transition) commit() error {
	if t.ctx.ReadOnly {
		return ErrReadOnly
	}
	if t.totalsDirty {
		if e := t.totals.verify(); e != nil {
			return e
		}
	}
	// Transfers run before any SetState or AddLog so a backend transfer failure
	// leaves state untouched without requiring sub-step rollback inside commit.
	for _, p := range t.payments {
		if e := t.s.Transfer(p.From, p.To, p.Amount); e != nil {
			return e
		}
	}

	if t.regNextDirty {
		t.s.SetState(AddrCipherRegistry, keyRegNext, EncodeUint64(uint64(t.regNext)))
	}
	if t.anchorsDirty {
		t.s.SetState(AddrCipherRegistry, keyAnchorCount, EncodeUint64(uint64(len(t.anchors))))
		for i, id := range t.anchors {
			t.s.SetState(AddrCipherRegistry, keyAnchorIdx(uint64(i)), EncodeUint64(uint64(id)))
		}
	}
	if len(t.dirtyCodes) > 0 {
		ids := sortedUint16Keys(t.dirtyCodes)
		for _, id := range ids {
			WriteBytes(t.s, AddrCipherRegistry, keyCode(id), t.codes[id])
		}
	}
	t.commitPubKeys()
	if len(t.dirtySchemes) > 0 {
		ids := sortedUint16Keys(t.dirtySchemes)
		for _, id := range ids {
			if e := saveKey(t.s, AddrCipherRegistry, keyScheme(id), t.schemes[id]); e != nil {
				return e
			}
		}
	}
	if len(t.canaryKeyAdds) > 0 {
		ks := make([]common.Hash, 0, len(t.canaryKeyAdds))
		for k := range t.canaryKeyAdds {
			ks = append(ks, k)
		}
		sort.Slice(ks, func(i, j int) bool { return bytes.Compare(ks[i][:], ks[j][:]) < 0 })
		for _, k := range ks {
			t.s.SetState(AddrCipherRegistry, k, EncodeUint64(1))
		}
	}
	if len(t.dirtyCanaries) > 0 {
		cks := make([]canaryKey, 0, len(t.dirtyCanaries))
		for k := range t.dirtyCanaries {
			cks = append(cks, k)
		}
		sort.Slice(cks, func(i, j int) bool {
			if cks[i].SchemeId != cks[j].SchemeId {
				return cks[i].SchemeId < cks[j].SchemeId
			}
			if cks[i].Epoch != cks[j].Epoch {
				return cks[i].Epoch < cks[j].Epoch
			}
			return cks[i].Slot < cks[j].Slot
		})
		for _, ck := range cks {
			if e := saveKey(t.s, AddrCipherRegistry, keyCanary(ck.SchemeId, ck.Epoch, ck.Slot), t.canaries[ck]); e != nil {
				return e
			}
		}
	}
	if len(t.dirtyCReady) > 0 {
		cks := sortedCounterKeys(t.dirtyCReady)
		for _, ck := range cks {
			t.s.SetState(AddrCipherRegistry, keyCanaryReady(ck.SchemeId, ck.Epoch, ck.SetHash), EncodeUint64(t.cready[ck]))
		}
	}
	if len(t.dirtyCBroken) > 0 {
		cks := sortedCounterKeys(t.dirtyCBroken)
		for _, ck := range cks {
			t.s.SetState(AddrCipherRegistry, keyCanaryBroken(ck.SchemeId, ck.Epoch, ck.SetHash), EncodeUint64(t.cbroken[ck]))
		}
	}
	if len(t.dirtyEpochSnapshots) > 0 {
		epochs := make([]uint64, 0, len(t.dirtyEpochSnapshots))
		for ep := range t.dirtyEpochSnapshots {
			epochs = append(epochs, ep)
		}
		sort.Slice(epochs, func(i, j int) bool { return epochs[i] < epochs[j] })
		for _, ep := range epochs {
			if e := saveKey(t.s, AddrCipherRegistry, keyEpochSnapshot(ep), t.epochSnapshots[ep]); e != nil {
				return e
			}
		}
	}
	if len(t.dirtyGovDigests) > 0 {
		ds := make([][32]byte, 0, len(t.dirtyGovDigests))
		for d := range t.dirtyGovDigests {
			ds = append(ds, d)
		}
		sort.Slice(ds, func(i, j int) bool { return bytes.Compare(ds[i][:], ds[j][:]) < 0 })
		for _, d := range ds {
			t.s.SetState(AddrCipherRegistry, keyGovDigest(d), EncodeUint64(1))
		}
	}
	if t.nextVaultDirty {
		t.s.SetState(AddrBountyVault, keyVaultNext, EncodeUint64(t.nextVault))
	}
	if len(t.dirtyExpCPs) > 0 {
		ids := sortedUint16Keys(t.dirtyExpCPs)
		for _, id := range ids {
			if e := saveKey(t.s, AddrCipherRegistry, keyExposureCP(id), t.expCPs[id]); e != nil {
				return e
			}
		}
	}
	if len(t.dirtyActiveQVs) > 0 {
		ids := sortedUint16Keys(t.dirtyActiveQVs)
		for _, id := range ids {
			list := t.activeQVs[id]
			if e := saveKey(t.s, AddrCipherRegistry, keySchemeActiveQV(id), list); e != nil {
				return e
			}
			t.s.SetState(AddrCipherRegistry, keySchemeActiveQVCount(id), EncodeUint64(uint64(len(list))))
		}
	}
	if len(t.dirtyResvs) > 0 {
		rks := make([]resvKey, 0, len(t.dirtyResvs))
		for rk := range t.dirtyResvs {
			rks = append(rks, rk)
		}
		sort.Slice(rks, func(i, j int) bool {
			if cmp := bytes.Compare(rks[i].Creator[:], rks[j].Creator[:]); cmp != 0 {
				return cmp < 0
			}
			return bytes.Compare(rks[i].Config[:], rks[j].Config[:]) < 0
		})
		for _, rk := range rks {
			if e := saveKey(t.s, AddrBountyVault, keyResv(rk.Creator, rk.Config), t.resvs[rk]); e != nil {
				return e
			}
		}
	}
	if len(t.dirtyVaults) > 0 {
		vids := make([]uint64, 0, len(t.dirtyVaults))
		for id := range t.dirtyVaults {
			vids = append(vids, id)
		}
		sort.Slice(vids, func(i, j int) bool { return vids[i] < vids[j] })
		for _, id := range vids {
			v := t.vaults[id]
			if e := saveKey(t.s, AddrBountyVault, keyVault(id), v); e != nil {
				return e
			}
			if v != nil && v.Qualified {
				meta := (uint64(1) << 32) | uint64(v.Record.SchemeId)
				t.s.SetState(AddrBountyVault, keyVaultMeta(id), EncodeUint64(meta))
			}
		}
	}
	if len(t.dirtyCreditAmts) > 0 {
		cks := make([]creditKey, 0, len(t.dirtyCreditAmts))
		for ck := range t.dirtyCreditAmts {
			cks = append(cks, ck)
		}
		sort.Slice(cks, func(i, j int) bool {
			if cmp := bytes.Compare(cks[i].Owner[:], cks[j].Owner[:]); cmp != 0 {
				return cmp < 0
			}
			return cks[i].Unlock < cks[j].Unlock
		})
		for _, ck := range cks {
			amt := t.creditAmts[ck]
			if amt == nil {
				amt = zero()
			}
			h, e := EncodeUint256(amt)
			if e != nil {
				return e
			}
			t.s.SetState(AddrBountyVault, keyCreditAmt(ck.Owner, ck.Unlock), h)
		}
	}
	if len(t.creditCompacts) > 0 {
		addrs := make([]common.Address, 0, len(t.creditCompacts))
		for addr := range t.creditCompacts {
			addrs = append(addrs, addr)
		}
		sort.Slice(addrs, func(i, j int) bool { return bytes.Compare(addrs[i][:], addrs[j][:]) < 0 })
		for _, addr := range addrs {
			cc := t.creditCompacts[addr]
			if cc.newCount != cc.oldCount {
				idxs := make([]uint64, 0, len(cc.slots))
				for idx := range cc.slots {
					if idx < cc.newCount {
						idxs = append(idxs, idx)
					}
				}
				sort.Slice(idxs, func(i, j int) bool { return idxs[i] < idxs[j] })
				for _, idx := range idxs {
					t.s.SetState(AddrBountyVault, keyCreditUnlockIdx(addr, idx), EncodeUint64(cc.slots[idx]))
				}
				for i := cc.newCount; i < cc.oldCount; i++ {
					t.s.SetState(AddrBountyVault, keyCreditUnlockIdx(addr, i), common.Hash{})
				}
				t.s.SetState(AddrBountyVault, keyCreditUnlockCount(addr), EncodeUint64(cc.newCount))
			}
			t.s.SetState(AddrBountyVault, keyCreditCursor(addr), EncodeUint64(cc.newCursor))
		}
	}
	if len(t.creditIdxAdds) > 0 {
		addrs := make([]common.Address, 0, len(t.creditIdxAdds))
		for addr := range t.creditIdxAdds {
			addrs = append(addrs, addr)
		}
		sort.Slice(addrs, func(i, j int) bool { return bytes.Compare(addrs[i][:], addrs[j][:]) < 0 })
		for _, addr := range addrs {
			adds := t.creditIdxAdds[addr]
			cur := DecodeUint64(t.s.GetState(AddrBountyVault, keyCreditUnlockCount(addr)))
			for i, u := range adds {
				t.s.SetState(AddrBountyVault, keyCreditUnlockIdx(addr, cur+uint64(i)), EncodeUint64(u))
			}
			t.s.SetState(AddrBountyVault, keyCreditUnlockCount(addr), EncodeUint64(cur+uint64(len(adds))))
		}
	}
	if t.totalsDirty {
		if e := writeTotals(t.s, t.totals); e != nil {
			return e
		}
	}
	for _, l := range t.logs {
		t.s.AddLog(l.Addr, l.Topics, l.Data)
	}
	return nil
}

func sortedUint16Keys(m map[uint16]bool) []uint16 {
	out := make([]uint16, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func sortedCounterKeys(m map[counterKey]bool) []counterKey {
	out := make([]counterKey, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SchemeId != out[j].SchemeId {
			return out[i].SchemeId < out[j].SchemeId
		}
		if out[i].Epoch != out[j].Epoch {
			return out[i].Epoch < out[j].Epoch
		}
		return bytes.Compare(out[i].SetHash[:], out[j].SetHash[:]) < 0
	})
	return out
}

func (t *transition) claim() error {
	_, e := t.claimRange(0, maxClaimScanBatch, true)
	return e
}

func (t *transition) claimRange(start, maxScan uint64, useCursor bool) (*big.Int, error) {
	caller := t.ctx.Caller
	now := t.s.BlockNumber()
	paid := zero()

	amt0 := t.getCreditAmt(caller, 0)
	if amt0.Sign() > 0 {
		t.markTotalsDirty()
		paid.Add(paid, amt0)
		t.totals.C.Sub(t.totals.C, amt0)
		ck0 := creditKey{Owner: caller, Unlock: 0}
		t.creditAmts[ck0] = zero()
		t.dirtyCreditAmts[ck0] = true
	}

	oldCount := DecodeUint64(t.s.GetState(AddrBountyVault, keyCreditUnlockCount(caller)))
	if !useCursor && ((oldCount == 0 && start > 0) || (oldCount > 0 && start >= oldCount)) {
		return nil, ErrInvalidInput
	}
	if oldCount > 0 && maxScan > 0 {
		if maxScan > maxClaimScanBatch {
			maxScan = maxClaimScanBatch
		}
		n := oldCount
		idx := start
		if useCursor {
			idx = DecodeUint64(t.s.GetState(AddrBountyVault, keyCreditCursor(caller))) % n
		}
		readCache := make(map[uint64]uint64)
		dirtySlots := make(map[uint64]uint64)
		getSlot := func(k uint64) uint64 {
			if v, ok := readCache[k]; ok {
				return v
			}
			v := DecodeUint64(t.s.GetState(AddrBountyVault, keyCreditUnlockIdx(caller, k)))
			readCache[k] = v
			return v
		}
		scanned := uint64(0)
		for scanned < maxScan && n > 0 {
			if idx >= n {
				if !useCursor {
					break
				}
				idx = 0
			}
			scanned++
			u := getSlot(idx)
			if u == 0 || u <= now {
				if u > 0 {
					amt := t.getCreditAmt(caller, u)
					if amt.Sign() > 0 {
						t.markTotalsDirty()
						paid.Add(paid, amt)
						t.totals.E.Sub(t.totals.E, amt)
					}
					ck := creditKey{Owner: caller, Unlock: u}
					t.creditAmts[ck] = zero()
					t.dirtyCreditAmts[ck] = true
				}
				if idx < n-1 {
					tail := getSlot(n - 1)
					readCache[idx] = tail
					dirtySlots[idx] = tail
				}
				delete(readCache, n-1)
				delete(dirtySlots, n-1)
				n--
				// Keep idx at the same position to visit the swapped-in tail on the next step.
				continue
			}
			idx++
		}
		newCursor := uint64(0)
		if n > 0 {
			newCursor = idx % n
		}
		t.creditCompacts[caller] = creditCompact{
			oldCount:  oldCount,
			newCount:  n,
			newCursor: newCursor,
			slots:     dirtySlots,
		}
	}
	if paid.Sign() == 0 {
		// When a full cursor page of locked entries was scanned and more pages remain,
		// succeed with zero payout so commit() persists the advanced cursor for next call.
		if useCursor && oldCount > maxClaimScanBatch {
			return zero(), nil
		}
		return nil, ErrInvalidInput
	}
	t.markTotalsDirty()
	t.totals.P.Add(t.totals.P, paid)
	t.payments = append(t.payments, payment{AddrBountyVault, caller, paid})
	return paid, nil
}

func PendingCredit(s StateBackend, owner common.Address) (*big.Int, error) {
	if s == nil {
		return nil, ErrInvalidInput
	}
	now := s.BlockNumber()
	total := DecodeUint256(s.GetState(AddrBountyVault, keyCreditAmt(owner, 0)))
	count := DecodeUint64(s.GetState(AddrBountyVault, keyCreditUnlockCount(owner)))
	for i := uint64(0); i < count; i++ {
		u := DecodeUint64(s.GetState(AddrBountyVault, keyCreditUnlockIdx(owner, i)))
		if u > 0 && u <= now {
			amt := DecodeUint256(s.GetState(AddrBountyVault, keyCreditAmt(owner, u)))
			total.Add(total, amt)
		}
	}
	return total, nil
}
