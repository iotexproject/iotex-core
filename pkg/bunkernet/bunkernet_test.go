// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"os"
	"sort"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	xmss "github.com/iotexproject/iotex-core/v2/pkg/bunkernet/xmss10"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/stretchr/testify/require"
)

type storageKey struct {
	Addr common.Address
	Key  common.Hash
}
type memoryState struct {
	State                           map[storageKey]common.Hash
	Balances                        map[common.Address]*big.Int
	Logs                            []pendingLog
	Height, Finalized, Chain, Epoch uint64
	Delegates                       [24]DelegateKeyInfo
	Set                             [32]byte
	SnapshotOK                      bool
	FailTransfer                    bool
}

func newMemory() *memoryState {
	return &memoryState{State: make(map[storageKey]common.Hash), Balances: make(map[common.Address]*big.Int), Height: 100, Finalized: 100, Chain: BunkerNetEVMChainID}
}
func (m *memoryState) GetState(a common.Address, k common.Hash) common.Hash {
	return m.State[storageKey{a, k}]
}
func (m *memoryState) SetState(a common.Address, k, v common.Hash) { m.State[storageKey{a, k}] = v }
func (m *memoryState) GetBalance(a common.Address) *big.Int {
	if b := m.Balances[a]; b != nil {
		return new(big.Int).Set(b)
	}
	return zero()
}
func (m *memoryState) Transfer(a, b common.Address, n *big.Int) error {
	if m.FailTransfer || checked(n) != nil || m.GetBalance(a).Cmp(n) < 0 {
		return ErrInvalidInput
	}
	m.Balances[a] = new(big.Int).Sub(m.GetBalance(a), n)
	m.Balances[b] = new(big.Int).Add(m.GetBalance(b), n)
	return nil
}
func (m *memoryState) AddLog(a common.Address, t []common.Hash, d []byte) {
	m.Logs = append(m.Logs, pendingLog{a, t, bytes.Clone(d)})
}
func (m *memoryState) BlockNumber() uint64 { return m.Height }
func (m *memoryState) BlockHash(h uint64) common.Hash {
	if h >= m.Height || m.Height-h > 256 {
		return common.Hash{}
	}
	return crypto.Keccak256Hash(u64(h))
}
func (m *memoryState) ChainID() uint64         { return m.Chain }
func (m *memoryState) FinalizedHeight() uint64 { return m.Finalized }
func (m *memoryState) ActiveDelegateSnapshot() (uint64, [32]byte, [24]DelegateKeyInfo, bool) {
	return m.Epoch, m.Set, m.Delegates, m.SnapshotOK
}
func (m *memoryState) advance(n uint64) { m.Height += n; m.Finalized = m.Height }
func (m *memoryState) clone() *memoryState {
	n := *m
	n.State = make(map[storageKey]common.Hash)
	n.Balances = make(map[common.Address]*big.Int)
	for k, v := range m.State {
		n.State[k] = v
	}
	for k, v := range m.Balances {
		n.Balances[k] = new(big.Int).Set(v)
	}
	n.Logs = append([]pendingLog(nil), m.Logs...)
	return &n
}

var creator = common.HexToAddress("0xcafe")
var attacker = common.HexToAddress("0xbeef")

func module(t *testing.T, name string) []byte {
	t.Helper()
	b, e := os.ReadFile("../rv64im/testdata/" + name + ".bin")
	require.NoError(t, e)
	return b
}

// call models the enclosing EVM snapshot and already-transferred call value.
func call(m *memoryState, to, caller common.Address, val *big.Int, method string, args ...any) ([]byte, error) {
	before := m.clone()
	if val == nil {
		val = zero()
	}
	if val.Sign() > 0 {
		m.Balances[to] = new(big.Int).Add(m.GetBalance(to), val)
	}
	ctx := CallContext{Caller: caller, To: to, Value: val}
	var b []byte
	var e error
	if to == AddrCipherRegistry {
		input, err := PackRegistryCall(method, args...)
		if err != nil {
			return nil, err
		}
		b, e = (&CipherRegistry{Backend: m, Context: ctx}).Run(input)
	} else {
		input, err := PackVaultCall(method, args...)
		if err != nil {
			return nil, err
		}
		b, e = (&BountyVaultRegistry{Backend: m, Context: ctx}).Run(input)
	}
	if e != nil {
		*m = *before
	}
	return b, e
}
func mustCall(t *testing.T, m *memoryState, to, caller common.Address, val *big.Int, method string, args ...any) []byte {
	t.Helper()
	b, e := call(m, to, caller, val, method, args...)
	require.NoError(t, e, method)
	require.NoError(t, VerifyConservation(m))
	return b
}
func register(t *testing.T, m *memoryState, name string, kind SchemeKind) uint16 {
	t.Helper()
	pk, sig := uint32(0), uint32(0)
	if name == "wots_sha256" {
		pk = 32
		sig = 2144
	}
	if name == "toy_lattice" {
		pk = 48
		sig = 96
	}
	b := mustCall(t, m, AddrCipherRegistry, creator, nil, "registerArenaScheme", uint8(kind), module(t, name), pk, pk, sig, uint64(5000000), "test")
	return uint16(new(big.Int).SetBytes(b).Uint64())
}

const artifactURI = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func hashVault(t *testing.T, m *memoryState, id uint16, mode ChallengeMode, stake *big.Int, lock uint64) uint64 {
	t.Helper()
	seed := []byte("IoTeX-Canary-Input-Block-0000001")
	if mode == CanonicalPreimage {
		seed = nil
	}
	conf := ChallengeConfigHash(id, creator, lock, mode, nil, seed)
	b := mustCall(t, m, AddrBountyVault, creator, nil, "reserveChallenge", conf)
	anchor := new(big.Int).SetBytes(b).Uint64()
	m.advance(25)
	b = mustCall(t, m, AddrBountyVault, creator, stake, "createHashVault", id, uint8(mode), lock, anchor, seed, artifactURI)
	return new(big.Int).SetBytes(b).Uint64()
}
func collisionProof(t *testing.T) []byte {
	a := []byte("IoTeX-Canary-Input-Block-0000001")
	b, e := PackCollisionProof(a, bytes.Repeat(a, 3))
	require.NoError(t, e)
	return b
}
func getVault(t *testing.T, m *memoryState, id uint64) Vault {
	t.Helper()
	v, e := GetVault(m, id)
	require.NoError(t, e)
	return v
}
func assertMoney(t *testing.T, want, got *big.Int) {
	t.Helper()
	require.Equal(t, 0, want.Cmp(got), "want %s, got %s", want, got)
}
func TestSandboxRealModules(t *testing.T) {
	d := sha256.Sum256([]byte("test"))
	sk, pk := wotsKeygen(d)
	lpk, lsig := toyKeygenAndSign([]byte("seed"), d)
	for _, tc := range []struct {
		name         string
		selector     uint64
		pk, msg, sig []byte
	}{{"wots_sha256", 1, pk[:], d[:], wotsSign(sk, d)}, {"toy_lattice", 1, lpk, d[:], lsig}, {"canary_hash", 2, nil, []byte("hash input"), nil}} {
		t.Run(tc.name, func(t *testing.T) {
			code := module(t, tc.name)
			frame, e := rv64im.EncodeInputFrame(tc.selector, tc.pk, tc.msg, tc.sig)
			require.NoError(t, e)
			p := &SandboxPrecompile{MaxVerifyGas: 25000000}
			input, e := PackSandboxCall("execute", code, frame, uint64(0))
			require.NoError(t, e)
			gas := p.RequiredGas(input)
			b, e := p.Run(input)
			require.NoError(t, e)
			v, e := SandboxABI.Methods["execute"].Outputs.Unpack(b)
			require.NoError(t, e)
			require.Equal(t, true, v[0])
			require.Equal(t, true, v[1])
			require.Equal(t, gas, v[2])
			require.Len(t, b, 128)
			raw := append(u32(uint32(len(code))), u64(25000000)...)
			raw = append(raw, code...)
			raw = append(raw, frame...)
			b2, e := p.Run(raw)
			require.NoError(t, e)
			require.Equal(t, b, b2)
			require.True(t, p.local.entries[0].set)
		})
	}
	p := &SandboxPrecompile{}
	require.EqualValues(t, rv64im.GasBase, p.RequiredGas([]byte{1}))
	_, e := p.Run([]byte{1})
	require.Error(t, e)
	code := module(t, "canary_hash")
	pLow := &SandboxPrecompile{}
	input, _ := PackSandboxCall("execute", code, []byte{}, uint64(10))
	_, e = pLow.Run(input)
	require.ErrorIs(t, e, ErrInvalidInput)
	require.False(t, pLow.local.entries[0].set, "undersized gas ceiling must reject before entering SandboxCache")
	setupFloor := rv64im.SetupGas(len(code), 0)
	require.GreaterOrEqual(t, pLow.RequiredGas(input), setupFloor)

	subIn, _ := PackSandboxCall("execute", code, []byte{}, setupFloor+10)
	out, e := p.Run(subIn)
	require.NoError(t, e)
	require.Equal(t, byte(0), out[31])
	require.EqualValues(t, setupFloor+10, p.RequiredGas(subIn))
}
func TestPQVerifierNativeAndRegistered(t *testing.T) {
	m := newMemory()
	id := register(t, m, "wots_sha256", Signature)
	r, e := GetScheme(m, SchemeSLHDSA192s)
	require.NoError(t, e)
	require.Equal(t, Tier2Anchor, r.Tier)
	d := sha256.Sum256([]byte("message"))
	sk, pk := wotsKeygen(d)
	in, e := PackPQInput(id, pk[:], d[:], wotsSign(sk, d))
	require.NoError(t, e)
	p := &PQVerifier{Backend: m}
	out, e := p.Run(in)
	require.NoError(t, e)
	require.Equal(t, byte(1), out[31])
	require.Greater(t, p.RequiredGas(in), uint64(0))
	slhPK, slhSK, e := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, bytes.NewReader(bytes.Repeat([]byte{3}, 128)))
	require.NoError(t, e)
	sig, e := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, []byte("native message"), nil)
	require.NoError(t, e)
	native, e := PackPQInput(SchemeSLHDSA192s, slhPK, []byte("native message"), sig)
	require.NoError(t, e)
	out, e = p.Run(native)
	require.NoError(t, e)
	require.Equal(t, byte(1), out[31])
	require.EqualValues(t, 255000, p.RequiredGas(native))
	require.NoError(t, MarkSchemeBrokenAndQuarantine(m, id, attacker))
	require.True(t, SchemeBroken(m, id))
	_, e = p.Run(in)
	require.Error(t, e)
	out, e = p.Run(native)
	require.NoError(t, e)
	require.Equal(t, byte(1), out[31])
	for _, bad := range [][]byte{nil, in[:8], append(bytes.Clone(in), 0)} {
		_, e = p.Run(bad)
		require.Error(t, e)
	}
	require.NoError(t, MarkSchemeBrokenAndQuarantine(m, SchemeSLHDSA192s, attacker))
	r, e = GetScheme(m, SchemeSLHDSA192s)
	require.NoError(t, e)
	require.Equal(t, Tier2Anchor, r.Tier)
	require.True(t, SchemeBroken(m, SchemeSLHDSA192s))
	require.Equal(t, crypto.Keccak256Hash([]byte("CriticalAnchorBreakAlert(uint16)")), m.Logs[len(m.Logs)-1].Topics[0])
}
func TestVaultTicketsBondsAndSettlement(t *testing.T) {
	m := newMemory()
	sid := register(t, m, "canary_hash", Hash)
	id := hashVault(t, m, sid, HashCollision, MinBountyStake, m.Height+MinLockBlocks+1000)
	v := getVault(t, m, id)
	shield := common.HexToAddress("0x51")
	sword := common.HexToAddress("0x52")
	mustCall(t, m, AddrBountyVault, shield, rau(20), "backShield", id)
	mustCall(t, m, AddrBountyVault, sword, rau(30), "backSword", id)
	m.advance(1)
	out := mustCall(t, m, AddrBountyVault, attacker, rau(10), "submitAttackTicket", id, []byte("bad"))
	require.Equal(t, byte(0), out[31])
	assertMoney(t, rau(2), m.GetBalance(AddrBurnSink))
	v = getVault(t, m, id)
	assertMoney(t, rau(10004), v.BountyBalance)
	proof := collisionProof(t)
	salt := [32]byte{1}
	ch := CommitHash(m.Chain, v, attacker, salt, proof)
	mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", id, ch)
	before := m.clone()
	_, e := call(m, AddrBountyVault, attacker, rau(400), "commitBreak", id, ch)
	require.Error(t, e)
	require.Equal(t, before.State, m.State)
	for k := 1; k < 16; k++ {
		owner := common.BigToAddress(big.NewInt(int64(k + 100)))
		bond := new(big.Int).Mul(ClaimBond, big.NewInt(int64((k+1)*(k+1))))
		mustCall(t, m, AddrBountyVault, owner, bond, "commitBreak", id, [32]byte{byte(k)})
	}
	_, e = call(m, AddrBountyVault, common.HexToAddress("0x9999"), rau(28900), "commitBreak", id, ch)
	require.Error(t, e)
	require.EqualValues(t, 16, getVault(t, m, id).ActiveUnrevealedCommits)
	m.advance(24)
	before = m.clone()
	_, e = call(m, AddrBountyVault, attacker, nil, "revealBreak", id, uint64(1), salt, []byte("invalid"))
	require.Error(t, e)
	require.Equal(t, before.State, m.State)
	mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", id, uint64(1), salt, proof)
	v = getVault(t, m, id)
	require.Equal(t, Broken, v.Status)
	require.Zero(t, v.ActiveUnrevealedCommits)
	assertMoney(t, rau(10004), v.WinnerEscrow)
	require.Zero(t, v.BountyBalance.Sign())
	r, e := GetScheme(m, sid)
	require.NoError(t, e)
	require.Equal(t, Tier3Quarantined, r.Tier)
	c, e := PendingCredit(m, creator)
	require.NoError(t, e)
	assertMoney(t, rau(4), c)
	_, e = call(m, AddrBountyVault, attacker, nil, "releaseAward", id)
	require.Error(t, e)
	m.Height = v.LockUntilBlock
	m.Finalized = m.Height
	mustCall(t, m, AddrBountyVault, attacker, nil, "releaseAward", id)
	mustCall(t, m, AddrBountyVault, sword, nil, "claimCredit")
	assertMoney(t, rau(50), m.GetBalance(sword))
	mustCall(t, m, AddrBountyVault, attacker, nil, "claimCredit")
	assertMoney(t, rau(10104), m.GetBalance(attacker))
	_, e = call(m, AddrBountyVault, attacker, nil, "releaseAward", id)
	require.Error(t, e)
}
func TestExpirySlashingAndShield(t *testing.T) {
	m := newMemory()
	sid := register(t, m, "canary_hash", Hash)
	id := hashVault(t, m, sid, HashCollision, MinBountyStake, m.Height+MinLockBlocks+100)
	mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", id, [32]byte{1})
	m.advance(1440)
	_, e := call(m, AddrBountyVault, creator, nil, "slashExpiredCommit", id, uint64(1))
	require.Error(t, e)
	m.advance(1)
	mustCall(t, m, AddrBountyVault, creator, nil, "slashExpiredCommit", id, uint64(1))
	assertMoney(t, rau(50), m.GetBalance(AddrBurnSink))
	v := getVault(t, m, id)
	assertMoney(t, rau(10040), v.BountyBalance)
	c, _ := PendingCredit(m, creator)
	assertMoney(t, rau(10), c)
	mustCall(t, m, AddrBountyVault, attacker, rau(10), "backShield", id)
	mustCall(t, m, AddrBountyVault, creator, rau(30), "backSword", id)
	mustCall(t, m, AddrBountyVault, creator, rau(10), "submitAttackTicket", id, []byte("bad"))
	m.Height = v.LockUntilBlock
	m.Finalized = m.Height
	mustCall(t, m, AddrBountyVault, creator, nil, "withdrawExpiredVault", id)
	mustCall(t, m, AddrBountyVault, attacker, nil, "claimCredit")
	assertMoney(t, rau(44), m.GetBalance(attacker))
	require.Equal(t, Withdrawn, getVault(t, m, id).Status)
}
func TestSignatureVaultAndQuarantinedPinnedReveal(t *testing.T) {
	m := newMemory()
	id := register(t, m, "toy_lattice", Signature)
	seed := []byte("creator-key")
	pk, _ := toyKeygenAndSign(seed, [32]byte{})
	lock := m.Height + MinLockBlocks + 100
	conf := ChallengeConfigHash(id, creator, lock, SigEUFCMA, pk, nil)
	out := mustCall(t, m, AddrBountyVault, creator, nil, "reserveChallenge", conf)
	anchor := new(big.Int).SetBytes(out).Uint64()
	m.advance(25)
	a, b := SelfTestDigests(m.Chain, id, m.BlockHash(anchor), pk)
	_, sigA := toyKeygenAndSign(seed, a)
	_, sigB := toyKeygenAndSign(seed, b)
	out = mustCall(t, m, AddrBountyVault, creator, MinBountyStake, "createSignatureVault", id, lock, pk, [32]byte{}, artifactURI, anchor, sigA, sigB)
	vid := new(big.Int).SetBytes(out).Uint64()
	v := getVault(t, m, vid)
	d := TargetDigest(m.Chain, v, attacker)
	proof := forgeToyLattice(pk, d)
	require.NotNil(t, proof)
	salt := [32]byte{3}
	mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, CommitHash(m.Chain, v, attacker, salt, proof))
	m.advance(24)
	mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, uint64(1), salt, proof)
	r, _ := GetScheme(m, id)
	require.Equal(t, Tier0Shadow, r.Tier)
	require.Equal(t, Broken, getVault(t, m, vid).Status)
	require.False(t, SchemeBroken(m, id))
	// A second vault remains provable after its scheme is quarantined.
	lock = m.Height + MinLockBlocks + 100
	conf = ChallengeConfigHash(id, creator, lock, SigEUFCMA, pk, nil)
	out = mustCall(t, m, AddrBountyVault, creator, nil, "reserveChallenge", conf)
	anchor = new(big.Int).SetBytes(out).Uint64()
	m.advance(25)
	a, b = SelfTestDigests(m.Chain, id, m.BlockHash(anchor), pk)
	_, sigA = toyKeygenAndSign(seed, a)
	_, sigB = toyKeygenAndSign(seed, b)
	out = mustCall(t, m, AddrBountyVault, creator, MinBountyStake, "createSignatureVault", id, lock, pk, [32]byte{}, artifactURI, anchor, sigA, sigB)
	vid = new(big.Int).SetBytes(out).Uint64()
	v = getVault(t, m, vid)
	d = TargetDigest(m.Chain, v, attacker)
	proof = forgeToyLattice(pk, d)
	require.NoError(t, MarkSchemeBrokenAndQuarantine(m, id, attacker))
	require.True(t, SchemeBroken(m, id))
	out = mustCall(t, m, AddrBountyVault, attacker, MinAttackTicketFee, "submitAttackTicket", vid, proof)
	require.Equal(t, byte(1), out[31])
}
func installDelegates(t *testing.T, m *memoryState) []*ecdsa.PrivateKey {
	t.Helper()
	keys := make([]*ecdsa.PrivateKey, 24)
	for i := range keys {
		key, e := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 1)}, 32))
		require.NoError(t, e)
		keys[i] = key
		m.Delegates[i] = DelegateKeyInfo{crypto.PubkeyToAddress(key.PublicKey), 0, crypto.FromECDSAPub(&key.PublicKey)}
	}
	m.Epoch = 7
	m.Set = DelegateSetHash(m.Epoch, m.Delegates)
	m.SnapshotOK = true
	return keys
}
func quorum(t *testing.T, keys []*ecdsa.PrivateKey, d [32]byte) [][]byte {
	t.Helper()
	sigs := make([][]byte, 17)
	for i := range sigs {
		sig, e := crypto.Sign(crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), d[:]), keys[i])
		require.NoError(t, e)
		sig[64] += 27
		sigs[i] = append([]byte{byte(i)}, sig...)
	}
	return sigs
}
func TestQuarantineAndStaticCalls(t *testing.T) {
	m := newMemory()
	keys := installDelegates(t, m)
	id := register(t, m, "toy_lattice", Signature)
	r, _ := GetScheme(m, id)
	d := QuarantineDigest(m.Chain, r, m.Epoch, m.Set, 0, m.Height+10, [32]byte{1})
	sigs := quorum(t, keys, d)
	bad := append([][]byte(nil), sigs...)
	bad[16] = bad[0]
	_, e := call(m, AddrCipherRegistry, attacker, nil, "quarantineScheme", id, m.Epoch, m.Set, uint64(0), m.Height+10, [32]byte{1}, bad)
	require.Error(t, e)
	mustCall(t, m, AddrCipherRegistry, attacker, nil, "quarantineScheme", id, m.Epoch, m.Set, uint64(0), m.Height+10, [32]byte{1}, sigs)
	r, _ = GetScheme(m, id)
	require.Equal(t, Tier3Quarantined, r.Tier)
	before := m.clone()
	input, _ := PackRegistryCall("getScheme", SchemeSLHDSA192s)
	_, e = (&CipherRegistry{Backend: m, Context: CallContext{To: AddrCipherRegistry, ReadOnly: true}}).Run(input)
	require.NoError(t, e)
	require.Equal(t, before.State, m.State)
	input, _ = PackRegistryCall("reserveCanonicalPreimage", id)
	_, e = (&CipherRegistry{Backend: m, Context: CallContext{To: AddrCipherRegistry, ReadOnly: true}}).Run(input)
	require.ErrorIs(t, e, ErrReadOnly)
	m.Chain = MainnetEVMChainID
	_, e = call(m, AddrCipherRegistry, creator, nil, "registerArenaScheme", uint8(Hash), module(t, "canary_hash"), uint32(0), uint32(0), uint32(0), uint64(5000000), "")
	require.Error(t, e)
}
func TestCanaryEighthBreak(t *testing.T) {
	m := newMemory()
	installDelegates(t, m)
	id := register(t, m, "toy_lattice", Signature)
	r, _ := GetScheme(m, id)
	anchor := m.Height + 24
	seeds := make([][]byte, 8)
	future := m.clone()
	future.advance(25)
	code := module(t, "toy_lattice")
	for i := uint64(0); i < 8; i++ {
		var pk []byte
		for attempt := 0; attempt < 100; attempt++ {
			seeds[i] = []byte(fmt.Sprintf("canary-%d-%d", i, attempt))
			pk, _ = toyKeygenAndSign(seeds[i], [32]byte{})
			a, b := SelfTestDigests(m.Chain, id, future.BlockHash(anchor), pk)
			_, sa := toyKeygenAndSign(seeds[i], a)
			_, sb := toyKeygenAndSign(seeds[i], b)
			if selfTests(future, r, code, pk, sa, sb, anchor, true) {
				break
			}
			require.Less(t, attempt, 99)
		}
		reg, e := PackCanaryRegistration(0, m.Epoch, i, pk, 0, nil, nil)
		require.NoError(t, e)
		mustCall(t, m, AddrCipherRegistry, m.Delegates[i].OperatorAddr, nil, "registerDelegateCanaryKey", id, reg)
	}
	m.advance(25)
	proofs := make([][]byte, 8)
	var firstPK []byte
	for i := uint64(0); i < 8; i++ {
		seed := seeds[i]
		pk, _ := toyKeygenAndSign(seed, [32]byte{})
		if i == 0 {
			firstPK = pk
		}
		a, b := SelfTestDigests(m.Chain, id, m.BlockHash(anchor), pk)
		_, sa := toyKeygenAndSign(seed, a)
		_, sb := toyKeygenAndSign(seed, b)
		reg, _ := PackCanaryRegistration(1, m.Epoch, i, pk, anchor, sa, sb)
		mustCall(t, m, AddrCipherRegistry, m.Delegates[i].OperatorAddr, nil, "registerDelegateCanaryKey", id, reg)
		target := CanaryTarget(m.Chain, r, m.Epoch, m.Set, i, attacker)
		proofs[i] = forgeToyLattice(pk, target)
		require.NotNil(t, proofs[i])
		ch := CanaryCommit(target, [32]byte{1}, proofs[i])
		bdy, _ := PackCanaryProof(0, m.Epoch, i, 0, ch, [32]byte{}, nil)
		mustCall(t, m, AddrCipherRegistry, attacker, ClaimBond, "revealCanaryBreak", id, bdy)
	}
	m.advance(24)
	for i := uint64(0); i < 8; i++ {
		b, _ := PackCanaryProof(1, m.Epoch, i, 1, [32]byte{}, [32]byte{1}, proofs[i])
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "revealCanaryBreak", id, b)
		r, _ = GetScheme(m, id)
		if i < 7 {
			require.Equal(t, Tier0Shadow, r.Tier)
		} else {
			require.Equal(t, Tier3Quarantined, r.Tier)
		}
	}
	target := CanaryTarget(m.Chain, r, m.Epoch, m.Set, 0, attacker)
	in, _ := PackPQInput(id, firstPK, target[:], proofs[0])
	_, err := (&PQVerifier{Backend: m}).Run(in)
	require.Error(t, err)
	require.NoError(t, VerifyConservation(m))
}
func TestPromotionAndCanonicalEvidence(t *testing.T) {
	m := newMemory()
	id := register(t, m, "canary_hash", Hash)
	lock := m.Height + GraduationMinBlocks + 2*OptimisticPromotionWindow + 1000
	vid := hashVault(t, m, id, HashCollision, ExposureCapRau, lock)
	m.advance(GraduationMinBlocks)
	mustCall(t, m, AddrCipherRegistry, creator, PromotionBond, "proposePromotion", id, uint8(Tier1Combiner), [32]byte{1})
	_, e := call(m, AddrCipherRegistry, attacker, nil, "finalizePromotion", id)
	require.Error(t, e)
	m.advance(OptimisticPromotionWindow)
	mustCall(t, m, AddrCipherRegistry, attacker, nil, "finalizePromotion", id)
	r, _ := GetScheme(m, id)
	require.Equal(t, Tier1Combiner, r.Tier)
	c, _ := PendingCredit(m, creator)
	assertMoney(t, PromotionBond, c)
	require.GreaterOrEqual(t, getVault(t, m, vid).LockUntilBlock, m.Height)
	// Direct collision evidence bypasses vault creation and quarantines immediately.
	a := bytes.Repeat([]byte("x"), 32)
	mustCall(t, m, AddrCipherRegistry, attacker, nil, "proveHashCollision", id, a, bytes.Repeat(a, 3))
	r, _ = GetScheme(m, id)
	require.Equal(t, Tier3Quarantined, r.Tier)
}
func TestStorageAndMalformed(t *testing.T) {
	m := newMemory()
	k := SlotKey([]byte("blob"))
	a := bytes.Repeat([]byte{1}, 99)
	WriteBytes(m, AddrSandbox, k, a)
	b, e := ReadBytes(m, AddrSandbox, k, 100)
	require.NoError(t, e)
	require.Equal(t, a, b)
	WriteBytes(m, AddrSandbox, k, []byte{2})
	b, e = ReadBytes(m, AddrSandbox, k, 100)
	require.NoError(t, e)
	require.Equal(t, []byte{2}, b)
	require.Zero(t, m.GetState(AddrSandbox, SlotKey(k[:], u64(1))))
	_, e = EncodeUint256(new(big.Int).Lsh(big.NewInt(1), 256))
	require.Error(t, e)
	input := make([]byte, 12)
	binary.BigEndian.PutUint32(input, ^uint32(0))
	p := &SandboxPrecompile{}
	require.EqualValues(t, rv64im.GasBase, p.RequiredGas(input))
	_, e = p.Run(input)
	require.Error(t, e)
}

