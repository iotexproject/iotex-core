# 24-Validator Multi-Region WAN Post-Quantum Consensus & Stress-Test Report

> **Status: Informative prototype report — NOT release evidence.**
> Per [IIP-66 §9](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md) (`Draft`), benchmark results are **not** release evidence unless the exact build commit, cluster configuration, load scripts, and raw telemetry logs are published. Those prototype artifacts are not published in this repository, so the cloud measurements below cannot be independently reproduced from this repo alone. **This report does not satisfy the IIP-64 §6.1 requirement for a block-size propagation benchmark on a realistic WAN validator topology** (which still requires blocks filled with `Type 0x06` `PROOF` frames up to the `25M` gas limit across separate multi-continent validator hosts with per-node propagation and `BlockSync` measurements).

- **Test Date:** 2026-12-14 (UTC)
- **Evaluated Baseline:** Pre-production post-quantum prototype branch of `iotex-core` (evaluating `Draft` [IIP-63](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-63.md), [IIP-64](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-64.md), [IIP-66](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md), and experimental [IIP-67](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-67.md) primitives pinned at `iotexproject/iips@8dc24dae7bdc1eaf3e4287be3e89254a865bf85f`, prior to incremental upstreaming into `master`; `iotexproject/iips` has since advanced through `IIP-64 Rev 19+`, though the baseline items cited in this report have not changed)
- **Authoritative Mainnet Baseline:** **2.5-second nominal block time** (`34,560` blocks/day; `12,614,400` blocks/year), **36 consensus delegates** rotating **24 active block producers** (`17/24` quorum), **`25,000,000` Wake block gas limit**
- **Measured Cluster Cadence:** `3.0s` block interval across 24 active block producers in 3 US cloud regions (`us-west1`, `us-central1`, `us-east1`, driven from `us-east4`)
- **Key Hygiene:** Although this isolated test cluster configured Mainnet chain IDs (`chainID=1`, `evmNetworkID=4689`), **all validator, delegate, and load-driver keys were throwaway test-only keys generated solely for this ephemeral benchmark and destroyed with the cluster**.

---

## 1. Executive Summary & Headline Scorecard

We deployed a **24-validator, 3-region US WAN IoTeX prototype cluster** with **31.4–68.0 ms** measured inter-validator RTT (**11.2–59.5 ms** from the `us-east4` load driver) and drove all 24 active block producers through prototype **Stage 0/A (KZG Sunset + `CandidateGuard` + `SubtreeCert`) -> Stage B Dual (`ECDSA ∧ XMSS`) -> Stage C (100% Pure-Hash `SLH-DSA` root + `XMSS-SHA2_16_192` endorsements)**, followed by four structured stress-test phases up to block height **618**.

| Metric | Measured Result | Verdict / Notes |
|---|---|---|
| **Prototype Stage Transitions** | `Stage 0/A` (`h=1..144`) -> `Stage B` (`h=145..168`, 24 blocks) -> `Stage C` (`h=169..617`, **449 blocks**) | **Prototype switch observed** — `0` classical signatures on-chain across 449 Stage C blocks; note Stage C activated mid-epoch at `h=169` without full IIP-66 readiness gates (see §2, §5.1) |
| **XMSS On-Chain Leaf Uniqueness** | **8,528 unique `XMSS-SHA2_16_192` leaves**, **`0` reuses among on-chain signatures** | **On-chain only** — covers committed header + footer signatures (`8,528`); full per-validator signing journals (`34,529–35,002` leaves lower bound assuming round 0 only — proposer mint + optional separate round proposal + `3 × 24` votes across 473 Stage B/C blocks — plus extra `round > 0` leaves and the `h=217` restart) were **not** audited here |
| **Final 24/24 Convergence** | 24/24 identical block hash and delta state root at `h=617/618`; bit-for-bit identical `trie.db` (`3,596,225 B`) | **PASS** — 100% state convergence across 3 US regions |
| **Phase 1 Stage C Block Interval** | **3.04s mean**, **3.0s P50 / P95**, **6.0s P99 / max** (69×3.0s + 1×6.0s; `1` round-1 commit, `69/70 = 98.6%` round-0 commits) | **PASS** — steady 3.0s test cadence across 31.4–68.0 ms inter-validator WAN (see §6.1 for the single 6.0s round-1 interval) |
| **Stage C Empty Block Overhead** | **31,445 B** raw protobuf (`30.71 KiB/blk`, **11.9x** classical empty) | `1,688 B` header PQ sig + `17 x 1,708 B = 29,036 B` quorum endorsements |
| **Phase 2 Throughput** | **42.1 TPS** over a 48 s backlog-drain window (7 blocks / 6 intervals); **18.1 TPS** at 100 APS offered load (median interval 6 s, rounds up to 4); **1,134 user txs/block** (`15.02M` gas) peak block; **7,919** confirmed user txs in Phase 2 (**14,439** total in Stage C) | **Not a sustained-throughput result** — hosts had **0.25 vCPU per validator** (see §2, §6.2) |
| **Phase 3 Experimental PQ Accounts (Prototype Gas)** | `CipherAccountFactory` deploy (`10.66M` gas), `registerPubKey` (`88,624` gas), `createAccount` inline (`228,490`) vs `keyId` (`177,931`, **-22.1%** marginal excl. one-time `88,624` `registerPubKey`; saves net gas only when `>= 2` accounts share one registered key); experimental RV64IM `ML-DSA-44` (`6.075M` gas, 12/12 ok), `Lamport-HORS` (`6.795M` gas, 12/12 ok) | **Prototype gas, not for Mainnet pricing** (`0x670001`/`0x67000C` are BunkerNet-only per Draft IIP-67, not Mainnet; see §6.3) |
| **Phase 4 2x Overload + 60s Cooldown** | **0 chain halts**, **0 OOM kills**, 855 txs confirmed during 400 APS spike + 818 txs drained in 60s cooldown (3 intervals: mean 20.0s, median 18s, max 39s), peak RSS **679.2 MiB/validator** | Log-counted `round > 0` mentions fell to `0` (log counter only) with 24/24 convergence at `h=617/618`; block cadence after `h=617` was not captured (cooldown intervals through `h=617` were still 18–39s) |
| **Projected Raw `chain.db` Growth (Mainnet 2.5s)** | Empty Stage C: **1.09 GB/day (0.40 TB/yr)** raw unpruned (matches Draft IIP-66 §9); @ 50 TPS: **2.07 GB/day (0.76 TB/yr)** raw | See §7.2 for small-file bbolt overhead caveats; `consensus.db` growth (`0.40 TB/yr`) was prototype-only (`master` overwrites per-height state) |

