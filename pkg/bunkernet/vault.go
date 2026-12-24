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
	localGuard  SandboxCallGuard
}

func (*BountyVaultRegistry) Name() string { return "bunkernet-bounty-vault" }

type BountyVaultRegistryPrecompile = BountyVaultRegistry

func (p *BountyVaultRegistry) guard() *SandboxCallGuard {
	if p.Context.CallGuard != nil {
		return p.Context.CallGuard
	}
	return &p.localGuard
}

func (p *BountyVaultRegistry) RequiredGas(input []byte) uint64 {
	minAdmission, admErr := checkPrecompileInputGas(p.Context.HasGasLimit, p.Context.GasLimit, len(input))
	if admErr != nil {
		return minAdmission
	}
	if len(input) < 4 {
		return rv64im.GasBase
	}
	m, a, e := decodeCall(&VaultABI, input)
	if e != nil {
		return minAdmission
	}
	gas := basePrecompileGas(m.StateMutability == "view", len(input))
	if p.Backend != nil {
		switch m.Name {
		case "schemeSurvivedBountyBlocks", "advanceExposure", "createSignatureVault", "createHashVault":
			gas += activeQualifiedVaultCount(p.Backend, a[0].(uint16)) * exposureVaultReadGas
		case "topUpBounty", "withdrawExpiredVault", "submitAttackTicket", "revealBreak":
			meta := DecodeUint64(p.Backend.GetState(AddrBountyVault, keyVaultMeta(a[0].(uint64))))
			if meta&(1<<32) != 0 {
				gas += activeQualifiedVaultCount(p.Backend, uint16(meta&0xffff)) * exposureVaultReadGas
			}
		case "pendingCredit":
			cnt := DecodeUint64(p.Backend.GetState(AddrBountyVault, keyCreditUnlockCount(a[0].(common.Address))))
			gas += cnt * creditScanGasPerSlot
		case "claimCredit":
			cnt := DecodeUint64(p.Backend.GetState(AddrBountyVault, keyCreditUnlockCount(p.Context.Caller)))
			gas += min(cnt, uint64(maxClaimScanBatch)) * creditScanGasPerSlot
		case "claimCreditRange":
			cnt := DecodeUint64(p.Backend.GetState(AddrBountyVault, keyCreditUnlockCount(p.Context.Caller)))
			start := a[0].(uint64)
			if start < cnt {
				avail := min(cnt-start, min(a[1].(uint64), uint64(maxClaimScanBatch)))
				gas += avail * creditScanGasPerSlot
			}
		}
	}
	if p.Context.HasGasLimit && p.Context.GasLimit < gas {
		return gas
	}
	g := p.guard()
	lim := g.beginRequiredGas(p.Context.Budget, input, p.Context.HasGasLimit, p.Context.GasLimit, gas)
	if p.Backend == nil || m.StateMutability == "view" {
		g.endRequiredGas(lim, gas)
		return gas
	}
	switch m.Name {
	case "createSignatureVault":
		id := a[0].(uint16)
		pk, sigA, sigB := a[2].([]byte), a[6].([]byte), a[7].([]byte)
		anchor := a[5].(uint64)
		s, err := loadScheme(p.Backend, id)
		if err != nil || s == nil || s.Record.Kind != Signature || s.Record.Tier == Tier3Quarantined {
			break
		}
		if len(pk) < int(s.Record.PubKeyMinBytes) || len(pk) > int(s.Record.PubKeyMaxBytes) ||
			len(sigA) == 0 || len(sigA) > int(s.Record.SigMaxBytes) || len(sigB) == 0 || len(sigB) > int(s.Record.SigMaxBytes) {
			break
		}
		var code []byte
		if s.Record.SchemeId >= 0x100 {
			minFrame := max(rv64im.SetupGas(4, 32+len(pk)+32+len(sigA)), uint64(rv64im.GasBase))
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
		_, gUsed := selfTestsMetered(lim, p.Backend, s.Record, code, pk, sigA, sigB, anchor, p.IsBunkerNet, p.Cache)
		gas += gUsed
	case "createHashVault":
		id := a[0].(uint16)
		s, err := loadScheme(p.Backend, id)
		if err != nil || s == nil || s.Record.Kind != Hash || s.Record.Tier == Tier3Quarantined {
			break
		}
		mode := ChallengeMode(a[1].(uint8))
		seed := a[4].([]byte)
		if len(seed) > 4096 {
			break
		}
		effective := bytes.Clone(seed)
		if mode == CanonicalPreimage {
			if len(seed) != 0 || !s.Materialized {
				break
			}
			effective = s.CanonicalSeed[:]
		} else if mode == HashCollision && len(seed) > 0 {
			h := p.Backend.BlockHash(a[3].(uint64))
			effective = append(h[:], seed...)
		}
		if len(effective) > 0 {
			minFrame := max(rv64im.SetupGas(4, 32+len(effective)), uint64(rv64im.GasBase))
			if !lim.canAffordFixed(minFrame) {
				gas += minFrame
				break
			}
			code, err := loadModuleCode(p.Backend, id)
			if err != nil || len(code) == 0 {
				break
			}
			x := hashModuleMetered(lim, s.Record, code, effective, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
			gas += x.GasUsed
			if !lim.callExhausted && lim.budgetErr == nil {
				y := hashModuleMetered(lim, s.Record, code, effective, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
				gas += y.GasUsed
			}
			if !lim.callExhausted && lim.budgetErr == nil {
				flip := bytes.Clone(effective)
				flip[0] ^= 1
				z := hashModuleMetered(lim, s.Record, code, flip, p.Backend.ChainID(), p.IsBunkerNet, p.Cache)
				gas += z.GasUsed
			}
		}
	case "submitAttackTicket", "revealBreak":
		if m.Name == "revealBreak" {
			if p.Context.CallDepth != 0 {
				break
			}
			if p.Context.HasGasLimit && p.Context.GasLimit < gas+GasSettleReserve {
				gas += GasSettleReserve
				break
			}
			lim.breakLane = true
			if lim.hasLimit && lim.remainingCall >= GasSettleReserve {
				lim.remainingCall -= GasSettleReserve
			}
		}
		if m.Name == "submitAttackTicket" && value(p.Context).Cmp(MinAttackTicketFee) < 0 {
			break
		}
		vid := a[0].(uint64)
		tr, err := newTransition(p.Backend, p.Context)
		if err != nil {
			break
		}
		tr.isBunkerNet = p.IsBunkerNet
		tr.cache = p.Cache
		tr.limiter = lim
		v, err := tr.loadVault(vid)
		if err != nil || v == nil || v.Record.Status != Active {
			break
		}
		proofIdx := 1
		if m.Name == "revealBreak" {
			proofIdx = 3
			c, _ := findCommit(&v.Slots, a[1].(uint64))
			now := p.Backend.BlockNumber()
			if c == nil || c.Owner != p.Context.Caller || now < c.Block || now-c.Block < MinRevealBlocks || now-c.Block > MaxRevealBlocks ||
				c.Hash != CommitHash(p.Backend.ChainID(), v.Record, p.Context.Caller, a[2].([32]byte), a[3].([]byte)) {
				break
			}
		}
		proof := a[proofIdx].([]byte)
		_, gUsed, _ := tr.proofWithGas(v, proof)
		gas += gUsed
	}
	if lim.callExhausted && m.Name != "revealBreak" {
		gas = p.Context.GasLimit + 1
	}
	g.endRequiredGas(lim, gas)
	return gas
}

func GetVault(s StateBackend, id uint64) (Vault, error) {
	if s == nil {
		return Vault{}, ErrInvalidInput
	}
	var v vaultState
	found, e := loadKey(s, AddrBountyVault, keyVault(id), maxRecordBytes, &v)
	if e != nil {
		return Vault{}, e
	}
	if !found {
		return Vault{}, ErrInvalidInput
	}
	return v.Record, nil
}

func (p *BountyVaultRegistry) Run(input []byte) ([]byte, error) {
	if _, admErr := checkPrecompileInputGas(p.Context.HasGasLimit, p.Context.GasLimit, len(input)); admErr != nil {
		return nil, admErr
	}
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
	case "reserveChallenge":
		h := a[0].([32]byte)
		existing, err := t.loadResv(p.Context.Caller, h)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			return nil, ErrInvalidInput
		}
		anchor, err := addHeight(p.Backend.BlockNumber(), AnchorDelayBlocks)
		if err != nil {
			return nil, err
		}
		rk := resvKey{Creator: p.Context.Caller, Config: h}
		t.resvs[rk] = &reservation{Creator: p.Context.Caller, Config: h, Anchor: anchor, Used: false}
		t.dirtyResvs[rk] = true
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
	case "claimCreditRange":
		paid, err := t.claimRange(a[0].(uint64), a[1].(uint64), false)
		e = err
		out = []any{paid}
	case "advanceExposure":
		h, err := t.advanceExposure(a[0].(uint16), ^uint64(0), a[1].(uint64))
		e = err
		out = []any{h}
	case "pendingCredit":
		n, err := PendingCredit(p.Backend, a[0].(common.Address))
		e = err
		out = []any{n}
	case "accountingTotals":
		t.ensureTotals()
		out = t.totals.values()
	case "schemeSurvivedBountyBlocks":
		n, _, err := t.exposure(a[0].(uint16), 0)
		e = err
		out = []any{n}
	default:
		v, err := t.loadVault(a[0].(uint64))
		if err != nil || v == nil {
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
				t.markTotalsDirty()
				t.totals.B.Add(t.totals.B, val)
				if v.Record.LockUntilBlock-p.Backend.BlockNumber() >= MinLockBlocks {
					if v.Qualified && p.Backend.BlockNumber() > 0 {
						if _, err := t.advanceExposure(v.Record.SchemeId, p.Backend.BlockNumber()-1, 0); err != nil {
							return nil, err
						}
					}
					if !addTranche(&v.Tranches, val, p.Backend.BlockNumber()) {
						return nil, ErrInvalidInput
					}
				}
				t.dirtyVaults[v.Record.VaultId] = true
				t.event(AddrBountyVault, "BountyToppedUp(uint64,address,uint256,uint256)", []common.Hash{EncodeUint64(v.Record.VaultId), EncodeAddress(p.Context.Caller)}, arguments("uint256", "uint256"), val, v.Record.BountyBalance)
			}
		case "backShield", "backSword":
			if e = t.activeDeposit(v); e == nil {
				t.markTotalsDirty()
				if m.Name == "backShield" {
					bs, ok := addShieldBacker(v.Shield, p.Context.Caller, val)
					if !ok {
						return nil, ErrInvalidInput
					}
					v.Shield = bs
					v.ShieldPool.Add(v.ShieldPool, val)
					t.totals.ShieldPool.Add(t.totals.ShieldPool, val)
				} else {
					bs, ok := addSwordBacker(v.Sword, p.Context.Caller, val, p.Backend.BlockNumber())
					if !ok {
						return nil, ErrInvalidInput
					}
					v.Sword = bs
					v.SwordPool.Add(v.SwordPool, val)
					t.totals.SwordPool.Add(t.totals.SwordPool, val)
				}
				t.dirtyVaults[v.Record.VaultId] = true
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
			t.markTotalsDirty()
			t.totals.B.Add(t.totals.B, share)
			t.totals.DefenderYield.Add(t.totals.DefenderYield, share)
			t.dirtyVaults[v.Record.VaultId] = true
			t.burn(new(big.Int).Sub(val, new(big.Int).Mul(share, big.NewInt(2))))
			valid, _, pErr := t.proofWithGas(v, a[1].([]byte))
			if pErr != nil {
				return nil, pErr
			}
			if valid && v.Record.Mode != SigEUFCMA {
				return nil, ErrInvalidInput
			}
			if valid {
				e = t.breakVault(v, 0)
			}
			out = []any{valid}
		case "commitBreak":
			if p.Context.CallDepth != 0 {
				return nil, ErrUnauthorized
			}
			id, err := t.commitBreak(v, a[1].([32]byte))
			e = err
			out = []any{id}
		case "revealBreak":
			if p.Context.CallDepth != 0 {
				return nil, ErrUnauthorized
			}
			if v.Record.Status != Active {
				return nil, ErrInvalidInput
			}
			if p.Context.HasGasLimit && p.Context.GasLimit < baseGas+GasSettleReserve {
				return nil, rv64im.ErrOutOfGas
			}
			lim.breakLane = true
			if lim.hasLimit && lim.remainingCall >= GasSettleReserve {
				lim.remainingCall -= GasSettleReserve
			}
			c, cIdx := findCommit(&v.Slots, a[1].(uint64))
			now := p.Backend.BlockNumber()
			if c == nil || c.Owner != p.Context.Caller || now < c.Block || now-c.Block < MinRevealBlocks || now-c.Block > MaxRevealBlocks ||
				c.Hash != CommitHash(p.Backend.ChainID(), v.Record, p.Context.Caller, a[2].([32]byte), a[3].([]byte)) {
				return nil, ErrInvalidInput
			}
			ok, _, pErr := t.proofWithGas(v, a[3].([]byte))
			if pErr != nil {
				return nil, pErr
			}
			if !ok {
				// IIP-67 §4.3: non-reverting 10% failed-reveal slash + 12-block cooldown.
				if e = t.slashFailedReveal(v, c, cIdx); e != nil {
					return nil, e
				}
			} else {
				e = t.breakVault(v, c.Id)
			}
		case "slashExpiredCommit":
			c, i := findCommit(&v.Slots, a[1].(uint64))
			if c == nil || !expired(c, p.Backend.BlockNumber()) || v.Record.Status != Active {
				return nil, ErrInvalidInput
			}
			if e = t.slash(v, c); e != nil {
				return nil, e
			}
			v.Slots[i] = nil
			v.Record.ActiveUnrevealedCommits--
			t.dirtyVaults[v.Record.VaultId] = true
		case "pruneExpiredCommits":
			if v.Record.Status != Active {
				return nil, ErrInvalidInput
			}
			e = t.prune(v)
		case "releaseAward":
			if v.Record.Status != Broken || p.Backend.BlockNumber() < v.Record.LockUntilBlock || v.Record.WinnerEscrow.Sign() == 0 {
				return nil, ErrInvalidInput
			}
			t.markTotalsDirty()
			t.totals.E.Sub(t.totals.E, v.Record.WinnerEscrow)
			if e = t.award(v.Record.Winner, v.Record.WinnerEscrow, 0); e != nil {
				return nil, e
			}
			v.Record.WinnerEscrow.SetInt64(0)
			t.dirtyVaults[v.Record.VaultId] = true
		case "withdrawExpiredVault":
			if v.Record.Status != Active || p.Context.Caller != v.Record.Creator || p.Backend.BlockNumber() < v.Record.LockUntilBlock {
				return nil, ErrInvalidInput
			}
			if e = t.prune(v); e != nil {
				return nil, e
			}
			if v.Record.ActiveUnrevealedCommits != 0 {
				return nil, ErrInvalidInput
			}
			v.Record.Status = Withdrawn
			if v.Qualified && p.Backend.BlockNumber() > 0 {
				if _, e = t.advanceExposure(v.Record.SchemeId, p.Backend.BlockNumber()-1, 0); e != nil {
					return nil, e
				}
			}
			withdrawnAmount := new(big.Int).Set(v.Record.BountyBalance)
			t.markTotalsDirty()
			t.totals.B.Sub(t.totals.B, withdrawnAmount)
			if e = t.award(v.Record.Creator, withdrawnAmount, 0); e != nil {
				return nil, e
			}
			v.Record.BountyBalance.SetInt64(0)
			if e = t.settlePools(v, false, 0); e != nil {
				return nil, e
			}
			t.dirtyVaults[v.Record.VaultId] = true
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
	return selfTestsMetered(nil, s, r, code, pk, a, b, anchor, isBunkerNet, cache)
}

func selfTestsMetered(lim *execLimiter, s StateBackend, r SchemeRecord, code, pk, a, b []byte, anchor uint64, isBunkerNet bool, cache *SandboxCache) (bool, uint64) {
	ok, gas, _ := selfTestsMeteredWithErr(lim, s, r, code, pk, a, b, anchor, isBunkerNet, cache)
	return ok, gas
}

func selfTestsMeteredWithErr(lim *execLimiter, s StateBackend, r SchemeRecord, code, pk, a, b []byte, anchor uint64, isBunkerNet bool, cache *SandboxCache) (bool, uint64, error) {
	if len(a) == 0 || len(b) == 0 || len(a) > int(r.SigMaxBytes) || len(b) > int(r.SigMaxBytes) {
		return false, 0, nil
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
		res := verifySignatureMetered(lim, r, code, pk, v.m, v.s, s.ChainID(), isBunkerNet, cache)
		totalGas += res.GasUsed
		if res.Trap == ErrOutOfBudget {
			return false, totalGas, ErrOutOfBudget
		}
		if lim != nil && lim.callExhausted {
			return false, totalGas, nil
		}
		if !res.Success || res.Valid != v.want {
			return false, totalGas, nil
		}
	}
	return true, totalGas, nil
}

func (t *transition) createVault(id uint16, mode ChallengeMode, lock, anchor uint64, pk, seed []byte, root [32]byte, uri string, a, b []byte) (uint64, error) {
	s, e := t.findScheme(id)
	if e != nil {
		return 0, e
	}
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
	resv, e := t.loadResv(t.ctx.Caller, config)
	if e != nil {
		return 0, e
	}
	if resv == nil || resv.Anchor != anchor || resv.Used {
		return 0, ErrInvalidInput
	}
	var code []byte
	if s.Record.SchemeId >= 0x100 {
		code, e = t.loadCode(id)
		if e != nil || len(code) == 0 {
			return 0, ErrInvalidInput
		}
	}
	vid := t.ensureNextVault()
	if vid == ^uint64(0) {
		return 0, ErrOverflow
	}
	v := vaultState{
		Record: Vault{
			VaultId:          vid,
			SchemeId:         id,
			Mode:             mode,
			Status:           Active,
			Creator:          t.ctx.Caller,
			BountyBalance:    value(t.ctx),
			CreatedBlock:     t.s.BlockNumber(),
			LockUntilBlock:   lock,
			PinnedCodeHash:   s.Record.CodeHash,
			WinnerEscrow:     zero(),
			ChallengePubKey:  bytes.Clone(pk),
			OracleCorpusRoot: root,
			CorpusURI:        uri,
		},
		Pinned:        s.Record,
		NextCommit:    1,
		ShieldPool:    zero(),
		SwordPool:     zero(),
		DefenderYield: zero(),
	}
	if mode == SigEUFCMA {
		if s.Record.Kind != Signature || len(seed) != 0 {
			return 0, ErrInvalidInput
		}
		ok, _, stErr := selfTestsMeteredWithErr(t.limiter, t.s, s.Record, code, pk, a, b, anchor, t.isBunkerNet, t.cache)
		if stErr != nil {
			return 0, stErr
		}
		if !ok {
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
		x := hashModuleMetered(t.limiter, s.Record, code, effective, t.s.ChainID(), t.isBunkerNet, t.cache)
		if x.Trap == ErrOutOfBudget {
			return 0, ErrOutOfBudget
		}
		y := hashModuleMetered(t.limiter, s.Record, code, effective, t.s.ChainID(), t.isBunkerNet, t.cache)
		if y.Trap == ErrOutOfBudget {
			return 0, ErrOutOfBudget
		}
		flip := bytes.Clone(effective)
		flip[0] ^= 1
		z := hashModuleMetered(t.limiter, s.Record, code, flip, t.s.ChainID(), t.isBunkerNet, t.cache)
		if z.Trap == ErrOutOfBudget {
			return 0, ErrOutOfBudget
		}
		if !x.Success || !x.Valid || !y.Success || !y.Valid || !z.Success || !z.Valid || x.Output != y.Output || x.Output == z.Output {
			return 0, ErrInvalidInput
		}
		v.Record.TargetHash = x.Output
		v.Record.SeedInputHash = crypto.Keccak256Hash(effective)
	}
	// A content-addressed artifact commitment is required for qualified exposure.
	v.Record.QualificationCommitment = artifactCommitment(uri)
	v.Qualified = v.Record.QualificationCommitment != ([32]byte{})
	v.Tranches = []tranche{{value(t.ctx), t.s.BlockNumber()}}
	if e = t.deposit(); e != nil {
		return 0, e
	}
	t.markTotalsDirty()
	t.totals.B.Add(t.totals.B, v.Record.BountyBalance)
	t.nextVault = vid + 1
	t.nextVaultDirty = true
	resv.Used = true
	t.dirtyResvs[resvKey{Creator: t.ctx.Caller, Config: config}] = true
	t.vaults[vid] = &v
	t.dirtyVaults[vid] = true
	if v.Qualified {
		if e = t.addActiveQV(id, vid); e != nil {
			return 0, e
		}
	}
	t.event(AddrBountyVault, "VaultCreated(uint64,uint16,uint8,address,uint256,uint64)", []common.Hash{EncodeUint64(v.Record.VaultId), EncodeUint64(uint64(id)), EncodeAddress(t.ctx.Caller)}, arguments("uint8", "uint256", "uint64"), uint8(mode), value(t.ctx), lock)
	return v.Record.VaultId, nil
}

func (t *transition) activeDeposit(v *vaultState) error {
	if v.Record.Status != Active || t.s.BlockNumber() >= v.Record.LockUntilBlock {
		return ErrInvalidInput
	}
	return t.deposit()
}

func addShieldBacker(bs []backer, owner common.Address, n *big.Int) ([]backer, bool) {
	for i := range bs {
		if bs[i].Owner == owner {
			bs[i].Amount.Add(bs[i].Amount, n)
			return bs, true
		}
	}
	if len(bs) >= MaxBackersPerVault {
		return nil, false
	}
	return append(bs, backer{Owner: owner, Amount: new(big.Int).Set(n)}), true
}

func addSwordBacker(bs []backer, owner common.Address, n *big.Int, blockNum uint64) ([]backer, bool) {
	for i := range bs {
		if bs[i].Owner == owner && bs[i].DepositBlock == blockNum {
			bs[i].Amount.Add(bs[i].Amount, n)
			return bs, true
		}
	}
	if len(bs) >= MaxBackersPerVault {
		return nil, false
	}
	return append(bs, backer{Owner: owner, Amount: new(big.Int).Set(n), DepositBlock: blockNum}), true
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

func (t *transition) slash(v *vaultState, c *bondCommit) error {
	tip := new(big.Int).Div(c.Bond, big.NewInt(10))
	bounty := new(big.Int).Div(new(big.Int).Mul(c.Bond, big.NewInt(4)), big.NewInt(10))
	burn := new(big.Int).Sub(c.Bond, new(big.Int).Add(tip, bounty))
	t.markTotalsDirty()
	t.totals.U.Sub(t.totals.U, c.Bond)
	if e := t.award(t.ctx.Caller, tip, 0); e != nil {
		return e
	}
	v.Record.BountyBalance.Add(v.Record.BountyBalance, bounty)
	t.totals.B.Add(t.totals.B, bounty)
	t.dirtyVaults[v.Record.VaultId] = true
	t.burn(burn)
	return nil
}

func (t *transition) prune(v *vaultState) error {
	for i, c := range v.Slots {
		if c != nil && expired(c, t.s.BlockNumber()) {
			if e := t.slash(v, c); e != nil {
				return e
			}
			v.Slots[i] = nil
			v.Record.ActiveUnrevealedCommits--
			t.dirtyVaults[v.Record.VaultId] = true
		}
	}
	return nil
}

func keyRevealCooldown(owner common.Address) common.Hash {
	return SlotKey([]byte("bn:cooldown:"), owner[:])
}

func (t *transition) slashFailedReveal(v *vaultState, c *bondCommit, slotIdx int) error {
	slashAmt := new(big.Int).Div(c.Bond, big.NewInt(10))
	refundAmt := new(big.Int).Sub(c.Bond, slashAmt)
	t.markTotalsDirty()
	t.totals.U.Sub(t.totals.U, c.Bond)
	v.Record.BountyBalance.Add(v.Record.BountyBalance, slashAmt)
	t.totals.B.Add(t.totals.B, slashAmt)
	if refundAmt.Sign() > 0 {
		if e := t.award(c.Owner, refundAmt, 0); e != nil {
			return e
		}
	}
	v.Slots[slotIdx] = nil
	v.Record.ActiveUnrevealedCommits--
	t.dirtyVaults[v.Record.VaultId] = true
	cooldownUntil, err := addHeight(t.s.BlockNumber(), FailedRevealCooldownBlocks)
	if err != nil {
		return err
	}
	t.s.SetState(AddrBountyVault, keyRevealCooldown(c.Owner), EncodeUint64(cooldownUntil))
	t.event(AddrBountyVault, "BreakRevealFailed(uint64,uint64,address,uint256)",
		[]common.Hash{EncodeUint64(v.Record.VaultId), EncodeUint64(c.Id), EncodeAddress(c.Owner)},
		arguments("uint256"), slashAmt)
	return nil
}

func (t *transition) commitBreak(v *vaultState, h [32]byte) (uint64, error) {
	if v.Record.Status != Active || t.s.BlockNumber() >= v.Record.LockUntilBlock {
		return 0, ErrInvalidInput
	}
	if cooldownUntil := DecodeUint64(t.s.GetState(AddrBountyVault, keyRevealCooldown(t.ctx.Caller))); cooldownUntil != 0 && t.s.BlockNumber() < cooldownUntil {
		return 0, ErrUnauthorized
	}
	if _, e := addHeight(t.s.BlockNumber(), MaxRevealBlocks); e != nil {
		return 0, e
	}
	if e := t.prune(v); e != nil {
		return 0, e
	}
	k := uint64(v.Record.ActiveUnrevealedCommits)
	if k >= MaxActiveCommitsPerVault {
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
	t.markTotalsDirty()
	t.totals.U.Add(t.totals.U, bond)
	t.dirtyVaults[v.Record.VaultId] = true
	t.event(AddrBountyVault, "BreakCommitted(uint64,uint64,address,bytes32)", []common.Hash{EncodeUint64(v.Record.VaultId), EncodeUint64(id), EncodeAddress(t.ctx.Caller)}, arguments("bytes32"), h)
	return id, nil
}

var collisionArgs = arguments("bytes", "bytes")

func PackCollisionProof(a, b []byte) ([]byte, error) { return collisionArgs.Pack(a, b) }

func (t *transition) proofWithGas(v *vaultState, proof []byte) (bool, uint64, error) {
	var code []byte
	if v.Pinned.SchemeId >= 0x100 {
		var e error
		code, e = t.loadCode(v.Pinned.SchemeId)
		if e != nil || len(code) == 0 || crypto.Keccak256Hash(code) != v.Record.PinnedCodeHash {
			return false, 0, nil
		}
	}
	switch v.Record.Mode {
	case SigEUFCMA:
		d := TargetDigest(t.s.ChainID(), v.Record, t.ctx.Caller)
		r := verifySignatureMetered(t.limiter, v.Pinned, code, v.Record.ChallengePubKey, d[:], proof, t.s.ChainID(), t.isBunkerNet, t.cache)
		if r.Trap == ErrOutOfBudget {
			return false, r.GasUsed, ErrOutOfBudget
		}
		return r.Success && r.Valid, r.GasUsed, nil
	case HashCollision:
		a, e := unpack(collisionArgs, proof)
		if e != nil {
			return false, 0, nil
		}
		m1, m2 := a[0].([]byte), a[1].([]byte)
		if len(m1) < 1 || len(m2) < 1 || len(m1) > 4096 || len(m2) > 4096 || crypto.Keccak256Hash(m1) == crypto.Keccak256Hash(m2) {
			return false, 0, nil
		}
		r1 := hashModuleMetered(t.limiter, v.Pinned, code, m1, t.s.ChainID(), t.isBunkerNet, t.cache)
		if r1.Trap == ErrOutOfBudget {
			return false, r1.GasUsed, ErrOutOfBudget
		}
		if t.limiter != nil && t.limiter.callExhausted {
			return false, r1.GasUsed, nil
		}
		r2 := hashModuleMetered(t.limiter, v.Pinned, code, m2, t.s.ChainID(), t.isBunkerNet, t.cache)
		if r2.Trap == ErrOutOfBudget {
			return false, r1.GasUsed + r2.GasUsed, ErrOutOfBudget
		}
		return r1.Success && r1.Valid && r2.Success && r2.Valid && r1.Output == r2.Output, r1.GasUsed + r2.GasUsed, nil
	case HashSecondPreimage, CanonicalPreimage:
		if len(proof) < 1 || len(proof) > 4096 || crypto.Keccak256Hash(proof) == v.Record.SeedInputHash {
			return false, 0, nil
		}
		r := hashModuleMetered(t.limiter, v.Pinned, code, proof, t.s.ChainID(), t.isBunkerNet, t.cache)
		gas := r.GasUsed
		if r.Trap == ErrOutOfBudget {
			return false, gas, ErrOutOfBudget
		}
		if t.limiter != nil && t.limiter.callExhausted {
			return false, gas, nil
		}
		if !r.Success || !r.Valid || r.Output != v.Record.TargetHash {
			return false, gas, nil
		}
		if v.Record.Mode == CanonicalPreimage {
			s, err := t.findScheme(v.Record.SchemeId)
			if err != nil || s == nil || !s.Materialized {
				return false, gas, nil
			}
			r2 := hashModuleMetered(t.limiter, v.Pinned, code, s.CanonicalSeed[:], t.s.ChainID(), t.isBunkerNet, t.cache)
			if r2.Trap == ErrOutOfBudget {
				return false, gas + r2.GasUsed, ErrOutOfBudget
			}
			return r2.Success && r2.Valid && r2.Output == v.Record.TargetHash, gas + r2.GasUsed, nil
		}
		return true, gas, nil
	}
	return false, 0, nil
}

func (t *transition) breakVault(v *vaultState, winning uint64) error {
	if v.Qualified && t.s.BlockNumber() > 0 {
		if _, e := t.advanceExposure(v.Record.SchemeId, t.s.BlockNumber()-1, 0); e != nil {
			return e
		}
	}
	var winningCommitBlock uint64
	if winning != 0 {
		if c, _ := findCommit(&v.Slots, winning); c != nil {
			winningCommitBlock = c.Block
		}
	}
	v.Record.Status = Broken
	v.Record.Winner = t.ctx.Caller
	v.Record.BrokenBlock = t.s.BlockNumber()
	for i, c := range v.Slots {
		if c == nil {
			continue
		}
		if c.Id == winning || !expired(c, t.s.BlockNumber()) {
			if e := t.refundCommit(c.Owner, c.Bond); e != nil {
				return e
			}
		} else {
			if e := t.slash(v, c); e != nil {
				return e
			}
		}
		v.Slots[i] = nil
	}
	v.Record.ActiveUnrevealedCommits = 0
	bountyMoved := new(big.Int).Set(v.Record.BountyBalance)
	v.Record.WinnerEscrow.Add(v.Record.WinnerEscrow, bountyMoved)
	v.Record.BountyBalance.SetInt64(0)
	t.markTotalsDirty()
	t.totals.B.Sub(t.totals.B, bountyMoved)
	t.totals.E.Add(t.totals.E, bountyMoved)

	yieldMoved := new(big.Int).Set(v.DefenderYield)
	t.totals.DefenderYield.Sub(t.totals.DefenderYield, yieldMoved)
	if e := t.award(v.Record.Creator, yieldMoved, 0); e != nil {
		return e
	}
	v.DefenderYield.SetInt64(0)

	if e := t.settlePools(v, true, winningCommitBlock); e != nil {
		return e
	}
	t.dirtyVaults[v.Record.VaultId] = true
	s, e := t.findScheme(v.Record.SchemeId)
	if e != nil || s == nil {
		return ErrInvalidInput
	}
	// Only creator-independent evidence modes (HashCollision, CanonicalPreimage) propagate scheme-wide.
	wide := v.Record.Mode == HashCollision || v.Record.Mode == CanonicalPreimage
	if e := t.markBroken(s, wide, t.ctx.Caller, v.Record.LockUntilBlock); e != nil {
		return e
	}
	t.event(AddrBountyVault, "VaultBroken(uint64,uint16,address,uint256)", []common.Hash{EncodeUint64(v.Record.VaultId), EncodeUint64(uint64(v.Record.SchemeId)), EncodeAddress(t.ctx.Caller)}, arguments("uint256"), v.Record.WinnerEscrow)
	return nil
}

func (t *transition) swordEligible(v *vaultState, b backer, winningCommitBlock uint64) bool {
	if winningCommitBlock != 0 {
		return b.DepositBlock < winningCommitBlock
	}
	return v.Record.BrokenBlock >= b.DepositBlock && v.Record.BrokenBlock-b.DepositBlock >= MinRevealBlocks
}

func (t *transition) settlePools(v *vaultState, broken bool, winningCommitBlock uint64) error {
	t.markTotalsDirty()
	t.totals.ShieldPool.Sub(t.totals.ShieldPool, v.ShieldPool)
	t.totals.SwordPool.Sub(t.totals.SwordPool, v.SwordPool)

	if !broken {
		pool := new(big.Int).Add(v.ShieldPool, v.SwordPool)
		pool.Add(pool, v.DefenderYield)
		t.totals.DefenderYield.Sub(t.totals.DefenderYield, v.DefenderYield)
		v.DefenderYield.SetInt64(0)
		denom := new(big.Int).Set(v.ShieldPool)
		if denom.Sign() == 0 {
			if e := t.award(v.Record.Creator, pool, 0); e != nil {
				return e
			}
		} else {
			remaining := new(big.Int).Set(pool)
			for i, b := range v.Shield {
				n := new(big.Int).Div(new(big.Int).Mul(pool, b.Amount), denom)
				if i == len(v.Shield)-1 {
					n.Set(remaining)
				}
				remaining.Sub(remaining, n)
				if e := t.award(b.Owner, n, 0); e != nil {
					return e
				}
			}
		}
		v.ShieldPool.SetInt64(0)
		v.SwordPool.SetInt64(0)
		return nil
	}

	eligibleTotal := zero()
	var eligible []backer
	for _, b := range v.Sword {
		if t.swordEligible(v, b, winningCommitBlock) {
			eligible = append(eligible, b)
			eligibleTotal.Add(eligibleTotal, b.Amount)
		} else {
			if e := t.award(b.Owner, b.Amount, 0); e != nil {
				return e
			}
		}
	}
	distributable := new(big.Int).Add(v.ShieldPool, eligibleTotal)
	if eligibleTotal.Sign() == 0 {
		if e := t.award(v.Record.Creator, distributable, v.Record.LockUntilBlock); e != nil {
			return e
		}
	} else {
		remaining := new(big.Int).Set(distributable)
		for i, b := range eligible {
			n := new(big.Int).Div(new(big.Int).Mul(distributable, b.Amount), eligibleTotal)
			if i == len(eligible)-1 {
				n.Set(remaining)
			}
			remaining.Sub(remaining, n)
			if e := t.award(b.Owner, n, v.Record.LockUntilBlock); e != nil {
				return e
			}
		}
	}
	v.ShieldPool.SetInt64(0)
	v.SwordPool.SetInt64(0)
	return nil
}
