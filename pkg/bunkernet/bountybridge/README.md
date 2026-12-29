# BunkerNet Origin-Locked Bounty Bridges (`IoTeX SLH-DSA` & `Zcash RV64IM SPV + FROST`)

Zero-custody, post-quantum cross-chain bounty settlement engines for BunkerNet Hub (`chainId = 4691`). Sponsors keep 100% of bounty principal locked on the origin Layer-1 (`IoTeX` or `Zcash`) with automatic time-locked expiry refunds, so BunkerNet testnet resets or experimental chain upgrades carry **zero custody risk**. Payouts release **only** upon cryptographic proof that a pinned cipher (`0x670002` `BountyVault`) or connected consensus chain (`LightClientRegistry`) was broken on BunkerNet Hub.

By default, `bunkernet-stack` ships with **`BUNKERNET_ENABLE_BOUNTY_BRIDGE=false`** so Launch runs with zero extra contracts and zero UI surface changes. Flipping a single environment variable turns the entire Hub registry and telemetry surface on idempotently.

---

## 1. Architecture & Verified Cryptographic / Gas Specifications

```
┌───────────────────────────────────────────────────────────────────────────────────────┐
│ CHANNEL 1: ORIGIN IOTEX (Chain 4689 / 4690, Atlantic 0x64000B Active)                 │
│                                                                                       │
│  Sponsor ──► BunkerBountyEscrow.sol (IOTX / USDC locked, block.timestamp > expiry     │
│                     ▲                refunds 100% to sponsor)                         │
│                     │ claimWithKillProof(escrowId, KillClaim)                         │
│                     │  • Native 0x64000B v0x02 verifies 16,224 B SLH-DSA-SHA2-192s    │
│                     │  • Sorted-pair kill Merkle proof + pinnedVerifierCodeHash       │
│                     │  • Optional EIP-191 ECDSA / ERC-1271 cold-wallet redirect       │
└─────────────────────┼─────────────────────────────────────────────────────────────────┘
                      │ HubAnchorPK (48 B, AlgID 0x0012 = FIPS 205 SLH-DSA-SHA2-192s)
┌─────────────────────┴─────────────────────────────────────────────────────────────────┐
│ BUNKERNET HUB (Chain 4691, Precompiles 0x670001 / 0x670002 / 0x67000C)                │
│                                                                                       │
│  • 0x670002 BountyVault (status == Broken) + LightClientRegistry (QUARANTINED)        │
│  • ZcashBountyRegistry.sol ──► 0x67000C RV64IM Sandbox executes verify_zcash_spv.bin  │
│      - Verifies 140B Zcash header + Equihash (200,9) / (48,5) Wagner tree + PoW nBits │
│      - Verifies v1-v4 SHA256d & NU5 v5 ZIP-244 SPV Merkle proof + 53B "BNKZEC01" tag  │
│      - Winner submits ML-KEM-768 + ChaCha20-Poly1305 encrypted u1.../utest1... claim  │
└─────────────────────┬─────────────────────────────────────────────────────────────────┘
                      │ 1) Hub SLH-DSA-SHA2-192s kill proof + 2) ML-KEM-768 decrypt
┌─────────────────────▼─────────────────────────────────────────────────────────────────┐
│ CHANNEL 2: ZCASH L1 (CLTV P2SH Vault t3.../t2... ──► Shielded Orchard u1.../utest1...)│
│                                                                                       │
│  • Active branch (OP_IF): 2-of-3 Threshold FROST(secp256k1) co-signs Orchard payout   │
│  • Expiry branch (OP_ELSE): OP_CHECKLOCKTIMEVERIFY refunds 100% ZEC/TAZ to sponsor    │
│  • Strictly rejects transparent-only Unified Addresses (Orchard/Sapling required)     │
└───────────────────────────────────────────────────────────────────────────────────────┘
```

### Verified Artifact Sizes & Gas Benchmarks