---

## 2. Experimental Transparency & Scope Caveats

To keep these figures honest and properly scoped, five boundaries must be read alongside the tables:

1. **Informative Prototype Run (Non-Reproducible From This Repo):** The exact prototype commit, cluster config, load scripts, and raw logs are not committed here. Per Draft [IIP-66 §9](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md), these figures are informative engineering inputs and **not** release or activation evidence.
2. **CPU Co-location Caveat (`0.25 vCPU / validator`):** Due to an 8-vCPU available quota envelope in the test cloud project during this run, the 24 validators were distributed across **3 multi-region `n2-highmem-2` VMs** (8 isolated `iotex-server` processes per VM, each with its own database directory and network stack, assigned round-robin `i % 3` across the 3 regions) plus 1 `n2-standard-2` load-driver VM.
   - **Production-representative:** cryptographic wire sizes, on-chain signature counts, state-root convergence, and cross-region WAN RTTs.
   - **Host- or prototype-bounded:** throughput (`42.1 TPS` backlog drain / `18.1 TPS` at 100 APS) and CPU saturation under Phase 2/4 load reflect the `0.25 vCPU/validator` co-location ceiling; Phase 3 gas costs reflect the prototype gas schedule (not `master`); and on-disk BoltDB amplification (`1.46x` on a 31 MB file) and `consensus.db` accumulation are small-file / prototype artifacts (see §6.3, §7).
3. **Mid-Epoch Stage C Activation & Test Cadence (`3.0s`) vs. Mainnet Baseline (`2.5s`):** The cluster ran at `blockInterval = 3.0s` (`72` blocks/epoch, boundaries at heights `73`, `145`, `217`, ...). Stage B activated on the epoch boundary at `h=145`, but Stage C activated **mid-epoch at `h=169`** and **without the full Draft IIP-66 readiness gates** — so this run exercises prototype stage-switching mechanics rather than spec-compliant Mainnet Stage C activation. All annual/daily storage projections in §7 are explicitly reported at IoTeX Mainnet's authoritative **2.5-second block interval** (`34,560` blocks/day), with `3.0s` shown alongside for direct comparison.
4. **Prototype Networking Adjustments:** During cold-start on non-`SHA-NI` Intel Xeon N2 VMs, the prototype's experimental per-connection `SLH-DSA-192s` mutual PQ-TLS handshake hit four stacked libp2p/go-p2p timeouts (P0-1 in §8). Minimal remote timeout/fallback adjustments were applied strictly to the temporary cloud test build to complete Stages B/C and Phases 1–4; the root cause directly informed Draft IIP-66 §8 transport guidance.
5. **Mainnet vs. BunkerNet Separation (Draft IIP-67):** Phase 3 exercised experimental `RV64IM` (`0x67000C`) and `PubKey-ID` (`0x670001`) primitives on the prototype branch. Per `Draft` [IIP-67](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-67.md), those primitives belong exclusively to the separate zero-value **BunkerNet** experimental testnet (`chainId 4691`) and are **not** activated on IoTeX Mainnet (`chainId 4689`).

---

## 3. Hardware, Multi-Region Topology & WAN RTT Matrix

### 3.1 Cloud Test Topology (All Temporary Resources & Keys Torn Down Post-Test)

| Logical Node Group | Cloud Region | Machine Profile | CPU Microarchitecture | Allocation | Role |
|---|---|---|---|---|---|
| Region A Validators (8 processes) | `us-west1` (Oregon) | `n2-highmem-2` | Intel Xeon Cascade Lake, 2.80 GHz (**no `sha_ni`**) | 2 vCPU / 16 GiB RAM / 80 GB SSD | Validators `00, 03, 06, 09, 12, 15, 18, 21` |
| Region B Validators (8 processes) | `us-central1` (Iowa) | `n2-highmem-2` | Intel Xeon Cascade Lake, 2.80 GHz (**no `sha_ni`**) | 2 vCPU / 16 GiB RAM / 80 GB SSD | Validators `01, 04, 07, 10, 13, 16, 19, 22` |
| Region C Validators (8 processes) | `us-east1` (S. Carolina) | `n2-highmem-2` | Intel Xeon Cascade Lake, 2.80 GHz (**no `sha_ni`**) | 2 vCPU / 16 GiB RAM / 80 GB SSD | Validators `02, 05, 08, 11, 14, 17, 20, 23` |
| Load & Telemetry Driver | `us-east4` (N. Virginia) | `n2-standard-2` | Intel Xeon Cascade Lake, 2.80 GHz (**no `sha_ni`**) | 2 vCPU / 8 GiB RAM / 50 GB SSD | Go `1.26.0` native `linux/amd64` build host, load injector, telemetry collector |

- **Local Reference Host (Tree Pre-Gen Comparison Only):** Apple Silicon M3 Ultra (28-core ARMv8/v9 with hardware `FEAT_SHA256` / `FEAT_SHA512` / `FEAT_SHA3`).
- **Chain Parameters:** `chainID=1`, `evmNetworkID=4689` (throwaway test-only keys created solely for this isolated benchmark), `blockInterval=3s`, `72` blocks/epoch (boundaries at `73`, `145`, `217`, ...), `WakeBlockGasLimit=25,000,000` (Mainnet active limit), `qConStageAHeight=5`, `qConDualHeight=145`, `qConPureHeight=169` *(mid-epoch prototype trigger)*, `SubtreeCert` validity covering epochs `3..10` (`h=145..720`).

### 3.2 Measured Cross-Region Internal VPC WAN RTT Matrix

