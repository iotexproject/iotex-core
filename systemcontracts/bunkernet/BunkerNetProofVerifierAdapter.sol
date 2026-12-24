// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.28;

/// @title BunkerNetProofVerifierAdapter
/// @notice EIP-8141 PROOF-frame verifier adapter strictly for BunkerNet Hub and Subnets
///         (gated behind BunkerNetBlockHeight; never deployed on Mainnet Atlantic).
///         Bridges Hegota Type 0x06 PROOF claims into the unified 0x64000B PQVerifier:
///         - Governed NIST schemes (0x0001..0x7FFF): stateless, pure native FIPS 204/205 path.
///         - Permissionless BunkerNet Arena schemes (0x8000..0xFFFF): experimental path
///           that consults CipherRegistry state (0x670001) inside 0x64000B for module
///           code & live quarantine enforcement (note: arena eligibility is registry-bound).
///
/// Wire format (identical to IoTeX PQProofVerifierAdapter):
///   [0 : 32]                     claimedKey = keccak256(uint16_be(algID) || keccak256(pk))
///   [32 : 64]                    msg        (32-byte digest, resolved EIP-8141 sig_hash)
///   [64 : 66]                    algID      (uint16_be)
///   [66 : 68]                    pkLen      (uint16_be)
///   [68 : 68+pkLen]              pk
///   [68+pkLen : 72+pkLen]        sigLen     (uint32_be)
///   [72+pkLen : 72+pkLen+sigLen] sig
///
/// Fails closed (reverts) on malformed input, key mismatch, inactive/quarantined
/// arena cipher, or invalid signature. Returns empty output on valid signature.
contract BunkerNetProofVerifierAdapter {
    fallback() external payable {
        assembly {
            let n := calldatasize()
            if lt(n, 72) {
                revert(0, 0)
            }
            let claimedKey := calldataload(0)
            if iszero(claimedKey) {
                revert(0, 0)
            }
            let msgHash := calldataload(32)
            let algAndPkLen := shr(224, calldataload(64))
            let algID := shr(16, algAndPkLen)
            let pkLen := and(algAndPkLen, 0xffff)

            if or(iszero(algID), iszero(pkLen)) {
                revert(0, 0)
            }
            let sigLenOffset := add(68, pkLen)
            if lt(n, add(sigLenOffset, 4)) {
                revert(0, 0)
            }
            let sigLen := shr(224, calldataload(sigLenOffset))
            if iszero(sigLen) {
                revert(0, 0)
            }
            let sigOffset := add(sigLenOffset, 4)
            if iszero(eq(n, add(sigOffset, sigLen))) {
                revert(0, 0)
            }

            // Copy pk into scratch memory to compute keccak256(pk).
            let pkPtr := 0x80
            calldatacopy(pkPtr, 68, pkLen)
            let pkHash := keccak256(pkPtr, pkLen)

            // Verify keccak256(uint16_be(algID) || pkHash) == claimedKey.
            mstore(0x00, shl(240, algID))
            mstore(0x02, pkHash)
            let computedKey := keccak256(0x00, 34)
            if iszero(eq(computedKey, claimedKey)) {
                revert(0, 0)
            }

            // Assemble 0x64000B version 0x02 input frame (ctxLen = 0):
            //   [0]              0x02
            //   [1 : 3]          algID (uint16_be)
            //   [3]              ctxLen = 0
            //   [4 : 6]          pkLen (uint16_be)
            //   [6 : 6+P]        pk
            //   [6+P : 10+P]     msgLen = 32 (uint32_be)
            //   [10+P : 42+P]    msgHash (32 bytes)
            //   [42+P : 46+P]    sigLen (uint32_be)
            //   [46+P : 46+P+S]  sig
            let framePtr := add(pkPtr, add(pkLen, 32))
            let word0 := or(
                shl(248, 0x02),
                or(
                    shl(232, algID),
                    shl(208, pkLen)
                )
            )
            mstore(framePtr, word0)
            calldatacopy(add(framePtr, 6), 68, pkLen)

            let msgLenOff := add(framePtr, add(6, pkLen))
            mstore(msgLenOff, shl(224, 32))
            mstore(add(msgLenOff, 4), msgHash)

            let sigLenOff := add(msgLenOff, 36)
            mstore(sigLenOff, shl(224, sigLen))
            calldatacopy(add(sigLenOff, 4), sigOffset, sigLen)

            let frameLen := add(46, add(pkLen, sigLen))
            mstore(0x00, 0)
            let ok := staticcall(gas(), 0x64000B, framePtr, frameLen, 0x00, 32)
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