func TestCanonicalPreimageAndAnchorBoundaries(t *testing.T) {
	m := newMemory()
	id := register(t, m, "canary_hash", Hash)
	_, e := call(m, AddrCipherRegistry, creator, nil, "reserveCanonicalPreimage", id)
	require.Error(t, e)
	m.advance(1)
	out := mustCall(t, m, AddrCipherRegistry, creator, nil, "reserveCanonicalPreimage", id)
	anchor := new(big.Int).SetBytes(out).Uint64()
	_, e = call(m, AddrCipherRegistry, creator, nil, "reserveCanonicalPreimage", id)
	require.Error(t, e)
	m.Height = anchor
	m.Finalized = m.Height
	_, e = call(m, AddrCipherRegistry, creator, nil, "materializeCanonicalPreimage", id)
	require.Error(t, e)
	m.advance(1)
	m.Finalized = anchor - 1
	_, e = call(m, AddrCipherRegistry, creator, nil, "materializeCanonicalPreimage", id)
	require.Error(t, e)
	m.Finalized = anchor
	out = mustCall(t, m, AddrCipherRegistry, creator, nil, "materializeCanonicalPreimage", id)
	var seed [32]byte
	copy(seed[:], out)
	m.advance(300)
	out = mustCall(t, m, AddrCipherRegistry, creator, nil, "materializeCanonicalPreimage", id)
	require.Equal(t, seed[:], out)
	vid := hashVault(t, m, id, CanonicalPreimage, MinBountyStake, m.Height+MinLockBlocks+100)
	canonProof := bytes.Repeat(seed[:], 3)
	// Direct submitAttackTicket on hash-mode vaults must fail to prevent mempool MEV theft.
	_, e = call(m, AddrBountyVault, attacker, MinAttackTicketFee, "submitAttackTicket", vid, canonProof)
	require.Error(t, e)
	salt := [32]byte{9}
	canonCommit := mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, CommitHash(m.Chain, getVault(t, m, vid), attacker, salt, canonProof))
	m.advance(MinRevealBlocks)
	mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, new(big.Int).SetBytes(canonCommit).Uint64(), salt, canonProof)
	r, _ := GetScheme(m, id)
	require.Equal(t, Tier3Quarantined, r.Tier)
	for _, age := range []uint64{0, 1, 256, 257} {
		t.Run(fmt.Sprint(age), func(t *testing.T) {
			s := newMemory()
			sid := register(t, s, "canary_hash", Hash)
			lock := s.Height + MinLockBlocks + 1000
			seed := []byte{1}
			config := ChallengeConfigHash(sid, creator, lock, HashCollision, nil, seed)
			b := mustCall(t, s, AddrBountyVault, creator, nil, "reserveChallenge", config)
			anchor := new(big.Int).SetBytes(b).Uint64()
			s.Height = anchor + age
			s.Finalized = s.Height
			_, err := call(s, AddrBountyVault, creator, MinBountyStake, "createHashVault", sid, uint8(HashCollision), lock, anchor, seed, artifactURI)
			if age == 0 || age == 257 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.NoError(t, VerifyConservation(s))
			}
		})
	}
}
func promotedCandidate(t *testing.T) (*memoryState, uint16, uint64) {
	t.Helper()
	m := newMemory()
	id := register(t, m, "canary_hash", Hash)
	vid := hashVault(t, m, id, HashCollision, ExposureCapRau, m.Height+GraduationMinBlocks+2*OptimisticPromotionWindow+1000)
	m.advance(GraduationMinBlocks)
	mustCall(t, m, AddrCipherRegistry, creator, PromotionBond, "proposePromotion", id, uint8(Tier1Combiner), [32]byte{1})
	return m, id, vid
}
func TestPromotionAwardsVetoAndExpiry(t *testing.T) {
	t.Run("locked award", func(t *testing.T) {
		m, id, vid := promotedCandidate(t)
		proof := collisionProof(t)
		salt := [32]byte{0x11}
		cid := mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, CommitHash(m.Chain, getVault(t, m, vid), attacker, salt, proof))
		m.advance(MinRevealBlocks)
		mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, new(big.Int).SetBytes(cid).Uint64(), salt, proof)
		c, _ := PendingCredit(m, attacker)
		assertMoney(t, ClaimBond, c)
		a, e := GetAccountingTotals(m)
		require.NoError(t, e)
		require.Zero(t, a.PBond.Sign())
		v := getVault(t, m, vid)
		m.Height = v.LockUntilBlock
		mustCall(t, m, AddrBountyVault, attacker, nil, "claimCredit")
		assertMoney(t, new(big.Int).Add(PromotionBond, ClaimBond), m.GetBalance(attacker))
		r, _ := GetScheme(m, id)
		require.Equal(t, Tier3Quarantined, r.Tier)
	})
	t.Run("direct award once", func(t *testing.T) {
		m, id, _ := promotedCandidate(t)
		a := bytes.Repeat([]byte{1}, 32)
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "proveHashCollision", id, a, bytes.Repeat(a, 3))
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "proveHashCollision", id, a, bytes.Repeat(a, 3))
		c, _ := PendingCredit(m, attacker)
		assertMoney(t, PromotionBond, c)
	})
	t.Run("veto burn", func(t *testing.T) {
		m, id, _ := promotedCandidate(t)
		keys := installDelegates(t, m)
		s, e := loadScheme(m, id)
		require.NoError(t, e)
		require.NotNil(t, s)
		p := s.Promotion
		deadline := m.Height + 5
		report := [32]byte{5}
		d := digest([]byte("IoTeX-IIP67-PromotionVeto-v4"), u64(m.Chain), AddrCipherRegistry[:], u16(id), s.Record.CodeHash[:], u64(m.Epoch), m.Set[:], u64(p.Nonce), []byte{byte(p.Target)}, p.Build[:], u64(p.End), u64(deadline), report[:])
		b, e := PackPromotionVeto(m.Epoch, m.Set, deadline, report, quorum(t, keys, d))
		require.NoError(t, e)
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "vetoPromotion", id, b)
		assertMoney(t, PromotionBond, m.GetBalance(AddrBurnSink))
		c, _ := PendingCredit(m, creator)
		require.Zero(t, c.Sign())
		_, e = call(m, AddrCipherRegistry, attacker, nil, "vetoPromotion", id, b)
		require.Error(t, e)
	})
	t.Run("lost readiness expiry", func(t *testing.T) {
		m, id, vid := promotedCandidate(t)
		v := getVault(t, m, vid)
		m.Height = v.LockUntilBlock
		m.Finalized = m.Height
		_, e := call(m, AddrCipherRegistry, attacker, nil, "finalizePromotion", id)
		require.Error(t, e)
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "expirePromotion", id)
		r, _ := GetScheme(m, id)
		require.Equal(t, Tier0Shadow, r.Tier)
		c, _ := PendingCredit(m, creator)
		assertMoney(t, PromotionBond, c)
	})
}
func TestOverflowRollbackAndCanonicalEncoding(t *testing.T) {
	m := newMemory()
	id := register(t, m, "canary_hash", Hash)
	vid := hashVault(t, m, id, HashCollision, MinBountyStake, m.Height+MinLockBlocks+100)
	for _, n := range []*big.Int{big.NewInt(-1), new(big.Int).Lsh(big.NewInt(1), 256)} {
		before := m.clone()
		_, e := call(m, AddrBountyVault, creator, n, "topUpBounty", vid)
		require.Error(t, e)
		require.Equal(t, before.State, m.State)
		require.Equal(t, before.Balances, m.Balances)
	}
	// Failure after pruning must restore both the bond and pending burn.
	mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, [32]byte{1})
	m.advance(1441)
	before := m.clone()
	_, e := call(m, AddrBountyVault, creator, rau(99), "commitBreak", vid, [32]byte{2})
	require.Error(t, e)
	require.Equal(t, before.State, m.State)
	require.Equal(t, before.Balances, m.Balances)
	mustCall(t, m, AddrBountyVault, creator, nil, "pruneExpiredCommits", vid)
	m.FailTransfer = true
	before = m.clone()
	_, e = call(m, AddrBountyVault, creator, nil, "claimCredit")
	require.Error(t, e)
	require.Equal(t, before.State, m.State)
	require.Equal(t, before.Logs, m.Logs)
	m.FailTransfer = false
	// An otherwise valid collision with trailing ABI bytes is not evidence:
	// per IIP-67 §4.3, revealBreak does NOT revert on failed proof — it slashes 10%
	// of the commit bond into bounty and leaves the vault Active (not broken).
	proof := append(collisionProof(t), make([]byte, 32)...)
	v := getVault(t, m, vid)
	salt := [32]byte{3}
	mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, CommitHash(m.Chain, v, attacker, salt, proof))
	m.advance(24)
	bountyPre := new(big.Int).Set(getVault(t, m, vid).BountyBalance)
	mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, uint64(2), salt, proof)
	vPost := getVault(t, m, vid)
	require.Equal(t, Active, vPost.Status)
	require.Equal(t, new(big.Int).Add(bountyPre, new(big.Int).Div(ClaimBond, big.NewInt(10))), vPost.BountyBalance)
	m.Height = ^uint64(0) - 10
	_, e = call(m, AddrBountyVault, creator, nil, "reserveChallenge", [32]byte{1})
	require.ErrorIs(t, e, ErrOverflow)
}
func TestGovernanceImmutableIdentityAndScheduledAnchor(t *testing.T) {
	m := newMemory()
	code := module(t, "toy_lattice")
	input, e := PackRegistryCall("enactGovernedScheme", uint16(0x100), uint8(Signature), uint8(Tier2Anchor), code, uint32(48), uint32(48), uint32(96), uint64(5000000), m.Height+10, "")
	require.NoError(t, e)
	p := &CipherRegistry{Backend: m, Context: CallContext{To: AddrCipherRegistry, Caller: creator}}
	_, e = p.Run(input)
	require.ErrorIs(t, e, ErrUnauthorized)
	p.AuthorizeGovernance = func(c CallContext, r SchemeRecord) bool {
		return c.Caller == creator && r.CodeHash == crypto.Keccak256Hash(code)
	}
	_, e = p.Run(input)
	require.NoError(t, e)
	r, e := GetScheme(m, 0x100)
	require.NoError(t, e)
	require.Equal(t, Tier0Shadow, r.Tier)
	m.advance(10)
	r, e = GetScheme(m, 0x100)
	require.NoError(t, e)
	require.Equal(t, Tier2Anchor, r.Tier)
	_, e = p.Run(input)
	require.Error(t, e)
	// Once the installed replacement is broken, it cannot justify removing the floor.
	require.NoError(t, MarkSchemeBrokenAndQuarantine(m, 0x100, attacker))
	keys := installDelegates(t, m)
	native, _ := GetScheme(m, SchemeSLHDSA192s)
	d := QuarantineDigest(m.Chain, native, m.Epoch, m.Set, 0, m.Height+1, [32]byte{1})
	_, e = call(m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeSLHDSA192s, m.Epoch, m.Set, uint64(0), m.Height+1, [32]byte{1}, quorum(t, keys, d))
	require.Error(t, e)
}
func TestNativeQuarantineContext(t *testing.T) {
	m := newMemory()
	id := register(t, m, "toy_lattice", Signature)
	slhPK, slhSK, e := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, bytes.NewReader(bytes.Repeat([]byte{9}, 128)))
	require.NoError(t, e)
	for i := range m.Delegates {
		m.Delegates[i] = DelegateKeyInfo{common.BigToAddress(big.NewInt(int64(i + 1))), SchemeSLHDSA192s, slhPK}
	}
	m.Epoch = 1
	m.SnapshotOK = true
	m.Set = DelegateSetHash(m.Epoch, m.Delegates)
	r, _ := GetScheme(m, id)
	d := QuarantineDigest(m.Chain, r, m.Epoch, m.Set, 0, m.Height+1, [32]byte{1})
	sig, e := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, d[:], []byte("IoTeX-PQ-Quarantine-v1"))
	require.NoError(t, e)
	sigs := make([][]byte, 17)
	for i := range sigs {
		sigs[i] = append([]byte{byte(i)}, sig...)
	}
	mustCall(t, m, AddrCipherRegistry, attacker, nil, "quarantineScheme", id, m.Epoch, m.Set, uint64(0), m.Height+1, [32]byte{1}, sigs)
}
func TestVerifierBoundsAndMessageHash(t *testing.T) {
	m := newMemory()
	id := register(t, m, "wots_sha256", Signature)
	message := []byte("not thirty-two bytes")
	rawHash := sha256.Sum256(message)
	d := digest([]byte("IoTeX-BunkerNet-V2-Raw:"), message)
	sk, pk := wotsKeygen(d)
	sig := wotsSign(sk, d)
	p := &PQVerifier{Backend: m}
	input, _ := PackPQInput(id, pk[:], message, sig)
	out, _ := p.Run(input)
	require.Equal(t, byte(1), out[31])
	// Domain separation check: signing raw sha256(message) without the prefix must NOT verify.
	skRaw, pkRaw := wotsKeygen(rawHash)
	sigRaw := wotsSign(skRaw, rawHash)
	rawIn, _ := PackPQInput(id, pkRaw[:], message, sigRaw)
	rawOut, rawErr := p.Run(rawIn)
	require.NoError(t, rawErr)
	require.Equal(t, byte(0), rawOut[31])
	for _, v := range []struct {
		id           uint16
		pk, msg, sig []byte
	}{{id, pk[:31], message, sig}, {id, pk[:], message, append(sig, 0)}, {id + 1, pk[:], message, sig}} {
		in, _ := PackPQInput(v.id, v.pk, v.msg, v.sig)
		_, e := p.Run(in)
		require.Error(t, e)
	}
	// Well-formed wrong signature returns 0x00 without error.
	badSig := bytes.Clone(sig)
	badSig[0] ^= 1
	badIn, _ := PackPQInput(id, pk[:], message, badSig)
	out, e := p.Run(badIn)
	require.NoError(t, e)
	require.Equal(t, byte(0), out[31])
	hashID := register(t, m, "canary_hash", Hash)
	input, _ = PackPQInput(hashID, nil, message, nil)
	_, e = p.Run(input)
	require.Error(t, e)
	for _, gas := range []uint64{1, 25000001} {
		_, e := call(m, AddrCipherRegistry, creator, nil, "registerArenaScheme", uint8(Hash), module(t, "canary_hash"), uint32(0), uint32(0), uint32(0), gas, "")
		require.Error(t, e)
	}
}

