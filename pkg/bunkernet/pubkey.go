// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"encoding/binary"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// On-chain PubKey-ID cache (IIP-67 §3.5).
//
// A signature public key is registered once under the content-addressed
// identifier keyId = keccak256(PubKeyDomainTag || uint16_be(schemeId) || pubKey)
// and is thereafter referenced by keyId, so transactions carry only the 32-byte
// keyId and a compact signature instead of the full key. Entries are immutable,
// write-once and never deleted; re-registering an existing keyId is a no-op.
const (
	// PubKeyDomainTag domain-separates cache identifiers. It equals the
	// Solidity abi.encodePacked prefix used by off-chain and contract tooling.
	PubKeyDomainTag = "IOTEX_BUNKERNET_PUBKEY_V1"
	// MaxPubKeyBytes caps a cached key (128 KiB, equal to MAX_MODULE_BYTES).
	MaxPubKeyBytes = 131072
	// GasPubKeyRegisterBase is charged for a fresh registration (new metadata word).
	GasPubKeyRegisterBase uint64 = 20000
	// GasPubKeyStoreByte is charged per stored key byte on fresh registration.
	// It matches the EVM code-deposit price for write-once immutable bytes.
	GasPubKeyStoreByte uint64 = 200
	// GasPubKeyLoadBase is charged once per cache lookup (metadata read).
	GasPubKeyLoadBase uint64 = 2100
	// GasPubKeyLoadWord is charged per 32-byte word of key material loaded.
	GasPubKeyLoadWord uint64 = 100

	pubKeyMetaVersion byte = 1
)

// PubKeyRecord is the metadata of one cached public key.
type PubKeyRecord struct {
	SchemeId        uint16
	Length          uint32
	RegisteredBlock uint64
}

type pendingPubKey struct {
	id  common.Hash
	rec PubKeyRecord
	key []byte
}

// PubKeyID returns the deterministic cache identifier of (schemeId, pubKey).
func PubKeyID(schemeId uint16, pubKey []byte) common.Hash {
	return crypto.Keccak256Hash([]byte(PubKeyDomainTag), u16(schemeId), pubKey)
}

// PubKeyStoreGas is the extra gas of a fresh registerPubKey of n key bytes.
func PubKeyStoreGas(n int) uint64 {
	if n < 0 {
		return ^uint64(0)
	}
	return GasPubKeyRegisterBase + uint64(n)*GasPubKeyStoreByte
}

// PubKeyLoadGas is the extra gas of loading an n-byte cached key.
func PubKeyLoadGas(n int) uint64 {
	if n < 0 {
		return ^uint64(0)
	}
	return GasPubKeyLoadBase + (uint64(n)+31)/32*GasPubKeyLoadWord
}

func keyPubKeyMeta(id common.Hash) common.Hash { return SlotKey([]byte("bn:pk:meta:"), id[:]) }
func keyPubKeyData(id common.Hash) common.Hash { return SlotKey([]byte("bn:pk:data:"), id[:]) }

// Metadata word: version(1) || schemeId(2) || length(4) || registeredBlock(8) || zero(17).
func encodePubKeyMeta(r PubKeyRecord) common.Hash {
	var w common.Hash
	w[0] = pubKeyMetaVersion
	binary.BigEndian.PutUint16(w[1:3], r.SchemeId)
	binary.BigEndian.PutUint32(w[3:7], r.Length)
	binary.BigEndian.PutUint64(w[7:15], r.RegisteredBlock)
	return w
}

func decodePubKeyMeta(w common.Hash) (PubKeyRecord, bool, error) {
	if w == (common.Hash{}) {
		return PubKeyRecord{}, false, nil
	}
	if w[0] != pubKeyMetaVersion || !isZeroBytes(w[15:]) {
		return PubKeyRecord{}, false, ErrInvalidInput
	}
	r := PubKeyRecord{
		SchemeId:        binary.BigEndian.Uint16(w[1:3]),
		Length:          binary.BigEndian.Uint32(w[3:7]),
		RegisteredBlock: binary.BigEndian.Uint64(w[7:15]),
	}
	if r.SchemeId == 0 || r.Length == 0 || r.Length > MaxPubKeyBytes {
		return PubKeyRecord{}, false, ErrInvalidInput
	}
	return r, true, nil
}

// GetPubKeyRecord returns the metadata of keyId and whether it is registered.
func GetPubKeyRecord(s StateBackend, keyId common.Hash) (PubKeyRecord, bool, error) {
	if s == nil {
		return PubKeyRecord{}, false, ErrInvalidInput
	}
	return decodePubKeyMeta(s.GetState(AddrCipherRegistry, keyPubKeyMeta(keyId)))
}

