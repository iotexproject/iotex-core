// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.28;

interface IERC1271 {
    function isValidSignature(bytes32 hash, bytes calldata signature) external view returns (bytes4 magicValue);
}

/// @title BunkerBountyEscrow
/// @notice Origin-Locked Post-Quantum Bounty Escrow deployed on the Origin IoTeX Chain
///         (Atlantic hardfork active with native IIP-64 0x64000B PQVerifier precompile).
///         Follows the "Lock-on-Origin, Settle-by-Kill-Proof" security model:
///           - Sponsors lock real IOTX or ERC-20 (e.g. USDC) directly on Origin IoTeX,
///             completely immune to BunkerNet testnet resets or canary respawns.
///           - If a cipher or subnet survives past expiryTimestamp, refundExpiredBounty
///             returns 100% of principal to the sponsor.
///           - If a white-hat breaks the target on BunkerNet Hub, claimWithKillProof
///             verifies BunkerNet Hub's 16,224-byte SLH-DSA-SHA2-192s (0x0012) anchor
///             signature via native 0x64000B + sorted-pair kill Merkle proof + optional
///             ECDSA / ERC-1271 payout redirect authorization, settling trustlessly.
contract BunkerBountyEscrow {
    address public constant PQ_VERIFIER_PRECOMPILE = 0x000000000000000000000000000000000064000B;
    uint8 public constant PQ_FRAME_VERSION = 0x02;

    uint8 public constant TARGET_CIPHER_VAULT = 1;
    uint8 public constant TARGET_CONSENSUS_SUBNET = 2;

    bytes4 internal constant ERC1271_MAGIC_VALUE = 0x1626ba7e;
    uint256 internal constant SECP256K1N_HALF =
        0x7FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF5D576E7357A4501DDFE92F46681B20A0;

    uint64 public immutable bunkerChainId;
    uint16 public immutable hubAnchorAlgId;
    bytes public hubAnchorPubKey;

    struct Escrow {
        uint256 escrowId;
        address sponsor;
        address token; // address(0) for native IOTX, non-zero for ERC-20
        uint256 amount;
        uint8 targetKind; // 1 = CipherVault, 2 = ConsensusSubnet
        uint32 targetId;
        bytes32 pinnedVerifierCodeHash;
        uint64 createdAt;
        uint64 expiryTimestamp;
        bool claimed;
        bool refunded;
        address winnerOnBunker;
        address payoutRecipient;
        uint64 brokenHubBlock;
    }

    struct KillClaim {
        address winnerOnBunker;
        address payoutRecipient;
        uint64 brokenHubBlock;
        uint64 hubBlockNumber;
        bytes32 hubBlockHash;
        bytes32 killsMerkleRoot;
        bytes32[] merkleProof;
        bytes hubSlhDsaSig;
        bytes winnerPayoutAuthSig;
    }

    uint256 public nextEscrowId = 1;
    mapping(uint256 => Escrow) private _escrows;
    uint256 private _locked = 1;

    error ReentrancyBlocked();
    error InvalidInitParams();
    error InvalidBountyParams();
    error EscrowNotFound(uint256 escrowId);
    error EscrowNotActive(uint256 escrowId);
    error EscrowExpired(uint256 escrowId, uint64 expiryTimestamp, uint64 nowTimestamp);
    error EscrowNotExpired(uint256 escrowId, uint64 expiryTimestamp, uint64 nowTimestamp);
    error InvalidAssetType();
    error InvalidHubAnchorSignature();
    error InvalidKillClaimParams();
    error InvalidKillMerkleProof();
    error InvalidPayoutRedirectAuth();
    error TransferFailed();

    event BountyCreated(
        uint256 indexed escrowId,
        address indexed sponsor,
        address indexed token,
        uint256 amount,
        uint8 targetKind,
        uint32 targetId,
        bytes32 pinnedVerifierCodeHash,
        uint64 expiryTimestamp
    );

    event BountyToppedUp(
        uint256 indexed escrowId,
        address indexed contributor,
        uint256 addedAmount,
        uint256 newTotalAmount
    );

    event BountyRefunded(
        uint256 indexed escrowId,
        address indexed sponsor,
        address indexed token,
        uint256 amount
    );

    event BountyClaimed(
        uint256 indexed escrowId,
        uint8 indexed targetKind,
        uint32 indexed targetId,
        address winnerOnBunker,
        address payoutRecipient,
        address token,
        uint256 amount,
        uint64 brokenHubBlock,
        uint64 hubBlockNumber,
        bytes32 killsMerkleRoot
    );

    modifier nonReentrant() {
        if (_locked != 1) revert ReentrancyBlocked();
        _locked = 2;
        _;
        _locked = 1;
    }

    constructor(uint64 _bunkerChainId, uint16 _hubAnchorAlgId, bytes memory _hubAnchorPubKey) {
        (uint16 wantPkLen, uint32 wantSigLen) = _expectedPQLengths(_hubAnchorAlgId);
        if (_bunkerChainId == 0 || wantPkLen == 0 || wantSigLen == 0 || _hubAnchorPubKey.length != wantPkLen) {
            revert InvalidInitParams();
        }
        bunkerChainId = _bunkerChainId;
        hubAnchorAlgId = _hubAnchorAlgId;
        hubAnchorPubKey = _hubAnchorPubKey;
    }

    function escrowCount() external view returns (uint256) {
        return nextEscrowId - 1;
    }

    function getEscrow(uint256 escrowId) external view returns (Escrow memory) {
        Escrow memory e = _escrows[escrowId];
        if (e.escrowId == 0) revert EscrowNotFound(escrowId);
        return e;
    }

    function createNativeBounty(
        uint8 targetKind,
        uint32 targetId,
        bytes32 pinnedVerifierCodeHash,
        uint64 expiryTimestamp
    ) external payable nonReentrant returns (uint256 escrowId) {
        if (msg.value == 0) revert InvalidBountyParams();
        escrowId = _createEscrow(
            address(0),
            msg.value,
            targetKind,
            targetId,
            pinnedVerifierCodeHash,
            expiryTimestamp
        );
    }

    function topUpNativeBounty(uint256 escrowId) external payable nonReentrant {
        if (msg.value == 0) revert InvalidBountyParams();
        Escrow storage e = _escrows[escrowId];
        if (e.escrowId == 0) revert EscrowNotFound(escrowId);
        if (e.claimed || e.refunded) revert EscrowNotActive(escrowId);
        if (e.token != address(0)) revert InvalidAssetType();
        if (uint64(block.timestamp) > e.expiryTimestamp) {
            revert EscrowExpired(escrowId, e.expiryTimestamp, uint64(block.timestamp));
        }
        e.amount += msg.value;
        emit BountyToppedUp(escrowId, msg.sender, msg.value, e.amount);
    }

    function createERC20Bounty(
        address token,
        uint256 amount,
        uint8 targetKind,
        uint32 targetId,
        bytes32 pinnedVerifierCodeHash,
        uint64 expiryTimestamp
    ) external nonReentrant returns (uint256 escrowId) {
        if (token == address(0) || token.code.length == 0 || amount == 0) revert InvalidBountyParams();
        _safeTransferFrom(token, msg.sender, address(this), amount);
        escrowId = _createEscrow(
            token,
            amount,
            targetKind,
            targetId,
            pinnedVerifierCodeHash,
            expiryTimestamp
        );
    }

    function topUpERC20Bounty(uint256 escrowId, uint256 amount) external nonReentrant {
        if (amount == 0) revert InvalidBountyParams();
        Escrow storage e = _escrows[escrowId];
        if (e.escrowId == 0) revert EscrowNotFound(escrowId);
        if (e.claimed || e.refunded) revert EscrowNotActive(escrowId);
        if (e.token == address(0)) revert InvalidAssetType();
        if (uint64(block.timestamp) > e.expiryTimestamp) {
            revert EscrowExpired(escrowId, e.expiryTimestamp, uint64(block.timestamp));
        }
        _safeTransferFrom(e.token, msg.sender, address(this), amount);
        e.amount += amount;
        emit BountyToppedUp(escrowId, msg.sender, amount, e.amount);
    }

    function refundExpiredBounty(uint256 escrowId) external nonReentrant {
        Escrow storage e = _escrows[escrowId];
        if (e.escrowId == 0) revert EscrowNotFound(escrowId);
        if (e.claimed || e.refunded) revert EscrowNotActive(escrowId);
        if (uint64(block.timestamp) <= e.expiryTimestamp) {
            revert EscrowNotExpired(escrowId, e.expiryTimestamp, uint64(block.timestamp));
        }

        // Checks-Effects-Interactions: mark refunded before external value transfer.
        e.refunded = true;
        uint256 refundAmount = e.amount;
        address sponsor = e.sponsor;
        address token = e.token;

        emit BountyRefunded(escrowId, sponsor, token, refundAmount);
        _payout(token, sponsor, refundAmount);
    }

    function claimWithKillProof(uint256 escrowId, KillClaim calldata claim) external nonReentrant {
        Escrow storage e = _escrows[escrowId];
        if (e.escrowId == 0) revert EscrowNotFound(escrowId);
        if (e.claimed || e.refunded) revert EscrowNotActive(escrowId);
        if (uint64(block.timestamp) > e.expiryTimestamp) {
            revert EscrowExpired(escrowId, e.expiryTimestamp, uint64(block.timestamp));
        }
        if (
            claim.winnerOnBunker == address(0) ||
            claim.payoutRecipient == address(0) ||
            claim.hubBlockNumber == 0 ||
            claim.brokenHubBlock == 0 ||
            claim.brokenHubBlock > claim.hubBlockNumber ||
            claim.hubBlockHash == bytes32(0) ||
            claim.killsMerkleRoot == bytes32(0)
        ) {
            revert InvalidKillClaimParams();
        }

        // 1. Compute domain-separated 32-byte Hub kill-root attestation digest.
        bytes32 rootDigest = computeRootDigest(
            claim.hubBlockNumber,
            claim.hubBlockHash,
            claim.killsMerkleRoot
        );

        // 2. Verify BunkerNet Hub's SLH-DSA-SHA2-192s signature via native 0x64000B (frame v0x02).
        _verifyHubAnchorSignature(rootDigest, claim.hubSlhDsaSig);

        // 3. Compute canonical kill leaf and verify sorted-pair Merkle proof against killsMerkleRoot.
        bytes32 leaf = computeKillLeaf(
            e.targetKind,
            e.targetId,
            e.pinnedVerifierCodeHash,
            claim.winnerOnBunker,
            claim.brokenHubBlock
        );
        if (!_verifySortedPairMerkleProof(leaf, claim.merkleProof, claim.killsMerkleRoot)) {
            revert InvalidKillMerkleProof();
        }

        // 4. If payoutRecipient differs from winnerOnBunker, verify redirect signature.
        if (claim.payoutRecipient != claim.winnerOnBunker) {
            bytes32 redirectDigest = computeRedirectDigest(
                escrowId,
                claim.winnerOnBunker,
                claim.payoutRecipient
            );
            if (!_verifyWinnerRedirectAuth(claim.winnerOnBunker, redirectDigest, claim.winnerPayoutAuthSig)) {
                revert InvalidPayoutRedirectAuth();
            }
        }

        // 5. Checks-Effects-Interactions: finalize claim state before external value transfer.
        e.claimed = true;
        e.winnerOnBunker = claim.winnerOnBunker;
        e.payoutRecipient = claim.payoutRecipient;
        e.brokenHubBlock = claim.brokenHubBlock;

        uint256 payoutAmount = e.amount;
        address token = e.token;

        emit BountyClaimed(
            escrowId,
            e.targetKind,
            e.targetId,
            claim.winnerOnBunker,
            claim.payoutRecipient,
            token,
            payoutAmount,
            claim.brokenHubBlock,
            claim.hubBlockNumber,
            claim.killsMerkleRoot
        );
        _payout(token, claim.payoutRecipient, payoutAmount);
    }

    function computeRootDigest(
        uint64 hubBlockNumber,
        bytes32 hubBlockHash,
        bytes32 killsMerkleRoot
    ) public view returns (bytes32) {
        return sha256(
            abi.encodePacked(
                "IoTeX-BunkerBounty-Root-v1",
                uint64(block.chainid),
                address(this),
                bunkerChainId,
                hubBlockNumber,
                hubBlockHash,
                killsMerkleRoot
            )
        );
    }

    function computeKillLeaf(
        uint8 targetKind,
        uint32 targetId,
        bytes32 pinnedVerifierCodeHash,
        address winnerOnBunker,
        uint64 brokenHubBlock
    ) public pure returns (bytes32) {
        return keccak256(
            abi.encode(
                "BUNKER_KILL_LEAF_V1",
                targetKind,
                targetId,
                pinnedVerifierCodeHash,
                winnerOnBunker,
                brokenHubBlock
            )
        );
    }

    function computeRedirectDigest(
        uint256 escrowId,
        address winnerOnBunker,
        address payoutRecipient
    ) public view returns (bytes32) {
        return keccak256(
            abi.encode(
                "BUNKER_PAYOUT_REDIRECT_V1",
                uint64(block.chainid),
                address(this),
                escrowId,
                winnerOnBunker,
                payoutRecipient
            )
        );
    }

    function _createEscrow(
        address token,
        uint256 amount,
        uint8 targetKind,
        uint32 targetId,
        bytes32 pinnedVerifierCodeHash,
        uint64 expiryTimestamp
    ) internal returns (uint256 escrowId) {
        if (
            (targetKind != TARGET_CIPHER_VAULT && targetKind != TARGET_CONSENSUS_SUBNET) ||
            targetId == 0 ||
            pinnedVerifierCodeHash == bytes32(0) ||
            expiryTimestamp < uint64(block.timestamp)
        ) {
            revert InvalidBountyParams();
        }
        escrowId = nextEscrowId++;
        Escrow storage e = _escrows[escrowId];
        e.escrowId = escrowId;
        e.sponsor = msg.sender;
        e.token = token;
        e.amount = amount;
        e.targetKind = targetKind;
        e.targetId = targetId;
        e.pinnedVerifierCodeHash = pinnedVerifierCodeHash;
        e.createdAt = uint64(block.timestamp);
        e.expiryTimestamp = expiryTimestamp;

        emit BountyCreated(
            escrowId,
            msg.sender,
            token,
            amount,
            targetKind,
            targetId,
            pinnedVerifierCodeHash,
            expiryTimestamp
        );
    }

    function _verifyHubAnchorSignature(bytes32 digest, bytes calldata sig) internal view {
        (uint16 wantPkLen, uint32 wantSigLen) = _expectedPQLengths(hubAnchorAlgId);
        bytes memory pk = hubAnchorPubKey;
        if (wantPkLen == 0 || pk.length != wantPkLen || sig.length != wantSigLen) {
            revert InvalidHubAnchorSignature();
        }
        // IIP-64 §3.1 0x64000B binary frame v0x02:
        // version(1) || algID(2) || ctxLen(1) || pkLen(2) || pk || msgLen(4) || msg(32) || sigLen(4) || sig
        bytes memory frame = abi.encodePacked(
            PQ_FRAME_VERSION,
            hubAnchorAlgId,
            uint8(0),
            uint16(pk.length),
            pk,
            uint32(32),
            digest,
            uint32(sig.length),
            sig
        );
        (bool ok, bytes memory out) = PQ_VERIFIER_PRECOMPILE.staticcall(frame);
        if (!ok || out.length != 32 || abi.decode(out, (uint256)) != 1) {
            revert InvalidHubAnchorSignature();
        }
    }

    function _verifySortedPairMerkleProof(
        bytes32 leaf,
        bytes32[] calldata proof,
        bytes32 root
    ) internal pure returns (bool) {
        bytes32 cur = leaf;
        for (uint256 i = 0; i < proof.length; i++) {
            bytes32 sib = proof[i];
            if (cur <= sib) {
                cur = keccak256(abi.encodePacked(cur, sib));
            } else {
                cur = keccak256(abi.encodePacked(sib, cur));
            }
        }
        return cur == root;
    }

    function _verifyWinnerRedirectAuth(
        address winner,
        bytes32 redirectDigest,
        bytes calldata sig
    ) internal view returns (bool) {
        if (sig.length == 0) return false;
        bytes32 ethSigned = keccak256(
            abi.encodePacked("\x19Ethereum Signed Message:\n32", redirectDigest)
        );
        if (winner.code.length > 0) {
            if (_tryERC1271(winner, redirectDigest, sig) || _tryERC1271(winner, ethSigned, sig)) {
                return true;
            }
        }
        if (sig.length != 65) return false;
        bytes32 r;
        bytes32 s;
        uint8 v;
        assembly ("memory-safe") {
            r := calldataload(sig.offset)
            s := calldataload(add(sig.offset, 32))
            v := byte(0, calldataload(add(sig.offset, 64)))
        }
        if (v < 27) {
            v += 27;
        }
        if ((v != 27 && v != 28) || uint256(s) > SECP256K1N_HALF) {
            return false;
        }
        address recovered = ecrecover(ethSigned, v, r, s);
        return recovered != address(0) && recovered == winner;
    }

    function _tryERC1271(address signer, bytes32 digest, bytes calldata sig) internal view returns (bool) {
        (bool ok, bytes memory ret) = signer.staticcall(
            abi.encodeWithSelector(IERC1271.isValidSignature.selector, digest, sig)
        );
        return ok && ret.length >= 32 && abi.decode(ret, (bytes4)) == ERC1271_MAGIC_VALUE;
    }

    function _payout(address token, address to, uint256 amount) internal {
        if (token == address(0)) {
            (bool ok, ) = to.call{value: amount}("");
            if (!ok) revert TransferFailed();
        } else {
            _safeTransfer(token, to, amount);
        }
    }

    function _safeTransfer(address token, address to, uint256 amount) internal {
        (bool ok, bytes memory ret) = token.call(
            abi.encodeWithSelector(0xa9059cbb, to, amount) // transfer(address,uint256)
        );
        if (!ok || (ret.length != 0 && (ret.length < 32 || !abi.decode(ret, (bool))))) {
            revert TransferFailed();
        }
    }

    function _safeTransferFrom(address token, address from, address to, uint256 amount) internal {
        (bool ok, bytes memory ret) = token.call(
            abi.encodeWithSelector(0x23b872dd, from, to, amount) // transferFrom(address,address,uint256)
        );
        if (!ok || (ret.length != 0 && (ret.length < 32 || !abi.decode(ret, (bool))))) {
            revert TransferFailed();
        }
    }

    function _expectedPQLengths(uint16 algId) internal pure returns (uint16 pkLen, uint32 sigLen) {
        if (algId == 0x0012) return (48, 16224); // SLH-DSA-SHA2-192s (canonical Hub Anchor)
        if (algId == 0x0010) return (32, 7856);  // SLH-DSA-SHA2-128s
        if (algId == 0x0011) return (32, 17088); // SLH-DSA-SHA2-128f
        if (algId == 0x0014) return (64, 29792); // SLH-DSA-SHA2-256s
        if (algId == 0x0002) return (1952, 3309); // ML-DSA-65
        if (algId == 0x0003) return (2592, 4627); // ML-DSA-87
        return (0, 0);
    }
}