| Component | Artifact / Precompile | Verified Size | Verified Execution Gas |
|---|---|---|---|
| **Origin IoTeX Escrow** | `systemcontracts/bunkernet/BunkerBountyEscrow.sol` | Creation `7,676 B` / Runtime `6,831 B` | Deploy `< 4.8M`; `claimWithKillProof` **`4,219,000` gas** (fits `< 5M` IoTeX Mainnet action cap, incl. `16,224 B` `SLH-DSA-SHA2-192s` calldata + `0x64000B`) |
| **Hub Zcash Registry** | `systemcontracts/bunkernet/ZcashBountyRegistry.sol` | Creation `11,312 B` / Runtime `9,431 B` | Idempotent Hub deploy (`< 45M` Hub action cap, embeds `27,560 B` RV64IM SPV verifier) |
| **Zcash RV64IM Light Client** | `pkg/rv64im/examples/verify_zcash_spv` (`verify_zcash_spv.bin`) | **`27,560 B`** (`0x27d171a6...c03f22dc`) | Pure `no_std` `riscv64im-unknown-none-elf` (zero external crates; inline `BLAKE2b` + `SHA-256`) |
| **Zcash Mainnet Equihash `(200,9)`** | `1,487 B` Zcash Mainnet Block #0 (`00040fe8...973dce08`) inside `0x67000C` | `140 B` header + `1,344 B` (`512 × 21-bit`) solution | **`3,567,298` RV64IM gas** (`2,830,177` steps — **14.27%** of BunkerNet's `25,000,000` cap) |
| **Zcash Regtest `(48,5)` Full Deposit SPV** | Header + Merkle branch + `CLTV` P2SH output + `53 B` `BNKZEC01` `OP_RETURN` | v4 Sapling (`SHA256d`) & NU5 v5 (`ZIP-244` `BLAKE2b-256`) | **`409,422` RV64IM gas** (v4) / **`429,479` RV64IM gas** (v5 ZIP-244); **`415,101` gas** via live `0x67000C` |
| **Hub Kill-Root Signature** | FIPS 205 `SLH-DSA-SHA2-192s` (`AlgID = 0x0012`) via `0x64000B` frame `v0x02` | `PK = 48 B`, `SK = 96 B`, `Sig = 16,224 B` | Verified natively on Origin IoTeX via `0x000000000000000000000000000000000064000B` |
| **Shielded Claim Privacy** | FIPS 203 `ML-KEM-768` + `HKDF-SHA256` + `ChaCha20-Poly1305` + `ZIP-316` `F4Jumble` | `EK = 1,184 B`, `CT = 1,088 B`, Orchard TLV `0x03` (`43 B`) | Zero plaintext Zcash address on-chain; AAD-bound to `(chainId, targetKind, targetId, codeHash, winner)` |
| **Threshold Zcash Co-Signer** | `2-of-3` `FROST(secp256k1)` with Feldman VSS & per-share verification | `GroupPubKey = 33 B`, `Sig = 65 B (R_33 \|\| z_32)` | Single-use nonces + identifiable abort (`*FROSTInvalidShareError`) on corrupt shares |

### Canonical Wire Formats

- **Origin IoTeX Root Attestation Digest (`32 B`)**:
  ```text
  SHA256("IoTeX-BunkerBounty-Root-v1" || uint64_be(originChainId) || address(escrowContract) || uint64_be(bunkerChainId) || uint64_be(hubBlockNumber) || bytes32(hubBlockHash) || bytes32(killsMerkleRoot))
  ```
- **Kill Merkle Leaf (`32 B`, sorted-pair `keccak256` tree)**:
  ```text
  keccak256(abi.encode("BUNKER_KILL_LEAF_V1", uint8(targetKind), uint32(targetId), bytes32(pinnedVerifierCodeHash), address(winnerOnBunker), uint64(brokenHubBlock)))
  ```
  (`targetKind`: `1 = CipherVault`, `2 = ConsensusSubnet`; `targetId` supports both vault IDs and cipher scheme IDs such as `0x8004`, attributing the earliest `brokenBlock` per `(schemeId, pinnedCodeHash)`.)
- **Zcash Deposit `OP_RETURN` Tag (`53 B` payload, `55 B` script `6a 35 <53B>`)**:
  ```text
  "BNKZEC01" (8B) || uint64_be(bunkerChainId) || uint8(targetKind) || uint32_be(targetId) || bytes32(pinnedVerifierCodeHash)
  ```
- **Zcash `CLTV` P2SH Vault `redeemScript`**:
  ```text
  OP_IF <33B_FROST_Group_PubKey> OP_CHECKSIG OP_ELSE <expiryHeight> OP_CHECKLOCKTIMEVERIFY OP_DROP <33B_Sponsor_Refund_PubKey> OP_CHECKSIG OP_ENDIF
  ```

---

## 2. 60-Second One-Switch Turn-On Checklist

Whenever you are ready to enable the Origin-Locked Bounty Bridges on a running `bunkernet-stack` deployment, follow these 3 steps (no database wipe, no Hub genesis reset, and zero downtime to existing subnets):

### Step 1 — Read BunkerNet Hub's `SLH-DSA-SHA2-192s` Anchor Public Key
On the `bunkernet-stack` host, extract the persisted 48-byte Hub anchor public key (`hubAnchorPkHex`):
```bash
HUB_ANCHOR_PK="0x$(jq -r '.hubAnchorPkHex' /var/lib/bunkernet/keys.json)"
echo "Hub SLH-DSA-SHA2-192s Anchor PK: $HUB_ANCHOR_PK"
```

