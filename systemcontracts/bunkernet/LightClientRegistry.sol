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
    address public constant BURN_ADDRESS = address(0x000000000000000000000000000000000000dEaD);
    uint32 public constant FIRST_SUBNET_ID = 0x9001;
    uint256 public constant MAX_VERIFIER_CODE_BYTES = 40_960;
    uint64 public constant MAX_VERIFY_GAS_CAP = 25_000_000;
    uint64 public constant DEFAULT_MAX_VERIFY_GAS = 20_000_000;
    uint64 public constant MIN_SETUP_GAS_BASE = 133_572;
    uint64 public constant FRAUD_COMMIT_MIN_DELAY = 2;
    uint64 public constant FRAUD_COMMIT_EXPIRY = 128;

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
    mapping(uint32 => mapping(address => mapping(bytes32 => uint64))) public fraudCommits;
    uint32[] public subnetIds;

    error InvalidParams();
    error SubnetNotActive(uint32 subnetId);
    error NonMonotonicHeight(uint64 height, uint64 finalized);
    error InsufficientQuorum(uint256 signers, uint16 thresholdNum, uint16 thresholdDen);
    error InvalidQCProof();
    error NotConflictingHeaders();
    error InvalidFraudCommit();
    error FraudCommitTooEarly(uint64 readyBlock, uint64 currentBlock);
    error FraudCommitExpired(uint64 expiryBlock, uint64 currentBlock);
    error PayoutFailed();

    event FraudProofCommitted(uint32 indexed subnetId, address indexed prover, bytes32 indexed commitHash, uint64 blockNumber);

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
        uint64 minSetupGas = MIN_SETUP_GAS_BASE + uint64((rv64imVerifyQC.length + 128 + 31) / 32);
        if (maxVerifyGas < minSetupGas || maxVerifyGas > MAX_VERIFY_GAS_CAP) {
            revert InvalidParams();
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

    /// @notice Computes the canonical front-run-proof fraud proof commitment hash
    ///         bound to (subnetId, prover, conflicting headers, QC hashes, salt).
    function fraudProofCommitHash(
        uint32 subnetId,
        address prover,
        uint64 height,
        uint64 roundA,
        bytes32 blockHashA,
        bytes32 outboxRootA,
        uint64 bitmapA,
        bytes32 qcHashA,
        uint64 roundB,
        bytes32 blockHashB,
        bytes32 outboxRootB,
        uint64 bitmapB,
        bytes32 qcHashB,
        bytes32 salt
    ) public pure returns (bytes32) {
        return keccak256(
            abi.encode(
                "IOTEX_BUNKERNET_FRAUD_COMMIT_V1",
                subnetId,
                prover,
                height,
                roundA,
                blockHashA,
                outboxRootA,
                bitmapA,
                qcHashA,
                roundB,
                blockHashB,
                outboxRootB,
                bitmapB,
                qcHashB,
                salt
            )
        );
    }

    /// @notice Phase 1 of front-run-proof fraud proof bounty claim: commits the prover's
    ///         fraud proof hash at least FRAUD_COMMIT_MIN_DELAY blocks before reveal.
    function commitFraudProof(uint32 subnetId, bytes32 commitHash) external {
        SubnetInfo storage info = subnets[subnetId];
        if (info.status != SubnetStatus.ACTIVE) revert SubnetNotActive(subnetId);
        if (commitHash == bytes32(0) || fraudCommits[subnetId][msg.sender][commitHash] != 0) {
            revert InvalidFraudCommit();
        }
        fraudCommits[subnetId][msg.sender][commitHash] = uint64(block.number);
        emit FraudProofCommitted(subnetId, msg.sender, commitHash, uint64(block.number));
    }

    /// @notice Phase 2 of front-run-proof fraud proof: reveals two conflicting valid QCs
    ///         matching a matured commitment for msg.sender, quarantines the subnet, and
    ///         pays out the full bountyBalance to msg.sender.
    function revealFraudProof(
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
        bytes calldata qcB,
        bytes32 salt
    ) external {
        SubnetInfo storage info = subnets[subnetId];
        if (info.status != SubnetStatus.ACTIVE) revert SubnetNotActive(subnetId);

        bytes32 cHash = fraudProofCommitHash(
            subnetId,
            msg.sender,
            height,
            roundA,
            blockHashA,
            outboxRootA,
            bitmapA,
            keccak256(qcA),
            roundB,
            blockHashB,
            outboxRootB,
            bitmapB,
            keccak256(qcB),
            salt
        );
        uint64 commitBlock = fraudCommits[subnetId][msg.sender][cHash];
        if (commitBlock == 0) revert InvalidFraudCommit();
        uint64 readyBlock = commitBlock + FRAUD_COMMIT_MIN_DELAY;
        if (uint64(block.number) < readyBlock) {
            revert FraudCommitTooEarly(readyBlock, uint64(block.number));
        }
        uint64 expiryBlock = commitBlock + FRAUD_COMMIT_EXPIRY;
        if (uint64(block.number) > expiryBlock) {
            revert FraudCommitExpired(expiryBlock, uint64(block.number));
        }
        delete fraudCommits[subnetId][msg.sender][cHash];

        _verifyConflictingQCs(
            info, subnetId, height,
            roundA, blockHashA, outboxRootA, bitmapA, qcA,
            roundB, blockHashB, outboxRootB, bitmapB, qcB
        );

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

    /// @notice 1-tx emergency cryptographic Fraud Proof: immediately quarantines a broken
    ///         subnet without waiting for commit delay. To prevent mempool/MEV bounty
    ///         front-running, uncommitted 1-tx submissions burn the bounty to BURN_ADDRESS
    ///         instead of paying msg.sender; red-teamers claiming the bounty must use
    ///         commitFraudProof + revealFraudProof.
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

        _verifyConflictingQCs(
            info, subnetId, height,
            roundA, blockHashA, outboxRootA, bitmapA, qcA,
            roundB, blockHashB, outboxRootB, bitmapB, qcB
        );

        // CEI: quarantine and burn bounty BEFORE external transfer so MEV bots
        // copying a prover's calldata cannot profit from front-running.
        info.status = SubnetStatus.QUARANTINED;
        info.quarantinedHeight = height;
        info.fraudProver = msg.sender;
        uint256 burned = info.bountyBalance;
        info.bountyBalance = 0;

        emit SubnetQuarantined(subnetId, height, msg.sender, 0);
        if (burned > 0) {
            (bool ok, ) = BURN_ADDRESS.call{value: burned}("");
            if (!ok) revert PayoutFailed();
        }
    }

    function _verifyConflictingQCs(
        SubnetInfo storage info,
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
    ) internal view {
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
