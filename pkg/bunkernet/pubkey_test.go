// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/stretchr/testify/require"
)

// uovSizedPubKeyBytes approximates a compressed UOV public key (~46 KB).
const uovSizedPubKeyBytes = 46 * 1024

// seedMockLargeKeyScheme installs a signature scheme record whose key bounds
// admit large (UOV/MAYO-class) keys, standing in for a future native fast-path.
func seedMockLargeKeyScheme(t *testing.T, m *memoryState, id uint16, minPK, maxPK uint32) {
	t.Helper()
	rec := &schemeMeta{Record: SchemeRecord{
		SchemeId:       id,
		Kind:           Signature,
		Tier:           Tier0Shadow,
		CodeHash:       crypto.Keccak256Hash([]byte("mock-large-key-scheme")),
		PubKeyMinBytes: minPK,
		PubKeyMaxBytes: maxPK,
		SigMaxBytes:    128,
		MaxVerifyGas:   NativeGasSLHDSA192s,
	}}
	require.NoError(t, saveKey(m, AddrCipherRegistry, keyScheme(id), rec))
}

func mockKey(n int, seed byte) []byte {
	pk := make([]byte, n)
	for i := range pk {
		pk[i] = byte(i*31) ^ seed
	}
	return pk
}

func registryGas(t *testing.T, m *memoryState, ctx CallContext, method string, args ...any) (uint64, []byte) {
	t.Helper()
	input, err := PackRegistryCall(method, args...)
	require.NoError(t, err)
	ctx.To = AddrCipherRegistry
	return (&CipherRegistry{Backend: m, Context: ctx}).RequiredGas(input), input
}

func unpackPubKey(t *testing.T, b []byte) (uint16, []byte) {
	t.Helper()
	v, err := RegistryABI.Methods["getPubKey"].Outputs.Unpack(b)
	require.NoError(t, err)
	return v[0].(uint16), v[1].([]byte)
}

func unpackBool(t *testing.T, method string, b []byte) bool {
	t.Helper()
	v, err := RegistryABI.Methods[method].Outputs.Unpack(b)
	require.NoError(t, err)
	return v[0].(bool)
}

func TestPubKeyIDDeterminism(t *testing.T) {
	pk := mockKey(1312, 7)
	id := PubKeyID(0x8001, pk)
	// keccak256(abi.encodePacked("IOTEX_BUNKERNET_PUBKEY_V1", uint16(schemeId), pubKey))
	packed := append([]byte("IOTEX_BUNKERNET_PUBKEY_V1"), 0x80, 0x01)
	packed = append(packed, pk...)
	require.Equal(t, crypto.Keccak256Hash(packed), id)
	require.Equal(t, id, PubKeyID(0x8001, bytes.Clone(pk)))
	require.NotEqual(t, id, PubKeyID(0x8002, pk), "keyId must bind schemeId")
	pk2 := bytes.Clone(pk)
	pk2[len(pk2)-1] ^= 1
	require.NotEqual(t, id, PubKeyID(0x8001, pk2), "keyId must bind every key byte")

	// Selectors do not collide with existing registry methods.
	require.Len(t, registryMethods, len(RegistryABI.Methods))
	for _, name := range []string{"registerPubKey", "getPubKey", "getPubKeyInfo", "verifyByKeyId"} {
		require.Contains(t, RegistryABI.Methods, name)
	}

	// Meta word round trip and fail-closed decoding.
	rec := PubKeyRecord{SchemeId: 0x8001, Length: 1312, RegisteredBlock: 77}
	got, found, err := decodePubKeyMeta(encodePubKeyMeta(rec))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, rec, got)
	_, found, err = decodePubKeyMeta(common.Hash{})
	require.NoError(t, err)
	require.False(t, found)
	bad := encodePubKeyMeta(rec)
	bad[0] = 2
	_, _, err = decodePubKeyMeta(bad)
	require.ErrorIs(t, err, ErrInvalidInput)
	bad = encodePubKeyMeta(PubKeyRecord{SchemeId: 1, Length: MaxPubKeyBytes + 1})
	_, _, err = decodePubKeyMeta(bad)
	require.ErrorIs(t, err, ErrInvalidInput)
}