func TestExpiredLoserResolutionAndPostLockReveal(t *testing.T) {
	for _, postLock := range []bool{false, true} {
		t.Run(fmt.Sprint(postLock), func(t *testing.T) {
			m := newMemory()
			sid := register(t, m, "canary_hash", Hash)
			vid := hashVault(t, m, sid, HashCollision, MinBountyStake, m.Height+MinLockBlocks+100)
			v := getVault(t, m, vid)
			proof := collisionProof(t)
			salt := [32]byte{7}
			if postLock {
				m.Height = v.LockUntilBlock - 1
				mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, CommitHash(m.Chain, v, attacker, salt, proof))
				m.advance(24)
				_, e := call(m, AddrBountyVault, creator, nil, "withdrawExpiredVault", vid)
				require.Error(t, e)
				mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, uint64(1), salt, proof)
				mustCall(t, m, AddrBountyVault, attacker, nil, "releaseAward", vid)
			} else {
				mustCall(t, m, AddrBountyVault, creator, ClaimBond, "commitBreak", vid, [32]byte{1})
				m.advance(1)
				mustCall(t, m, AddrBountyVault, attacker, rau(400), "commitBreak", vid, CommitHash(m.Chain, v, attacker, salt, proof))
				m.advance(1440)
				mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, uint64(2), salt, proof)
				v = getVault(t, m, vid)
				assertMoney(t, rau(10040), v.WinnerEscrow)
				assertMoney(t, rau(50), m.GetBalance(AddrBurnSink))
				c, _ := PendingCredit(m, attacker)
				assertMoney(t, rau(410), c)
			}
		})
	}
}
func TestSwordProRataAndStaticViews(t *testing.T) {
	m := newMemory()
	sid := register(t, m, "canary_hash", Hash)
	vid := hashVault(t, m, sid, HashCollision, MinBountyStake, m.Height+MinLockBlocks+100)
	other := common.HexToAddress("0xf00d")
	mustCall(t, m, AddrBountyVault, creator, rau(40), "backShield", vid)
	mustCall(t, m, AddrBountyVault, attacker, rau(3), "backSword", vid)
	mustCall(t, m, AddrBountyVault, other, rau(7), "backSword", vid)
	m.advance(1)
	for _, q := range []struct {
		name string
		args []any
	}{{"getVault", []any{vid}}, {"survivedBountyBlocks", []any{vid}}, {"schemeSurvivedBountyBlocks", []any{sid}}, {"pendingCredit", []any{creator}}, {"accountingTotals", nil}} {
		before := m.clone()
		b, e := PackVaultCall(q.name, q.args...)
		require.NoError(t, e)
		_, e = (&BountyVaultRegistry{Backend: m, Context: CallContext{To: AddrBountyVault, ReadOnly: true}}).Run(b)
		require.NoError(t, e)
		require.Equal(t, before.State, m.State)
		require.Equal(t, before.Logs, m.Logs)
	}
	proof := collisionProof(t)
	salt := [32]byte{0x22}
	cid := mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, CommitHash(m.Chain, getVault(t, m, vid), attacker, salt, proof))
	m.advance(MinRevealBlocks)
	mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, new(big.Int).SetBytes(cid).Uint64(), salt, proof)
	m.Height = getVault(t, m, vid).LockUntilBlock
	mustCall(t, m, AddrBountyVault, attacker, nil, "claimCredit")
	mustCall(t, m, AddrBountyVault, other, nil, "claimCredit")
	assertMoney(t, new(big.Int).Add(rau(15), ClaimBond), m.GetBalance(attacker))
	assertMoney(t, rau(35), m.GetBalance(other))
}

func TestPQVerifierIsBunkerNetNon4691HighGas(t *testing.T) {
	m := newMemory()
	m.Chain = 4690 // non-4691 test chain ID with IsBunkerNet enabled

	xmssCode := module(t, "xmss_10_192")
	regCall, err := PackRegistryCall(
		"registerArenaScheme",
		uint8(Signature),
		xmssCode,
		uint32(xmss.PubKeySize),
		uint32(xmss.PubKeySize),
		uint32(xmss.SigSizeH10),
		uint64(15_000_000),
		"sha256:xmss-test",
	)
	require.NoError(t, err)
	reg := &CipherRegistry{
		Backend:     m,
		Context:     CallContext{Caller: creator, To: AddrCipherRegistry},
		IsBunkerNet: true,
	}
	out, err := reg.Run(regCall)
	require.NoError(t, err)
	schemeID := uint16(new(big.Int).SetBytes(out).Uint64())

	skSeed := bytes.Repeat([]byte{0x11}, xmss.N)
	skPRF := bytes.Repeat([]byte{0x22}, xmss.N)
	pubSeed := bytes.Repeat([]byte{0x33}, xmss.N)
	xs, err := xmss.GenerateTreeParallel(skSeed, skPRF, pubSeed, 10, 0)
	require.NoError(t, err)
	defer xs.Close()

	digest32 := sha256.Sum256([]byte("bunkernet-xmss-non-4691"))
	_, sig, err := xs.SignNext(digest32[:])
	require.NoError(t, err)

	pqIn, err := PackPQInput(schemeID, xs.PublicKeyBytes(), digest32[:], sig)
	require.NoError(t, err)

	verifierEnabled := &PQVerifier{Backend: m, IsBunkerNet: true}
	gas := verifierEnabled.RequiredGas(pqIn)
	require.Greater(t, gas, uint64(5_000_000))
	out, err = verifierEnabled.Run(pqIn)
	require.NoError(t, err)
	require.Len(t, out, 32)
	require.Equal(t, byte(1), out[31])

	verifierDisabled := &PQVerifier{Backend: m, IsBunkerNet: false}
	_, err = verifierDisabled.Run(pqIn)
	require.Error(t, err)
}

type countingBackend struct {
	StateBackend
	reads uint64
}

func (c *countingBackend) GetState(a common.Address, k common.Hash) common.Hash {
	c.reads++
	return c.StateBackend.GetState(a, k)
}

func TestZeroAndLowGasCallsBounded(t *testing.T) {
	// Single-instruction RV64IM infinite loop: jal x0, 0 (0x0000006f LE).
	loopCode := []byte{0x6f, 0x00, 0x00, 0x00}
	frame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, make([]byte, 32), bytes.Repeat([]byte{1}, 32), make([]byte, 32))
	require.NoError(t, err)

	budget := NewSandboxBudget(rv64im.MaxSandboxGasPerBlockBunkerNet)
	sbIn, err := PackSandboxCall("execute", loopCode, frame, uint64(25_000_000))
	require.NoError(t, err)

	// 0 forwarded gas: must reject above GasLimit without executing RV64IM or consuming Budget.
	sbZero := &SandboxPrecompile{
		MaxVerifyGas: 25_000_000,
		Budget:       budget,
		HasGasLimit:  true,
		GasLimit:     0,
	}
	reqZero := sbZero.RequiredGas(sbIn)
	require.Greater(t, reqZero, uint64(0))
	require.Zero(t, budget.Used())

	// Below SetupGas (~133,577): must reject BEFORE running RV64IM or consuming Budget.
	sbBelow := &SandboxPrecompile{
		MaxVerifyGas: 25_000_000,
		Budget:       budget,
		HasGasLimit:  true,
		GasLimit:     50_000,
	}
	reqBelow := sbBelow.RequiredGas(sbIn)
	require.Greater(t, reqBelow, uint64(50_000))
	require.Zero(t, budget.Used())

	// Partial gas above SetupGas (200,000): stops at 200k ceiling, charges 200k to budget, returns 200,001 > 200k.
	sbCap := &SandboxPrecompile{
		MaxVerifyGas: 25_000_000,
		Budget:       budget,
		HasGasLimit:  true,
		GasLimit:     200_000,
	}
	reqCap := sbCap.RequiredGas(sbIn)
	require.Equal(t, uint64(200_001), reqCap)
	require.Equal(t, uint64(200_000), budget.Used())

	// Same protection on PQVerifier (0x64000B) for both RV64IM and native SLH-DSA.
	m := newMemory()
	regIn, err := PackRegistryCall("registerArenaScheme", uint8(Signature), loopCode, uint32(32), uint32(32), uint32(64), uint64(25_000_000), "loop")
	require.NoError(t, err)
	out, err := (&CipherRegistry{Backend: m, Context: CallContext{Caller: creator, To: AddrCipherRegistry}, IsBunkerNet: true}).Run(regIn)
	require.NoError(t, err)
	loopID := uint16(new(big.Int).SetBytes(out).Uint64())

	pqLoopIn, err := PackPQInput(loopID, make([]byte, 32), bytes.Repeat([]byte{2}, 32), make([]byte, 32))
	require.NoError(t, err)

	budget2 := NewSandboxBudget(rv64im.MaxSandboxGasPerBlockBunkerNet)
	pqZero := &PQVerifier{Backend: m, IsBunkerNet: true, Budget: budget2, HasGasLimit: true, GasLimit: 0}
	require.Greater(t, pqZero.RequiredGas(pqLoopIn), uint64(0))
	require.Zero(t, budget2.Used())

	pqLow := &PQVerifier{Backend: m, IsBunkerNet: true, Budget: budget2, HasGasLimit: true, GasLimit: 200_000}
	require.Equal(t, uint64(200_001), pqLow.RequiredGas(pqLoopIn))
	require.Equal(t, uint64(200_000), budget2.Used())

	slhIn, err := PackPQInput(SchemeSLHDSA192s, make([]byte, 48), []byte("msg"), make([]byte, 16224))
	require.NoError(t, err)
	pqSLHZero := &PQVerifier{Backend: m, IsBunkerNet: true, Budget: budget2, HasGasLimit: true, GasLimit: 1000}
	require.Equal(t, pqAdmissionGas(len(slhIn)), pqSLHZero.RequiredGas(slhIn))
	require.Greater(t, pqSLHZero.RequiredGas(slhIn), uint64(rv64im.GasBase))
	require.Equal(t, uint64(200_000), budget2.Used())

	// Partial gas below NativeGasSLHDSA192s fails fast with GasLimit+1 without running SLH-DSA or debiting budget.
	pqSLHLow := &PQVerifier{Backend: m, IsBunkerNet: true, Budget: budget2, HasGasLimit: true, GasLimit: 10_000}
	require.Equal(t, uint64(10_001), pqSLHLow.RequiredGas(slhIn))
	require.Equal(t, uint64(200_000), budget2.Used())
}

func TestKeyedStorageScalingAndReservationIsolation(t *testing.T) {
	m := newMemory()
	code := module(t, "wots_sha256")
	for i := 0; i < 20; i++ {
		out := mustCall(t, m, AddrCipherRegistry, creator, nil, "registerArenaScheme", uint8(Signature), code, uint32(32), uint32(32), uint32(2144), uint64(5_000_000), fmt.Sprintf("s%d", i))
		require.NotEmpty(t, out)
	}
	sid := register(t, m, "canary_hash", Hash)
	vid := hashVault(t, m, sid, HashCollision, MinBountyStake, m.Height+MinLockBlocks+100)
	mustCall(t, m, AddrBountyVault, creator, rau(10), "backShield", vid)

	// 250 challenge reservations from another user must remain O(1) and never block vault withdrawal.
	for i := 0; i < 250; i++ {
		mustCall(t, m, AddrBountyVault, attacker, nil, "reserveChallenge", crypto.Keccak256Hash(u64(uint64(i+1))))
	}

	// Verify PQVerifier on scheme 0x8000 does O(1) reads regardless of 20 schemes + 250 reservations.
	d := sha256.Sum256([]byte("msg"))
	sk, pk := wotsKeygen(d)
	pqIn, err := PackPQInput(0x8000, pk[:], d[:], wotsSign(sk, d))
	require.NoError(t, err)

	// Measure baseline O(1) reads with 1 scheme vs 20 schemes + 250 reservations:
	// keyed reads depend only on the verified scheme's own code size (~9 KB = ~323 slots).
	cb := &countingBackend{StateBackend: m}
	out, err := (&PQVerifier{Backend: cb, IsBunkerNet: true}).Run(pqIn)
	require.NoError(t, err)
	require.Equal(t, byte(1), out[31])
	require.Less(t, cb.reads, uint64(400))

	// Register 20 MORE schemes and verify exact read count for scheme 0x8000 stays unchanged.
	for i := 0; i < 20; i++ {
		mustCall(t, m, AddrCipherRegistry, creator, nil, "registerArenaScheme", uint8(Signature), code, uint32(32), uint32(32), uint32(2144), uint64(5_000_000), fmt.Sprintf("extra%d", i))
	}
	cb2 := &countingBackend{StateBackend: m}
	_, err = (&PQVerifier{Backend: cb2, IsBunkerNet: true}).Run(pqIn)
	require.NoError(t, err)
	require.Equal(t, cb.reads, cb2.reads)

	// Invalid/unknown scheme reads <= 2 storage slots.
	cbBad := &countingBackend{StateBackend: m}
	badIn, _ := PackPQInput(0x9999, pk[:], d[:], wotsSign(sk, d))
	_, err = (&PQVerifier{Backend: cbBad, IsBunkerNet: true}).Run(badIn)
	require.Error(t, err)
	require.LessOrEqual(t, cbBad.reads, uint64(2))

	// Expired vault withdrawal and claim still succeed cleanly.
	v := getVault(t, m, vid)
	m.Height = v.LockUntilBlock
	m.Finalized = m.Height
	mustCall(t, m, AddrBountyVault, creator, nil, "withdrawExpiredVault", vid)
	mustCall(t, m, AddrBountyVault, creator, nil, "claimCredit")
	assertMoney(t, new(big.Int).Add(MinBountyStake, rau(10)), m.GetBalance(creator))
}

