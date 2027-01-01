// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package endorsement

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"sync/atomic"

	"github.com/iotexproject/go-pkgs/crypto"
)

const _endorsementSigCacheSize = 4096 // power of 2; ~680 KiB max

var _secp256k1PubKeyType = func() reflect.Type {
	// Concrete type of go-pkgs/crypto's unexported *secp256k1PubKey.
	// Restricting cache use to this exact type excludes SM2, future PQ keys,
	// and test spy/mock PublicKey wrappers.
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

type verifiedEndorsementSigEntry struct {
	msgHash [32]byte
	pubKey  [65]byte
	sig     [65]byte
}

var endorsementSigCache [_endorsementSigCacheSize]atomic.Pointer[verifiedEndorsementSigEntry]

func endorsementSigSlot(msgHash, pubKey, sig []byte) uint64 {
	// All delegates endorsing the same (blockHash, topic, timestamp) share msgHash,
	// so mix signer pubkey and signature bytes into the slot index to avoid
	// same-round endorsements evicting each other.
	return (binary.LittleEndian.Uint64(msgHash[:8]) ^
		binary.LittleEndian.Uint64(pubKey[1:9]) ^
		binary.LittleEndian.Uint64(sig[:8])) & (_endorsementSigCacheSize - 1)
}

func hasVerifiedEndorsementSig(msgHash, pubKey, sig []byte) bool {
	if len(msgHash) != 32 || len(pubKey) != 65 || len(sig) != 65 {
		return false
	}
	e := endorsementSigCache[endorsementSigSlot(msgHash, pubKey, sig)].Load()
	if e == nil {
		return false
	}
	return bytes.Equal(e.msgHash[:], msgHash) &&
		bytes.Equal(e.pubKey[:], pubKey) &&
		bytes.Equal(e.sig[:], sig)
}

// putVerifiedEndorsementSig records a (msgHash, pubKey, sig) triple that already
// passed en.endorser.Verify(msgHash, sig). Only uncompressed 65-byte secp256k1
// keys and 65-byte signatures are cached.
func putVerifiedEndorsementSig(msgHash, pubKey, sig []byte) {
	if len(msgHash) != 32 || len(pubKey) != 65 || pubKey[0] != 0x04 || len(sig) != 65 {
		return
	}
	e := &verifiedEndorsementSigEntry{}
	copy(e.msgHash[:], msgHash)
	copy(e.pubKey[:], pubKey)
	copy(e.sig[:], sig)
	endorsementSigCache[endorsementSigSlot(msgHash, pubKey, sig)].Store(e)
}

// resetEndorsementSigCache clears the endorsement signature cache (tests only).
func resetEndorsementSigCache() {
	for i := range endorsementSigCache {
		endorsementSigCache[i].Store(nil)
	}
}
