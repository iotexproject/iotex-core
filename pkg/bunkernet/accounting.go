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

type creditEntry struct {
	Amount *big.Int
	Unlock uint64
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
	maxRecordBytes  = 1 << 20
	creditChunkSize = 256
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
func keySchemeQVCount(id uint16) common.Hash { return SlotKey([]byte("bn:scheme:qvcount:"), u16(id)) }
func keySchemeQVIdx(id uint16, i uint64) common.Hash {
	return SlotKey([]byte("bn:scheme:qv:"), u16(id), u64(i))
}
func keyVault(id uint64) common.Hash { return SlotKey([]byte("bn:vault:"), u64(id)) }
func keyResv(creator common.Address, config [32]byte) common.Hash {
	return SlotKey([]byte("bn:resv:"), creator[:], config[:])
}
func keyCreditChunkCount(owner common.Address) common.Hash {
	return SlotKey([]byte("bn:credit:cnt:"), owner[:])
}
func keyCreditChunk(owner common.Address, idx uint64) common.Hash {
	return SlotKey([]byte("bn:credit:"), owner[:], u64(idx))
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
	credits             map[common.Address][]creditEntry
	dirtyCredits        map[common.Address]bool
	schemeQVAdds        map[uint16][]uint64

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
		vaults:              make(map[uint64]*vaultState),
		dirtyVaults:         make(map[uint64]bool),
		resvs:               make(map[resvKey]*reservation),
		dirtyResvs:          make(map[resvKey]bool),
		credits:             make(map[common.Address][]creditEntry),
		dirtyCredits:        make(map[common.Address]bool),
		schemeQVAdds:        make(map[uint16][]uint64),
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

func readCredits(s StateBackend, owner common.Address) ([]creditEntry, error) {
	count := DecodeUint64(s.GetState(AddrBountyVault, keyCreditChunkCount(owner)))
	if count == 0 {
		return nil, nil
	}
	out := make([]creditEntry, 0, min(count, 4096))
	for i := uint64(0); i < count; i++ {
		var chunk []creditEntry
		found, e := loadKey(s, AddrBountyVault, keyCreditChunk(owner, i), maxRecordBytes, &chunk)
		if e != nil {
			return nil, e
		}
		if found {
			out = append(out, chunk...)
		}
	}
	return out, nil
}

func writeCredits(s StateBackend, owner common.Address, cs []creditEntry) error {
	oldCount := DecodeUint64(s.GetState(AddrBountyVault, keyCreditChunkCount(owner)))
	newCount := uint64(0)
	if len(cs) > 0 {
		newCount = uint64((len(cs) + creditChunkSize - 1) / creditChunkSize)
	}
	for i := uint64(0); i < newCount; i++ {
		start := int(i) * creditChunkSize
		end := min(start+creditChunkSize, len(cs))
		if e := saveKey(s, AddrBountyVault, keyCreditChunk(owner, i), cs[start:end]); e != nil {
			return e
		}
	}
	for i := newCount; i < oldCount; i++ {
		WriteBytes(s, AddrBountyVault, keyCreditChunk(owner, i), nil)
	}
	s.SetState(AddrBountyVault, keyCreditChunkCount(owner), EncodeUint64(newCount))
	return nil
}

func (t *transition) loadCredits(owner common.Address) ([]creditEntry, error) {
	if cs, ok := t.credits[owner]; ok {
		return cs, nil
	}
	cs, e := readCredits(t.s, owner)
	if e != nil {
		return nil, e
	}
	t.credits[owner] = cs
	return cs, nil
}

func (t *transition) qualifiedVaultIDs(id uint16) []uint64 {
	count := DecodeUint64(t.s.GetState(AddrCipherRegistry, keySchemeQVCount(id)))
	extra := t.schemeQVAdds[id]
	ids := make([]uint64, 0, count+uint64(len(extra)))
	for i := uint64(0); i < count; i++ {
		ids = append(ids, DecodeUint64(t.s.GetState(AddrCipherRegistry, keySchemeQVIdx(id, i))))
	}
	return append(ids, extra...)
}

func (t *transition) addQualifiedVault(id uint16, vid uint64) {
	t.schemeQVAdds[id] = append(t.schemeQVAdds[id], vid)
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
	cs, e := t.loadCredits(owner)
	if e != nil {
		return e
	}
	if unlock <= t.s.BlockNumber() {
		unlock = 0
	}
	t.markTotalsDirty()
	if unlock == 0 {
		t.totals.C.Add(t.totals.C, amount)
	} else {
		t.totals.E.Add(t.totals.E, amount)
	}
	t.dirtyCredits[owner] = true
	for i := range cs {
		if cs[i].Unlock == unlock {
			cs[i].Amount.Add(cs[i].Amount, amount)
			return nil
		}
	}
	t.credits[owner] = append(cs, creditEntry{Amount: new(big.Int).Set(amount), Unlock: unlock})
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
	if t.nextVaultDirty {
		t.s.SetState(AddrBountyVault, keyVaultNext, EncodeUint64(t.nextVault))
	}
	if len(t.schemeQVAdds) > 0 {
		ids := make([]uint16, 0, len(t.schemeQVAdds))
		for id := range t.schemeQVAdds {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			adds := t.schemeQVAdds[id]
			cur := DecodeUint64(t.s.GetState(AddrCipherRegistry, keySchemeQVCount(id)))
			for i, vid := range adds {
				t.s.SetState(AddrCipherRegistry, keySchemeQVIdx(id, cur+uint64(i)), EncodeUint64(vid))
			}
			t.s.SetState(AddrCipherRegistry, keySchemeQVCount(id), EncodeUint64(cur+uint64(len(adds))))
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
			if e := saveKey(t.s, AddrBountyVault, keyVault(id), t.vaults[id]); e != nil {
				return e
			}
		}
	}
	if len(t.dirtyCredits) > 0 {
		addrs := make([]common.Address, 0, len(t.dirtyCredits))
		for addr := range t.dirtyCredits {
			addrs = append(addrs, addr)
		}
		sort.Slice(addrs, func(i, j int) bool { return bytes.Compare(addrs[i][:], addrs[j][:]) < 0 })
		for _, addr := range addrs {
			cs := t.credits[addr]
			filtered := make([]creditEntry, 0, len(cs))
			for _, c := range cs {
				if c.Amount != nil && c.Amount.Sign() > 0 {
					filtered = append(filtered, c)
				}
			}
			if e := writeCredits(t.s, addr, filtered); e != nil {
				return e
			}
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
	cs, e := t.loadCredits(t.ctx.Caller)
	if e != nil {
		return e
	}
	n := zero()
	now := t.s.BlockNumber()
	remaining := make([]creditEntry, 0, len(cs))
	t.markTotalsDirty()
	for _, c := range cs {
		if c.Amount == nil || c.Amount.Sign() == 0 {
			continue
		}
		if c.Unlock == 0 || c.Unlock <= now {
			n.Add(n, c.Amount)
			if c.Unlock == 0 {
				t.totals.C.Sub(t.totals.C, c.Amount)
			} else {
				t.totals.E.Sub(t.totals.E, c.Amount)
			}
		} else {
			remaining = append(remaining, c)
		}
	}
	if n.Sign() == 0 {
		return ErrInvalidInput
	}
	t.credits[t.ctx.Caller] = remaining
	t.dirtyCredits[t.ctx.Caller] = true
	t.totals.P.Add(t.totals.P, n)
	t.payments = append(t.payments, payment{AddrBountyVault, t.ctx.Caller, n})
	return nil
}

func PendingCredit(s StateBackend, owner common.Address) (*big.Int, error) {
	if s == nil {
		return nil, ErrInvalidInput
	}
	cs, e := readCredits(s, owner)
	if e != nil {
		return nil, e
	}
	n := zero()
	now := s.BlockNumber()
	for _, c := range cs {
		if c.Amount != nil && (c.Unlock == 0 || c.Unlock <= now) {
			n.Add(n, c.Amount)
		}
	}
	return n, nil
}
