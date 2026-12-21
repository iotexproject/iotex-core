// SPDX-License-Identifier: Apache-2.0
pragma solidity 0.8.28;

/// @title PQProofVerifierAdapter
/// @notice Minimal, non-upgradeable EIP-8141 pure-context PROOF-frame verifier
/// contract bridging EIP-8141 PROOF frames to IoTeX's stateless PQVerifier
/// precompile (0x64000B, version 0x02).
///
/// EIP-8141 pure-context compliance:
/// - Contains NO forbidden context/state/call opcodes (no ADDRESS, CALLER,
///   ORIGIN, GASPRICE, EXTCODE*, BLOCKHASH..SLOTNUM, SLOAD, TLOAD, CALL,
///   CALLCODE, DELEGATECALL, CREATE*).
/// - Only reads calldata, performs pure keccak256/memory operations, and
///   STATICCALLs active stateless precompile 0x64000B.
///
/// Wire format (IIP-64 §4.1, resolved_claim || proof):
///   [0 : 1]                     k        = 32 (uint8)
///   [1 : 2]                     m        = 32 (uint8)
///   [2 : 34]                    key      = keccak256(uint16_be(algID) || keccak256(pk))
///   [34 : 66]                   msg      = 32-byte resolved EIP-8141 sig_hash
///   [66 : 68]                   algID    (uint16_be)
///   [68 : 70]                   pkLen    (uint16_be)
///   [70 : 70+pkLen]             pk
///   [70+pkLen : 74+pkLen]       sigLen   (uint32_be)
///   [74+pkLen : 74+pkLen+sigLen] sig
///
/// Reverts on any malformed input, key mismatch, or invalid signature.
/// Returns empty output on valid signature (claim holds).
contract PQProofVerifierAdapter {
    // Fixed FIPS 204/205 pure-mode context string: "IoTeX-PQ-FrameTx-v1" (19 bytes).
    // Hex: 496f5465582d50512d4672616d6554782d7631
    fallback() external payable {
        assembly {
            let cdLen := calldatasize()
            // Minimum length: 2 (k,m) + 32 (key) + 32 (msg) + 2 (algID) + 2 (pkLen) + 4 (sigLen) = 74
            if lt(cdLen, 74) {
                revert(0, 0)
            }

            let header := calldataload(0)
            // k == 32 && m == 32 -> top 2 bytes must be 0x2020
            if iszero(eq(shr(240, header), 0x2020)) {
                revert(0, 0)
            }

            let claimedKey := calldataload(2)
            // EIP-8141 requires non-zero claim key
            if iszero(claimedKey) {
                revert(0, 0)
            }

            let resolvedMsg := calldataload(34)
            let algAndPkLen := shr(224, calldataload(66))
            let algID := shr(16, algAndPkLen)
            let pkLen := and(algAndPkLen, 0xffff)

            let sigLenOffset := add(70, pkLen)
            if lt(cdLen, add(sigLenOffset, 4)) {
                revert(0, 0)
            }

            let sigLen := shr(224, calldataload(sigLenOffset))
            let sigOffset := add(sigLenOffset, 4)
            // Exact length invariant (no truncation or trailing bytes)
            if iszero(eq(cdLen, add(sigOffset, sigLen))) {
                revert(0, 0)
            }

            // Copy pk into scratch memory to compute keccak256(pk), then verify
            // keccak256(uint16_be(algID) || keccak256(pk)) == claimedKey.
            let mem := 0x80
            calldatacopy(mem, 70, pkLen)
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
            // 0x02 (1B) | algID (2B) | 0x13 (1B) | "IoTeX-PQ-FrameTx-v1" (19B) | pkLen (2B) = 25 bytes
            // Pack into first 32-byte word (left-aligned)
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
            calldatacopy(pkDst, 70, pkLen)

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
