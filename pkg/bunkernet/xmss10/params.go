// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package xmss implements the SHA-256/192 XMSS parameter sets from NIST
// SP 800-208 and RFC 8391, including XMSS-SHA2_16_192 for IIP-66.
//
// Signers are RAM-only and must not be copied. Never recreate a signer using
// previously used seeds: doing so resets its index and can reuse a one-time key.
// The caller must arrange a fresh key after restart and prevent seed reuse
// across processes. This package does not implement persistent state management
// or claim NIST SP 800-208 hardware-module compliance.
package xmss10

import "errors"

const (
	N                           = 24
	W                           = 16
	Len1                        = 48
	Len2                        = 3
	Len                         = Len1 + Len2
	OID_XMSS_SHA2_10_192 uint32 = 0x0000000D
	OID_XMSS_SHA2_16_192 uint32 = 0x0000000E
	PubKeySize                  = 4 + 2*N
	SigSize                     = 4 + N + Len*N + 16*N
	SigSizeH10                  = 4 + N + Len*N + 10*N
)

var (
	ErrInvalidParameters = errors.New("xmss: invalid parameters")
	ErrInvalidPublicKey  = errors.New("xmss: invalid public key")
	ErrClosed            = errors.New("xmss: signer closed")
	ErrIndexOutOfRange   = errors.New("xmss: leaf index out of range")
	ErrIndexUsed         = errors.New("xmss: leaf index already passed")
	ErrSelfVerify        = errors.New("xmss: signature self-verification failed; signer retired")
)

func heightForOID(oid uint32) uint32 {
	switch oid {
	case OID_XMSS_SHA2_10_192:
		return 10
	case OID_XMSS_SHA2_16_192:
		return 16
	}
	return 0
}
func oidForHeight(h uint32) uint32 {
	switch h {
	case 10:
		return OID_XMSS_SHA2_10_192
	case 16:
		return OID_XMSS_SHA2_16_192
	}
	return 0
}
func signatureSize(h uint32) int { return 4 + N + Len*N + int(h)*N }
