// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.28;

/// @title SubnetInboxOutbox
/// @notice Deployed on each BunkerNet PQ Consensus Subnet (e.g. CompactMQ #0x9001,
///         Alice #0x9002, Bob #0x9003).
///         - Outbox: locks local test-IOTX and commits outbound cross-subnet packets
///           into an O(log N) depth-32 incremental binary Merkle outboxRoot anchored to Hub.
///         - Inbox: verifies ONLY ONE light client — BunkerNet Hub's hash-based anchor
///           (SLH-DSA-SHA2-192s via native 0x64000B precompile) — and credits inbound
///           transfers directly to any recipient (ECDSA, NIST PQ, or RV64IM cipher).
contract SubnetInboxOutbox {
    address internal constant PQ_VERIFIER_PRECOMPILE = address(0x64000B);
    uint256 public constant MERKLE_DEPTH = 32;

    uint32 public immutable subnetId;
    uint16 public immutable hubAnchorAlgID;
    bytes public hubAnchorPubKey;

    uint64 public nextOutboxSeq = 1;
    bytes32[] public outboxLeaves;
    bytes32[32] private _filledSubtrees;
    bytes32[32] private _zeroHashes;
    bytes32 public currentOutboxRoot;

    uint64 public latestHubHeight;
    mapping(uint64 => bytes32) public verifiedHubHeaderHash;
    mapping(uint64 => bytes32) public verifiedHubPacketRoot;
    mapping(uint64 => bool) public claimedHubSeq;

    error ZeroAmount();
    error InvalidDestination();
    error MerkleTreeFull();
    error NonMonotonicHubHeight(uint64 hubHeight, uint64 latest);
    error InvalidHubAnchorSignature();
    error MissingHubCheckpoint(uint64 hubHeight);
    error InvalidMerkleProof();
    error AlreadyClaimed(uint64 hubSeq);
    error InsufficientLiquidity(uint256 available, uint256 needed);
    error CreditFailed();

    event OutboundTransfer(
        uint64 indexed seq,
        uint32 indexed srcSubnetId,
        uint32 indexed dstSubnetId,
        address sender,
        address recipient,
        uint256 amount,
        bytes32 leaf,
        bytes32 newOutboxRoot
    );
    event HubCheckpointAccepted(
        uint64 indexed hubHeight,
        bytes32 hubHeaderHash,
        bytes32 hubPacketRoot
    );
    event InboundClaimed(
        uint64 indexed hubSeq,
        uint32 indexed srcSubnetId,
        address indexed recipient,
        uint256 amount
    );

    constructor(uint32 _subnetId, uint16 _hubAnchorAlgID, bytes memory _hubAnchorPubKey) payable {
        require(
            _subnetId != 0 &&
            _hubAnchorAlgID != 0 &&
            _hubAnchorPubKey.length > 0 &&
            _hubAnchorPubKey.length <= type(uint16).max,
            "invalid init"
        );
        subnetId = _subnetId;
        hubAnchorAlgID = _hubAnchorAlgID;
        hubAnchorPubKey = _hubAnchorPubKey;

        bytes32 z = bytes32(0);
        for (uint256 i = 0; i < MERKLE_DEPTH; i++) {
            _zeroHashes[i] = z;
            z = keccak256(abi.encodePacked(z, z));
        }
        currentOutboxRoot = z;
    }

    receive() external payable {}

    function outboxCount() external view returns (uint256) {
        return outboxLeaves.length;
    }

    /// @notice Initiates a cross-subnet transfer (dstSubnetId > 0) or Hub withdrawal (dstSubnetId == 0).
    function sendToSubnet(uint32 dstSubnetId, address recipient) external payable returns (uint64 seq) {
        if (msg.value == 0) revert ZeroAmount();
        if (dstSubnetId == subnetId) revert InvalidDestination();
        uint256 index = outboxLeaves.length;
        if (index >= (uint256(1) << MERKLE_DEPTH)) revert MerkleTreeFull();

        seq = nextOutboxSeq++;
        bytes32 leaf = keccak256(abi.encode(subnetId, dstSubnetId, seq, msg.sender, recipient, msg.value));
        outboxLeaves.push(leaf);

        bytes32 cur = leaf;
        uint256 idx = index;
        for (uint256 level = 0; level < MERKLE_DEPTH; level++) {
            if ((idx & 1) == 0) {
                _filledSubtrees[level] = cur;
                cur = keccak256(abi.encodePacked(cur, _zeroHashes[level]));
            } else {
                cur = keccak256(abi.encodePacked(_filledSubtrees[level], cur));
            }
            idx >>= 1;
        }
        currentOutboxRoot = cur;
        emit OutboundTransfer(seq, subnetId, dstSubnetId, msg.sender, recipient, msg.value, leaf, cur);
    }

    /// @notice Verifies BunkerNet Hub's hash-based anchor signature (via native 0x64000B)
    ///         and records the Hub's verified packet Merkle root for inbound claims.
    function updateHubCheckpoint(
        uint64 hubHeight,
        bytes32 hubHeaderHash,
        bytes32 hubPacketRoot,
        bytes calldata hubAnchorSig
    ) external {
        if (hubHeight <= latestHubHeight) revert NonMonotonicHubHeight(hubHeight, latestHubHeight);
        bytes32 digest = sha256(abi.encodePacked("IoTeX-BunkerNet-HubCheckpoint-v1", hubHeight, hubHeaderHash, hubPacketRoot));

        bytes memory pk = hubAnchorPubKey;
        bytes memory frame = abi.encodePacked(
            uint8(0x02),
            hubAnchorAlgID,
            uint8(0), // ctxLen = 0
            uint16(pk.length),
            pk,
            uint32(32),
            digest,
            uint32(hubAnchorSig.length),
            hubAnchorSig
        );
        (bool ok, bytes memory out) = PQ_VERIFIER_PRECOMPILE.staticcall(frame);
        if (!ok || out.length != 32 || abi.decode(out, (uint256)) != 1) {
            revert InvalidHubAnchorSignature();
        }

        latestHubHeight = hubHeight;
        verifiedHubHeaderHash[hubHeight] = hubHeaderHash;
        verifiedHubPacketRoot[hubHeight] = hubPacketRoot;
        emit HubCheckpointAccepted(hubHeight, hubHeaderHash, hubPacketRoot);
    }

    /// @notice Claims a Hub-routed cross-subnet transfer (e.g. from Alice's Subnet via Hub)
    ///         on this subnet and credits recipient directly regardless of recipient's cipher.
    function claimInbound(
        uint64 hubHeight,
        uint64 hubSeq,
        uint32 srcSubnetId,
        address sender,
        address recipient,
        uint256 amount,
        bytes32[] calldata merkleProof
    ) external {
        if (amount == 0) revert ZeroAmount();
        if (hubSeq == 0) revert InvalidMerkleProof();
        if (claimedHubSeq[hubSeq]) revert AlreadyClaimed(hubSeq);
        bytes32 hubRoot = verifiedHubPacketRoot[hubHeight];
        if (hubRoot == bytes32(0)) revert MissingHubCheckpoint(hubHeight);

        bytes32 leaf = keccak256(abi.encode(srcSubnetId, subnetId, hubSeq, sender, recipient, amount));
        if (!_verifyMerkleProof(leaf, hubSeq - 1, merkleProof, hubRoot)) revert InvalidMerkleProof();

        claimedHubSeq[hubSeq] = true;
        if (address(this).balance < amount) {
            revert InsufficientLiquidity(address(this).balance, amount);
        }
        emit InboundClaimed(hubSeq, srcSubnetId, recipient, amount);
        (bool ok, ) = recipient.call{value: amount}("");
        if (!ok) revert CreditFailed();
    }

    function _verifyMerkleProof(
        bytes32 leaf,
        uint64 leafIndex,
        bytes32[] calldata proof,
        bytes32 root
    ) internal pure returns (bool) {
        if (proof.length != MERKLE_DEPTH || leafIndex >= (uint64(1) << MERKLE_DEPTH)) return false;
        bytes32 cur = leaf;
        uint64 idx = leafIndex;
        for (uint256 level = 0; level < MERKLE_DEPTH; level++) {
            if ((idx & 1) == 0) {
                cur = keccak256(abi.encodePacked(cur, proof[level]));
            } else {
                cur = keccak256(abi.encodePacked(proof[level], cur));
            }
            idx >>= 1;
        }
        return cur == root;
    }
}