func TestRegisterLargePubKeyIdempotent(t *testing.T) {
	m := newMemory()
	const sid = uint16(0x0040)
	seedMockLargeKeyScheme(t, m, sid, 1024, MaxPubKeyBytes)
	pk := mockKey(uovSizedPubKeyBytes, 0x5a)
	wantID := PubKeyID(sid, pk)

	// Fresh registration is charged base + linear storage gas.
	gas, input := registryGas(t, m, CallContext{Caller: creator}, "registerPubKey", sid, pk)
	require.Equal(t, basePrecompileGas(false, len(input))+GasPubKeyRegisterBase+uint64(len(pk))*GasPubKeyStoreByte, gas)
	require.Less(t, gas, uint64(25_000_000), "46 KB registration must fit one transaction")

	slotsBefore := len(m.State)
	logsBefore := len(m.Logs)
	out := mustCall(t, m, AddrCipherRegistry, creator, nil, "registerPubKey", sid, pk)
	require.Equal(t, wantID[:], out)
	// 1 metadata word + 1 length word + ceil(len/32) data words.
	require.Equal(t, slotsBefore+2+(len(pk)+31)/32, len(m.State))
	require.Len(t, m.Logs, logsBefore+1)
	ev := m.Logs[len(m.Logs)-1]
	require.Equal(t, AddrCipherRegistry, ev.Addr)
	require.Equal(t, crypto.Keccak256Hash([]byte("PubKeyRegistered(bytes32,uint16,address,uint32)")), ev.Topics[0])
	require.Equal(t, wantID, ev.Topics[1])
	require.Equal(t, EncodeUint64(uint64(sid)), ev.Topics[2])
	require.Equal(t, EncodeAddress(creator), ev.Topics[3])
	require.Equal(t, EncodeUint64(uint64(len(pk))), common.BytesToHash(ev.Data))

	// Lookup returns the exact bytes and metadata.
	gotSID, gotPK := unpackPubKey(t, mustCall(t, m, AddrCipherRegistry, attacker, nil, "getPubKey", wantID))
	require.Equal(t, sid, gotSID)
	require.Equal(t, pk, gotPK)
	info, err := RegistryABI.Methods["getPubKeyInfo"].Outputs.Unpack(mustCall(t, m, AddrCipherRegistry, attacker, nil, "getPubKeyInfo", wantID))
	require.NoError(t, err)
	require.Equal(t, sid, info[0].(uint16))
	require.Equal(t, uint32(len(pk)), info[1].(uint32))
	require.Equal(t, m.Height, info[2].(uint64))
	viewGas, viewInput := registryGas(t, m, CallContext{ReadOnly: true}, "getPubKey", wantID)
	require.Equal(t, basePrecompileGas(true, len(viewInput))+PubKeyLoadGas(len(pk)), viewGas)

	// Idempotent re-registration by anyone: same keyId, no writes, no event, cheap gas.
	m.advance(5)
	snapshot := m.clone()
	gas, input = registryGas(t, m, CallContext{Caller: attacker}, "registerPubKey", sid, pk)
	require.Equal(t, basePrecompileGas(false, len(input))+GasPubKeyLoadBase, gas)
	out = mustCall(t, m, AddrCipherRegistry, attacker, nil, "registerPubKey", sid, pk)
	require.Equal(t, wantID[:], out)
	require.Equal(t, snapshot.State, m.State)
	require.Len(t, m.Logs, len(snapshot.Logs))
	rec, found, err := GetPubKeyRecord(m, wantID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint64(100), rec.RegisteredBlock, "re-registration must not refresh metadata")

	// Storage gas is exactly linear in key size.
	m2 := newMemory()
	seedMockLargeKeyScheme(t, m2, sid, 1024, MaxPubKeyBytes)
	g1, in1 := registryGas(t, m2, CallContext{}, "registerPubKey", sid, mockKey(4096, 1))
	g2, in2 := registryGas(t, m2, CallContext{}, "registerPubKey", sid, mockKey(8192, 1))
	require.Equal(t, uint64(4096)*(GasPubKeyStoreByte+16), g2-g1, "delta = store + calldata per byte")
	require.Equal(t, len(in1)+4096, len(in2))

	// Maximum-size key is accepted; one byte more is rejected.
	maxPK := mockKey(MaxPubKeyBytes, 9)
	out = mustCall(t, m2, AddrCipherRegistry, creator, nil, "registerPubKey", sid, maxPK)
	require.Equal(t, PubKeyID(sid, maxPK).Bytes(), out)
	_, gotPK = unpackPubKey(t, mustCall(t, m2, AddrCipherRegistry, creator, nil, "getPubKey", PubKeyID(sid, maxPK)))
	require.Equal(t, maxPK, gotPK)
}

