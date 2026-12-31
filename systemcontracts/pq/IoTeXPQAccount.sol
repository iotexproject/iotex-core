// SPDX-License-Identifier: Apache-2.0
pragma solidity 0.8.28;

import "./PQVerifierLib.sol";

/// @title IPQAlgorithmOracle
/// @notice Fixed governance oracle interface (IIP-64 §5.3) deployed at
/// 0x000000000000000000000000000000000064000C when a future hard fork disables
/// a compromised lattice algorithm. Returns false for all active algorithms
/// (and when undeployed).
interface IPQAlgorithmOracle {
    function isAlgorithmDisabled(uint16 algID) external view returns (bool);
}

/// @title IoTeXPQAccount
/// @notice Canonical, non-upgradeable IIP-64 reference post-quantum smart-account
/// implementation designed for upgraded same-0x EOAs (via EIP-7851 permanent
/// 0xef0101 delegation) and standalone native PQ contract accounts.
///
/// Pinned upstream baseline:
///   ethereum/go-ethereum#36378 (hegota-devnet-0 commit 189a6185d5265d5ee1d0132b29c7cdd86df3cfe2)
///   (IoTeX Atlantic development baseline; fixed 64-byte claim, TXPARAM(0x08),
///   3-word HASCLAIM, APPROVE, and SETSELFDELEGATE).
///
/// Key properties (IIP-64 §5):
/// - Compact ERC-7201 storage: 2 non-zero slots (single-key) or 3 non-zero slots
///   (2-of-2 hybrid); key hashes are derived from (algID, pubKeyHash) on the fly.
/// - Constructor pins the exact runtime codehashes of `PQProofVerifierAdapter`
///   and `EIP8141FrameOps` so a malicious verifier/helper cannot be substituted.
/// - All accepted schemes are strictly rotatable within IoTeX's 48 KiB execution
///   data limit: single-key accepts ML-DSA-44/65/87 and SLH-DSA-128s/128f/192s;
///   2-of-2 hybrid accepts ML-DSA-65/87 primary + SLH-DSA-192s Core Hash Anchor.
/// - Three deployment / initialization paths:
///   (a) Singleton implementation (`primary.algID == 0`), initialized on upgraded
///       EOAs via `onlySelf` (`initializeSingle`, `initializeHybrid`, or atomic
///       `initializeSingleAndLock` / `initializeHybridAndLock`).
///   (b) Counterfactual `CREATE2` native PQ account deployed uninitialized by a
///       factory (constant `initCode`, zero circularity) and initialized atomically
///       by that factory via `initializeSingleFromFactory` / `initializeHybridFromFactory`.
///   (c) Direct `CREATE` standalone native PQ account (`primary.algID != 0`).
/// - Supports sponsorable in-place key/algorithm rotation, monotonic `isHybridRequired`
///   lock (hybrid accounts may downgrade via 2-of-2 `downgradeToSingleKey` only
///   while `!isHybridRequired`, or during a grace period after `DISABLED_ALG_ORACLE`
///   retires `secondaryAlgID`), emergency anchor-only `recoverDisabledLattice`
///   (IIP-64 §5.3), `bumpKeyNonce()` revocation, fail-closed ERC-1271, and
///   EIP-8141 `validateFrame` + `execute`/`executeBatch`.
contract IoTeXPQAccount {
    address internal constant FRAME_TX_ENTRY_POINT =
        0x00000000000000000000000000000000000000AA;

    /// @notice Fixed address for the future IIP-64 §5.3 disabled-algorithm oracle.
    address public constant DISABLED_ALG_ORACLE =
        0x000000000000000000000000000000000064000c;

    /// @notice Pinned runtime codehash of canonical PQProofVerifierAdapter.sol (--no-cbor-metadata).
    bytes32 public constant EXPECTED_PROOF_VERIFIER_CODEHASH =
        0x51d2221479a0b4326a1653ca5c8956d78481474d45430eeb6a198710392366c1;

    /// @notice Pinned runtime codehash of canonical EIP8141FrameOps.
    bytes32 public constant EXPECTED_FRAME_OPS_CODEHASH =
        0x50260acb8a6813e85c714a1890c018190c72a715fd42ea94ee05ca52dc1ddb71;

    bytes4 internal constant ERC1271_MAGICVALUE = 0x1626ba7e;
    bytes4 internal constant ERC1271_INVALID = 0xffffffff;

    /// @notice Immutable address of this deployed contract instance (distinguishes
    /// native contract execution from EOA delegation execution).
    address private immutable SELF;

    /// @notice Immutable deployer (factory) address authorized to initialize a
    /// freshly deployed native CREATE2 instance when `address(this) == SELF`.
    address public immutable deployer;

    /// @notice Immutable trusted PQProofVerifierAdapter address checked by HASCLAIM.
    address public immutable proofVerifier;

    /// @notice Immutable stateless EIP-8141 opcode helper (TXPARAM/HASCLAIM/APPROVE/SETSELFDELEGATE).
    address public immutable frameOps;

    bytes internal constant CTX_INIT = "IoTeX-PQ-Init-v1";
    bytes internal constant CTX_ROTATE = "IoTeX-PQ-Rotate-v1";
    bytes internal constant CTX_RECOVER = "IoTeX-PQ-Recover-v1";
    bytes internal constant CTX_ERC1271 = "IoTeX-PQ-ERC1271-v1";

    bytes32 internal constant EMPTY_BYTES_HASH = keccak256("");

    // ERC-7201 storage slot: keccak256(abi.encode(uint256(keccak256("iotex.pq.account.storage.v1")) - 1)) & ~bytes32(uint256(0xff))
    bytes32 private constant STORAGE_SLOT =
        0x1537ef3affa891b578dbc0960e8f3ff67da9cb60ba7be5d1bc23452a6047e100;

    // Compact 3-slot layout: 2 non-zero slots for single-key, 3 for hybrid.
    struct AccountStorage {
        uint16 primaryAlgID;
        uint16 secondaryAlgID; // 0x0000 for single-scheme accounts
        bool isHybridRequired; // monotonic: false -> true only (cleared only on full-lattice or anchor-retirement downgrade)
        uint64 keyNonce;
        bytes32 primaryPubKeyHash;
        bytes32 secondaryPubKeyHash; // bytes32(0) for single-scheme accounts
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

    event PQKeyNonceBumped(uint64 newKeyNonce);

    error OnlySelf();
    error OnlyFactory();
    error OnlyEntryPoint();
    error FrameValidationNotConfigured();
    error InvalidVerifierCodeHash();
    error InvalidFrameOpsCodeHash();
    error InvalidApproveScope();
    error AlreadyInitialized();
    error NotInitialized();
    error ExpiredDeadline();
    error InvalidConstructorArgs();
    error InvalidAlgorithm();
    error AlgorithmNotDisabled();
    error AlgorithmDisabled();
    error AnchorRequired();
    error HybridPolicyLocked();
    error SingleSchemeExpected();
    error HybridSchemeExpected();
    error PublicKeyMismatch();
    error InvalidSignature();
    error SetDelegateFailed();
    error CallFailed(uint256 index, bytes reason);

    modifier onlySelf() {
        if (msg.sender != address(this)) revert OnlySelf();
        _;
    }

    modifier onlyFactoryNative() {
        if (address(this) != SELF || msg.sender != deployer) revert OnlyFactory();
        if (proofVerifier == address(0) || frameOps == address(0)) {
            revert FrameValidationNotConfigured();
        }
        _;
    }

    /// @notice Deploys an uninitialized singleton / CREATE2 instance
    /// (`primary.algID == 0`) or an atomically initialized standalone `CREATE`
    /// native PQ account (`primary.algID != 0`).
    /// When `_proofVerifier` and `_frameOps` are non-zero, their runtime
    /// codehashes MUST match `EXPECTED_PROOF_VERIFIER_CODEHASH` and
    /// `EXPECTED_FRAME_OPS_CODEHASH`.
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
        if (_proofVerifier != address(0)) {
            if (_proofVerifier.codehash != EXPECTED_PROOF_VERIFIER_CODEHASH) {
                revert InvalidVerifierCodeHash();
            }
            if (_frameOps.codehash != EXPECTED_FRAME_OPS_CODEHASH) {
                revert InvalidFrameOpsCodeHash();
            }
        }
        SELF = address(this);
        deployer = msg.sender;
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
        // Standalone native accounts initialized with keys MUST have both
        // canonical dependencies configured so validateFrame cannot be stranded.
        if (_proofVerifier == address(0)) {
            revert InvalidConstructorArgs();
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

    function _effectiveSecondaryPubKeyHash(AccountStorage storage s) internal view returns (bytes32) {
        return s.secondaryAlgID == 0 ? EMPTY_BYTES_HASH : s.secondaryPubKeyHash;
    }

    uint256 internal constant ORACLE_STATICCALL_GAS = 50_000;

    function _isAlgorithmDisabled(uint16 algID) internal view returns (bool) {
        if (DISABLED_ALG_ORACLE.code.length == 0) {
            return false;
        }
        (bool ok, bytes memory ret) = DISABLED_ALG_ORACLE.staticcall{gas: ORACLE_STATICCALL_GAS}(
            abi.encodeWithSelector(IPQAlgorithmOracle.isAlgorithmDisabled.selector, algID)
        );
        if (!ok || ret.length != 32) {
            return false;
        }
        uint256 word;
        assembly ("memory-safe") {
            word := mload(add(ret, 32))
        }
        return word != 0;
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
        primaryAlgID = s.primaryAlgID;
        secondaryAlgID = s.secondaryAlgID;
        isHybridRequired = s.isHybridRequired;
        keyNonce = s.keyNonce;
        primaryPubKeyHash = s.primaryPubKeyHash;
        if (primaryAlgID != 0) {
            primaryKeyHash = PQVerifierLib.keyHashFromPubKeyHash(primaryAlgID, primaryPubKeyHash);
            if (secondaryAlgID == 0) {
                secondaryPubKeyHash = EMPTY_BYTES_HASH;
                secondaryKeyHash = bytes32(0);
            } else {
                secondaryPubKeyHash = s.secondaryPubKeyHash;
                secondaryKeyHash = PQVerifierLib.keyHashFromPubKeyHash(secondaryAlgID, secondaryPubKeyHash);
            }
        }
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
            _effectiveSecondaryPubKeyHash(s)
        );
    }

    // -------------------------------------------------------------------------
    // Initialization (self-call, atomic init+lock, and CREATE2 factory path)
    // -------------------------------------------------------------------------

    /// @notice Initializes an uninitialized account with a single rotatable PQ key.
    function initializeSingle(
        uint16 algID,
        bytes calldata pk,
        uint64 deadlineBlock,
        bytes calldata popSig
    ) external onlySelf {
        _initializeSingle(algID, pk, deadlineBlock, popSig);
    }

    /// @notice Initializes an uninitialized account with a 2-of-2 hybrid bundle.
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

    /// @notice Atomically initializes an EOA with a single PQ key AND permanently
    /// locks its code via EIP-7851 `SETSELFDELEGATE` (`0xef0101 || SELF`).
    function initializeSingleAndLock(
        uint16 algID,
        bytes calldata pk,
        uint64 deadlineBlock,
        bytes calldata popSig
    ) external onlySelf {
        _initializeSingle(algID, pk, deadlineBlock, popSig);
        _setSelfDelegate(SELF);
    }

    /// @notice Atomically initializes an EOA with a 2-of-2 hybrid bundle AND
    /// permanently locks its code via EIP-7851 `SETSELFDELEGATE` (`0xef0101 || SELF`).
    function initializeHybridAndLock(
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
        _setSelfDelegate(SELF);
    }

    /// @notice Permanently locks an already-initialized delegated EOA to this
    /// canonical singleton (`0xef0101 || SELF`) via EIP-7851 `SETSELFDELEGATE`.
    function lock() external onlySelf {
        if (_storage().primaryAlgID == 0) revert NotInitialized();
        _setSelfDelegate(SELF);
    }

    /// @notice Non-circular CREATE2 factory initialization for standalone native
    /// PQ accounts (`address(this) == SELF && msg.sender == deployer`).
    /// Never callable on delegated EOAs where `address(this) != SELF`.
    function initializeSingleFromFactory(
        uint16 algID,
        bytes calldata pk,
        uint64 deadlineBlock,
        bytes calldata popSig
    ) external onlyFactoryNative {
        _initializeSingle(algID, pk, deadlineBlock, popSig);
    }

    /// @notice Non-circular CREATE2 factory hybrid initialization for standalone
    /// native PQ accounts (`address(this) == SELF && msg.sender == deployer`).
    function initializeHybridFromFactory(
        uint16 primaryAlgID,
        bytes calldata primaryPk,
        uint16 secondaryAlgID,
        bytes calldata secondaryPk,
        bool lockHybridPolicy,
        uint64 deadlineBlock,
        bytes calldata primaryPopSig,
        bytes calldata secondaryPopSig
    ) external onlyFactoryNative {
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
        if (!PQVerifierLib.isRotatableAccountScheme(algID)) revert InvalidAlgorithm();
        if (_isAlgorithmDisabled(algID)) revert AlgorithmDisabled();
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
        // Leave s.secondaryPubKeyHash == 0 (2 non-zero slots total for single-key).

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
        if (!PQVerifierLib.isHybridLatticeScheme(primaryAlgID)) revert InvalidAlgorithm();
        if (_isAlgorithmDisabled(primaryAlgID)) revert AlgorithmDisabled();
        if (!PQVerifierLib.isRotatableHashAnchor(secondaryAlgID)) revert AnchorRequired();
        if (_isAlgorithmDisabled(secondaryAlgID)) revert AlgorithmDisabled();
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

        emit PQAccountInitialized(primaryAlgID, secondaryAlgID, bHash, lockHybridPolicy, 1);
    }

    // -------------------------------------------------------------------------
    // Sponsorable In-Place PQ Key Rotation, Downgrade, Recovery & Nonce Bump
    // -------------------------------------------------------------------------

    /// @notice Increments `keyNonce` to revoke any signed-but-unsubmitted
    /// rotation or recovery payload before its deadline.
    function bumpKeyNonce() external onlySelf {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) revert NotInitialized();
        uint64 nextNonce = s.keyNonce + 1;
        s.keyNonce = nextNonce;
        emit PQKeyNonceBumped(nextNonce);
    }

    /// @notice Rotates a single-scheme PQ key (including switching algorithms)
    /// in place at the same 0x address.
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
        if (!PQVerifierLib.isRotatableAccountScheme(newAlgID)) revert InvalidAlgorithm();
        if (_isAlgorithmDisabled(newAlgID)) revert AlgorithmDisabled();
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
        s.keyNonce = nextNonce;

        emit PQKeyRotated(newAlgID, 0, newBHash, false, nextNonce);
    }

    /// @notice Upgrades a single-scheme account to a 2-of-2 cross-family hybrid
    /// bundle (ML-DSA-65/87 primary + SLH-DSA-192s Core Hash Anchor secondary).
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
        if (!PQVerifierLib.isHybridLatticeScheme(newPrimaryAlgID)) revert InvalidAlgorithm();
        if (_isAlgorithmDisabled(newPrimaryAlgID)) revert AlgorithmDisabled();
        if (!PQVerifierLib.isRotatableHashAnchor(newSecondaryAlgID)) revert AnchorRequired();
        if (_isAlgorithmDisabled(newSecondaryAlgID)) revert AlgorithmDisabled();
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
        s.keyNonce = nextNonce;

        emit PQKeyRotated(newPrimaryAlgID, newSecondaryAlgID, newBHash, effectiveLock, nextNonce);
    }

    /// @notice Downgrades an unlocked (`!isHybridRequired`) 2-of-2 hybrid account
    /// back to a single rotatable PQ key, requiring valid signatures from BOTH
    /// current hybrid keys AND a PoP from the successor key.
    /// Permanently blocked with `HybridPolicyLocked()` once `isHybridRequired` is set,
    /// unless the current Core Hash Anchor (`secondaryAlgID`) has been marked disabled
    /// in `DISABLED_ALG_ORACLE` (grace-period migration to an enabled algorithm).
    function downgradeToSingleKey(
        uint16 newAlgID,
        bytes calldata newPk,
        uint64 deadlineBlock,
        bytes calldata currentPrimaryPk,
        bytes calldata currentSecondaryPk,
        bytes calldata currentPrimarySig,
        bytes calldata currentSecondarySig,
        bytes calldata newPopSig
    ) external {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) revert NotInitialized();
        if (s.secondaryAlgID == 0) revert HybridSchemeExpected();
        if (s.isHybridRequired && !_isAlgorithmDisabled(s.secondaryAlgID)) revert HybridPolicyLocked();
        if (!PQVerifierLib.isRotatableAccountScheme(newAlgID)) revert InvalidAlgorithm();
        if (_isAlgorithmDisabled(newAlgID)) revert AlgorithmDisabled();
        if (block.number > deadlineBlock) revert ExpiredDeadline();
        if (keccak256(currentPrimaryPk) != s.primaryPubKeyHash) revert PublicKeyMismatch();
        if (keccak256(currentSecondaryPk) != s.secondaryPubKeyHash) revert PublicKeyMismatch();

        bytes32 curBHash = PQVerifierLib.bundleHash(
            s.primaryAlgID,
            s.primaryPubKeyHash,
            s.secondaryAlgID,
            s.secondaryPubKeyHash
        );
        bytes32 newPkHash = keccak256(newPk);
        bytes32 newBHash = PQVerifierLib.bundleHash(newAlgID, newPkHash, 0, EMPTY_BYTES_HASH);
        bytes32 digest = _rotateDigest(curBHash, newBHash, false, s.keyNonce, deadlineBlock);

        if (!PQVerifierLib.verifyDigest(s.primaryAlgID, CTX_ROTATE, currentPrimaryPk, digest, currentPrimarySig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(s.secondaryAlgID, CTX_ROTATE, currentSecondaryPk, digest, currentSecondarySig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(newAlgID, CTX_ROTATE, newPk, digest, newPopSig)) {
            revert InvalidSignature();
        }

        uint64 nextNonce = s.keyNonce + 1;
        s.primaryAlgID = newAlgID;
        s.secondaryAlgID = 0;
        s.isHybridRequired = false;
        s.primaryPubKeyHash = newPkHash;
        s.secondaryPubKeyHash = bytes32(0);
        s.keyNonce = nextNonce;

        emit PQKeyRotated(newAlgID, 0, newBHash, false, nextNonce);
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
        if (!PQVerifierLib.isHybridLatticeScheme(newPrimary.algID)) revert InvalidAlgorithm();
        if (_isAlgorithmDisabled(newPrimary.algID)) revert AlgorithmDisabled();
        if (!PQVerifierLib.isRotatableHashAnchor(newSecondary.algID)) revert AnchorRequired();
        if (_isAlgorithmDisabled(newSecondary.algID)) revert AlgorithmDisabled();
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
        s.keyNonce = nextNonce;

        emit PQKeyRotated(newPrimary.algID, newSecondary.algID, newBHash, effectiveLock, nextNonce);
    }

    /// @notice Emergency anchor-only recovery (IIP-64 §5.3) when the primary
    /// lattice algorithm of a 2-of-2 hybrid account has been disabled by the
    /// governance oracle at `DISABLED_ALG_ORACLE`.
    /// Authorizes rotation using ONLY the current Core Hash Anchor + successor
    /// PoP(s) into either:
    ///   - a new healthy 2-of-2 hybrid bundle (`newSecondary.algID != 0`), OR
    ///   - a single-key Core Hash Anchor (`newSecondary.algID == 0`, e.g., if
    ///     all lattice schemes are compromised simultaneously).
    function recoverDisabledLattice(
        KeySpec calldata newPrimary,
        KeySpec calldata newSecondary,
        bool lockHybridPolicy,
        uint64 deadlineBlock,
        bytes calldata currentSecondaryPk,
        bytes calldata currentSecondarySig,
        bytes calldata newPrimaryPopSig,
        bytes calldata newSecondaryPopSig
    ) external {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) revert NotInitialized();
        if (s.secondaryAlgID == 0) revert HybridSchemeExpected();
        if (!_isAlgorithmDisabled(s.primaryAlgID)) revert AlgorithmNotDisabled();
        if (_isAlgorithmDisabled(s.secondaryAlgID)) revert AlgorithmDisabled();
        if (block.number > deadlineBlock) revert ExpiredDeadline();
        if (keccak256(currentSecondaryPk) != s.secondaryPubKeyHash) revert PublicKeyMismatch();

        bytes32 curBHash = PQVerifierLib.bundleHash(
            s.primaryAlgID,
            s.primaryPubKeyHash,
            s.secondaryAlgID,
            s.secondaryPubKeyHash
        );
        bytes32 newPkHash1 = keccak256(newPrimary.pubKey);
        bytes32 newPkHash2;
        bytes32 newBHash;
        bool effectiveLock;

        if (newSecondary.algID == 0) {
            // Emergency fallback to hash-anchor-only single key (IIP-64 §5.3):
            // permitted ONLY when ALL hybrid lattice schemes (ML-DSA-65 and ML-DSA-87)
            // have been disabled by governance.
            if (
                !_isAlgorithmDisabled(PQVerifierLib.ALG_ML_DSA_65) ||
                !_isAlgorithmDisabled(PQVerifierLib.ALG_ML_DSA_87)
            ) {
                revert AlgorithmNotDisabled();
            }
            if (!PQVerifierLib.isRotatableHashAnchor(newPrimary.algID)) revert AnchorRequired();
            if (_isAlgorithmDisabled(newPrimary.algID)) revert AlgorithmDisabled();
            if (lockHybridPolicy || newSecondary.pubKey.length != 0 || newSecondaryPopSig.length != 0) {
                revert InvalidAlgorithm();
            }
            newPkHash2 = bytes32(0);
            newBHash = PQVerifierLib.bundleHash(newPrimary.algID, newPkHash1, 0, EMPTY_BYTES_HASH);
            effectiveLock = false;
        } else {
            if (!PQVerifierLib.isHybridLatticeScheme(newPrimary.algID)) revert InvalidAlgorithm();
            if (_isAlgorithmDisabled(newPrimary.algID)) revert AlgorithmDisabled();
            if (!PQVerifierLib.isRotatableHashAnchor(newSecondary.algID)) revert AnchorRequired();
            if (_isAlgorithmDisabled(newSecondary.algID)) revert AlgorithmDisabled();
            newPkHash2 = keccak256(newSecondary.pubKey);
            newBHash = PQVerifierLib.bundleHash(
                newPrimary.algID,
                newPkHash1,
                newSecondary.algID,
                newPkHash2
            );
            effectiveLock = s.isHybridRequired || lockHybridPolicy;
        }

        bytes32 digest = _recoverDigest(curBHash, newBHash, effectiveLock, s.keyNonce, deadlineBlock);

        if (!PQVerifierLib.verifyDigest(s.secondaryAlgID, CTX_RECOVER, currentSecondaryPk, digest, currentSecondarySig)) {
            revert InvalidSignature();
        }
        if (!PQVerifierLib.verifyDigest(newPrimary.algID, CTX_RECOVER, newPrimary.pubKey, digest, newPrimaryPopSig)) {
            revert InvalidSignature();
        }
        if (newSecondary.algID != 0) {
            if (!PQVerifierLib.verifyDigest(newSecondary.algID, CTX_RECOVER, newSecondary.pubKey, digest, newSecondaryPopSig)) {
                revert InvalidSignature();
            }
        }

        uint64 nextNonce = s.keyNonce + 1;
        s.primaryAlgID = newPrimary.algID;
        s.secondaryAlgID = newSecondary.algID;
        s.isHybridRequired = effectiveLock;
        s.primaryPubKeyHash = newPkHash1;
        s.secondaryPubKeyHash = newPkHash2;
        s.keyNonce = nextNonce;

        emit PQKeyRotated(newPrimary.algID, newSecondary.algID, newBHash, effectiveLock, nextNonce);
    }

    // -------------------------------------------------------------------------
    // ERC-1271 Contract Signature Verification (via 0x64000B)
    // -------------------------------------------------------------------------

    /// @notice Validates an application-level signature under ERC-1271 using
    /// 0x64000B with ctx = "IoTeX-PQ-ERC1271-v1". Fails closed by returning
    /// 0xffffffff on malformed ABI payloads instead of reverting.
    function isValidSignature(bytes32 hash, bytes calldata signature) external view returns (bytes4) {
        AccountStorage storage s = _storage();
        if (s.primaryAlgID == 0) {
            return ERC1271_INVALID;
        }
        bytes32 digest = keccak256(
            abi.encodePacked(CTX_ERC1271, uint64(block.chainid), address(this), hash)
        );
        if (s.secondaryAlgID == 0) {
            try this.decodeSingleSig(signature) returns (bytes memory pk, bytes memory sig) {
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

        try this.decodeHybridSig(signature) returns (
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

    function decodeSingleSig(bytes calldata signature)
        external
        pure
        returns (bytes memory pk, bytes memory sig)
    {
        return abi.decode(signature, (bytes, bytes));
    }

    function decodeHybridSig(bytes calldata signature)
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
    /// Checks HASCLAIM against immutable `proofVerifier` for the account's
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
        bytes32 pKeyHash = PQVerifierLib.keyHashFromPubKeyHash(s.primaryAlgID, s.primaryPubKeyHash);
        if (!_hasClaim(verifierClaim, pKeyHash, sigHash)) {
            revert InvalidSignature();
        }
        if (s.secondaryAlgID != 0) {
            bytes32 sKeyHash = PQVerifierLib.keyHashFromPubKeyHash(s.secondaryAlgID, s.secondaryPubKeyHash);
            if (!_hasClaim(verifierClaim, sKeyHash, sigHash)) {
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

    function _setSelfDelegate(address targetImpl) internal {
        if (frameOps == address(0)) revert FrameValidationNotConfigured();
        (bool ok, ) = frameOps.delegatecall(abi.encodePacked(uint8(0x04), targetImpl));
        if (!ok) revert SetDelegateFailed();
    }

    // -------------------------------------------------------------------------
    // Self-Only Execution (EIP-8141 SENDER frames)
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
    // Internal Transcript Helpers (IIP-64 §5.2 & §5.3)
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

    function _recoverDigest(
        bytes32 curBHash,
        bytes32 newBHash,
        bool lockHybridPolicy,
        uint64 nonce,
        uint64 deadlineBlock
    ) internal view returns (bytes32) {
        return keccak256(
            abi.encodePacked(
                CTX_RECOVER,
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