func TestAttackTicketRejectsHashWitnessMEV(t *testing.T) {
	m := newMemory()
	sid := register(t, m, "canary_hash", Hash)
	vid := hashVault(t, m, sid, HashCollision, MinBountyStake, m.Height+MinLockBlocks+100)
	v := getVault(t, m, vid)
	proof := collisionProof(t)
	salt := [32]byte{0x33}
	ch := CommitHash(m.Chain, v, attacker, salt, proof)
	cidOut := mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, ch)
	cid := new(big.Int).SetBytes(cidOut).Uint64()

	// Mempool searcher attempts to copy valid hash witness into submitAttackTicket.
	searcher := common.HexToAddress("0xdead01")
	before := m.clone()
	_, err := call(m, AddrBountyVault, searcher, MinAttackTicketFee, "submitAttackTicket", vid, proof)
	require.Error(t, err)
	require.Equal(t, before.State, m.State)
	require.Equal(t, Active, getVault(t, m, vid).Status)

	// Invalid hash ticket still fails cleanly and feeds 40/40/20 split.
	resOut := mustCall(t, m, AddrBountyVault, searcher, MinAttackTicketFee, "submitAttackTicket", vid, []byte("bad-proof"))
	require.Equal(t, byte(0), resOut[31])

	// Original researcher reveals after delay and wins cleanly.
	m.advance(MinRevealBlocks)
	mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, cid, salt, proof)
	vAfter := getVault(t, m, vid)
	require.Equal(t, Broken, vAfter.Status)
	require.Equal(t, attacker, vAfter.Winner)
}

func TestBackSwordSnipingPrevention(t *testing.T) {
	t.Run("one rau late sword cannot capture unopposed shield", func(t *testing.T) {
		m := newMemory()
		sid := register(t, m, "canary_hash", Hash)
		vid := hashVault(t, m, sid, HashCollision, MinBountyStake, m.Height+MinLockBlocks+100)
		shielder := common.HexToAddress("0x5101")
		sniper := common.HexToAddress("0x5202")
		mustCall(t, m, AddrBountyVault, shielder, rau(100), "backShield", vid)

		v := getVault(t, m, vid)
		proof := collisionProof(t)
		salt := [32]byte{0x44}
		cidOut := mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, CommitHash(m.Chain, v, attacker, salt, proof))
		cid := new(big.Int).SetBytes(cidOut).Uint64()

		// Sniper calls backSword AFTER commit (1 Rau), then reveals happen.
		m.advance(1)
		mustCall(t, m, AddrBountyVault, sniper, big.NewInt(1), "backSword", vid)
		m.advance(MinRevealBlocks)
		mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, cid, salt, proof)

		// Sniper gets only 1 Rau refund; Creator gets unopposed Shield at lock expiry.
		cSniper, err := PendingCredit(m, sniper)
		require.NoError(t, err)
		assertMoney(t, big.NewInt(1), cSniper)

		m.Height = getVault(t, m, vid).LockUntilBlock
		cCreator, err := PendingCredit(m, creator)
		require.NoError(t, err)
		assertMoney(t, rau(100), cCreator)
	})

	t.Run("late sword cannot dilute pre-commit sword", func(t *testing.T) {
		m := newMemory()
		sid := register(t, m, "canary_hash", Hash)
		vid := hashVault(t, m, sid, HashCollision, MinBountyStake, m.Height+MinLockBlocks+100)
		shielder := common.HexToAddress("0x5103")
		earlySword := common.HexToAddress("0x5204")
		sniper := common.HexToAddress("0x5205")
		mustCall(t, m, AddrBountyVault, shielder, rau(100), "backShield", vid)
		mustCall(t, m, AddrBountyVault, earlySword, rau(10), "backSword", vid)
		m.advance(1)

		v := getVault(t, m, vid)
		proof := collisionProof(t)
		salt := [32]byte{0x45}
		cidOut := mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, CommitHash(m.Chain, v, attacker, salt, proof))
		cid := new(big.Int).SetBytes(cidOut).Uint64()

		// Late 1000 IOTX sniper after commit receives only principal refund.
		mustCall(t, m, AddrBountyVault, sniper, rau(1000), "backSword", vid)
		m.advance(MinRevealBlocks)
		mustCall(t, m, AddrBountyVault, attacker, nil, "revealBreak", vid, cid, salt, proof)

		mustCall(t, m, AddrBountyVault, sniper, nil, "claimCredit")
		assertMoney(t, rau(1000), m.GetBalance(sniper))

		m.Height = getVault(t, m, vid).LockUntilBlock
		mustCall(t, m, AddrBountyVault, earlySword, nil, "claimCredit")
		assertMoney(t, rau(110), m.GetBalance(earlySword))
	})
}

func TestAggregateSandboxBlockBudget(t *testing.T) {
	d := sha256.Sum256([]byte("budget-msg"))
	sk, pk := wotsKeygen(d)
	sig := wotsSign(sk, d)

	m := newMemory()
	id := register(t, m, "wots_sha256", Signature)
	pqIn, err := PackPQInput(id, pk[:], d[:], sig)
	require.NoError(t, err)

	// Run once unbudgeted to measure single verification cost.
	p0 := &PQVerifier{Backend: m, IsBunkerNet: true}
	singleGas := p0.RequiredGas(pqIn)
	require.Greater(t, singleGas, uint64(rv64im.GasBase))

	// Budget allows exactly 2 verifications, rejects 3rd even when SandboxCache hits.
	budget := NewSandboxBudget(2*singleGas + 100)
	cache := &SandboxCache{}

	for i := 0; i < 2; i++ {
		p := &PQVerifier{Backend: m, IsBunkerNet: true, Cache: cache, Budget: budget, HasGasLimit: true, GasLimit: 5_000_000}
		req := p.RequiredGas(pqIn)
		require.Equal(t, singleGas, req)
		out, runErr := p.Run(pqIn)
		require.NoError(t, runErr)
		require.Equal(t, byte(1), out[31])
	}
	require.Equal(t, 2*singleGas, budget.Used())

	// Third call with identical inputs hits budget exhaustion.
	p3 := &PQVerifier{Backend: m, IsBunkerNet: true, Cache: cache, Budget: budget, HasGasLimit: true, GasLimit: 5_000_000}
	_ = p3.RequiredGas(pqIn)
	_, err = p3.Run(pqIn)
	require.ErrorIs(t, err, ErrOutOfBudget)
	require.LessOrEqual(t, budget.Used(), budget.Limit())
}

func TestBrokenCanaryExcludedFromReadinessAndEpochSnapshotFrozen(t *testing.T) {
	m := newMemory()
	installDelegates(t, m)
	id := register(t, m, "toy_lattice", Signature)
	r, _ := GetScheme(m, id)

	// Fund a qualified Signature vault with full ExposureCapRau and mature GraduationMinBlocks.
	vSeed := []byte("sig-vault-exposure")
	vpk, _ := toyKeygenAndSign(vSeed, [32]byte{})
	lock := m.Height + GraduationMinBlocks + 2*OptimisticPromotionWindow + 1000
	conf := ChallengeConfigHash(id, creator, lock, SigEUFCMA, vpk, nil)
	bResv := mustCall(t, m, AddrBountyVault, creator, nil, "reserveChallenge", conf)
	vAnchor := new(big.Int).SetBytes(bResv).Uint64()
	m.advance(25)
	da, db := SelfTestDigests(m.Chain, id, m.BlockHash(vAnchor), vpk)
	_, vsa := toyKeygenAndSign(vSeed, da)
	_, vsb := toyKeygenAndSign(vSeed, db)
	mustCall(t, m, AddrBountyVault, creator, ExposureCapRau, "createSignatureVault", id, lock, vpk, [32]byte{}, artifactURI, vAnchor, vsa, vsb)
	m.advance(GraduationMinBlocks)

	// Register 18 canaries (0..17), activate 0..16 (17 ready), leaving 17 pending activation.
	anchor := m.Height + 24
	future := m.clone()
	future.advance(25)
	code := module(t, "toy_lattice")
	seeds := make([][]byte, 18)
	pks := make([][]byte, 18)
	for i := uint64(0); i < 18; i++ {
		for attempt := 0; attempt < 100; attempt++ {
			seeds[i] = []byte(fmt.Sprintf("promo-canary-%d-%d", i, attempt))
			pks[i], _ = toyKeygenAndSign(seeds[i], [32]byte{})
			a, b := SelfTestDigests(m.Chain, id, future.BlockHash(anchor), pks[i])
			_, sa := toyKeygenAndSign(seeds[i], a)
			_, sb := toyKeygenAndSign(seeds[i], b)
			if selfTests(future, r, code, pks[i], sa, sb, anchor, true) {
				break
			}
		}
		reg, e := PackCanaryRegistration(0, m.Epoch, i, pks[i], 0, nil, nil)
		require.NoError(t, e)
		mustCall(t, m, AddrCipherRegistry, m.Delegates[i].OperatorAddr, nil, "registerDelegateCanaryKey", id, reg)
	}

	// Simulate mid-epoch delegate guard rotation inside the SAME epoch: frozen bn:epochds must keep setHash unchanged.
	frozenEpoch, frozenSet, _, err := snapshot(m)
	require.NoError(t, err)
	rotKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{0x77}, 32))
	require.NoError(t, err)
	m.Delegates[0].AuthPubKey = crypto.FromECDSAPub(&rotKey.PublicKey)
	m.Set = DelegateSetHash(m.Epoch, m.Delegates)
	curEp, curSet, _, err := snapshot(m)
	require.NoError(t, err)
	require.Equal(t, frozenEpoch, curEp)
	require.Equal(t, frozenSet, curSet)

	// Activate canaries 0..16 (17 intact ready canaries).
	m.advance(25)
	for i := uint64(0); i < 17; i++ {
		a, b := SelfTestDigests(m.Chain, id, m.BlockHash(anchor), pks[i])
		_, sa := toyKeygenAndSign(seeds[i], a)
		_, sb := toyKeygenAndSign(seeds[i], b)
		reg, _ := PackCanaryRegistration(1, m.Epoch, i, pks[i], anchor, sa, sb)
		mustCall(t, m, AddrCipherRegistry, m.Delegates[i].OperatorAddr, nil, "registerDelegateCanaryKey", id, reg)
	}

	// Break canary 0 (using frozenSet): intact ready drops from 17 to 16 -> proposePromotion MUST fail.
	target := CanaryTarget(m.Chain, r, m.Epoch, frozenSet, 0, attacker)
	proof := forgeToyLattice(pks[0], target)
	require.NotNil(t, proof)
	ch := CanaryCommit(target, [32]byte{9}, proof)
	bdy0, _ := PackCanaryProof(0, m.Epoch, 0, 0, ch, [32]byte{}, nil)
	mustCall(t, m, AddrCipherRegistry, attacker, ClaimBond, "revealCanaryBreak", id, bdy0)
	m.advance(24)
	bdy1, _ := PackCanaryProof(1, m.Epoch, 0, 1, [32]byte{}, [32]byte{9}, proof)
	mustCall(t, m, AddrCipherRegistry, attacker, nil, "revealCanaryBreak", id, bdy1)

	_, err = call(m, AddrCipherRegistry, creator, PromotionBond, "proposePromotion", id, uint8(Tier1Combiner), [32]byte{1})
	require.Error(t, err, "broken canary must reduce intact readiness below 17")

	// Activate 18th canary (slot 17): intact ready returns to 17 -> proposePromotion succeeds.
	a17, b17 := SelfTestDigests(m.Chain, id, m.BlockHash(anchor), pks[17])
	_, sa17 := toyKeygenAndSign(seeds[17], a17)
	_, sb17 := toyKeygenAndSign(seeds[17], b17)
	reg17, _ := PackCanaryRegistration(1, m.Epoch, 17, pks[17], anchor, sa17, sb17)
	mustCall(t, m, AddrCipherRegistry, m.Delegates[17].OperatorAddr, nil, "registerDelegateCanaryKey", id, reg17)
	mustCall(t, m, AddrCipherRegistry, creator, PromotionBond, "proposePromotion", id, uint8(Tier1Combiner), [32]byte{1})

	// Chunked credits + saveKey bound: >600 distinct future unlock awards partition cleanly without hitting maxRecordBytes.
	bigOwner := common.HexToAddress("0xdead01")
	m.Balances[AddrBountyVault] = new(big.Int).Add(m.GetBalance(AddrBountyVault), rau(1000))
	tr, err := newTransition(m, CallContext{Caller: bigOwner, To: AddrBountyVault})
	require.NoError(t, err)
	tr.markTotalsDirty()
	tr.totals.D.Add(tr.totals.D, rau(600))
	baseH := m.Height + 10
	for i := uint64(0); i < 600; i++ {
		require.NoError(t, tr.award(bigOwner, rau(1), baseH+i))
	}
	require.NoError(t, tr.commit())

	// Oversized single saveKey record must be rejected before writing unreadable state.
	require.ErrorIs(t, saveKey(m, AddrBountyVault, SlotKey([]byte("oversize")), bytes.Repeat([]byte("a"), maxRecordBytes+1)), ErrInvalidInput)

	// Half unlock -> claim 300 entries; then full unlock -> claim remaining 300 entries.
	m.Height = baseH + 299
	avail, err := PendingCredit(m, bigOwner)
	require.NoError(t, err)
	assertMoney(t, rau(300), avail)
	mustCall(t, m, AddrBountyVault, bigOwner, nil, "claimCredit")
	assertMoney(t, rau(300), m.GetBalance(bigOwner))

	m.Height = baseH + 600
	mustCall(t, m, AddrBountyVault, bigOwner, nil, "claimCredit")
	assertMoney(t, rau(600), m.GetBalance(bigOwner))
}

func bruteForceExposure(s StateBackend, vids []uint64, id uint16, since uint64) (uint64, *big.Int, error) {
	t, err := newTransition(s, CallContext{To: AddrBountyVault, ReadOnly: true})
	if err != nil {
		return 0, nil, err
	}
	var events []exposureEvent
	for _, vid := range vids {
		v, err := t.loadVault(vid)
		if err != nil || v == nil || v.Record.SchemeId != id || !v.Qualified {
			continue
		}
		end := t.end(v)
		for _, tr := range v.Tranches {
			start := max(since, tr.Start)
			if end <= start || v.Record.LockUntilBlock < tr.Start || v.Record.LockUntilBlock-tr.Start < MinLockBlocks {
				continue
			}
			events = append(events, exposureEvent{start, new(big.Int).Set(tr.Amount), 1}, exposureEvent{end, new(big.Int).Neg(tr.Amount), -1})
		}
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Height < events[j].Height })
	amount, integral := zero(), zero()
	var blocks, last uint64
	count := 0
	for _, ev := range events {
		span := ev.Height - last
		if count > 0 {
			blocks, err = addHeight(blocks, span)
			if err != nil {
				return 0, nil, err
			}
			c := new(big.Int).Set(amount)
			if c.Cmp(ExposureCapRau) > 0 {
				c.Set(ExposureCapRau)
			}
			integral.Add(integral, new(big.Int).Mul(c, new(big.Int).SetUint64(span)))
		}
		amount.Add(amount, ev.Delta)
		count += ev.Count
		last = ev.Height
	}
	return blocks, integral, nil
}

