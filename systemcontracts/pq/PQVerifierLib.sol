// SPDX-License-Identifier: Apache-2.0
pragma solidity 0.8.28;

/// @title PQVerifierLib
/// @notice Stateless Solidity wrapper for IoTeX's IIP-64 unified post-quantum
/// signature verification precompile at 0x000000000000000000000000000000000064000B
/// (frame version 0x02, FIPS 204 ML-DSA & FIPS 205 SLH-DSA pure-mode contexts).
library PQVerifierLib {
    /// @notice Address of the IIP-64 §3 PQVerifier precompile (0x64000B).
    address internal constant PQ_VERIFIER = 0x000000000000000000000000000000000064000B;

    /// @notice Sole accepted binary frame version for 0x64000B.
    uint8 internal constant FRAME_VERSION = 0x02;

    /// @notice Maximum accepted message length in bytes (IIP-64 §3.1).
    uint32 internal constant MAX_MSG_BYTES = 65536;

    // Canonical IIP-64 §2.2 Mainnet uint16 algorithm IDs.
    uint16 internal constant ALG_ML_DSA_44 = 0x0001;
    uint16 internal constant ALG_ML_DSA_65 = 0x0002;
    uint16 internal constant ALG_ML_DSA_87 = 0x0003;
    uint16 internal constant ALG_SLH_DSA_SHA2_128s = 0x0010;
    uint16 internal constant ALG_SLH_DSA_SHA2_128f = 0x0011;
    uint16 internal constant ALG_SLH_DSA_SHA2_192s = 0x0012;
    uint16 internal constant ALG_SLH_DSA_SHA2_192f = 0x0013;
    uint16 internal constant ALG_SLH_DSA_SHA2_256s = 0x0014;
    uint16 internal constant ALG_SLH_DSA_SHA2_256f = 0x0015;

    error InvalidContextLength();
    error InvalidPublicKeyLength();
    error InvalidMessageLength();
    error InvalidSignatureLength();

    /// @notice Returns exact FIPS 204 / FIPS 205 (pkLen, sigLen) for every
    /// active 0x64000B algorithm ID, or (0, 0) for unsupported IDs.
    /// Checking lengths before STATICCALL prevents wrong-length input from
    /// burning all forwarded gas inside the precompile.
    function expectedLengths(uint16 algID) internal pure returns (uint16 pkLen, uint32 sigLen) {
        if (algID == ALG_ML_DSA_44) return (1312, 2420);
        if (algID == ALG_ML_DSA_65) return (1952, 3309);
        if (algID == ALG_ML_DSA_87) return (2592, 4627);
        if (algID == ALG_SLH_DSA_SHA2_128s) return (32, 7856);
        if (algID == ALG_SLH_DSA_SHA2_128f) return (32, 17088);
        if (algID == ALG_SLH_DSA_SHA2_192s) return (48, 16224);
        if (algID == ALG_SLH_DSA_SHA2_192f) return (48, 35664);
        if (algID == ALG_SLH_DSA_SHA2_256s) return (64, 29792);
        if (algID == ALG_SLH_DSA_SHA2_256f) return (64, 49856);
        return (0, 0);
    }

    /// @notice Returns true iff algID is an active IIP-64 lattice scheme (FIPS 204 ML-DSA).
    function isLatticeScheme(uint16 algID) internal pure returns (bool) {
        return algID == ALG_ML_DSA_44 || algID == ALG_ML_DSA_65 || algID == ALG_ML_DSA_87;
    }

    /// @notice Returns true iff algID is allowed as the lattice leg of a 2-of-2
    /// hybrid bundle per IIP-64 §2.1 (ML-DSA-65 or ML-DSA-87; excludes ML-DSA-44).
    function isHybridLatticeScheme(uint16 algID) internal pure returns (bool) {
        return algID == ALG_ML_DSA_65 || algID == ALG_ML_DSA_87;
    }

    /// @notice Returns true iff algID is an active IIP-64 hash-based scheme (FIPS 205 SLH-DSA).
    function isSLHDSAScheme(uint16 algID) internal pure returns (bool) {
        return algID >= ALG_SLH_DSA_SHA2_128s && algID <= ALG_SLH_DSA_SHA2_256f;
    }

    /// @notice Returns true iff algID is an active 0x64000B verification algorithm.
    function isSupportedScheme(uint16 algID) internal pure returns (bool) {
        return isLatticeScheme(algID) || isSLHDSAScheme(algID);
    }

    /// @notice Returns true iff algID is an active IIP-64 scheme whose single-key
    /// initialization, ERC-1271, upgrade, and rotation all fit within IoTeX's
    /// 48 KiB (49,152 B) execution-data cap.
    /// Excludes SLH-DSA-192f (71.8 KB rotation), 256s (60.0 KB rotation), and
    /// 256f (50.1 KB init) so no registered account can ever become unrotatable.
    function isRotatableAccountScheme(uint16 algID) internal pure returns (bool) {
        return isLatticeScheme(algID) ||
            algID == ALG_SLH_DSA_SHA2_128s ||
            algID == ALG_SLH_DSA_SHA2_128f ||
            algID == ALG_SLH_DSA_SHA2_192s;
    }

    /// @notice Returns true iff algID is a Core Hash Anchor eligible for
    /// 2-of-2 hybrid accounts rotatable within IoTeX's 48 KiB execution-data cap
    /// (SLH-DSA-SHA2-192s: max ML-DSA-87 + SLH-192s rotation = 47,748 B < 49,152 B).
    function isRotatableHashAnchor(uint16 algID) internal pure returns (bool) {
        return algID == ALG_SLH_DSA_SHA2_192s;
    }

    /// @notice Returns true iff algID is a Core Hash Anchor in the 0x64000B registry.
    function isCoreHashAnchor(uint16 algID) internal pure returns (bool) {
        return algID == ALG_SLH_DSA_SHA2_192s || algID == ALG_SLH_DSA_SHA2_256s;
    }

    /// @notice Canonical 32-byte key identifier binding algorithm ID and public key:
    /// keccak256(uint16_be(algID) || keccak256(pk)).
    function keyHash(uint16 algID, bytes memory pk) internal pure returns (bytes32) {
        return keccak256(abi.encodePacked(algID, keccak256(pk)));
    }

    /// @notice Canonical 32-byte key identifier derived directly from stored pkHash:
    /// keccak256(uint16_be(algID) || pkHash).
    function keyHashFromPubKeyHash(uint16 algID, bytes32 pkHash) internal pure returns (bytes32) {
        return keccak256(abi.encodePacked(algID, pkHash));
    }

    /// @notice Canonical 32-byte bundle hash binding primary and secondary keys:
    /// keccak256(uint16_be(id1) || pkHash1 || uint16_be(id2) || pkHash2).
    /// For single-scheme accounts, id2 = 0x0000 and pkHash2 = keccak256("").
    function bundleHash(
        uint16 id1,
        bytes32 pkHash1,
        uint16 id2,
        bytes32 pkHash2
    ) internal pure returns (bytes32) {
        return keccak256(abi.encodePacked(id1, pkHash1, id2, pkHash2));
    }

    /// @notice Encodes a version 0x02 input frame for 0x64000B per IIP-64 §3.1:
    /// version(1) || algID(2) || ctxLen(1) || ctx || pkLen(2) || pk || msgLen(4) || msg || sigLen(4) || sig.
    function encodeFrame(
        uint16 algID,
        bytes memory ctx,
        bytes memory pk,
        bytes memory msgBytes,
        bytes memory sig
    ) internal pure returns (bytes memory) {
        if (ctx.length > type(uint8).max) revert InvalidContextLength();
        if (pk.length > type(uint16).max) revert InvalidPublicKeyLength();
        if (msgBytes.length == 0 || msgBytes.length > MAX_MSG_BYTES) revert InvalidMessageLength();
        if (sig.length > type(uint32).max) revert InvalidSignatureLength();

        return abi.encodePacked(
            FRAME_VERSION,
            algID,
            uint8(ctx.length),
            ctx,
            uint16(pk.length),
            pk,
            uint32(msgBytes.length),
            msgBytes,
            uint32(sig.length),
            sig
        );
    }

    /// @notice Verifies a post-quantum signature via 0x64000B. Fail-closed:
    /// validates exact (pkLen, sigLen) BEFORE invoking STATICCALL so malformed
    /// inputs never burn forwarded gas, then returns true iff STATICCALL
    /// succeeds AND returns the exact 32-byte word 1.
    function verify(
        uint16 algID,
        bytes memory ctx,
        bytes memory pk,
        bytes memory msgBytes,
        bytes memory sig
    ) internal view returns (bool) {
        (uint16 wantPk, uint32 wantSig) = expectedLengths(algID);
        if (
            wantPk == 0 ||
            ctx.length > type(uint8).max ||
            pk.length != wantPk ||
            msgBytes.length == 0 ||
            msgBytes.length > MAX_MSG_BYTES ||
            sig.length != wantSig
        ) {
            return false;
        }
        bytes memory frame = encodeFrame(algID, ctx, pk, msgBytes, sig);
        (bool ok, bytes memory ret) = PQ_VERIFIER.staticcall(frame);
        if (!ok || ret.length != 32) {
            return false;
        }
        uint256 result;
        assembly ("memory-safe") {
            result := mload(add(ret, 32))
        }
        return result == 1;
    }

    /// @notice Convenience overload verifying a 32-byte digest with a FIPS context string.
    function verifyDigest(
        uint16 algID,
        bytes memory ctx,
        bytes memory pk,
        bytes32 digest,
        bytes memory sig
    ) internal view returns (bool) {
        return verify(algID, ctx, pk, abi.encodePacked(digest), sig);
    }
}
