# 24-Validator Multi-Region WAN Post-Quantum Consensus & Stress-Test Report

- **Test Date:** 2026-12-14 (UTC)
- **Evaluated Baseline:** Pre-production post-quantum prototype branch of `iotex-core` (evaluating [IIP-64](https://github.com/iotexproject/iips/blob/master/iip-64.md), [IIP-66](https://github.com/iotexproject/iips/blob/master/iip-66.md), and experimental [IIP-67](https://github.com/iotexproject/iips/blob/master/iip-67.md) primitives prior to incremental upstreaming into `master`)
- **Authoritative Mainnet Baseline:** **2.5-second nominal block time** (`34,560` blocks/day; `12,614,400` blocks/year), **36 consensus delegates** rotating **24 active block producers** (`17/24` quorum)
- **Measured Cluster Cadence:** `3.0s` block interval across 24 active block producers in 3 US cloud regions (`us-west1`, `us-central1`, `us-east1`, driven from `us-east4`)

---

## 1. Executive Summary & Headline Scorecard

We deployed a **24-validator, 3-region US WAN IoTeX cluster** with **11.2–68.0 ms** measured cross-region RTT and drove all 24 active block producers end-to-end through **Stage 0/A (KZG Sunset + `CandidateGuard` + `SubtreeCert`) -> Stage B Dual (`ECDSA ∧ XMSS`) -> Stage C (100% Pure-Hash `SLH-DSA` root + `XMSS-SHA2_16_192` endorsements)**, followed by four structured stress-test phases up to block height **618**.

| Metric | Measured Result | Verdict / Notes |
|---|---|---|
| **Consensus Stage Transitions** | `Stage 0/A` (`h=1..144`) -> `Stage B` (`h=145..168`, 24 blocks) -> `Stage C` (`h=169..617`, **449 blocks**) | **PASS** — `0` classical leaks across 449 Stage C blocks |
| **XMSS Leaf Safety** | **8,528 unique `XMSS-SHA2_16_192` leaves**, **`0` leaf reuses** | **PASS** — strict monotonicity across boot, restart recovery, and overload |
| **Final 24/24 Convergence** | 24/24 identical block hash and delta state root at `h=617/618`; bit-for-bit identical `trie.db` (`3,596,225 B`) | **PASS** — 100% convergence across 3 US regions |
| **Phase 1 Stage C Block Interval** | **3.04s mean**, **3.0s P50 / P95 / P99**, 6.0s max (`0` view changes in 71 blocks) | **PASS** — steady 3.0s test cadence over 68 ms cross-US WAN |
| **Stage C Empty Block Overhead** | **31,445 B** raw protobuf (`30.71 KiB/blk`, **11.9x** classical empty) -> **~44.9 KiB/blk** on-disk `chain.db` | `1,688 B` header PQ sig + `17 x 1,708 B = 29,036 B` quorum endorsements |
| **Phase 2 Sustained / Peak TPS** | **42.08 TPS** peak sustained window; **1,134 user txs/block** (`15.02M` gas) peak block; **7,919 confirmed user txs** in Phase 2 (**14,439** total in Stage C) | **CPU-bounded by 0.25 vCPU/validator co-location** (see §2) |
| **Phase 3 Experimental PQ Accounts** | `CipherAccountFactory` deploy (`10.66M` gas), `registerPubKey` (`88,624` gas), `createAccount` inline (`228,490`) vs `keyId` (`177,931`, **-22.1%**); experimental RV64IM `ML-DSA-44` (`6.075M` gas, 12/12 ok), `Lamport-HORS` (`6.795M` gas, 12/12 ok) | **PASS** on prototype branch; `keyId` cuts 10 KiB pubkey calldata by **99.7%** (note: `0x67000C` is BunkerNet-only per IIP-67, not Mainnet) |
| **Phase 4 2x Overload + Recovery** | **0 chain halts**, **0 OOM kills**, 855 txs confirmed during 400 APS spike + 818 txs drained in 60s cooldown, peak RSS **679.2 MiB/validator** | **PASS** — clean recovery back to `round 0` with 24/24 convergence |
| **Projected `chain.db` Growth (Mainnet 2.5s)** | Empty Stage C: **1.59 GB/day (0.58 TB/yr)** on-disk; @ 50 TPS: **3.03 GB/day (1.10 TB/yr)** (`1.46x` BoltDB factor) | Manageable on commodity 2–4 TB NVMe; unpruned `consensus.db` adds **~0.40 TB/yr** at 2.5s and must be pruned |

---

## 2. Experimental Transparency & Scope Caveats

To keep these figures honest and reproducible, four scope boundaries must be read alongside the tables:

1. **CPU Co-location Caveat (`0.25 vCPU / validator`):** Due to an 8-vCPU available quota envelope in the test cloud project during this run, the 24 validators were distributed across **3 multi-region `n2-highmem-2` VMs** (8 isolated `iotex-server` processes per VM, each with its own database directory and network stack, assigned round-robin `i % 3` across the 3 regions) plus 1 `n2-standard-2` load-driver VM.
   - **100% production-faithful:** cryptographic wire sizes, signature counts, gas measurements, state roots, on-disk database growth per block/tx, and cross-region WAN RTTs.
   - **Host-bounded:** peak TPS (`42.1 TPS`) and CPU saturation under Phase 2/4 load reflect the `0.25 vCPU/validator` co-location ceiling; dedicated 4–8 vCPU validators with hardware SHA acceleration scale proportionally higher until bounded by block gas or GossipSub fanout.
2. **Test Cadence (`3.0s`) vs. Mainnet Baseline (`2.5s`):** The cluster ran at `blockInterval = 3.0s` (`72` blocks/epoch). All annual/daily storage projections and theoretical gas-limited TPS figures in §6 and §7 are explicitly reported at IoTeX Mainnet's authoritative **2.5-second block interval** (`34,560` blocks/day), with `3.0s` shown alongside for direct comparison.
3. **Prototype Networking Adjustments:** During cold-start on non-`SHA-NI` Intel Xeon N2 VMs, the prototype's experimental per-connection `SLH-DSA-192s` mutual PQ-TLS handshake hit four stacked libp2p/go-p2p timeouts (P0-1 in §8). Minimal remote timeout/fallback adjustments were applied strictly to the temporary cloud test build to complete Stages B/C and Phases 1–4; the root cause directly informed the final IIP-66 §8 transport architecture.
4. **Mainnet vs. BunkerNet Separation (IIP-67):** Phase 3 exercised experimental `RV64IM` (`0x67000C`) and `PubKey-ID` (`0x670001`) primitives on the prototype branch. Per finalized [IIP-67](https://github.com/iotexproject/iips/blob/master/iip-67.md), those primitives belong exclusively to the separate zero-value **BunkerNet** experimental testnet (`chainId 4691`) and are **not** activated on IoTeX Mainnet (`chainId 4689`).

---

## 3. Hardware, Multi-Region Topology & WAN RTT Matrix

### 3.1 Cloud Test Topology (All Temporary Resources Torn Down Post-Test)

| Logical Node Group | Cloud Region | Machine Profile | CPU Microarchitecture | Allocation | Role |
|---|---|---|---|---|---|
| Region A Validators (8 processes) | `us-west1` (Oregon) | `n2-highmem-2` | Intel Xeon Cascade Lake, 2.80 GHz (**no `sha_ni`**) | 2 vCPU / 16 GiB RAM / 80 GB SSD | Validators `00, 03, 06, 09, 12, 15, 18, 21` |
| Region B Validators (8 processes) | `us-central1` (Iowa) | `n2-highmem-2` | Intel Xeon Cascade Lake, 2.80 GHz (**no `sha_ni`**) | 2 vCPU / 16 GiB RAM / 80 GB SSD | Validators `01, 04, 07, 10, 13, 16, 19, 22` |
| Region C Validators (8 processes) | `us-east1` (S. Carolina) | `n2-highmem-2` | Intel Xeon Cascade Lake, 2.80 GHz (**no `sha_ni`**) | 2 vCPU / 16 GiB RAM / 80 GB SSD | Validators `02, 05, 08, 11, 14, 17, 20, 23` |
| Load & Telemetry Driver | `us-east4` (N. Virginia) | `n2-standard-2` | Intel Xeon Cascade Lake, 2.80 GHz (**no `sha_ni`**) | 2 vCPU / 8 GiB RAM / 50 GB SSD | Go `1.26.0` native `linux/amd64` build host, load injector, telemetry collector |

- **Local Reference Host (Keygen Comparison Only):** Apple Silicon M3 Ultra (28-core ARMv8/v9 with hardware `FEAT_SHA256` / `FEAT_SHA512` / `FEAT_SHA3`).
- **Chain Parameters:** `chainID=1`, `evmNetworkID=4689`, `blockInterval=3s`, `72` blocks/epoch, `WakeBlockGasLimit=25,000,000`, `TsunamiBlockGasLimit=50,000,000`, `qConStageAHeight=5`, `qConDualHeight=145`, `qConPureHeight=169`, `SubtreeCert` validity covering epochs `3..10` (`h=145..720`).

### 3.2 Measured Cross-Region Internal VPC WAN RTT Matrix

| Source Region -> Destination Region | Min RTT | **Avg RTT** | Max RTT | Jitter (`mdev`) | Packet Loss |
|---|---:|---:|---:|---:|---:|
| `us-east4` (driver) -> `us-east1` | 11.04 ms | **11.17 ms** | 11.61 ms | 0.22 ms | 0% |
| `us-east4` (driver) -> `us-central1` | 27.34 ms | **27.54 ms** | 28.20 ms | 0.33 ms | 0% |
| `us-west1` -> `us-central1` | 31.28 ms | **31.43 ms** | 32.00 ms | 0.28 ms | 0% |
| `us-central1` -> `us-east1` | 39.93 ms | **40.11 ms** | 40.69 ms | 0.29 ms | 0% |
| `us-east4` (driver) -> `us-west1` | 59.34 ms | **59.53 ms** | 60.27 ms | 0.37 ms | 0% |
| `us-west1` -> `us-east1` | 67.82 ms | **67.96 ms** | 68.44 ms | 0.24 ms | 0% |

---

## 4. Microarchitecture Finding: The Cloud Xeon `SHA-NI` Divide

A major operational takeaway from running pure-hash cryptography on commodity cloud VMs is the stark performance cliff between CPUs with and without hardware SHA-2 instructions.

### 4.1 Measured Performance Asymmetry

| Operation | Cloud Intel Xeon Cascade Lake (no `sha_ni`) | Apple M3 Ultra (hardware `FEAT_SHA256`) | Key Ratio / Implication |
|---|---|---|---|
| **`SLH-DSA-SHA2-192s` Sign (single-core)** | **`1,739 ms` (1.74 s)** | tens of milliseconds | Scalar SHA-256 fallback degrades signing by roughly an order of magnitude |
| **`SLH-DSA-SHA2-192s` Verify (single-core)** | **`1.48 ms`** | `< 0.3 ms` | **Sign-to-verify ratio of `1,175 : 1`** on non-`SHA-NI` Xeon |
| **24-Validator `SLH-DSA` + `XMSS-SHA2_16_192` Tree Pre-Gen** | ~24 min estimated on 2-vCPU Xeon | **`24.4 s`** across 28 cores | Fresh `h=16` (`65,536`-leaf) tree generation is strongly SHA-2 bound |

### 4.2 Why This Happens & How It Validates IoTeX's Layered Cryptography

1. **Legacy Server CPU Gap:** AMD EPYC (Zen 1+, 2017) and ARMv8 Crypto servers/mobile SoCs (Apple Silicon, AWS Graviton) include hardware SHA-2 instructions across the board, whereas mainstream Intel server Xeons (Skylake-SP, Cascade Lake, Cooper Lake — still widely allocated by default on GCP `n2`/`e2`, AWS `c5`/`m5`, and budget bare-metal hosts) lacked `SHA-NI` until 3rd-gen Xeon Ice Lake-SP (2021+). Without `SHA-NI`, each 64-round SHA-256 compression falls back to scalar `ROR/XOR/ADD` loops (4x–8x slower per core).
2. **Why `SLH-DSA-192s` Signing Is Heavy While Verification Is Fast:** FIPS 205's `-s` (small, `16,224 B`) parameter set uses a tall hypertree (`h=63, d=7`) plus 17 FORS trees of height 14 — requiring ~2.5–3.0 million SHA-256 compressions to sign, but only ~2,000 hashes along the authentication path to verify (`1.48 ms` even without `SHA-NI`).
3. **Architectural Validation Across Layers:**
   - **Consensus hot path ([IIP-66](https://github.com/iotexproject/iips/blob/master/iip-66.md)):** Stateless `SLH-DSA-192s` cannot sign per-block consensus votes at 2.5-second cadence on legacy cloud CPUs. Separating infrequent cold/sub-root `SLH-DSA-192s` certificates from pre-computed volatile **`XMSS-SHA2_16_192`** hot trees preserves pure-hash security (zero lattice/algebraic assumptions) with millisecond-class signing and verification.
   - **User accounts ([IIP-64](https://github.com/iotexproject/iips/blob/master/iip-64.md)):** Defaulting everyday accounts to `ML-DSA-65` (fast NTT polynomial arithmetic via `AVX2` on all CPUs) while supporting `SLH-DSA-192s` as a first-class hash-based option exploits the sign/verify asymmetry: end-user devices (smartphones/laptops) overwhelmingly carry hardware SHA-2 acceleration for low-frequency signing, while L1 validators only execute `Verify` (`1.48 ms`).
   - **P2P transport ([IIP-66 §8](https://github.com/iotexproject/iips/blob/master/iip-66.md)):** Per-connection `SLH-DSA-192s` handshakes are unsuited for interactive TCP mesh bring-up on commodity cloud hosts (see P0-1 in §8). Shipping standard `go-libp2p v0.52` hybrid `X25519MLKEM768` + `DisableNoise` (`go-p2p v0.3.9` / `iotex-core#5104`) and tracking upstream `libp2p` PQ peer-identity standards avoids cold-start handshake storms.

---

## 5. Consensus Transition (`Stage 0/A -> Stage B -> Stage C Pure-Hash`)

### 5.1 Transition Sequence Observed

1. **Stage A (`h=5`):** Confirmed `0x0a` KZG precompile sunset on live RPC (`Status != Success`) and post-sunset EIP-4844 blob transaction rejection. All **24/24 `BindCandidateGuard`** actions committed successfully.
2. **Epoch 2 Subtree Publication (`h=73+`):** All **24/24 `GuardedCandidateOp(OpPublishSubtreeCert)`** actions committed successfully (`StartEpoch=3, EndEpoch=10`, covering `h=145..720`).
3. **Stage B Dual (`ECDSA ∧ XMSS`, `h=145..168`) -> Stage C Pure-Hash (`h=169..617`):**
   - All 24 Stage B blocks minted at an exact **3.00s** mean / P50 / P95 / P99 / max interval.
   - Seamless cutover into Stage C at `h=169` with **0 classical signatures** across all 449 Stage C blocks.
   - Mid-run restart recovery at `h=217` resumed cleanly across all 24 validators with **0 XMSS leaf reuses**.

### 5.2 Wire & Block Endorsement Size Breakdown Across Stages

| Stage | Height Range | Blocks | Avg Block Proto (B) | Header PQ Sig (B) | PQ Endorsements / Blk | Single PQ Endorsement (B) | Total PQ Endorsements (B) | Footer Proto (B) | Classical Leaks | Unique XMSS Leaves | Leaf Reuses |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **Stage 0/A** (Classical ECDSA + 24 Guard/Cert txs) | `1..144` | 144 | 14,273.5 *(~2,650 B empty)* | 0 | 0 | 0 | 0 | 2,581 | 0 | 0 | 0 |
| **Stage B** (Dual `ECDSA ∧ XMSS`) | `145..168` | 24 | **34,093.0** | 1,688 | 17.00 | 1,708 | 29,036 | 31,668 | 0 | 432 | 0 |
| **Stage C** (Phase 1 Empty Baseline) | `307..377` | 71 | **31,445.3** | 1,688 | 17.00 | 1,708 | 29,036 | 29,101 | **0** | 1,278 | **0** |
| **Stage C** (Full Run incl. Phases 1–4, 14,439 txs) | `169..617` | 449 | **41,275.5** | 1,688 | 17.03 *(17–19)* | 1,708 | 29,089 | 29,154 | **0** | **8,096** *(8,528 total w/ Stage B)* | **0** |

> Switching from Stage B (`ECDSA ∧ XMSS`) to Stage C (`Pure-Hash XMSS`) reduces footer size by **2,567 B/block** (`31,668 B -> 29,101 B`) by dropping classical ECDSA endorsements. Relative to classical empty blocks (`~2.65 KiB`), a Stage C empty block is **30.71 KiB** (**11.9x**), dominated by the `17 x 1,708 B = 29,036 B` quorum of `XMSS-SHA2_16_192` endorsements plus the `1,688 B` proposer signature.

---

## 6. Stress-Test Results Across Phases 1–4

### 6.1 Phase 1 — Consensus-Only Baseline (71 Stage C Empty Blocks, `h=307..377`)

| Metric | Value | Notes |
|---|---|---|
| **Block Span** | `307..377` (71 blocks, 213s wall) | 100% Stage C Pure-Hash, 0 classical leaks, 1,278 unique XMSS leaves |
| **Block Interval** | **3.04s mean**, **3.0s P50 / P95 / P99**, 3.0s min, 6.0s max | 69/70 intervals were exactly 3.0s; 1 interval took 6.0s |
| **View Changes (`round > 0`)** | **0** | 100% round-0 finality over 68 ms cross-US WAN |
| **Raw Block Size** | **31,445.3 B/blk** (`30.71 KiB/blk`) | Empty consensus baseline |
| **On-Disk Growth (Steady-State Factor)** | `chain.db` **~44.9 KiB/blk** (`1.46x` raw proto over 617 blks); `trie.db` **+4.64 KiB/blk**; `consensus.db` **+6.51 KiB/blk** *(idle phase)* / **31.6 KiB/blk** *(full run avg)* | BoltDB allocates in multi-MB extents |
| **VM CPU (8 co-located vals / 2 vCPU)** | 84.8% – 94.7% (`load1 = 11.8–14.3`) | Baseline saturation from 8 co-located GossipSub + XMSS verify loops on 2 vCPUs |
| **Validator RAM (RSS)** | **278.3 – 280.4 MiB avg/val** (max **316.6 MiB/val**) | Includes full in-RAM `XMSS-SHA2_16_192` Merkle tree (~100–130 MiB/validator) |
| **Cross-Region NIC Bandwidth** | **115.6 – 121.1 Mbps RX / 110.7 – 129.1 Mbps TX per VM** (**~14.4–16.1 Mbps/validator**) | See P1-3 in §8 for GossipSub amplification analysis |

### 6.2 Phase 2 — High-Volume Native/EVM Transfer Throughput Ramp (`100 -> 200 -> 350 -> 500 APS`)

Submitted a 50/50 mix of native IOTX transfers and EVM storage-contract writes concurrently across all 24 validator endpoints using 48 funded accounts.

| Ramp Step | Heights (Blks / Wall) | Interval Mean / P50 / P95 / Max | Confirmed User Txs (Max/Blk) | **Chain Confirmed User TPS** | Confirm Latency P50 / P95 / P99 | Avg / Max Gas per Block | Avg Block Proto (B) | `round > 0` Mentions | VM CPU % (8 vals) | Peak Val RSS (MiB) | Per-Val NIC RX / TX (Mbps) |
|---|---|---|---:|---:|---|---:|---:|---:|---:|---:|---:|
| **APS = 100** | `380..401` (22 / 132s) | 6.29s / 6s / 12s / 15s | 2,393 (514) | **18.13 TPS** | 46.5s / 90.1s / 92.0s *(684 polled ok)* | 1.42M / 6.66M | 56,254 | 32 *(r=1..4)* | 85.7–98.0% | 427.8 | 9.1–10.7 / 8.9–12.5 |
| **APS = 200** *(backlog drain)* | `402..408` (7 / 48s) | 8.00s / 6s / 12s / 15s | 2,020 (604) | **42.08 TPS** | *contract deploy timeout under backlog* | 3.79M / 8.01M | 96,985 | 18 *(r=1..5)* | 81.6–98.4% | 522.9 | 9.7–11.9 / 9.6–13.5 |
| **APS = 350** | `411..425` (15 / 129s) | 9.21s / 6s / 24s / 24s | 1,502 (534) | **11.64 TPS** | 76.0s / 99.2s / 99.5s *(373 polled ok)* | 1.31M / 6.93M | 54,634 | 56 *(r=1..9)* | 84.0–96.7% | 674.6 | 8.8–9.4 / 8.3–10.3 |
| **APS = 500** *(backlog drain)* | `426..433` (8 / 57s) | 8.14s / 6s / 15s / 15s | 2,004 (**1,134**) | **35.16 TPS** | *contract deploy timeout under backlog* | 3.30M / **15.02M** | 88,487 | 18 *(r=1..8)* | 83.2–96.2% | 674.8 | 9.1–11.3 / 9.2–12.1 |
| **Phase 2 Total** | **52 blocks** | — | **7,919** | **21.6 avg / 42.1 peak** | — | — | **228.4 B/tx** marginal proto | **124** | **90–98%** | **674.8 MiB** | **~9–13 Mbps/val** |

- **Interpretation:** Already at `APS=100`, 8 co-located validators sharing 2 vCPUs hit **95–98% CPU** (`load1 = 18–22`), causing block execution + endorsement verification to exceed `acceptBlockTTL` and inducing `round > 0` view changes. Even under that severe CPU starvation, individual Stage C blocks cleanly committed up to **1,134 user transactions (`15.02M` gas)** and maintained 24/24 bit-for-bit convergence at every checkpoint.

### 6.3 Phase 3 — Experimental PQ Smart Accounts, `PubKey-ID` Cache & `RV64IM` Sandbox

Executed across `h=528..600` on the prototype branch. As noted in §2, `0x670001` (`PubKey-ID` cache) and `0x67000C` (`RV64IM` sandbox) are **BunkerNet ([IIP-67](https://github.com/iotexproject/iips/blob/master/iip-67.md)) experimental primitives** and are not enabled on Mainnet.

#### 6.3.1 One-Time Deployment & Registration Gas

| Operation | Measured Gas | Notes |
|---|---:|---|
| Deploy `CipherAccountFactory` (`22,578 B` initcode + inner `PluggableCipherAccount` impl) | **10,658,569** | Exceeds default `5M` action gas limit; requires `>10M` unless implementation is deployed separately (see P2-1 in §8) |
| `CipherRegistry.registerPubKey(SLH-DSA-192s, 48 B)` | **88,624** | One-time registration returning 32-byte `keyId` |
| `createAccount` (`SLH-DSA-192s`, **Inline 48 B PK**) | **228,490** | EIP-1167 minimal proxy clone storing full pubkey |
| `createAccountWithKeyId` (`SLH-DSA-192s`, **32 B `keyId`**) | **177,931** | **-50,559 gas (-22.1%)** savings even on a 48-byte public key |

#### 6.3.2 On-Chain Verification Gas, Latency & Gas-Limited Max TPS

| Sub-Benchmark | Scheme | Mode | PK / Sig (B) | Calldata (B/tx) | Confirmed | **Avg Gas / Tx** | Latency P50 / P95 (ms) | **Gas Cap TPS (25M / 2.5s)** | **Gas Cap TPS (50M / 2.5s)** |
|---|---|---|---:|---:|---:|---:|---:|---:|---:|
| `DirectVerify_SLHDSA192s_InlinePK` | SLH-DSA-SHA2-192s | `0x64000B` inline | 48 / 16,224 | 16,313 | **8 / 8** | **4,088,250** | 4,433 / 7,557 | **2.45 TPS** | **4.89 TPS** |
| `DirectVerify_SLHDSA192s_KeyIDCache` | SLH-DSA-SHA2-192s | `0x670001` `keyId` | 48 / 16,224 | 16,356 | **8 / 8** | **4,099,000** | 5,095 / 7,150 | **2.44 TPS** | **4.88 TPS** |
| `RV64IM_Sandbox_MLDSA44_Inline` | ML-DSA-44 | `0x67000C` inline | 1,312 / 2,420 | 24,260 *(incl. ELF)* | **12 / 12** | **6,075,000** | 8,756 / 16,746 | **1.65 TPS** | **3.29 TPS** |
| `RV64IM_Sandbox_LamportHORS_Inline` | Lamport-HORS-SHA256 | `0x67000C` inline | **10,240** / 160 | 27,140 *(incl. ELF)* | **12 / 12** | **6,795,000** | 5,395 / 13,773 | **1.47 TPS** | **2.94 TPS** |

> **Large-Key `PubKey-ID` Impact:** For compact-PK / large-sig schemes like `SLH-DSA-192s` (`48 B` PK), `verifyByKeyId` only saves 16 B on the key while adding ABI overhead, though `createAccountWithKeyId` still cuts account-creation gas by **22.1%**. For large-PK schemes like **`ML-DSA-44` (`1,312 B` PK)** and **`Lamport-HORS-SHA256` (`10,240 B` PK)**, replacing the inline pubkey with a 32-byte `keyId` cuts per-tx pubkey bytes by **97.6% (`-1,280 B/tx`)** and **99.7% (`-10,208 B/tx`)**, saving **`~14.6 KiB/tx`** on-disk in `chain.db` and **`~1.02M` calldata gas/tx** (at IoTeX's 100 gas/byte calldata cost) on Lamport-HORS.
>
> *Note:* On IoTeX Mainnet (`master`), `0x64000B` (`PQVerifier`, merged in `#5111`) gas pricing under [IIP-64 §3.4](https://github.com/iotexproject/iips/blob/master/iip-64.md) will be finalized via dedicated `amd64` (with and without `SHA-NI`) and `arm64` micro-benchmarks before activation.

### 6.4 Phase 4 — 2x Overload Saturation Spike (400 APS, 120s) & 60s Cooldown Recovery

| Sub-Phase | Heights (Blks / Wall) | Interval Mean / P50 / P95 / Max | Confirmed User Txs (Max/Blk) | Chain User TPS | Confirm Latency P50 / P95 / P99 | `round > 0` Mentions | VM CPU % | Peak Val RSS (MiB) | Per-Val NIC RX / TX (Mbps) |
|---|---|---|---:|---:|---|---:|---:|---:|---:|
| **Overload Spike** (400 APS, 120s, 9,011 accepted) | `603..613` (11 / 90s) | 9.00s / **3s** / 24s / 33s | 855 (**782**) | 9.50 TPS | 60.3s / 101.8s / 123.6s | 73 *(r=1..20)* | 83.7–92.2% | 659.6 | 6.1–7.1 / 5.9–7.8 |
| **60s Cooldown** (load stopped) | `614..617` (4 / 60s) | 20.00s / 18s / 18s / 39s | **818** (540) | **13.63 TPS** | *(draining queued backlog)* | 29 *(falling 23->0)* | 85.1–94.1% | **679.2** *(5.13 GiB/VM)* | 5.2–7.3 / 4.7–7.9 |

- **Liveness & Safety:** Zero chain halts, zero OOM kills (`5.13 GiB / 16 GiB` VM RSS), zero dropped blocks, and clean backlog draining with rounds returning to `round 0` and 24/24 bit-for-bit convergence verified at `h=617/618`.

---

## 7. On-Disk Storage Breakdown & Mainnet 1-Year Projections

### 7.1 Measured On-Disk Footprint at Height 618 (144 Stage 0/A + 24 Stage B + 449 Stage C, 14,490 User Txs)

| Database File | Region A Sample | Region B Sample | Region C Sample | 3-Region Mean | Avg Per Block (617 blks) | Notes |
|---|---:|---:|---:|---:|---:|---|
| **`chain.db`** | 31.77 MB | 30.18 MB | 31.90 MB | **31.28 MB** | **50.7 KB/blk** | **1.46x** BoltDB overhead over 21.41 MB raw proto |
| **`consensus.db`** | 15.63 MB | 20.32 MB | 22.50 MB | **19.48 MB** | **31.6 KB/blk** | XMSS PreSignGuard journal + Roll-DPoS endorsements (**unpruned**) |
| **`index.db`** | 8.39 MB | 8.39 MB | 8.39 MB | **8.39 MB** | 13.6 KB/blk | Action/receipt BoltDB index (14,490 txs) |
| **`trie.db`** | **3,596,225 B** | **3,596,225 B** | **3,596,225 B** | **3.60 MB** | **5.8 KB/blk** | **Bit-for-bit identical** across all 3 regions |
| `bloomfilter.index.db` | 0.67 MB | 0.79 MB | 0.81 MB | 0.76 MB | 1.2 KB/blk | EVM log bloom index |
| `candidate.index.db` + others | 0.18 MB | 0.18 MB | 0.31 MB | 0.23 MB | 0.4 KB/blk | Auxiliary indexes & actpool cache |
| **Total Data Dir** | **60.23 MB** | **63.46 MB** | **67.51 MB** | **63.73 MB** | **103.3 KB/blk** | `chain.db` (49%) + `consensus.db` (31%) dominate |

- **Marginal Transaction Size (Phase 2, 7,919 mixed native/EVM txs across 52 blocks):** **`228.4 B/tx`** raw protobuf -> **`333.8 B/tx`** effective on-disk `chain.db` (`1.46x` BoltDB factor).

### 7.2 Projected `chain.db` Storage Growth — Mainnet (`2.5s`) vs. Test Cadence (`3.0s`)

Using measured `31,445.3 B/blk` empty Stage C raw protobuf, `228.4 B/tx` marginal transfer/EVM protobuf, and `1.46x` empirical BoltDB on-disk amplification (`34,560` blocks/day at `2.5s`; `28,800` blocks/day at `3.0s`):

| Workload Scenario | Raw Block Size (`2.5s`) | MB / 1,000 Blks (Raw / On-Disk) | **Mainnet `2.5s` GB/day** (Raw / On-Disk) | **Mainnet `2.5s` TB/year** (Raw / On-Disk) | Test `3.0s` On-Disk TB/year |
|---|---:|---:|---:|---:|---:|
| **Stage 0/A Empty (Classical ECDSA)** | 2.6 KiB | 2.6 / 3.9 MB | 0.09 / **0.13 GB/d** | 0.03 / **0.05 TB/yr** | 0.04 TB/yr |
| **Stage C Empty (Pure-Hash XMSS)** | **30.7 KiB** | **31.4 / 45.9 MB** | 1.09 / **1.59 GB/d** | 0.40 / **0.58 TB/yr** | 0.48 TB/yr |
| **Stage C @ 20 TPS** (EVM/Native) | 41.9 KiB | 42.9 / 62.6 MB | 1.48 / **2.16 GB/d** | 0.54 / **0.79 TB/yr** | 0.69 TB/yr |
| **Stage C @ 50 TPS** (EVM/Native) | 58.6 KiB | 60.0 / 87.6 MB | 2.07 / **3.03 GB/d** | 0.76 / **1.10 TB/yr** | 1.01 TB/yr |
| **Stage C @ 100 TPS** (EVM/Native) | 86.5 KiB | 88.5 / 129.3 MB | 3.06 / **4.47 GB/d** | 1.12 / **1.63 TB/yr** | 1.53 TB/yr |
| **Stage C + 1 TPS 10 KiB PK (Inline)** | 56.1 KiB | 57.4 / 83.9 MB | 1.99 / **2.90 GB/d** | 0.72 / **1.06 TB/yr** | 0.96 TB/yr |
| **Stage C + 1 TPS 10 KiB PK (`keyId`)** | **31.2 KiB** | **31.9 / 46.6 MB** | 1.10 / **1.61 GB/d** | 0.40 / **0.59 TB/yr** | 0.49 TB/yr |

> **Storage Headline (2.5s Mainnet):** Moving to 100% Pure-Hash Stage C adds **`~0.53 TB/year`** of fixed `chain.db` endorsement baseline (`0.58 TB/yr` vs `0.05 TB/yr` classical; `1.10 TB/yr` at sustained 50 TPS) — comfortably within commodity 2–4 TB NVMe validator disks, **provided** (a) `consensus.db` implements rolling pruning of finalized historical endorsement rounds (otherwise unpruned `consensus.db` adds **`+1.09 GB/day = +0.40 TB/year`** at 2.5s blocks), and (b) non-archival nodes prune XMSS witnesses beyond `FINALITY_RETENTION_EPOCHS = 720` once epoch checkpoints finalize per [IIP-66 §6](https://github.com/iotexproject/iips/blob/master/iip-66.md).

---

## 8. Production Engineering Findings & Actionable Design Guidance

This multi-region test uncovered five concrete engineering issues that single-host unit tests do not expose, directly informing IoTeX's production implementation roadmap:

### P0-1: Interactive Per-Connection `SLH-DSA-192s` PQ-TLS Handshakes Deadlock on Non-`SHA-NI` Cloud CPUs
- **Root Cause:** On non-`SHA-NI` Xeon Cascade Lake (`1.74s` per `SLH-DSA-192s` sign), sequential mutual authentication takes **~3.50s** uncontended and **35–42s** under concurrent DHT boot storms — colliding with four stacked libp2p/go-p2p timeouts (`defaultDialTimeoutLocal = 5s` for RFC-1918 cloud VPC links, `defaultPQPreAuthReadTimeout = 5s`, `defaultAcceptTimeout = 15s`, and DHT `RefreshQueryTimeout = 10s`).
- **Resolution & Spec Alignment:** **Adopted in [IIP-66 §8](https://github.com/iotexproject/iips/blob/master/iip-66.md) and shipped in `go-p2p v0.3.9` / `iotex-core#5104`.** Interactive P2P transport uses industry-standard `go-libp2p v0.52` hybrid `X25519MLKEM768` (`< 1 ms` handshake) + opt-in `DisableNoise`, tracking upstream `libp2p` PQ peer-identity specifications rather than signing `SLH-DSA-192s` per TCP connection.

### P0-2: `go-p2p` `peerManager.ConnectedPeers()` Excludes Bootstrap Peers (`blocksync: no peers` Stalls)
- **Root Cause:** `go-p2p/peerManager.go` unconditionally skips peers in `pm.bootstrap` inside `ConnectedPeers()`. A freshly restarted validator connected only to bootstrap peers receives live GossipSub blocks yet stalls in `BlockSync` with `no peers` until DHT discovers a non-bootstrap peer.
- **Required Production Fix:** In `go-p2p`, fall back to returning connected bootstrap peers when the non-bootstrap peer set is empty (or make bootstrap exclusion configurable for validator networks where bootnodes serve sync traffic).

### P1-1: `XMSS-SHA2_16_192` Cold-Start Tree Generation Takes `60–85s` on 2-vCPU Non-`SHA-NI` Hosts (Important IIP-66 §4.2 Security Boundary)
- **Root Cause:** Generating a fresh `65,536`-leaf (`h=16`) `XMSS-SHA2_16_192` tree from OS CSPRNG entropy consumed **125s CPU (`60–85s` wall)** on a 2-vCPU non-`SHA-NI` Xeon N2.
- **Security Invariant (Do NOT Cache Private XMSS Trees on Disk):** Under finalized **[IIP-66 §4.2](https://github.com/iotexproject/iips/blob/master/iip-66.md)**, XMSS private seeds and authentication-path state **MUST remain strictly in locked volatile memory (RAM-only)** and be discarded on every restart to prevent catastrophic WOTS+ leaf reuse under VM/disk snapshot rollbacks. Persisting an encrypted on-disk XMSS tree cache for restart reuse is **explicitly forbidden**.
- **Correct Engineering & Operational Mitigations:**
  1. **Validator Hardware Spec (Mandatory Pre-Activation Guidance):** Require `SHA-NI` (x86: AMD EPYC `c2d`/`n2d` or Intel 3rd+ gen Xeon `c3`/`c6i`/`c7i`) or `ARMv8 Crypto` (AWS Graviton3+ `c7g`) with `>= 4–8` vCPUs — cutting fresh in-RAM `h=16` tree generation on restart from `60–85s` down to **~2–4 seconds**.
  2. **Zero-Downtime Routine Rotation:** Keep background RAM pre-generation active at `leafIndex == 60,000` per IIP-66 §4.2 so routine subtree rollovers incur zero pause; rely on staggered restarts and `startupAbstention` for crash recovery.

### P1-2: Unpruned `consensus.db` Grows at `~31.6 KB/Block` (`~0.40 TB/Year` at 2.5s Mainnet)
- **Root Cause:** Storing finalized Stage B/C pure-hash endorsement rounds without rolling compaction caused `consensus.db` to reach `15.6–22.5 MB` over 617 blocks (31% of total validator disk footprint).
- **Required Production Fix (Stage B/C Pre-Activation Gate):** Retain only the compact durable `PreSignGuard` leaf/height/round watermark (`eManagerDB` reservations required by IIP-66 §4.2) and prune finalized historical endorsement payloads older than 2 epochs.

### P1-3: High Idle Cross-Region P2P Bandwidth Under Pure-Hash Stage C (`~14–16 Mbps/Validator`)
- **Root Cause:** Even during Phase 1 empty blocks (`30.7 KiB/blk` every 3s), per-validator NIC traffic averaged **14.4–16.1 Mbps** across 9–20 connected peers — roughly **8x** higher than the `~1.8 Mbps/val` theoretical floor for `D=6` fanout of `block + 24x2 XMSS endorsements` due to high mesh degree and GossipSub `IHAVE`/`IWANT` re-gossip.
- **Required Production Fix (Stage B/C Pre-Activation Gate):** Tune validator-mesh GossipSub parameters (`D=6, Dlo=4, Dhi=8`) and `MaxPeers`, and benchmark compact wire deduplication for repeated committee metadata.

### P2-1: `CipherAccountFactory` Constructor Gas (`10.66M`) vs. Default `ActionGasLimit` (`5M`)
- **Root Cause:** Deploying `CipherAccountFactory` with an inline `PluggableCipherAccount` deployment in its constructor consumed **10,658,569 gas**, exceeding the default `5M` per-action gas cap.
- **Recommended Pattern (BunkerNet / Smart Account Tooling):** Deploy the `PluggableCipherAccount` implementation contract separately and pass its address to the factory constructor, cutting factory deployment gas roughly in half.

---

## 9. Validator Hardware Checklist (Derived From This Study)

Before Stage B/C consensus activation ([IIP-66](https://github.com/iotexproject/iips/blob/master/iip-66.md)), delegate operators should verify host capabilities via `/proc/cpuinfo`:

- **Required CPU flags:** `sha_ni` (x86-64) **or** `sha2` (ARM64).
- **Recommended cloud families:** GCP `c2d`/`n2d` (AMD EPYC), GCP `c3`/`n3` (4th+ gen Xeon), AWS `c6a`/`c7a` (AMD EPYC), `c6i`/`c7i` (3rd/4th+ gen Xeon), or `c7g`/`c8g` (Graviton).
- **Avoid for consensus validators:** Legacy Intel Skylake / Cascade Lake families lacking `sha_ni` (e.g., default GCP `n1`/`n2`/`e2`, AWS `c5`/`m5`).
- **Storage:** Non-snapshotted local NVMe SSD (`>= 2–4 TB`) with live VM/disk snapshots disabled on the `eManagerDB` volume per [IIP-66 §4.2](https://github.com/iotexproject/iips/blob/master/iip-66.md).
