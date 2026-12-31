// SPDX-License-Identifier: Apache-2.0
pragma solidity 0.8.28;

import "./IoTeXPQAccount.sol";

/// @title IoTeXPQAccountFactory
/// @notice Deterministic, non-circular CREATE2 factory for standalone native
/// `IoTeXPQAccount` instances (IIP-64 §5.1).
///
/// The CREATE2 salt is derived directly from the initial key specification and
/// caller-chosen `userSalt`, while the account's initCode is constant (empty
/// constructor key args). Therefore:
/// - A user can precompute their exact counterfactual address offline and sign
///   the PoP digest bound to that address BEFORE deployment.
/// - No third party can front-run or hijack a precomputed address with a
///   different key bundle, because different keys yield a different CREATE2 salt.
contract IoTeXPQAccountFactory {
    address public immutable proofVerifier;
    address public immutable frameOps;
    bytes32 public immutable accountInitCodeHash;

    error InvalidDependencies();

    event PQAccountDeployed(address indexed account, bytes32 indexed salt, bool isHybrid);

    constructor(address _proofVerifier, address _frameOps) {
        if (_proofVerifier == address(0) || _frameOps == address(0)) {
            revert InvalidDependencies();
        }
        // Validate pinned codehashes up front (IoTeXPQAccount also enforces them).
        if (
            _proofVerifier.codehash !=
                0x51d2221479a0b4326a1653ca5c8956d78481474d45430eeb6a198710392366c1 ||
            _frameOps.codehash !=
                0x50260acb8a6813e85c714a1890c018190c72a715fd42ea94ee05ca52dc1ddb71
        ) {
            revert InvalidDependencies();
        }
        proofVerifier = _proofVerifier;
        frameOps = _frameOps;
        accountInitCodeHash = keccak256(_accountInitCode(_proofVerifier, _frameOps));
    }

    function _accountInitCode(address _proofVerifier, address _frameOps)
        internal
        pure
        returns (bytes memory)
    {
        IoTeXPQAccount.KeySpec memory emptyKey;
        return abi.encodePacked(
            type(IoTeXPQAccount).creationCode,
            abi.encode(
                _proofVerifier,
                _frameOps,
                emptyKey,
                emptyKey,
                false,
                uint64(0),
                bytes(""),
                bytes("")
            )
        );
    }

    function singleSalt(uint16 algID, bytes32 pkHash, bytes32 userSalt)
        public
        pure
        returns (bytes32)
    {
        return keccak256(abi.encodePacked("IoTeX-PQ-Factory-Single-v1", algID, pkHash, userSalt));
    }

    function hybridSalt(
        uint16 primaryAlgID,
        bytes32 primaryPkHash,
        uint16 secondaryAlgID,
        bytes32 secondaryPkHash,
        bool lockHybridPolicy,
        bytes32 userSalt
    ) public pure returns (bytes32) {
        return keccak256(
            abi.encodePacked(
                "IoTeX-PQ-Factory-Hybrid-v1",
                primaryAlgID,
                primaryPkHash,
                secondaryAlgID,
                secondaryPkHash,
                lockHybridPolicy,
                userSalt
            )
        );
    }

    function _computeAddress(bytes32 salt) internal view returns (address) {
        return address(
            uint160(
                uint256(
                    keccak256(
                        abi.encodePacked(bytes1(0xff), address(this), salt, accountInitCodeHash)
                    )
                )
            )
        );
    }

    function computeSingleAddress(uint16 algID, bytes calldata pk, bytes32 userSalt)
        external
        view
        returns (address)
    {
        return _computeAddress(singleSalt(algID, keccak256(pk), userSalt));
    }

    function computeHybridAddress(
        uint16 primaryAlgID,
        bytes calldata primaryPk,
        uint16 secondaryAlgID,
        bytes calldata secondaryPk,
        bool lockHybridPolicy,
        bytes32 userSalt
    ) external view returns (address) {
        return _computeAddress(
            hybridSalt(
                primaryAlgID,
                keccak256(primaryPk),
                secondaryAlgID,
                keccak256(secondaryPk),
                lockHybridPolicy,
                userSalt
            )
        );
    }

    function deploySingle(
        uint16 algID,
        bytes calldata pk,
        uint64 deadlineBlock,
        bytes calldata popSig,
        bytes32 userSalt
    ) external returns (address account) {
        bytes32 salt = singleSalt(algID, keccak256(pk), userSalt);
        account = _computeAddress(salt);
        if (account.code.length > 0) {
            return account;
        }
        IoTeXPQAccount.KeySpec memory emptyKey;
        IoTeXPQAccount inst = new IoTeXPQAccount{salt: salt}(
            proofVerifier,
            frameOps,
            emptyKey,
            emptyKey,
            false,
            0,
            "",
            ""
        );
        inst.initializeSingleFromFactory(algID, pk, deadlineBlock, popSig);
        account = address(inst);
        emit PQAccountDeployed(account, salt, false);
    }

    function deployHybrid(
        uint16 primaryAlgID,
        bytes calldata primaryPk,
        uint16 secondaryAlgID,
        bytes calldata secondaryPk,
        bool lockHybridPolicy,
        uint64 deadlineBlock,
        bytes calldata primaryPopSig,
        bytes calldata secondaryPopSig,
        bytes32 userSalt
    ) external returns (address account) {
        bytes32 salt = hybridSalt(
            primaryAlgID,
            keccak256(primaryPk),
            secondaryAlgID,
            keccak256(secondaryPk),
            lockHybridPolicy,
            userSalt
        );
        account = _computeAddress(salt);
        if (account.code.length > 0) {
            return account;
        }
        IoTeXPQAccount.KeySpec memory emptyKey;
        IoTeXPQAccount inst = new IoTeXPQAccount{salt: salt}(
            proofVerifier,
            frameOps,
            emptyKey,
            emptyKey,
            false,
            0,
            "",
            ""
        );
        inst.initializeHybridFromFactory(
            primaryAlgID,
            primaryPk,
            secondaryAlgID,
            secondaryPk,
            lockHybridPolicy,
            deadlineBlock,
            primaryPopSig,
            secondaryPopSig
        );
        account = address(inst);
        emit PQAccountDeployed(account, salt, true);
    }
}