| Source Region -> Destination Region | Path Type | Min RTT | **Avg RTT** | Max RTT | Jitter (`mdev`) | Packet Loss |
|---|---|---:|---:|---:|---:|---:|
| `us-east4` -> `us-east1` | Load driver -> validator | 11.04 ms | **11.17 ms** | 11.61 ms | 0.22 ms | 0% |
| `us-east4` -> `us-central1` | Load driver -> validator | 27.34 ms | **27.54 ms** | 28.20 ms | 0.33 ms | 0% |
| `us-west1` -> `us-central1` | **Inter-validator** | 31.28 ms | **31.43 ms** | 32.00 ms | 0.28 ms | 0% |
| `us-central1` -> `us-east1` | **Inter-validator** | 39.93 ms | **40.11 ms** | 40.69 ms | 0.29 ms | 0% |
| `us-east4` -> `us-west1` | Load driver -> validator | 59.34 ms | **59.53 ms** | 60.27 ms | 0.37 ms | 0% |
| `us-west1` -> `us-east1` | **Inter-validator** | 67.82 ms | **67.96 ms** | 68.44 ms | 0.24 ms | 0% |

> **Quorum RTT Note:** Inter-validator RTTs span **31.4–68.0 ms** (`11.2 ms` is from the `us-east4` load driver to `us-east1`, not between validators). Because each region hosts 8 validators and quorum is `17/24`, validators in `us-central1` can reach `17/24` votes using local + `us-west1` (`31.4 ms`) + `us-east1` (`40.1 ms`) peers without traversing the `68.0 ms` coast-to-coast link, whereas validators in `us-west1` and `us-east1` (`8 + 8 = 16` across local + `us-central1`) still require at least one vote from the opposite coast (`68.0 ms`).

---

## 4. Microarchitecture Finding: The Cloud Xeon `SHA-NI` Divide

A major operational takeaway from running pure-hash cryptography on commodity cloud VMs is the performance difference between CPUs with and without hardware SHA-2 instructions.

### 4.1 Measured Performance Asymmetry

| Operation | Cloud Intel Xeon Cascade Lake (no `sha_ni`, Go AVX2 SHA-256) | Apple Silicon Reference (hardware `FEAT_SHA256`) | Key Implication |
|---|---|---|---|
| **`SLH-DSA-SHA2-192s` Sign (single-core)** | **`1,739 ms` (1.74 s)** | ~350 ms *(measured on Apple M1 Pro with same `circl` version; not separately timed on M3 Ultra)* | Signing took about 5x longer on this Cascade Lake host than on an Apple M1 Pro. This compares two platforms and is not attributable to SHA-NI alone. At `1.74 s`/sign, it is unsuited for per-block or per-TCP-connection signing |
| **`SLH-DSA-SHA2-192s` Verify (single-core)** | **`1.48 ms`** | `< 0.5 ms` *(indicative; see `#5137` for controlled cross-CPU verification benchmarks)* | **Sign-to-verify ratio of `1,175 : 1`** on non-`SHA-NI` Xeon |
| **24-Validator `SLH-DSA` + `XMSS-SHA2_16_192` Tree Pre-Gen** | ~24 min estimated on 2-vCPU Xeon | **`24.4 s`** across 28 cores (Apple M3 Ultra) | Fresh `h=16` (`65,536`-leaf) tree generation is strongly SHA-2 bound |

### 4.2 Why This Happens & How It Validates IoTeX's Layered Cryptography

1. **Legacy Server CPU Gap & Actual Slowdown:** AMD EPYC (Zen 1+, 2017) and ARMv8 Crypto servers/mobile SoCs (Apple Silicon, AWS Graviton) include hardware SHA-256 instructions across the board, whereas older Intel server Xeons (Skylake-SP, Cascade Lake, Cooper Lake — still common on default cloud allocations) lack `SHA-NI` (introduced on server Xeon with 3rd-gen Ice Lake-SP, 2021+). Without `SHA-NI`, Go's `crypto/sha256` on x86-64 Cascade Lake uses **AVX2 assembly** (not scalar loops): controlled benchmarks in `#5137` measured verification **2.1–2.8x slower** on Zen 2 with `SHA-NI` disabled. Note also that `SLH-DSA-SHA2-192s` invokes **SHA-512** as well as SHA-256, and x86 `SHA-NI` accelerates only SHA-256 (not SHA-512).
2. **Why `SLH-DSA-192s` Signing Is Heavy While Verification Is Fast:** FIPS 205's `-s` (small, `16,224 B`) parameter set uses a tall hypertree (`h=63, d=7`) plus 17 FORS trees of height 14 — requiring millions of hash compressions to sign, but only a few thousand hashes along the authentication path to verify (`1.48 ms` even without `SHA-NI`).
3. **Architectural Validation Across Layers:**
   - **Consensus hot path (Draft [IIP-66](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md)):** Stateless `SLH-DSA-192s` cannot sign per-block consensus votes at 2.5-second cadence on commodity cloud CPUs. Separating infrequent cold/sub-root `SLH-DSA-192s` certificates from pre-computed volatile **`XMSS-SHA2_16_192`** hot trees preserves pure-hash security (zero lattice/algebraic assumptions) with millisecond-class signing and verification.
   - **User accounts (Draft [IIP-64](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-64.md)):** Defaulting everyday accounts to `ML-DSA-65` (fast NTT polynomial arithmetic via `AVX2` on x86-64) while supporting `SLH-DSA-192s` as a first-class hash-based option exploits the sign/verify asymmetry: end-user devices overwhelmingly carry hardware SHA-2 acceleration for low-frequency signing, while L1 validators only execute `Verify` (`1.48 ms`).
   - **P2P transport (Draft [IIP-66 §8](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md)):** Per-connection `SLH-DSA-192s` handshakes are unsuited for interactive TCP mesh bring-up on commodity cloud hosts (see P0-1 in §8). `iotex-core#5104` (merged on `master`, not yet in a tagged release; latest release is `v2.5.3`) adopts `go-libp2p v0.52` hybrid `X25519MLKEM768` + opt-in `DisableNoise` (`go-p2p v0.3.9`). Note that `X25519MLKEM768` protects **transport confidentiality only** while **peer identity authentication remains classical** until upstream `libp2p` PQ peer-identity standards land.

---

## 5. Consensus Transition (`Stage 0/A -> Stage B -> Stage C Pure-Hash`)

### 5.1 Transition Sequence Observed