### Step 2 — Deploy `BunkerBountyEscrow.sol` on Origin IoTeX (`Atlantic` Active)
Deploy `BunkerBountyEscrow` once onto Origin IoTeX (`chainId = 4689` Mainnet or `4690` Testnet) binding `(bunkerChainId = 4691, hubAnchorAlgId = 0x0012, hubAnchorPubKey = $HUB_ANCHOR_PK)`:
```bash
cd systemcontracts/bunkernet
forge create BunkerBountyEscrow.sol:BunkerBountyEscrow \
  --rpc-url "$IOTEX_ORIGIN_RPC_URL" \
  --private-key "$ORIGIN_DEPLOYER_PRIVATE_KEY" \
  --gas-limit 4800000 \
  --constructor-args 4691 18 "$HUB_ANCHOR_PK"
```
Record the printed `Deployed to: 0x...` address as `BUNKERNET_IOTEX_BOUNTY_ESCROW_ADDR`.

### Step 3 — Flip `BUNKERNET_ENABLE_BOUNTY_BRIDGE=true` & Restart `bunkernet-stack`
Add the following environment variables to `/etc/default/bunkernet-stack` (or your systemd drop-in / container env) and restart `bunkernet-stack`:

```bash
# Master One-Switch Toggle (default: false)
BUNKERNET_ENABLE_BOUNTY_BRIDGE=true

# Channel 1: Origin IoTeX SLH-DSA Bounty Escrow
BUNKERNET_IOTEX_ORIGIN_RPC_URL=https://babel-api.mainnet.iotex.io
BUNKERNET_IOTEX_BOUNTY_ESCROW_ADDR=0xYourDeployedBunkerBountyEscrowAddress

# Channel 2: Zcash RV64IM Equihash (200,9) SPV + 2-of-3 FROST Shielded Orchard Payouts
BUNKERNET_ZCASH_NETWORK=mainnet                    # mainnet (200,9 t3.../u1...), testnet (200,9 t2.../utest1...), or regtest (48,5)
BUNKERNET_ZCASH_VAULT_EXPIRY_HEIGHT=3500000        # Zcash CLTV block height after which sponsors can self-refund
BUNKERNET_ZCASH_MIN_DIFFICULTY_BITS=0x1f07ffff     # Compact nBits PoW floor enforced by ZcashBountyRegistry
BUNKERNET_ZCASH_RPC_URL=http://127.0.0.1:8232      # Optional zcashd / zingo JSON-RPC endpoint for z_sendmany Orchard payouts
BUNKERNET_ZCASH_RPC_USER=zcashrpc
BUNKERNET_ZCASH_RPC_PASS=replace-with-rpc-secret
BUNKERNET_ZCASH_FROM_ADDRESS=t3YourCLTVVaultAddress

# Optional: External Air-Gapped 2-of-3 FROST Committee Public Keys
# (If omitted, bunkernet-stack auto-generates and persists /var/lib/bunkernet/bounty-bridge-keys.json with mode 0600)
# BUNKERNET_FROST_GROUP_PUBKEY_HEX=0x02...         # 33-byte compressed secp256k1 FROST group public key
# BUNKERNET_FROST_MLKEM768_ENCAP_KEY_HEX=0x...     # 1184-byte FIPS 203 ML-KEM-768 encapsulation key
```

Restart and verify live status in one command:
```bash
sudo systemctl restart bunkernet-stack
curl -s http://127.0.0.1:8080/api/bounty-bridge/status | jq .
```

`/api/bounty-bridge/status` immediately reports:
- `hubAnchorAlgId` (`0x0012` / `SLH-DSA-SHA2-192s`) and 48-byte `hubAnchorPubKey`
- `iotex.bunkerBountyEscrow`, `activeBounties`, and `settledPayouts`
- `zcash.zcashBountyRegistry` (idempotently deployed on Hub), `spvVerifierCodeHash`, `vaultP2shAddress` (`t3...` / `t2...`), `frostGroupPubKey` (`33 B`), `frostMlkem768EncapKey` (`1,184 B`), `activeDeposits`, and `settledPayouts`

---

## 3. Rebuilding Artifacts & Running the Verification Suite

```bash
# 1. Rebuild pure no_std RV64IM Zcash Equihash (200,9)/(48,5) SPV light client binary (zero crates.io deps)
./pkg/rv64im/examples/build_zcash_spv.sh

# 2. Recompile Solidity contracts & regenerate systemcontracts/bunkernet/contracts.go
./systemcontracts/bunkernet/build.sh

# 3. Run unit, cryptographic vector, dual-chain E2E, RV64IM sandbox, and stack feature-flag tests
go test -v ./pkg/bunkernet/bountybridge/... ./pkg/rv64im/... ./tools/bunkernet-stack/...
go build ./tools/bunkernet-stack
```