// GetPubKey returns the metadata and key bytes of a registered keyId.
func GetPubKey(s StateBackend, keyId common.Hash) (PubKeyRecord, []byte, error) {
	rec, found, err := GetPubKeyRecord(s, keyId)
	if err != nil {
		return PubKeyRecord{}, nil, err
	}
	if !found {
		return PubKeyRecord{}, nil, ErrInvalidInput
	}
	pk, err := ReadBytes(s, AddrCipherRegistry, keyPubKeyData(keyId), MaxPubKeyBytes)
	if err != nil {
		return PubKeyRecord{}, nil, err
	}
	if uint64(len(pk)) != uint64(rec.Length) {
		return PubKeyRecord{}, nil, ErrInvalidInput
	}
	return rec, pk, nil
}

func pubKeyLoadGasFor(s StateBackend, keyId common.Hash) uint64 {
	rec, found, err := GetPubKeyRecord(s, keyId)
	if err != nil || !found {
		return GasPubKeyLoadBase
	}
	return PubKeyLoadGas(int(rec.Length))
}

func registerPubKeyGas(s StateBackend, schemeId uint16, pk []byte) uint64 {
	if _, found, err := GetPubKeyRecord(s, PubKeyID(schemeId, pk)); err == nil && found {
		return GasPubKeyLoadBase
	}
	return PubKeyStoreGas(len(pk))
}

// validatePubKeyForScheme enforces the scheme record bounds on a key that is
// being cached. Only live (non-quarantined) signature schemes accept keys.
func validatePubKeyForScheme(s *schemeMeta, pk []byte) error {
	if len(pk) == 0 || len(pk) > MaxPubKeyBytes || s == nil || s.Record.Kind != Signature || s.Record.Tier == Tier3Quarantined ||
		uint64(len(pk)) < uint64(s.Record.PubKeyMinBytes) || uint64(len(pk)) > uint64(s.Record.PubKeyMaxBytes) {
		return ErrInvalidInput
	}
	return nil
}

func (t *transition) findPubKey(id common.Hash) (PubKeyRecord, bool, error) {
	for i := range t.pubKeys {
		if t.pubKeys[i].id == id {
			return t.pubKeys[i].rec, true, nil
		}
	}
	return GetPubKeyRecord(t.s, id)
}

// registerPubKey validates and stages (schemeId, pk). It is idempotent.
func (t *transition) registerPubKey(schemeId uint16, pk []byte) (common.Hash, error) {
	if len(pk) == 0 || len(pk) > MaxPubKeyBytes {
		return common.Hash{}, ErrInvalidInput
	}
	s, err := t.findScheme(schemeId)
	if err != nil {
		return common.Hash{}, err
	}
	if err := validatePubKeyForScheme(s, pk); err != nil {
		return common.Hash{}, err
	}
	id := PubKeyID(schemeId, pk)
	rec, found, err := t.findPubKey(id)
	if err != nil {
		return common.Hash{}, err
	}
	if found {
		if rec.SchemeId != schemeId || uint64(rec.Length) != uint64(len(pk)) {
			return common.Hash{}, ErrInvalidInput
		}
		return id, nil
	}
	if t.ctx.Budget != nil && !t.ctx.Budget.TryReservePubKeyBytes(uint64(len(pk))) {
		return common.Hash{}, ErrOutOfBudget
	}
	rec = PubKeyRecord{SchemeId: schemeId, Length: uint32(len(pk)), RegisteredBlock: t.s.BlockNumber()}
	t.pubKeys = append(t.pubKeys, pendingPubKey{id: id, rec: rec, key: bytes.Clone(pk)})
	t.event(AddrCipherRegistry, "PubKeyRegistered(bytes32,uint16,address,uint32)",
		[]common.Hash{id, EncodeUint64(uint64(schemeId)), EncodeAddress(t.ctx.Caller)},
		arguments("uint32"), rec.Length)
	return id, nil
}

func (t *transition) commitPubKeys() {
	for _, p := range t.pubKeys {
		WriteBytes(t.s, AddrCipherRegistry, keyPubKeyData(p.id), p.key)
		t.s.SetState(AddrCipherRegistry, keyPubKeyMeta(p.id), encodePubKeyMeta(p.rec))
	}
}

// verifyByKeyId verifies sig over the 32-byte msg under the cached key keyId
// with exactly the semantics and metering of PQVerifier on the inline key.
func (p *CipherRegistry) verifyByKeyId(lim *execLimiter, keyId common.Hash, msg [32]byte, sig []byte) rv64im.Result {
	rec, pk, err := GetPubKey(p.Backend, keyId)
	if err != nil {
		return rv64im.Result{GasUsed: rv64im.GasBase, Trap: ErrInvalidInput}
	}
	return executeRegisteredVerify(lim, p.Backend, p.IsBunkerNet, p.Cache, rec.SchemeId, pk, msg[:], sig)
}
