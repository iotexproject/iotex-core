// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.28;

interface IRV64IMSandbox {
    function execute(
        bytes calldata code,
        bytes calldata frame,
        uint64 maxGas
    ) external view returns (bool success, bool valid, uint64 gasUsed, bytes32 outputHash);
}

interface IBountyVaultPrecompile {
    struct VaultRecord {
        uint64 vaultId;
        uint16 schemeId;
        uint8 mode;
        uint8 status; // 0=None, 1=Active, 2=Broken, 3=Withdrawn
        address creator;
        uint256 bountyBalance;
        uint64 createdBlock;
        uint64 lockUntilBlock;
        bytes32 pinnedCodeHash;
        uint64 brokenBlock;
        address winner;
        uint256 winnerEscrow;
        bytes32 qualificationCommitment;
        uint32 activeUnrevealedCommits;
        bytes challengePubKey;
        bytes32 oracleCorpusRoot;
        bytes32 targetHash;
        bytes32 seedInputHash;
        string corpusURI;
    }

    function getVault(uint64 vaultId) external view returns (VaultRecord memory record);
}

/// @title ZcashBountyRegistry
/// @notice BunkerNet Hub's On-Chain Zcash Equihash SPV Deposit Verifier & ML-KEM-768
///         Encrypted Shielded Payout Claim Registry.
///           1. Verifies Zcash Equihash (200,9) / (48,5) block headers, PoW difficulty,
///              transparent CLTV P2SH vault deposits, SHA256d/ZIP-244 SPV Merkle inclusion,
///              and 53-byte "BNKZEC01" bounty tags inside Hub's 0x67000C RV64IM Sandbox.
///           2. Verifies on-chain break winners from live Hub 0x670002 (BountyVault) or
///              LightClientRegistry and records ML-KEM-768 + ChaCha20-Poly1305 encrypted
///              ZIP-316 Orchard Unified Addresses so zero plaintext Zcash address ever
///              appears on any public blockchain.
contract ZcashBountyRegistry {
    address public constant RV64IM_SANDBOX = address(0x67000C);
    address public constant BOUNTY_VAULT_PRECOMPILE = address(0x670002);

    uint8 public constant MODE_DEPOSIT_SPV = 0x02;
    uint8 public constant TARGET_CIPHER_VAULT = 1;
    uint8 public constant TARGET_CONSENSUS_SUBNET = 2;

    uint256 public constant MAX_SPV_CODE_BYTES = 40_960;
    uint64 public constant MAX_SPV_VERIFY_GAS = 20_000_000;
    uint256 public constant MLKEM768_ENCAP_KEY_BYTES = 1184;
    uint256 public constant FROST_PUBKEY_BYTES = 33;
    uint256 public constant MIN_MLKEM_CLAIM_BYTES = 1 + 1088 + 12 + 38 + 16; // v1 + ct + nonce + minUA + tag
    uint256 public constant MAX_MLKEM_CLAIM_BYTES = 4096;

    address public immutable registrar;
    address public immutable lightClientRegistry;
    bytes32 public immutable spvVerifierCodeHash;
    uint32 public immutable equihashN;
    uint32 public immutable equihashK;
    uint32 public immutable minDifficultyBits;
    bytes20 public immutable vaultP2SHHash;

    bytes private _spvVerifierBin;
    bytes public frostGroupPubKey;
    bytes public frostMlkem768EncapKey;

    struct ZcashDeposit {
        uint256 depositId;
        address submitter;
        bytes32 zcashBlockHash;
        bytes32 zcashTxid;
        uint32 depositVoutIdx;
        uint64 zatoshis;
        uint8 targetKind;
        uint32 targetId;
        bytes32 pinnedVerifierCodeHash;
        uint64 hubBlockNumber;
        uint64 verifyGas;
    }

    struct ShieldedClaim {
        uint256 claimId;
        uint8 targetKind;
        uint32 targetId;
        bytes32 pinnedVerifierCodeHash;
        address winner;
        uint64 brokenHubBlock;
        uint64 zatoshis;
        bytes mlkem768CiphertextAndAead;
        bool settled;
        bytes32 zcashShieldedTxOrOpId;
        bytes frostSignature;
    }

    uint256 public nextDepositId = 1;
    uint256 public nextClaimId = 1;

    mapping(bytes32 => bool) public registeredUtxos;
    mapping(uint256 => ZcashDeposit) private _deposits;
    mapping(bytes32 => uint64) public targetPoolZatoshis;
    mapping(bytes32 => bool) public targetClaimed;
    mapping(bytes32 => uint256) public targetClaimId;
    mapping(uint256 => ShieldedClaim) private _claims;

    error InvalidInitParams();
    error InvalidDepositParams();
    error DuplicateZcashUtxo(bytes32 zcashTxid, uint32 depositVoutIdx);
    error InvalidZcashSPVProof();
    error TargetAlreadyClaimed(bytes32 targetKey);
    error TargetPoolEmpty(bytes32 targetKey);
    error TargetNotBroken(uint8 targetKind, uint32 targetId);
    error CallerNotTargetWinner(address caller, address actualWinner);
    error InvalidEncryptedClaimPayload();
    error DepositNotFound(uint256 depositId);
    error ClaimNotFound(uint256 claimId);
    error OnlyRegistrar();
    error ClaimAlreadySettled(uint256 claimId);

    event ZcashBountyDepositRegistered(
        uint256 indexed depositId,
        bytes32 indexed zcashTxid,
        uint32 depositVoutIdx,
        uint8 indexed targetKind,
        uint32 targetId,
        bytes32 pinnedVerifierCodeHash,
        uint64 zatoshis,
        bytes32 zcashBlockHash,
        uint64 verifyGas
    );

    event ShieldedPayoutRequested(
        uint256 indexed claimId,
        uint8 indexed targetKind,
        uint32 indexed targetId,
        bytes32 pinnedVerifierCodeHash,
        address winner,
        uint64 brokenHubBlock,
        uint64 zatoshis,
        bytes mlkem768CiphertextAndAead
    );

    event ShieldedPayoutSettled(
        uint256 indexed claimId,
        bytes32 indexed zcashShieldedTxOrOpId,
        address indexed winner,
        uint64 zatoshis,
        bytes frostSignature
    );

    constructor(
        address _lightClientRegistry,
        bytes memory spvVerifierBin,
        uint32 _equihashN,
        uint32 _equihashK,
        uint32 _minDifficultyBits,
        bytes20 _vaultP2SHHash,
        bytes memory _frostGroupPubKey,
        bytes memory _frostMlkem768EncapKey
    ) {
        bool validEquihash = (_equihashN == 200 && _equihashK == 9) || (_equihashN == 48 && _equihashK == 5);
        if (
            _lightClientRegistry == address(0) ||
            spvVerifierBin.length == 0 ||
            spvVerifierBin.length > MAX_SPV_CODE_BYTES ||
            spvVerifierBin.length % 4 != 0 ||
            !validEquihash ||
            _minDifficultyBits == 0 ||
            _vaultP2SHHash == bytes20(0) ||
            _frostGroupPubKey.length != FROST_PUBKEY_BYTES ||
            (_frostGroupPubKey[0] != 0x02 && _frostGroupPubKey[0] != 0x03) ||
            _frostMlkem768EncapKey.length != MLKEM768_ENCAP_KEY_BYTES
        ) {
            revert InvalidInitParams();
        }
        registrar = msg.sender;
        lightClientRegistry = _lightClientRegistry;
        spvVerifierCodeHash = keccak256(spvVerifierBin);
        _spvVerifierBin = spvVerifierBin;
        equihashN = _equihashN;
        equihashK = _equihashK;
        minDifficultyBits = _minDifficultyBits;
        vaultP2SHHash = _vaultP2SHHash;
        frostGroupPubKey = _frostGroupPubKey;
        frostMlkem768EncapKey = _frostMlkem768EncapKey;
    }

    function depositCount() external view returns (uint256) {
        return nextDepositId - 1;
    }

    function claimCount() external view returns (uint256) {
        return nextClaimId - 1;
    }

    function getSpvVerifierBin() external view returns (bytes memory) {
        return _spvVerifierBin;
    }

    function getDeposit(uint256 depositId) external view returns (ZcashDeposit memory) {
        ZcashDeposit memory d = _deposits[depositId];
        if (d.depositId == 0) revert DepositNotFound(depositId);
        return d;
    }

    function getClaim(uint256 claimId) external view returns (ShieldedClaim memory) {
        ShieldedClaim memory c = _claims[claimId];
        if (c.claimId == 0) revert ClaimNotFound(claimId);
        return c;
    }

    function computeTargetKey(
        uint8 targetKind,
        uint32 targetId,
        bytes32 pinnedVerifierCodeHash
    ) public pure returns (bytes32) {
        return keccak256(abi.encode(targetKind, targetId, pinnedVerifierCodeHash));
    }

    function getTargetPool(
        uint8 targetKind,
        uint32 targetId,
        bytes32 pinnedVerifierCodeHash
    ) external view returns (uint64 zatoshis, bool claimed, uint256 claimId) {
        bytes32 k = computeTargetKey(targetKind, targetId, pinnedVerifierCodeHash);
        return (targetPoolZatoshis[k], targetClaimed[k], targetClaimId[k]);
    }

    /// @notice Verifies a Zcash Equihash block header + transparent CLTV P2SH deposit +
    ///         53-byte "BNKZEC01" OP_RETURN bounty tag inside Hub's 0x67000C RV64IM Sandbox.
    function registerZcashBountyDeposit(
        bytes32 zcashTxid,
        uint32 depositVoutIdx,
        uint64 zatoshis,
        uint8 targetKind,
        uint32 targetId,
        bytes32 pinnedVerifierCodeHash,
        bytes calldata spvProof
    ) external returns (uint256 depositId, uint64 verifyGas, bytes32 zcashBlockHash) {
        if (
            zcashTxid == bytes32(0) ||
            zatoshis == 0 ||
            (targetKind != TARGET_CIPHER_VAULT && targetKind != TARGET_CONSENSUS_SUBNET) ||
            targetId == 0 ||
            pinnedVerifierCodeHash == bytes32(0) ||
            spvProof.length == 0
        ) {
            revert InvalidDepositParams();
        }

        bytes32 utxoKey = keccak256(abi.encodePacked(zcashTxid, depositVoutIdx));
        if (registeredUtxos[utxoKey]) revert DuplicateZcashUtxo(zcashTxid, depositVoutIdx);

        bytes32 targetKey = computeTargetKey(targetKind, targetId, pinnedVerifierCodeHash);
        if (targetClaimed[targetKey]) revert TargetAlreadyClaimed(targetKey);

        bytes memory frame = abi.encodePacked(
            MODE_DEPOSIT_SPV,
            equihashN,
            equihashK,
            minDifficultyBits,
            zcashTxid,
            depositVoutIdx,
            zatoshis,
            vaultP2SHHash,
            uint64(block.chainid),
            targetKind,
            targetId,
            pinnedVerifierCodeHash,
            spvProof
        );

        bool success;
        bool valid;
        (success, valid, verifyGas, zcashBlockHash) = IRV64IMSandbox(RV64IM_SANDBOX).execute(
            _spvVerifierBin,
            frame,
            MAX_SPV_VERIFY_GAS
        );
        if (!success || !valid || zcashBlockHash == bytes32(0)) {
            revert InvalidZcashSPVProof();
        }

        registeredUtxos[utxoKey] = true;
        targetPoolZatoshis[targetKey] += zatoshis;

        depositId = nextDepositId++;
        ZcashDeposit storage d = _deposits[depositId];
        d.depositId = depositId;
        d.submitter = msg.sender;
        d.zcashBlockHash = zcashBlockHash;
        d.zcashTxid = zcashTxid;
        d.depositVoutIdx = depositVoutIdx;
        d.zatoshis = zatoshis;
        d.targetKind = targetKind;
        d.targetId = targetId;
        d.pinnedVerifierCodeHash = pinnedVerifierCodeHash;
        d.hubBlockNumber = uint64(block.number);
        d.verifyGas = verifyGas;

        emit ZcashBountyDepositRegistered(
            depositId,
            zcashTxid,
            depositVoutIdx,
            targetKind,
            targetId,
            pinnedVerifierCodeHash,
            zatoshis,
            zcashBlockHash,
            verifyGas
        );
    }

    /// @notice Verifies msg.sender is the live on-chain winner / fraudProver of the broken
    ///         target and records their ML-KEM-768 + ChaCha20-Poly1305 encrypted ZIP-316
    ///         Orchard Unified Address for the 2-of-3 FROST payout committee.
    function submitShieldedPayoutClaim(
        uint8 targetKind,
        uint32 targetId,
        bytes calldata mlkem768CiphertextAndAead
    ) external returns (uint256 claimId) {
        return _submitClaim(targetKind, targetId, 0, mlkem768CiphertextAndAead);
    }

    function submitShieldedPayoutClaimForVault(
        uint8 targetKind,
        uint32 targetId,
        uint64 hubVaultIdHint,
        bytes calldata mlkem768CiphertextAndAead
    ) external returns (uint256 claimId) {
        return _submitClaim(targetKind, targetId, hubVaultIdHint, mlkem768CiphertextAndAead);
    }

    function recordShieldedPayoutSettled(
        uint256 claimId,
        bytes32 zcashShieldedTxOrOpId,
        bytes calldata frostSignature
    ) external {
        if (msg.sender != registrar) revert OnlyRegistrar();
        ShieldedClaim storage c = _claims[claimId];
        if (c.claimId == 0) revert ClaimNotFound(claimId);
        if (c.settled) revert ClaimAlreadySettled(claimId);
        if (zcashShieldedTxOrOpId == bytes32(0) || frostSignature.length != 65) {
            revert InvalidEncryptedClaimPayload();
        }
        c.settled = true;
        c.zcashShieldedTxOrOpId = zcashShieldedTxOrOpId;
        c.frostSignature = frostSignature;
        emit ShieldedPayoutSettled(claimId, zcashShieldedTxOrOpId, c.winner, c.zatoshis, frostSignature);
    }

    function _submitClaim(
        uint8 targetKind,
        uint32 targetId,
        uint64 hubVaultIdHint,
        bytes calldata mlkem768CiphertextAndAead
    ) internal returns (uint256 claimId) {
        if (
            mlkem768CiphertextAndAead.length < MIN_MLKEM_CLAIM_BYTES ||
            mlkem768CiphertextAndAead.length > MAX_MLKEM_CLAIM_BYTES ||
            mlkem768CiphertextAndAead[0] != 0x01
        ) {
            revert InvalidEncryptedClaimPayload();
        }

        (address actualWinner, bytes32 pinnedCodeHash, uint64 brokenBlock) = _resolveBrokenTarget(
            targetKind,
            targetId,
            hubVaultIdHint
        );
        if (msg.sender != actualWinner) {
            revert CallerNotTargetWinner(msg.sender, actualWinner);
        }

        bytes32 targetKey = computeTargetKey(targetKind, targetId, pinnedCodeHash);
        if (targetClaimed[targetKey]) revert TargetAlreadyClaimed(targetKey);
        uint64 poolZatoshis = targetPoolZatoshis[targetKey];
        if (poolZatoshis == 0) revert TargetPoolEmpty(targetKey);

        targetClaimed[targetKey] = true;
        claimId = nextClaimId++;
        targetClaimId[targetKey] = claimId;

        ShieldedClaim storage c = _claims[claimId];
        c.claimId = claimId;
        c.targetKind = targetKind;
        c.targetId = targetId;
        c.pinnedVerifierCodeHash = pinnedCodeHash;
        c.winner = msg.sender;
        c.brokenHubBlock = brokenBlock;
        c.zatoshis = poolZatoshis;
        c.mlkem768CiphertextAndAead = mlkem768CiphertextAndAead;

        emit ShieldedPayoutRequested(
            claimId,
            targetKind,
            targetId,
            pinnedCodeHash,
            msg.sender,
            brokenBlock,
            poolZatoshis,
            mlkem768CiphertextAndAead
        );
    }

    function _resolveBrokenTarget(
        uint8 targetKind,
        uint32 targetId,
        uint64 hubVaultIdHint
    ) internal view returns (address winner, bytes32 pinnedCodeHash, uint64 brokenBlock) {
        if (targetId == 0) revert TargetNotBroken(targetKind, targetId);

        if (targetKind == TARGET_CIPHER_VAULT) {
            if (hubVaultIdHint != 0) {
                IBountyVaultPrecompile.VaultRecord memory rec = IBountyVaultPrecompile(BOUNTY_VAULT_PRECOMPILE)
                    .getVault(hubVaultIdHint);
                if (
                    rec.status != 2 ||
                    rec.winner == address(0) ||
                    (targetId != uint32(rec.vaultId) && targetId != uint32(rec.schemeId))
                ) {
                    revert TargetNotBroken(targetKind, targetId);
                }
                return (rec.winner, rec.pinnedCodeHash, rec.brokenBlock);
            }
            if (targetId < 0x8000) {
                IBountyVaultPrecompile.VaultRecord memory rec = IBountyVaultPrecompile(BOUNTY_VAULT_PRECOMPILE)
                    .getVault(uint64(targetId));
                if (rec.status != 2 || rec.winner == address(0)) {
                    revert TargetNotBroken(targetKind, targetId);
                }
                return (rec.winner, rec.pinnedCodeHash, rec.brokenBlock);
            }
            // targetId is an Arena schemeId (e.g. 0x8004): find earliest broken vault for this schemeId.
            bool found = false;
            for (uint64 vid = 1; vid <= 128; vid++) {
                try IBountyVaultPrecompile(BOUNTY_VAULT_PRECOMPILE).getVault(vid) returns (
                    IBountyVaultPrecompile.VaultRecord memory rec
                ) {
                    if (
                        uint32(rec.schemeId) == targetId &&
                        rec.status == 2 &&
                        rec.winner != address(0) &&
                        (!found || rec.brokenBlock < brokenBlock)
                    ) {
                        found = true;
                        winner = rec.winner;
                        pinnedCodeHash = rec.pinnedCodeHash;
                        brokenBlock = rec.brokenBlock;
                    }
                } catch {
                    break;
                }
            }
            if (!found) revert TargetNotBroken(targetKind, targetId);
            return (winner, pinnedCodeHash, brokenBlock);
        }

        if (targetKind == TARGET_CONSENSUS_SUBNET) {
            // LightClientRegistry.subnets(uint32) returns 23 ABI head slots (736 bytes + dynamic strings).
            (bool ok, bytes memory ret) = lightClientRegistry.staticcall(
                abi.encodeWithSignature("subnets(uint32)", targetId)
            );
            if (!ok || ret.length < 23 * 32) {
                revert TargetNotBroken(targetKind, targetId);
            }
            uint32 retSubnetId;
            uint8 status;
            assembly ("memory-safe") {
                retSubnetId := mload(add(ret, 32))      // slot 0: subnetId
                status := mload(add(ret, 64))           // slot 1: status (2 == QUARANTINED)
                pinnedCodeHash := mload(add(ret, 192))  // slot 5: verifierCodeHash
                brokenBlock := mload(add(ret, 704))     // slot 21: quarantinedHeight
                winner := mload(add(ret, 736))          // slot 22: fraudProver
            }
            if (retSubnetId != targetId || status != 2 || winner == address(0) || pinnedCodeHash == bytes32(0)) {
                revert TargetNotBroken(targetKind, targetId);
            }
            return (winner, pinnedCodeHash, brokenBlock);
        }

        revert TargetNotBroken(targetKind, targetId);
    }
}
