// SPDX-License-Identifier: Apache-2.0
pragma solidity 0.8.28;

/// @title PQProofVerifierAdapter
/// @notice Minimal, non-upgradeable EIP-8141 pure-context PROOF-frame verifier
/// contract bridging EIP-8141 PROOF frames to IoTeX's stateless PQVerifier
/// precompile (0x64000B, version 0x02).
///
/// Pinned upstream baseline:
///   ethereum/go-ethereum#36378 (hegota-devnet-0 commit 189a6185d5265d5ee1d0132b29c7cdd86df3cfe2)
///   (IoTeX Atlantic development baseline; fixed 64-byte claim key(32)||msg(32)).
///
/// EIP-8141 pure-context compliance:
/// - Contains NO forbidden context/state/call opcodes (no ADDRESS, CALLER,
///   ORIGIN, GASPRICE, EXTCODE*, BLOCKHASH..SLOTNUM, SLOAD, TLOAD, CALL,
///   CALLCODE, DELEGATECALL, CREATE*).
/// - Validates exact FIPS 204/205 (algID, pkLen, sigLen) BEFORE invoking
///   STATICCALL to 0x64000B so unknown algIDs or wrong-length payloads fail
///   cheaply without burning forwarded gas.
///
/// Wire format (EIP-8141 hegota-devnet-0 64-byte claim || proof):
///   [0 : 32]                     key      = keccak256(uint16_be(algID) || keccak256(pk))
///   [32 : 64]                    msg      = 32-byte resolved EIP-8141 sig_hash
///   [64 : 66]                    algID    (uint16_be)
///   [66 : 68]                    pkLen    (uint16_be)
///   [68 : 68+pkLen]              pk
///   [68+pkLen : 72+pkLen]        sigLen   (uint32_be)
///   [72+pkLen : 72+pkLen+sigLen] sig
///
/// Reverts on any malformed input, unknown algID, wrong key/sig length, key
/// mismatch, or invalid signature. Returns empty output on valid signature.
contract PQProofVerifierAdapter {
    // Fixed FIPS 204/205 pure-mode context string: "IoTeX-PQ-FrameTx-v1" (19 bytes).
    // Hex: 496f5465582d50512d4672616d6554782d7631
    fallback() external payable {
        assembly {
            let cdLen := calldatasize()
            // Minimum length: 32 (key) + 32 (msg) + 2 (algID) + 2 (pkLen) + 4 (sigLen) = 72
            if lt(cdLen, 72) {
                revert(0, 0)
            }

            let claimedKey := calldataload(0)
            // EIP-8141 requires non-zero claim key
            if iszero(claimedKey) {
                revert(0, 0)
            }

            let resolvedMsg := calldataload(32)
            let algAndPkLen := shr(224, calldataload(64))
            let algID := shr(16, algAndPkLen)
            let pkLen := and(algAndPkLen, 0xffff)

            // Pre-validate exact (algID, pkLen, sigLen) before touching 0x64000B
            // to prevent wrong-length payloads from burning forwarded gas.
            let wantPk := 0
            let wantSig := 0
            switch algID
            case 0x0001 { wantPk := 1312 wantSig := 2420 }
            case 0x0002 { wantPk := 1952 wantSig := 3309 }
            case 0x0003 { wantPk := 2592 wantSig := 4627 }
            case 0x0010 { wantPk := 32 wantSig := 7856 }
            case 0x0011 { wantPk := 32 wantSig := 17088 }
            case 0x0012 { wantPk := 48 wantSig := 16224 }
            case 0x0013 { wantPk := 48 wantSig := 35664 }
            case 0x0014 { wantPk := 64 wantSig := 29792 }
            case 0x0015 { wantPk := 64 wantSig := 49856 }
            default { revert(0, 0) }

            if iszero(eq(pkLen, wantPk)) {
                revert(0, 0)
            }

            let sigLenOffset := add(68, pkLen)
            if lt(cdLen, add(sigLenOffset, 4)) {
                revert(0, 0)
            }

            let sigLen := shr(224, calldataload(sigLenOffset))
            if iszero(eq(sigLen, wantSig)) {
                revert(0, 0)
            }
            let sigOffset := add(sigLenOffset, 4)
            // Exact length invariant (no truncation or trailing bytes)
            if iszero(eq(cdLen, add(sigOffset, sigLen))) {
                revert(0, 0)
            }

            // Copy pk into scratch memory to compute keccak256(pk), then verify
            // keccak256(uint16_be(algID) || keccak256(pk)) == claimedKey.
            let mem := 0x80
            calldatacopy(mem, 68, pkLen)
            let pkHash := keccak256(mem, pkLen)

            mstore(0x00, shl(240, algID))
            mstore(0x02, pkHash)
            let derivedKey := keccak256(0x00, 34)
            if iszero(eq(derivedKey, claimedKey)) {
                revert(0, 0)
            }

            // Assemble 0x64000B version 0x02 input frame at mem:
            //   [0 : 1]                 version = 0x02
            //   [1 : 3]                 algID (uint16_be)
            //   [3 : 4]                 ctxLen = 19 (0x13)
            //   [4 : 23]                "IoTeX-PQ-FrameTx-v1"
            //   [23 : 25]               pkLen (uint16_be)
            //   [25 : 25+pkLen]         pk
            //   [25+pkLen : 29+pkLen]   msgLen = 32 (uint32_be)
            //   [29+pkLen : 61+pkLen]   resolvedMsg (32 bytes)
            //   [61+pkLen : 65+pkLen]   sigLen (uint32_be)
            //   [65+pkLen : 65+pkLen+sigLen] sig
            let p := mem
            let word0 := or(
                shl(248, 0x02),
                or(
                    shl(232, algID),
                    or(
                        shl(224, 0x13),
                        or(
                            shl(72, 0x496f5465582d50512d4672616d6554782d7631),
                            shl(56, pkLen)
                        )
                    )
                )
            )
            mstore(p, word0)
            let pkDst := add(p, 25)
            calldatacopy(pkDst, 68, pkLen)

            let msgLenDst := add(pkDst, pkLen)
            mstore(msgLenDst, shl(224, 32))
            mstore(add(msgLenDst, 4), resolvedMsg)
            mstore(add(msgLenDst, 36), shl(224, sigLen))
            calldatacopy(add(msgLenDst, 40), sigOffset, sigLen)

            let frameLen := add(add(65, pkLen), sigLen)
            let ok := staticcall(gas(), 0x64000B, p, frameLen, 0x00, 32)
            if iszero(ok) {
                revert(0, 0)
            }
            if iszero(eq(returndatasize(), 32)) {
                revert(0, 0)
            }
            if iszero(eq(mload(0x00), 1)) {
                revert(0, 0)
            }
            return(0, 0)
        }
    }
}
