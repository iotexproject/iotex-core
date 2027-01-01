// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/ethereum/go-ethereum/common"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// IIP-64 §3: the unified post-quantum signature verification precompile.
//
// Calldata is the packed version 0x02 frame (all integers big-endian):
//
//	[0 : 1]                  version  uint8, MUST equal 0x02
//	[1 : 3]                  algID    uint16 (IIP-64 §2.2)
//	[3 : 4]                  ctxLen   uint8, 0 <= C <= 255
//	[4 : 4+C]                ctx      FIPS 204 / FIPS 205 context string
//	[4+C : 6+C]              pkLen    uint16
//	[6+C : 6+C+P]            pk
//	[6+C+P : 10+C+P]         msgLen   uint32, 1 <= M <= 65,536
//	[10+C+P : 10+C+P+M]      msg
//	[10+C+P+M : 14+C+P+M]    sigLen   uint32
//	[14+C+P+M : 14+C+P+M+S]  sig
//
// and len(calldata) MUST equal 14 + C + P + M + S.
//
// Output (§3.3): a valid signature returns the 32-byte word 1; a well-formed
// frame whose signature does not verify returns the 32-byte word 0. Any
// malformed or disallowed frame makes Run return an error, so the call
// fails and the caller never sees a 0 or 1 word for it.

// PQVerifierPrecompileAddr is the address of the IIP-64 post-quantum
// signature verification precompile (0x64000B). It is an active precompile
// only when FeatureCtx.EnablePQVerifierPrecompile is set.
var PQVerifierPrecompileAddr = common.HexToAddress("0x000000000000000000000000000000000064000B")

const (
	// PQVerifierFrameVersion is the only accepted frame version.
	PQVerifierFrameVersion = 0x02
	// PQVerifierMaxMsgBytes is MAX_MSG_BYTES, the largest accepted msgLen.
	PQVerifierMaxMsgBytes = 65536
	// PQVerifierWordGas is the per-32-byte-word message charge.
	PQVerifierWordGas = 6
	// PQVerifierMalformedInputGas is what RequiredGas charges for a frame
	// that Run rejects. It equals the cheapest baseVerifyGas, so rejecting a
	// frame never costs less than verifying the cheapest valid one. A
	// rejected call fails and burns all gas forwarded to it anyway; this
	// value only fixes where the out-of-gas boundary lies.
	PQVerifierMalformedInputGas = 2700

	// pqVerifierFixedSize is the frame size without the four variable
	// fields: version(1) + algID(2) + ctxLen(1) + pkLen(2) + msgLen(4) + sigLen(4).
	pqVerifierFixedSize = 14
)

// Errors returned by the precompile for malformed or disallowed frames.
// Returned errors wrap one of these; test with errors.Is.
var (
	// ErrPQVerifierMalformedInput is returned for a frame that violates the
	// version 0x02 layout or length rules.
	ErrPQVerifierMalformedInput = errors.New("pqverifier: malformed input")
	// ErrPQVerifierDisallowedAlg is returned for an algorithm ID that is not
	// active in the precompile: 0x0000, reserved, consensus-only, BunkerNet
	// arena, or unknown.
	ErrPQVerifierDisallowedAlg = errors.New("pqverifier: disallowed algorithm")
)

var (
	pqVerifierTrue  = common.LeftPadBytes([]byte{1}, 32)
	pqVerifierFalse = make([]byte, 32)
)

// pqScheme is an algorithm active in the precompile. verify is only called
// with pk and sig of exactly pkSize and sigSize bytes, a ctx of at most 255
// bytes and a msg of 1..PQVerifierMaxMsgBytes bytes. It returns whether the
// signature is valid, or an error if the verifier failed for a reason other
// than an invalid signature.
type pqScheme struct {
	algID   uint16
	name    string
	pkSize  uint64
	sigSize uint64
	baseGas uint64
	verify  func(pk, msg, ctx, sig []byte) (bool, error)
}