1. **Stage A (`h=5`):** Confirmed `0x0a` KZG precompile sunset on live RPC (`Status != Success`) and post-sunset EIP-4844 blob transaction rejection. All **24/24 `BindCandidateGuard`** actions committed successfully.
2. **Epoch 2 Subtree Publication (`h=73+`):** All **24/24 `GuardedCandidateOp(OpPublishSubtreeCert)`** actions committed successfully (`StartEpoch=3, EndEpoch=10`, covering `h=145..720`).
3. **Stage B Dual (`ECDSA ∧ XMSS`, `h=145..168`) -> Stage C Pure-Hash (`h=169..617`):**
   - Stage B activated on the epoch 3 boundary (`h=145`); all 24 Stage B blocks minted at an exact **3.00s** mean / P50 / P95 / P99 / max interval.
   - Stage C activated at `h=169` — **mid-epoch** (72-block epoch boundaries are `73`, `145`, `217`, ...) and **without the full Draft IIP-66 readiness gates** — exercising prototype stage-switching mechanics rather than spec-compliant Mainnet activation. Across all 449 Stage C blocks, **0 classical signatures** appeared on-chain.
   - Mid-run restart recovery at `h=217` resumed cleanly across all 24 validators with **0 XMSS leaf reuses among on-chain header/footer signatures** (see leaf-scope caveat below).

### 5.2 Wire & Block Endorsement Size Breakdown Across Stages

| Stage | Height Range | Blocks | Avg Block Proto (B) | Header PQ Sig (B) | PQ Endorsements / Blk | Single PQ Endorsement (B) | Total PQ Endorsements (B) | Footer Proto (B) | Classical Leaks | Unique On-Chain XMSS Leaves | On-Chain Leaf Reuses |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **Stage 0/A** (Classical ECDSA + 24 Guard/Cert txs) | `1..144` | 144 | 14,273.5 *(~2,650 B empty)* | 0 | 0 | 0 | 0 | 2,581 | 0 | 0 | 0 |
| **Stage B** (Dual `ECDSA ∧ XMSS`) | `145..168` | 24 | **34,093.0** | 1,688 | 17.00 | 1,708 | 29,036 | 31,668 | 0 | 432 | 0 |
| **Stage C** (Phase 1 Empty Baseline) | `307..377` | 71 | **31,445.3** | 1,688 | 17.00 | 1,708 | 29,036 | 29,101 | **0** | 1,278 | **0** |
| **Stage C** (Full Run incl. Phases 1–4, 14,439 txs) | `169..617` | 449 | **41,275.5** | 1,688 | 17.03 *(17–19)* | 1,708 | 29,089 | 29,154 | **0** | **8,096** *(8,528 total w/ Stage B)* | **0** |

> **On-Chain Leaf Audit Scope:** The **8,528** checked leaves (`432` Stage B + `8,096` Stage C) cover **on-chain header signatures plus committed footer endorsements only**. Under Draft IIP-66 §4.2, each round-0 height also consumes leaves for the proposer's round proposal (signed only by that round's proposer, not all 24 validators, alongside its header mint) and all three consensus vote phases across the 24 validators (`73–74` leaves/height -> a **round-0-only lower bound of `34,529–35,002` leaves** across the 473 Stage B/C blocks, depending on whether the round-0 proposal reuses or separates from the header signature, plus additional leaves consumed during `round > 0` view changes in Phases 2/4 and around the `h=217` restart where reuse risk is highest). Full per-validator signing journals were **not** audited in this run, so "0 reuses" applies strictly to on-chain signatures.
>
> Switching from Stage B (`ECDSA ∧ XMSS`) to Stage C (`Pure-Hash XMSS`) reduces footer size by **2,567 B/block** (`31,668 B -> 29,101 B`) by dropping classical ECDSA endorsements. Relative to classical empty blocks (`~2.59 KiB` / `~2,650 B`), a Stage C empty block is **30.71 KiB** (**11.9x**), dominated by the `17 x 1,708 B = 29,036 B` quorum of `XMSS-SHA2_16_192` endorsements plus the `1,688 B` proposer signature.

---

## 6. Stress-Test Results Across Phases 1–4

### 6.1 Phase 1 — Consensus-Only Baseline (71 Stage C Empty Blocks, `h=307..377`)

| Metric | Value | Notes |
|---|---|---|
| **Block Span** | `307..377` (71 blocks, 70 intervals, 213s wall) | 100% Stage C Pure-Hash, 0 classical leaks, 1,278 unique on-chain XMSS leaves |
| **Block Interval** | **3.04s mean**, **3.0s P50 / P95**, **6.0s P99 / max**, 3.0s min | 69 of 70 intervals were 3.0 s and one was 6.0 s (nearest-rank P99 over 70 intervals is `6.0s`). Block timestamps are round start times, so that height was committed in round 1 (`1` view change; `69/70 = 98.6%` round-0 commits), although our `round > 0` log counter did not record it |
| **View Changes (`round > 0`)** | **1** *(inferred from timestamp; `0` logged)* | **98.6% (`69/70`) round-0 commits** across 31.4–68.0 ms inter-validator WAN (`1` height committed in round 1) |
| **Raw Block Size** | **31,445.3 B/blk** (`30.71 KiB/blk`) | Empty consensus baseline |
| **Small-File On-Disk Footprint (617-blk avg)** | `chain.db` **50.7 KB/blk** (`31.28 MB` total, `1.46x` raw proto; does not scale linearly — see §7); `trie.db` **+4.64 KiB/blk**; prototype `consensus.db` **+6.51 KiB/blk** *(idle)* / **31.6 KB/blk** *(full run avg; prototype-only)* | BoltDB allocates in up to 16 MiB extents; `master` overwrites per-height consensus state |
| **VM CPU (8 co-located vals / 2 vCPU)** | 84.8% – 94.7% (`load1 = 11.8–14.3`) | Baseline saturation from 8 co-located GossipSub + XMSS verify loops on 2 vCPUs |
| **Validator RAM (RSS)** | **278.3 – 280.4 MiB avg/val** (max **316.6 MiB/val**) | Prototype-specific RSS includes the prototype's ~100–130 MiB/validator in-RAM `XMSS-SHA2_16_192` tree representation (compare ~3 MiB for a full tree in `#5138`) |
| **Cross-Region NIC Bandwidth** | **115.6 – 121.1 Mbps RX / 110.7 – 129.1 Mbps TX per VM** (**~14.4–16.1 Mbps/validator**) | See P1-3 in §8 for GossipSub amplification analysis (~6x theoretical floor) |

