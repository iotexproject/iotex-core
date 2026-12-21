// SPDX-License-Identifier: Apache-2.0
pragma solidity 0.8.28;

import "./PQVerifierLib.sol";

/// @title IoTeXPQAccount
/// @notice Canonical, non-upgradeable IIP-64 reference post-quantum smart-account
/// implementation designed for both upgraded same-0x EOAs (via Hegotá EOA lock)
/// and standalone native PQ contract accounts.
///
/// Key properties (IIP-64 §5):
/// - ERC-7201 namespaced storage prevents storage collisions on upgraded EOAs.
/// - Dual deployment model:
///   (a) Singleton implementation (`primary.algID == 0` in constructor, deployable
///       via `CREATE2` at a deterministic address): stays uninitialized for Hegotá
///       EOA code installation (`SETCODEFROM` / `SETSELFDELEGATE` / `EIP-7702`),
///       initialized via self-call (`onlySelf`).
///   (b) Standalone `CREATE` native PQ account (`primary.algID != 0` in
///       constructor): verifies Proof-of-Possession bound to `address(this)`
///       (deterministic from deployer + nonce) via `0x64000B` and initializes
///       storage atomically during deployment. (Counterfactual `CREATE2` accounts
///       whose address depends on `initCode` hash deploy via a separate factory
///       whose `CREATE2` salt commits to `bundleHash` rather than embedding PoP
///       signatures inside `initCode`.)
/// - Supports single-scheme PQ keys (any active FIPS 204/205 scheme) and
///   mandatory 2-of-2 cross-family hybrid bundles (FIPS 204 ML-DSA primary AND
///   Core Hash Anchor secondary) with an irreversible `isHybridRequired` lock.
/// - Exposes `primaryKeyHash` / `secondaryKeyHash` matching
///   `PQProofVerifierAdapter`'s EIP-8141 PROOF-frame claim keys.
/// - Supports sponsorable in-place PQ key & algorithm rotation with successor
///   PoP, fail-closed ERC-1271 signature verification via `0x64000B`, and
///   self-only batched execution (`execute`/`executeBatch`).
///
/// - Supports EIP-8141 VERIFY-frame validation (`validateFrame`) via immutable
///   `proofVerifier` (`PQProofVerifierAdapter`) and `frameOps` (`EIP8141FrameOps`
///   executing `TXPARAM 0x08`, `HASCLAIM 0xb4`, and `APPROVE 0xaa`).
contract IoTeXPQAccount {
    address internal constant FRAME_TX_ENTRY_POINT =
        0x00000000000000000000000000000000000000AA;

    bytes4 internal constant ERC1271_MAGICVALUE = 0x1626ba7e;
    bytes4 internal constant ERC1271_INVALID = 0xffffffff;

    /// @notice Immutable trusted PQProofVerifierAdapter address checked by HASCLAIM.
    address public immutable proofVerifier;

    /// @notice Immutable stateless EIP-8141 opcode helper (TXPARAM/HASCLAIM/APPROVE).
    address public immutable frameOps;

    bytes internal constant CTX_INIT = "IoTeX-PQ-Init-v1";
    bytes internal constant CTX_ROTATE = "IoTeX-PQ-Rotate-v1";
    bytes internal constant CTX_ERC1271 = "IoTeX-PQ-ERC1271-v1";

    bytes32 internal constant EMPTY_BYTES_HASH = keccak256("");

    // ERC-7201 storage slot: keccak256(abi.encode(uint256(keccak256("iotex.pq.account.storage.v1")) - 1)) & ~bytes32(uint256(0xff))
    bytes32 private constant STORAGE_SLOT =
        0x1537ef3affa891b578dbc0960e8f3ff67da9cb60ba7be5d1bc23452a6047e100;

    struct AccountStorage {
        uint16 primaryAlgID;
        uint16 secondaryAlgID; // 0x0000 for single-scheme accounts
        bool isHybridRequired; // monotonic: false -> true only
        uint64 keyNonce;
        bytes32 primaryPubKeyHash;
        bytes32 secondaryPubKeyHash;
        bytes32 primaryKeyHash;
        bytes32 secondaryKeyHash;
    }

    struct KeySpec {
        uint16 algID;
        bytes pubKey;
    }

    struct Call {
        address target;
        uint256 value;
        bytes data;
    }

    event PQAccountInitialized(
        uint16 indexed primaryAlgID,
        uint16 indexed secondaryAlgID,
        bytes32 bundleHash,
        bool hybridRequired,
        uint64 keyNonce
    );

    event PQKeyRotated(
        uint16 indexed newPrimaryAlgID,
        uint16 indexed newSecondaryAlgID,
        bytes32 newBundleHash,
        bool hybridRequired,
        uint64 keyNonce
    );

    error OnlySelf();
    error OnlyEntryPoint();
    error FrameValidationNotConfigured();
    error InvalidApproveScope();
    error AlreadyInitialized();
    error NotInitialized();
    error ExpiredDeadline();
    error InvalidConstructorArgs();
    error InvalidAlgorithm();
    error AnchorRequired();
    error HybridPolicyLocked();
    error SingleSchemeExpected();
    error HybridSchemeExpected();
    error PublicKeyMismatch();
    error InvalidSignature();
    error CallFailed(uint256 index, bytes reason);

    modifier onlySelf() {
        if (msg.sender != address(this)) revert OnlySelf();
        _;
    }

    /// @notice Deploys either an uninitialized singleton implementation
    /// (`primary.algID == 0`, compatible with `CREATE2`) or an atomically
    /// initialized standalone `CREATE` native PQ account (`primary.algID != 0`).
    /// `_proofVerifier` and `_frameOps` may both be zero when EIP-8141 frame
    /// validation is not configured, or both non-zero to enable `validateFrame`.
    constructor(
        address _proofVerifier,
        address _frameOps,
        KeySpec memory primary,
        KeySpec memory secondary,
        bool lockHybridPolicy,
        uint64 deadlineBlock,
        bytes memory primaryPopSig,
        bytes memory secondaryPopSig
    ) {
        if ((_proofVerifier == address(0)) != (_frameOps == address(0))) {
            revert InvalidConstructorArgs();
        }
        proofVerifier = _proofVerifier;
        frameOps = _frameOps;
        if (primary.algID == 0) {
            if (
                secondary.algID != 0 ||
                lockHybridPolicy ||
                primary.pubKey.length != 0 ||
                secondary.pubKey.length != 0 ||
                primaryPopSig.length != 0 ||
                secondaryPopSig.length != 0
            ) {
                revert InvalidConstructorArgs();
            }
            return;
        }
        if (secondary.algID == 0) {
            if (
                lockHybridPolicy ||
                secondary.pubKey.length != 0 ||
                secondaryPopSig.length != 0
            ) {
                revert InvalidConstructorArgs();
            }
            _initializeSingle(primary.algID, primary.pubKey, deadlineBlock, primaryPopSig);
        } else {
            _initializeHybrid(
                primary.algID,
                primary.pubKey,
                secondary.algID,
                secondary.pubKey,
                lockHybridPolicy,
                deadlineBlock,
                primaryPopSig,
                secondaryPopSig
            );
        }
    }

    function _storage() internal pure returns (AccountStorage storage s) {
        bytes32 slot = STORAGE_SLOT;
        assembly ("memory-safe") {
            s.slot := slot
        }
    }

    // -------------------------------------------------------------------------
    // Views
    // -------------------------------------------------------------------------

    function getAccountConfig()
        external
        view
        returns (
            uint16 primaryAlgID,
            uint16 secondaryAlgID,
            bool isHybridRequired,
            uint64 keyNonce,
            bytes32 primaryPubKeyHash,
            bytes32 secondaryPubKeyHash,
            bytes32 primaryKeyHash,
            bytes32 secondaryKeyHash
        )
    {
        AccountStorage storage s = _storage();
        return (
            s.primaryAlgID,
            s.secondaryAlgID,
            s.isHybridRequired,
            s.keyNonce,
            s.primaryPubKeyHash,
            s.secondaryPubKeyHash,
            s.primaryKeyHash,
            s.secondaryKeyHash
        );
    }

    function isInitialized() external view returns (bool) {
        return _storage().primaryAlgID != 0;
    }

    function currentBundleHash() public view returns (bytes32) {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) return bytes32(0);
        return PQVerifierLib.bundleHash(
            s.primaryAlgID,
            s.primaryPubKeyHash,
            s.secondaryAlgID,
            s.secondaryPubKeyHash
        );
    }

    // -------------------------------------------------------------------------
    // Initialization (strictly owner-authorized via self-call)
    // -------------------------------------------------------------------------

    /// @notice Initializes an uninitialized account with a single PQ key.
    /// Must be invoked by the account itself (e.g. atomic EOA upgrade self-call)
    /// and proves possession of the new key via 0x64000B.
    function initializeSingle(
        uint16 algID,
        bytes calldata pk,
        uint64 deadlineBlock,
        bytes calldata popSig
    ) external onlySelf {
        _initializeSingle(algID, pk, deadlineBlock, popSig);
    }

    /// @notice Initializes an uninitialized account with a 2-of-2 cross-family
    /// hybrid bundle (FIPS 204 ML-DSA primary AND Core Hash Anchor secondary).
    function initializeHybrid(
        uint16 primaryAlgID,
        bytes calldata primaryPk,
        uint16 secondaryAlgID,
        bytes calldata secondaryPk,
        bool lockHybridPolicy,
        uint64 deadlineBlock,
        bytes calldata primaryPopSig,
        bytes calldata secondaryPopSig
    ) external onlySelf {
        _initializeHybrid(
            primaryAlgID,
            primaryPk,
            secondaryAlgID,
            secondaryPk,
            lockHybridPolicy,
            deadlineBlock,
            primaryPopSig,
            secondaryPopSig
        );
    }

    function _initializeSingle(
        uint16 algID,
        bytes memory pk,
        uint64 deadlineBlock,
        bytes memory popSig
    ) internal {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID != 0) revert AlreadyInitialized();
        if (!PQVerifierLib.isSupportedScheme(algID)) revert InvalidAlgorithm();
        if (block.number > deadlineBlock) revert ExpiredDeadline();

        bytes32 pkHash = keccak256(pk);
        bytes32 bHash = PQVerifierLib.bundleHash(algID, pkHash, 0, EMPTY_BYTES_HASH);
        bytes32 digest = _initDigest(bHash, false, 0, deadlineBlock);

        if (!PQVerifierLib.verifyDigest(algID, CTX_INIT, pk, digest, popSig)) {
            revert InvalidSignature();
        }

        s.primaryAlgID = algID;
        s.secondaryAlgID = 0;
        s.isHybridRequired = false;
        s.keyNonce = 1;
        s.primaryPubKeyHash = pkHash;
        s.secondaryPubKeyHash = EMPTY_BYTES_HASH;
        s.primaryKeyHash = PQVerifierLib.keyHash(algID, pk);
        s.secondaryKeyHash = bytes32(0);

        emit PQAccountInitialized(algID, 0, bHash, false, 1);
    }

    function _initializeHybrid(
        uint16 primaryAlgID,
        bytes memory primaryPk,
        uint16 secondaryAlgID,
        bytes memory secondaryPk,
        bool lockHybridPolicy,
        uint64 deadlineBlock,
        bytes memory primaryPopSig,
        bytes memory secondaryPopSig
    ) internal {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID != 0) revert AlreadyInitialized();
        if (!PQVerifierLib.isLatticeScheme(primaryAlgID)) revert InvalidAlgorithm();
        if (!PQVerifierLib.isCoreHashAnchor(secondaryAlgID)) revert AnchorRequired();
        if (block.number > deadlineBlock) revert ExpiredDeadline();

        bytes32 pkHash1 = keccak256(primaryPk);
        bytes32 pkHash2 = keccak256(secondaryPk);
        bytes32 bHash = PQVerifierLib.bundleHash(primaryAlgID, pkHash1, secondaryAlgID, pkHash2);
        bytes32 digest = _initDigest(bHash, lockHybridPolicy, 0, deadlineBlock);

        if (!PQVerifierLib.verifyDigest(primaryAlgID, CTX_INIT, primaryPk, digest, primaryPopSig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(secondaryAlgID, CTX_INIT, secondaryPk, digest, secondaryPopSig)) {
            revert InvalidSignature();
        }

        s.primaryAlgID = primaryAlgID;
        s.secondaryAlgID = secondaryAlgID;
        s.isHybridRequired = lockHybridPolicy;
        s.keyNonce = 1;
        s.primaryPubKeyHash = pkHash1;
        s.secondaryPubKeyHash = pkHash2;
        s.primaryKeyHash = PQVerifierLib.keyHash(primaryAlgID, primaryPk);
        s.secondaryKeyHash = PQVerifierLib.keyHash(secondaryAlgID, secondaryPk);

        emit PQAccountInitialized(primaryAlgID, secondaryAlgID, bHash, lockHybridPolicy, 1);
    }

    // -------------------------------------------------------------------------
    // Sponsorable In-Place PQ Key & Algorithm Rotation
    // -------------------------------------------------------------------------

    /// @notice Rotates a single-scheme PQ key (including switching algorithms,
    /// e.g. SLH-DSA-192s <-> ML-DSA-65) in place at the same 0x address.
    /// Blocked permanently if the account is hybrid or has isHybridRequired set.
    function rotateKey(
        uint16 newAlgID,
        bytes calldata newPk,
        uint64 deadlineBlock,
        bytes calldata currentPk,
        bytes calldata currentSig,
        bytes calldata newPopSig
    ) external {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) revert NotInitialized();
        if (s.isHybridRequired) revert HybridPolicyLocked();
        if (s.secondaryAlgID != 0) revert SingleSchemeExpected();
        if (!PQVerifierLib.isSupportedScheme(newAlgID)) revert InvalidAlgorithm();
        if (block.number > deadlineBlock) revert ExpiredDeadline();
        if (keccak256(currentPk) != s.primaryPubKeyHash) revert PublicKeyMismatch();

        bytes32 curBHash = PQVerifierLib.bundleHash(
            s.primaryAlgID,
            s.primaryPubKeyHash,
            0,
            EMPTY_BYTES_HASH
        );
        bytes32 newPkHash = keccak256(newPk);
        bytes32 newBHash = PQVerifierLib.bundleHash(newAlgID, newPkHash, 0, EMPTY_BYTES_HASH);
        bytes32 digest = _rotateDigest(curBHash, newBHash, false, s.keyNonce, deadlineBlock);

        if (!PQVerifierLib.verifyDigest(s.primaryAlgID, CTX_ROTATE, currentPk, digest, currentSig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(newAlgID, CTX_ROTATE, newPk, digest, newPopSig)) {
            revert InvalidSignature();
        }

        uint64 nextNonce = s.keyNonce + 1;
        s.primaryAlgID = newAlgID;
        s.primaryPubKeyHash = newPkHash;
        s.primaryKeyHash = PQVerifierLib.keyHash(newAlgID, newPk);
        s.keyNonce = nextNonce;

        emit PQKeyRotated(newAlgID, 0, newBHash, false, nextNonce);
    }

    /// @notice Monotonically upgrades a single-scheme account to a 2-of-2
    /// cross-family hybrid bundle (secondary must be a Core Hash Anchor).
    function upgradeToHybridBundle(
        uint16 newPrimaryAlgID,
        bytes calldata newPrimaryPk,
        uint16 newSecondaryAlgID,
        bytes calldata newSecondaryPk,
        bool lockHybridPolicy,
        uint64 deadlineBlock,
        bytes calldata currentPk,
        bytes calldata currentSig,
        bytes calldata newPrimaryPopSig,
        bytes calldata newSecondaryPopSig
    ) external {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) revert NotInitialized();
        if (s.secondaryAlgID != 0) revert SingleSchemeExpected();
        if (!PQVerifierLib.isLatticeScheme(newPrimaryAlgID)) revert InvalidAlgorithm();
        if (!PQVerifierLib.isCoreHashAnchor(newSecondaryAlgID)) revert AnchorRequired();
        if (block.number > deadlineBlock) revert ExpiredDeadline();
        if (keccak256(currentPk) != s.primaryPubKeyHash) revert PublicKeyMismatch();

        bytes32 curBHash = PQVerifierLib.bundleHash(
            s.primaryAlgID,
            s.primaryPubKeyHash,
            0,
            EMPTY_BYTES_HASH
        );
        bytes32 newPkHash1 = keccak256(newPrimaryPk);
        bytes32 newPkHash2 = keccak256(newSecondaryPk);
        bytes32 newBHash = PQVerifierLib.bundleHash(
            newPrimaryAlgID,
            newPkHash1,
            newSecondaryAlgID,
            newPkHash2
        );
        bool effectiveLock = s.isHybridRequired || lockHybridPolicy;
        bytes32 digest = _rotateDigest(curBHash, newBHash, effectiveLock, s.keyNonce, deadlineBlock);

        if (!PQVerifierLib.verifyDigest(s.primaryAlgID, CTX_ROTATE, currentPk, digest, currentSig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(newPrimaryAlgID, CTX_ROTATE, newPrimaryPk, digest, newPrimaryPopSig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(newSecondaryAlgID, CTX_ROTATE, newSecondaryPk, digest, newSecondaryPopSig)) {
            revert InvalidSignature();
        }

        uint64 nextNonce = s.keyNonce + 1;
        s.primaryAlgID = newPrimaryAlgID;
        s.secondaryAlgID = newSecondaryAlgID;
        s.isHybridRequired = effectiveLock;
        s.primaryPubKeyHash = newPkHash1;
        s.secondaryPubKeyHash = newPkHash2;
        s.primaryKeyHash = PQVerifierLib.keyHash(newPrimaryAlgID, newPrimaryPk);
        s.secondaryKeyHash = PQVerifierLib.keyHash(newSecondaryAlgID, newSecondaryPk);
        s.keyNonce = nextNonce;

        emit PQKeyRotated(newPrimaryAlgID, newSecondaryAlgID, newBHash, effectiveLock, nextNonce);
    }

    /// @notice Rotates a 2-of-2 hybrid bundle requiring BOTH current PQ keys
    /// AND Proofs-of-Possession from BOTH successor keys.
    function rotateHybridBundle(
        KeySpec calldata newPrimary,
        KeySpec calldata newSecondary,
        bool lockHybridPolicy,
        uint64 deadlineBlock,
        bytes calldata currentPrimaryPk,
        bytes calldata currentSecondaryPk,
        bytes calldata currentPrimarySig,
        bytes calldata currentSecondarySig,
        bytes calldata newPrimaryPopSig,
        bytes calldata newSecondaryPopSig
    ) external {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) revert NotInitialized();
        if (s.secondaryAlgID == 0) revert HybridSchemeExpected();
        if (!PQVerifierLib.isLatticeScheme(newPrimary.algID)) revert InvalidAlgorithm();
        if (!PQVerifierLib.isCoreHashAnchor(newSecondary.algID)) revert AnchorRequired();
        if (block.number > deadlineBlock) revert ExpiredDeadline();
        if (keccak256(currentPrimaryPk) != s.primaryPubKeyHash) revert PublicKeyMismatch();
        if (keccak256(currentSecondaryPk) != s.secondaryPubKeyHash) revert PublicKeyMismatch();

        bytes32 curBHash = PQVerifierLib.bundleHash(
            s.primaryAlgID,
            s.primaryPubKeyHash,
            s.secondaryAlgID,
            s.secondaryPubKeyHash
        );
        bytes32 newPkHash1 = keccak256(newPrimary.pubKey);
        bytes32 newPkHash2 = keccak256(newSecondary.pubKey);
        bytes32 newBHash = PQVerifierLib.bundleHash(
            newPrimary.algID,
            newPkHash1,
            newSecondary.algID,
            newPkHash2
        );
        bool effectiveLock = s.isHybridRequired || lockHybridPolicy;
        bytes32 digest = _rotateDigest(curBHash, newBHash, effectiveLock, s.keyNonce, deadlineBlock);

        if (!PQVerifierLib.verifyDigest(s.primaryAlgID, CTX_ROTATE, currentPrimaryPk, digest, currentPrimarySig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(s.secondaryAlgID, CTX_ROTATE, currentSecondaryPk, digest, currentSecondarySig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(newPrimary.algID, CTX_ROTATE, newPrimary.pubKey, digest, newPrimaryPopSig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(newSecondary.algID, CTX_ROTATE, newSecondary.pubKey, digest, newSecondaryPopSig)) {
            revert InvalidSignature();
        }

        uint64 nextNonce = s.keyNonce + 1;
        s.primaryAlgID = newPrimary.algID;
        s.secondaryAlgID = newSecondary.algID;
        s.isHybridRequired = effectiveLock;
        s.primaryPubKeyHash = newPkHash1;
        s.secondaryPubKeyHash = newPkHash2;
        s.primaryKeyHash = PQVerifierLib.keyHash(newPrimary.algID, newPrimary.pubKey);
        s.secondaryKeyHash = PQVerifierLib.keyHash(newSecondary.algID, newSecondary.pubKey);
        s.keyNonce = nextNonce;

        emit PQKeyRotated(newPrimary.algID, newSecondary.algID, newBHash, effectiveLock, nextNonce);
    }

    // -------------------------------------------------------------------------
    // ERC-1271 Contract Signature Verification (via 0x64000B)
    // -------------------------------------------------------------------------

    /// @notice Validates an application-level signature under ERC-1271 using
    /// 0x64000B with ctx = "IoTeX-PQ-ERC1271-v1". Fails closed by returning
    /// 0xffffffff on malformed ABI payloads instead of reverting.
    /// - Single-scheme signature encoding: abi.encode(bytes pk, bytes sig)
    /// - 2-of-2 hybrid signature encoding: abi.encode(bytes pk1, bytes sig1, bytes pk2, bytes sig2)
    function isValidSignature(bytes32 hash, bytes calldata signature) external view returns (bytes4) {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) {
            return ERC1271_INVALID;
        }
        bytes32 digest = keccak256(
            abi.encodePacked(CTX_ERC1271, uint64(block.chainid), address(this), hash)
        );
        if (s.secondaryAlgID == 0) {
            try this._decodeSingleSig(signature) returns (bytes memory pk, bytes memory sig) {
                if (keccak256(pk) != s.primaryPubKeyHash) {
                    return ERC1271_INVALID;
                }
                if (!PQVerifierLib.verifyDigest(s.primaryAlgID, CTX_ERC1271, pk, digest, sig)) {
                    return ERC1271_INVALID;
                }
                return ERC1271_MAGICVALUE;
            } catch {
                return ERC1271_INVALID;
            }
        }

        try this._decodeHybridSig(signature) returns (
            bytes memory pk1,
            bytes memory sig1,
            bytes memory pk2,
            bytes memory sig2
        ) {
            if (keccak256(pk1) != s.primaryPubKeyHash || keccak256(pk2) != s.secondaryPubKeyHash) {
                return ERC1271_INVALID;
            }
            if (!PQVerifierLib.verifyDigest(s.primaryAlgID, CTX_ERC1271, pk1, digest, sig1)) {
                return ERC1271_INVALID;
            }
            if (!PQVerifierLib.verifyDigest(s.secondaryAlgID, CTX_ERC1271, pk2, digest, sig2)) {
                return ERC1271_INVALID;
            }
            return ERC1271_MAGICVALUE;
        } catch {
            return ERC1271_INVALID;
        }
    }

    function _decodeSingleSig(bytes calldata signature)
        external
        pure
        returns (bytes memory pk, bytes memory sig)
    {
        return abi.decode(signature, (bytes, bytes));
    }

    function _decodeHybridSig(bytes calldata signature)
        external
        pure
        returns (bytes memory pk1, bytes memory sig1, bytes memory pk2, bytes memory sig2)
    {
        return abi.decode(signature, (bytes, bytes, bytes, bytes));
    }

    // -------------------------------------------------------------------------
    // EIP-8141 VERIFY Frame Validation (HASCLAIM + APPROVE)
    // -------------------------------------------------------------------------

    /// @notice Validates an EIP-8141 Type 0x06 transaction in a VERIFY frame.
    /// Checks HASCLAIM against the immutable `proofVerifier` for the account's
    /// configured PQ key (and secondary Core Hash Anchor if hybrid), then
    /// executes APPROVE(scope) via `DELEGATECALL` into immutable `frameOps`.
    function validateFrame(uint8 scope) external {
        if (msg.sender != FRAME_TX_ENTRY_POINT) revert OnlyEntryPoint();
        if (proofVerifier == address(0) || frameOps == address(0)) {
            revert FrameValidationNotConfigured();
        }
        if (scope == 0 || scope > 3) revert InvalidApproveScope();

        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) revert NotInitialized();

        bytes32 sigHash = _txSigHash();
        bytes32 verifierClaim = bytes32(uint256(uint160(proofVerifier)));
        if (!_hasClaim(verifierClaim, s.primaryKeyHash, sigHash)) {
            revert InvalidSignature();
        }
        if (s.secondaryAlgID != 0) {
            if (!_hasClaim(verifierClaim, s.secondaryKeyHash, sigHash)) {
                revert InvalidSignature();
            }
        }
        _approve(scope);
    }

    function _txSigHash() internal returns (bytes32 sigHash) {
        (bool ok, bytes memory ret) = frameOps.delegatecall(hex"01");
        if (!ok || ret.length != 32) revert InvalidSignature();
        assembly ("memory-safe") {
            sigHash := mload(add(ret, 32))
        }
    }

    function _hasClaim(bytes32 verifierClaim, bytes32 keyHash, bytes32 msgHash) internal returns (bool) {
        (bool ok, bytes memory ret) = frameOps.delegatecall(
            abi.encodePacked(uint8(0x02), verifierClaim, keyHash, msgHash)
        );
        if (!ok || ret.length != 32) return false;
        uint256 flag;
        assembly ("memory-safe") {
            flag := mload(add(ret, 32))
        }
        return flag == 1;
    }

    function _approve(uint8 scope) internal {
        (bool ok, ) = frameOps.delegatecall(abi.encodePacked(uint8(0x03), scope));
        if (!ok) revert InvalidSignature();
    }

    // -------------------------------------------------------------------------
    // Self-Only Execution (ready for EIP-8141 SENDER frames)
    // -------------------------------------------------------------------------

    function execute(
        address target,
        uint256 value,
        bytes calldata data
    ) external payable onlySelf returns (bytes memory result) {
        bool ok;
        (ok, result) = target.call{value: value}(data);
        if (!ok) {
            revert CallFailed(0, result);
        }
    }

    function executeBatch(Call[] calldata calls) external payable onlySelf returns (bytes[] memory results) {
        results = new bytes[](calls.length);
        for (uint256 i = 0; i < calls.length; i++) {
            (bool ok, bytes memory ret) = calls[i].target.call{value: calls[i].value}(calls[i].data);
            if (!ok) {
                revert CallFailed(i, ret);
            }
            results[i] = ret;
        }
    }

    // -------------------------------------------------------------------------
    // Token Receiver & ERC-165 Hooks
    // -------------------------------------------------------------------------

    receive() external payable {}

    function onERC721Received(address, address, uint256, bytes calldata) external pure returns (bytes4) {
        return 0x150b7a02;
    }

    function onERC1155Received(address, address, uint256, uint256, bytes calldata) external pure returns (bytes4) {
        return 0xf23a6e61;
    }

    function onERC1155BatchReceived(
        address,
        address,
        uint256[] calldata,
        uint256[] calldata,
        bytes calldata
    ) external pure returns (bytes4) {
        return 0xbc197c81;
    }

    function supportsInterface(bytes4 interfaceId) external pure returns (bool) {
        return
            interfaceId == 0x01ffc9a7 || // ERC-165
            interfaceId == 0x1626ba7e || // ERC-1271
            interfaceId == 0x150b7a02 || // ERC-721Receiver
            interfaceId == 0x4e2312e0;   // ERC-1155Receiver
    }

    // -------------------------------------------------------------------------
    // Internal Transcript Helpers (IIP-64 §5.2)
    // -------------------------------------------------------------------------

    function _initDigest(
        bytes32 bHash,
        bool lockHybridPolicy,
        uint64 nonce,
        uint64 deadlineBlock
    ) internal view returns (bytes32) {
        return keccak256(
            abi.encodePacked(
                CTX_INIT,
                uint64(block.chainid),
                address(this),
                bHash,
                lockHybridPolicy ? uint8(1) : uint8(0),
                nonce,
                deadlineBlock
            )
        );
    }

    function _rotateDigest(
        bytes32 curBHash,
        bytes32 newBHash,
        bool lockHybridPolicy,
        uint64 nonce,
        uint64 deadlineBlock
    ) internal view returns (bytes32) {
        return keccak256(
            abi.encodePacked(
                CTX_ROTATE,
                uint64(block.chainid),
                address(this),
                curBHash,
                newBHash,
                lockHybridPolicy ? uint8(1) : uint8(0),
                nonce,
                deadlineBlock
            )
        );
    }
}
