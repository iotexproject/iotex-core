// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// SP 800-208 SHA-256/192 and SHAKE256/192 constants shared by both 192-bit
// parameter sets: n = 24, w = 16, len1 = 48, len2 = 3, len = 51.
const (
	n       = 24
	w       = 16
	len1    = 48
	len2    = 3
	wotsLen = len1 + len2

	// padLen is the width of the toByte(X, 4) domain-separation prefix that
	// SP 800-208 uses for its 192-bit parameter sets (RFC 8391 uses n bytes
	// for its own sets).
	padLen = 4
)

// Domain-separation prefixes (RFC 8391 §5.1, SP 800-208 §5).
const (
	padF         = 0
	padH         = 1
	padHashMsg   = 2
	padPRF       = 3
	padPRFKeygen = 4
)

// SP 800-208 OIDs (IANA "XMSS Signatures" registry), encoded as the first
// four bytes, big-endian, of every public key.
const (
	// OIDSHA2_16_192 is the OID of XMSS-SHA2_16_192.
	OIDSHA2_16_192 uint32 = 0x0000000E
	// OIDSHAKE256_16_192 is the OID of XMSS-SHAKE256_16_192 (reserved).
	OIDSHAKE256_16_192 uint32 = 0x00000014
)

// Sizes and limits of the h = 16 parameter sets (IIP-66 §2, §4.2).
const (
	// PublicKeySize is the encoded public key size: OID(4) || root(24) || SEED(24).
	PublicKeySize = 4 + 2*n
	// SignatureSize is the encoded signature size:
	// idx(4) || r(24) || WOTS+ signature(51*24) || authentication path(16*24).
	SignatureSize = 4 + n + wotsLen*n + Height*n
	// Height is the tree height h.
	Height = 16
	// NumLeaves is the number of one-time keys in one tree, 2^16. Leaf
	// indexes are 0 to NumLeaves-1.
	NumLeaves = 1 << Height
	// StandbyThreshold is the leaf index at which IIP-66 §4.2 requires a
	// signer to start generating and certifying a standby tree.
	StandbyThreshold = 60000
	// MaxParallelism is the largest Options.Parallelism accepted by
	// GenerateTreeParallel.
	MaxParallelism = 256
)

// Errors specific to this package. Length, verification and algorithm
// errors use the pkg/pqcrypto sentinels (ErrInvalidPublicKey,
// ErrInvalidSignature, ErrVerifyFailed, ErrUnsupportedAlg). Test with
// errors.Is; returned errors may wrap these with fixed detail, but never
// with input bytes or key material.
var (
	// ErrInvalidOID is returned for a public key whose OID does not match
	// the algorithm ID.
	ErrInvalidOID = errors.New("xmss: public key OID does not match algorithm")
	// ErrInvalidLeafIndex is returned for a signature whose leaf index is
	// outside [0, NumLeaves).
	ErrInvalidLeafIndex = errors.New("xmss: signature leaf index out of range")
	// ErrLeavesExhausted is returned by Sign once every leaf has been reserved.
	ErrLeavesExhausted = errors.New("xmss: all leaves used")
	// ErrKeyDestroyed is returned by Sign after Zeroize or Close.
	ErrKeyDestroyed = errors.New("xmss: private key zeroized")
	// ErrKeyRetired is returned by Sign after a signature failed its
	// verify-before-release check; the tree is retired and zeroized.
	ErrKeyRetired = errors.New("xmss: private key retired after a failed self-check")
	// ErrSelfCheckFailed is returned by the Sign call whose signature did
	// not verify before release (IIP-66 §2). Its leaf is burned.
	ErrSelfCheckFailed = errors.New("xmss: signature failed verify-before-release")
	// ErrInvalidParallelism is returned for Options.Parallelism outside
	// [0, MaxParallelism].
	ErrInvalidParallelism = errors.New("xmss: parallelism out of range")
)

// params is an XMSS parameter set. n, w and len are fixed; the sets this
// package knows differ in tree height and hash function. Only SHA-256/192
// is implemented, and it is called directly (see hash and hashMsg) rather
// than through a function value, which would make every hash input escape
// to the heap. Enabling the reserved SHAKE256 set means adding a hash
// selector there.
type params struct {
	algID uint16
	oid   uint32
	name  string
	h     int
	// standby is the leaf index whose reservation raises the standby signal.
	standby uint64
}

func (p *params) leaves() uint64 { return 1 << uint(p.h) }

func (p *params) sigSize() int { return 4 + n + wotsLen*n + p.h*n }

var (
	sha2_16_192 = &params{
		algID:   pqcrypto.AlgXMSSSHA2_16_192,
		oid:     OIDSHA2_16_192,
		name:    "XMSS-SHA2_16_192",
		h:       Height,
		standby: StandbyThreshold,
	}
	// shake256_16_192 is reserved (IIP-66 §2): the parameters are recorded,
	// but lookup does not return it and no SHAKE256 hashing is wired in.
	shake256_16_192 = &params{
		algID:   pqcrypto.AlgXMSSSHAKE256_16_192,
		oid:     OIDSHAKE256_16_192,
		name:    "XMSS-SHAKE256_16_192",
		h:       Height,
		standby: StandbyThreshold,
	}
)

// Rejection errors are built once, so that no rejection path of Verify
// allocates. They carry only fixed text and parameter-set constants.
var (
	errUnsupportedAlg = fmt.Errorf("%w: not an implemented XMSS parameter set", pqcrypto.ErrUnsupportedAlg)
	errPublicKeySize  = fmt.Errorf("%w: XMSS public key must be %d bytes", pqcrypto.ErrInvalidPublicKey, PublicKeySize)
	errSignatureSize  = fmt.Errorf("%w: XMSS-SHA2_16_192 signature must be %d bytes", pqcrypto.ErrInvalidSignature, SignatureSize)
)

// lookup resolves an implemented parameter set. The error does not echo
// algID: it may come from an untrusted message.
func lookup(algID uint16) (*params, error) {
	switch algID {
	case pqcrypto.AlgXMSSSHA2_16_192:
		return sha2_16_192, nil
	default:
		return nil, errUnsupportedAlg
	}
}

// errSigSize is the wrong-length error for p's signatures.
func (p *params) errSigSize() error {
	if p.sigSize() == SignatureSize {
		return errSignatureSize
	}
	return fmt.Errorf("%w: %s signature must be %d bytes", pqcrypto.ErrInvalidSignature, p.name, p.sigSize())
}

// hash is the fixed-input core hash: SHA-256 truncated to its first n = 24
// bytes (SP 800-208 §5).
func (*params) hash(in []byte) (out [n]byte) {
	sum := sha256.Sum256(in)
	copy(out[:], sum[:n])
	clear(sum[:])
	return out
}

// hashMsg returns a streaming SHA-256 for H_msg, whose input has the
// variable-length message in it.
func (*params) hashMsg() hash.Hash { return sha256.New() }
