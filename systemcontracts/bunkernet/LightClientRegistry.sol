// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.28;

interface IRV64IMSandbox {
    function execute(
        bytes calldata code,
        bytes calldata frame,
        uint64 maxGas
    ) external view returns (bool success, bool valid, uint64 gasUsed, bytes32 outputHash);
}

/// @title LightClientRegistry
/// @notice BunkerNet Hub's permissionless PQ Consensus Subnet Registry (PQ 08-wasm).
///         Any community consensus subnet (e.g. CompactMQ #0x9001, Alice #0x9002,
///         Bob #0x9003, or Official 24-Node Wind Tunnel runs) uploads a deterministic
///         RV64IM VerifyQC binary, anchors live checkpoints, accumulates verifiable
///         on-chain leaderboard scorecards, and exposes 1-tx Fraud Proof quarantine +
///         red-team bounty payouts.
contract LightClientRegistry {
    address public constant RV64IM_SANDBOX = address(0x67000C);
    uint32 public constant FIRST_SUBNET_ID = 0x9001;
    uint256 public constant MAX_VERIFIER_CODE_BYTES = 65536;
    uint64 public constant DEFAULT_MAX_VERIFY_GAS = 20_000_000;

    enum SubnetStatus {
        NONE,
        ACTIVE,
        QUARANTINED
    }

    struct SubnetInfo {
        uint32 subnetId;
        SubnetStatus status;
        address registrar;
        string name;
        string algFamily;
        bytes32 verifierCodeHash;
        bytes32 committeeRoot;
        uint16 thresholdNum;
        uint16 thresholdDen;
        uint32 targetBlockMs;
        uint64 maxVerifyGas;
        uint64 registeredHeight;
        uint64 finalizedHeight;
        uint256 bountyBalance;
        // Live on-chain scorecard telemetry
        uint64 totalCheckpoints;
        uint64 totalQCBytes;
        uint32 minQCBytes;
        uint32 maxQCBytes;
        uint32 lastQCBytes;
        uint64 lastVerifyGas;
        uint64 lastCheckpointTime;
        // Quarantine details
        uint64 quarantinedHeight;
        address fraudProver;
    }

    uint32 public nextSubnetId = FIRST_SUBNET_ID;
    mapping(uint32 => SubnetInfo) public subnets;
    mapping(uint32 => bytes) private _verifierCode;
    mapping(uint32 => mapping(uint64 => bytes32)) public verifiedBlockHash;
    mapping(uint32 => mapping(uint64 => bytes32)) public verifiedOutboxRoot;
    uint32[] public subnetIds;

    error InvalidParams();
    error SubnetNotActive(uint32 subnetId);
    error NonMonotonicHeight(uint64 height, uint64 finalized);
    error InsufficientQuorum(uint256 signers, uint16 thresholdNum, uint16 thresholdDen);
    error InvalidQCProof();
    error NotConflictingHeaders();
    error PayoutFailed();

    event SubnetRegistered(
        uint32 indexed subnetId,
        address indexed registrar,
        string name,
        string algFamily,
        bytes32 verifierCodeHash,
        bytes32 committeeRoot,
        uint256 initialBounty
    );
    event BountyAdded(uint32 indexed subnetId, address indexed sponsor, uint256 amount, uint256 newBalance);
    event CheckpointVerified(
        uint32 indexed subnetId,
        uint64 indexed height,
        uint64 round,
        bytes32 blockHash,
        bytes32 outboxRoot,
        uint32 qcBytes,
        uint64 verifyGas
    );
    event SubnetQuarantined(
        uint32 indexed subnetId,
        uint64 indexed conflictHeight,
        address indexed prover,
        uint256 bountyPayout
    );

    /// @notice Permissionlessly registers a new PQ consensus subnet with its RV64IM VerifyQC binary.
    function registerSubnet(
        string calldata name,
        string calldata algFamily,
        bytes calldata rv64imVerifyQC,
        bytes32 committeeRoot,
        uint16 thresholdNum,
        uint16 thresholdDen,
        uint32 targetBlockMs,
        uint64 maxVerifyGas
    ) external payable returns (uint32 subnetId) {
        if (
            bytes(name).length == 0 ||
            rv64imVerifyQC.length == 0 ||
            rv64imVerifyQC.length > MAX_VERIFIER_CODE_BYTES ||
            rv64imVerifyQC.length % 4 != 0 ||
            committeeRoot == bytes32(0) ||
            thresholdNum == 0 ||
            thresholdDen == 0 ||
            thresholdDen > 64 ||
            thresholdNum > thresholdDen
        ) {
            revert InvalidParams();
        }
        if (maxVerifyGas == 0) {
            maxVerifyGas = DEFAULT_MAX_VERIFY_GAS;
        }
        subnetId = nextSubnetId++;
        bytes32 codeHash = keccak256(rv64imVerifyQC);
        _verifierCode[subnetId] = rv64imVerifyQC;

        SubnetInfo storage info = subnets[subnetId];
        info.subnetId = subnetId;
        info.status = SubnetStatus.ACTIVE;
        info.registrar = msg.sender;
        info.name = name;
        info.algFamily = algFamily;
        info.verifierCodeHash = codeHash;
        info.committeeRoot = committeeRoot;
        info.thresholdNum = thresholdNum;
        info.thresholdDen = thresholdDen;
        info.targetBlockMs = targetBlockMs;
        info.maxVerifyGas = maxVerifyGas;
        info.registeredHeight = uint64(block.number);
        info.bountyBalance = msg.value;

        subnetIds.push(subnetId);
        emit SubnetRegistered(subnetId, msg.sender, name, algFamily, codeHash, committeeRoot, msg.value);
    }

    function addBounty(uint32 subnetId) external payable {
        SubnetInfo storage info = subnets[subnetId];
        if (info.status != SubnetStatus.ACTIVE) revert SubnetNotActive(subnetId);
        info.bountyBalance += msg.value;
        emit BountyAdded(subnetId, msg.sender, msg.value, info.bountyBalance);
    }

    function isActive(uint32 subnetId) external view returns (bool) {
        return subnets[subnetId].status == SubnetStatus.ACTIVE;
    }

    function subnetCount() external view returns (uint256) {
        return subnetIds.length;
    }

    function getVerifierCode(uint32 subnetId) external view returns (bytes memory) {
        return _verifierCode[subnetId];
    }

    /// @notice Verifies a subnet consensus QC inside the deterministic RV64IM sandbox (0x67000C),
    ///         advances finalizedHeight, stores verifiedOutboxRoot, and updates live scorecard telemetry.
    function submitCheckpoint(
        uint32 subnetId,
        uint64 height,
        uint64 round,
        bytes32 blockHash,
        bytes32 outboxRoot,
        uint64 bitmap,
        bytes calldata qcBytes
    ) external returns (uint64 verifyGas) {
        SubnetInfo storage info = subnets[subnetId];
        if (info.status != SubnetStatus.ACTIVE) revert SubnetNotActive(subnetId);
        if (height <= info.finalizedHeight) revert NonMonotonicHeight(height, info.finalizedHeight);

        if (info.thresholdDen < 64 && (bitmap >> info.thresholdDen) != 0) {
            revert InvalidParams();
        }
        uint256 signers = _popcount64(bitmap);
        if (signers < info.thresholdNum) {
            revert InsufficientQuorum(signers, info.thresholdNum, info.thresholdDen);
        }

        bool valid;
        (valid, verifyGas) = _runVerifyQC(info, subnetId, height, round, blockHash, outboxRoot, bitmap, qcBytes);
        if (!valid) revert InvalidQCProof();

        info.finalizedHeight = height;
        verifiedBlockHash[subnetId][height] = blockHash;
        verifiedOutboxRoot[subnetId][height] = outboxRoot;

        uint32 qcLen = uint32(qcBytes.length);
        info.totalCheckpoints += 1;
        info.totalQCBytes += qcLen;
        if (info.minQCBytes == 0 || qcLen < info.minQCBytes) {
            info.minQCBytes = qcLen;
        }
        if (qcLen > info.maxQCBytes) {
            info.maxQCBytes = qcLen;
        }
        info.lastQCBytes = qcLen;
        info.lastVerifyGas = verifyGas;
        info.lastCheckpointTime = uint64(block.timestamp);

        emit CheckpointVerified(subnetId, height, round, blockHash, outboxRoot, qcLen, verifyGas);
    }

    /// @notice 1-tx cryptographic Fraud Proof: if any red-teamer produces two valid QCs
    ///         for conflicting headers (blockHashA != blockHashB or outboxRootA != outboxRootB)
    ///         at the same (subnetId, height), the subnet is IMMEDIATELY quarantined and its
    ///         entire bounty balance is transferred to msg.sender.
    function submitFraudProof(
        uint32 subnetId,
        uint64 height,
        uint64 roundA,
        bytes32 blockHashA,
        bytes32 outboxRootA,
        uint64 bitmapA,
        bytes calldata qcA,
        uint64 roundB,
        bytes32 blockHashB,
        bytes32 outboxRootB,
        uint64 bitmapB,
        bytes calldata qcB
    ) external {
        SubnetInfo storage info = subnets[subnetId];
        if (info.status != SubnetStatus.ACTIVE) revert SubnetNotActive(subnetId);
        if (height == 0 || (blockHashA == blockHashB && outboxRootA == outboxRootB)) revert NotConflictingHeaders();

        if (
            (info.thresholdDen < 64 && ((bitmapA >> info.thresholdDen) != 0 || (bitmapB >> info.thresholdDen) != 0))
        ) {
            revert InvalidParams();
        }
        if (_popcount64(bitmapA) < info.thresholdNum || _popcount64(bitmapB) < info.thresholdNum) {
            revert InsufficientQuorum(0, info.thresholdNum, info.thresholdDen);
        }

        (bool validA, ) = _runVerifyQC(info, subnetId, height, roundA, blockHashA, outboxRootA, bitmapA, qcA);
        if (!validA) revert InvalidQCProof();
        (bool validB, ) = _runVerifyQC(info, subnetId, height, roundB, blockHashB, outboxRootB, bitmapB, qcB);
        if (!validB) revert InvalidQCProof();

        // CEI: quarantine and zero bounty BEFORE external transfer.
        info.status = SubnetStatus.QUARANTINED;
        info.quarantinedHeight = height;
        info.fraudProver = msg.sender;
        uint256 payout = info.bountyBalance;
        info.bountyBalance = 0;

        emit SubnetQuarantined(subnetId, height, msg.sender, payout);
        if (payout > 0) {
            (bool ok, ) = msg.sender.call{value: payout}("");
            if (!ok) revert PayoutFailed();
        }
    }

    /// @notice Encodes the canonical VerifyQC input frame for RV64IM 0x67000C:
    ///         [0..32)   committeeRoot (bytes32)
    ///         [32..36)  subnetId      (uint32_be)
    ///         [36..44)  height        (uint64_be)
    ///         [44..52)  round         (uint64_be)
    ///         [52..84)  blockHash     (bytes32)
    ///         [84..116) outboxRoot    (bytes32)
    ///         [116..124) bitmap       (uint64_be)
    ///         [124..128) qcLen        (uint32_be)
    ///         [128..)   qcBytes
    function encodeQCFrame(
        bytes32 committeeRoot,
        uint32 subnetId,
        uint64 height,
        uint64 round,
        bytes32 blockHash,
        bytes32 outboxRoot,
        uint64 bitmap,
        bytes calldata qcBytes
    ) public pure returns (bytes memory) {
        return abi.encodePacked(
            committeeRoot,
            subnetId,
            height,
            round,
            blockHash,
            outboxRoot,
            bitmap,
            uint32(qcBytes.length),
            qcBytes
        );
    }

    function _runVerifyQC(
        SubnetInfo storage info,
        uint32 subnetId,
        uint64 height,
        uint64 round,
        bytes32 blockHash,
        bytes32 outboxRoot,
        uint64 bitmap,
        bytes calldata qcBytes
    ) internal view returns (bool valid, uint64 gasUsed) {
        bytes memory frame = encodeQCFrame(
            info.committeeRoot,
            subnetId,
            height,
            round,
            blockHash,
            outboxRoot,
            bitmap,
            qcBytes
        );
        (bool success, bool ok, uint64 used, ) = IRV64IMSandbox(RV64IM_SANDBOX).execute(
            _verifierCode[subnetId],
            frame,
            info.maxVerifyGas
        );
        return (success && ok, used);
    }

    function _popcount64(uint64 x) internal pure returns (uint256 count) {
        while (x != 0) {
            x &= x - 1;
            count++;
        }
    }
}