func TestRegisterPubKeyRejects(t *testing.T) {
	m := newMemory()
	wots := register(t, m, "wots_sha256", Signature)
	hashID := register(t, m, "canary_hash", Hash)
	const huge = uint16(0x0041)
	seedMockLargeKeyScheme(t, m, huge, 1, 1<<20)

	before := m.clone()
	for _, tc := range []struct {
		name string
		sid  uint16
		pk   []byte
	}{
		{"oversize beyond MaxPubKeyBytes", huge, mockKey(MaxPubKeyBytes+1, 1)},
		{"empty key", huge, nil},
		{"unknown scheme", 0x9999, mockKey(32, 1)},
		{"reserved scheme zero", 0, mockKey(32, 1)},
		{"hash-kind scheme", hashID, mockKey(32, 1)},
		{"below scheme min", SchemeSLHDSA192s, mockKey(47, 1)},
		{"above scheme max", wots, mockKey(33, 1)},
	} {
		_, err := call(m, AddrCipherRegistry, creator, nil, "registerPubKey", tc.sid, tc.pk)
		require.ErrorIs(t, err, ErrInvalidInput, tc.name)
	}
	require.Equal(t, before.State, m.State, "rejected registrations must not write state")

	// Oversize input is still metered for its full storage cost before rejection.
	gas, input := registryGas(t, m, CallContext{}, "registerPubKey", huge, mockKey(MaxPubKeyBytes+1, 1))
	require.Equal(t, basePrecompileGas(false, len(input))+PubKeyStoreGas(MaxPubKeyBytes+1), gas)

	// Value transfer and STATICCALL are rejected.
	_, err := call(m, AddrCipherRegistry, creator, big.NewInt(1), "registerPubKey", wots, mockKey(32, 1))
	require.ErrorIs(t, err, ErrInvalidInput)
	input, err = PackRegistryCall("registerPubKey", wots, mockKey(32, 1))
	require.NoError(t, err)
	_, err = (&CipherRegistry{Backend: m, Context: CallContext{To: AddrCipherRegistry, ReadOnly: true}}).Run(input)
	require.ErrorIs(t, err, ErrReadOnly)

	// Quarantined schemes accept no new keys.
	mustCall(t, m, AddrCipherRegistry, creator, nil, "registerPubKey", wots, mockKey(32, 2))
	require.NoError(t, MarkSchemeBrokenAndQuarantine(m, wots, attacker))
	_, err = call(m, AddrCipherRegistry, creator, nil, "registerPubKey", wots, mockKey(32, 3))
	require.ErrorIs(t, err, ErrInvalidInput)

	// Unknown keyId lookups revert.
	unknown := PubKeyID(wots, mockKey(32, 99))
	for _, method := range []string{"getPubKey", "getPubKeyInfo"} {
		_, err = call(m, AddrCipherRegistry, creator, nil, method, unknown)
		require.ErrorIs(t, err, ErrInvalidInput, method)
	}

	// Corrupted metadata or length fails closed.
	id := PubKeyID(wots, mockKey(32, 2))
	m.SetState(AddrCipherRegistry, keyPubKeyData(id), EncodeUint64(31))
	_, err = call(m, AddrCipherRegistry, creator, nil, "getPubKey", id)
	require.ErrorIs(t, err, ErrInvalidInput)
}

