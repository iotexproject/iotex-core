// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.20;

interface ICipherRegistry {
    struct SchemeRecord {
        uint16 schemeId;
        uint8 kind;
        uint8 tier;
        bytes32 codeHash;
        uint32 pubKeyMinBytes;
        uint32 pubKeyMaxBytes;
        uint32 sigMaxBytes;
        uint64 maxVerifyGas;
        address registrant;
        uint64 registeredBlock;
        uint64 tierUpdatedBlock;
        string metadataURI;
    }

    function getScheme(uint16 schemeId) external view returns (SchemeRecord memory);

    /// @notice IIP-67 §3.5 on-chain PubKey-ID cache metadata (reverts for unknown keyId).
    function getPubKeyInfo(bytes32 keyId)
        external
        view
        returns (uint16 schemeId, uint32 pubKeyLength, uint64 registeredBlock);

    /// @notice IIP-67 §3.5 verification of a 32-byte digest under a cached key.
    function verifyByKeyId(bytes32 keyId, bytes32 msgHash, bytes calldata sig) external view returns (bool);
}

/// @title PluggableCipherAccount
/// @notice Ethereum-compatible smart account (EIP-1167 CREATE2 clones, EIP-7702 delegated EOAs,
///         and ERC-4337 v0.7 EntryPoint) authorized by any custom RV64IM or native signature scheme
///         registered in BunkerNet (0x670001) and verified on-chain via IIP-64 PQVerifier (0x64000B).
contract PluggableCipherAccount {
    struct Call {
        address to;
        uint256 value;
        bytes data;
    }

    struct PackedUserOperation {
        address sender;
        uint256 nonce;
        bytes initCode;
        bytes callData;
        bytes32 accountGasLimits;
        uint256 preVerificationGas;
        bytes32 gasFees;
        bytes paymasterAndData;
        bytes signature;
    }

    address public constant PQ_VERIFIER = 0x000000000000000000000000000000000064000B;
    address public constant CIPHER_REGISTRY = 0x0000000000000000000000000000000000670001;
    address public constant CANONICAL_ENTRYPOINT = 0x0000000071727De22E5E9d8BAf0edAc6f37da032;

    uint16 internal constant _SCHEME_SLH_DSA_192S = 0x0012;
    uint8 internal constant _KIND_SIGNATURE = 1;
    uint8 internal constant _TIER_UNREGISTERED = 0;
    uint8 internal constant _TIER_QUARANTINED = 5;
    // IIP-67 §3.5 PubKey-ID cache limits and load-gas schedule mirrored for call-gas forwarding.
    uint256 internal constant _MAX_INLINE_PUBKEY_BYTES = 65535;
    uint256 internal constant _MAX_CACHED_PUBKEY_BYTES = 131072;
    uint256 internal constant _G_PUBKEY_LOAD_BASE = 2100;
    uint256 internal constant _G_PUBKEY_LOAD_WORD = 100;

    bytes4 internal constant _ERC165_INTERFACE = 0x01ffc9a7;
    bytes4 internal constant _ERC1271_MAGIC = 0x1626ba7e;
    bytes4 internal constant _ERC1271_INVALID = 0xffffffff;
    bytes4 internal constant _ERC721_RECEIVER_MAGIC = 0x150b7a02;
    bytes4 internal constant _ERC1155_SINGLE_MAGIC = 0xf23a6e61;
    bytes4 internal constant _ERC1155_BATCH_MAGIC = 0xbc197c81;
    bytes4 internal constant _ERC1155_INTERFACE = 0x4e2312e0;
    uint256 internal constant _SECP256K1_HALF_N =
        0x7FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF5D576E7357A4501DDFE92F46681B20A0;

    address public immutable factory;
    address public immutable entryPoint;

    uint16 public activeSchemeId;
    uint16 public recoverySchemeId;
    uint64 public nonce;
    bool public initialized;
    bytes32 public recoveryPubKeyHash;
    bytes public activePubKey;
    // Appended slot: non-zero selects keyId-reference mode (IIP-67 §3.5); activePubKey is then empty.
    bytes32 public activeKeyId;

    event AccountInitialized(
        uint16 indexed activeSchemeId,
        bytes activePubKey,
        uint16 indexed recoverySchemeId,
        bytes32 recoveryPubKeyHash
    );
    event Executed(
        uint64 indexed nonce,
        address indexed to,
        uint256 value,
        bytes32 dataHash
    );
    event BatchExecuted(
        uint64 indexed nonce,
        uint256 callCount,
        bytes32 callsHash
    );
    event ContractDeployed(
        uint64 indexed nonce,
        address indexed deployed,
        uint256 value,
        bytes32 initCodeHash,
        bytes32 salt,
        bool useCreate2
    );
    event CipherRotated(
        uint64 indexed nonce,
        uint16 indexed oldSchemeId,
        uint16 indexed newSchemeId,
        bytes newPubKey
    );
    event RecoveryRotated(
        uint64 indexed nonce,
        uint16 indexed oldRecoverySchemeId,
        uint16 indexed newRecoverySchemeId,
        bytes32 newRecoveryPubKeyHash
    );
    event AccountInitializedWithKeyId(
        uint16 indexed activeSchemeId,
        bytes32 indexed activeKeyId,
        uint16 indexed recoverySchemeId,
        bytes32 recoveryPubKeyHash
    );
    event CipherRotatedToKeyId(
        uint64 indexed nonce,
        uint16 indexed oldSchemeId,
        uint16 indexed newSchemeId,
        bytes32 newKeyId
    );

    constructor(address _factory, address _entryPoint) {
        factory = _factory;
        entryPoint = _entryPoint == address(0) ? CANONICAL_ENTRYPOINT : _entryPoint;
        // Lock every implementation singleton against direct initialization;
        // EIP-1167 clones and EIP-7702 delegated EOAs read initialized == false from their own storage.
        initialized = true;
    }

    receive() external payable {}

    /// @notice One-time initializer for CREATE2 factory clones and direct EOA self-delegation (EIP-7702).
    function initialize(
        uint16 schemeId,
        bytes calldata pubKey,
        uint16 _recoverySchemeId,
        bytes32 _recoveryPubKeyHash
    ) external {
        require(!initialized, "already initialized");
        require(msg.sender == address(this) || msg.sender == factory, "unauthorized init");
        _commitInitialize(schemeId, pubKey, _recoverySchemeId, _recoveryPubKeyHash);
    }

    /// @notice Sponsored EIP-7702 initialization authenticated by the delegated EOA's secp256k1 signature.
    function initializeWithEOASig(
        uint16 schemeId,
        bytes calldata pubKey,
        uint16 _recoverySchemeId,
        bytes32 _recoveryPubKeyHash,
        uint64 deadline,
        bytes calldata eoaSig
    ) external {
        require(!initialized, "already initialized");
        require(factory == address(0), "only EIP-7702");
        if (deadline != 0) {
            require(block.timestamp <= deadline, "expired");
        }
        bytes32 initDigest = getEIP7702InitDigest(
            schemeId,
            pubKey,
            _recoverySchemeId,
            _recoveryPubKeyHash,
            deadline
        );
        require(_verifyEOASig(initDigest, eoaSig), "invalid eoa signature");
        _commitInitialize(schemeId, pubKey, _recoverySchemeId, _recoveryPubKeyHash);
    }

    function _commitInitialize(
        uint16 schemeId,
        bytes calldata pubKey,
        uint16 _recoverySchemeId,
        bytes32 _recoveryPubKeyHash
    ) internal {
        _validateActiveConfig(schemeId, pubKey);
        _validateRecoveryConfig(_recoverySchemeId, _recoveryPubKeyHash);

        initialized = true;
        activeSchemeId = schemeId;
        activePubKey = pubKey;
        recoverySchemeId = _recoverySchemeId;
        recoveryPubKeyHash = _recoveryPubKeyHash;

        emit AccountInitialized(schemeId, pubKey, _recoverySchemeId, _recoveryPubKeyHash);
    }

    /// @notice One-time keyId-reference initializer (IIP-67 §3.5) for factory clones and EIP-7702
    ///         self-delegation. The active scheme is the one bound into the registered keyId.
    function initializeWithKeyId(
        bytes32 keyId,
        uint16 _recoverySchemeId,
        bytes32 _recoveryPubKeyHash
    ) external {
        require(!initialized, "already initialized");
        require(msg.sender == address(this) || msg.sender == factory, "unauthorized init");
        uint16 schemeId = _validateKeyIdConfig(keyId);
        _validateRecoveryConfig(_recoverySchemeId, _recoveryPubKeyHash);

        initialized = true;
        activeSchemeId = schemeId;
        activeKeyId = keyId;
        recoverySchemeId = _recoverySchemeId;
        recoveryPubKeyHash = _recoveryPubKeyHash;

        emit AccountInitializedWithKeyId(schemeId, keyId, _recoverySchemeId, _recoveryPubKeyHash);
    }

    /// @notice Computes the domain-separated digest signed by an EIP-7702 EOA for sponsored initialization.
    function getEIP7702InitDigest(
        uint16 schemeId,
        bytes calldata pubKey,
        uint16 _recoverySchemeId,
        bytes32 _recoveryPubKeyHash,
        uint64 deadline
    ) public view returns (bytes32) {
        return keccak256(
            abi.encode(
                "IOTEX_BUNKERNET_EIP7702_INIT_V1",
                block.chainid,
                address(this),
                schemeId,
                keccak256(pubKey),
                _recoverySchemeId,
                _recoveryPubKeyHash,
                deadline
            )
        );
    }

    /// @notice Computes the domain-separated 32-byte SHA-256 intent digest passed to 0x64000B.
    function getIntentDigest(
        address to,
        uint256 value,
        bytes calldata data,
        uint64 _nonce,
        uint64 deadline
    ) public view returns (bytes32) {
        return sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_ACCOUNT_V1",
                uint64(block.chainid),
                address(this),
                _nonce,
                to,
                value,
                keccak256(data),
                deadline
            )
        );
    }

    /// @notice Computes the domain-separated 32-byte SHA-256 batch execution digest passed to 0x64000B.
    function getBatchDigest(
        Call[] calldata calls,
        uint64 _nonce,
        uint64 deadline
    ) public view returns (bytes32) {
        bytes32 callsHash = _hashCalls(calls);
        return sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_BATCH_V1",
                uint64(block.chainid),
                address(this),
                _nonce,
                uint32(calls.length),
                callsHash,
                deadline
            )
        );
    }

    /// @notice Computes the domain-separated 32-byte SHA-256 contract deployment digest passed to 0x64000B.
    function getDeployDigest(
        uint256 value,
        bytes calldata initCode,
        bytes32 salt,
        bool useCreate2,
        uint64 _nonce,
        uint64 deadline
    ) public view returns (bytes32) {
        return sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_DEPLOY_V1",
                uint64(block.chainid),
                address(this),
                _nonce,
                value,
                keccak256(initCode),
                salt,
                useCreate2,
                deadline
            )
        );
    }

    /// @notice Computes the domain-separated 32-byte SHA-256 cipher-rotation digest.
    function getRotateDigest(
        uint16 newSchemeId,
        bytes calldata newPubKey,
        uint64 _nonce,
        uint64 deadline
    ) public view returns (bytes32) {
        return sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_ROTATE_V1",
                uint64(block.chainid),
                address(this),
                _nonce,
                newSchemeId,
                keccak256(newPubKey),
                deadline
            )
        );
    }

    /// @notice Computes the domain-separated 32-byte SHA-256 rotation-to-cached-key digest (IIP-67 §3.5).
    function getRotateKeyIdDigest(
        bytes32 newKeyId,
        uint64 _nonce,
        uint64 deadline
    ) public view returns (bytes32) {
        return sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_ROTATE_KEYID_V1",
                uint64(block.chainid),
                address(this),
                _nonce,
                newKeyId,
                deadline
            )
        );
    }

    /// @notice Computes the domain-separated 32-byte SHA-256 recovery-rotation digest.
    function getRotateRecoveryDigest(
        uint16 newRecoverySchemeId,
        bytes32 newRecoveryPubKeyHash,
        uint64 _nonce,
        uint64 deadline
    ) public view returns (bytes32) {
        return sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_ROTATE_RECOVERY_V1",
                uint64(block.chainid),
                address(this),
                _nonce,
                newRecoverySchemeId,
                newRecoveryPubKeyHash,
                deadline
            )
        );
    }

    /// @notice Computes the domain-separated 32-byte SHA-256 quarantined-recovery replacement digest.
    function getReplaceRecoveryDigest(
        uint16 newRecoverySchemeId,
        bytes32 newRecoveryPubKeyHash,
        uint64 _nonce,
        uint64 deadline
    ) public view returns (bytes32) {
        return sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_REPLACE_RECOVERY_V1",
                uint64(block.chainid),
                address(this),
                _nonce,
                newRecoverySchemeId,
                newRecoveryPubKeyHash,
                deadline
            )
        );
    }

    /// @notice Computes the domain-separated 32-byte SHA-256 ERC-1271 digest.
    function getERC1271Digest(bytes32 hash) public view returns (bytes32) {
        return sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_ERC1271_V1",
                uint64(block.chainid),
                address(this),
                hash
            )
        );
    }

    /// @notice Computes the domain-separated 32-byte SHA-256 ERC-4337 UserOperation digest.
    function getUserOpDigest(bytes32 userOpHash) public view returns (bytes32) {
        return sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_USEROP_V1",
                uint64(block.chainid),
                address(this),
                userOpHash
            )
        );
    }

    /// @notice Executes an arbitrary call or native IOTX transfer signed by activeSchemeId.
    ///         Any relayer or gas sponsor may submit the transaction.
    function executeWithCipher(
        address to,
        uint256 value,
        bytes calldata data,
        uint64 deadline,
        bytes calldata sig
    ) external returns (bytes memory) {
        require(initialized, "not initialized");
        if (deadline != 0) {
            require(block.timestamp <= deadline, "expired");
        }
        uint64 currentNonce = nonce;
        bytes32 digest = getIntentDigest(to, value, data, currentNonce, deadline);
        // CEI: consume nonce before external calls.
        nonce = currentNonce + 1;
        require(_verifyPQActive(digest, sig), "invalid signature");

        bytes memory result = _call(to, value, data);
        emit Executed(currentNonce, to, value, keccak256(data));
        return result;
    }

    /// @notice Atomically executes a batch of calls signed by activeSchemeId.
    function executeBatchWithCipher(
        Call[] calldata calls,
        uint64 deadline,
        bytes calldata sig
    ) external returns (bytes[] memory results) {
        require(initialized, "not initialized");
        require(calls.length > 0 && calls.length <= type(uint32).max, "invalid batch length");
        if (deadline != 0) {
            require(block.timestamp <= deadline, "expired");
        }
        uint64 currentNonce = nonce;
        bytes32 callsHash = _hashCalls(calls);
        bytes32 digest = sha256(
            abi.encodePacked(
                "IOTEX_BUNKERNET_BATCH_V1",
                uint64(block.chainid),
                address(this),
                currentNonce,
                uint32(calls.length),
                callsHash,
                deadline
            )
        );
        nonce = currentNonce + 1;
        require(_verifyPQActive(digest, sig), "invalid signature");

        results = new bytes[](calls.length);
        for (uint256 i = 0; i < calls.length; i++) {
            results[i] = _call(calls[i].to, calls[i].value, calls[i].data);
        }
        emit BatchExecuted(currentNonce, calls.length, callsHash);
    }

    /// @notice Deploys a contract directly from address(this) via CREATE2 signed by activeSchemeId.
    function deployCreate2WithCipher(
        uint256 value,
        bytes calldata initCode,
        bytes32 salt,
        uint64 deadline,
        bytes calldata sig
    ) external returns (address deployed) {
        return _deployWithCipher(value, initCode, salt, true, deadline, sig);
    }

    /// @notice Deploys a contract directly from address(this) via CREATE or CREATE2 signed by activeSchemeId.
    function deployContractWithCipher(
        uint256 value,
        bytes calldata initCode,
        bytes32 salt,
        bool useCreate2,
        uint64 deadline,
        bytes calldata sig
    ) external returns (address deployed) {
        return _deployWithCipher(value, initCode, salt, useCreate2, deadline, sig);
    }

    function _deployWithCipher(
        uint256 value,
        bytes calldata initCode,
        bytes32 salt,
        bool useCreate2,
        uint64 deadline,
        bytes calldata sig
    ) internal returns (address deployed) {
        require(initialized, "not initialized");
        require(initCode.length > 0, "empty initCode");
        if (deadline != 0) {
            require(block.timestamp <= deadline, "expired");
        }
        uint64 currentNonce = nonce;
        bytes32 digest = getDeployDigest(value, initCode, salt, useCreate2, currentNonce, deadline);
        nonce = currentNonce + 1;
        require(_verifyPQActive(digest, sig), "invalid signature");
        require(address(this).balance >= value, "insufficient balance");

        bytes memory code = initCode;
        if (useCreate2) {
            assembly {
                deployed := create2(value, add(code, 32), mload(code), salt)
            }
        } else {
            assembly {
                deployed := create(value, add(code, 32), mload(code))
            }
        }
        if (deployed == address(0)) {
            assembly {
                let sz := returndatasize()
                if gt(sz, 0) {
                    let ptr := mload(0x40)
                    returndatacopy(ptr, 0, sz)
                    revert(ptr, sz)
                }
            }
            revert("deploy failed");
        }
        emit ContractDeployed(currentNonce, deployed, value, keccak256(initCode), salt, useCreate2);
    }

    /// @notice ERC-4337 v0.7 IAccount.validateUserOp restricted to configured EntryPoint.
    function validateUserOp(
        PackedUserOperation calldata userOp,
        bytes32 userOpHash,
        uint256 missingAccountFunds
    ) external returns (uint256 validationData) {
        require(msg.sender == entryPoint, "only entryPoint");
        if (!initialized || userOp.sender != address(this)) {
            return 1;
        }
        bytes32 digest = getUserOpDigest(userOpHash);
        validationData = _verifyPQActive(digest, userOp.signature) ? 0 : 1;
        if (missingAccountFunds > 0) {
            // ERC-4337 v0.7: always attempt prefund payment before returning validationData
            // so dummy-signature gas estimation / simulation succeeds past AA21 checks.
            (bool ok, ) = payable(msg.sender).call{value: missingAccountFunds}("");
            (ok);
        }
        return validationData;
    }

    /// @notice EntryPoint-authorized single call execution for ERC-4337 user operations.
    function execute(
        address to,
        uint256 value,
        bytes calldata data
    ) external returns (bytes memory) {
        require(initialized, "not initialized");
        require(msg.sender == entryPoint || msg.sender == address(this), "only entryPoint or self");
        bytes memory result = _call(to, value, data);
        emit Executed(nonce, to, value, keccak256(data));
        return result;
    }

    /// @notice EntryPoint-authorized atomic batch execution for ERC-4337 user operations.
    function executeBatch(Call[] calldata calls) external returns (bytes[] memory results) {
        require(initialized, "not initialized");
        require(msg.sender == entryPoint || msg.sender == address(this), "only entryPoint or self");
        require(calls.length > 0 && calls.length <= type(uint32).max, "invalid batch length");
        results = new bytes[](calls.length);
        for (uint256 i = 0; i < calls.length; i++) {
            results[i] = _call(calls[i].to, calls[i].value, calls[i].data);
        }
        emit BatchExecuted(nonce, calls.length, _hashCalls(calls));
    }

    /// @notice Rotates activeSchemeId and activePubKey using the committed recovery cipher key.
    function rotateCipher(
        uint16 newSchemeId,
        bytes calldata newPubKey,
        uint64 deadline,
        bytes calldata recoveryPubKey,
        bytes calldata recoverySig
    ) external {
        require(initialized, "not initialized");
        _validateActiveConfig(newSchemeId, newPubKey);
        require(recoverySchemeId != 0 && recoveryPubKeyHash != bytes32(0), "recovery disabled");
        require(keccak256(recoveryPubKey) == recoveryPubKeyHash, "recovery key mismatch");
        if (deadline != 0) {
            require(block.timestamp <= deadline, "expired");
        }
        uint64 currentNonce = nonce;
        bytes32 rotDigest = getRotateDigest(newSchemeId, newPubKey, currentNonce, deadline);
        nonce = currentNonce + 1;
        require(
            _verifyPQCalldata(recoverySchemeId, recoveryPubKey, rotDigest, recoverySig),
            "invalid recovery signature"
        );

        uint16 oldSchemeId = activeSchemeId;
        activeSchemeId = newSchemeId;
        activePubKey = newPubKey;
        if (activeKeyId != bytes32(0)) {
            activeKeyId = bytes32(0);
        }

        emit CipherRotated(currentNonce, oldSchemeId, newSchemeId, newPubKey);
    }

    /// @notice Rotates the active key to a registered cached keyId (IIP-67 §3.5) using the recovery key.
    function rotateCipherToKeyId(
        bytes32 newKeyId,
        uint64 deadline,
        bytes calldata recoveryPubKey,
        bytes calldata recoverySig
    ) external {
        require(initialized, "not initialized");
        uint16 newSchemeId = _validateKeyIdConfig(newKeyId);
        require(recoverySchemeId != 0 && recoveryPubKeyHash != bytes32(0), "recovery disabled");
        require(keccak256(recoveryPubKey) == recoveryPubKeyHash, "recovery key mismatch");
        if (deadline != 0) {
            require(block.timestamp <= deadline, "expired");
        }
        uint64 currentNonce = nonce;
        bytes32 rotDigest = getRotateKeyIdDigest(newKeyId, currentNonce, deadline);
        nonce = currentNonce + 1;
        require(
            _verifyPQCalldata(recoverySchemeId, recoveryPubKey, rotDigest, recoverySig),
            "invalid recovery signature"
        );

        uint16 oldSchemeId = activeSchemeId;
        activeSchemeId = newSchemeId;
        activeKeyId = newKeyId;
        delete activePubKey;

        emit CipherRotatedToKeyId(currentNonce, oldSchemeId, newSchemeId, newKeyId);
    }

    /// @notice Rotates or revokes the recovery cipher configuration using the current recovery key.
    function rotateRecovery(
        uint16 newRecoverySchemeId,
        bytes32 newRecoveryPubKeyHash,
        uint64 deadline,
        bytes calldata currentRecoveryPubKey,
        bytes calldata currentRecoverySig
    ) external {
        require(initialized, "not initialized");
        require(recoverySchemeId != 0 && recoveryPubKeyHash != bytes32(0), "recovery disabled");
        require(keccak256(currentRecoveryPubKey) == recoveryPubKeyHash, "recovery key mismatch");
        _validateRecoveryConfig(newRecoverySchemeId, newRecoveryPubKeyHash);
        if (deadline != 0) {
            require(block.timestamp <= deadline, "expired");
        }
        uint64 currentNonce = nonce;
        bytes32 digest = getRotateRecoveryDigest(
            newRecoverySchemeId,
            newRecoveryPubKeyHash,
            currentNonce,
            deadline
        );
        nonce = currentNonce + 1;
        require(
            _verifyPQCalldata(recoverySchemeId, currentRecoveryPubKey, digest, currentRecoverySig),
            "invalid recovery signature"
        );

        uint16 oldRecoverySchemeId = recoverySchemeId;
        recoverySchemeId = newRecoverySchemeId;
        recoveryPubKeyHash = newRecoveryPubKeyHash;

        emit RecoveryRotated(currentNonce, oldRecoverySchemeId, newRecoverySchemeId, newRecoveryPubKeyHash);
    }

    /// @notice Allows the active key to replace recovery only when no recovery key is set
    ///         or the current recovery scheme has entered Tier3Quarantined.
    function replaceQuarantinedRecoveryWithActive(
        uint16 newRecoverySchemeId,
        bytes32 newRecoveryPubKeyHash,
        uint64 deadline,
        bytes calldata activeSig
    ) external {
        require(initialized, "not initialized");
        if (recoveryPubKeyHash != bytes32(0)) {
            (bool exists, ICipherRegistry.SchemeRecord memory oldRec) = _queryScheme(recoverySchemeId);
            require(
                !exists || oldRec.tier == _TIER_QUARANTINED || oldRec.kind != _KIND_SIGNATURE,
                "recovery scheme not quarantined"
            );
        }
        _validateRecoveryConfig(newRecoverySchemeId, newRecoveryPubKeyHash);
        if (deadline != 0) {
            require(block.timestamp <= deadline, "expired");
        }
        uint64 currentNonce = nonce;
        bytes32 digest = getReplaceRecoveryDigest(
            newRecoverySchemeId,
            newRecoveryPubKeyHash,
            currentNonce,
            deadline
        );
        nonce = currentNonce + 1;
        require(
            _verifyPQActive(digest, activeSig),
            "invalid signature"
        );

        uint16 oldRecoverySchemeId = recoverySchemeId;
        recoverySchemeId = newRecoverySchemeId;
        recoveryPubKeyHash = newRecoveryPubKeyHash;

        emit RecoveryRotated(currentNonce, oldRecoverySchemeId, newRecoverySchemeId, newRecoveryPubKeyHash);
    }

    /// @notice ERC-1271 signature validation backed by IIP-64 PQVerifier (0x64000B).
    function isValidSignature(bytes32 hash, bytes calldata sig) external view returns (bytes4) {
        if (!initialized) {
            return _ERC1271_INVALID;
        }
        bytes32 digest = getERC1271Digest(hash);
        if (_verifyPQActive(digest, sig)) {
            return _ERC1271_MAGIC;
        }
        return _ERC1271_INVALID;
    }

    /// @notice ERC-165 interface advertisement for ERC-165, ERC-1271, ERC-721Receiver, and ERC-1155Receiver.
    function supportsInterface(bytes4 interfaceId) external pure returns (bool) {
        return interfaceId == _ERC165_INTERFACE
            || interfaceId == _ERC1271_MAGIC
            || interfaceId == _ERC721_RECEIVER_MAGIC
            || interfaceId == _ERC1155_INTERFACE;
    }

    /// @notice ERC-721 safe transfer/mint callback.
    function onERC721Received(address, address, uint256, bytes calldata) external pure returns (bytes4) {
        return _ERC721_RECEIVER_MAGIC;
    }

    /// @notice ERC-1155 single safe transfer/mint callback.
    function onERC1155Received(address, address, uint256, uint256, bytes calldata) external pure returns (bytes4) {
        return _ERC1155_SINGLE_MAGIC;
    }

    /// @notice ERC-1155 batch safe transfer/mint callback.
    function onERC1155BatchReceived(
        address,
        address,
        uint256[] calldata,
        uint256[] calldata,
        bytes calldata
    ) external pure returns (bytes4) {
        return _ERC1155_BATCH_MAGIC;
    }

    function _call(address to, uint256 value, bytes calldata data) internal returns (bytes memory) {
        require(to != address(0) || data.length == 0, "use deployContractWithCipher");
        (bool success, bytes memory result) = to.call{value: value}(data);
        if (!success) {
            assembly {
                revert(add(result, 32), mload(result))
            }
        }
        return result;
    }

    function _hashCalls(Call[] calldata calls) internal pure returns (bytes32) {
        bytes memory packedCalls = new bytes(calls.length * 32);
        for (uint256 i = 0; i < calls.length; i++) {
            bytes32 itemHash = keccak256(
                abi.encodePacked(calls[i].to, calls[i].value, keccak256(calls[i].data))
            );
            assembly {
                mstore(add(add(packedCalls, 32), mul(i, 32)), itemHash)
            }
        }
        return keccak256(packedCalls);
    }

    function _queryScheme(uint16 schemeId)
        internal
        view
        returns (bool exists, ICipherRegistry.SchemeRecord memory rec)
    {
        if (schemeId == 0) {
            return (false, rec);
        }
        try ICipherRegistry(CIPHER_REGISTRY).getScheme(schemeId) returns (
            ICipherRegistry.SchemeRecord memory fetched
        ) {
            if (fetched.schemeId != schemeId) {
                return (false, rec);
            }
            return (true, fetched);
        } catch {
            return (false, rec);
        }
    }

    function _isUsableSignatureScheme(ICipherRegistry.SchemeRecord memory rec) internal pure returns (bool) {
        return _isUsableScheme(rec, _MAX_INLINE_PUBKEY_BYTES);
    }

    function _isUsableScheme(ICipherRegistry.SchemeRecord memory rec, uint256 maxPubKeyBytes)
        internal
        pure
        returns (bool)
    {
        return rec.kind == _KIND_SIGNATURE
            && rec.tier != _TIER_UNREGISTERED
            && rec.tier != _TIER_QUARANTINED
            && rec.pubKeyMinBytes > 0
            && rec.pubKeyMaxBytes >= rec.pubKeyMinBytes
            && rec.pubKeyMaxBytes <= maxPubKeyBytes
            && rec.sigMaxBytes > 0
            && rec.sigMaxBytes <= 65535;
    }

    /// @dev Resolves a cached keyId to its bound scheme and checks scheme usability and key length bounds.
    function _validateKeyIdConfig(bytes32 keyId) internal view returns (uint16 schemeId) {
        require(keyId != bytes32(0), "unregistered keyId");
        uint32 pkLen;
        try ICipherRegistry(CIPHER_REGISTRY).getPubKeyInfo(keyId) returns (
            uint16 sid,
            uint32 len,
            uint64
        ) {
            schemeId = sid;
            pkLen = len;
        } catch {
            revert("unregistered keyId");
        }
        (bool exists, ICipherRegistry.SchemeRecord memory rec) = _queryScheme(schemeId);
        require(exists, "unregistered scheme");
        require(_isUsableScheme(rec, _MAX_CACHED_PUBKEY_BYTES), "unusable scheme");
        require(pkLen >= rec.pubKeyMinBytes && pkLen <= rec.pubKeyMaxBytes, "invalid pubkey length");
    }

    function _validateActiveConfig(uint16 schemeId, bytes calldata pubKey) internal view {
        (bool exists, ICipherRegistry.SchemeRecord memory rec) = _queryScheme(schemeId);
        require(exists, "unregistered scheme");
        require(_isUsableSignatureScheme(rec), "unusable scheme");
        require(
            pubKey.length >= rec.pubKeyMinBytes && pubKey.length <= rec.pubKeyMaxBytes,
            "invalid pubkey length"
        );
    }

    function _validateRecoveryConfig(uint16 _recoverySchemeId, bytes32 _recoveryPubKeyHash) internal view {
        if (_recoveryPubKeyHash == bytes32(0)) {
            require(_recoverySchemeId == 0, "unexpected recovery scheme");
            return;
        }
        (bool exists, ICipherRegistry.SchemeRecord memory rec) = _queryScheme(_recoverySchemeId);
        require(exists, "unregistered recovery scheme");
        require(_isUsableSignatureScheme(rec), "unusable recovery scheme");
    }

    function _verifyEOASig(bytes32 digest, bytes calldata sig) internal view returns (bool) {
        if (sig.length != 65) {
            return false;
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
            return false;
        }
        if (uint256(s) == 0 || uint256(s) > _SECP256K1_HALF_N) {
            return false;
        }
        address recovered = ecrecover(digest, v, r, s);
        return recovered != address(0) && recovered == address(this);
    }

    function _preflightVerify(uint16 schemeId, bytes calldata sig, uint256 maxPubKeyBytes)
        internal
        view
        returns (bool ok, uint256 callGas, ICipherRegistry.SchemeRecord memory rec)
    {
        if (sig.length == 0 || sig.length > 65535) {
            return (false, 0, rec);
        }
        (bool exists, ICipherRegistry.SchemeRecord memory fetched) = _queryScheme(schemeId);
        if (!exists || !_isUsableScheme(fetched, maxPubKeyBytes)) {
            return (false, 0, rec);
        }
        if (sig.length > fetched.sigMaxBytes) {
            return (false, 0, rec);
        }
        if (schemeId == _SCHEME_SLH_DSA_192S && sig.length != fetched.sigMaxBytes) {
            return (false, 0, rec);
        }

        // Avoid gasleft() arithmetic here so ERC-4337 (ERC-7562 OP-012) validation never
        // violates the rule restricting GAS to immediate *CALL gas arguments; EIP-150
        // automatically retains 1/64th of caller gas on STATICCALL exit/OOG.
        callGas = uint256(fetched.maxVerifyGas) + 50000;
        return (true, callGas, fetched);
    }

    function _verifyPQActive(bytes32 digest, bytes calldata sig) internal view returns (bool) {
        uint16 schemeId = activeSchemeId;
        bytes32 keyId = activeKeyId;
        if (keyId != bytes32(0)) {
            return _verifyByKeyId(schemeId, keyId, digest, sig);
        }
        (bool ok, uint256 callGas, ICipherRegistry.SchemeRecord memory rec) =
            _preflightVerify(schemeId, sig, _MAX_INLINE_PUBKEY_BYTES);
        if (!ok) {
            return false;
        }
        bytes memory pk = activePubKey;
        if (pk.length < rec.pubKeyMinBytes || pk.length > rec.pubKeyMaxBytes) {
            return false;
        }
        return _packAndCallPQVerifier(schemeId, pk, digest, sig, callGas);
    }

    /// @dev keyId-reference verification via CipherRegistry.verifyByKeyId (IIP-67 §3.5). The forwarded
    ///      gas adds the cached-key load and ABI input costs to the inline preflight budget.
    function _verifyByKeyId(
        uint16 schemeId,
        bytes32 keyId,
        bytes32 digest,
        bytes calldata sig
    ) internal view returns (bool) {
        (bool ok, uint256 callGas, ICipherRegistry.SchemeRecord memory rec) =
            _preflightVerify(schemeId, sig, _MAX_CACHED_PUBKEY_BYTES);
        if (!ok) {
            return false;
        }
        callGas += _G_PUBKEY_LOAD_BASE
            + ((uint256(rec.pubKeyMaxBytes) + 31) / 32) * _G_PUBKEY_LOAD_WORD
            + (sig.length + 164) * 16;
        (bool success, bytes memory ret) = CIPHER_REGISTRY.staticcall{gas: callGas}(
            abi.encodeWithSelector(ICipherRegistry.verifyByKeyId.selector, keyId, digest, sig)
        );
        if (!success || ret.length != 32) {
            return false;
        }
        return abi.decode(ret, (uint256)) == 1;
    }

    function _verifyPQCalldata(
        uint16 schemeId,
        bytes calldata pk,
        bytes32 digest,
        bytes calldata sig
    ) internal view returns (bool) {
        (bool ok, uint256 callGas, ICipherRegistry.SchemeRecord memory rec) =
            _preflightVerify(schemeId, sig, _MAX_INLINE_PUBKEY_BYTES);
        if (!ok || pk.length < rec.pubKeyMinBytes || pk.length > rec.pubKeyMaxBytes) {
            return false;
        }
        return _packAndCallPQVerifier(schemeId, pk, digest, sig, callGas);
    }

    function _packAndCallPQVerifier(
        uint16 schemeId,
        bytes memory pk,
        bytes32 digest,
        bytes calldata sig,
        uint256 callGas
    ) internal view returns (bool) {
        bool ok;
        uint256 outWord;
        uint256 retSize;
        assembly {
            let pkLen := mload(pk)
            let sigLen := sig.length
            let totalLen := add(41, add(pkLen, sigLen))
            let ptr := mload(0x40)
            let alloc := and(add(add(totalLen, 32), 31), not(31))
            mstore(0x40, add(ptr, alloc))

            mstore8(ptr, 1)
            mstore8(add(ptr, 1), shr(8, schemeId))
            mstore8(add(ptr, 2), and(schemeId, 0xff))
            mstore8(add(ptr, 3), shr(8, pkLen))
            mstore8(add(ptr, 4), and(pkLen, 0xff))

            let pkDest := add(ptr, 5)
            let pkSrc := add(pk, 32)
            for { let i := 0 } lt(i, pkLen) { i := add(i, 32) } {
                mstore(add(pkDest, i), mload(add(pkSrc, i)))
            }

            let cur := add(pkDest, pkLen)
            mstore8(cur, 0)
            mstore8(add(cur, 1), 32)
            mstore(add(cur, 2), digest)
            mstore8(add(cur, 34), shr(8, sigLen))
            mstore8(add(cur, 35), and(sigLen, 0xff))
            calldatacopy(add(cur, 36), sig.offset, sigLen)

            mstore(0x00, 0)
            ok := staticcall(callGas, 0x000000000000000000000000000000000064000B, ptr, totalLen, 0x00, 0x20)
            retSize := returndatasize()
            outWord := mload(0x00)
        }
        if (!ok || retSize != 32) {
            return false;
        }
        return outWord == 1;
    }
}