func TestRound2HardeningFixes(t *testing.T) {
	t.Run("1_sandbox_admission_floor_before_hashing_and_caching", func(t *testing.T) {
		largeCode := bytes.Repeat([]byte{0x6f, 0x00, 0x00, 0x00}, rv64im.MaxModuleBytes/4)
		frame := bytes.Repeat([]byte{0x11}, 512)
		in1, err := PackSandboxCall("execute", largeCode, frame, uint64(1))
		require.NoError(t, err)

		budget := NewSandboxBudget(rv64im.MaxSandboxGasPerBlockBunkerNet)
		cache := &SandboxCache{}
		sb := &SandboxPrecompile{MaxVerifyGas: 25_000_000, Cache: cache, Budget: budget}

		minSetup := rv64im.SetupGas(len(largeCode), len(frame))
		reqGas := sb.RequiredGas(in1)
		require.GreaterOrEqual(t, reqGas, minSetup)
		_, runErr := sb.Run(in1)
		require.ErrorIs(t, runErr, ErrInvalidInput)
		require.Zero(t, budget.Used())
		require.False(t, cache.entries[0].set, "1-gas module must not enter SandboxCache")

		// Oversized input with EVM GasLimit below admission floor rejects BEFORE decoding/caching.
		validCeilingIn, err := PackSandboxCall("execute", largeCode, frame, uint64(5_000_000))
		require.NoError(t, err)
		sbLowLimit := &SandboxPrecompile{
			MaxVerifyGas: 25_000_000,
			Cache:        cache,
			Budget:       budget,
			HasGasLimit:  true,
			GasLimit:     2_500,
		}
		reqLow := sbLowLimit.RequiredGas(validCeilingIn)
		require.Greater(t, reqLow, uint64(2_500))
		_, runErr = sbLowLimit.Run(validCeilingIn)
		require.ErrorIs(t, runErr, rv64im.ErrOutOfGas)
		require.Zero(t, budget.Used())
		require.False(t, cache.entries[0].set)
	})

	t.Run("2_checkpointed_exposure_prunes_settled_and_meters_queries", func(t *testing.T) {
		m := newMemory()
		id := register(t, m, "canary_hash", Hash)
		var allVIDs []uint64

		// Create and withdraw 140 sequential/overlapping qualified vaults (> MaxActiveQualifiedVaultsPerScheme=128)
		// to verify settled vaults prune cleanly into checkpoint and active count stays bounded.
		for i := 0; i < 140; i++ {
			lock := m.Height + MinLockBlocks + 100
			vid := hashVault(t, m, id, HashCollision, rau(1_000_000), lock)
			allVIDs = append(allVIDs, vid)
			if i%3 == 0 {
				m.advance(500)
				mustCall(t, m, AddrBountyVault, creator, rau(1_000_000), "topUpBounty", vid)
			}
			m.Height = lock + 1
			m.Finalized = m.Height
			mustCall(t, m, AddrBountyVault, creator, nil, "withdrawExpiredVault", vid)
			// Batch advance past lock to retire the withdrawn vault immediately.
			m.advance(2)
			mustCall(t, m, AddrBountyVault, creator, nil, "advanceExposure", id, uint64(16))
		}
		require.Zero(t, activeQualifiedVaultCount(m, id), "all retired vaults must prune from activeQV")

		// Add 2 overlapping active vaults and top up one, plus promote Tier0 -> Tier1 and verify TierSince tracking.
		lockA := m.Height + GraduationMinBlocks + 2*OptimisticPromotionWindow + 1000
		vidA := hashVault(t, m, id, HashCollision, rau(2_000_000), lockA)
		allVIDs = append(allVIDs, vidA)
		m.advance(200_000)
		lockB := m.Height + GraduationMinBlocks + 2*OptimisticPromotionWindow + 2000
		vidB := hashVault(t, m, id, HashCollision, rau(2_000_000), lockB)
		allVIDs = append(allVIDs, vidB)
		m.advance(100_000)
		mustCall(t, m, AddrBountyVault, creator, rau(500_000), "topUpBounty", vidA)
		m.advance(GraduationMinBlocks)

		trCheck, err := newTransition(m, CallContext{To: AddrBountyVault, ReadOnly: true})
		require.NoError(t, err)
		gotB0, gotI0, err := trCheck.exposure(id, 0)
		require.NoError(t, err)
		wantB0, wantI0, err := bruteForceExposure(m, allVIDs, id, 0)
		require.NoError(t, err)
		require.Equal(t, wantB0, gotB0)
		assertMoney(t, wantI0, gotI0)

		// Promote Tier0 -> Tier1 and check exposure(id, TierUpdatedBlock) after advancing further.
		mustCall(t, m, AddrCipherRegistry, creator, PromotionBond, "proposePromotion", id, uint8(Tier1Combiner), [32]byte{2})
		m.advance(OptimisticPromotionWindow)
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "finalizePromotion", id)
		sRec, err := GetScheme(m, id)
		require.NoError(t, err)
		m.advance(500_000)

		trTier, err := newTransition(m, CallContext{To: AddrBountyVault, ReadOnly: true})
		require.NoError(t, err)
		gotTierB, _, err := trTier.exposure(id, sRec.TierUpdatedBlock)
		require.NoError(t, err)
		wantTierB, _, err := bruteForceExposure(m, allVIDs, id, sRec.TierUpdatedBlock)
		require.NoError(t, err)
		require.Equal(t, wantTierB, gotTierB)

		// Metered view and mutation gas scale with active vaults BEFORE loading records.
		survCall, err := PackVaultCall("schemeSurvivedBountyBlocks", id)
		require.NoError(t, err)
		lowGasVault := &BountyVaultRegistry{Backend: m, Context: CallContext{To: AddrBountyVault, ReadOnly: true, HasGasLimit: true, GasLimit: 5_576}}
		require.Greater(t, lowGasVault.RequiredGas(survCall), uint64(5_576))

		// Create 8 more active qualified vaults (10 active total) and verify mutating scan paths
		// (topUpBounty, withdrawExpiredVault, submitAttackTicket, revealBreak) meter >= 10 * exposureVaultReadGas.
		for j := 0; j < 8; j++ {
			l := m.Height + GraduationMinBlocks + 2*OptimisticPromotionWindow + 5000 + uint64(j)
			conf := ChallengeConfigHash(id, creator, l, HashCollision, nil, []byte{byte(j + 1)})
			b := mustCall(t, m, AddrBountyVault, creator, nil, "reserveChallenge", conf)
			anc := new(big.Int).SetBytes(b).Uint64()
			m.advance(25)
			mustCall(t, m, AddrBountyVault, creator, rau(10_000), "createHashVault", id, uint8(HashCollision), l, anc, []byte{byte(j + 1)}, artifactURI)
		}
		for _, mc := range []struct {
			name string
			args []any
		}{
			{"topUpBounty", []any{vidA}},
			{"withdrawExpiredVault", []any{vidA}},
			{"submitAttackTicket", []any{vidA, []byte("bad")}},
			{"revealBreak", []any{vidA, uint64(1), [32]byte{}, []byte("bad")}},
		} {
			cbScan := &countingBackend{StateBackend: m}
			in, mErr := PackVaultCall(mc.name, mc.args...)
			require.NoError(t, mErr)
			vLow := &BountyVaultRegistry{Backend: cbScan, Context: CallContext{To: AddrBountyVault, Caller: creator, Value: MinAttackTicketFee, HasGasLimit: true, GasLimit: 35_000}}
			require.Greater(t, vLow.RequiredGas(in), uint64(35_000), mc.name)
			require.LessOrEqual(t, cbScan.reads, uint64(2), "%s must reject underfunded gas before reading vaults", mc.name)
		}
	})

	t.Run("3_consolidated_keyed_credits_and_paginated_claims", func(t *testing.T) {
		m := newMemory()
		owner := common.HexToAddress("0xfeed01")
		m.Balances[AddrBountyVault] = rau(10_000)

		tr, err := newTransition(m, CallContext{Caller: owner, To: AddrBountyVault})
		require.NoError(t, err)
		tr.markTotalsDirty()
		tr.totals.D = rau(1_699)
		// 500 awards at the SAME future unlockBlock must consolidate into 1 index entry!
		sameUnlock := m.Height + 5000
		for i := 0; i < 500; i++ {
			require.NoError(t, tr.award(owner, rau(1), sameUnlock))
		}
		// Add 1,099 more distinct unlock heights: [1..1024] locked at +10000, [1025..1099] unlock soon at +50.
		for i := uint64(0); i < 1024; i++ {
			require.NoError(t, tr.award(owner, rau(1), m.Height+10000+i))
		}
		for i := uint64(0); i < 175; i++ {
			require.NoError(t, tr.award(owner, rau(1), m.Height+50+i))
		}
		require.NoError(t, tr.commit())
		// Total distinct future heights = 1 + 1024 + 175 = 1200 (NOT 1700!).
		require.Equal(t, uint64(1200), DecodeUint64(m.GetState(AddrBountyVault, keyCreditUnlockCount(owner))))

		// O(1) subsequent award at existing unlock reads only 1-2 slots regardless of 1200 stored entries.
		cb := &countingBackend{StateBackend: m}
		trOne, err := newTransition(cb, CallContext{Caller: owner, To: AddrBountyVault})
		require.NoError(t, err)
		trOne.markTotalsDirty()
		trOne.totals.D.Add(trOne.totals.D, rau(10))
		require.NoError(t, trOne.award(owner, rau(10), sameUnlock))
		require.NoError(t, trOne.commit())
		require.Less(t, cb.reads, uint64(15))

		// pendingCredit RequiredGas scales linearly with 1200 entries and fails OOG at 5,576 gas BEFORE scanning.
		cbPending := &countingBackend{StateBackend: m}
		pendIn, err := PackVaultCall("pendingCredit", owner)
		require.NoError(t, err)
		pendLow := &BountyVaultRegistry{Backend: cbPending, Context: CallContext{To: AddrBountyVault, ReadOnly: true, HasGasLimit: true, GasLimit: 5_576}}
		require.Greater(t, pendLow.RequiredGas(pendIn), uint64(2_400_000))
		require.LessOrEqual(t, cbPending.reads, uint64(2), "undersized pendingCredit must not scan entries")

		// Mature [1025..1199] while [0..1024] remain locked.
		m.advance(500)

		// Wrapped start index (start >= cnt) must fail cleanly without wrapping around to scan entries.
		wrapIn, err := PackVaultCall("claimCreditRange", uint64(1200), uint64(100))
		require.NoError(t, err)
		_, wrapErr := call(m, AddrBountyVault, owner, nil, "claimCreditRange", uint64(1200), uint64(100))
		require.ErrorIs(t, wrapErr, ErrInvalidInput)
		_ = wrapIn

		// Ordinary cursor-based claimCredit() persists cursor past a locked 1,024-entry page so page 2 claims cleanly!
		mustCall(t, m, AddrBountyVault, owner, nil, "claimCredit")
		assertMoney(t, zero(), m.GetBalance(owner))
		require.Equal(t, uint64(1024), DecodeUint64(m.GetState(AddrBountyVault, keyCreditCursor(owner))))
		mustCall(t, m, AddrBountyVault, owner, nil, "claimCredit")
		assertMoney(t, rau(175), m.GetBalance(owner))

		// Advance past all remaining lock heights (>11123) and test bounded explicit claimCreditRange(1, 500).
		m.advance(12000)
		rngOut := mustCall(t, m, AddrBountyVault, owner, nil, "claimCreditRange", uint64(1), uint64(500))
		assertMoney(t, rau(500), new(big.Int).SetBytes(rngOut))
		assertMoney(t, rau(675), m.GetBalance(owner))
	})

	t.Run("4_invocation_transcript_replay_budget_clamped_and_slhdsa", func(t *testing.T) {
		m := newMemory()
		d := sha256.Sum256([]byte("transcript-msg"))
		sk, pk := wotsKeygen(d)
		sig := wotsSign(sk, d)
		id := register(t, m, "wots_sha256", Signature)
		pqIn, err := PackPQInput(id, pk[:], d[:], sig)
		require.NoError(t, err)

		// Budget-clamped execution: budget remaining = singleGas+50,000 < naturalCap 5,000,000.
		singleGas := (&PQVerifier{Backend: m, IsBunkerNet: true}).RequiredGas(pqIn)
		budgetLimit := singleGas + 50_000
		require.Less(t, budgetLimit, uint64(5_000_000))
		cache := &SandboxCache{}
		budget := NewSandboxBudget(budgetLimit)
		p := &PQVerifier{Backend: m, IsBunkerNet: true, Cache: cache, Budget: budget, HasGasLimit: true, GasLimit: 4_500_000}
		reqGas := p.RequiredGas(pqIn)
		require.Equal(t, singleGas, reqGas)
		require.Less(t, reqGas, budgetLimit)
		usedAfterReq := budget.Used()
		require.Equal(t, reqGas, usedAfterReq)

		// Corrupt cache under naturalCap=5,000,000; true transcript replay ignores cache and never re-executes!
		code, err := loadModuleCode(m, id)
		require.NoError(t, err)
		frame, err := rv64im.EncodeInputFrame(rv64im.SelectorVerify, pk[:], d[:], sig)
		require.NoError(t, err)
		*cache = SandboxCache{}
		cache.entries[0] = sandboxEntry{
			key:      SlotKey(code, frame, u64(5_000_000)),
			result:   rv64im.Result{Success: true, Valid: false, GasUsed: 4_999_999},
			codeLen:  len(code),
			frameLen: len(frame),
			set:      true,
		}
		out, err := p.Run(pqIn)
		require.NoError(t, err)
		require.Equal(t, byte(1), out[31])
		require.Equal(t, usedAfterReq, budget.Used())
		require.Equal(t, uint64(1), p.localGuard.replayHits.Load())

		// Native SLH-DSA transcript replay avoids second SLH-DSA verify and debits budget once.
		slhPK, slhSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, bytes.NewReader(bytes.Repeat([]byte{0x41}, 128)))
		require.NoError(t, err)
		slhSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhSK, []byte("native-transcript"), nil)
		require.NoError(t, err)
		nativeIn, err := PackPQInput(SchemeSLHDSA192s, slhPK, []byte("native-transcript"), slhSig)
		require.NoError(t, err)

		slhBudget := NewSandboxBudget(500_000)
		pSLH := &PQVerifier{Backend: m, IsBunkerNet: true, Budget: slhBudget, HasGasLimit: true, GasLimit: 1_000_000}
		require.Equal(t, NativeGasSLHDSA192s, pSLH.RequiredGas(nativeIn))
		require.Equal(t, NativeGasSLHDSA192s, slhBudget.Used())
		out, err = pSLH.Run(nativeIn)
		require.NoError(t, err)
		require.Equal(t, byte(1), out[31])
		require.Equal(t, NativeGasSLHDSA192s, slhBudget.Used())
		require.Equal(t, uint64(1), pSLH.localGuard.replayHits.Load())
	})

	t.Run("6_and_7_ecdsa_zero_placeholder_quorum_and_governed_enactment", func(t *testing.T) {
		m := newMemory()
		keys := make([]*ecdsa.PrivateKey, 24)
		for i := range keys {
			k, err := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 10)}, 32))
			require.NoError(t, err)
			keys[i] = k
			// Unguarded ECDSA slots store 65 zero bytes in AuthPubKey, just like production snapshots.
			m.Delegates[i] = DelegateKeyInfo{
				OperatorAddr: crypto.PubkeyToAddress(k.PublicKey),
				AuthAlgID:    0,
				AuthPubKey:   make([]byte, 65),
			}
		}
		m.Epoch = 3
		m.Set = DelegateSetHash(m.Epoch, m.Delegates)
		m.SnapshotOK = true

		code := module(t, "toy_lattice")
		rec := SchemeRecord{
			SchemeId:         0x120,
			Kind:             Signature,
			Tier:             Tier2Anchor,
			CodeHash:         crypto.Keccak256Hash(code),
			PubKeyMinBytes:   48,
			PubKeyMaxBytes:   48,
			SigMaxBytes:      96,
			MaxVerifyGas:     5_000_000,
			TierUpdatedBlock: m.Height + 5,
			MetadataURI:      "sha256:gov-quorum",
		}
		deadline := m.Height + 10
		d := GovernedEnactDigest(m.Chain, rec, rec.TierUpdatedBlock, m.Epoch, m.Set, deadline)
		sigs := quorum(t, keys, d)

		// Wrong signer (operator mismatch) fails quorum even when 65B zero placeholder is present.
		badSigs := append([][]byte(nil), sigs...)
		badSig, err := crypto.Sign(crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), d[:]), keys[20])
		require.NoError(t, err)
		badSig[64] += 27
		badSigs[0] = append([]byte{0}, badSig...)
		_, err = call(m, AddrCipherRegistry, attacker, nil, "enactGovernedSchemeByQuorum",
			rec.SchemeId, uint8(rec.Kind), uint8(rec.Tier), code, rec.PubKeyMinBytes, rec.PubKeyMaxBytes, rec.SigMaxBytes,
			rec.MaxVerifyGas, rec.TierUpdatedBlock, rec.MetadataURI, m.Epoch, m.Set, deadline, badSigs)
		require.ErrorIs(t, err, ErrUnauthorized)

		// Valid 17/24 ECDSA zero-placeholder quorum enacts 0x120 cleanly.
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "enactGovernedSchemeByQuorum",
			rec.SchemeId, uint8(rec.Kind), uint8(rec.Tier), code, rec.PubKeyMinBytes, rec.PubKeyMaxBytes, rec.SigMaxBytes,
			rec.MaxVerifyGas, rec.TierUpdatedBlock, rec.MetadataURI, m.Epoch, m.Set, deadline, sigs)
		got, err := GetScheme(m, 0x120)
		require.NoError(t, err)
		require.Equal(t, Tier0Shadow, got.Tier)
		m.advance(5)
		got, err = GetScheme(m, 0x120)
		require.NoError(t, err)
		require.Equal(t, Tier2Anchor, got.Tier)

		// Replay fails cleanly.
		_, err = call(m, AddrCipherRegistry, attacker, nil, "enactGovernedSchemeByQuorum",
			rec.SchemeId, uint8(rec.Kind), uint8(rec.Tier), code, rec.PubKeyMinBytes, rec.PubKeyMaxBytes, rec.SigMaxBytes,
			rec.MaxVerifyGas, rec.TierUpdatedBlock, rec.MetadataURI, m.Epoch, m.Set, deadline, sigs)
		require.ErrorIs(t, err, ErrUnauthorized)

		// ECDSA zero-placeholder quorum also authenticates quarantineScheme cleanly.
		qd := QuarantineDigest(m.Chain, got, m.Epoch, m.Set, 0, m.Height+10, [32]byte{9})
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "quarantineScheme",
			got.SchemeId, m.Epoch, m.Set, uint64(0), m.Height+10, [32]byte{9}, quorum(t, keys, qd))
		gotAfter, err := GetScheme(m, 0x120)
		require.NoError(t, err)
		require.Equal(t, Tier3Quarantined, gotAfter.Tier)
	})
}

func abiWordU64(n uint64) []byte {
	w := make([]byte, 32)
	binary.BigEndian.PutUint64(w[24:], n)
	return w
}

func buildAliasedBytesSliceTail(count int, blob []byte) []byte {
	padded := ((len(blob) + 31) / 32) * 32
	tail := make([]byte, 0, 32+count*32+32+padded)
	tail = append(tail, abiWordU64(uint64(count))...)
	aliasOff := abiWordU64(uint64(count) * 32)
	for i := 0; i < count; i++ {
		tail = append(tail, aliasOff...)
	}
	tail = append(tail, abiWordU64(uint64(len(blob)))...)
	tail = append(tail, blob...)
	tail = append(tail, make([]byte, padded-len(blob))...)
	return tail
}

