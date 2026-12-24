// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.28;

/// @title BunkerNetPQAccount
/// @notice Hegota EIP-8141 / EIP-7851 (0xef0101) post-quantum account for BunkerNet Hub
///         and Subnets. Accepts BOTH governed NIST schemes (0x0001..0x7FFF) AND
///         permissionless RV64IM arena ciphers (0x8000..0xFFFF) via the unified 0x64000B
///         precompile, BunkerNetProofVerifierAdapter, and EIP8141FrameOps.
///
///         Accounts using completely different ciphers (e.g. Alice on 0x8000 RV64IM WOTS,
///         Bob on 0x0002 ML-DSA-65, Carol on ECDSA) share the same 20-byte 0x address space
///         and transfer IOTX / ERC-20s seamlessly without any cross-cipher awareness.
contract BunkerNetPQAccount {
    address internal constant FRAME_TX_ENTRY_POINT =
        0x00000000000000000000000000000000000000AA;
    address internal constant PQ_VERIFIER_PRECOMPILE = address(0x64000B);
    bytes4 internal constant ERC1271_MAGIC = 0x1626ba7e;

    address private immutable SELF;
    address public immutable proofAdapter;
    address public immutable frameOps;

    // Namespaced storage slot (ERC-7201 style) to prevent storage collision on 0xef0101 EOAs.
    bytes32 private constant STORAGE_SLOT =
        keccak256("iotex.bunkernet.pq.account.v2.storage");

    struct AccountStorage {
        uint16 algID;
        bytes32 pubKeyHash;
        bool initialized;
    }

    error AlreadyInitialized();
    error NotInitialized();
    error OnlySelf();
    error OnlyEntryPoint();
    error InvalidApproveScope();
    error InvalidAlgorithm();
    error InvalidProofOfPossession();
    error MissingPQClaim();
    error SetDelegateFailed();
    error CallFailed(uint256 index, bytes reason);

    event AccountInitialized(uint16 indexed algID, bytes32 indexed keyHash);
    event KeyRotated(uint16 indexed oldAlgID, uint16 indexed newAlgID, bytes32 indexed newKeyHash);

    constructor(address _proofAdapter, address _frameOps) {
        require(_proofAdapter != address(0) && _frameOps != address(0), "zero dep");
        SELF = address(this);
        proofAdapter = _proofAdapter;
        frameOps = _frameOps;
    }

    receive() external payable {}

    function _store() internal pure returns (AccountStorage storage s) {
        bytes32 slot = STORAGE_SLOT;
        assembly {
            s.slot := slot
        }
    }

    function keyConfig() external view returns (uint16 algID, bytes32 pubKeyHash, bytes32 computedKeyHash, bool initialized) {
        AccountStorage storage s = _store();
        algID = s.algID;
        pubKeyHash = s.pubKeyHash;
        initialized = s.initialized;
        if (initialized) {
            computedKeyHash = keccak256(abi.encodePacked(algID, pubKeyHash));
        }
    }

    /// @notice Initializes a 0xef0101-delegated EOA with any active NIST or RV64IM arena cipher.
    function initialize(uint16 algID, bytes calldata pubKey, bytes calldata popSig) external {
        if (msg.sender != address(this)) revert OnlySelf();
        _initialize(algID, pubKey, popSig);
    }

    /// @notice Atomically initializes the PQ key AND permanently locks the EOA to this
    ///         implementation via EIP-7851 SETSELFDELEGATE(SELF) (0xef0101).
    function initializeAndLock(uint16 algID, bytes calldata pubKey, bytes calldata popSig) external {
        if (msg.sender != address(this)) revert OnlySelf();
        _initialize(algID, pubKey, popSig);
        _setSelfDelegate(SELF);
    }

    function _initialize(uint16 algID, bytes calldata pubKey, bytes calldata popSig) internal {
        AccountStorage storage s = _store();
        if (s.initialized) revert AlreadyInitialized();
        if (algID == 0 || pubKey.length == 0 || pubKey.length > type(uint16).max || popSig.length == 0) {
            revert InvalidAlgorithm();
        }

        bytes32 pkHash = keccak256(pubKey);
        bytes32 digest = sha256(abi.encodePacked("IoTeX-BunkerNet-Init-v2", block.chainid, address(this), algID, pkHash));
        if (!_verify0x64000B(algID, pubKey, digest, popSig)) revert InvalidProofOfPossession();

        s.algID = algID;
        s.pubKeyHash = pkHash;
        s.initialized = true;
        emit AccountInitialized(algID, keccak256(abi.encodePacked(algID, pkHash)));
    }

    /// @notice EIP-8141 VERIFY frame entrypoint. Confirms that a preceding PROOF frame
    ///         verified a valid PQ signature over tx.sigHash for the active key, then calls APPROVE.
    function validateFrame(uint8 approveScope) external {
        if (msg.sender != FRAME_TX_ENTRY_POINT) revert OnlyEntryPoint();
        if (approveScope == 0 || approveScope > 3) revert InvalidApproveScope();

        AccountStorage storage s = _store();
        if (!s.initialized) revert NotInitialized();

        bytes32 expectedKey = keccak256(abi.encodePacked(s.algID, s.pubKeyHash));
        bytes32 txHash = _txSigHash();
        bytes32 verifierClaim = bytes32(uint256(uint160(proofAdapter)));
        if (!_hasClaim(verifierClaim, expectedKey, txHash)) revert MissingPQClaim();
        _approve(approveScope);
    }

    /// @notice Rotates the account in place to any other NIST or RV64IM arena cipher.
    function rotateKey(uint16 newAlgID, bytes calldata newPubKey, bytes calldata popSig) external {
        if (msg.sender != address(this)) revert OnlySelf();
        AccountStorage storage s = _store();
        if (!s.initialized) revert NotInitialized();
        if (newAlgID == 0 || newPubKey.length == 0 || newPubKey.length > type(uint16).max || popSig.length == 0) {
            revert InvalidAlgorithm();
        }

        bytes32 newPKHash = keccak256(newPubKey);
        bytes32 digest = sha256(abi.encodePacked("IoTeX-BunkerNet-Rotate-v2", block.chainid, address(this), newAlgID, newPKHash));
        if (!_verify0x64000B(newAlgID, newPubKey, digest, popSig)) revert InvalidProofOfPossession();

        uint16 oldAlgID = s.algID;
        s.algID = newAlgID;
        s.pubKeyHash = newPKHash;
        emit KeyRotated(oldAlgID, newAlgID, keccak256(abi.encodePacked(newAlgID, newPKHash)));
    }

    /// @notice Executes a single outgoing call (IOTX transfer or contract call) from a SENDER frame.
    function execute(address target, uint256 value, bytes calldata data) external payable returns (bytes memory ret) {
        if (msg.sender != address(this)) revert OnlySelf();
        bool ok;
        (ok, ret) = target.call{value: value}(data);
        if (!ok) revert CallFailed(0, ret);
    }

    /// @notice Executes a batch of outgoing calls atomically from a SENDER frame.
    function executeBatch(
        address[] calldata targets,
        uint256[] calldata values,
        bytes[] calldata datas
    ) external payable returns (bytes[] memory rets) {
        if (msg.sender != address(this)) revert OnlySelf();
        uint256 n = targets.length;
        require(n == values.length && n == datas.length, "length mismatch");
        rets = new bytes[](n);
        for (uint256 i = 0; i < n; i++) {
            bool ok;
            (ok, rets[i]) = targets[i].call{value: values[i]}(datas[i]);
            if (!ok) revert CallFailed(i, rets[i]);
        }
    }

    /// @notice ERC-1271 cross-cipher signature verification for dApps / permits.
    ///         Signature encoding: abi.encode(bytes pubKey, bytes sig).
    ///         Domain-separated from EIP-8141 Type 0x06 tx.sigHash so an ERC-1271
    ///         signature can never be replayed to authorize a transaction.
    function isValidSignature(bytes32 digest, bytes calldata signature) external view returns (bytes4) {
        AccountStorage storage s = _store();
        if (!s.initialized || signature.length < 64) return 0xffffffff;
        (bytes memory pubKey, bytes memory sig) = abi.decode(signature, (bytes, bytes));
        if (pubKey.length == 0 || pubKey.length > type(uint16).max) return 0xffffffff;
        if (keccak256(pubKey) != s.pubKeyHash) return 0xffffffff;
        bytes32 domainDigest = sha256(
            abi.encodePacked("IOTEX_BUNKERNET_ERC1271_V1", block.chainid, address(this), digest)
        );
        if (_verify0x64000B(s.algID, pubKey, domainDigest, sig)) {
            return ERC1271_MAGIC;
        }
        return 0xffffffff;
    }

    function _txSigHash() internal returns (bytes32 sigHash) {
        (bool ok, bytes memory ret) = frameOps.delegatecall(hex"01");
        if (!ok || ret.length != 32) revert MissingPQClaim();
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
        if (!ok) revert MissingPQClaim();
    }

    function _setSelfDelegate(address targetImpl) internal {
        (bool ok, ) = frameOps.delegatecall(abi.encodePacked(uint8(0x04), targetImpl));
        if (!ok) revert SetDelegateFailed();
    }

    function _verify0x64000B(
        uint16 algID,
        bytes memory pubKey,
        bytes32 digest,
        bytes memory sig
    ) internal view returns (bool) {
        if (pubKey.length == 0 || pubKey.length > type(uint16).max) return false;
        bytes memory frame = abi.encodePacked(
            uint8(0x02),
            algID,
            uint8(0), // ctxLen = 0
            uint16(pubKey.length),
            pubKey,
            uint32(32),
            digest,
            uint32(sig.length),
            sig
        );
        (bool ok, bytes memory out) = PQ_VERIFIER_PRECOMPILE.staticcall(frame);
        return ok && out.length == 32 && abi.decode(out, (uint256)) == 1;
    }
}
