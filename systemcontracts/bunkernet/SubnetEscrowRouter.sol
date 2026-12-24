// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.28;

interface ILightClientRegistry {
    function isActive(uint32 subnetId) external view returns (bool);
    function verifiedOutboxRoot(uint32 subnetId, uint64 height) external view returns (bytes32);
}

/// @title SubnetEscrowRouter
/// @notice BunkerNet Hub's PQ-ICM Star-Topology Escrow Firewall.
///         Routes cross-subnet transfers (Alice Subnet -> Hub -> Bob Subnet) and
///         Hub <-> Subnet deposits/withdrawals under a strict zero-inflation invariant:
///
///             totalOut(subnet) <= totalEscrowed(subnet)
///
///         Uses a fixed-depth (32-level) incremental binary Merkle accumulator so
///         every packet insertion costs O(32) hashes regardless of history size.
contract SubnetEscrowRouter {
    uint256 public constant MERKLE_DEPTH = 32;

    ILightClientRegistry public immutable registry;

    mapping(uint32 => uint256) public escrowBalance;
    mapping(bytes32 => bool) public processedSrcPacket;

    uint64 public nextHubSeq = 1;
    bytes32[] public hubPacketLeaves;
    bytes32[32] private _filledSubtrees;
    bytes32[32] private _zeroHashes;
    bytes32 public currentHubPacketRoot;

    error ZeroAmount();
    error InvalidSubnet(uint32 subnetId);
    error SubnetQuarantinedOrInactive(uint32 subnetId);
    error DestinationSubnetStillActive(uint32 subnetId);
    error MissingVerifiedOutboxRoot(uint32 subnetId, uint64 height);
    error InvalidMerkleProof();
    error MerkleTreeFull();
    error PacketAlreadyProcessed(bytes32 packetId);
    error EscrowFirewallExceeded(uint32 subnetId, uint256 available, uint256 requested);
    error TransferFailed();

    event HubDeposit(
        uint64 indexed hubSeq,
        uint32 indexed dstSubnetId,
        address indexed sender,
        address recipient,
        uint256 amount,
        bytes32 packetLeaf,
        bytes32 newHubPacketRoot
    );
    event CrossSubnetRouted(
        uint64 indexed hubSeq,
        uint32 indexed srcSubnetId,
        uint32 indexed dstSubnetId,
        uint64 srcSeq,
        address sender,
        address recipient,
        uint256 amount,
        bytes32 packetLeaf,
        bytes32 newHubPacketRoot
    );
    event CrossSubnetBounced(
        uint64 indexed hubSeq,
        uint32 indexed srcSubnetId,
        uint32 indexed dstSubnetId,
        uint64 srcSeq,
        address sender,
        address originalRecipient,
        uint256 amount,
        bytes32 packetLeaf,
        bytes32 newHubPacketRoot
    );
    event WithdrawnToHub(
        uint32 indexed srcSubnetId,
        uint64 srcSeq,
        address indexed sender,
        address indexed recipient,
        uint256 amount
    );

    constructor(address _registry) {
        registry = ILightClientRegistry(_registry);
        bytes32 z = bytes32(0);
        for (uint256 i = 0; i < MERKLE_DEPTH; i++) {
            _zeroHashes[i] = z;
            z = keccak256(abi.encodePacked(z, z));
        }
        currentHubPacketRoot = z;
    }

    function packetLeafHash(
        uint32 srcSubnetId,
        uint32 dstSubnetId,
        uint64 seq,
        address sender,
        address recipient,
        uint256 amount
    ) public pure returns (bytes32) {
        return keccak256(abi.encode(srcSubnetId, dstSubnetId, seq, sender, recipient, amount));
    }

    function hubPacketCount() external view returns (uint256) {
        return hubPacketLeaves.length;
    }

    /// @notice Deposits Hub test-IOTX into a subnet's escrow account so the subnet can
    ///         back outbound PQ-ICM transfers and fund accounts on that subnet.
    function depositToSubnet(uint32 dstSubnetId, address recipient) external payable returns (uint64 hubSeq) {
        if (msg.value == 0) revert ZeroAmount();
        if (!registry.isActive(dstSubnetId)) revert SubnetQuarantinedOrInactive(dstSubnetId);

        escrowBalance[dstSubnetId] += msg.value;
        hubSeq = nextHubSeq++;
        bytes32 leaf = packetLeafHash(0, dstSubnetId, hubSeq, msg.sender, recipient, msg.value);
        bytes32 newRoot = _appendHubLeaf(leaf);
        emit HubDeposit(hubSeq, dstSubnetId, msg.sender, recipient, msg.value, leaf, newRoot);
    }

    /// @notice Routes a verified outbound transfer from srcSubnetId (e.g. Alice) through
    ///         Hub's Escrow Firewall to dstSubnetId (e.g. Bob).
    function routeCrossSubnetTransfer(
        uint32 srcSubnetId,
        uint32 dstSubnetId,
        uint64 srcHeight,
        uint64 srcSeq,
        address sender,
        address recipient,
        uint256 amount,
        bytes32[] calldata merkleProof
    ) external returns (uint64 hubSeq) {
        if (amount == 0) revert ZeroAmount();
        if (srcSeq == 0) revert InvalidMerkleProof();
        if (srcSubnetId == 0 || dstSubnetId == 0 || srcSubnetId == dstSubnetId) {
            revert InvalidSubnet(dstSubnetId);
        }
        if (!registry.isActive(srcSubnetId)) revert SubnetQuarantinedOrInactive(srcSubnetId);
        if (!registry.isActive(dstSubnetId)) revert SubnetQuarantinedOrInactive(dstSubnetId);

        bytes32 outboxRoot = registry.verifiedOutboxRoot(srcSubnetId, srcHeight);
        if (outboxRoot == bytes32(0)) revert MissingVerifiedOutboxRoot(srcSubnetId, srcHeight);

        bytes32 srcLeaf = packetLeafHash(srcSubnetId, dstSubnetId, srcSeq, sender, recipient, amount);
        if (!_verifyMerkleProof(srcLeaf, srcSeq - 1, merkleProof, outboxRoot)) revert InvalidMerkleProof();

        bytes32 packetId = keccak256(abi.encodePacked(srcSubnetId, srcSeq));
        if (processedSrcPacket[packetId]) revert PacketAlreadyProcessed(packetId);
        processedSrcPacket[packetId] = true;

        // Escrow Firewall: a subnet can NEVER move more than its escrowed Hub balance.
        uint256 avail = escrowBalance[srcSubnetId];
        if (avail < amount) revert EscrowFirewallExceeded(srcSubnetId, avail, amount);
        escrowBalance[srcSubnetId] = avail - amount;
        escrowBalance[dstSubnetId] += amount;

        hubSeq = nextHubSeq++;
        bytes32 hubLeaf = packetLeafHash(srcSubnetId, dstSubnetId, hubSeq, sender, recipient, amount);
        bytes32 newRoot = _appendHubLeaf(hubLeaf);
        emit CrossSubnetRouted(hubSeq, srcSubnetId, dstSubnetId, srcSeq, sender, recipient, amount, hubLeaf, newRoot);
    }

    /// @notice Bounces an in-flight outbound transfer back to the original sender on
    ///         srcSubnetId when dstSubnetId is quarantined or unregistered. Prevents
    ///         permanent fund lockup on the healthy source subnet while preserving
    ///         the zero-inflation escrow invariant.
    function bounceTransfer(
        uint32 srcSubnetId,
        uint32 dstSubnetId,
        uint64 srcHeight,
        uint64 srcSeq,
        address sender,
        address recipient,
        uint256 amount,
        bytes32[] calldata merkleProof
    ) external returns (uint64 hubSeq) {
        if (amount == 0) revert ZeroAmount();
        if (srcSeq == 0) revert InvalidMerkleProof();
        if (srcSubnetId == 0 || dstSubnetId == 0 || srcSubnetId == dstSubnetId) {
            revert InvalidSubnet(dstSubnetId);
        }
        if (!registry.isActive(srcSubnetId)) revert SubnetQuarantinedOrInactive(srcSubnetId);
        if (registry.isActive(dstSubnetId)) revert DestinationSubnetStillActive(dstSubnetId);

        bytes32 outboxRoot = registry.verifiedOutboxRoot(srcSubnetId, srcHeight);
        if (outboxRoot == bytes32(0)) revert MissingVerifiedOutboxRoot(srcSubnetId, srcHeight);

        bytes32 srcLeaf = packetLeafHash(srcSubnetId, dstSubnetId, srcSeq, sender, recipient, amount);
        if (!_verifyMerkleProof(srcLeaf, srcSeq - 1, merkleProof, outboxRoot)) revert InvalidMerkleProof();

        bytes32 packetId = keccak256(abi.encodePacked(srcSubnetId, srcSeq));
        if (processedSrcPacket[packetId]) revert PacketAlreadyProcessed(packetId);
        processedSrcPacket[packetId] = true;

        // Escrow remains with srcSubnetId (never moved to dstSubnetId). Emit a Hub
        // return packet addressed to srcSubnetId crediting the original sender so
        // SubnetInboxOutbox.claimInbound unlocks the locked funds back to sender.
        if (escrowBalance[srcSubnetId] < amount) {
            revert EscrowFirewallExceeded(srcSubnetId, escrowBalance[srcSubnetId], amount);
        }
        hubSeq = nextHubSeq++;
        bytes32 bounceLeaf = packetLeafHash(dstSubnetId, srcSubnetId, hubSeq, sender, sender, amount);
        bytes32 newRoot = _appendHubLeaf(bounceLeaf);
        emit CrossSubnetBounced(hubSeq, srcSubnetId, dstSubnetId, srcSeq, sender, recipient, amount, bounceLeaf, newRoot);
    }

    /// @notice Withdraws escrowed Hub-IOTX from a verified subnet back to a Hub address.
    function withdrawToHub(
        uint32 srcSubnetId,
        uint64 srcHeight,
        uint64 srcSeq,
        address sender,
        address recipient,
        uint256 amount,
        bytes32[] calldata merkleProof
    ) external {
        if (amount == 0) revert ZeroAmount();
        if (srcSeq == 0) revert InvalidMerkleProof();
        if (!registry.isActive(srcSubnetId)) revert SubnetQuarantinedOrInactive(srcSubnetId);

        bytes32 outboxRoot = registry.verifiedOutboxRoot(srcSubnetId, srcHeight);
        if (outboxRoot == bytes32(0)) revert MissingVerifiedOutboxRoot(srcSubnetId, srcHeight);

        bytes32 srcLeaf = packetLeafHash(srcSubnetId, 0, srcSeq, sender, recipient, amount);
        if (!_verifyMerkleProof(srcLeaf, srcSeq - 1, merkleProof, outboxRoot)) revert InvalidMerkleProof();

        bytes32 packetId = keccak256(abi.encodePacked(srcSubnetId, srcSeq));
        if (processedSrcPacket[packetId]) revert PacketAlreadyProcessed(packetId);
        processedSrcPacket[packetId] = true;

        uint256 avail = escrowBalance[srcSubnetId];
        if (avail < amount) revert EscrowFirewallExceeded(srcSubnetId, avail, amount);
        escrowBalance[srcSubnetId] = avail - amount;

        emit WithdrawnToHub(srcSubnetId, srcSeq, sender, recipient, amount);
        (bool ok, ) = recipient.call{value: amount}("");
        if (!ok) revert TransferFailed();
    }

    /// @notice O(MERKLE_DEPTH) incremental binary Merkle insertion (constant 32 hashes).
    function _appendHubLeaf(bytes32 leaf) internal returns (bytes32) {
        uint256 index = hubPacketLeaves.length;
        if (index >= (uint256(1) << MERKLE_DEPTH)) revert MerkleTreeFull();
        hubPacketLeaves.push(leaf);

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
        currentHubPacketRoot = cur;
        return cur;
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