/// @title CipherAccountFactory
/// @notice Deterministic EIP-1167 CREATE2 factory for PluggableCipherAccount and EIP-7702 singleton host.
contract CipherAccountFactory {
    address public constant CANONICAL_ENTRYPOINT = 0x0000000071727De22E5E9d8BAf0edAc6f37da032;
    // Domain tag separating keyId-mode CREATE2 salts from inline-key salts (IIP-67 §3.5).
    bytes32 internal constant _KEYID_SALT_TAG = keccak256("IOTEX_BUNKERNET_KEYID_ACCOUNT_V1");

    // Nonce 1: factory-bound implementation used by 45-byte EIP-1167 CREATE2 clones.
    address public immutable accountImplementation;
    // Nonce 2: factory-less singleton used by EIP-7702 delegated EOAs.
    address public immutable implementation;

    event AccountCreated(
        address indexed account,
        uint16 indexed schemeId,
        bytes32 indexed pubKeyHash,
        uint16 recoverySchemeId,
        bytes32 recoveryPubKeyHash,
        bytes32 salt
    );
    event AccountCreatedWithKeyId(
        address indexed account,
        uint16 indexed schemeId,
        bytes32 indexed keyId,
        uint16 recoverySchemeId,
        bytes32 recoveryPubKeyHash,
        bytes32 salt
    );

    constructor() {
        bytes memory creationCode = type(PluggableCipherAccount).creationCode;
        accountImplementation = _deployImpl(creationCode, address(this), CANONICAL_ENTRYPOINT);
        implementation = _deployImpl(creationCode, address(0), CANONICAL_ENTRYPOINT);
    }

    function _deployImpl(
        bytes memory creationCode,
        address _factory,
        address _entryPoint
    ) internal returns (address addr) {
        bytes memory code = abi.encodePacked(creationCode, abi.encode(_factory, _entryPoint));
        assembly {
            addr := create(0, add(code, 32), mload(code))
        }
        require(addr != address(0), "impl deploy failed");
    }

    /// @notice Returns the canonical 55-byte EIP-1167 creation code targeting `impl`.
    function cloneInitCode(address impl) public pure returns (bytes memory) {
        return abi.encodePacked(
            hex"3d602d80600a3d3981f3363d3d373d3d3d363d73",
            impl,
            hex"5af43d82803e903d91602b57fd5bf3"
        );
    }

    /// @notice Computes the counterfactual CREATE2 address for an EIP-1167 PluggableCipherAccount clone.
    function computeAddress(
        uint16 schemeId,
        bytes calldata pubKey,
        uint16 recoverySchemeId,
        bytes32 recoveryPubKeyHash,
        bytes32 userSalt
    ) public view returns (address) {
        bytes32 salt = keccak256(
            abi.encode(schemeId, keccak256(pubKey), recoverySchemeId, recoveryPubKeyHash, userSalt)
        );
        bytes32 initCodeHash = keccak256(cloneInitCode(accountImplementation));
        return address(
            uint160(uint256(keccak256(abi.encodePacked(bytes1(0xff), address(this), salt, initCodeHash))))
        );
    }

    /// @notice Deploys and initializes a 45-byte EIP-1167 clone at its deterministic CREATE2 address.
    function createAccount(
        uint16 schemeId,
        bytes calldata pubKey,
        uint16 recoverySchemeId,
        bytes32 recoveryPubKeyHash,
        bytes32 userSalt
    ) external payable returns (address account) {
        bytes32 salt = keccak256(
            abi.encode(schemeId, keccak256(pubKey), recoverySchemeId, recoveryPubKeyHash, userSalt)
        );
        account = computeAddress(schemeId, pubKey, recoverySchemeId, recoveryPubKeyHash, userSalt);
        if (account.code.length == 0) {
            bytes memory initCode = cloneInitCode(accountImplementation);
            assembly {
                account := create2(0, add(initCode, 32), mload(initCode), salt)
            }
            require(account != address(0), "create2 failed");
            PluggableCipherAccount(payable(account)).initialize(
                schemeId,
                pubKey,
                recoverySchemeId,
                recoveryPubKeyHash
            );
            emit AccountCreated(account, schemeId, keccak256(pubKey), recoverySchemeId, recoveryPubKeyHash, userSalt);
        }
        if (msg.value > 0) {
            (bool ok, ) = account.call{value: msg.value}("");
            require(ok, "funding failed");
        }
    }

    function _keyIdSalt(
        bytes32 keyId,
        uint16 recoverySchemeId,
        bytes32 recoveryPubKeyHash,
        bytes32 userSalt
    ) internal pure returns (bytes32) {
        return keccak256(abi.encode(_KEYID_SALT_TAG, keyId, recoverySchemeId, recoveryPubKeyHash, userSalt));
    }

    /// @notice Computes the counterfactual CREATE2 address of a keyId-reference account clone (IIP-67 §3.5).
    function computeAddressWithKeyId(
        bytes32 keyId,
        uint16 recoverySchemeId,
        bytes32 recoveryPubKeyHash,
        bytes32 userSalt
    ) public view returns (address) {
        bytes32 salt = _keyIdSalt(keyId, recoverySchemeId, recoveryPubKeyHash, userSalt);
        bytes32 initCodeHash = keccak256(cloneInitCode(accountImplementation));
        return address(
            uint160(uint256(keccak256(abi.encodePacked(bytes1(0xff), address(this), salt, initCodeHash))))
        );
    }

    /// @notice Deploys and initializes an EIP-1167 clone bound to a registered cached keyId.
    function createAccountWithKeyId(
        bytes32 keyId,
        uint16 recoverySchemeId,
        bytes32 recoveryPubKeyHash,
        bytes32 userSalt
    ) external payable returns (address account) {
        account = computeAddressWithKeyId(keyId, recoverySchemeId, recoveryPubKeyHash, userSalt);
        if (account.code.length == 0) {
            bytes32 salt = _keyIdSalt(keyId, recoverySchemeId, recoveryPubKeyHash, userSalt);
            bytes memory initCode = cloneInitCode(accountImplementation);
            assembly {
                account := create2(0, add(initCode, 32), mload(initCode), salt)
            }
            require(account != address(0), "create2 failed");
            PluggableCipherAccount(payable(account)).initializeWithKeyId(keyId, recoverySchemeId, recoveryPubKeyHash);
            emit AccountCreatedWithKeyId(
                account,
                PluggableCipherAccount(payable(account)).activeSchemeId(),
                keyId,
                recoverySchemeId,
                recoveryPubKeyHash,
                userSalt
            );
        }
        if (msg.value > 0) {
            (bool ok, ) = account.call{value: msg.value}("");
            require(ok, "funding failed");
        }
    }
}