func TestVerifyByKeyId(t *testing.T) {
	m := newMemory()
	wots := register(t, m, "wots_sha256", Signature)
	d := sha256.Sum256([]byte("pubkey-cache message"))

	// Native SLH-DSA-SHA2-192s key.
	key, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x33}, 72))
	require.NoError(t, err)
	slhPK := key.PublicKey().Bytes()
	slhSig, err := key.SignDeterministic(nil, d[:])
	require.NoError(t, err)
	slhID := common.BytesToHash(mustCall(t, m, AddrCipherRegistry, creator, nil, "registerPubKey", SchemeSLHDSA192s, slhPK))
	require.Equal(t, PubKeyID(SchemeSLHDSA192s, slhPK), slhID)

	// RV64IM WOTS key.
	sk, wpk := wotsKeygen(d)
	wotsSig := wotsSign(sk, d)
	wotsID := common.BytesToHash(mustCall(t, m, AddrCipherRegistry, creator, nil, "registerPubKey", wots, wpk[:]))

	pq := &PQVerifier{Backend: m}
	for _, tc := range []struct {
		name   string
		sid    uint16
		id     common.Hash
		pk     []byte
		sig    []byte
		verify uint64
	}{
		{"native slh-dsa", SchemeSLHDSA192s, slhID, slhPK, slhSig, NativeGasSLHDSA192s},
		{"rv64im wots", wots, wotsID, wpk[:], wotsSig, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := mustCall(t, m, AddrCipherRegistry, attacker, nil, "verifyByKeyId", tc.id, d, tc.sig)
			require.True(t, unpackBool(t, "verifyByKeyId", out))

			// Equivalent to the inline PQVerifier path on the same (scheme, key, digest, sig).
			inline, err := PackPQInput(tc.sid, tc.pk, d[:], tc.sig)
			require.NoError(t, err)
			pqOut, err := pq.Run(inline)
			require.NoError(t, err)
			require.Equal(t, byte(1), pqOut[31])

			gas, input := registryGas(t, m, CallContext{ReadOnly: true}, "verifyByKeyId", tc.id, d, tc.sig)
			base := basePrecompileGas(true, len(input)) + PubKeyLoadGas(len(tc.pk))
			require.Greater(t, gas, base)
			if tc.verify != 0 {
				require.Equal(t, base+tc.verify, gas)
			}

			// Invalid signature returns false without reverting.
			bad := bytes.Clone(tc.sig)
			bad[len(bad)/2] ^= 0x01
			out = mustCall(t, m, AddrCipherRegistry, attacker, nil, "verifyByKeyId", tc.id, d, bad)
			require.False(t, unpackBool(t, "verifyByKeyId", out))
			// Wrong digest returns false.
			other := sha256.Sum256([]byte("other"))
			out = mustCall(t, m, AddrCipherRegistry, attacker, nil, "verifyByKeyId", tc.id, other, tc.sig)
			require.False(t, unpackBool(t, "verifyByKeyId", out))
		})
	}

	// Unknown keyId reverts.
	_, err = call(m, AddrCipherRegistry, attacker, nil, "verifyByKeyId", PubKeyID(wots, mockKey(32, 1)), d, wotsSig)
	require.ErrorIs(t, err, ErrInvalidInput)
	// Wrong scheme: a signature of another scheme fails the bound scheme's length rules.
	_, err = call(m, AddrCipherRegistry, attacker, nil, "verifyByKeyId", wotsID, d, slhSig)
	require.ErrorIs(t, err, ErrInvalidInput)
	_, err = call(m, AddrCipherRegistry, attacker, nil, "verifyByKeyId", slhID, d, wotsSig)
	require.Error(t, err)
	// Same key bytes under another scheme is a different, unregistered keyId.
	require.NotEqual(t, wotsID, PubKeyID(SchemeSLHDSA192s, wpk[:]))
	// Empty signature reverts.
	_, err = call(m, AddrCipherRegistry, attacker, nil, "verifyByKeyId", wotsID, d, []byte{})
	require.ErrorIs(t, err, ErrInvalidInput)

	// Budget is debited once across RequiredGas + Run (transcript replay).
	budget := NewSandboxBudget(10_000_000)
	ctx := CallContext{To: AddrCipherRegistry, ReadOnly: true, HasGasLimit: true, GasLimit: 1_000_000, Budget: budget, CallGuard: &SandboxCallGuard{}}
	input, err := PackRegistryCall("verifyByKeyId", slhID, d, slhSig)
	require.NoError(t, err)
	reg := &CipherRegistry{Backend: m, Context: ctx}
	need := reg.RequiredGas(input)
	require.LessOrEqual(t, need, ctx.GasLimit)
	out, err := reg.Run(input)
	require.NoError(t, err)
	require.True(t, unpackBool(t, "verifyByKeyId", out))
	require.Equal(t, NativeGasSLHDSA192s, budget.Used())
	require.Equal(t, uint64(1), ctx.CallGuard.replayHits.Load())

	// A call gas limit below base + load + verify is reported as exhausted.
	low := CallContext{To: AddrCipherRegistry, ReadOnly: true, HasGasLimit: true, GasLimit: need - 1, CallGuard: &SandboxCallGuard{}}
	require.Greater(t, (&CipherRegistry{Backend: m, Context: low}).RequiredGas(input), low.GasLimit)
	_, err = (&CipherRegistry{Backend: m, Context: low}).Run(input)
	require.ErrorIs(t, err, rv64im.ErrOutOfGas)

	// Quarantine of the bound scheme disables cached-key verification but keeps the entry readable.
	require.NoError(t, MarkSchemeBrokenAndQuarantine(m, wots, attacker))
	_, err = call(m, AddrCipherRegistry, attacker, nil, "verifyByKeyId", wotsID, d, wotsSig)
	require.ErrorIs(t, err, ErrInvalidInput)
	gotSID, gotPK := unpackPubKey(t, mustCall(t, m, AddrCipherRegistry, attacker, nil, "getPubKey", wotsID))
	require.Equal(t, wots, gotSID)
	require.Equal(t, wpk[:], gotPK)
}
