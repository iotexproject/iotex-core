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
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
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
	input, _ := PackSandboxCall("execute", code, []byte{}, uint64(10))
	out, e := p.Run(input)
	require.NoError(t, e)
	require.Equal(t, byte(0), out[31])
	require.EqualValues(t, 10, p.RequiredGas(input))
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
	key, e := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{3}, 72))
	require.NoError(t, e)
	sig, e := key.SignDeterministic(nil, []byte("native message"))
	require.NoError(t, e)
	native, e := PackPQInput(SchemeSLHDSA192s, key.PublicKey().Bytes(), []byte("native message"), sig)
	require.NoError(t, e)
	out, e = p.Run(native)
	require.NoError(t, e)
	require.Equal(t, byte(1), out[31])
	require.EqualValues(t, 255000, p.RequiredGas(native))
	require.NoError(t, MarkSchemeBrokenAndQuarantine(m, id, attacker))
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
	require.True(t, SchemeBroken(m, id))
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
	out = mustCall(t, m, AddrBountyVault, attacker, MinAttackTicketFee, "submitAttackTicket", vid, bytes.Repeat(seed[:], 3))
	require.Equal(t, byte(1), out[31])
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
		out := mustCall(t, m, AddrBountyVault, attacker, MinAttackTicketFee, "submitAttackTicket", vid, collisionProof(t))
		require.Equal(t, byte(1), out[31])
		c, _ := PendingCredit(m, attacker)
		require.Zero(t, c.Sign())
		a, e := GetAccountingTotals(m)
		require.NoError(t, e)
		require.Zero(t, a.PBond.Sign())
		v := getVault(t, m, vid)
		m.Height = v.LockUntilBlock
		mustCall(t, m, AddrBountyVault, attacker, nil, "claimCredit")
		assertMoney(t, PromotionBond, m.GetBalance(attacker))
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
		r, e := readRegistry(m)
		require.NoError(t, e)
		s := r.find(id)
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
	// An otherwise valid collision with trailing ABI bytes is not evidence.
	proof := append(collisionProof(t), make([]byte, 32)...)
	v := getVault(t, m, vid)
	salt := [32]byte{3}
	mustCall(t, m, AddrBountyVault, attacker, ClaimBond, "commitBreak", vid, CommitHash(m.Chain, v, attacker, salt, proof))
	m.advance(24)
	before = m.clone()
	_, e = call(m, AddrBountyVault, attacker, nil, "revealBreak", vid, uint64(2), salt, proof)
	require.Error(t, e)
	require.Equal(t, before.State, m.State)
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
	key, e := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{9}, 72))
	require.NoError(t, e)
	for i := range m.Delegates {
		m.Delegates[i] = DelegateKeyInfo{common.BigToAddress(big.NewInt(int64(i + 1))), SchemeSLHDSA192s, key.PublicKey().Bytes()}
	}
	m.Epoch = 1
	m.SnapshotOK = true
	m.Set = DelegateSetHash(m.Epoch, m.Delegates)
	r, _ := GetScheme(m, id)
	d := QuarantineDigest(m.Chain, r, m.Epoch, m.Set, 0, m.Height+1, [32]byte{1})
	sig, e := key.SignDeterministic([]byte("IoTeX-PQ-Quarantine-v1"), d[:])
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
	d := sha256.Sum256(message)
	sk, pk := wotsKeygen(d)
	sig := wotsSign(sk, d)
	p := &PQVerifier{Backend: m}
	input, _ := PackPQInput(id, pk[:], message, sig)
	out, _ := p.Run(input)
	require.Equal(t, byte(1), out[31])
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
	mustCall(t, m, AddrBountyVault, attacker, MinAttackTicketFee, "submitAttackTicket", vid, collisionProof(t))
	m.Height = getVault(t, m, vid).LockUntilBlock
	mustCall(t, m, AddrBountyVault, attacker, nil, "claimCredit")
	mustCall(t, m, AddrBountyVault, other, nil, "claimCredit")
	assertMoney(t, rau(15), m.GetBalance(attacker))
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
