// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"encoding/json"
	"fmt"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"math/big"
)

type credit struct {
	Owner  common.Address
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
	Owner  common.Address
	Amount *big.Int
}
type vaultState struct {
	Record        Vault
	Pinned        SchemeRecord
	Code          []byte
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
type vaultLedger struct {
	Vaults       []vaultState
	Reservations []reservation
	Credits      []credit
	NextVault    uint64
	D            *big.Int
	P            *big.Int
	PBond        *big.Int
}
type AccountingTotals struct{ D, B, E, U, PBond, C, P, ShieldPool, SwordPool, DefenderYield *big.Int }

func zero() *big.Int { return new(big.Int) }
func value(c CallContext) *big.Int {
	if c.Value == nil {
		return zero()
	}
	return new(big.Int).Set(c.Value)
}
func readLedger(s StateBackend) (vaultLedger, error) {
	l := vaultLedger{NextVault: 1, D: zero(), P: zero(), PBond: zero()}
	e := load(s, AddrBountyVault, "vaults-v1", &l)
	return l, e
}
func (l *vaultLedger) find(id uint64) *vaultState {
	for i := range l.Vaults {
		if l.Vaults[i].Record.VaultId == id {
			return &l.Vaults[i]
		}
	}
	return nil
}
func totals(l *vaultLedger, r *registryState) AccountingTotals {
	a := AccountingTotals{new(big.Int).Set(l.D), zero(), zero(), zero(), zero(), zero(), new(big.Int).Set(l.P), zero(), zero(), zero()}
	for i := range l.Vaults {
		v := &l.Vaults[i]
		a.B.Add(a.B, v.Record.BountyBalance)
		a.E.Add(a.E, v.Record.WinnerEscrow)
		a.ShieldPool.Add(a.ShieldPool, v.ShieldPool)
		a.SwordPool.Add(a.SwordPool, v.SwordPool)
		a.DefenderYield.Add(a.DefenderYield, v.DefenderYield)
		for _, c := range v.Slots {
			if c != nil {
				a.U.Add(a.U, c.Bond)
			}
		}
	}
	for _, c := range l.Credits {
		if c.Unlock == 0 {
			a.C.Add(a.C, c.Amount)
		} else {
			a.E.Add(a.E, c.Amount)
		}
	}
	for i := range r.Schemes {
		s := &r.Schemes[i]
		if s.Promotion != nil && !s.Promotion.Resolved {
			a.PBond.Add(a.PBond, s.Promotion.Bond)
		}
		for j := range s.Canaries {
			for _, c := range s.Canaries[j].Slots {
				if c != nil {
					a.U.Add(a.U, c.Bond)
				}
			}
		}
	}
	return a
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
	l, e := readLedger(s)
	if e != nil {
		return e
	}
	r, e := readRegistry(s)
	if e != nil {
		return e
	}
	return totals(&l, &r).verify()
}
func GetAccountingTotals(s StateBackend) (AccountingTotals, error) {
	l, e := readLedger(s)
	if e != nil {
		return AccountingTotals{}, e
	}
	r, e := readRegistry(s)
	if e != nil {
		return AccountingTotals{}, e
	}
	return totals(&l, &r), nil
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
	r           registryState
	l           vaultLedger
	logs        []pendingLog
	payments    []payment
}

func newTransition(s StateBackend, c CallContext) (*transition, error) {
	if s == nil {
		return nil, ErrInvalidInput
	}
	r, e := readRegistry(s)
	if e != nil {
		return nil, e
	}
	l, e := readLedger(s)
	if e != nil {
		return nil, e
	}
	return &transition{s: s, ctx: c, r: r, l: l}, nil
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
	t.l.D.Add(t.l.D, v)
	if checked(t.l.D) != nil {
		return ErrOverflow
	}
	if t.ctx.To != AddrBountyVault {
		t.payments = append(t.payments, payment{t.ctx.To, AddrBountyVault, v})
	}
	return nil
}
func (t *transition) award(owner common.Address, amount *big.Int, unlock uint64) {
	if amount.Sign() == 0 {
		return
	}
	if unlock <= t.s.BlockNumber() {
		unlock = 0
	}
	for i := range t.l.Credits {
		c := &t.l.Credits[i]
		if c.Owner == owner && c.Unlock == unlock {
			c.Amount.Add(c.Amount, amount)
			return
		}
	}
	t.l.Credits = append(t.l.Credits, credit{owner, new(big.Int).Set(amount), unlock})
}
func (t *transition) burn(amount *big.Int) {
	if amount.Sign() == 0 {
		return
	}
	t.l.P.Add(t.l.P, amount)
	for i := range t.payments {
		p := &t.payments[i]
		if p.From == AddrBountyVault && p.To == AddrBurnSink {
			p.Amount.Add(p.Amount, amount)
			return
		}
	}
	t.payments = append(t.payments, payment{AddrBountyVault, AddrBurnSink, new(big.Int).Set(amount)})
}
func (t *transition) commit() error {
	if t.ctx.ReadOnly {
		return ErrReadOnly
	}
	a := totals(&t.l, &t.r)
	if e := a.verify(); e != nil {
		return e
	}
	t.l.PBond.Set(a.PBond)
	rb, e := json.Marshal(t.r)
	if e != nil {
		return e
	}
	lb, e := json.Marshal(t.l)
	if e != nil {
		return e
	}
	if len(rb) > 64<<20 || len(lb) > 64<<20 {
		return ErrOverflow
	}
	// State and logs are deferred until every transfer succeeds. The outer EVM
	// snapshot is required to revert earlier transfers if a backend fails later.
	for _, p := range t.payments {
		if e = t.s.Transfer(p.From, p.To, p.Amount); e != nil {
			return e
		}
	}
	WriteBytes(t.s, AddrCipherRegistry, SlotKey([]byte("registry-v1")), rb)
	WriteBytes(t.s, AddrBountyVault, SlotKey([]byte("vaults-v1")), lb)
	for _, l := range t.logs {
		t.s.AddLog(l.Addr, l.Topics, l.Data)
	}
	return nil
}
func (t *transition) claim() error {
	n := zero()
	for i := range t.l.Credits {
		c := &t.l.Credits[i]
		if c.Owner == t.ctx.Caller && (c.Unlock == 0 || c.Unlock <= t.s.BlockNumber()) {
			n.Add(n, c.Amount)
			c.Amount.SetInt64(0)
		}
	}
	if n.Sign() == 0 {
		return ErrInvalidInput
	}
	t.l.P.Add(t.l.P, n)
	t.payments = append(t.payments, payment{AddrBountyVault, t.ctx.Caller, n})
	return nil
}
func PendingCredit(s StateBackend, owner common.Address) (*big.Int, error) {
	l, e := readLedger(s)
	if e != nil {
		return nil, e
	}
	n := zero()
	for _, c := range l.Credits {
		if c.Owner == owner && (c.Unlock == 0 || c.Unlock <= s.BlockNumber()) {
			n.Add(n, c.Amount)
		}
	}
	return n, nil
}
