// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package account

import (
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"

	"github.com/ethereum/go-ethereum/crypto"
)

//go:embed testdata/abc.bin
var abcTemplateCode []byte

// ABCTemplateCodeHash is the Keccak-256 codeHash of the checked-in WOTS-w16 abc.bin module.
var ABCTemplateCodeHash = crypto.Keccak256Hash(abcTemplateCode)

// ABCTemplateBytecode returns a copy of the checked-in WOTS-w16 abc.bin module bytes.
func ABCTemplateBytecode() []byte {
	out := make([]byte, len(abcTemplateCode))
	copy(out, abcTemplateCode)
	return out
}

const (
	// ABCPubKeySize is the 32-byte WOTS-w16 root public key size of sdk/bunkernet-supplier-template.
	ABCPubKeySize = 32
	// ABCSigChains is 64 digest nibbles + 3 checksum nibbles = 67 WOTS-w16 chains.
	ABCSigChains = 67
	// ABCSigSize is the 2144-byte (67 * 32) WOTS-w16 signature size of sdk/bunkernet-supplier-template.
	ABCSigSize = ABCSigChains * 32
)

func abcWOTSChain(seed [32]byte, chainIdx, startStep, endStep uint8) [32]byte {
	cur := seed
	for step := startStep; step < endStep; step++ {
		h := sha256.New()
		h.Write([]byte{'A', 'B', 'C', '-', 'W', 'O', 'T', 'S', '-', 'C', 'H', '-', 'v', '1', chainIdx, step})
		h.Write(cur[:])
		copy(cur[:], h.Sum(nil))
	}
	return cur
}

func abcWOTSDigits(digest [32]byte) [ABCSigChains]uint8 {
	var d [ABCSigChains]uint8
	var csum uint32
	for i := 0; i < 32; i++ {
		hi := (digest[i] >> 4) & 0x0f
		lo := digest[i] & 0x0f
		d[2*i] = hi
		d[2*i+1] = lo
		csum += uint32(15-hi) + uint32(15-lo)
	}
	d[64] = uint8((csum >> 8) & 0x0f)
	d[65] = uint8((csum >> 4) & 0x0f)
	d[66] = uint8(csum & 0x0f)
	return d
}

func abcWOTSKeygen(secret []byte) (sk [ABCSigChains][32]byte, pk [ABCPubKeySize]byte) {
	mh := sha256.New()
	mh.Write([]byte("ABC-MASTER-v1"))
	mh.Write(secret)
	var master [32]byte
	copy(master[:], mh.Sum(nil))
	defer clear(master[:])

	pkHasher := sha256.New()
	pkHasher.Write([]byte("ABC-WOTS-PK-v1"))
	for i := 0; i < ABCSigChains; i++ {
		h := sha256.New()
		h.Write([]byte{'A', 'B', 'C', '-', 'W', 'O', 'T', 'S', '-', 'S', 'K', '-', 'v', '1', byte(i)})
		h.Write(master[:])
		copy(sk[i][:], h.Sum(nil))
		tip := abcWOTSChain(sk[i], uint8(i), 0, 15)
		pkHasher.Write(tip[:])
	}
	copy(pk[:], pkHasher.Sum(nil))
	return sk, pk
}

// ABCPublicKey derives the 32-byte WOTS-w16-SHA256 public key root for the supplier template cipher.
func ABCPublicKey(secret []byte) []byte {
	sk, pk := abcWOTSKeygen(secret)
	defer clear(sk[:])
	out := make([]byte, ABCPubKeySize)
	copy(out, pk[:])
	return out
}

// ABCSign signs a 32-byte digest with the WOTS-w16-SHA256 supplier template cipher.
// Security note: WOTS-w16 is a one-time signature; never sign two distinct digests with one secret.
func ABCSign(secret []byte, digest [32]byte) []byte {
	sk, _ := abcWOTSKeygen(secret)
	defer clear(sk[:])
	digits := abcWOTSDigits(digest)
	sig := make([]byte, ABCSigSize)
	for i := 0; i < ABCSigChains; i++ {
		val := abcWOTSChain(sk[i], uint8(i), 0, digits[i])
		copy(sig[i*32:(i+1)*32], val[:])
	}
	return sig
}

// ABCVerifyLocal verifies a WOTS-w16-SHA256 signature locally in Go matching src/main.rs.
func ABCVerifyLocal(pubkey []byte, digest [32]byte, sig []byte) bool {
	if len(pubkey) != ABCPubKeySize || len(sig) != ABCSigSize {
		return false
	}
	digits := abcWOTSDigits(digest)
	pkHasher := sha256.New()
	pkHasher.Write([]byte("ABC-WOTS-PK-v1"))
	var chunk [32]byte
	for i := 0; i < ABCSigChains; i++ {
		copy(chunk[:], sig[i*32:(i+1)*32])
		tip := abcWOTSChain(chunk, uint8(i), digits[i], 15)
		pkHasher.Write(tip[:])
	}
	computed := pkHasher.Sum(nil)
	return subtle.ConstantTimeCompare(pubkey, computed) == 1
}