func TestCanonicalABIRejectsAliasedExpansionBombs(t *testing.T) {
	blob := bytes.Repeat([]byte{0xab}, 64<<10)

	// 1. Aliased quarantineScheme bombs (2,000 aliased 64 KiB offsets AND 24 aliased offsets).
	buildQuarantineBomb := func(count int) []byte {
		payload := make([]byte, 0, 4+7*32+32+count*32+32+len(blob))
		payload = append(payload, RegistryABI.Methods["quarantineScheme"].ID...)
		payload = append(payload, abiWordU64(0x120)...) // a0: schemeId
		payload = append(payload, abiWordU64(1)...)     // a1: epoch
		payload = append(payload, make([]byte, 32)...)  // a2: setHash
		payload = append(payload, abiWordU64(0)...)     // a3: nonce
		payload = append(payload, abiWordU64(100)...)   // a4: deadline
		payload = append(payload, make([]byte, 32)...)  // a5: reportHash
		payload = append(payload, abiWordU64(7*32)...)  // a6: bytes[] offset
		payload = append(payload, buildAliasedBytesSliceTail(count, blob)...)
		return payload
	}

	// 2. Aliased enactGovernedSchemeByQuorum bombs (14 args; dynamic a3=code, a9=uri, a13=bytes[]).
	buildEnactBomb := func(count int, code []byte) []byte {
		paddedCode := ((len(code) + 31) / 32) * 32
		uri := []byte("sha256:bomb")
		paddedURI := 32
		headSize := 14 * 32
		codeOff := headSize
		uriOff := codeOff + 32 + paddedCode
		sigsOff := uriOff + 32 + paddedURI

		payload := make([]byte, 0, 4+sigsOff+32+count*32+32+len(blob))
		payload = append(payload, RegistryABI.Methods["enactGovernedSchemeByQuorum"].ID...)
		payload = append(payload, abiWordU64(0x120)...)             // a0: schemeId
		payload = append(payload, abiWordU64(uint64(Signature))...) // a1: kind
		payload = append(payload, abiWordU64(uint64(Tier2Anchor))...)
		payload = append(payload, abiWordU64(uint64(codeOff))...)
		payload = append(payload, abiWordU64(48)...)
		payload = append(payload, abiWordU64(48)...)
		payload = append(payload, abiWordU64(96)...)
		payload = append(payload, abiWordU64(5_000_000)...)
		payload = append(payload, abiWordU64(10)...)
		payload = append(payload, abiWordU64(uint64(uriOff))...)
		payload = append(payload, abiWordU64(1)...)
		payload = append(payload, make([]byte, 32)...)
		payload = append(payload, abiWordU64(100)...)
		payload = append(payload, abiWordU64(uint64(sigsOff))...)

		payload = append(payload, abiWordU64(uint64(len(code)))...)
		payload = append(payload, code...)
		payload = append(payload, make([]byte, paddedCode-len(code))...)

		payload = append(payload, abiWordU64(uint64(len(uri)))...)
		payload = append(payload, uri...)
		payload = append(payload, make([]byte, paddedURI-len(uri))...)

		payload = append(payload, buildAliasedBytesSliceTail(count, blob)...)
		return payload
	}

	m := newMemory()
	code := module(t, "toy_lattice")
	bombs := []struct {
		name  string
		input []byte
	}{
		{"quarantine_2000_aliases", buildQuarantineBomb(2000)},
		{"quarantine_24_aliases", buildQuarantineBomb(ActiveDelegateCount)},
		{"enactQuorum_2000_aliases", buildEnactBomb(2000, code)},
		{"enactQuorum_24_aliases", buildEnactBomb(ActiveDelegateCount, code)},
	}

	for _, tc := range bombs {
		t.Run(tc.name, func(t *testing.T) {
			minGas := basePrecompileGas(true, len(tc.input))

			// Zero forwarded gas: rejects BEFORE decoding and returns > 0.
			regZero := &CipherRegistry{
				Backend:     m,
				Context:     CallContext{To: AddrCipherRegistry, Caller: attacker, HasGasLimit: true, GasLimit: 0},
				IsBunkerNet: true,
			}
			require.Equal(t, minGas, regZero.RequiredGas(tc.input))
			_, err := regZero.Run(tc.input)
			require.ErrorIs(t, err, rv64im.ErrOutOfGas)

			// High forwarded gas (50M): validator rejects in decodeCall BEFORE Unpack/Pack.
			regHigh := &CipherRegistry{
				Backend:     m,
				Context:     CallContext{To: AddrCipherRegistry, Caller: attacker, HasGasLimit: true, GasLimit: 50_000_000},
				IsBunkerNet: true,
			}
			require.Equal(t, minGas, regHigh.RequiredGas(tc.input))
			_, err = regHigh.Run(tc.input)
			require.ErrorIs(t, err, ErrInvalidInput)

			// Zero heap allocations during validation, decoding rejection, and RequiredGas/Run.
			method, err := RegistryABI.MethodById(tc.input[:4])
			require.NoError(t, err)
			require.Zero(t, testing.AllocsPerRun(50, func() {
				if vErr := ValidateCanonicalABI(method.Inputs, tc.input[4:]); vErr == nil {
					t.Fatal("expected canonical validation failure")
				}
			}))
			require.Zero(t, testing.AllocsPerRun(20, func() {
				if _, _, dErr := decodeCall(&RegistryABI, tc.input); dErr == nil {
					t.Fatal("expected decodeCall failure")
				}
			}))
			require.Zero(t, testing.AllocsPerRun(20, func() {
				_ = regZero.RequiredGas(tc.input)
				_, _ = regZero.Run(tc.input)
				_ = regHigh.RequiredGas(tc.input)
				_, _ = regHigh.Run(tc.input)
			}))
		})
	}

	// 3. Nested unpack(vetoArgs, ...) also rejects aliased inner bytes[] with 0 allocations.
	vetoInner := make([]byte, 0, 6*32+32+2000*32+32+len(blob))
	vetoInner = append(vetoInner, abiWordU64(1)...)
	vetoInner = append(vetoInner, abiWordU64(1)...)
	vetoInner = append(vetoInner, make([]byte, 32)...)
	vetoInner = append(vetoInner, abiWordU64(100)...)
	vetoInner = append(vetoInner, make([]byte, 32)...)
	vetoInner = append(vetoInner, abiWordU64(6*32)...)
	vetoInner = append(vetoInner, buildAliasedBytesSliceTail(2000, blob)...)
	vetoOuter, err := PackRegistryCall("vetoPromotion", uint16(0x120), vetoInner)
	require.NoError(t, err)
	require.Zero(t, testing.AllocsPerRun(20, func() {
		if _, uErr := unpack(vetoArgs, vetoInner); uErr == nil {
			t.Fatal("expected nested unpack failure")
		}
	}))
	regVeto := &CipherRegistry{
		Backend:     m,
		Context:     CallContext{To: AddrCipherRegistry, Caller: attacker, HasGasLimit: true, GasLimit: 50_000_000},
		IsBunkerNet: true,
	}
	require.GreaterOrEqual(t, regVeto.RequiredGas(vetoOuter), basePrecompileGas(false, len(vetoOuter)))
	_, err = regVeto.Run(vetoOuter)
	require.ErrorIs(t, err, ErrInvalidInput)

	// 4. SandboxABI execute with aliased code/frame pointers rejects with 0 allocations.
	sbBomb := make([]byte, 0, 4+3*32+32+len(blob))
	sbBomb = append(sbBomb, SandboxABI.Methods["execute"].ID...)
	sbBomb = append(sbBomb, abiWordU64(3*32)...)
	sbBomb = append(sbBomb, abiWordU64(3*32)...)
	sbBomb = append(sbBomb, abiWordU64(1_000_000)...)
	sbBomb = append(sbBomb, abiWordU64(uint64(len(blob)))...)
	sbBomb = append(sbBomb, blob...)
	sbMinGas := basePrecompileGas(true, len(sbBomb))
	sbAdmGas := sandboxAdmissionGas(len(sbBomb))
	sbZero := &SandboxPrecompile{MaxVerifyGas: 25_000_000, HasGasLimit: true, GasLimit: 0}
	sbHigh := &SandboxPrecompile{MaxVerifyGas: 25_000_000, HasGasLimit: true, GasLimit: 50_000_000}
	require.Equal(t, sbAdmGas, sbZero.RequiredGas(sbBomb))
	_, err = sbZero.Run(sbBomb)
	require.ErrorIs(t, err, rv64im.ErrOutOfGas)
	require.Equal(t, sbMinGas, sbHigh.RequiredGas(sbBomb))
	_, err = sbHigh.Run(sbBomb)
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Zero(t, testing.AllocsPerRun(20, func() {
		_ = sbZero.RequiredGas(sbBomb)
		_, _ = sbZero.Run(sbBomb)
		_ = sbHigh.RequiredGas(sbBomb)
		_, _ = sbHigh.Run(sbBomb)
	}))

	// 4b. BountyVaultRegistry also rejects aliased dynamic args with 0 allocations.
	// createSignatureVault(uint16,uint64,bytes,bytes32,string,uint64,bytes,bytes): head = 8*32.
	paddedBlob := ((len(blob) + 31) / 32) * 32
	vaultBomb := make([]byte, 0, 4+8*32+32+paddedBlob)
	vaultBomb = append(vaultBomb, VaultABI.Methods["createSignatureVault"].ID...)
	vaultBomb = append(vaultBomb, abiWordU64(uint64(SchemeSLHDSA192s))...)
	vaultBomb = append(vaultBomb, abiWordU64(100)...)
	vaultBomb = append(vaultBomb, abiWordU64(8*32)...) // a2 bytes -> shared tail
	vaultBomb = append(vaultBomb, make([]byte, 32)...)
	vaultBomb = append(vaultBomb, abiWordU64(8*32)...) // a4 string -> same offset (aliased)
	vaultBomb = append(vaultBomb, abiWordU64(10)...)
	vaultBomb = append(vaultBomb, abiWordU64(8*32)...) // a6 bytes -> same offset (aliased)
	vaultBomb = append(vaultBomb, abiWordU64(8*32)...) // a7 bytes -> same offset (aliased)
	vaultBomb = append(vaultBomb, abiWordU64(uint64(len(blob)))...)
	vaultBomb = append(vaultBomb, blob...)
	vaultMinGas := basePrecompileGas(true, len(vaultBomb))
	vZero := &BountyVaultRegistry{Backend: m, Context: CallContext{To: AddrBountyVault, Caller: attacker, HasGasLimit: true, GasLimit: 0}, IsBunkerNet: true}
	vHigh := &BountyVaultRegistry{Backend: m, Context: CallContext{To: AddrBountyVault, Caller: attacker, HasGasLimit: true, GasLimit: 50_000_000}, IsBunkerNet: true}
	require.Equal(t, vaultMinGas, vZero.RequiredGas(vaultBomb))
	_, err = vZero.Run(vaultBomb)
	require.ErrorIs(t, err, rv64im.ErrOutOfGas)
	require.Equal(t, vaultMinGas, vHigh.RequiredGas(vaultBomb))
	_, err = vHigh.Run(vaultBomb)
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Zero(t, testing.AllocsPerRun(20, func() {
		_ = vZero.RequiredGas(vaultBomb)
		_, _ = vZero.Run(vaultBomb)
		_ = vHigh.RequiredGas(vaultBomb)
		_, _ = vHigh.Run(vaultBomb)
	}))

	// 5. Oversized (> maxABIPayloadBytes + 4) inputs reject BEFORE decodeCall across all 3 precompiles.
	oversize := make([]byte, maxABIPayloadBytes+4+32)
	copy(oversize[:4], RegistryABI.Methods["quarantineScheme"].ID)
	oversizeGas := basePrecompileGas(true, len(oversize))

	regOverZero := &CipherRegistry{Backend: m, Context: CallContext{To: AddrCipherRegistry, HasGasLimit: true, GasLimit: 0}}
	regOverHigh := &CipherRegistry{Backend: m, Context: CallContext{To: AddrCipherRegistry, HasGasLimit: true, GasLimit: 50_000_000}}
	require.Equal(t, oversizeGas, regOverZero.RequiredGas(oversize))
	_, err = regOverZero.Run(oversize)
	require.ErrorIs(t, err, rv64im.ErrOutOfGas)
	require.Equal(t, oversizeGas, regOverHigh.RequiredGas(oversize))
	_, err = regOverHigh.Run(oversize)
	require.ErrorIs(t, err, ErrInvalidInput)

	vaultOverZero := &BountyVaultRegistry{Backend: m, Context: CallContext{To: AddrBountyVault, HasGasLimit: true, GasLimit: 0}}
	vaultOverHigh := &BountyVaultRegistry{Backend: m, Context: CallContext{To: AddrBountyVault, HasGasLimit: true, GasLimit: 50_000_000}}
	require.Equal(t, oversizeGas, vaultOverZero.RequiredGas(oversize))
	_, err = vaultOverZero.Run(oversize)
	require.ErrorIs(t, err, rv64im.ErrOutOfGas)
	require.Equal(t, oversizeGas, vaultOverHigh.RequiredGas(oversize))
	_, err = vaultOverHigh.Run(oversize)
	require.ErrorIs(t, err, ErrInvalidInput)

	sbOverZero := &SandboxPrecompile{MaxVerifyGas: 25_000_000, HasGasLimit: true, GasLimit: 0}
	sbOverHigh := &SandboxPrecompile{MaxVerifyGas: 25_000_000, HasGasLimit: true, GasLimit: 50_000_000}
	require.Equal(t, oversizeGas, sbOverZero.RequiredGas(oversize))
	_, err = sbOverZero.Run(oversize)
	require.ErrorIs(t, err, rv64im.ErrOutOfGas)
	require.Equal(t, oversizeGas, sbOverHigh.RequiredGas(oversize))
	_, err = sbOverHigh.Run(oversize)
	require.ErrorIs(t, err, ErrInvalidInput)

	// 6. Non-canonical scalar high-bit padding, tail non-zero padding, and trailing bytes reject cleanly.
	validCall, err := PackRegistryCall("getScheme", uint16(SchemeSLHDSA192s))
	require.NoError(t, err)
	dirtyScalar := bytes.Clone(validCall)
	dirtyScalar[4] = 0x01 // non-zero high byte on uint16
	_, _, err = decodeCall(&RegistryABI, dirtyScalar)
	require.ErrorIs(t, err, ErrInvalidInput)

	validColl, err := PackCollisionProof([]byte{1}, []byte{2})
	require.NoError(t, err)
	dirtyTail := bytes.Clone(validColl)
	dirtyTail[len(dirtyTail)-1] = 0xff
	_, err = unpack(collisionArgs, dirtyTail)
	require.ErrorIs(t, err, ErrInvalidInput)

	trailingBytes := append(bytes.Clone(validColl), make([]byte, 32)...)
	_, err = unpack(collisionArgs, trailingBytes)
	require.ErrorIs(t, err, ErrInvalidInput)

	// 7. Maximum legitimate enactGovernedSchemeByQuorum (128 KiB code + 24 x 16,225 B SLH-DSA sigs) fits cleanly within maxABIPayloadBytes and validates with 0 allocs.
	maxCode := bytes.Repeat([]byte{0x13, 0x00, 0x00, 0x00}, rv64im.MaxModuleBytes/4)
	slhSigs := make([][]byte, ActiveDelegateCount)
	for i := range slhSigs {
		sig := make([]byte, 16225)
		sig[0] = byte(i)
		sig[1] = 0x5a
		slhSigs[i] = sig
	}
	maxValidGov, err := PackRegistryCall("enactGovernedSchemeByQuorum",
		uint16(0x130), uint8(Signature), uint8(Tier2Anchor), maxCode,
		uint32(48), uint32(48), uint32(16224), uint64(5_000_000), uint64(10),
		"sha256:max-slh-quorum", uint64(1), [32]byte{1}, uint64(100), slhSigs)
	require.NoError(t, err)
	require.LessOrEqual(t, len(maxValidGov)-4, maxABIPayloadBytes)
	enactMethod := RegistryABI.Methods["enactGovernedSchemeByQuorum"]
	require.Zero(t, testing.AllocsPerRun(10, func() {
		if vErr := ValidateCanonicalABI(enactMethod.Inputs, maxValidGov[4:]); vErr != nil {
			t.Fatal(vErr)
		}
	}))
	_, _, err = decodeCall(&RegistryABI, maxValidGov)
	require.NoError(t, err)

	// 8. Sandbox gas quote monotonicity: forwarding exact RequiredGas succeeds for large 128 KiB modules.
	validLargeIn, err := PackSandboxCall("execute", maxCode, make([]byte, 4096), uint64(5_000_000))
	require.NoError(t, err)
	sbEstimator := &SandboxPrecompile{MaxVerifyGas: 25_000_000, HasGasLimit: true, GasLimit: 25_000_000}
	quotedGas := sbEstimator.RequiredGas(validLargeIn)
	require.Less(t, quotedGas, basePrecompileGas(true, len(validLargeIn)))
	sbExact := &SandboxPrecompile{MaxVerifyGas: 25_000_000, HasGasLimit: true, GasLimit: quotedGas}
	require.Equal(t, quotedGas, sbExact.RequiredGas(validLargeIn))
	_, err = sbExact.Run(validLargeIn)
	require.NoError(t, err)
}

func TestPQVerifierMalformedZeroAllocAndProportionalGas(t *testing.T) {
	m := newMemory()
	malformedBounded := make([]byte, 128<<10) // zero-filled malformed buffer within maxPQVerifierInputBytes
	oversizedZero := make([]byte, 1<<20)      // 1 MiB zero-filled oversized buffer (> maxPQVerifierInputBytes)

	validFramedUnknown, err := PackPQInput(0x9999, make([]byte, 48), make([]byte, 65535), make([]byte, 65535))
	require.NoError(t, err)
	require.LessOrEqual(t, len(validFramedUnknown), maxPQVerifierInputBytes)

	cases := []struct {
		name      string
		input     []byte
		wantFloor uint64
	}{
		{"malformed_128KiB_zero", malformedBounded, pqAdmissionGas(len(malformedBounded))},
		{"oversized_1MiB_zero", oversizedZero, basePrecompileGas(true, len(oversizedZero))},
		{"max_plus_one", make([]byte, maxPQVerifierInputBytes+1), basePrecompileGas(true, maxPQVerifierInputBytes+1)},
		{"bad_tail_length", func() []byte { b := bytes.Clone(validFramedUnknown); return append(b, 0) }(), pqAdmissionGas(len(validFramedUnknown) + 1)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			budget := NewSandboxBudget(100_000_000)
			pqZero := &PQVerifier{Backend: m, IsBunkerNet: true, Budget: budget, HasGasLimit: true, GasLimit: 0}
			pqLow := &PQVerifier{Backend: m, IsBunkerNet: true, Budget: budget, HasGasLimit: true, GasLimit: 10_000}
			pqHigh := &PQVerifier{Backend: m, IsBunkerNet: true, Budget: budget, HasGasLimit: true, GasLimit: 50_000_000}

			// Proportional gas floor is charged (much greater than flat 2,500 GasBase), without budget debit or hashing.
			require.Greater(t, tc.wantFloor, uint64(rv64im.GasBase))
			require.Equal(t, tc.wantFloor, pqZero.RequiredGas(tc.input))
			require.Equal(t, tc.wantFloor, pqLow.RequiredGas(tc.input))
			require.Equal(t, tc.wantFloor, pqHigh.RequiredGas(tc.input))

			_, err := pqZero.Run(tc.input)
			require.ErrorIs(t, err, rv64im.ErrOutOfGas)
			_, err = pqLow.Run(tc.input)
			require.ErrorIs(t, err, rv64im.ErrOutOfGas)
			_, err = pqHigh.Run(tc.input)
			require.ErrorIs(t, err, ErrInvalidInput)

			require.Zero(t, budget.Used())
			require.Equal(t, common.Hash{}, pqZero.localGuard.inputHash)
			require.Equal(t, common.Hash{}, pqLow.localGuard.inputHash)
			require.Equal(t, common.Hash{}, pqHigh.localGuard.inputHash)

			// Zero heap allocations across parsePQ, RequiredGas, and Run on malformed/oversized inputs.
			require.Zero(t, testing.AllocsPerRun(50, func() {
				_, _, _, _, _ = parsePQ(tc.input)
			}))
			require.Zero(t, testing.AllocsPerRun(20, func() {
				_ = pqZero.RequiredGas(tc.input)
				_, _ = pqZero.Run(tc.input)
				_ = pqLow.RequiredGas(tc.input)
				_, _ = pqLow.Run(tc.input)
				_ = pqHigh.RequiredGas(tc.input)
				_, _ = pqHigh.Run(tc.input)
			}))
		})
	}

	// Valid-framed unknown scheme still meters linearly above GasBase covering input hashing.
	pqUnknown := &PQVerifier{Backend: m, IsBunkerNet: true, HasGasLimit: true, GasLimit: 50_000_000}
	wantUnknownFloor := pqAdmissionGas(len(validFramedUnknown))
	require.Greater(t, wantUnknownFloor, uint64(50_000))
	require.Equal(t, wantUnknownFloor, pqUnknown.RequiredGas(validFramedUnknown))
	_, err = pqUnknown.Run(validFramedUnknown)
	require.ErrorIs(t, err, ErrInvalidInput)

	// Overflow guards on basePrecompileGas and pqAdmissionGas.
	maxInt := int(^uint(0) >> 1)
	require.Equal(t, ^uint64(0), basePrecompileGas(true, -1))
	require.Equal(t, ^uint64(0), basePrecompileGas(true, maxInt))
	require.Equal(t, ^uint64(0), pqAdmissionGas(-1))
}