// The active IIP-64 §2.2 table with the provisional §3.4 gas schedule.
// ML-DSA-65 and SLH-DSA-SHA2-192s delegate to pkg/pqcrypto, the verifier
// shared with the native IIP-65 / IIP-66 handlers; the remaining schemes
// call the same pure-Go circl implementations directly.
var (
	pqMLDSA44 = &pqScheme{
		algID: 0x0001, name: "ML-DSA-44", pkSize: 1312, sigSize: 2420, baseGas: 2700,
		verify: verifyMLDSA44,
	}
	pqMLDSA65 = &pqScheme{
		algID: pqcrypto.AlgMLDSA65, name: "ML-DSA-65", pkSize: 1952, sigSize: 3309, baseGas: 4500,
		verify: pqcryptoVerifier(pqcrypto.AlgMLDSA65),
	}
	pqMLDSA87 = &pqScheme{
		algID: 0x0003, name: "ML-DSA-87", pkSize: 2592, sigSize: 4627, baseGas: 6000,
		verify: verifyMLDSA87,
	}
	pqSLHDSASHA2128s = newSLHDSAScheme(0x0010, "SLH-DSA-SHA2-128s", slhdsa.SHA2_128s, 32, 7856, 111000)
	pqSLHDSASHA2128f = newSLHDSAScheme(0x0011, "SLH-DSA-SHA2-128f", slhdsa.SHA2_128f, 32, 17088, 195000)
	pqSLHDSASHA2192s = &pqScheme{
		algID: pqcrypto.AlgSLHDSASHA2192s, name: "SLH-DSA-SHA2-192s", pkSize: 48, sigSize: 16224, baseGas: 255000,
		verify: pqcryptoVerifier(pqcrypto.AlgSLHDSASHA2192s),
	}
	pqSLHDSASHA2192f = newSLHDSAScheme(0x0013, "SLH-DSA-SHA2-192f", slhdsa.SHA2_192f, 48, 35664, 360000)
	pqSLHDSASHA2256s = newSLHDSAScheme(0x0014, "SLH-DSA-SHA2-256s", slhdsa.SHA2_256s, 64, 29792, 420000)
	pqSLHDSASHA2256f = newSLHDSAScheme(0x0015, "SLH-DSA-SHA2-256f", slhdsa.SHA2_256f, 64, 49856, 540000)
)

// lookupPQScheme resolves algID to an active scheme. It is a switch rather
// than a map so that dispatch is explicit and auditable; every ID not listed
// here (0x0000, 0x0016..0x001B, 0x0020..0x0025, 0x0030..0x003F, 0x0080,
// 0x0100..0x7FFF, 0x8000..0xFFFF, ...) is disallowed.
func lookupPQScheme(algID uint16) (*pqScheme, error) {
	switch algID {
	case 0x0001:
		return pqMLDSA44, nil
	case 0x0002:
		return pqMLDSA65, nil
	case 0x0003:
		return pqMLDSA87, nil
	case 0x0010:
		return pqSLHDSASHA2128s, nil
	case 0x0011:
		return pqSLHDSASHA2128f, nil
	case 0x0012:
		return pqSLHDSASHA2192s, nil
	case 0x0013:
		return pqSLHDSASHA2192f, nil
	case 0x0014:
		return pqSLHDSASHA2256s, nil
	case 0x0015:
		return pqSLHDSASHA2256f, nil
	default:
		return nil, fmt.Errorf("%w: 0x%04x", ErrPQVerifierDisallowedAlg, algID)
	}
}

// pqVerifierFrame is a parsed, fully validated version 0x02 frame. The byte
// slices alias the calldata.
type pqVerifierFrame struct {
	scheme *pqScheme
	ctx    []byte
	pk     []byte
	msg    []byte
	sig    []byte
}

// parsePQVerifierFrame validates input against the version 0x02 layout, the
// active algorithm table and the exact key and signature sizes. It never
// panics: every slice is taken only after checking that the remaining input
// covers it, and lengths are carried in uint64, where the largest possible
// sum (14 + 255 + 65,535 + 2 * (2^32 - 1)) cannot overflow.
func parsePQVerifierFrame(input []byte) (*pqVerifierFrame, error) {
	n := uint64(len(input))
	if n < pqVerifierFixedSize {
		return nil, fmt.Errorf("%w: %d bytes, need at least %d", ErrPQVerifierMalformedInput, n, pqVerifierFixedSize)
	}
	if input[0] != PQVerifierFrameVersion {
		return nil, fmt.Errorf("%w: version 0x%02x, want 0x%02x", ErrPQVerifierMalformedInput, input[0], PQVerifierFrameVersion)
	}
	scheme, err := lookupPQScheme(binary.BigEndian.Uint16(input[1:3]))
	if err != nil {
		return nil, err
	}
	// invariant below: off <= n, so n-off never underflows
	off := uint64(4)
	ctxLen := uint64(input[3])
	if n-off < ctxLen+2 {
		return nil, fmt.Errorf("%w: truncated ctx", ErrPQVerifierMalformedInput)
	}
	ctx := input[off : off+ctxLen]
	off += ctxLen
	pkLen := uint64(binary.BigEndian.Uint16(input[off : off+2]))
	off += 2
	if n-off < pkLen+4 {
		return nil, fmt.Errorf("%w: truncated public key", ErrPQVerifierMalformedInput)
	}
	pk := input[off : off+pkLen]
	off += pkLen
	msgLen := uint64(binary.BigEndian.Uint32(input[off : off+4]))
	off += 4
	if msgLen == 0 || msgLen > PQVerifierMaxMsgBytes {
		return nil, fmt.Errorf("%w: msgLen %d outside [1, %d]", ErrPQVerifierMalformedInput, msgLen, PQVerifierMaxMsgBytes)
	}
	if n-off < msgLen+4 {
		return nil, fmt.Errorf("%w: truncated message", ErrPQVerifierMalformedInput)
	}
	msg := input[off : off+msgLen]
	off += msgLen
	sigLen := uint64(binary.BigEndian.Uint32(input[off : off+4]))
	off += 4
	if n-off != sigLen {
		return nil, fmt.Errorf("%w: frame is %d bytes, header declares %d", ErrPQVerifierMalformedInput, n, off+sigLen)
	}
	sig := input[off:]
	if pkLen != scheme.pkSize {
		return nil, fmt.Errorf("%w: %s public key must be %d bytes, got %d", ErrPQVerifierMalformedInput, scheme.name, scheme.pkSize, pkLen)
	}
	if sigLen != scheme.sigSize {
		return nil, fmt.Errorf("%w: %s signature must be %d bytes, got %d", ErrPQVerifierMalformedInput, scheme.name, scheme.sigSize, sigLen)
	}
	return &pqVerifierFrame{scheme: scheme, ctx: ctx, pk: pk, msg: msg, sig: sig}, nil
}

