// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.20;

/// @title PluggableCipherAccount
/// @notice Ethereum-compatible smart account (CREATE2 & EIP-7702) authorized by any
///         custom RV64IM or native signature scheme registered in BunkerNet (0x670001)
///         and verified on-chain via IIP-64 PQVerifier (0x64000B).
contract PluggableCipherAccount {
    address public constant PQ_VERIFIER = 0x000000000000000000000000000000000064000B;
    bytes4 internal constant _ERC1271_MAGIC = 0x1626ba7e;
    bytes4 internal constant _ERC1271_INVALID = 0xffffffff;

    address public immutable factory;

    uint16 public activeSchemeId;
    bytes public activePubKey;
    uint16 public recoverySchemeId;
    bytes32 public recoveryPubKeyHash;
    uint64 public nonce;
    bool public initialized;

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
    event CipherRotated(
        uint64 indexed nonce,
        uint16 indexed oldSchemeId,
        uint16 indexed newSchemeId,
        bytes newPubKey
    );

    constructor(address _factory) {
        factory = _factory;
        if (_factory == address(0)) {
            // Lock the standalone EIP-7702 implementation contract itself;
            // delegated EOAs still read initialized == false from their own storage.
            initialized = true;
        }
    }

    receive() external payable {}

    /// @notice One-time initializer for both CREATE2 factory deployment and EIP-7702 delegated EOAs.
    function initialize(
        uint16 schemeId,
        bytes calldata pubKey,
        uint16 _recoverySchemeId,
        bytes32 _recoveryPubKeyHash
    ) external {
        require(!initialized, "already initialized");
        require(msg.sender == address(this) || msg.sender == factory, "unauthorized init");
        require(schemeId != 0 && pubKey.length > 0 && pubKey.length <= 65535, "invalid scheme");
        if (_recoveryPubKeyHash != bytes32(0)) {
            require(_recoverySchemeId != 0, "invalid recovery scheme");
        }

        initialized = true;
        activeSchemeId = schemeId;
        activePubKey = pubKey;
        recoverySchemeId = _recoverySchemeId;
        recoveryPubKeyHash = _recoveryPubKeyHash;

        emit AccountInitialized(schemeId, pubKey, _recoverySchemeId, _recoveryPubKeyHash);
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
        require(_verifyPQ(activeSchemeId, activePubKey, digest, sig), "invalid signature");

        (bool success, bytes memory result) = to.call{value: value}(data);
        if (!success) {
            assembly {
                revert(add(result, 32), mload(result))
            }
        }
        emit Executed(currentNonce, to, value, keccak256(data));
        return result;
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
        require(newSchemeId != 0 && newPubKey.length > 0 && newPubKey.length <= 65535, "invalid new scheme");
        require(recoverySchemeId != 0 && recoveryPubKeyHash != bytes32(0), "recovery disabled");
        require(keccak256(recoveryPubKey) == recoveryPubKeyHash, "recovery key mismatch");
        if (deadline != 0) {
            require(block.timestamp <= deadline, "expired");
        }
        uint64 currentNonce = nonce;
        bytes32 rotDigest = getRotateDigest(newSchemeId, newPubKey, currentNonce, deadline);
        nonce = currentNonce + 1;
        require(_verifyPQ(recoverySchemeId, recoveryPubKey, rotDigest, recoverySig), "invalid recovery signature");

        uint16 oldSchemeId = activeSchemeId;
        activeSchemeId = newSchemeId;
        activePubKey = newPubKey;

        emit CipherRotated(currentNonce, oldSchemeId, newSchemeId, newPubKey);
    }

    /// @notice ERC-1271 signature validation backed by IIP-64 PQVerifier (0x64000B).
    function isValidSignature(bytes32 hash, bytes calldata sig) external view returns (bytes4) {
        if (!initialized) {
            return _ERC1271_INVALID;
        }
        bytes32 digest = getERC1271Digest(hash);
        if (_verifyPQ(activeSchemeId, activePubKey, digest, sig)) {
            return _ERC1271_MAGIC;
        }
        return _ERC1271_INVALID;
    }

    function _verifyPQ(
        uint16 schemeId,
        bytes memory pk,
        bytes32 digest,
        bytes memory sig
    ) internal view returns (bool) {
        if (pk.length == 0 || pk.length > 65535 || sig.length == 0 || sig.length > 65535) {
            return false;
        }
        bytes memory payload = abi.encodePacked(
            uint8(1),
            schemeId,
            uint16(pk.length),
            pk,
            uint16(32),
            digest,
            uint16(sig.length),
            sig
        );
        (bool ok, bytes memory ret) = PQ_VERIFIER.staticcall(payload);
        if (!ok || ret.length != 32) {
            return false;
        }
        return uint256(bytes32(ret)) == 1;
    }
}

/// @title CipherAccountFactory
/// @notice Deterministic CREATE2 factory for PluggableCipherAccount and EIP-7702 singleton host.
contract CipherAccountFactory {
    address public immutable implementation;

    event AccountCreated(
        address indexed account,
        uint16 indexed schemeId,
        bytes32 indexed pubKeyHash,
        uint16 recoverySchemeId,
        bytes32 recoveryPubKeyHash,
        bytes32 salt
    );

    constructor() {
        implementation = address(new PluggableCipherAccount(address(0)));
    }

    /// @notice Computes the counterfactual CREATE2 address for the given account parameters.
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
        bytes32 initCodeHash = keccak256(
            abi.encodePacked(type(PluggableCipherAccount).creationCode, abi.encode(address(this)))
        );
        return address(
            uint160(uint256(keccak256(abi.encodePacked(bytes1(0xff), address(this), salt, initCodeHash))))
        );
    }

    /// @notice Deploys and initializes a PluggableCipherAccount at its deterministic CREATE2 address.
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
            PluggableCipherAccount deployed = new PluggableCipherAccount{salt: salt}(address(this));
            deployed.initialize(schemeId, pubKey, recoverySchemeId, recoveryPubKeyHash);
            account = address(deployed);
            emit AccountCreated(account, schemeId, keccak256(pubKey), recoverySchemeId, recoveryPubKeyHash, userSalt);
        }
        if (msg.value > 0) {
            (bool ok, ) = account.call{value: msg.value}("");
            require(ok, "funding failed");
        }
    }
}
