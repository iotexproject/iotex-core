// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"sync/atomic"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
)

var _secp256k1PubKeyType = func() reflect.Type {
	var raw [65]byte
	raw[0] = 0x04
	pk, err := crypto.BytesToPublicKey(raw[:])
	if err != nil {
		return nil
	}
	return reflect.TypeOf(pk)
}()

func isNativeSecp256k1PubKey(pk crypto.PublicKey) bool {
	return _secp256k1PubKeyType != nil && reflect.TypeOf(pk) == _secp256k1PubKeyType
}

const (
	// Direct-mapped lock-free tables (power of 2).
	// 32768 recovery entries (~5.4 MiB max) cover active mempool + in-flight blocks;
	// 16384 signed-hash entries (~2.8 MiB max) shortcut VerifySignature after loadProto.
	_secp256k1RecoveryCacheSize = 32768
	_ethSigCacheSize            = 16384
)

// secp256k1HalfN is floor(N / 2) for secp256k1's curve order N:
// N     = 0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141
// N / 2 = 0x7FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF5D576E7357A4501DDFE92F46681B20A0
var secp256k1HalfN = [32]byte{
	0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	0x5d, 0x57, 0x6e, 0x73, 0x57, 0xa4, 0x50, 0x1d,
	0xdf, 0xe9, 0x2f, 0x46, 0x68, 0x1b, 0x20, 0xa0,
}

var zeroScalar32 [32]byte

type verifiedSecp256k1Entry struct {
	msgHash [32]byte
	pubKey  [65]byte
	sig     [65]byte
}

type verifiedEthSigEntry struct {
	signedHash hash.Hash256
	evmID      uint32
	encoding   iotextypes.Encoding
	pubKey     [65]byte
	sig        [65]byte
}

var (
	secp256k1RecoveryCache [_secp256k1RecoveryCacheSize]atomic.Pointer[verifiedSecp256k1Entry]
	ethSigCache            [_ethSigCacheSize]atomic.Pointer[verifiedEthSigEntry]
)

func canonicalSecp256k1V(v byte) bool {
	if v >= 27 {
		v -= 27
	}
	return v == 0 || v == 1
}

func isLowSecp256k1S(s []byte) bool {
	if len(s) != 32 {
		return false
	}
	if bytes.Equal(s, zeroScalar32[:]) {
		return false
	}
	return bytes.Compare(s, secp256k1HalfN[:]) <= 0
}

func isCanonicalSecp256k1KeyAndSig(pubKey, sig []byte) bool {
	return len(pubKey) == 65 && pubKey[0] == 0x04 &&
		len(sig) == 65 &&
		canonicalSecp256k1V(sig[64]) &&
		isLowSecp256k1S(sig[32:64])
}

func secp256k1RecoverySlot(msgHash []byte) uint64 {
	return binary.LittleEndian.Uint64(msgHash[:8]) & (_secp256k1RecoveryCacheSize - 1)
}

func ethSigCacheSlot(signedHash hash.Hash256) uint64 {
	return binary.LittleEndian.Uint64(signedHash[:8]) & (_ethSigCacheSize - 1)
}

// lookupRecoveredSecp256k1 returns the cached uncompressed secp256k1 public key
// previously recovered from (msgHash, sig).
func lookupRecoveredSecp256k1(msgHash, sig []byte) (crypto.PublicKey, bool) {
	if len(msgHash) != 32 || len(sig) != 65 {
		return nil, false
	}
	e := secp256k1RecoveryCache[secp256k1RecoverySlot(msgHash)].Load()
	if e == nil {
		return nil, false
	}
	if !bytes.Equal(e.msgHash[:], msgHash) || !bytes.Equal(e.sig[:], sig) {
		return nil, false
	}
	raw := make([]byte, 65)
	copy(raw, e.pubKey[:])
	pk, err := crypto.BytesToPublicKey(raw)
	if err != nil {
		return nil, false
	}
	return pk, true
}

// hasVerifiedSecp256k1Recovery reports whether (msgHash, sig) already passed
// secp256k1 RecoverPubkey == pubKey with canonical V and low-S (making it
// equivalent to both RecoverPubkey equality and secp256k1 Verify).
func hasVerifiedSecp256k1Recovery(msgHash, pubKey, sig []byte) bool {
	if len(msgHash) != 32 || len(pubKey) != 65 || len(sig) != 65 {
		return false
	}
	e := secp256k1RecoveryCache[secp256k1RecoverySlot(msgHash)].Load()
	if e == nil {
		return false
	}
	return bytes.Equal(e.msgHash[:], msgHash) &&
		bytes.Equal(e.pubKey[:], pubKey) &&
		bytes.Equal(e.sig[:], sig)
}

// putVerifiedSecp256k1Recovery records a (msgHash, pubKey, sig) triple that
// passed crypto.RecoverPubkey(msgHash, sig) == pubKey AND has uncompressed
// secp256k1 key, canonical V ({0,1,27,28}), and low-S (1 <= s <= N/2).
// Because those checks are strictly stronger than secp256k1PubKey.Verify,
// cached entries safely satisfy both RecoverPubkey and VerifySignature callers.
func putVerifiedSecp256k1Recovery(msgHash, pubKey, sig []byte) {
	if len(msgHash) != 32 || !isCanonicalSecp256k1KeyAndSig(pubKey, sig) {
		return
	}
	e := &verifiedSecp256k1Entry{}
	copy(e.msgHash[:], msgHash)
	copy(e.pubKey[:], pubKey)
	copy(e.sig[:], sig)
	secp256k1RecoveryCache[secp256k1RecoverySlot(msgHash)].Store(e)
}

// hasVerifiedEthSig reports whether (signedHash, encoding, evmID, pubKey, sig)
// already passed both secp256k1 public-key recovery equality AND canonical V /
// low-S checks (shortcutting VerifySignature without re-running ToEthTx/Keccak).
func hasVerifiedEthSig(signedHash hash.Hash256, encoding iotextypes.Encoding, evmID uint32, pubKey, sig []byte) bool {
	if len(pubKey) != 65 || len(sig) != 65 {
		return false
	}
	e := ethSigCache[ethSigCacheSlot(signedHash)].Load()
	if e == nil {
		return false
	}
	return e.signedHash == signedHash &&
		e.evmID == evmID &&
		e.encoding == encoding &&
		bytes.Equal(e.pubKey[:], pubKey) &&
		bytes.Equal(e.sig[:], sig)
}

// putVerifiedEthSig records an Ethereum-encoded signature that passed
// RecoverPubkey(rawHash, sig) == pubKey AND has canonical V and low-S.
func putVerifiedEthSig(signedHash hash.Hash256, encoding iotextypes.Encoding, evmID uint32, pubKey, sig []byte) {
	if !isCanonicalSecp256k1KeyAndSig(pubKey, sig) {
		return
	}
	e := &verifiedEthSigEntry{
		signedHash: signedHash,
		evmID:      evmID,
		encoding:   encoding,
	}
	copy(e.pubKey[:], pubKey)
	copy(e.sig[:], sig)
	ethSigCache[ethSigCacheSlot(signedHash)].Store(e)
}

// ResetSigCaches clears process-wide verified signature caches. Intended for
// cold-cache benchmarks and tests only.
func ResetSigCaches() {
	for i := range secp256k1RecoveryCache {
		secp256k1RecoveryCache[i].Store(nil)
	}
	for i := range ethSigCache {
		ethSigCache[i].Store(nil)
	}
}
