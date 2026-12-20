// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.24;

/// @title PQKeyRegistry (IIP-64 §4.3)
/// @notice Non-upgradeable singleton system contract deployed at
///         0x0000000000000000000000000000000000640001 at the IIP-64 Stage 1
///         activation fork. Tracks post-quantum account authentication modes
///         and verifies PQ signatures through the 0x64000B precompile (v0x02).
contract PQKeyRegistry {
    // Account mode constants (IIP-64 §4.1)
    uint8 public constant MODE_UNREGISTERED = 0;
    uint8 public constant MODE_TRANSITIONAL_HYBRID = 1;
    uint8 public constant MODE_PQ_ONLY = 2;
    uint8 public constant MODE_NATIVE_PQ = 3;

    // Precompile address for IIP-64 §3 unified PQ verifier (version 0x02)
    address internal constant PQ_VERIFIER = 0x000000000000000000000000000000000064000B;

    // Active Core Hash Anchor scheme IDs permitted as hybrid secondary legs (IIP-64 §2.2)
    uint16 internal constant ALG_SLH_DSA_SHA2_192S = 0x0012;
    uint16 internal constant ALG_SLH_DSA_SHA2_256S = 0x0014;

    // secp256k1n / 2 for low-S ECDSA signature malleability check
    uint256 internal constant SECP256K1_HALF_N =
        0x7FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF5D576E7357A4501DDFE92F46681B20A0;

    // Packed into a single 256-bit storage slot (192 bits used) so iotex-core
    // can read all account metadata via one deterministic SLOAD:
    //   slot = keccak256(abi.encode(account, uint256(0)))
    struct AccountMeta {
        uint16 schemeId;
        uint16 secondarySchemeId;
        uint64 registeredBlock;
        uint64 registrationNonce;
        bool active;
        bool pqOnly;
        bool isNativePQ;
        bool isHybridRequired;
    }

    // Slot 0: packed account metadata
    mapping(address => AccountMeta) internal _meta;
    // Slot 1: primary PQ public key bytes
    mapping(address => bytes) internal _primaryPubKey;
    // Slot 2: secondary PQ public key bytes (empty for single-scheme keys)
    mapping(address => bytes) internal _secondaryPubKey;
    // Slot 3: currently active owner of a keyHash or bundleHash
    mapping(bytes32 => address) public activeKeyOwner;
    // Slot 4: permanent owner binding preventing retired keys from being bound to another account
    mapping(bytes32 => address) public everBoundOwner;

    event KeyRegistered(
        address indexed addr,
        uint16 schemeId,
        uint16 secondarySchemeId,
        bytes32 bundleHash,
        bool hybridRequired,
        bool pqOnly,
        uint64 nonce
    );
    event KeyRotated(
        address indexed addr,
        uint16 newSchemeId,
        uint16 newSecondarySchemeId,
        bytes32 newBundleHash,
        uint64 nonce
    );
    event PQOnlyActivated(address indexed addr, uint64 blockNumber, bool delegationCleared);

    // -------------------------------------------------------------------------
    // Core Views (IIP-64 §4.3 / IIP-65 compatible)
    // -------------------------------------------------------------------------

    function registry(address account)
        external
        view
        returns (
            uint16 schemeId,
            bytes memory publicKey,
            uint16 secondarySchemeId,
            bytes memory secondaryPublicKey,
            uint64 registeredBlock,
            uint64 registrationNonce,
            bool active
        )
    {
        AccountMeta storage m = _meta[account];
        return (
            m.schemeId,
            _primaryPubKey[account],
            m.secondarySchemeId,
            _secondaryPubKey[account],
            m.registeredBlock,
            m.registrationNonce,
            m.active
        );
    }

    function isPQOnly(address account) external view returns (bool) {
        return _meta[account].pqOnly;
    }

    function accountMode(address account) public view returns (uint8) {
        AccountMeta storage m = _meta[account];
        if (!m.active) {
            return MODE_UNREGISTERED;
        }
        if (m.isNativePQ) {
            return MODE_NATIVE_PQ;
        }
        if (m.pqOnly) {
            return MODE_PQ_ONLY;
        }
        return MODE_TRANSITIONAL_HYBRID;
    }

    function isHybridRequired(address account) external view returns (bool) {
        return _meta[account].isHybridRequired;
    }

    // -------------------------------------------------------------------------
    // 1. Initial Enrollment for UNREGISTERED Legacy EOAs (Single PQ Key)
    // -------------------------------------------------------------------------

    function registerDualSignature(
        address addr,
        uint16 schemeId,
        bytes calldata pqPublicKey,
        bool enablePQOnly,
        uint64 deadlineBlock,
        bytes calldata pqSignature,
        bytes calldata ecdsaSignature
    ) external {
        require(addr != address(0), "PQRegistry: zero address");
        require(block.number <= deadlineBlock, "PQRegistry: deadline expired");
        require(schemeId != 0 && pqPublicKey.length > 0, "PQRegistry: invalid scheme");

        AccountMeta storage m = _meta[addr];
        require(!m.active, "PQRegistry: already registered");

        bytes32 bHash = _bundleHash(schemeId, pqPublicKey, 0, "");
        bytes32 digest = _registerDigest(addr, bHash, false, enablePQOnly, m.registrationNonce, deadlineBlock);

        require(_recoverECDSA(digest, ecdsaSignature) == addr, "PQRegistry: invalid ecdsa sig");
        require(
            _verifyPQ(schemeId, "IoTeX-PQ-Register-v1", pqPublicKey, digest, pqSignature),
            "PQRegistry: invalid pq sig"
        );

        _claimKey(addr, _keyHash(schemeId, pqPublicKey));
        _claimKey(addr, bHash);

        uint64 newNonce = m.registrationNonce + 1;
        m.schemeId = schemeId;
        m.secondarySchemeId = 0;
        m.registeredBlock = uint64(block.number);
        m.registrationNonce = newNonce;
        m.active = true;
        m.pqOnly = enablePQOnly;
        m.isNativePQ = false;
        m.isHybridRequired = false;

        _primaryPubKey[addr] = pqPublicKey;
        delete _secondaryPubKey[addr];

        emit KeyRegistered(addr, schemeId, 0, bHash, false, enablePQOnly, newNonce);
        if (enablePQOnly) {
            emit PQOnlyActivated(addr, uint64(block.number), _hasEIP7702Delegation(addr));
        }
    }

    // -------------------------------------------------------------------------
    // 2. Initial Enrollment for UNREGISTERED Legacy EOAs (2-of-2 Hybrid Bundle)
    // -------------------------------------------------------------------------

    function registerHybridBundle(
        address addr,
        uint16 primarySchemeId,
        bytes calldata primaryPublicKey,
        uint16 secondarySchemeId,
        bytes calldata secondaryPublicKey,
        bool lockHybridPolicy,
        bool enablePQOnly,
        uint64 deadlineBlock,
        bytes calldata primarySignature,
        bytes calldata secondarySignature,
        bytes calldata ecdsaSignature
    ) external {
        require(addr != address(0), "PQRegistry: zero address");
        require(block.number <= deadlineBlock, "PQRegistry: deadline expired");
        require(primarySchemeId != 0 && primaryPublicKey.length > 0, "PQRegistry: invalid primary");
        require(_isCoreHashAnchor(secondarySchemeId) && secondaryPublicKey.length > 0, "PQRegistry: invalid anchor");
        require(primarySchemeId != secondarySchemeId, "PQRegistry: same scheme");

        AccountMeta storage m = _meta[addr];
        require(!m.active, "PQRegistry: already registered");

        bytes32 bHash = _bundleHash(primarySchemeId, primaryPublicKey, secondarySchemeId, secondaryPublicKey);
        bytes32 digest =
            _registerDigest(addr, bHash, lockHybridPolicy, enablePQOnly, m.registrationNonce, deadlineBlock);

        require(_recoverECDSA(digest, ecdsaSignature) == addr, "PQRegistry: invalid ecdsa sig");
        require(
            _verifyPQ(primarySchemeId, "IoTeX-PQ-Register-v1", primaryPublicKey, digest, primarySignature),
            "PQRegistry: invalid primary sig"
        );
        require(
            _verifyPQ(secondarySchemeId, "IoTeX-PQ-Register-v1", secondaryPublicKey, digest, secondarySignature),
            "PQRegistry: invalid secondary sig"
        );

        _claimKey(addr, _keyHash(primarySchemeId, primaryPublicKey));
        _claimKey(addr, _keyHash(secondarySchemeId, secondaryPublicKey));
        _claimKey(addr, bHash);

        uint64 newNonce = m.registrationNonce + 1;
        m.schemeId = primarySchemeId;
        m.secondarySchemeId = secondarySchemeId;
        m.registeredBlock = uint64(block.number);
        m.registrationNonce = newNonce;
        m.active = true;
        m.pqOnly = enablePQOnly;
        m.isNativePQ = false;
        m.isHybridRequired = lockHybridPolicy;

        _primaryPubKey[addr] = primaryPublicKey;
        _secondaryPubKey[addr] = secondaryPublicKey;

        emit KeyRegistered(addr, primarySchemeId, secondarySchemeId, bHash, lockHybridPolicy, enablePQOnly, newNonce);
        if (enablePQOnly) {
            emit PQOnlyActivated(addr, uint64(block.number), _hasEIP7702Delegation(addr));
        }
    }

    // -------------------------------------------------------------------------
    // 3. Initial Enrollment for NATIVE_PQ Accounts (No Legacy ECDSA Key)
    // -------------------------------------------------------------------------

    function registerNativePQ(
        uint16 schemeId,
        bytes calldata pqPublicKey,
        uint64 deadlineBlock,
        bytes calldata pqSignature
    ) external returns (address nativeAddr) {
        require(block.number <= deadlineBlock, "PQRegistry: deadline expired");
        require(schemeId != 0 && pqPublicKey.length > 0, "PQRegistry: invalid scheme");

        bytes32 bHash = _bundleHash(schemeId, pqPublicKey, 0, "");
        nativeAddr = _deriveNativeAddr(bHash);
        require(nativeAddr != address(0), "PQRegistry: zero address");
        require(nativeAddr.code.length == 0, "PQRegistry: native addr has code");

        AccountMeta storage m = _meta[nativeAddr];
        require(!m.active && m.registrationNonce == 0, "PQRegistry: already registered");

        bytes32 digest = _registerDigest(nativeAddr, bHash, false, true, 0, deadlineBlock);
        require(
            _verifyPQ(schemeId, "IoTeX-PQ-Register-v1", pqPublicKey, digest, pqSignature),
            "PQRegistry: invalid pq sig"
        );

        _claimKey(nativeAddr, _keyHash(schemeId, pqPublicKey));
        _claimKey(nativeAddr, bHash);

        m.schemeId = schemeId;
        m.secondarySchemeId = 0;
        m.registeredBlock = uint64(block.number);
        m.registrationNonce = 1;
        m.active = true;
        m.pqOnly = true;
        m.isNativePQ = true;
        m.isHybridRequired = false;

        _primaryPubKey[nativeAddr] = pqPublicKey;
        delete _secondaryPubKey[nativeAddr];

        emit KeyRegistered(nativeAddr, schemeId, 0, bHash, false, true, 1);
    }

    function registerNativePQHybrid(
        uint16 primarySchemeId,
        bytes calldata primaryPublicKey,
        uint16 secondarySchemeId,
        bytes calldata secondaryPublicKey,
        bool lockHybridPolicy,
        uint64 deadlineBlock,
        bytes calldata primarySignature,
        bytes calldata secondarySignature
    ) external returns (address nativeAddr) {
        require(block.number <= deadlineBlock, "PQRegistry: deadline expired");
        require(primarySchemeId != 0 && primaryPublicKey.length > 0, "PQRegistry: invalid primary");
        require(_isCoreHashAnchor(secondarySchemeId) && secondaryPublicKey.length > 0, "PQRegistry: invalid anchor");
        require(primarySchemeId != secondarySchemeId, "PQRegistry: same scheme");

        bytes32 bHash = _bundleHash(primarySchemeId, primaryPublicKey, secondarySchemeId, secondaryPublicKey);
        nativeAddr = _deriveNativeAddr(bHash);
        require(nativeAddr != address(0), "PQRegistry: zero address");
        require(nativeAddr.code.length == 0, "PQRegistry: native addr has code");

        AccountMeta storage m = _meta[nativeAddr];
        require(!m.active && m.registrationNonce == 0, "PQRegistry: already registered");

        bytes32 digest = _registerDigest(nativeAddr, bHash, lockHybridPolicy, true, 0, deadlineBlock);
        require(
            _verifyPQ(primarySchemeId, "IoTeX-PQ-Register-v1", primaryPublicKey, digest, primarySignature),
            "PQRegistry: invalid primary sig"
        );
        require(
            _verifyPQ(secondarySchemeId, "IoTeX-PQ-Register-v1", secondaryPublicKey, digest, secondarySignature),
            "PQRegistry: invalid secondary sig"
        );

        _claimKey(nativeAddr, _keyHash(primarySchemeId, primaryPublicKey));
        _claimKey(nativeAddr, _keyHash(secondarySchemeId, secondaryPublicKey));
        _claimKey(nativeAddr, bHash);

        m.schemeId = primarySchemeId;
        m.secondarySchemeId = secondarySchemeId;
        m.registeredBlock = uint64(block.number);
        m.registrationNonce = 1;
        m.active = true;
        m.pqOnly = true;
        m.isNativePQ = true;
        m.isHybridRequired = lockHybridPolicy;

        _primaryPubKey[nativeAddr] = primaryPublicKey;
        _secondaryPubKey[nativeAddr] = secondaryPublicKey;

        emit KeyRegistered(nativeAddr, primarySchemeId, secondarySchemeId, bHash, lockHybridPolicy, true, 1);
    }

    // -------------------------------------------------------------------------
    // 4. Irreversible PQ-Only Activation (TRANSITIONAL_HYBRID -> PQ_ONLY)
    // -------------------------------------------------------------------------

    function activatePQOnly() external {
        address addr = msg.sender;
        AccountMeta storage m = _meta[addr];
        require(m.active && !m.pqOnly, "PQRegistry: not transitional");

        m.pqOnly = true;
        m.registrationNonce += 1;
        emit PQOnlyActivated(addr, uint64(block.number), _hasEIP7702Delegation(addr));
    }

    function activatePQOnlyWithSignature(
        address addr,
        uint64 deadlineBlock,
        bytes calldata primarySignature,
        bytes calldata secondarySignature
    ) external {
        require(block.number <= deadlineBlock, "PQRegistry: deadline expired");
        AccountMeta storage m = _meta[addr];
        require(m.active && !m.pqOnly, "PQRegistry: not transitional");

        bytes memory curPrimary = _primaryPubKey[addr];
        bytes memory curSecondary = _secondaryPubKey[addr];
        bytes32 curBundleHash = _bundleHashMem(m.schemeId, curPrimary, m.secondarySchemeId, curSecondary);

        bytes32 digest = keccak256(
            abi.encodePacked(
                "IoTeX-PQ-Activate-v1",
                uint64(block.chainid),
                address(this),
                addr,
                curBundleHash,
                m.registrationNonce,
                deadlineBlock
            )
        );

        require(
            _verifyPQMem(m.schemeId, "IoTeX-PQ-Activate-v1", curPrimary, digest, primarySignature),
            "PQRegistry: invalid primary sig"
        );
        if (m.secondarySchemeId == 0) {
            require(secondarySignature.length == 0, "PQRegistry: unexpected secondary sig");
        } else {
            require(
                _verifyPQMem(m.secondarySchemeId, "IoTeX-PQ-Activate-v1", curSecondary, digest, secondarySignature),
                "PQRegistry: invalid secondary sig"
            );
        }

        m.pqOnly = true;
        m.registrationNonce += 1;
        emit PQOnlyActivated(addr, uint64(block.number), _hasEIP7702Delegation(addr));
    }

    // -------------------------------------------------------------------------
    // 5. Key Rotation & Monotonic Single-Key -> Hybrid Upgrade
    // -------------------------------------------------------------------------

    function rotateKey(
        address addr,
        uint64 deadlineBlock,
        uint16 newSchemeId,
        bytes calldata newPublicKey,
        bytes calldata currentSignature,
        bytes calldata newKeyPoPSignature
    ) external {
        require(block.number <= deadlineBlock, "PQRegistry: deadline expired");
        require(newSchemeId != 0 && newPublicKey.length > 0, "PQRegistry: invalid scheme");

        AccountMeta storage m = _meta[addr];
        require(m.active, "PQRegistry: not registered");
        require(m.secondarySchemeId == 0 && !m.isHybridRequired, "PQRegistry: hybrid required");

        bytes memory curPrimary = _primaryPubKey[addr];
        bytes32 curBundleHash = _bundleHashMem(m.schemeId, curPrimary, 0, "");
        bytes32 newBundleHash = _bundleHash(newSchemeId, newPublicKey, 0, "");
        require(newBundleHash != curBundleHash, "PQRegistry: same key");

        bytes32 digest = _rotateDigest(addr, curBundleHash, newBundleHash, false, m.registrationNonce, deadlineBlock);

        require(
            _verifyPQMem(m.schemeId, "IoTeX-PQ-Rotate-v1", curPrimary, digest, currentSignature),
            "PQRegistry: invalid current sig"
        );
        require(
            _verifyPQ(newSchemeId, "IoTeX-PQ-Rotate-v1", newPublicKey, digest, newKeyPoPSignature),
            "PQRegistry: invalid new PoP"
        );

        // Retire old active bindings (everBoundOwner stays intact)
        delete activeKeyOwner[_keyHashMem(m.schemeId, curPrimary)];
        delete activeKeyOwner[curBundleHash];

        // Claim new bindings
        _claimKey(addr, _keyHash(newSchemeId, newPublicKey));
        _claimKey(addr, newBundleHash);

        uint64 newNonce = m.registrationNonce + 1;
        m.schemeId = newSchemeId;
        m.registrationNonce = newNonce;
        _primaryPubKey[addr] = newPublicKey;

        emit KeyRotated(addr, newSchemeId, 0, newBundleHash, newNonce);
    }

    function upgradeToHybridBundle(
        address addr,
        uint64 deadlineBlock,
        uint16 newPrimarySchemeId,
        bytes calldata newPrimaryPublicKey,
        uint16 newSecondarySchemeId,
        bytes calldata newSecondaryPublicKey,
        bool lockHybridPolicy,
        bytes calldata currentSingleSignature,
        bytes calldata newPrimaryPoPSignature,
        bytes calldata newSecondaryPoPSignature
    ) external {
        require(block.number <= deadlineBlock, "PQRegistry: deadline expired");
        require(newPrimarySchemeId != 0 && newPrimaryPublicKey.length > 0, "PQRegistry: invalid primary");
        require(
            _isCoreHashAnchor(newSecondarySchemeId) && newSecondaryPublicKey.length > 0,
            "PQRegistry: invalid anchor"
        );
        require(newPrimarySchemeId != newSecondarySchemeId, "PQRegistry: same scheme");

        AccountMeta storage m = _meta[addr];
        require(m.active, "PQRegistry: not registered");
        require(m.secondarySchemeId == 0, "PQRegistry: already hybrid");

        bytes memory curPrimary = _primaryPubKey[addr];
        bytes32 curBundleHash = _bundleHashMem(m.schemeId, curPrimary, 0, "");
        bytes32 newBundleHash =
            _bundleHash(newPrimarySchemeId, newPrimaryPublicKey, newSecondarySchemeId, newSecondaryPublicKey);

        bool nextHybridRequired = m.isHybridRequired || lockHybridPolicy;
        bytes32 digest =
            _rotateDigest(addr, curBundleHash, newBundleHash, nextHybridRequired, m.registrationNonce, deadlineBlock);

        require(
            _verifyPQMem(m.schemeId, "IoTeX-PQ-Rotate-v1", curPrimary, digest, currentSingleSignature),
            "PQRegistry: invalid current sig"
        );
        require(
            _verifyPQ(newPrimarySchemeId, "IoTeX-PQ-Rotate-v1", newPrimaryPublicKey, digest, newPrimaryPoPSignature),
            "PQRegistry: invalid primary PoP"
        );
        require(
            _verifyPQ(
                newSecondarySchemeId, "IoTeX-PQ-Rotate-v1", newSecondaryPublicKey, digest, newSecondaryPoPSignature
            ),
            "PQRegistry: invalid secondary PoP"
        );

        delete activeKeyOwner[_keyHashMem(m.schemeId, curPrimary)];
        delete activeKeyOwner[curBundleHash];

        _claimKey(addr, _keyHash(newPrimarySchemeId, newPrimaryPublicKey));
        _claimKey(addr, _keyHash(newSecondarySchemeId, newSecondaryPublicKey));
        _claimKey(addr, newBundleHash);

        uint64 newNonce = m.registrationNonce + 1;
        m.schemeId = newPrimarySchemeId;
        m.secondarySchemeId = newSecondarySchemeId;
        m.isHybridRequired = nextHybridRequired;
        m.registrationNonce = newNonce;
        _primaryPubKey[addr] = newPrimaryPublicKey;
        _secondaryPubKey[addr] = newSecondaryPublicKey;

        emit KeyRotated(addr, newPrimarySchemeId, newSecondarySchemeId, newBundleHash, newNonce);
    }

    function rotateHybridBundle(
        address addr,
        uint64 deadlineBlock,
        uint16 newPrimarySchemeId,
        bytes calldata newPrimaryPublicKey,
        uint16 newSecondarySchemeId,
        bytes calldata newSecondaryPublicKey,
        bytes calldata currentPrimarySignature,
        bytes calldata currentSecondarySignature,
        bytes calldata newPrimaryPoPSignature,
        bytes calldata newSecondaryPoPSignature
    ) external {
        require(block.number <= deadlineBlock, "PQRegistry: deadline expired");
        require(newPrimarySchemeId != 0 && newPrimaryPublicKey.length > 0, "PQRegistry: invalid primary");
        require(
            _isCoreHashAnchor(newSecondarySchemeId) && newSecondaryPublicKey.length > 0,
            "PQRegistry: invalid anchor"
        );
        require(newPrimarySchemeId != newSecondarySchemeId, "PQRegistry: same scheme");

        AccountMeta storage m = _meta[addr];
        require(m.active && m.secondarySchemeId != 0, "PQRegistry: not hybrid");

        bytes memory curPrimary = _primaryPubKey[addr];
        bytes memory curSecondary = _secondaryPubKey[addr];
        bytes32 curBundleHash = _bundleHashMem(m.schemeId, curPrimary, m.secondarySchemeId, curSecondary);
        bytes32 newBundleHash =
            _bundleHash(newPrimarySchemeId, newPrimaryPublicKey, newSecondarySchemeId, newSecondaryPublicKey);
        require(newBundleHash != curBundleHash, "PQRegistry: same bundle");

        bytes32 digest =
            _rotateDigest(addr, curBundleHash, newBundleHash, m.isHybridRequired, m.registrationNonce, deadlineBlock);

        require(
            _verifyPQMem(m.schemeId, "IoTeX-PQ-Rotate-v1", curPrimary, digest, currentPrimarySignature),
            "PQRegistry: invalid current primary sig"
        );
        require(
            _verifyPQMem(m.secondarySchemeId, "IoTeX-PQ-Rotate-v1", curSecondary, digest, currentSecondarySignature),
            "PQRegistry: invalid current secondary sig"
        );
        require(
            _verifyPQ(newPrimarySchemeId, "IoTeX-PQ-Rotate-v1", newPrimaryPublicKey, digest, newPrimaryPoPSignature),
            "PQRegistry: invalid new primary PoP"
        );
        require(
            _verifyPQ(
                newSecondarySchemeId, "IoTeX-PQ-Rotate-v1", newSecondaryPublicKey, digest, newSecondaryPoPSignature
            ),
            "PQRegistry: invalid new secondary PoP"
        );

        delete activeKeyOwner[_keyHashMem(m.schemeId, curPrimary)];
        delete activeKeyOwner[_keyHashMem(m.secondarySchemeId, curSecondary)];
        delete activeKeyOwner[curBundleHash];

        _claimKey(addr, _keyHash(newPrimarySchemeId, newPrimaryPublicKey));
        _claimKey(addr, _keyHash(newSecondarySchemeId, newSecondaryPublicKey));
        _claimKey(addr, newBundleHash);

        uint64 newNonce = m.registrationNonce + 1;
        m.schemeId = newPrimarySchemeId;
        m.secondarySchemeId = newSecondarySchemeId;
        m.registrationNonce = newNonce;
        _primaryPubKey[addr] = newPrimaryPublicKey;
        _secondaryPubKey[addr] = newSecondaryPublicKey;

        emit KeyRotated(addr, newPrimarySchemeId, newSecondarySchemeId, newBundleHash, newNonce);
    }

    // -------------------------------------------------------------------------
    // Internal Helpers
    // -------------------------------------------------------------------------

    function _isCoreHashAnchor(uint16 schemeId) internal pure returns (bool) {
        return schemeId == ALG_SLH_DSA_SHA2_192S || schemeId == ALG_SLH_DSA_SHA2_256S;
    }

    function _keyHash(uint16 id, bytes calldata pk) internal pure returns (bytes32) {
        return keccak256(abi.encodePacked(id, keccak256(pk)));
    }

    function _keyHashMem(uint16 id, bytes memory pk) internal pure returns (bytes32) {
        return keccak256(abi.encodePacked(id, keccak256(pk)));
    }

    function _bundleHash(uint16 id1, bytes calldata pk1, uint16 id2, bytes memory pk2)
        internal
        pure
        returns (bytes32)
    {
        return keccak256(abi.encodePacked(id1, keccak256(pk1), id2, keccak256(pk2)));
    }

    function _bundleHashMem(uint16 id1, bytes memory pk1, uint16 id2, bytes memory pk2)
        internal
        pure
        returns (bytes32)
    {
        return keccak256(abi.encodePacked(id1, keccak256(pk1), id2, keccak256(pk2)));
    }

    function _deriveNativeAddr(bytes32 bHash) internal view returns (address) {
        return address(
            uint160(uint256(keccak256(abi.encodePacked("IoTeX-PQ-Addr-v1", uint64(block.chainid), bHash))))
        );
    }

    function _registerDigest(
        address addr,
        bytes32 bHash,
        bool lockHybridPolicy,
        bool enablePQOnly,
        uint64 regNonce,
        uint64 deadlineBlock
    ) internal view returns (bytes32) {
        return keccak256(
            abi.encodePacked(
                "IoTeX-PQ-Register-v1",
                uint64(block.chainid),
                address(this),
                addr,
                bHash,
                uint8(lockHybridPolicy ? 1 : 0),
                uint8(enablePQOnly ? 1 : 0),
                regNonce,
                deadlineBlock
            )
        );
    }

    function _rotateDigest(
        address addr,
        bytes32 curBundleHash,
        bytes32 newBundleHash,
        bool lockHybridPolicy,
        uint64 regNonce,
        uint64 deadlineBlock
    ) internal view returns (bytes32) {
        return keccak256(
            abi.encodePacked(
                "IoTeX-PQ-Rotate-v1",
                uint64(block.chainid),
                address(this),
                addr,
                curBundleHash,
                newBundleHash,
                uint8(lockHybridPolicy ? 1 : 0),
                regNonce,
                deadlineBlock
            )
        );
    }

    function _claimKey(address addr, bytes32 h) internal {
        address prevEver = everBoundOwner[h];
        require(prevEver == address(0) || prevEver == addr, "PQRegistry: key bound to another");
        require(activeKeyOwner[h] == address(0), "PQRegistry: key already active");
        activeKeyOwner[h] = addr;
        everBoundOwner[h] = addr;
    }

    function _hasEIP7702Delegation(address addr) internal view returns (bool) {
        bytes memory code = addr.code;
        return code.length == 23 && code[0] == 0xef && code[1] == 0x01 && code[2] == 0x00;
    }

    function _recoverECDSA(bytes32 digest, bytes calldata sig) internal pure returns (address) {
        if (sig.length != 65) {
            return address(0);
        }
        bytes32 r;
        bytes32 s;
        uint8 v;
        assembly {
            r := calldataload(sig.offset)
            s := calldataload(add(sig.offset, 32))
            v := byte(0, calldataload(add(sig.offset, 64)))
        }
        if (v < 27) {
            v += 27;
        }
        if (v != 27 && v != 28) {
            return address(0);
        }
        if (uint256(s) == 0 || uint256(s) > SECP256K1_HALF_N) {
            return address(0);
        }
        return ecrecover(digest, v, r, s);
    }

    function _verifyPQ(
        uint16 algId,
        bytes memory ctx,
        bytes calldata pk,
        bytes32 msgHash,
        bytes calldata sig
    ) internal view returns (bool) {
        if (pk.length > type(uint16).max || ctx.length > type(uint8).max) {
            return false;
        }
        bytes memory frame = abi.encodePacked(
            uint8(0x02),
            algId,
            uint8(ctx.length),
            ctx,
            uint16(pk.length),
            pk,
            uint32(32),
            msgHash,
            uint32(sig.length),
            sig
        );
        (bool ok, bytes memory ret) = PQ_VERIFIER.staticcall(frame);
        return ok && ret.length == 32 && abi.decode(ret, (uint256)) == 1;
    }

    function _verifyPQMem(
        uint16 algId,
        bytes memory ctx,
        bytes memory pk,
        bytes32 msgHash,
        bytes calldata sig
    ) internal view returns (bool) {
        if (pk.length > type(uint16).max || ctx.length > type(uint8).max) {
            return false;
        }
        bytes memory frame = abi.encodePacked(
            uint8(0x02),
            algId,
            uint8(ctx.length),
            ctx,
            uint16(pk.length),
            pk,
            uint32(32),
            msgHash,
            uint32(sig.length),
            sig
        );
        (bool ok, bytes memory ret) = PQ_VERIFIER.staticcall(frame);
        return ok && ret.length == 32 && abi.decode(ret, (uint256)) == 1;
    }
}