func TestValidateCanonicalABISliceOfDynamicTuples(t *testing.T) {
	callsTy, err := abi.NewType("tuple[]", "", []abi.ArgumentMarshaling{
		{Name: "to", Type: "address"},
		{Name: "value", Type: "uint256"},
		{Name: "data", Type: "bytes"},
	})
	require.NoError(t, err)
	u64Ty, err := abi.NewType("uint64", "", nil)
	require.NoError(t, err)
	bytesTy, err := abi.NewType("bytes", "", nil)
	require.NoError(t, err)
	batchArgs := abi.Arguments{
		{Name: "calls", Type: callsTy},
		{Name: "deadline", Type: u64Ty},
		{Name: "sig", Type: bytesTy},
	}

	type testCall struct {
		To    common.Address `abi:"to"`
		Value *big.Int       `abi:"value"`
		Data  []byte         `abi:"data"`
	}

	// Valid batch of Call tuples passes with 0 heap allocations.
	validBatch, err := batchArgs.Pack([]testCall{
		{To: common.HexToAddress("0x1111111111111111111111111111111111111111"), Value: big.NewInt(0), Data: []byte{0x01, 0x02}},
		{To: common.HexToAddress("0x2222222222222222222222222222222222222222"), Value: big.NewInt(42), Data: bytes.Repeat([]byte{0xcd}, 64)},
	}, uint64(1700002000), bytes.Repeat([]byte{0x55}, 96))
	require.NoError(t, err)
	require.Zero(t, testing.AllocsPerRun(20, func() {
		if vErr := ValidateCanonicalABI(batchArgs, validBatch); vErr != nil {
			t.Fatal(vErr)
		}
	}))

	// Valid 30-call canonical Call[] batch (>24 calls) also passes with 0 heap allocations.
	largeValidCalls := make([]testCall, 30)
	for i := range largeValidCalls {
		largeValidCalls[i] = testCall{
			To:    common.BigToAddress(big.NewInt(int64(i + 1))),
			Value: big.NewInt(int64(i)),
			Data:  []byte{byte(i)},
		}
	}
	validLargeBatch, err := batchArgs.Pack(largeValidCalls, uint64(1700002000), bytes.Repeat([]byte{0x55}, 96))
	require.NoError(t, err)
	require.Zero(t, testing.AllocsPerRun(20, func() {
		if vErr := ValidateCanonicalABI(batchArgs, validLargeBatch); vErr != nil {
			t.Fatal(vErr)
		}
	}))

	// 1,800-tuple aliased Call[] bomb (and 24-tuple aliased bomb) pointing to one 60 KiB Call.data payload.
	sharedData := bytes.Repeat([]byte{0xab}, 60<<10)
	buildAliasedCallBatch := func(count int) []byte {
		elemSize := 32*3 + 32 + len(sharedData)
		sigOff := 96 + 32 + count*32 + elemSize
		raw := make([]byte, 0, sigOff+64)
		raw = append(raw, abiWordU64(96)...)         // calls offset
		raw = append(raw, abiWordU64(1700002000)...) // deadline
		raw = append(raw, abiWordU64(uint64(sigOff))...)
		raw = append(raw, abiWordU64(uint64(count))...)
		aliasElemOff := abiWordU64(uint64(count) * 32)
		for i := 0; i < count; i++ {
			raw = append(raw, aliasElemOff...)
		}
		// Single Call tuple at aliasElemOff: (address, uint256, bytes)
		raw = append(raw, common.LeftPadBytes([]byte{0x11}, 32)...)
		raw = append(raw, abiWordU64(0)...)
		raw = append(raw, abiWordU64(96)...)
		raw = append(raw, abiWordU64(uint64(len(sharedData)))...)
		raw = append(raw, sharedData...)
		// Trailing sig bytes
		raw = append(raw, abiWordU64(32)...)
		raw = append(raw, make([]byte, 32)...)
		return raw
	}

	for _, count := range []int{1800, ActiveDelegateCount} {
		bomb := buildAliasedCallBatch(count)
		require.Zero(t, testing.AllocsPerRun(20, func() {
			if vErr := ValidateCanonicalABI(batchArgs, bomb); vErr == nil {
				t.Fatalf("expected aliased Call[] bomb (%d tuples) to be rejected", count)
			}
		}))
	}

	// Non-canonical high byte in Call.to address and non-zero padding in Call.data fail cleanly with 0 allocs.
	dirtyTupleAddr := bytes.Clone(validBatch)
	dirtyTupleAddr[96+32+64] = 0x01 // high byte of Call[0].To
	require.ErrorIs(t, ValidateCanonicalABI(batchArgs, dirtyTupleAddr), ErrInvalidInput)

	dirtyTuplePad := bytes.Clone(validBatch)
	// Call[0].Data has 2 bytes -> 30 zero padding bytes precede Call[1]; corrupt the padding byte.
	dirtyTuplePad[96+32+64+96+32+31] = 0xff
	require.ErrorIs(t, ValidateCanonicalABI(batchArgs, dirtyTuplePad), ErrInvalidInput)
}

func TestCreatorSignedVaultSelfBreakCannotBlockPromotionOrGovernedActivation(t *testing.T) {
	mallory := common.HexToAddress("0xbeefcafe")

	// Helper: find a deterministic toy_lattice key seed whose self-tests pass at anchor.
	findValidKey := func(s *memoryState, id uint16, anchor uint64, label string) ([]byte, []byte, []byte, []byte) {
		code := module(t, "toy_lattice")
		rec, err := GetScheme(s, id)
		require.NoError(t, err)
		future := s.clone()
		future.advance(anchor - s.Height + 1)
		for attempt := 0; attempt < 100; attempt++ {
			seed := []byte(fmt.Sprintf("%s-%d", label, attempt))
			pk, _ := toyKeygenAndSign(seed, [32]byte{})
			da, db := SelfTestDigests(s.Chain, id, future.BlockHash(anchor), pk)
			_, sa := toyKeygenAndSign(seed, da)
			_, sb := toyKeygenAndSign(seed, db)
			if selfTests(future, rec, code, pk, sa, sb, anchor, true) {
				return seed, pk, sa, sb
			}
		}
		t.Fatalf("failed to find valid key for %s", label)
		return nil, nil, nil, nil
	}

	// Helper: mallory opens a creator-keyed SigEUFCMA vault and breaks it immediately with her own key.
	openAndSelfBreakSigVault := func(m *memoryState, id uint16, stake *big.Int, lock uint64, label string) uint64 {
		resvAnchor := m.Height + AnchorDelayBlocks
		mSeed, mPK, mSA, mSB := findValidKey(m, id, resvAnchor, label)
		conf := ChallengeConfigHash(id, mallory, lock, SigEUFCMA, mPK, nil)
		out := mustCall(t, m, AddrBountyVault, mallory, nil, "reserveChallenge", conf)
		anchor := new(big.Int).SetBytes(out).Uint64()
		require.Equal(t, resvAnchor, anchor)
		m.advance(25)
		out = mustCall(t, m, AddrBountyVault, mallory, stake, "createSignatureVault", id, lock, mPK, [32]byte{}, artifactURI, anchor, mSA, mSB)
		vid := new(big.Int).SetBytes(out).Uint64()
		v := getVault(t, m, vid)
		d := TargetDigest(m.Chain, v, mallory)
		_, proof := toyKeygenAndSign(mSeed, d)
		res := mustCall(t, m, AddrBountyVault, mallory, MinAttackTicketFee, "submitAttackTicket", vid, proof)
		require.Equal(t, byte(1), res[31], "creator-signed proof must break creator vault")
		require.Equal(t, Broken, getVault(t, m, vid).Status)
		return vid
	}

	t.Run("healthy_signature_promotion_survives_self_breaks", func(t *testing.T) {
		m := newMemory()
		installDelegates(t, m)
		id := register(t, m, "toy_lattice", Signature)

		// Registrant opens a qualified SigEUFCMA vault sized for Tier1Combiner graduation.
		vAnchor := m.Height + AnchorDelayBlocks
		vSeed, vPK, vSA, vSB := findValidKey(m, id, vAnchor, "creator-good")
		lock := m.Height + GraduationMinBlocks + 2*OptimisticPromotionWindow + 5000
		conf := ChallengeConfigHash(id, creator, lock, SigEUFCMA, vPK, nil)
		out := mustCall(t, m, AddrBountyVault, creator, nil, "reserveChallenge", conf)
		anchor := new(big.Int).SetBytes(out).Uint64()
		m.advance(25)
		out = mustCall(t, m, AddrBountyVault, creator, ExposureCapRau, "createSignatureVault", id, lock, vPK, [32]byte{}, artifactURI, anchor, vSA, vSB)
		goodVID := new(big.Int).SetBytes(out).Uint64()
		_ = vSeed

		// Register & activate 17/24 delegate canaries.
		cAnchor := m.Height + AnchorDelayBlocks
		cSeeds := make([][]byte, 17)
		cPKs := make([][]byte, 17)
		cSAs := make([][]byte, 17)
		cSBs := make([][]byte, 17)
		for i := uint64(0); i < 17; i++ {
			cSeeds[i], cPKs[i], cSAs[i], cSBs[i] = findValidKey(m, id, cAnchor, fmt.Sprintf("canary-%d", i))
			reg0, e := PackCanaryRegistration(0, m.Epoch, i, cPKs[i], 0, nil, nil)
			require.NoError(t, e)
			mustCall(t, m, AddrCipherRegistry, m.Delegates[i].OperatorAddr, nil, "registerDelegateCanaryKey", id, reg0)
		}
		m.advance(25)
		for i := uint64(0); i < 17; i++ {
			reg1, e := PackCanaryRegistration(1, m.Epoch, i, cPKs[i], cAnchor, cSAs[i], cSBs[i])
			require.NoError(t, e)
			mustCall(t, m, AddrCipherRegistry, m.Delegates[i].OperatorAddr, nil, "registerDelegateCanaryKey", id, reg1)
		}

		// Mature graduation exposure.
		m.advance(GraduationMinBlocks)

		// Mallory creates her own SigEUFCMA vault and breaks it with her own key BEFORE proposePromotion.
		malVID1 := openAndSelfBreakSigVault(m, id, MinBountyStake, m.Height+MinLockBlocks+100, "mallory-pre")
		require.Equal(t, Broken, getVault(t, m, malVID1).Status)
		require.False(t, SchemeBroken(m, id), "creator-signed SigEUFCMA break must remain vault-local")
		rec, err := GetScheme(m, id)
		require.NoError(t, err)
		require.Equal(t, Tier0Shadow, rec.Tier)
		require.Equal(t, Active, getVault(t, m, goodVID).Status)

		// proposePromotion MUST still succeed.
		mustCall(t, m, AddrCipherRegistry, creator, PromotionBond, "proposePromotion", id, uint8(Tier1Combiner), [32]byte{0x42})

		// Mallory creates & self-breaks a second vault WHILE promotion is pending.
		malVID2 := openAndSelfBreakSigVault(m, id, MinBountyStake, m.Height+MinLockBlocks+100, "mallory-mid")
		require.Equal(t, Broken, getVault(t, m, malVID2).Status)
		require.False(t, SchemeBroken(m, id))
		sMeta, err := loadScheme(m, id)
		require.NoError(t, err)
		require.NotNil(t, sMeta.Promotion)
		require.False(t, sMeta.Promotion.Cancelled)
		require.False(t, sMeta.Promotion.Resolved)

		// finalizePromotion MUST still promote the healthy scheme to Tier1Combiner.
		m.advance(OptimisticPromotionWindow)
		mustCall(t, m, AddrCipherRegistry, creator, nil, "finalizePromotion", id)
		recAfter, err := GetScheme(m, id)
		require.NoError(t, err)
		require.Equal(t, Tier1Combiner, recAfter.Tier)
	})

	t.Run("governed_effective_block_activation_survives_self_breaks", func(t *testing.T) {
		m := newMemory()
		code := module(t, "toy_lattice")
		effective := m.Height + 500
		input, err := PackRegistryCall("enactGovernedScheme", uint16(0x101), uint8(Signature), uint8(Tier2Anchor), code, uint32(48), uint32(48), uint32(96), uint64(5000000), effective, "")
		require.NoError(t, err)
		p := &CipherRegistry{
			Backend: m,
			Context: CallContext{To: AddrCipherRegistry, Caller: creator},
			AuthorizeGovernance: func(c CallContext, r SchemeRecord) bool {
				return c.Caller == creator && r.CodeHash == crypto.Keccak256Hash(code)
			},
		}
		_, err = p.Run(input)
		require.NoError(t, err)
		rec, err := GetScheme(m, 0x101)
		require.NoError(t, err)
		require.Equal(t, Tier0Shadow, rec.Tier)

		// Mallory creates & self-breaks a SigEUFCMA vault before EffectiveBlock.
		malVID := openAndSelfBreakSigVault(m, 0x101, MinBountyStake, m.Height+MinLockBlocks+100, "mallory-gov")
		require.Equal(t, Broken, getVault(t, m, malVID).Status)
		require.False(t, SchemeBroken(m, 0x101))

		// Advance to EffectiveBlock: scheme MUST still activate to Tier2Anchor.
		m.Height = effective
		m.Finalized = effective
		recEff, err := GetScheme(m, 0x101)
		require.NoError(t, err)
		require.Equal(t, Tier2Anchor, recEff.Tier)
		require.NoError(t, VerifyConservation(m))
	})

	t.Run("registrant_reserved_active_qv_slots_against_stuffing", func(t *testing.T) {
		m := newMemory()
		id := register(t, m, "canary_hash", Hash)
		lock := m.Height + MinLockBlocks + 1000
		nonRegLimit := MaxActiveQualifiedVaultsPerScheme - reservedRegistrantQVSlots

		// Reserve 97 distinct HashSecondPreimage configs from mallory plus 1 HashCollision config from registrant.
		resvBase := m.Height + AnchorDelayBlocks
		for i := 0; i <= nonRegLimit; i++ {
			seed := u64(uint64(i + 1))
			conf := ChallengeConfigHash(id, mallory, lock, HashSecondPreimage, nil, seed)
			out := mustCall(t, m, AddrBountyVault, mallory, nil, "reserveChallenge", conf)
			require.Equal(t, resvBase, new(big.Int).SetBytes(out).Uint64())
		}
		regSeed := []byte("IoTeX-Canary-Input-Block-0000001")
		regConf := ChallengeConfigHash(id, creator, lock, HashCollision, nil, regSeed)
		out := mustCall(t, m, AddrBountyVault, creator, nil, "reserveChallenge", regConf)
		require.Equal(t, resvBase, new(big.Int).SetBytes(out).Uint64())

		m.advance(25)

		// Mallory fills all 96 non-registrant activeQV slots.
		var vid1 uint64
		for i := 0; i < nonRegLimit; i++ {
			seed := u64(uint64(i + 1))
			vOut := mustCall(t, m, AddrBountyVault, mallory, MinBountyStake, "createHashVault", id, uint8(HashSecondPreimage), lock, resvBase, seed, artifactURI)
			if i == 0 {
				vid1 = new(big.Int).SetBytes(vOut).Uint64()
			}
		}
		require.EqualValues(t, nonRegLimit, activeQualifiedVaultCount(m, id))

		// Mallory's 97th active qualified vault is rejected because 32 slots are reserved for s.Record.Registrant.
		extraSeed := u64(uint64(nonRegLimit + 1))
		_, err := call(m, AddrBountyVault, mallory, MinBountyStake, "createHashVault", id, uint8(HashSecondPreimage), lock, resvBase, extraSeed, artifactURI)
		require.ErrorIs(t, err, ErrInvalidInput)
		require.EqualValues(t, nonRegLimit, activeQualifiedVaultCount(m, id))

		// Registrant can STILL open a qualified HashCollision vault inside the 32 reserved slots while all 96 are Active.
		mustCall(t, m, AddrBountyVault, creator, MinBountyStake, "createHashVault", id, uint8(HashCollision), lock, resvBase, regSeed, artifactURI)
		require.EqualValues(t, nonRegLimit+1, activeQualifiedVaultCount(m, id))

		// HashSecondPreimage vault break stays local too: break vid1 via commitBreak + revealBreak.
		pre := append(u64(1), make([]byte, 24)...)
		v1 := getVault(t, m, vid1)
		salt := [32]byte{7}
		cid := mustCall(t, m, AddrBountyVault, mallory, ClaimBond, "commitBreak", vid1, CommitHash(m.Chain, v1, mallory, salt, pre))
		m.advance(MinRevealBlocks)
		mustCall(t, m, AddrBountyVault, mallory, nil, "revealBreak", vid1, new(big.Int).SetBytes(cid).Uint64(), salt, pre)
		require.Equal(t, Broken, getVault(t, m, vid1).Status)
		require.False(t, SchemeBroken(m, id), "HashSecondPreimage break must remain vault-local")
		require.NoError(t, VerifyConservation(m))
	})
}

func installNativeAnchorForTest(t *testing.T, m *memoryState, id uint16, uri string) {
	t.Helper()
	tr, err := newTransition(m, CallContext{To: AddrCipherRegistry})
	require.NoError(t, err)
	rec := SchemeRecord{
		SchemeId:         id,
		Kind:             Signature,
		Tier:             Tier2Anchor,
		CodeHash:         crypto.Keccak256Hash([]byte("native-anchor"), u16(id)),
		PubKeyMinBytes:   48,
		PubKeyMaxBytes:   48,
		SigMaxBytes:      2500,
		MaxVerifyGas:     NativeGasSLHDSA192s,
		RegisteredBlock:  m.Height,
		TierUpdatedBlock: m.Height,
		MetadataURI:      uri,
	}
	tr.schemes[id] = &schemeMeta{Record: rec}
	tr.markSchemeDirty(id)
	tr.addAnchorID(id)
	require.NoError(t, tr.commit())
}