### 6.2 Phase 2 — High-Volume Native/EVM Transfer Throughput Ramp (`100 -> 200 -> 350 -> 500 APS`)

Submitted a 50/50 mix of native IOTX transfers and lightweight EVM storage-contract writes (a minimal 1-slot uint256 setter contract with `36 B` calldata: `4 B` selector + `32 B` argument) concurrently across all 24 validator endpoints using 48 funded accounts. *(Gas per action note: unlike Ethereum's `21,000` base tx gas, `iotex-core` charges `TransferBaseIntrinsicGas = 10,000` gas for a 0-byte native `Transfer`, and `ExecutionBaseIntrinsicGas = 10,000` gas plus `36 B` calldata gas and `5,000` gas for overwriting an already non-zero **cold** storage slot per transaction (`2,100` cold `SLOAD`/slot access + `2,900` `SSTORE` reset), consistent with the observed `13,245` gas/action average across the peak 1,134-tx block.)*

> **Throughput Caveat:** **42.1 TPS** was measured over a **48 s backlog-drain window** (7 blocks / 6 inter-block intervals); at 100 APS offered load the chain confirmed **18.1 TPS** (median interval 6 s, rounds up to 4). **This is not a sustained-throughput result** — the test hosts had **0.25 vCPU per validator**.

| Ramp Step | Heights (Blks / Wall) | Interval Mean / P50 / P95 / Max | Confirmed User Txs (Max/Blk) | **Window Confirmed User TPS** | Confirm Latency P50 / P95 / P99 | Avg / Max Gas per Block | Avg Block Proto (B) | `round > 0` Mentions | VM CPU % (8 vals) | Peak Val RSS (MiB) | Per-Val NIC RX / TX (Mbps) |
|---|---|---|---:|---:|---|---:|---:|---:|---:|---:|---:|
| **APS = 100** | `380..401` (22 / 132s) | 6.29s / 6s / 12s / 15s | 2,393 (514) | **18.13 TPS** | 46.5s / 90.1s / 92.0s *(684 polled ok)* | 1.42M / 6.66M | 56,254 | 32 *(r=1..4)* | 85.7–98.0% | 427.8 | 9.1–10.7 / 8.9–12.5 |
| **APS = 200** *(backlog drain)* | `402..408` (7 / 48s; 6 intervals) | 8.00s / 6s / 12s / 15s | 2,020 (604) | **42.08 TPS** *(backlog drain)* | *contract deploy timeout under backlog* | 3.79M / 8.01M | 96,985 | 18 *(r=1..5)* | 81.6–98.4% | 522.9 | 9.7–11.9 / 9.6–13.5 |
| **APS = 350** | `411..425` (15 / 129s) | 9.21s / 6s / 24s / 24s | 1,502 (534) | **11.64 TPS** | 76.0s / 99.2s / 99.5s *(373 polled ok)* | 1.31M / 6.93M | 54,634 | 56 *(r=1..9)* | 84.0–96.7% | 674.6 | 8.8–9.4 / 8.3–10.3 |
| **APS = 500** *(backlog drain)* | `426..433` (8 / 57s; 7 intervals) | 8.14s / 6s / 15s / 15s | 2,004 (**1,134**) | **35.16 TPS** *(backlog drain)* | *contract deploy timeout under backlog* | 3.30M / **15.02M** | 88,487 | 18 *(r=1..8)* | 83.2–96.2% | 674.8 | 9.1–11.3 / 9.2–12.1 |
| **Phase 2 Total** | **52 blocks** | — | **7,919** | **21.6 avg / 42.1 drain peak** | — | — | **228.4 B/tx** marginal proto | **124** | **90–98%** | **674.8 MiB** | **~9–13 Mbps/val** |

- **Interpretation:** Already at `APS=100`, 8 co-located validators sharing 2 vCPUs hit **95–98% CPU** (`load1 = 18–22`), causing block execution + endorsement verification to exceed `acceptBlockTTL` and inducing `round > 0` view changes. Even under that severe CPU starvation, individual Stage C blocks cleanly committed up to **1,134 user transactions (`15.02M` gas, `13,245` measured avg gas/action across the 50/50 `10,000`-gas native `Transfer` + `36 B`-calldata single-slot setter `Execution` mix)** and maintained 24/24 bit-for-bit convergence at every checkpoint.

### 6.3 Phase 3 — Experimental PQ Smart Accounts, `PubKey-ID` Cache & `RV64IM` Sandbox (**Prototype Gas — Not for Mainnet Pricing**)

Executed across `h=528..600` on the prototype branch. As noted in §2, `0x670001` (`PubKey-ID` cache) and `0x67000C` (`RV64IM` sandbox) are **BunkerNet (Draft [IIP-67](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-67.md)) experimental primitives** and are not enabled on Mainnet.

#### 6.3.1 One-Time Deployment & Registration Gas (Prototype)

| Operation | Measured Prototype Gas | Notes |
|---|---:|---|
| Deploy `CipherAccountFactory` (`22,578 B` initcode + inner `PluggableCipherAccount` impl) | **10,658,569** | Fits within Mainnet's `25M` Wake block gas limit, but deploying the implementation separately roughly halves factory deployment gas (see P2-1 in §8) |
| `CipherRegistry.registerPubKey(SLH-DSA-192s, 48 B)` | **88,624** | One-time registration returning 32-byte `keyId` |
| `createAccount` (`SLH-DSA-192s`, **Inline 48 B PK**) | **228,490** | EIP-1167 minimal proxy clone storing full pubkey |
| `createAccountWithKeyId` (`SLH-DSA-192s`, **32 B `keyId`**) | **177,931** | **-50,559 gas (-22.1%) per-account marginal saving** excluding the one-time `88,624`-gas `registerPubKey` cost (an account with its own dedicated key pays `266,555` gas total, or `~38,000` gas more than inline; it saves net gas only from the **second account sharing that registered public key onward**) |

#### 6.3.2 Prototype On-Chain Verification Gas, Latency & Implied 25M-Block Capacity (**Prototype Gas, Not for Pricing**)

> **Important:** The `SLH-DSA-SHA2-192s` figure below (`4.09M` gas) comes from an early prototype gas table — roughly **2x** what `master`'s provisional `0x64000B` table charges (`~1.9M` gas). Do **not** use these prototype numbers for Mainnet gas pricing. Mainnet has used a **25M** block gas limit since Wake.

| Sub-Benchmark | Scheme | Mode | PK / Sig (B) | Calldata (B/tx) | Confirmed | **Prototype Avg Gas / Tx** | Latency P50 / P95 (ms) | **Implied Prototype Cap (25M / 2.5s)** |
|---|---|---|---:|---:|---:|---:|---:|---:|
| `DirectVerify_SLHDSA192s_InlinePK` | SLH-DSA-SHA2-192s | `0x64000B` inline (prototype) | 48 / 16,224 | 16,313 | **8 / 8** | **4,088,250** | 4,433 / 7,557 | **2.45 TPS** |
| `DirectVerify_SLHDSA192s_KeyIDCache` | SLH-DSA-SHA2-192s | `0x670001` `keyId` | 48 / 16,224 | 16,356 | **8 / 8** | **4,099,000** | 5,095 / 7,150 | **2.44 TPS** |
| `RV64IM_Sandbox_MLDSA44_Inline` | ML-DSA-44 | `0x67000C` inline | 1,312 / 2,420 | 24,260 *(incl. ELF)* | **12 / 12** | **6,075,000** | 8,756 / 16,746 | **1.65 TPS** |
| `RV64IM_Sandbox_LamportHORS_Inline` | Lamport-HORS-SHA256 | `0x67000C` inline | **10,240** / 160 | 27,140 *(incl. ELF)* | **12 / 12** | **6,795,000** | 5,395 / 13,773 | **1.47 TPS** |

> **Large-Key `PubKey-ID` Impact (Stateless Schemes Only Under Draft IIP-67):** For compact-PK / large-sig schemes like `SLH-DSA-192s` (`48 B` PK), `verifyByKeyId` only saves 16 B on the key while adding ABI overhead, while `createAccountWithKeyId` cuts per-account creation gas by **22.1%** (`-50,559` gas) excluding the one-time `88,624`-gas `registerPubKey` cost (costing `~38,000` gas more for an account with its own dedicated key, and saving net gas only when `>= 2` accounts share one registered public key). For large-PK **stateless** schemes such as **`ML-DSA-44` (`1,312 B` PK)**, replacing the inline pubkey with a 32-byte `keyId` cuts per-tx pubkey bytes by **97.6% (`-1,280 B/tx`)**. *(Note: Draft IIP-67 restricts `registerPubKey` to **stateless** schemes, so registering a stateful/one-time Lamport-HORS 10 KiB key via `keyId` is disallowed under current Draft IIP-67 and is omitted from normative projections.)*
>
> *Status on `master`:* `0x64000B` (`PQVerifier`, merged in `#5111`) is merged on `master` behind the `ToBeEnabled` gate and is **not active on Mainnet**. Draft [IIP-64 §3.4](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-64.md) requires reproducible pure-Go benchmarks before activation, while cross-architecture `amd64` / `arm64` / `SHA-NI` gas calibration is tracked in `#5118` and `#5137`.

### 6.4 Phase 4 — 2x Overload Saturation Spike (400 APS, 120s) & 60s Cooldown

| Sub-Phase | Heights (Blks / Wall) | Interval Summary | Confirmed User Txs (Max/Blk) | Chain User TPS | Confirm Latency P50 / P95 / P99 | `round > 0` Mentions | VM CPU % | Peak Val RSS (MiB) | Per-Val NIC RX / TX (Mbps) |
|---|---|---|---:|---:|---|---:|---:|---:|---:|
| **Overload Spike** (400 APS, 120s, 9,011 accepted) | `603..613` (11 / 90s; 10 intervals) | 9.00s mean / **3s** P50 / 24s P95 / 33s max | 855 (**782**) | 9.50 TPS | 60.3s / 101.8s / 123.6s | 73 *(r=1..20)* | 83.7–92.2% | 659.6 | 6.1–7.1 / 5.9–7.8 |
| **60s Cooldown** (load stopped) | `614..617` (4 / 60s; **3 intervals**) | 20.00s mean / 18s median / 39s max *(n=3 intervals)* | **818** (540) | **13.63 TPS** | *(draining queued backlog)* | 29 *(falling 23->0)* | 85.1–94.1% | **679.2** *(5.13 GiB/VM)* | 5.2–7.3 / 4.7–7.9 |

- **Liveness & Safety:** Zero chain halts, zero OOM kills (`5.13 GiB / 16 GiB` VM RSS), zero dropped blocks, and 24/24 bit-for-bit convergence verified at `h=617/618`. Note that "rounds returned to `round 0`" relies on the `round > 0` log counter only, and block cadence after `h=617` was not captured before cluster teardown (cooldown intervals through `h=617` were still `18–39s`).

---

## 7. On-Disk Storage Breakdown & Mainnet 1-Year Projections

### 7.1 Measured Small-File On-Disk Footprint at Height 618 (144 Stage 0/A + 24 Stage B + 449 Stage C, 14,490 User Txs)

| Database File | Region A Sample | Region B Sample | Region C Sample | 3-Region Mean | Avg Per Block (617 blks) | Notes |
|---|---:|---:|---:|---:|---:|---|
| **`chain.db`** | 31.77 MB | 30.18 MB | 31.90 MB | **31.28 MB** | **50.7 KB/blk** | `1.46x` ratio over 21.41 MB raw proto on this 31 MB file (includes receipts, Snappy batches, and bbolt free-page overhead — **does not scale linearly**) |
| **`consensus.db`** | 15.63 MB | 20.32 MB | 22.50 MB | **19.48 MB** | **31.6 KB/blk** | **Prototype-only:** prototype retained unpruned historical endorsement rounds; `master` overwrites per-height state |
| **`index.db`** | 8.39 MB | 8.39 MB | 8.39 MB | **8.39 MB** | 13.6 KB/blk | Action/receipt BoltDB index (14,490 txs) |
| **`trie.db`** | **3,596,225 B** | **3,596,225 B** | **3,596,225 B** | **3.60 MB** | **5.8 KB/blk** | **Bit-for-bit identical** across all 3 regions |
| `bloomfilter.index.db` | 0.67 MB | 0.79 MB | 0.81 MB | 0.76 MB | 1.2 KB/blk | EVM log bloom index |
| `candidate.index.db` + others | 0.18 MB | 0.18 MB | 0.31 MB | 0.23 MB | 0.4 KB/blk | Auxiliary indexes & actpool cache |
| **Total Data Dir** | **60.23 MB** | **63.46 MB** | **67.51 MB** | **63.73 MB** | **103.3 KB/blk** | `chain.db` (49%) + prototype `consensus.db` (31%) |

- **Marginal Transaction Size (Phase 2, 7,919 mixed native/EVM txs across 52 blocks):** **`228.4 B/tx`** raw protobuf.

### 7.2 Projected Raw `chain.db` Storage Growth — Mainnet (`2.5s`) vs. Test Cadence (`3.0s`)

Using measured `31,445.3 B/blk` empty Stage C raw protobuf and `228.4 B/tx` marginal transfer/EVM protobuf (`34,560` blocks/day at `2.5s`; `28,800` blocks/day at `3.0s`). **Headline projections use raw protobuf bytes**, which agree with Draft [IIP-66 §9](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md). The parenthesized `1.46x` bbolt figure is shown only as a **small-file reference**: bbolt allocates up to 16 MiB of spare pages per growth step and `chain.db` also stores receipts and Snappy-compressed batches, so a ratio measured on a 31 MB file does not scale linearly to multi-TB disks.

| Workload Scenario | Raw Block Size (`2.5s`) | Raw MB / 1,000 Blks | **Mainnet `2.5s` Raw GB/day** *(1.46x small-file ref)* | **Mainnet `2.5s` Raw TB/year** *(1.46x small-file ref)* | Test `3.0s` Raw TB/year |
|---|---:|---:|---:|---:|---:|
| **Stage 0/A Empty (Classical ECDSA)** | 2.6 KiB | 2.6 MB | **0.09 GB/d** *(0.13)* | **0.03 TB/yr** *(0.05)* | 0.03 TB/yr |
| **Stage C Empty (Pure-Hash XMSS)** | **30.7 KiB** | **31.4 MB** | **1.09 GB/d** *(1.59)* | **0.40 TB/yr** *(0.58)* | 0.33 TB/yr |
| **Stage C @ 20 TPS** (EVM/Native) | 41.9 KiB | 42.9 MB | **1.48 GB/d** *(2.16)* | **0.54 TB/yr** *(0.79)* | 0.47 TB/yr |
| **Stage C @ 50 TPS** (EVM/Native) | 58.6 KiB | 60.0 MB | **2.07 GB/d** *(3.03)* | **0.76 TB/yr** *(1.10)* | 0.69 TB/yr |
| **Stage C @ 100 TPS** (EVM/Native) | 86.5 KiB | 88.5 MB | **3.06 GB/d** *(4.47)* | **1.12 TB/yr** *(1.63)* | 1.05 TB/yr |

> **Storage Headline (2.5s Mainnet, Unpruned):** Moving to 100% Pure-Hash Stage C adds **`~0.36 TB/year`** of raw unpruned block/endorsement data (**`0.40 TB/yr`** empty vs `0.03 TB/yr` classical; unrounded `0.397 - 0.033 = 0.363 TB/yr`; **`0.76 TB/yr`** raw at sustained 50 TPS), matching Draft IIP-66 §9. Optional witness pruning beyond `FINALITY_RETENTION_EPOCHS = 720` (Draft [IIP-66 §6](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md)) can further reduce non-archival disk retention, but is **not** required to achieve the `0.40 TB/yr` raw (`0.58 TB/yr` at 1.46x) unpruned figure. The `~0.40 TB/year` `consensus.db` growth observed in §7.1 was **prototype-only**; `master` overwrites per-height consensus state instead of accumulating historical endorsement rounds.

---

## 8. Production Engineering Findings & Actionable Design Guidance

This multi-region prototype test surfaced five concrete engineering issues that single-host unit tests do not expose, directly informing IoTeX's production implementation roadmap:

### P0-1: Interactive Per-Connection `SLH-DSA-192s` PQ-TLS Handshakes Deadlock on Non-`SHA-NI` Cloud CPUs
- **Root Cause:** On non-`SHA-NI` Xeon Cascade Lake (`1.74s` per `SLH-DSA-192s` sign), sequential mutual authentication takes **~3.50s** uncontended and **35–42s** under concurrent DHT boot storms — colliding with four stacked libp2p/go-p2p timeouts (`defaultDialTimeoutLocal = 5s` for RFC-1918 cloud VPC links, `defaultPQPreAuthReadTimeout = 5s`, `defaultAcceptTimeout = 15s`, and DHT `RefreshQueryTimeout = 10s`).
- **Resolution & Status:** **Adopted in Draft [IIP-66 §8](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md) and merged on `master` in `iotex-core#5104` (`go-p2p v0.3.9`; not yet in a tagged release, latest release is `v2.5.3`).** Interactive P2P transport uses `go-libp2p v0.52` hybrid `X25519MLKEM768` + opt-in `DisableNoise`, which protects **transport confidentiality only** (peer identity remains classical while tracking upstream `libp2p` PQ peer-identity standards).

### P0-2: `go-p2p` `peerManager.ConnectedPeers()` Excludes Bootstrap Peers (`blocksync: no peers` Stalls)
- **Tracking:** `iotex-core#5114`, `go-p2p#52` (**merged** in `go-p2p`; `iotex-core` still requires bumping to a tagged `go-p2p` release containing `#52`).
- **Root Cause:** `go-p2p/peerManager.go` unconditionally skips peers in `pm.bootstrap` inside `ConnectedPeers()`. A freshly restarted validator connected only to bootstrap peers receives live GossipSub blocks yet stalls in `BlockSync` with `no peers` until DHT discovers a non-bootstrap peer.
- **Production Fix (`go-p2p#52`):** In `go-p2p`, fall back to returning connected bootstrap peers when the non-bootstrap peer set is empty (or make bootstrap exclusion configurable for validator networks where bootnodes serve sync traffic), then bump `go-p2p` in `iotex-core`.

### P1-1: `XMSS-SHA2_16_192` Cold-Start Tree Generation Takes `~60–85s` (`~125` CPU-s rounded) on 2-vCPU Non-`SHA-NI` Hosts (Draft IIP-66 §4.2 Security Boundary)
- **Tracking:** `iotex-core#5116`, `iotex-core#5138` (**merged** on `master`).
- **Root Cause:** Generating a fresh `65,536`-leaf (`h=16`) `XMSS-SHA2_16_192` tree from OS CSPRNG entropy consumed **`~125` CPU-seconds (rounded; `~60–85 s` wall time observed on 2 vCPUs)** on a 2-vCPU non-`SHA-NI` Xeon N2.
- **Security Invariant (Do NOT Cache Private XMSS Trees on Disk):** Under `Draft` **[IIP-66 §4.2](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md)**, XMSS private seeds and authentication-path state **MUST remain strictly in locked volatile memory (RAM-only)** and be discarded on every restart to prevent catastrophic WOTS+ leaf reuse under VM/disk snapshot rollbacks. Persisting an encrypted on-disk XMSS tree cache for restart reuse is **explicitly forbidden**.
- **Correct Engineering & Operational Mitigations:**
  1. **Recommended Validator Hardware & Parallel Tree Build:** Recommend `sha_ni` (x86-64) or `sha2` (ARM64) with `>= 4–8` vCPUs and parallel tree construction (`GenerateTreeParallel` in `#5138`). For reference, `#5138` measured fresh `h=16` `XMSS-SHA2_16_192` tree generation on an Apple M1 Pro (`FEAT_SHA256`) at **`14.3 s` on 1 thread** and **`1.75 s` on 10 threads** (dedicated 4–8 vCPU `SHA-NI` cloud-server measurements remain to be benchmarked).
  2. **Zero-Downtime Routine Rotation:** Keep background RAM pre-generation active at `leafIndex == 60,000` per Draft IIP-66 §4.2 so routine subtree rollovers incur zero pause; rely on staggered restarts and `startupAbstention` for crash recovery.

### P1-2: Prototype `consensus.db` Retained Unpruned Endorsement Rounds (`~31.6 KB/Block`)
- **Tracking:** `iotex-core#5120`.
- **Root Cause:** The prototype persisted finalized Stage B/C endorsement rounds without rolling compaction, causing `consensus.db` to reach `15.6–22.5 MB` over 617 blocks (31% of total prototype disk footprint, ~`0.40 TB/yr` if extrapolated at 2.5s). On `master`, consensus state is overwritten per height and does not grow unboundedly.
- **Required Production Guard:** Ensure upstream Stage B/C persistence retains only the compact durable `PreSignGuard` leaf/height/round watermark (`eManagerDB` reservations required by Draft IIP-66 §4.2) and does not accumulate unbounded historical endorsement rounds in `consensus.db`.

### P1-3: High Idle Cross-Region P2P Bandwidth Under Pure-Hash Stage C (`~14–16 Mbps/Validator`)
- **Tracking:** `iotex-core#5117`, `iotex-core#5133`.
- **Root Cause:** Even during Phase 1 empty blocks (`30.7 KiB/blk` every 3s), per-validator NIC traffic averaged **14.4–16.1 Mbps** across 9–20 connected peers — roughly **6x** higher than the **`~2.5 Mbps/val`** theoretical floor for `D=6` fanout of `block + 24x3 XMSS consensus votes` due to high mesh degree and GossipSub `IHAVE`/`IWANT` re-gossip.
- **Required Production Fix (Stage B/C Pre-Activation Gate):** Tune validator-mesh GossipSub parameters (`D=6, Dlo=4, Dhi=8`) and `MaxPeers`, and benchmark compact wire deduplication for repeated committee metadata.

### P2-1: `CipherAccountFactory` Constructor Gas (`10.66M`)
- **Observation:** Deploying `CipherAccountFactory` with an inline `PluggableCipherAccount` deployment in its constructor consumed **10,658,569 gas**. While this fits within Mainnet's `25M` Wake block gas limit (the old `5M` per-action limit ended at Aleutian), it exceeds common wallet/CLI default gas limits.
- **Recommended Pattern (BunkerNet / Smart Account Tooling):** Deploy the `PluggableCipherAccount` implementation contract separately and pass its address to the factory constructor, cutting factory deployment gas roughly in half.

---

## 9. Recommended Validator Hardware Checklist (Derived From This Study)

Before Stage B/C consensus activation (Draft [IIP-66](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md)), delegate operators are recommended to check actual CPU flags via `/proc/cpuinfo` rather than relying solely on cloud instance family names (for example, GCP `n2` may land on either Cascade Lake without `sha_ni` or Ice Lake with `sha_ni`):

- **Recommended CPU flags:** `sha_ni` (x86-64) **or** `sha2` (ARM64) — verify directly with `grep -E 'sha_ni|sha2' /proc/cpuinfo`.
- **Recommended cloud examples (verify flags after provisioning):** GCP `c2d`/`n2d` (AMD EPYC), GCP `c3` (4th+ gen Xeon), AWS `c6a`/`c7a` (AMD EPYC), `c6i`/`c7i` (3rd/4th+ gen Xeon), or `c7g`/`c8g` (Graviton).
- **Avoid for consensus validators when possible:** Older Intel Skylake / Cascade Lake hosts lacking `sha_ni` (e.g., GCP `n1`/`e2` or Cascade Lake `n2`, AWS `c5`/`m5`).
- **Storage:** Non-snapshotted local NVMe SSD sized for **current chain data size plus `~0.4–0.8 TB/year`** of unpruned Stage C block/endorsement growth (per §7.2, `0.40 TB/yr` empty to `0.76 TB/yr` raw at 50 TPS, plus filesystem/DB headroom), with live VM/disk snapshots disabled on the `eManagerDB` volume per Draft [IIP-66 §4.2](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-66.md).
