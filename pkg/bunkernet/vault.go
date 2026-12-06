// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

type Vault struct {
	VaultId                 uint64
	SchemeId                uint16
	Mode                    ChallengeMode
	Status                  VaultStatus
	Creator                 common.Address
	BountyBalance           *big.Int
	CreatedBlock            uint64
	LockUntilBlock          uint64
	PinnedCodeHash          [32]byte
	BrokenBlock             uint64
	Winner                  common.Address
	WinnerEscrow            *big.Int
	QualificationCommitment [32]byte
	ActiveUnrevealedCommits uint32
	ChallengePubKey         []byte
	OracleCorpusRoot        [32]byte
	TargetHash              [32]byte
	SeedInputHash           [32]byte
	CorpusURI               string
}
type BountyVaultRegistry struct {
	Backend     StateBackend
	Context     CallContext
	IsBunkerNet bool
	Cache       *SandboxCache
}
type BountyVaultRegistryPrecompile = BountyVaultRegistry

func (p *BountyVaultRegistry) RequiredGas(input []byte) uint64 {
	m, a, e := decodeCall(&VaultABI, input)
	if e != nil {
		return rv64im.GasBase
	}
	gas := basePrecompileGas(m.StateMutability == "view", len(input))
	if p.Backend == nil || m.StateMutability == "view" {
		return gas
	}
	switch m.Name {
	case "createSignatureVault":
		r, err := readRegistry(p.Backend)
		if err != nil {
			return gas
		}
		s := r.find(a[0].(uint16))
		if s == nil {
			return gas
		}
		_, g := selfTestsGas(p.Backend, s.Record, s.Code, a[2].([]byte), a[6].([]byte), a[7].([]byte), a[5].(uint64), p.IsBunkerNet, p.Cache)
		gas += g
	case "createHashVault":
		r, err := readRegistry(p.Backend)
		if err != nil {
			return gas
		}
		s := r.find(a[0].(uint16))
		if s == nil || s.Record.Kind != Hash {
			return gas
		}
		mode := ChallengeMode(a[1].(uint8))
		seed := a[4].([]byte)
		effective := bytes.Clone(seed)
		if mode == CanonicalPreimage {
			if !s.Materialized {
				return gas
			}
			effective = s.CanonicalSeed[:]
		} else if mode == HashCollision && len(seed) > 0 {
			h := p.Backend.BlockHash(a[3].(uint64))
			effective = append(h[:], seed...)
		}
		if len(effective) > 0 {
			x := hashModuleCached(s.Record, s.Code, effective, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
			y := hashModuleCached(s.Record, s.Code, effective, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
			flip := bytes.Clone(effective)
			flip[0] ^= 1
			z := hashModuleCached(s.Record, s.Code, flip, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
			gas += x.GasUsed + y.GasUsed + z.GasUsed
		}
	case "submitAttackTicket", "revealBreak":
		l, err := readLedger(p.Backend)
		if err != nil {
			return gas
		}
		v := l.find(a[0].(uint64))
		if v == nil {
			return gas
		}
		proofIdx := 1
		if m.Name == "revealBreak" {
			proofIdx = 3
		}
		proof := a[proofIdx].([]byte)
		r, _ := readRegistry(p.Backend)
		tr := transition{s: p.Backend, ctx: p.Context, isBunkerNet: p.IsBunkerNet, cache: p.Cache, r: r, l: l}
		_, g := tr.proofWithGas(v, proof)
		gas += g
	}
	return gas
}
func GetVault(s StateBackend, id uint64) (Vault, error) {
	l, e := readLedger(s)
	if e != nil {
		return Vault{}, e
	}
	v := l.find(id)
	if v == nil {
		return Vault{}, ErrInvalidInput
	}
	return v.Record, nil
}
func (p *BountyVaultRegistry) Run(input []byte) ([]byte, error) {
	m, a, e := decodeCall(&VaultABI, input)
	if e != nil {
		return nil, e
	}
	if p.Context.To != AddrBountyVault {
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
	case "reserveChallenge":
		h := a[0].([32]byte)
		for _, r := range t.l.Reservations {
			if r.Creator == p.Context.Caller && r.Config == h {
				return nil, ErrInvalidInput
			}
		}
		anchor, err := addHeight(p.Backend.BlockNumber(), 24)
		if err != nil {
			return nil, err
		}
		t.l.Reservations = append(t.l.Reservations, reservation{p.Context.Caller, h, anchor, false})
		out = []any{anchor}
	case "createSignatureVault":
		id, err := t.createVault(a[0].(uint16), SigEUFCMA, a[1].(uint64), a[5].(uint64), a[2].([]byte), nil, a[3].([32]byte), a[4].(string), a[6].([]byte), a[7].([]byte))
		e = err
		out = []any{id}
	case "createHashVault":
		id, err := t.createVault(a[0].(uint16), ChallengeMode(a[1].(uint8)), a[2].(uint64), a[3].(uint64), nil, a[4].([]byte), [32]byte{}, a[5].(string), nil, nil)
		e = err
		out = []any{id}
	case "claimCredit":
		e = t.claim()
	case "pendingCredit":
		n, err := PendingCredit(p.Backend, a[0].(common.Address))
		e = err
		out = []any{n}
	case "accountingTotals":
		out = totals(&t.l, &t.r).values()
	case "schemeSurvivedBountyBlocks":
		n, _, err := t.exposure(a[0].(uint16), 0)
		e = err
		out = []any{n}
	default:
		v := t.l.find(a[0].(uint64))
		if v == nil {
			return nil, ErrInvalidInput
		}
		switch m.Name {
		case "getVault":
			out = []any{v.Record}
		case "survivedBountyBlocks":
			out = []any{t.survived(v)}
		case "topUpBounty":
			if e = t.activeDeposit(v); e == nil {
				v.Record.BountyBalance.Add(v.Record.BountyBalance, val)
				if v.Record.LockUntilBlock-p.Backend.BlockNumber() >= MinLockBlocks {
					v.Tranches = append(v.Tranches, tranche{val, p.Backend.BlockNumber()})
				}
				t.event(AddrBountyVault, "BountyToppedUp(uint64,address,uint256,uint256)", []common.Hash{EncodeUint64(v.Record.VaultId), EncodeAddress(p.Context.Caller)}, arguments("uint256", "uint256"), val, v.Record.BountyBalance)
			}
		case "backShield", "backSword":
			if e = t.activeDeposit(v); e == nil {
				if m.Name == "backShield" {
					v.ShieldPool.Add(v.ShieldPool, val)
					v.Shield = addBacker(v.Shield, p.Context.Caller, val)
				} else {
					v.SwordPool.Add(v.SwordPool, val)
					v.Sword = addBacker(v.Sword, p.Context.Caller, val)
				}
			}
		case "submitAttackTicket":
			if val.Cmp(MinAttackTicketFee) < 0 {
				return nil, ErrInvalidInput
			}
			if e = t.activeDeposit(v); e != nil {
				return nil, e
			}
			share := new(big.Int).Div(new(big.Int).Mul(val, big.NewInt(4)), big.NewInt(10))
			v.Record.BountyBalance.Add(v.Record.BountyBalance, share)
			v.DefenderYield.Add(v.DefenderYield, share)
			t.burn(new(big.Int).Sub(val, new(big.Int).Mul(share, big.NewInt(2))))
			valid := t.proof(v, a[1].([]byte))
			if valid {
				e = t.breakVault(v, 0)
			}
			out = []any{valid}
		case "commitBreak":
			id, err := t.commitBreak(v, a[1].([32]byte))
			e = err
			out = []any{id}
		case "revealBreak":
			if v.Record.Status != Active {
				return nil, ErrInvalidInput
			}
			c, _ := findCommit(&v.Slots, a[1].(uint64))
			if c == nil || c.Owner != p.Context.Caller || p.Backend.BlockNumber() < c.Block || p.Backend.BlockNumber()-c.Block < 24 || p.Backend.BlockNumber()-c.Block > 1440 || c.Hash != CommitHash(p.Backend.ChainID(), v.Record, p.Context.Caller, a[2].([32]byte), a[3].([]byte)) || !t.proof(v, a[3].([]byte)) {
				return nil, ErrInvalidInput
			}
			e = t.breakVault(v, c.Id)
		case "slashExpiredCommit":
			c, i := findCommit(&v.Slots, a[1].(uint64))
			if c == nil || !expired(c, p.Backend.BlockNumber()) || v.Record.Status != Active {
				return nil, ErrInvalidInput
			}
			t.slash(v, c)
			v.Slots[i] = nil
			v.Record.ActiveUnrevealedCommits--
		case "pruneExpiredCommits":
			if v.Record.Status != Active {
				return nil, ErrInvalidInput
			}
			t.prune(v)
		case "releaseAward":
			if v.Record.Status != Broken || p.Backend.BlockNumber() < v.Record.LockUntilBlock || v.Record.WinnerEscrow.Sign() == 0 {
				return nil, ErrInvalidInput
			}
			t.award(v.Record.Winner, v.Record.WinnerEscrow, 0)
			v.Record.WinnerEscrow.SetInt64(0)
		case "withdrawExpiredVault":
			if v.Record.Status != Active || p.Context.Caller != v.Record.Creator || p.Backend.BlockNumber() < v.Record.LockUntilBlock {
				return nil, ErrInvalidInput
			}
			t.prune(v)
			if v.Record.ActiveUnrevealedCommits != 0 {
				return nil, ErrInvalidInput
			}
			v.Record.Status = Withdrawn
			withdrawnAmount := new(big.Int).Set(v.Record.BountyBalance)
			t.award(v.Record.Creator, v.Record.BountyBalance, 0)
			v.Record.BountyBalance.SetInt64(0)
			t.settlePools(v, false)
			t.event(AddrBountyVault, "VaultWithdrawn(uint64,address,uint256)", []common.Hash{EncodeUint64(v.Record.VaultId), EncodeAddress(v.Record.Creator)}, arguments("uint256"), withdrawnAmount)
		default:
			return nil, ErrInvalidInput
		}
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

// ChallengeConfigHash commits the exact IIP-67 v3 creation configuration.
func ChallengeConfigHash(id uint16, creator common.Address, lock uint64, mode ChallengeMode, pk, seed []byte) [32]byte {
	return digest(u16(id), creator[:], u64(lock), []byte{byte(mode)}, u32(uint32(len(pk))), pk, u32(uint32(len(seed))), seed)
}
func SelfTestDigests(chain uint64, id uint16, anchor common.Hash, pk []byte) ([32]byte, [32]byte) {
	h := crypto.Keccak256Hash(pk)
	return digest([]byte("IoTeX-IIP67-SelfTest-A-v3"), anchor[:], u64(chain), AddrCipherRegistry[:], u16(id), h[:]), digest([]byte("IoTeX-IIP67-SelfTest-B-v3"), anchor[:], u64(chain), AddrCipherRegistry[:], u16(id), h[:])
}
func TargetDigest(chain uint64, v Vault, caller common.Address) [32]byte {
	return digest([]byte("IoTeX-BunkerNet-EUFCMA-v3"), u64(chain), AddrBountyVault[:], u16(v.SchemeId), []byte{byte(v.Mode)}, u64(v.VaultId), caller[:])
}
func CommitHash(chain uint64, v Vault, caller common.Address, salt [32]byte, proof []byte) [32]byte {
	h := crypto.Keccak256Hash(proof)
	return crypto.Keccak256Hash([]byte("IoTeX-BunkerNet-Commit-v3"), u64(chain), AddrBountyVault[:], u16(v.SchemeId), []byte{byte(v.Mode)}, u64(v.VaultId), caller[:], salt[:], h[:])
}
func selfTests(s StateBackend, r SchemeRecord, code, pk, a, b []byte, anchor uint64, isBunkerNet bool) bool {
	ok, _ := selfTestsGas(s, r, code, pk, a, b, anchor, isBunkerNet, nil)
	return ok
}
func selfTestsGas(s StateBackend, r SchemeRecord, code, pk, a, b []byte, anchor uint64, isBunkerNet bool, cache *SandboxCache) (bool, uint64) {
	if len(a) == 0 || len(b) == 0 || len(a) > int(r.SigMaxBytes) || len(b) > int(r.SigMaxBytes) {
		return false, 0
	}
	da, db := SelfTestDigests(s.ChainID(), r.SchemeId, s.BlockHash(anchor), pk)
	bad := da
	bad[0] ^= 1
	bs := bytes.Clone(a)
	bs[0] ^= 1
	var totalGas uint64
	for _, v := range []struct {
		m, s []byte
		want bool
	}{{da[:], a, true}, {db[:], b, true}, {bad[:], a, false}, {da[:], bs, false}} {
		res := verifySignature(r, code, pk, v.m, v.s, s.ChainID(), isBunkerNet, cache)
		totalGas += res.GasUsed
		if !res.Success || res.Valid != v.want {
			return false, totalGas
		}
	}
	return true, totalGas
}
func (t *transition) createVault(id uint16, mode ChallengeMode, lock, anchor uint64, pk, seed []byte, root [32]byte, uri string, a, b []byte) (uint64, error) {
	s := t.r.find(id)
	if s == nil || s.Record.Tier == Tier3Quarantined || mode < 1 || mode > 4 || len(uri) > 4096 || len(pk) > 12288 || len(seed) > 4096 || value(t.ctx).Cmp(MinBountyStake) < 0 {
		return 0, ErrInvalidInput
	}
	minLock, e := addHeight(t.s.BlockNumber(), MinLockBlocks)
	if e != nil {
		return 0, e
	}
	if lock < minLock {
		return 0, ErrInvalidInput
	}
	if e = anchorValid(t.s, anchor, s.Record.RegisteredBlock); e != nil {
		return 0, e
	}
	config := ChallengeConfigHash(id, t.ctx.Caller, lock, mode, pk, seed)
	found := -1
	for i, r := range t.l.Reservations {
		if r.Creator == t.ctx.Caller && r.Config == config && r.Anchor == anchor && !r.Used {
			found = i
			break
		}
	}
	if found < 0 {
		return 0, ErrInvalidInput
	}
	v := vaultState{Record: Vault{VaultId: t.l.NextVault, SchemeId: id, Mode: mode, Status: Active, Creator: t.ctx.Caller, BountyBalance: value(t.ctx), CreatedBlock: t.s.BlockNumber(), LockUntilBlock: lock, PinnedCodeHash: s.Record.CodeHash, WinnerEscrow: zero(), ChallengePubKey: bytes.Clone(pk), OracleCorpusRoot: root, CorpusURI: uri}, Pinned: s.Record, Code: bytes.Clone(s.Code), NextCommit: 1, ShieldPool: zero(), SwordPool: zero(), DefenderYield: zero()}
	if mode == SigEUFCMA {
		ok, _ := selfTestsGas(t.s, s.Record, s.Code, pk, a, b, anchor, t.isBunkerNet, t.cache)
		if s.Record.Kind != Signature || len(seed) != 0 || !ok {
			return 0, ErrInvalidInput
		}
	} else {
		if s.Record.Kind != Hash || len(pk) != 0 {
			return 0, ErrInvalidInput
		}
		effective := bytes.Clone(seed)
		if mode == CanonicalPreimage {
			if len(seed) != 0 || !s.Materialized {
				return 0, ErrInvalidInput
			}
			effective = s.CanonicalSeed[:]
		} else {
			if len(seed) < 1 {
				return 0, ErrInvalidInput
			}
			if mode == HashCollision {
				h := t.s.BlockHash(anchor)
				effective = append(h[:], seed...)
			}
		}
		x := hashModuleCached(s.Record, s.Code, effective, t.s.ChainID(), t.isBunkerNet, t.cache)
		y := hashModuleCached(s.Record, s.Code, effective, t.s.ChainID(), t.isBunkerNet, t.cache)
		flip := bytes.Clone(effective)
		flip[0] ^= 1
		z := hashModuleCached(s.Record, s.Code, flip, t.s.ChainID(), t.isBunkerNet, t.cache)
		if !x.Success || !y.Success || !z.Success || x.Output != y.Output || x.Output == z.Output {
			return 0, ErrInvalidInput
		}
		v.Record.TargetHash = x.Output
		v.Record.SeedInputHash = crypto.Keccak256Hash(effective)
	}
	// A content-addressed artifact commitment is required for qualified exposure.
	v.Record.QualificationCommitment = artifactCommitment(uri)
	v.Qualified = v.Record.QualificationCommitment != ([32]byte{})
	v.Tranches = []tranche{{value(t.ctx), t.s.BlockNumber()}}
	if t.l.NextVault == ^uint64(0) {
		return 0, ErrOverflow
	}
	if e = t.deposit(); e != nil {
		return 0, e
	}
	t.l.NextVault++
	t.l.Reservations[found].Used = true
	t.l.Vaults = append(t.l.Vaults, v)
	t.event(AddrBountyVault, "VaultCreated(uint64,uint16,uint8,address,uint256,uint64)", []common.Hash{EncodeUint64(v.Record.VaultId), EncodeUint64(uint64(id)), EncodeAddress(t.ctx.Caller)}, arguments("uint8", "uint256", "uint64"), uint8(mode), value(t.ctx), lock)
	return v.Record.VaultId, nil
}
func (t *transition) activeDeposit(v *vaultState) error {
	if v.Record.Status != Active || t.s.BlockNumber() >= v.Record.LockUntilBlock {
		return ErrInvalidInput
	}
	return t.deposit()
}
func addBacker(bs []backer, owner common.Address, n *big.Int) []backer {
	for i := range bs {
		if bs[i].Owner == owner {
			bs[i].Amount.Add(bs[i].Amount, n)
			return bs
		}
	}
	return append(bs, backer{owner, new(big.Int).Set(n)})
}
func findCommit(slots *[16]*bondCommit, id uint64) (*bondCommit, int) {
	for i, c := range slots {
		if c != nil && c.Id == id {
			return c, i
		}
	}
	return nil, -1
}
func expired(c *bondCommit, h uint64) bool { return h > c.Block && h-c.Block > MaxRevealBlocks }
func (t *transition) slash(v *vaultState, c *bondCommit) {
	tip := new(big.Int).Div(c.Bond, big.NewInt(10))
	bounty := new(big.Int).Div(new(big.Int).Mul(c.Bond, big.NewInt(4)), big.NewInt(10))
	burn := new(big.Int).Sub(c.Bond, new(big.Int).Add(tip, bounty))
	t.award(t.ctx.Caller, tip, 0)
	v.Record.BountyBalance.Add(v.Record.BountyBalance, bounty)
	t.burn(burn)
}
func (t *transition) prune(v *vaultState) {
	for i, c := range v.Slots {
		if c != nil && expired(c, t.s.BlockNumber()) {
			t.slash(v, c)
			v.Slots[i] = nil
			v.Record.ActiveUnrevealedCommits--
		}
	}
}
func (t *transition) commitBreak(v *vaultState, h [32]byte) (uint64, error) {
	if v.Record.Status != Active || t.s.BlockNumber() >= v.Record.LockUntilBlock {
		return 0, ErrInvalidInput
	}
	if _, e := addHeight(t.s.BlockNumber(), MaxRevealBlocks); e != nil {
		return 0, e
	}
	t.prune(v)
	k := uint64(v.Record.ActiveUnrevealedCommits)
	if k >= 16 {
		return 0, ErrInvalidInput
	}
	for _, c := range v.Slots {
		if c != nil && c.Owner == t.ctx.Caller {
			return 0, ErrInvalidInput
		}
	}
	bond := new(big.Int).Mul(ClaimBond, new(big.Int).SetUint64((k+1)*(k+1)))
	if value(t.ctx).Cmp(bond) != 0 || v.NextCommit == ^uint64(0) {
		return 0, ErrInvalidInput
	}
	if e := t.deposit(); e != nil {
		return 0, e
	}
	id := v.NextCommit
	v.NextCommit++
	for i, c := range v.Slots {
		if c == nil {
			v.Slots[i] = &bondCommit{id, t.ctx.Caller, h, t.s.BlockNumber(), bond}
			break
		}
	}
	v.Record.ActiveUnrevealedCommits++
	t.event(AddrBountyVault, "BreakCommitted(uint64,uint64,address,bytes32)", []common.Hash{EncodeUint64(v.Record.VaultId), EncodeUint64(id), EncodeAddress(t.ctx.Caller)}, arguments("bytes32"), h)
	return id, nil
}

var collisionArgs = arguments("bytes", "bytes")

func PackCollisionProof(a, b []byte) ([]byte, error) { return collisionArgs.Pack(a, b) }
func (t *transition) proof(v *vaultState, proof []byte) bool {
	ok, _ := t.proofWithGas(v, proof)
	return ok
}
func (t *transition) proofWithGas(v *vaultState, proof []byte) (bool, uint64) {
	switch v.Record.Mode {
	case SigEUFCMA:
		d := TargetDigest(t.s.ChainID(), v.Record, t.ctx.Caller)
		r := verifySignature(v.Pinned, v.Code, v.Record.ChallengePubKey, d[:], proof, t.s.ChainID(), t.isBunkerNet, t.cache)
		return r.Success && r.Valid, r.GasUsed
	case HashCollision:
		a, e := unpack(collisionArgs, proof)
		if e != nil {
			return false, 0
		}
		m1, m2 := a[0].([]byte), a[1].([]byte)
		if len(m1) < 1 || len(m2) < 1 || len(m1) > 4096 || len(m2) > 4096 || crypto.Keccak256Hash(m1) == crypto.Keccak256Hash(m2) {
			return false, 0
		}
		r1 := hashModuleCached(v.Pinned, v.Code, m1, t.s.ChainID(), t.isBunkerNet, t.cache)
		r2 := hashModuleCached(v.Pinned, v.Code, m2, t.s.ChainID(), t.isBunkerNet, t.cache)
		return r1.Success && r2.Success && r1.Output == r2.Output, r1.GasUsed + r2.GasUsed
	case HashSecondPreimage, CanonicalPreimage:
		if len(proof) < 1 || len(proof) > 4096 || crypto.Keccak256Hash(proof) == v.Record.SeedInputHash {
			return false, 0
		}
		r := hashModuleCached(v.Pinned, v.Code, proof, t.s.ChainID(), t.isBunkerNet, t.cache)
		gas := r.GasUsed
		if !r.Success || r.Output != v.Record.TargetHash {
			return false, gas
		}
		if v.Record.Mode == CanonicalPreimage {
			s := t.r.find(v.Record.SchemeId)
			if s == nil || !s.Materialized {
				return false, gas
			}
			r2 := hashModuleCached(v.Pinned, v.Code, s.CanonicalSeed[:], t.s.ChainID(), t.isBunkerNet, t.cache)
			return r2.Success && r2.Output == v.Record.TargetHash, gas + r2.GasUsed
		}
		return true, gas
	}
	return false, 0
}
func (t *transition) breakVault(v *vaultState, winning uint64) error {
	v.Record.Status = Broken
	v.Record.Winner = t.ctx.Caller
	v.Record.BrokenBlock = t.s.BlockNumber()
	for i, c := range v.Slots {
		if c == nil {
			continue
		}
		if c.Id == winning || !expired(c, t.s.BlockNumber()) {
			t.award(c.Owner, c.Bond, 0)
		} else {
			t.slash(v, c)
		}
		v.Slots[i] = nil
	}
	v.Record.ActiveUnrevealedCommits = 0
	v.Record.WinnerEscrow.Add(v.Record.WinnerEscrow, v.Record.BountyBalance)
	v.Record.BountyBalance.SetInt64(0)
	t.award(v.Record.Creator, v.DefenderYield, 0)
	v.DefenderYield.SetInt64(0)
	t.settlePools(v, true)
	s := t.r.find(v.Record.SchemeId)
	if s == nil {
		return ErrInvalidInput
	}
	if e := t.markBroken(s, v.Record.Mode == HashCollision || v.Record.Mode == CanonicalPreimage, t.ctx.Caller, v.Record.LockUntilBlock); e != nil {
		return e
	}
	t.event(AddrBountyVault, "VaultBroken(uint64,uint16,address,uint256)", []common.Hash{EncodeUint64(v.Record.VaultId), EncodeUint64(uint64(v.Record.SchemeId)), EncodeAddress(t.ctx.Caller)}, arguments("uint256"), v.Record.WinnerEscrow)
	return nil
}
func (t *transition) settlePools(v *vaultState, broken bool) {
	pool := new(big.Int).Add(v.ShieldPool, v.SwordPool)
	bs := v.Shield
	denom := new(big.Int).Set(v.ShieldPool)
	unlock := uint64(0)
	if broken {
		bs = v.Sword
		denom.Set(v.SwordPool)
		unlock = v.Record.LockUntilBlock
	} else {
		pool.Add(pool, v.DefenderYield)
		v.DefenderYield.SetInt64(0)
	}
	if denom.Sign() == 0 {
		t.award(v.Record.Creator, pool, unlock)
	} else {
		remaining := new(big.Int).Set(pool)
		for i, b := range bs {
			n := new(big.Int).Div(new(big.Int).Mul(pool, b.Amount), denom)
			if i == len(bs)-1 {
				n.Set(remaining)
			}
			remaining.Sub(remaining, n)
			t.award(b.Owner, n, unlock)
		}
	}
	v.ShieldPool.SetInt64(0)
	v.SwordPool.SetInt64(0)
}