func TestPerRoleAnchorQuarantineFloor(t *testing.T) {
	require.Equal(t, AnchorRoleSubRootAndCheckpoint|AnchorRoleColdRoot, anchorRolesForScheme(SchemeRecord{SchemeId: SchemeSLHDSA192s, Kind: Signature}))
	require.Equal(t, AnchorRoleConsensusVote, anchorRolesForScheme(SchemeRecord{SchemeId: SchemeXMSS16192, Kind: Signature}))
	require.Equal(t, AnchorRoleConsensusVote, anchorRolesForScheme(SchemeRecord{SchemeId: 0x0032, Kind: Signature}))
	require.Equal(t, AnchorRoleSubRootAndCheckpoint|AnchorRoleColdRoot, anchorRolesForScheme(SchemeRecord{SchemeId: 0x0100, Kind: Signature, MetadataURI: "sha256:gov"}))
	require.Equal(t, AnchorRoleSubRootAndCheckpoint, anchorRolesForScheme(SchemeRecord{SchemeId: 0x0101, Kind: Signature, MetadataURI: "sha256:sr;role=subroot"}))
	require.Equal(t, AnchorRoleColdRoot, anchorRolesForScheme(SchemeRecord{SchemeId: 0x0102, Kind: Signature, MetadataURI: "sha256:cr?role=cold_root"}))
	require.Equal(t, AnchorRoleConsensusVote, anchorRolesForScheme(SchemeRecord{SchemeId: 0x0103, Kind: Signature, MetadataURI: "sha256:cv role=consensus_vote"}))
	require.Equal(t, uint8(0), anchorRolesForScheme(SchemeRecord{SchemeId: 0x0104, Kind: Hash, MetadataURI: "role=consensus_vote"}))

	t.Run("consensus_vote_only_anchor_blocks_0x0012_quarantine_until_0x0100_and_0x0030_requires_0x0032", func(t *testing.T) {
		m := newMemory()
		keys := installDelegates(t, m)
		installNativeAnchorForTest(t, m, SchemeXMSS16192, "sha256:xmss-consensus-vote")

		// 1. Having ConsensusVote-only anchor (0x0030) must NOT allow quarantining 0x0012 (SubRootAndCheckpoint | ColdRoot).
		slhRec, err := GetScheme(m, SchemeSLHDSA192s)
		require.NoError(t, err)
		dSLH := QuarantineDigest(m.Chain, slhRec, m.Epoch, m.Set, 0, m.Height+10, [32]byte{1})
		_, err = call(m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeSLHDSA192s, m.Epoch, m.Set, uint64(0), m.Height+10, [32]byte{1}, quorum(t, keys, dSLH))
		require.ErrorIs(t, err, ErrInvalidInput)
		gotSLH, err := GetScheme(m, SchemeSLHDSA192s)
		require.NoError(t, err)
		require.Equal(t, Tier2Anchor, gotSLH.Tier)

		// Automatic break on 0x0012 while only 0x0030 survives must emit CriticalAnchorBreakAlert without halting/quarantining.
		mAuto := m.clone()
		require.NoError(t, MarkSchemeBrokenAndQuarantine(mAuto, SchemeSLHDSA192s, attacker))
		gotAutoSLH, err := GetScheme(mAuto, SchemeSLHDSA192s)
		require.NoError(t, err)
		require.Equal(t, Tier2Anchor, gotAutoSLH.Tier)
		require.True(t, SchemeBroken(mAuto, SchemeSLHDSA192s))
		require.Equal(t, crypto.Keccak256Hash([]byte("CriticalAnchorBreakAlert(uint16)")), mAuto.Logs[len(mAuto.Logs)-1].Topics[0])

		// 2. Installing a SubRootAndCheckpoint|ColdRoot replacement anchor (0x0100) permits quarantining 0x0012.
		code := module(t, "toy_lattice")
		enact0100, err := PackRegistryCall("enactGovernedScheme", uint16(0x0100), uint8(Signature), uint8(Tier2Anchor), code, uint32(48), uint32(48), uint32(96), uint64(5_000_000), m.Height, "sha256:rep-subroot-cold")
		require.NoError(t, err)
		govReg := &CipherRegistry{
			Backend: m,
			Context: CallContext{To: AddrCipherRegistry, Caller: creator},
			AuthorizeGovernance: func(c CallContext, r SchemeRecord) bool {
				return c.Caller == creator && r.CodeHash == crypto.Keccak256Hash(code)
			},
		}
		_, err = govReg.Run(enact0100)
		require.NoError(t, err)

		mustCall(t, m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeSLHDSA192s, m.Epoch, m.Set, uint64(0), m.Height+10, [32]byte{1}, quorum(t, keys, dSLH))
		gotSLH, err = GetScheme(m, SchemeSLHDSA192s)
		require.NoError(t, err)
		require.Equal(t, Tier3Quarantined, gotSLH.Tier)

		// 3. With 0x0100 surviving (and 0x0012 quarantined), quarantining 0x0030 MUST STILL FAIL until a ConsensusVote replacement (0x0032) is active!
		xmssRec, err := GetScheme(m, SchemeXMSS16192)
		require.NoError(t, err)
		dXMSS := QuarantineDigest(m.Chain, xmssRec, m.Epoch, m.Set, 0, m.Height+10, [32]byte{2})
		_, err = call(m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeXMSS16192, m.Epoch, m.Set, uint64(0), m.Height+10, [32]byte{2}, quorum(t, keys, dXMSS))
		require.ErrorIs(t, err, ErrInvalidInput)
		gotXMSS, err := GetScheme(m, SchemeXMSS16192)
		require.NoError(t, err)
		require.Equal(t, Tier2Anchor, gotXMSS.Tier)

		// Automatic break on 0x0030 while only 0x0100 survives emits CriticalAnchorBreakAlert and preserves Tier2Anchor.
		mAutoXMSS := m.clone()
		require.NoError(t, MarkSchemeBrokenAndQuarantine(mAutoXMSS, SchemeXMSS16192, attacker))
		gotAutoXMSS, err := GetScheme(mAutoXMSS, SchemeXMSS16192)
		require.NoError(t, err)
		require.Equal(t, Tier2Anchor, gotAutoXMSS.Tier)
		require.Equal(t, crypto.Keccak256Hash([]byte("CriticalAnchorBreakAlert(uint16)")), mAutoXMSS.Logs[len(mAutoXMSS.Logs)-1].Topics[0])

		// 4. Installing replacement ConsensusVote anchor 0x0032 allows quarantining 0x0030 cleanly.
		installNativeAnchorForTest(t, m, 0x0032, "sha256:xmss-replacement")
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeXMSS16192, m.Epoch, m.Set, uint64(0), m.Height+10, [32]byte{2}, quorum(t, keys, dXMSS))
		gotXMSS, err = GetScheme(m, SchemeXMSS16192)
		require.NoError(t, err)
		require.Equal(t, Tier3Quarantined, gotXMSS.Tier)
	})

	t.Run("split_role_governed_metadata_and_effective_block_and_hash_non_coverage", func(t *testing.T) {
		m := newMemory()
		keys := installDelegates(t, m)
		installNativeAnchorForTest(t, m, SchemeXMSS16192, "")

		code := module(t, "toy_lattice")
		hashCode := module(t, "canary_hash")
		govReg := &CipherRegistry{
			Backend: m,
			Context: CallContext{To: AddrCipherRegistry, Caller: creator},
			AuthorizeGovernance: func(c CallContext, r SchemeRecord) bool {
				return c.Caller == creator
			},
		}

		// Hash Tier2Anchor (even with role=consensus_vote tag) never covers Signature anchor roles, and quarantines cleanly.
		enactHash, err := PackRegistryCall("enactGovernedScheme", uint16(0x0104), uint8(Hash), uint8(Tier2Anchor), hashCode, uint32(0), uint32(0), uint32(0), uint64(5_000_000), m.Height, "sha256:h?role=consensus_vote")
		require.NoError(t, err)
		_, err = govReg.Run(enactHash)
		require.NoError(t, err)

		deadline := m.Height + 100
		xmssRec, err := GetScheme(m, SchemeXMSS16192)
		require.NoError(t, err)
		dXMSS := QuarantineDigest(m.Chain, xmssRec, m.Epoch, m.Set, 0, deadline, [32]byte{3})
		_, err = call(m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeXMSS16192, m.Epoch, m.Set, uint64(0), deadline, [32]byte{3}, quorum(t, keys, dXMSS))
		require.ErrorIs(t, err, ErrInvalidInput)
		require.NoError(t, MarkSchemeBrokenAndQuarantine(m, 0x0104, attacker))
		gotHash, err := GetScheme(m, 0x0104)
		require.NoError(t, err)
		require.Equal(t, Tier3Quarantined, gotHash.Tier)

		// Enact subroot-only anchor 0x0101 -> still insufficient to quarantine 0x0012 (ColdRoot uncovered).
		enactSR, err := PackRegistryCall("enactGovernedScheme", uint16(0x0101), uint8(Signature), uint8(Tier2Anchor), code, uint32(48), uint32(48), uint32(96), uint64(5_000_000), m.Height, "sha256:sr;role=subroot")
		require.NoError(t, err)
		_, err = govReg.Run(enactSR)
		require.NoError(t, err)

		slhRec, err := GetScheme(m, SchemeSLHDSA192s)
		require.NoError(t, err)
		dSLH := QuarantineDigest(m.Chain, slhRec, m.Epoch, m.Set, 0, deadline, [32]byte{4})
		_, err = call(m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeSLHDSA192s, m.Epoch, m.Set, uint64(0), deadline, [32]byte{4}, quorum(t, keys, dSLH))
		require.ErrorIs(t, err, ErrInvalidInput)

		// Add cold_root-only anchor 0x0102 -> union covers all bits of 0x0012 -> quarantine succeeds.
		enactCR, err := PackRegistryCall("enactGovernedScheme", uint16(0x0102), uint8(Signature), uint8(Tier2Anchor), code, uint32(48), uint32(48), uint32(96), uint64(5_000_000), m.Height, "sha256:cr?role=cold_root")
		require.NoError(t, err)
		_, err = govReg.Run(enactCR)
		require.NoError(t, err)
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeSLHDSA192s, m.Epoch, m.Set, uint64(0), deadline, [32]byte{4}, quorum(t, keys, dSLH))
		gotSLH, err := GetScheme(m, SchemeSLHDSA192s)
		require.NoError(t, err)
		require.Equal(t, Tier3Quarantined, gotSLH.Tier)

		// Governed ConsensusVote anchor 0x0103 scheduled at future EffectiveBlock cannot cover 0x0030 until EffectiveBlock.
		eff := m.Height + 10
		enactCV, err := PackRegistryCall("enactGovernedScheme", uint16(0x0103), uint8(Signature), uint8(Tier2Anchor), code, uint32(48), uint32(48), uint32(96), uint64(5_000_000), eff, "sha256:cv role=consensus_vote")
		require.NoError(t, err)
		_, err = govReg.Run(enactCV)
		require.NoError(t, err)
		_, err = call(m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeXMSS16192, m.Epoch, m.Set, uint64(0), deadline, [32]byte{3}, quorum(t, keys, dXMSS))
		require.ErrorIs(t, err, ErrInvalidInput)

		m.advance(10)
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "quarantineScheme", SchemeXMSS16192, m.Epoch, m.Set, uint64(0), deadline, [32]byte{3}, quorum(t, keys, dXMSS))
		gotXMSS, err := GetScheme(m, SchemeXMSS16192)
		require.NoError(t, err)
		require.Equal(t, Tier3Quarantined, gotXMSS.Tier)
	})
}

func installDegradedDelegates(t *testing.T, m *memoryState, count int) []*ecdsa.PrivateKey {
	t.Helper()
	m.Delegates = [24]DelegateKeyInfo{}
	keys := make([]*ecdsa.PrivateKey, count)
	for i := 0; i < count; i++ {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 40)}, 32))
		require.NoError(t, err)
		keys[i] = key
		m.Delegates[i] = DelegateKeyInfo{
			OperatorAddr: crypto.PubkeyToAddress(key.PublicKey),
			AuthAlgID:    0,
			AuthPubKey:   make([]byte, 65),
		}
	}
	m.Epoch = 9
	m.Set = DelegateSetHash(m.Epoch, m.Delegates)
	m.SnapshotOK = true
	return keys
}

func TestDegradedCommitteeSnapshot(t *testing.T) {
	t.Run("validateDelegateSnapshot_boundaries", func(t *testing.T) {
		for _, count := range []int{24, 19, 17, 16} {
			m := newMemory()
			installDegradedDelegates(t, m, count)
			ok := validateDelegateSnapshot(m.Epoch, m.Set, m.Delegates)
			if count >= CircuitBreakerQuorum {
				require.True(t, ok, "count=%d must validate", count)
			} else {
				require.False(t, ok, "count=%d (< 17) must fail closed", count)
			}
		}

		// Empty slot carrying non-zero AuthAlgID or non-empty AuthPubKey must fail validation.
		mBadAlg := newMemory()
		installDegradedDelegates(t, mBadAlg, 19)
		mBadAlg.Delegates[20].AuthAlgID = SchemeSLHDSA192s
		mBadAlg.Set = DelegateSetHash(mBadAlg.Epoch, mBadAlg.Delegates)
		require.False(t, validateDelegateSnapshot(mBadAlg.Epoch, mBadAlg.Set, mBadAlg.Delegates))

		mBadKey := newMemory()
		installDegradedDelegates(t, mBadKey, 19)
		mBadKey.Delegates[20].AuthPubKey = make([]byte, 65)
		mBadKey.Set = DelegateSetHash(mBadKey.Epoch, mBadKey.Delegates)
		require.False(t, validateDelegateSnapshot(mBadKey.Epoch, mBadKey.Set, mBadKey.Delegates))

		// Duplicate non-zero OperatorAddr must fail validation.
		mDup := newMemory()
		installDegradedDelegates(t, mDup, 19)
		mDup.Delegates[18].OperatorAddr = mDup.Delegates[0].OperatorAddr
		mDup.Set = DelegateSetHash(mDup.Epoch, mDup.Delegates)
		require.False(t, validateDelegateSnapshot(mDup.Epoch, mDup.Set, mDup.Delegates))
	})

	t.Run("degraded_19_of_24_executes_quarantine_and_veto_and_rejects_empty_slots", func(t *testing.T) {
		m, id, _ := promotedCandidate(t)
		keys := installDegradedDelegates(t, m, 19)

		// Verify vetoPromotion rejects signatures referencing empty slots (>= 19) and accepts 17 active signers.
		s, err := loadScheme(m, id)
		require.NoError(t, err)
		p := s.Promotion
		deadline := m.Height + 10
		report := [32]byte{0x51}
		vd := digest([]byte("IoTeX-IIP67-PromotionVeto-v4"), u64(m.Chain), AddrCipherRegistry[:], u16(id), s.Record.CodeHash[:], u64(m.Epoch), m.Set[:], u64(p.Nonce), []byte{byte(p.Target)}, p.Build[:], u64(p.End), u64(deadline), report[:])
		validVetoSigs := quorum(t, keys, vd)

		// Replace 17th signature with a forged signature claiming empty slot 19 -> MUST fail.
		emptySlotKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{0xee}, 32))
		require.NoError(t, err)
		emptyVetoSig, err := crypto.Sign(crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), vd[:]), emptySlotKey)
		require.NoError(t, err)
		emptyVetoSig[64] += 27

		badVetoSigs := append([][]byte(nil), validVetoSigs...)
		badVetoSigs[16] = append([]byte{19}, emptyVetoSig...)
		badVetoPayload, err := PackPromotionVeto(m.Epoch, m.Set, deadline, report, badVetoSigs)
		require.NoError(t, err)
		_, err = call(m, AddrCipherRegistry, attacker, nil, "vetoPromotion", id, badVetoPayload)
		require.ErrorIs(t, err, ErrUnauthorized)

		// Appending an 18th signature on empty slot 23 must also fail.
		extraBadVeto := append(append([][]byte(nil), validVetoSigs...), append([]byte{23}, emptyVetoSig...))
		extraBadVetoPayload, err := PackPromotionVeto(m.Epoch, m.Set, deadline, report, extraBadVeto)
		require.NoError(t, err)
		_, err = call(m, AddrCipherRegistry, attacker, nil, "vetoPromotion", id, extraBadVetoPayload)
		require.ErrorIs(t, err, ErrUnauthorized)

		// Valid 17-signer vetoPromotion succeeds on 19-of-24 committee and burns PromotionBond.
		goodVetoPayload, err := PackPromotionVeto(m.Epoch, m.Set, deadline, report, validVetoSigs)
		require.NoError(t, err)
		mustCall(t, m, AddrCipherRegistry, attacker, nil, "vetoPromotion", id, goodVetoPayload)
		assertMoney(t, PromotionBond, m.GetBalance(AddrBurnSink))

		// Verify quarantineScheme rejects empty-slot signature (>= 19) and accepts 17 active signers.
		rec, err := GetScheme(m, id)
		require.NoError(t, err)
		qd := QuarantineDigest(m.Chain, rec, m.Epoch, m.Set, 0, deadline, [32]byte{0x61})
		validQSigs := quorum(t, keys, qd)

		emptyQSig, err := crypto.Sign(crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), qd[:]), emptySlotKey)
		require.NoError(t, err)
		emptyQSig[64] += 27
		badQSigs := append([][]byte(nil), validQSigs...)
		badQSigs[16] = append([]byte{19}, emptyQSig...)
		_, err = call(m, AddrCipherRegistry, attacker, nil, "quarantineScheme", id, m.Epoch, m.Set, uint64(0), deadline, [32]byte{0x61}, badQSigs)
		require.ErrorIs(t, err, ErrUnauthorized)

		mustCall(t, m, AddrCipherRegistry, attacker, nil, "quarantineScheme", id, m.Epoch, m.Set, uint64(0), deadline, [32]byte{0x61}, validQSigs)
		afterQ, err := GetScheme(m, id)
		require.NoError(t, err)
		require.Equal(t, Tier3Quarantined, afterQ.Tier)
	})

	t.Run("under_quorum_16_of_24_fails_closed", func(t *testing.T) {
		m, id, _ := promotedCandidate(t)
		keys := installDegradedDelegates(t, m, 16)
		fullKeys := make([]*ecdsa.PrivateKey, 17)
		copy(fullKeys, keys)
		extraKey, err := crypto.ToECDSA(common.LeftPadBytes([]byte{0xef}, 32))
		require.NoError(t, err)
		fullKeys[16] = extraKey

		s, err := loadScheme(m, id)
		require.NoError(t, err)
		p := s.Promotion
		deadline := m.Height + 10
		report := [32]byte{0x52}
		vd := digest([]byte("IoTeX-IIP67-PromotionVeto-v4"), u64(m.Chain), AddrCipherRegistry[:], u16(id), s.Record.CodeHash[:], u64(m.Epoch), m.Set[:], u64(p.Nonce), []byte{byte(p.Target)}, p.Build[:], u64(p.End), u64(deadline), report[:])
		vetoPayload, err := PackPromotionVeto(m.Epoch, m.Set, deadline, report, quorum(t, fullKeys, vd))
		require.NoError(t, err)
		_, err = call(m, AddrCipherRegistry, attacker, nil, "vetoPromotion", id, vetoPayload)
		require.ErrorIs(t, err, ErrUnauthorized)

		qd := QuarantineDigest(m.Chain, s.Record, m.Epoch, m.Set, 0, deadline, [32]byte{0x62})
		_, err = call(m, AddrCipherRegistry, attacker, nil, "quarantineScheme", id, m.Epoch, m.Set, uint64(0), deadline, [32]byte{0x62}, quorum(t, fullKeys, qd))
		require.ErrorIs(t, err, ErrUnauthorized)
	})
}