// pqVerifierGas is the §3.4 price of a call that verifies msgLen bytes
// under scheme: baseVerifyGas + 6 * ceil(msgLen / 32). msgLen is at most
// PQVerifierMaxMsgBytes, so the result cannot overflow.
func pqVerifierGas(scheme *pqScheme, msgLen uint64) uint64 {
	return scheme.baseGas + PQVerifierWordGas*((msgLen+31)/32)
}

// pqVerifierPrecompile implements vm.PrecompiledContract for 0x64000B. It
// is stateless and safe for concurrent use.
type pqVerifierPrecompile struct{}

func (pqVerifierPrecompile) Name() string {
	return "PQ_VERIFIER"
}

// RequiredGas returns the §3.4 price for a valid frame, and
// PQVerifierMalformedInputGas for any frame Run rejects. It depends only on
// input and never panics.
func (pqVerifierPrecompile) RequiredGas(input []byte) uint64 {
	frame, err := parsePQVerifierFrame(input)
	if err != nil {
		return PQVerifierMalformedInputGas
	}
	return pqVerifierGas(frame.scheme, uint64(len(frame.msg)))
}

// Run verifies the frame. It returns the 32-byte word 1 for a valid
// signature, the 32-byte word 0 for a well-formed frame whose signature does
// not verify, and an error for a malformed or disallowed frame. The error is
// not vm.ErrExecutionReverted, so, as with any failing precompile, the call
// fails and consumes all gas forwarded to it.
func (pqVerifierPrecompile) Run(input []byte) ([]byte, error) {
	frame, err := parsePQVerifierFrame(input)
	if err != nil {
		return nil, err
	}
	ok, err := frame.scheme.verify(frame.pk, frame.msg, frame.ctx, frame.sig)
	if err != nil {
		return nil, err
	}
	if ok {
		return common.CopyBytes(pqVerifierTrue), nil
	}
	return common.CopyBytes(pqVerifierFalse), nil
}

// pqcryptoVerifier adapts pkg/pqcrypto.Verify: ErrVerifyFailed is an invalid
// signature; any other error cannot occur for a frame that passed
// parsePQVerifierFrame and is surfaced so the call fails closed.
func pqcryptoVerifier(algID uint16) func(pk, msg, ctx, sig []byte) (bool, error) {
	return func(pk, msg, ctx, sig []byte) (bool, error) {
		err := pqcrypto.Verify(algID, pk, msg, ctx, sig)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, pqcrypto.ErrVerifyFailed):
			return false, nil
		default:
			return false, fmt.Errorf("pqverifier: 0x%04x: %w", algID, err)
		}
	}
}

// verifyMLDSA44 verifies a FIPS 204 pure-mode ML-DSA-44 signature. A public
// key that fails to decode cannot have produced the signature, so it is an
// invalid signature rather than a malformed frame, as in pkg/pqcrypto.
func verifyMLDSA44(pub, msg, ctx, sig []byte) (bool, error) {
	var pk mldsa44.PublicKey
	if pk.UnmarshalBinary(pub) != nil {
		return false, nil
	}
	return mldsa44.Verify(&pk, msg, ctx, sig), nil
}

// verifyMLDSA87 verifies a FIPS 204 pure-mode ML-DSA-87 signature.
func verifyMLDSA87(pub, msg, ctx, sig []byte) (bool, error) {
	var pk mldsa87.PublicKey
	if pk.UnmarshalBinary(pub) != nil {
		return false, nil
	}
	return mldsa87.Verify(&pk, msg, ctx, sig), nil
}

// newSLHDSAScheme builds a FIPS 205 pure-mode SLH-DSA scheme for id.
func newSLHDSAScheme(algID uint16, name string, id slhdsa.ID, pkSize, sigSize, baseGas uint64) *pqScheme {
	return &pqScheme{
		algID:   algID,
		name:    name,
		pkSize:  pkSize,
		sigSize: sigSize,
		baseGas: baseGas,
		verify: func(pub, msg, ctx, sig []byte) (bool, error) {
			pk := slhdsa.PublicKey{ID: id}
			if pk.UnmarshalBinary(pub) != nil {
				return false, nil
			}
			return slhdsa.Verify(&pk, slhdsa.NewMessage(msg), sig, ctx), nil
		},
	}
}
