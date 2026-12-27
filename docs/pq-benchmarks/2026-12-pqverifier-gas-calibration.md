# PQVerifier (`0x64000B`) Gas Calibration Report: amd64 (with and without SHA-NI) and arm64

- **Report Date:** 2026-12-21 (UTC)
- **Issue:** [#5118](https://github.com/iotexproject/iotex-core/issues/5118) (calibrate the IIP-64 §3.4 gas schedule). This report is **partial** with respect to that issue: see §8.1.
- **Evaluated Baseline:** `iotex-core` `master` at `343fe7854` (the `PQVerifier` precompile from [#5111](https://github.com/iotexproject/iotex-core/pull/5111), behind `ToBeEnabled`). [#5128](https://github.com/iotexproject/iotex-core/pull/5128), which also benchmarked this precompile, was closed without merging, so the benchmarks added with this report are the calibration suite for it (§2.4).
- **Authoritative Mainnet Baseline:** **2.5-second block interval**; block gas limits of **25M** (Wake) and **50M** (Tsunami)
- **Scope:** measurement and recommendation only. No consensus code, no gas constant and no on-chain behavior is changed by this report or its PR.

---

## 1. Summary

All figures are for the single-thread, sampled-input measurements described in §2 and §8; none is a proven bound. "Time estimate" below means the precompile time of the sampled input with the highest ns/gas, scaled to a block that spends its whole gas limit on that input.

- **There is no measurement on a real CPU without SHA-NI.** The "SHA-NI off" class is the same Zen 2 core with Go's SHA-NI code path disabled. The ML-DSA recommendation below is decided by the **arm64** row (an Apple M1 Pro laptop), and the SLH-DSA prices are left unchanged for that reason. Both must be re-verified on real hardware (§8.1) before final pricing.
- **ML-DSA is under-priced relative to `ecrecover`, SLH-DSA-SHA2 is over-priced, on all three CPU classes measured.** With `ecrecover` measured at the same call boundary on the same CPU, the current ML-DSA schedule costs up to **1.09×** (amd64) and **1.33×** (arm64) as much time per gas (ML-DSA-87); every SLH-DSA-SHA2 variant stays at or below about **0.60×** in its highest sampled cell, even without SHA-NI.
- **Recommended change (ML-DSA only):** `baseGas` 2,700 → **3,900** (ML-DSA-44), 4,500 → **6,100** (ML-DSA-65), 6,000 → **10,100** (ML-DSA-87); the 6-gas per-word charge stays; SLH-DSA-SHA2 `baseGas` values stay as they are. The rule behind the numbers is in §5, and the arm64 row decides all three.
- **Time estimate at 25M / 50M gas:** under the **current** schedule 0.88 s / 1.76 s on arm64 (35.2 ns/gas, ML-DSA-87) and 0.52 s / 1.05 s on amd64 (21.0 ns/gas); under the **recommended** schedule 0.53 s / 1.05 s on arm64 and 0.33 s / 0.66 s on amd64. These are well inside the 2.5-second interval **for the sampled inputs on these CPUs**, but they say nothing about a CPU 2× slower, about the rest of block processing, or about inputs that were not sampled (§8.2).
- **SHA-NI matters only for SLH-DSA-SHA2**: switching it off made verification about **2.1–2.8× slower** (32 B valid, slowest of three samples); ML-DSA and SLH-DSA-SHAKE use Keccak and are unaffected.
- **Pure-Go build (§10):** the `Makefile`, `Dockerfile` and the docker and release workflows do not set `-tags purego`. For a build that does, ML-DSA is about 1.8× slower at 32 B on amd64 (median ratio about 1.02× on the arm64 laptop, where little of the ML-DSA code is assembly) and SLH-DSA-SHA2 about 4–6× slower on both. The recommended ML-DSA prices do not hold under it (up to about 1.3× `ecrecover` per gas on amd64, against 0.8×), nor do the current SLH-DSA-SHA2-128f and -192f prices on amd64; SLH-DSA-SHA2-128s passes narrowly on the three-round medians (0.796×), but in every single round at least one of its 40 cells is over 0.8× (0.81× / 1.02× / 0.81×). In the same session the default arm64 build also exceeds 0.8× for ML-DSA-65 and -87. The recommendation is unchanged; it is derived for the default (assembly) build. Official linux/arm64 node performance was not measured.
- **Malformed frames are cheap to reject** in the measured cases: 0.45–0.95 µs for `RequiredGas` plus `Run` on amd64 (0.24–0.53 µs on arm64), independent of payload size. A rejected call still burns the gas forwarded to it.

## 2. Hardware, Method and Scope

### 2.1 CPU classes

| Class | CPU | Cores used | SHA-256 acceleration | OS / toolchain | Host state during the runs |
|---|---|---|---|---|---|
| amd64 + SHA-NI | AMD Ryzen 5 3600 (Zen 2), 6 cores / 12 threads, up to 4.2 GHz | 1 logical CPU (a different one in each of the 2 passes), `GOMAXPROCS=1`, `nice -n 19` | `sha_ni` + `AVX2` | Linux, Go 1.26.12, `cgo` build | shared host with other services; load average 0.65–1.6 on 12 threads; the pinned CPU's SMT sibling 4–9% busy |
| amd64, SHA-NI off | same machine, same pinned CPUs | same | `GODEBUG=cpu.sha=off`: Go falls back to its `AVX2` SHA-256 path | same | same |
| arm64 | Apple M1 Pro, 8 performance + 2 efficiency cores | `-cpu 1` (`GOMAXPROCS=1`), not pinned | ARMv8 `FEAT_SHA256` | macOS, Go 1.26.0 | developer laptop with other work running; load average 2.6–5.0 on 10 cores |

Verification of one signature is single-threaded and the EVM executes the transactions of a block serially, so single-core timing is the relevant quantity.

### 2.2 Method

- **Call boundary.** Every precompile-level benchmark times `RequiredGas(frame)` followed by `Run(frame)`, which is what the EVM does for each call, for `0x64000B` and for the `ecrecover` baseline (`0x01`, 3,000 gas) alike. EVM call overhead, calldata and memory gas are not included.
- **Runs.** `-benchtime=100ms -cpu=1`. amd64: two passes of `-count=3` (6 runs per benchmark, on two different pinned CPUs, about 10 minutes apart); arm64: two passes of `-count=5` (10 runs). **Every reported number is the median of all runs of that benchmark**; pooling the passes keeps a burst of host noise in one pass from deciding a cell. The raw per-run samples are in `2026-12-pqverifier-gas-calibration-samples.csv` (§9).
- **Samples and cells.** Valid and flipped-signature frames use **three samples** per scheme and message length (different key, message and signature each). Further cells: 32 B and 64 KiB messages under the longest (255-byte) context, valid and invalid; messages of 1, 31, 33, 1000 and 65,535 bytes, valid and invalid; wrong-message and all-`0xFF`-signature frames. In total 40 cells per scheme per CPU class. A "highest ns/gas" figure is the maximum over these cells, taken after pooling.
- **Invalid-signature cases.** *Flipped sig*: a valid signature with one bit flipped (right length, wrong content). *Wrong msg*: the last message byte flipped. *Garbage sig*: all `0xFF` (the fast-fail candidate). All are well-formed frames, so `Run` answers 0 after the full RequiredGas price is charged.
- **Malformed frames** are rejected by `Run` before any cryptography. Each benchmark asserts which check rejected the frame (§7), and uses a genuinely truncated fixture where the case is a truncation.
- **ns/gas** is `ns/op ÷ gas/op` with `gas/op` the current `RequiredGas`; ratios to `ecrecover` are taken within one CPU class.
- **Where "deterministic" holds.** The precompile-level fixtures (keys, messages, contexts, signatures) are derived from fixed seeds with the deterministic FIPS 204 / 205 signers, so they are identical in every run and on every platform. The `pkg/pqcrypto` benchmarks are different: keys come from `GenerateKey` and signatures from `Sign`, both reading `crypto/rand`, so each run uses fresh keys and signatures.

### 2.3 Is the `GODEBUG` simulation of a CPU without SHA-NI valid?

Checked against the sources pinned by `go.mod` (`github.com/cloudflare/circl v1.6.5`, Go 1.26) and then measured.

- circl's SLH-DSA-SHA2 does **not** carry its own SHA-2 code: `sign/slhdsa` imports the standard library `crypto/sha256` (used for `F` and `PRF` in every parameter set, and for all functions when n = 16) and `crypto/sha512` (used for `H`, `T_l`, `H_msg` when n = 24 or 32). The standard library's `crypto/internal/fips140/sha256` dispatches on amd64 as SHA-NI, else AVX2, else generic; `GODEBUG=cpu.sha=off` clears `internal/cpu.X86.HasSHA`, which selects the AVX2 path. That is the instruction path a Xeon without SHA-NI (such as Cascade Lake, which has AVX2 and AVX-512 but no SHA extensions) takes. `crypto/sha512` has no SHA-NI path on amd64 (AVX2 only), so it is unaffected by the switch.
- ML-DSA and SLH-DSA-SHAKE both hash through circl's `internal/sha3` (Keccak, `SHAKE256`), which no SHA-2 instruction accelerates; the switch cannot change their timing.
- **Measured:** with the switch off, SLH-DSA-SHA2 verification became about **2.1–2.8× slower** (table below: 32 B valid, slowest of three samples) while ML-DSA changed by at most about 1.2%, and `pkg/pqcrypto`'s SLH-DSA-SHAKE-192s verified in 1.32 ms with the switch off and 1.35 ms with it on (no change; §4.5). The simulation takes effect and acts only where it should. (The binary prints `GODEBUG sys/cpu: unknown cpu feature "sha"` at start-up; that message comes from `golang.org/x/sys/cpu`, which has no such option, and is unrelated to the standard library's switch, which did apply.)

| Algorithm (32 B, valid, worst of 3 samples) | amd64 + SHA-NI (µs) | amd64, SHA-NI off (µs) | Slowdown | arm64 (µs) |
|---|---:|---:|---:|---:|
| ML-DSA-44 | 48.0 | 48.6 | 1.01× | 81.6 |
| ML-DSA-65 | 78.7 | 78.6 | 1.00× | 127.1 |
| ML-DSA-87 | 126.0 | 125.4 | 1.00× | 211.3 |
| SLH-DSA-SHA2-128s | 261.0 | 736.1 | 2.82× | 160.0 |
| SLH-DSA-SHA2-128f | 771.6 | 2,177.2 | 2.82× | 467.8 |
| SLH-DSA-SHA2-192s | 516.4 | 1,105.1 | 2.14× | 291.0 |
| SLH-DSA-SHA2-192f | 1,294.7 | 3,140.3 | 2.43× | 745.8 |
| SLH-DSA-SHA2-256s | 698.2 | 1,585.0 | 2.27× | 409.9 |
| SLH-DSA-SHA2-256f | 1,307.3 | 3,221.2 | 2.46× | 781.8 |

It remains a simulation of the instruction set only, not of a Xeon (§8.1).

### 2.4 Benchmark coverage

The benchmarks are in new test files and need nothing else: the `ecrecover` baseline, the valid 32 B and 64 KiB cells, and every other case below time `RequiredGas` + `Run` in the loop, the EVM's call boundary. An earlier proposal for this precompile, [#5128](https://github.com/iotexproject/iotex-core/pull/5128) (closed without merging), timed only the valid 32 B / 64 KiB cells and the `ecrecover` baseline, with `RequiredGas` called once outside the loop; its cases are covered here at the consistent boundary, and §9 says how to cross-check against it.

| Issue requirement | Where it is covered here |
|---|---|
| `pkg/pqcrypto` `Verify` directly | `BenchmarkVerifyCalib` (`pkg/pqcrypto/calib_bench_test.go`): ML-DSA-65, SLH-DSA-SHA2-192s, SLH-DSA-SHAKE-192s (the last one is reserved, not active, in the precompile) |
| Precompile `Run`, 9 active algorithms, 32 B / 1 KiB / 64 KiB, valid | `BenchmarkPQVerifierCalibValid` |
| Context strings | `...CalibCtx255` (255 B with 32 B and 64 KiB messages); the 16-byte context is in the other cases |
| Invalid signatures: worst-case rejection and fast-fail | `...CalibInvalid`, `...CalibCtx255`, `...CalibEdge` |
| Short and unaligned lengths | `...CalibEdge` (1, 31, 33, 1000, 65,535 B) |
| Malformed framing | `...CalibMalformed` |
| Overhead around the cryptography | `...CalibVerifyOnly`, `...CalibRequiredGas` (no gas metrics) |

The precompile's active table is the 3 ML-DSA parameter sets plus the 6 SLH-DSA-**SHA2** ones; the SHAKE variants named in the issue background are disallowed (`0x0020`–`0x0025`). Of the 9 active algorithms only ML-DSA-65 and SLH-DSA-SHA2-192s go through `pkg/pqcrypto`; the other **7** call circl directly from the precompile and are covered by `...CalibVerifyOnly` and the precompile-level benchmarks.

---

## 3. `ecrecover` Baseline

| CPU class | ecrecover, RequiredGas + Run (µs) | ns/gas (÷3,000) | 25M gas of ecrecover (s) | 50M gas of ecrecover (s) |
|---|---:|---:|---:|---:|
| amd64 + SHA-NI | 57.7 | 19.24 | 0.48 | 0.96 |
| amd64, SHA-NI off | 57.3 | 19.09 | 0.48 | 0.95 |
| arm64 | 79.1 | 26.37 | 0.66 | 1.32 |

At 25M gas the whole block is 8,333 `ecrecover` calls: about half a second on either amd64 class and two thirds of a second on the arm64 laptop.

## 4. Measured Latency

Median of all runs, single core. Gas is the **current** schedule (`baseGas + 6 × ⌈msgLen/32⌉`). *Valid* and *flipped sig* are the slowest of the three samples; *sample spread* is (slowest − fastest) / fastest of the three valid samples. *Valid ns/gas* is to be compared with the `ecrecover` ns/gas of §3 for the same CPU class.

### 4.1 amd64 + SHA-NI (AMD Ryzen 5 3600)

| Algorithm | Msg | Valid, worst of 3 samples (µs) | Sample spread | Flipped sig, worst of 3 (µs) | Wrong msg (µs) | Garbage sig (µs) | Malformed: length / pk size / sig size (ns) | Gas (current) | Valid ns/gas |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | 32B | 48.0 | 0.6% | 48.5 | 48.2 | 28.6 | 757 / 884 / 883 | 2,706 | 17.74 |
| ML-DSA-44 | 1KiB | 50.9 | 0.6% | 50.9 | 50.4 | 28.2 | 744 / 857 / 877 | 2,892 | 17.62 |
| ML-DSA-44 | 64KiB | 210.7 | 0.7% | 209.4 | 208.2 | 28.4 | 767 / 897 / 901 | 14,988 | 14.05 |
| ML-DSA-65 | 32B | 78.7 | 2.0% | 77.9 | 77.1 | 51.2 | 756 / 864 / 886 | 4,506 | 17.46 |
| ML-DSA-65 | 1KiB | 81.0 | 0.5% | 81.2 | 80.9 | 51.5 | 763 / 895 / 894 | 4,692 | 17.27 |
| ML-DSA-65 | 64KiB | 244.1 | 0.8% | 240.0 | 240.0 | 51.1 | 769 / 891 / 896 | 16,788 | 14.54 |
| ML-DSA-87 | 32B | 126.0 | 0.6% | 124.1 | 125.0 | 85.7 | 787 / 894 / 908 | 6,006 | 20.98 |
| ML-DSA-87 | 1KiB | 128.5 | 0.8% | 128.8 | 125.1 | 84.2 | 762 / 862 / 882 | 6,192 | 20.76 |
| ML-DSA-87 | 64KiB | 289.0 | 0.3% | 290.3 | 287.8 | 85.5 | 755 / 903 / 883 | 18,288 | 15.80 |
| SLH-DSA-SHA2-128s | 32B | 261.0 | 4.2% | 266.1 | 250.6 | 252.1 | 763 / 839 / 919 | 111,006 | 2.35 |
| SLH-DSA-SHA2-128s | 1KiB | 276.8 | 7.9% | 277.3 | 258.9 | 258.9 | 743 / 812 / 892 | 111,192 | 2.49 |
| SLH-DSA-SHA2-128s | 64KiB | 324.5 | 6.4% | 326.6 | 310.3 | 326.8 | 741 / 799 / 898 | 123,288 | 2.63 |
| SLH-DSA-SHA2-128f | 32B | 771.6 | 4.4% | 763.5 | 730.7 | 736.4 | 759 / 814 / 922 | 195,006 | 3.96 |
| SLH-DSA-SHA2-128f | 1KiB | 778.3 | 5.8% | 771.4 | 742.4 | 765.0 | 766 / 824 / 904 | 195,192 | 3.99 |
| SLH-DSA-SHA2-128f | 64KiB | 817.3 | 1.7% | 806.7 | 835.7 | 803.7 | 755 / 789 / 924 | 207,288 | 3.94 |
| SLH-DSA-SHA2-192s | 32B | 516.4 | 1.1% | 536.1 | 490.2 | 490.1 | 745 / 820 / 879 | 255,006 | 2.03 |
| SLH-DSA-SHA2-192s | 1KiB | 517.3 | 3.5% | 530.8 | 500.3 | 489.3 | 760 / 825 / 872 | 255,192 | 2.03 |
| SLH-DSA-SHA2-192s | 64KiB | 619.2 | 0.4% | 625.5 | 587.3 | 596.6 | 740 / 807 / 914 | 267,288 | 2.32 |
| SLH-DSA-SHA2-192f | 32B | 1,294.7 | 1.5% | 1,302.7 | 1,297.6 | 1,288.0 | 758 / 824 / 878 | 360,006 | 3.60 |
| SLH-DSA-SHA2-192f | 1KiB | 1,296.4 | 2.0% | 1,307.2 | 1,302.2 | 1,292.5 | 768 / 786 / 922 | 360,192 | 3.60 |
| SLH-DSA-SHA2-192f | 64KiB | 1,420.5 | 3.9% | 1,406.9 | 1,421.2 | 1,430.4 | 763 / 793 / 905 | 372,288 | 3.82 |
| SLH-DSA-SHA2-256s | 32B | 698.2 | 2.5% | 692.5 | 697.4 | 672.5 | 765 / 833 / 894 | 420,006 | 1.66 |
| SLH-DSA-SHA2-256s | 1KiB | 692.0 | 1.0% | 702.6 | 697.2 | 704.5 | 777 / 801 / 927 | 420,192 | 1.65 |
| SLH-DSA-SHA2-256s | 64KiB | 814.6 | 2.4% | 817.8 | 786.6 | 799.8 | 744 / 803 / 906 | 432,288 | 1.88 |
| SLH-DSA-SHA2-256f | 32B | 1,307.3 | 2.3% | 1,313.8 | 1,248.1 | 1,295.8 | 758 / 818 / 912 | 540,006 | 2.42 |
| SLH-DSA-SHA2-256f | 1KiB | 1,336.7 | 6.6% | 1,324.6 | 1,270.2 | 1,256.1 | 760 / 836 / 912 | 540,192 | 2.47 |
| SLH-DSA-SHA2-256f | 64KiB | 1,412.5 | 2.0% | 1,412.0 | 1,437.2 | 1,414.8 | 739 / 811 / 919 | 552,288 | 2.56 |

### 4.2 amd64, SHA-NI off (`GODEBUG=cpu.sha=off`, same CPU)

| Algorithm | Msg | Valid, worst of 3 samples (µs) | Sample spread | Flipped sig, worst of 3 (µs) | Wrong msg (µs) | Garbage sig (µs) | Malformed: length / pk size / sig size (ns) | Gas (current) | Valid ns/gas |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | 32B | 48.6 | 1.7% | 47.4 | 47.5 | 28.7 | 758 / 874 / 905 | 2,706 | 17.95 |
| ML-DSA-44 | 1KiB | 50.5 | 0.4% | 51.0 | 50.3 | 28.7 | 749 / 885 / 881 | 2,892 | 17.47 |
| ML-DSA-44 | 64KiB | 210.1 | 0.2% | 209.8 | 210.3 | 28.6 | 767 / 857 / 896 | 14,988 | 14.02 |
| ML-DSA-65 | 32B | 78.6 | 1.9% | 78.9 | 77.7 | 50.6 | 739 / 873 / 898 | 4,506 | 17.44 |
| ML-DSA-65 | 1KiB | 81.5 | 0.7% | 80.7 | 80.6 | 50.7 | 756 / 881 / 894 | 4,692 | 17.38 |
| ML-DSA-65 | 64KiB | 241.6 | 1.0% | 242.5 | 241.7 | 50.6 | 767 / 855 / 888 | 16,788 | 14.39 |
| ML-DSA-87 | 32B | 125.4 | 0.3% | 125.1 | 125.3 | 84.4 | 754 / 882 / 899 | 6,006 | 20.88 |
| ML-DSA-87 | 1KiB | 128.5 | 0.4% | 128.1 | 126.5 | 84.4 | 758 / 884 / 920 | 6,192 | 20.75 |
| ML-DSA-87 | 64KiB | 290.7 | 1.0% | 290.2 | 289.3 | 86.3 | 762 / 881 / 877 | 18,288 | 15.89 |
| SLH-DSA-SHA2-128s | 32B | 736.1 | 5.3% | 746.7 | 696.1 | 704.0 | 751 / 830 / 893 | 111,006 | 6.63 |
| SLH-DSA-SHA2-128s | 1KiB | 773.1 | 9.2% | 749.6 | 725.7 | 724.5 | 736 / 827 / 877 | 111,192 | 6.95 |
| SLH-DSA-SHA2-128s | 64KiB | 929.9 | 7.6% | 914.6 | 874.8 | 920.6 | 757 / 842 / 898 | 123,288 | 7.54 |
| SLH-DSA-SHA2-128f | 32B | 2,177.2 | 3.7% | 2,151.4 | 2,046.0 | 2,063.4 | 761 / 832 / 910 | 195,006 | 11.16 |
| SLH-DSA-SHA2-128f | 1KiB | 2,190.2 | 4.6% | 2,164.5 | 2,085.4 | 2,146.6 | 768 / 808 / 911 | 195,192 | 11.22 |
| SLH-DSA-SHA2-128f | 64KiB | 2,393.7 | 3.8% | 2,273.0 | 2,363.9 | 2,279.5 | 738 / 796 / 925 | 207,288 | 11.55 |
| SLH-DSA-SHA2-192s | 32B | 1,105.1 | 1.5% | 1,168.1 | 1,066.0 | 1,074.9 | 754 / 792 / 923 | 255,006 | 4.33 |
| SLH-DSA-SHA2-192s | 1KiB | 1,105.6 | 4.0% | 1,129.5 | 1,091.7 | 1,062.9 | 738 / 831 / 896 | 255,192 | 4.33 |
| SLH-DSA-SHA2-192s | 64KiB | 1,208.8 | 2.3% | 1,212.7 | 1,185.8 | 1,184.9 | 738 / 827 / 921 | 267,288 | 4.52 |
| SLH-DSA-SHA2-192f | 32B | 3,140.3 | 2.5% | 3,133.3 | 3,100.8 | 3,086.5 | 755 / 814 / 915 | 360,006 | 8.72 |
| SLH-DSA-SHA2-192f | 1KiB | 3,118.7 | 2.0% | 3,126.3 | 3,116.3 | 3,071.8 | 777 / 816 / 911 | 360,192 | 8.66 |
| SLH-DSA-SHA2-192f | 64KiB | 3,201.4 | 3.1% | 3,196.8 | 3,238.8 | 3,249.4 | 763 / 842 / 887 | 372,288 | 8.60 |
| SLH-DSA-SHA2-256s | 32B | 1,585.0 | 2.2% | 1,558.9 | 1,602.7 | 1,516.0 | 762 / 807 / 920 | 420,006 | 3.77 |
| SLH-DSA-SHA2-256s | 1KiB | 1,566.1 | 1.6% | 1,601.7 | 1,575.8 | 1,611.3 | 744 / 837 / 905 | 420,192 | 3.73 |
| SLH-DSA-SHA2-256s | 64KiB | 1,713.6 | 2.4% | 1,742.4 | 1,652.4 | 1,694.9 | 767 / 787 / 891 | 432,288 | 3.96 |
| SLH-DSA-SHA2-256f | 32B | 3,221.2 | 3.5% | 3,236.9 | 3,039.2 | 3,160.1 | 763 / 814 / 900 | 540,006 | 5.97 |
| SLH-DSA-SHA2-256f | 1KiB | 3,273.4 | 7.1% | 3,192.7 | 3,069.5 | 3,040.0 | 764 / 825 / 917 | 540,192 | 6.06 |
| SLH-DSA-SHA2-256f | 64KiB | 3,270.7 | 2.3% | 3,290.4 | 3,304.9 | 3,308.4 | 771 / 815 / 906 | 552,288 | 5.92 |

### 4.3 arm64 (Apple M1 Pro)

| Algorithm | Msg | Valid, worst of 3 samples (µs) | Sample spread | Flipped sig, worst of 3 (µs) | Wrong msg (µs) | Garbage sig (µs) | Malformed: length / pk size / sig size (ns) | Gas (current) | Valid ns/gas |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | 32B | 81.6 | 4.5% | 77.1 | 77.1 | 45.1 | 420 / 504 / 504 | 2,706 | 30.15 |
| ML-DSA-44 | 1KiB | 81.2 | 0.6% | 80.1 | 79.8 | 44.9 | 424 / 504 / 509 | 2,892 | 28.09 |
| ML-DSA-44 | 64KiB | 243.1 | 0.5% | 241.5 | 240.4 | 44.8 | 427 / 504 / 501 | 14,988 | 16.22 |
| ML-DSA-65 | 32B | 127.1 | 0.5% | 125.2 | 124.9 | 81.4 | 419 / 502 / 505 | 4,506 | 28.20 |
| ML-DSA-65 | 1KiB | 130.0 | 0.4% | 127.7 | 127.7 | 81.5 | 417 / 500 / 503 | 4,692 | 27.70 |
| ML-DSA-65 | 64KiB | 296.0 | 1.6% | 289.2 | 289.6 | 81.7 | 422 / 504 / 509 | 16,788 | 17.63 |
| ML-DSA-87 | 32B | 211.3 | 0.3% | 208.5 | 207.7 | 147.4 | 417 / 505 / 503 | 6,006 | 35.19 |
| ML-DSA-87 | 1KiB | 216.5 | 1.6% | 213.6 | 210.4 | 146.9 | 407 / 512 / 507 | 6,192 | 34.96 |
| ML-DSA-87 | 64KiB | 375.9 | 0.5% | 371.9 | 371.9 | 147.1 | 433 / 505 / 515 | 18,288 | 20.55 |
| SLH-DSA-SHA2-128s | 32B | 160.0 | 6.2% | 160.5 | 150.0 | 152.6 | 418 / 457 / 505 | 111,006 | 1.44 |
| SLH-DSA-SHA2-128s | 1KiB | 168.4 | 8.5% | 163.2 | 156.1 | 155.9 | 422 / 454 / 503 | 111,192 | 1.51 |
| SLH-DSA-SHA2-128s | 64KiB | 206.4 | 7.3% | 202.0 | 192.5 | 201.7 | 425 / 444 / 504 | 123,288 | 1.67 |
| SLH-DSA-SHA2-128f | 32B | 467.8 | 4.4% | 463.0 | 441.8 | 443.5 | 418 / 441 / 511 | 195,006 | 2.40 |
| SLH-DSA-SHA2-128f | 1KiB | 472.4 | 5.4% | 466.4 | 448.5 | 461.8 | 425 / 454 / 510 | 195,192 | 2.42 |
| SLH-DSA-SHA2-128f | 64KiB | 501.1 | 1.8% | 493.9 | 510.6 | 486.9 | 426 / 458 / 515 | 207,288 | 2.42 |
| SLH-DSA-SHA2-192s | 32B | 291.0 | 2.8% | 300.3 | 283.9 | 282.0 | 425 / 457 / 499 | 255,006 | 1.14 |
| SLH-DSA-SHA2-192s | 1KiB | 291.1 | 3.1% | 294.2 | 285.5 | 281.3 | 425 / 455 / 510 | 255,192 | 1.14 |
| SLH-DSA-SHA2-192s | 64KiB | 348.2 | 2.5% | 339.9 | 333.7 | 337.0 | 421 / 454 / 510 | 267,288 | 1.30 |
| SLH-DSA-SHA2-192f | 32B | 745.8 | 1.4% | 747.1 | 733.5 | 724.7 | 424 / 449 / 516 | 360,006 | 2.07 |
| SLH-DSA-SHA2-192f | 1KiB | 746.4 | 1.6% | 752.5 | 735.6 | 741.9 | 425 / 454 / 507 | 360,192 | 2.07 |
| SLH-DSA-SHA2-192f | 64KiB | 799.6 | 1.5% | 804.6 | 797.5 | 800.9 | 426 / 453 / 514 | 372,288 | 2.15 |
| SLH-DSA-SHA2-256s | 32B | 409.9 | 0.4% | 401.3 | 403.8 | 392.5 | 428 / 449 / 509 | 420,006 | 0.98 |
| SLH-DSA-SHA2-256s | 1KiB | 407.3 | 2.2% | 410.9 | 404.6 | 410.8 | 425 / 446 / 511 | 420,192 | 0.97 |
| SLH-DSA-SHA2-256s | 64KiB | 478.8 | 3.0% | 470.2 | 448.4 | 457.7 | 422 / 461 / 511 | 432,288 | 1.11 |
| SLH-DSA-SHA2-256f | 32B | 781.8 | 2.6% | 777.2 | 729.8 | 755.0 | 433 / 453 / 514 | 540,006 | 1.45 |
| SLH-DSA-SHA2-256f | 1KiB | 790.5 | 7.1% | 771.4 | 739.3 | 733.9 | 427 / 450 / 504 | 540,192 | 1.46 |
| SLH-DSA-SHA2-256f | 64KiB | 833.7 | 3.7% | 818.0 | 820.7 | 821.3 | 430 / 454 / 513 | 552,288 | 1.51 |

### 4.4 Boundary cases

The highest ns/gas among the cells of each group (a 255-byte context with 32 B and 64 KiB messages, valid and invalid; message lengths 1, 31, 33, 1000 and 65,535 B, valid and flipped signature), next to the highest of the main matrix above. All use the current gas schedule.

| Algorithm | Platform | Matrix: highest ns/gas (32 B / 1 KiB / 64 KiB cells) | Ctx255: highest ns/gas | Edge lengths: highest ns/gas (length, kind) |
|---|---|---:|---:|---|
| ML-DSA-44 | amd64 + SHA-NI | 17.94 | 18.00 | 17.70 (1 B, 1B) |
| ML-DSA-44 | amd64, SHA-NI off | 17.95 | 18.25 | 17.92 (31 B, 31B) |
| ML-DSA-44 | arm64 | 30.15 | 28.81 | 28.53 (31 B, 31B) |
| ML-DSA-65 | amd64 + SHA-NI | 17.46 | 17.46 | 17.64 (33 B, 33B) |
| ML-DSA-65 | amd64, SHA-NI off | 17.51 | 17.37 | 17.38 (33 B, 33B) |
| ML-DSA-65 | arm64 | 28.20 | 27.85 | 27.73 (1 B, 1B) |
| ML-DSA-87 | amd64 + SHA-NI | 20.98 | 20.88 | 20.86 (1 B, 1B) |
| ML-DSA-87 | amd64, SHA-NI off | 20.88 | 20.84 | 20.89 (33 B, 33B) |
| ML-DSA-87 | arm64 | 35.19 | 35.03 | 34.91 (31 B, 31B) |
| SLH-DSA-SHA2-128s | amd64 + SHA-NI | 2.65 | 2.54 | 2.60 (65535 B, 65535B) |
| SLH-DSA-SHA2-128s | amd64, SHA-NI off | 7.54 | 7.25 | 7.50 (65535 B, 65535B) |
| SLH-DSA-SHA2-128s | arm64 | 1.67 | 1.59 | 1.61 (65535 B, 65535B) |
| SLH-DSA-SHA2-128f | amd64 + SHA-NI | 4.03 | 3.99 | 3.99 (31 B, 31B) |
| SLH-DSA-SHA2-128f | amd64, SHA-NI off | 11.55 | 11.12 | 11.17 (1 B, 1B) |
| SLH-DSA-SHA2-128f | arm64 | 2.46 | 2.45 | 2.39 (1 B, 1B) |
| SLH-DSA-SHA2-192s | amd64 + SHA-NI | 2.34 | 2.28 | 2.28 (65535 B, 65535B) |
| SLH-DSA-SHA2-192s | amd64, SHA-NI off | 4.58 | 5.34 | 4.63 (65535 B, 65535B) |
| SLH-DSA-SHA2-192s | arm64 | 1.30 | 1.29 | 1.28 (65535 B, 65535B) |
| SLH-DSA-SHA2-192f | amd64 + SHA-NI | 3.84 | 4.04 | 3.85 (65535 B, 65535B) |
| SLH-DSA-SHA2-192f | amd64, SHA-NI off | 8.73 | 8.90 | 8.94 (1 B, 1B) |
| SLH-DSA-SHA2-192f | arm64 | 2.16 | 2.20 | 2.13 (65535 B, 65535B) |
| SLH-DSA-SHA2-256s | amd64 + SHA-NI | 1.89 | 1.84 | 1.91 (65535 B, 65535B) |
| SLH-DSA-SHA2-256s | amd64, SHA-NI off | 4.03 | 3.89 | 4.04 (65535 B, 65535B) |
| SLH-DSA-SHA2-256s | arm64 | 1.11 | 1.06 | 1.09 (65535 B, 65535B) |
| SLH-DSA-SHA2-256f | amd64 + SHA-NI | 2.60 | 2.59 | 2.54 (1000 B, 1000B) |
| SLH-DSA-SHA2-256f | amd64, SHA-NI off | 6.06 | 6.11 | 6.07 (1 B, 1B) |
| SLH-DSA-SHA2-256f | arm64 | 1.51 | 1.49 | 1.45 (65535 B, 65535B) |

### 4.5 `pkg/pqcrypto` `Verify` directly (µs)

The three schemes this package implements, with keys and signatures generated fresh per run (§2.2); the same inputs under the precompile are in §4.1–4.3. SLH-DSA-SHAKE-192s is not active in the precompile.

| Scheme | CPU class | Valid 32 B | Valid 1 KiB | Valid 64 KiB | Flipped sig 64 KiB | Wrong msg 64 KiB | Garbage sig 64 KiB | Valid 64 KiB, ctx 255 B | Wrong msg 64 KiB, ctx 255 B |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| ML-DSA-65 | amd64 + SHA-NI | 71.9 | 74.3 | 236.3 | 234.4 | 234.8 | 46.2 | 235.3 | 234.2 |
| ML-DSA-65 | amd64, SHA-NI off | 71.6 | 74.5 | 234.6 | 233.4 | 232.4 | 46.3 | 236.7 | 236.9 |
| ML-DSA-65 | arm64 | 123.3 | 125.4 | 286.2 | 287.4 | 288.3 | 79.8 | 287.9 | 287.6 |
| SLH-DSA-SHA2-192s | amd64 + SHA-NI | 486.0 | 501.8 | 586.3 | 606.7 | 591.5 | 595.5 | 584.0 | 588.7 |
| SLH-DSA-SHA2-192s | amd64, SHA-NI off | 1,093.2 | 1,061.7 | 1,151.1 | 1,156.7 | 1,219.5 | 1,205.3 | 1,199.6 | 1,158.1 |
| SLH-DSA-SHA2-192s | arm64 | 285.3 | 284.3 | 342.9 | 340.9 | 338.4 | 339.9 | 334.5 | 331.2 |
| SLH-DSA-SHAKE-192s | amd64 + SHA-NI | 1,353.4 | 1,306.6 | 1,478.1 | 1,509.9 | 1,544.9 | 1,529.6 | 1,490.7 | 1,484.2 |
| SLH-DSA-SHAKE-192s | amd64, SHA-NI off | 1,324.7 | 1,320.6 | 1,458.9 | 1,461.2 | 1,475.9 | 1,483.8 | 1,479.7 | 1,504.2 |
| SLH-DSA-SHAKE-192s | arm64 | 1,236.3 | 1,264.3 | 1,416.1 | 1,395.5 | 1,441.2 | 1,407.7 | 1,428.3 | 1,414.0 |

### 4.6 Findings from the tables

1. **Cost is nearly flat in message length for short messages.** From 32 B to 1 KiB the valid cost moves by −1% to +6% on amd64 (ML-DSA-44 +6.1%, SLH-DSA-SHA2-128s +6.1% with SHA-NI); the message-dependent part shows at 64 KiB (ML-DSA: about +162–169 µs on every class, ≈2.5 ns/byte; SLH-DSA: +33–217 µs).
2. **Samples differ.** The three valid samples of one cell differ by up to **9%** for SLH-DSA (≤2% for ML-DSA on amd64, ≤4.5% on arm64), which is why the tables show the slowest sample. SLH-DSA's verification work depends on the message digest (for instance the length of the WOTS+ chain completions), so unsampled inputs can be slower than the slowest sample here.
3. **Full-path invalid signatures cost what valid ones cost** (sample 0, flipped sig and wrong msg, all schemes and sizes: −7% to +8% of the valid cost).
4. **ML-DSA has a fast-fail path, SLH-DSA has none.** An all-`0xFF` signature is rejected by ML-DSA at 55–70% of the full cost for 32 B–1 KiB messages and at 13–39% for 64 KiB (before the message is hashed); SLH-DSA-SHA2 costs 93–103% of the valid cost. Pricing is therefore set by the full path.
5. **The 255-byte context** (§4.7): over the 54 paired comparisons per CPU class the pooled difference to the 16-byte context ranges from −7.7% to +20.3%, with a median of +0.3% to +0.8%. All pairs but one lie within −7.7% to +9.0%, the same size as the sample spread of finding 2 (a different context changes the digest, so SLH-DSA does different work); the one outlier is a noise burst in one pass (§4.7). Every Ctx255 cell is included in every highest-ns/gas figure and in the pricing rule of §5.
6. **Short and unaligned lengths** (1, 31, 33, 1000, 65,535 B) cost within −6% to +3% of the matrix cell of the nearest size (1 B, 31 B and 33 B against 32 B; 1000 B against 1 KiB; 65,535 B against 64 KiB) for the same scheme.
7. **Malformed frames** cost 0.7–0.95 µs on amd64 (0.4–0.53 µs on arm64) at the last checks and 0.45–0.78 µs (0.24–0.42 µs) at the early ones, at every message size, for `RequiredGas` plus `Run` together (each parses the frame and builds an error); §7.
8. **Binary-to-binary variation is a few percent**: `pkg/pqcrypto`'s ML-DSA-65 verifies in 72 µs in its own test binary and 77–79 µs through the precompile (different binary, fresh keys); `...CalibVerifyOnly` and the `RequiredGas` + `Run` path agree within a few percent.

### 4.7 Context length: paired comparison

Rule: for each scheme, CPU class, message length (32 B, 64 KiB) and error type (valid, wrong msg, flipped sig), compare the `Ctx255` cell (255-byte context) with the corresponding default-context cell (16-byte context, sample 0 of the main matrix): `ctx255 / default − 1`, on medians. That is 9 × 2 × 3 = 54 pairs per CPU class. "Pooled" uses all runs of both passes (the figures used everywhere else); "pass N only" repeats the comparison with the medians of that pass alone.

| CPU class | Scope | Pairs | Min | Median | Max | Outside −9%…+9% |
|---|---|---:|---:|---:|---:|---:|
| amd64 + SHA-NI | pooled | 54 | -7.1% | +0.8% | +8.2% | 0 |
| amd64 + SHA-NI | pass 1 only | 54 | -7.6% | +0.9% | +41.9% | 2 |
| amd64 + SHA-NI | pass 2 only | 54 | -7.9% | +0.9% | +25.0% | 3 |
| amd64, SHA-NI off | pooled | 54 | -7.4% | +0.5% | +20.3% | 1 |
| amd64, SHA-NI off | pass 1 only | 54 | -7.3% | +0.5% | +50.5% | 2 |
| amd64, SHA-NI off | pass 2 only | 54 | -30.2% | +0.6% | +8.2% | 1 |
| arm64 | pooled | 54 | -7.7% | +0.3% | +9.0% | 0 |
| arm64 | pass 1 only | 54 | -7.8% | +0.2% | +8.4% | 0 |
| arm64 | pass 2 only | 54 | -7.0% | +0.4% | +12.2% | 1 |

The largest pooled difference, +20.3%, is SLH-DSA-SHA2-192s with SHA-NI off, 64 KiB, wrong msg: 1.186 ms (default context) against 1.427 ms (255 B). It is a noise artifact: in pass 1 the 255-byte cell ran at 1.59, 1.98 and 1.76 ms, in pass 2 at 1.27, 1.22 and 1.21 ms, and the pooled median falls between the two groups; pass 2 alone gives +3.2%. The other single-pass extremes (+25% to +51%, −30%) are bursts of the same kind that pooling removes. Without that cell the pooled range is −7.7% to +9.0% on all three classes, and the consistent ±6–9% pairs are SLH-DSA cells whose runs are tight but whose context change moves the digest (e.g. SLH-DSA-SHA2-128s, 32 B, wrong msg: +8.2% with SHA-NI, +8.6% without, +8.4% on arm64).

---

## 5. Gas Recommendation

Rule: for every scheme, every cell measured (§2.2: 40 per scheme per CPU class, including the 255-byte context, short and unaligned lengths, and all invalid kinds), every CPU class, the time per gas must be at most **0.8×** that of `ecrecover` measured at the same call boundary on the same CPU class (25% headroom for hardware slower than what was measured), with the per-word charge unchanged. Solving it for the smallest integer `baseGas` (the unrounded requirement rounded **up**) from the medians gives:

| Algorithm | Current `baseGas` | Min for ecrecover parity | Min with 25% headroom | Min with 25% headroom, amd64 only | Driven by (headroom min) | Recommended `baseGas` |
|---|---:|---:|---:|---:|---|---:|
| ML-DSA-44 | 2,700 | 3,088 | 3,861 | 3,228 | arm64: Valid/32B/s1 | 3,900 |
| ML-DSA-65 | 4,500 | 4,813 | 6,017 | 5,161 | arm64: Valid/32B/s0 | 6,100 |
| ML-DSA-87 | 6,000 | 8,017 | 10,069 | 8,221 | arm64: Valid/1KiB/s2 | 10,100 |
| SLH-DSA-SHA2-128s | 111,000 | 41,186 | 51,485 | 51,485 | amd64, SHA-NI off: Edge/33B/FlippedSig | 111,000 (unchanged) |
| SLH-DSA-SHA2-128f | 195,000 | 114,542 | 144,450 | 144,450 | amd64, SHA-NI off: Valid/64KiB/s0 | 195,000 (unchanged) |
| SLH-DSA-SHA2-192s | 255,000 | 62,439 | 81,121 | 81,121 | amd64, SHA-NI off: Ctx255/64KiB/WrongMsg | 255,000 (unchanged) |
| SLH-DSA-SHA2-192f | 360,000 | 168,616 | 210,771 | 210,771 | amd64, SHA-NI off: Edge/1B/Valid | 360,000 (unchanged) |
| SLH-DSA-SHA2-256s | 420,000 | 85,952 | 107,441 | 107,441 | amd64, SHA-NI off: Edge/31B/FlippedSig | 420,000 (unchanged) |
| SLH-DSA-SHA2-256f | 540,000 | 172,834 | 216,044 | 216,044 | amd64, SHA-NI off: Ctx255/32B/FlippedSig | 540,000 (unchanged) |

"Min for ecrecover parity" is the smallest `baseGas` at which the worst cell costs exactly as much time per gas as `ecrecover`; "min with 25% headroom" applies the 0.8× rule; "amd64 only" drops the arm64 row. Recommended values are the headroom minimum over the three CPU classes, rounded **up to the next 100** for the ML-DSA schemes; the SLH-DSA schemes are kept because their current `baseGas` already exceeds the headroom minimum. The arm64 row decides all three ML-DSA values (on amd64 alone the smallest integer headroom minimums are 3,228 / 5,161 / 8,221), because `ecrecover` is relatively cheap on that CPU, which is why the arm64 numbers must be re-verified before they are used (§8.1).

**Proposed IIP-64 §3.4 formulas** (`gas = baseGas + 6 × ⌈msgLen / 32⌉`; no separate charge for frame size or context length is proposed, because at the prices below every cell of the pooled medians of the default-build samples, including all Ctx255 cells, satisfies the 0.8× rule (at the current prices for the SLH-DSA schemes), §4.7):

| Algorithm | Current `baseGas` | Recommended `baseGas` |
|---|---:|---:|
| ML-DSA-44 | 2,700 | **3,900** |
| ML-DSA-65 | 4,500 | **6,100** |
| ML-DSA-87 | 6,000 | **10,100** |
| SLH-DSA-SHA2-128s | 111,000 | **111,000** (unchanged) |
| SLH-DSA-SHA2-128f | 195,000 | **195,000** (unchanged) |
| SLH-DSA-SHA2-192s | 255,000 | **255,000** (unchanged) |
| SLH-DSA-SHA2-192f | 360,000 | **360,000** (unchanged) |
| SLH-DSA-SHA2-256s | 420,000 | **420,000** (unchanged) |
| SLH-DSA-SHA2-256f | 540,000 | **540,000** (unchanged) |

**Sensitivity to the pass.** The 0.8× rule was checked against the medians of both passes pooled. Solving it for each pass alone (the `ecrecover` baseline of that pass, smallest integer `baseGas`, 0.8×) gives the following; single-pass values are exposed to the host-noise bursts described in §8.2:

| Algorithm | amd64 + SHA-NI: pass 1 / 2 | amd64, SHA-NI off: pass 1 / 2 | arm64: pass 1 / 2 | Highest single-pass | Merged (§5) | Current / recommended |
|---|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | 3,168 / 3,457 | 3,258 / 3,356 | 3,938 / 3,719 | 3,938 | 3,861 | 2,700 / 3,900 |
| ML-DSA-65 | 5,196 / 6,537 | 5,451 / 5,185 | 5,956 / 6,059 | 6,537 | 6,017 | 4,500 / 6,100 |
| ML-DSA-87 | 14,639 / 8,137 | 8,402 / 11,672 | 10,245 / 10,028 | 14,639 | 10,069 | 6,000 / 10,100 |
| SLH-DSA-SHA2-128s | 18,431 / 19,185 | 51,256 / 51,628 | 7,940 / 7,994 | 51,628 | 51,485 | 111,000 / 111,000 |
| SLH-DSA-SHA2-128f | 50,889 / 51,590 | 146,095 / 223,286 | 22,012 / 23,307 | 223,286 | 144,450 | 195,000 / 195,000 |
| SLH-DSA-SHA2-192s | 35,061 / 34,254 | 102,639 / 76,824 | 14,301 / 14,095 | 102,639 | 81,121 | 255,000 / 255,000 |
| SLH-DSA-SHA2-192f | 87,308 / 100,868 | 209,723 / 213,912 | 35,370 / 35,852 | 213,912 | 210,771 | 360,000 / 360,000 |
| SLH-DSA-SHA2-256s | 46,736 / 56,962 | 156,055 / 106,432 | 19,581 / 19,938 | 156,055 | 107,441 | 420,000 / 420,000 |
| SLH-DSA-SHA2-256f | 89,635 / 103,509 | 215,843 / 215,162 | 37,147 / 38,057 | 215,843 | 216,044 | 540,000 / 540,000 |

At the recommended prices a single pass can exceed 0.8× (the highest per-pass ratio of any ML-DSA cell to `ecrecover` is 0.96), and the arm64 pass 1 minimums for ML-DSA-44 and ML-DSA-87 (3,938 and 10,245) are above the recommended 3,900 and 10,100. For SLH-DSA-SHA2-128f the single-pass minimum with SHA-NI off in pass 2 (223,286) exceeds the current 195,000, because of a burst in one 64 KiB cell, although the merged minimum (144,450) is well below it. The rule is a check on the **merged medians**; when these values are re-verified on the target hardware, leave margin above the recommended `baseGas` rather than treating 3,900 / 6,100 / 10,100 as exact thresholds.

**Per-word charge (6 gas per 32-byte word).** The marginal cost of one extra message word at `ecrecover` parity, in gas per word (from the 32 B → 64 KiB difference of the slowest valid samples):

| Algorithm | amd64 + SHA-NI | amd64, SHA-NI off | arm64 |
|---|---:|---:|---:|
| ML-DSA-44 | 4.1 | 4.1 | 3.0 |
| ML-DSA-65 | 4.2 | 4.2 | 3.1 |
| ML-DSA-87 | 4.1 | 4.2 | 3.0 |
| SLH-DSA-SHA2-128s | 1.6 | 5.0 | 0.9 |
| SLH-DSA-SHA2-128f | 1.2 | 5.5 | 0.6 |
| SLH-DSA-SHA2-192s | 2.6 | 2.7 | 1.1 |
| SLH-DSA-SHA2-192f | 3.2 | 1.6 | 1.0 |
| SLH-DSA-SHA2-256s | 3.0 | 3.3 | 1.3 |
| SLH-DSA-SHA2-256f | 2.7 | 1.3 | 1.0 |

It reaches 5.5 gas per word for SLH-DSA-SHA2-128f without SHA-NI, so 6 gas per word leaves only about 9% headroom on that marginal cost; the scheme's total price is nevertheless far above its floor, because its `baseGas` dominates. If SLH-DSA `baseGas` values are ever lowered, this column must be revisited first.

**On lowering SLH-DSA.** The current SLH-DSA prices are 1.7–4.9× above the parity minimum and 1.35–3.9× above the headroom minimum. SLH-DSA-SHA2-128f has the least slack (about 0.60× `ecrecover` per gas without SHA-NI, in its highest sampled cell). They are not recommended for change because (a) the no-SHA-NI class is a simulation on a faster core (§8.1; [#5113](https://github.com/iotexproject/iotex-core/pull/5113) reports 1.48 ms for SLH-DSA-SHA2-192s verification on a 2.8 GHz Cascade Lake core against 1.1 ms here, a 35–40% difference in absolute time, which the ratio to `ecrecover` may or may not absorb; that was not measured); (b) price also deters spam and bounds calldata cost, which this report does not model; (c) lowering a price is not urgent, whereas raising one that is too low is.

## 6. Time Estimate at the 25M and 50M Gas Limits

The estimate: a block whose entire gas limit is spent on `0x64000B` calls of **the sampled input with the highest ns/gas** for one scheme, executed back to back on one core: `time = gasLimit × (highest ns/gas)`. It is an **estimate from sampled inputs**, not an upper bound: SLH-DSA verification time depends on the input (§4.6, finding 2), only 40 cells per scheme were sampled, and an attacker controls the algorithm, key, message, context and signature. It also excludes transaction intrinsic gas, calldata gas, EVM call overhead (all of which lower the real figure) and the rest of block processing (which raises it). The highest ns/gas is taken over every cell of §2.2. Compare with the **2.5-second** block interval and with the same gas spent on `ecrecover` (§3: 0.48 s / 0.96 s on amd64, 0.66 s / 1.32 s on arm64).

| Algorithm | CPU class | Current: highest ns/gas (cell) | 25M (s) | 50M (s) | Recommended: highest ns/gas (cell) | 25M (s) | 50M (s) |
|---|---|---|---:|---:|---|---:|---:|
| ML-DSA-44 | amd64 + SHA-NI | 18.00 (Ctx255/32B/FlippedSig 32 B) | 0.45 | 0.90 | 13.06 (Ctx255/64KiB/Valid 65536 B) | 0.33 | 0.65 |
| ML-DSA-44 | amd64, SHA-NI off | 18.25 (Ctx255/32B/Valid 32 B) | 0.46 | 0.91 | 13.01 (Edge/65535B/Valid 65535 B) | 0.33 | 0.65 |
| ML-DSA-44 | arm64 | 30.15 (Valid/32B/s1 32 B) | 0.75 | 1.51 | 20.89 (Valid/32B/s1 32 B) | 0.52 | 1.04 |
| ML-DSA-65 | amd64 + SHA-NI | 17.64 (Edge/33B/Valid 33 B) | 0.44 | 0.88 | 13.28 (Valid/64KiB/s2 65536 B) | 0.33 | 0.66 |
| ML-DSA-65 | amd64, SHA-NI off | 17.51 (Invalid/32B/FlippedSig/s0 32 B) | 0.44 | 0.88 | 13.21 (Edge/65535B/FlippedSig 65535 B) | 0.33 | 0.66 |
| ML-DSA-65 | arm64 | 28.20 (Valid/32B/s0 32 B) | 0.71 | 1.41 | 20.81 (Valid/32B/s0 32 B) | 0.52 | 1.04 |
| ML-DSA-87 | amd64 + SHA-NI | 20.98 (Valid/32B/s0 32 B) | 0.52 | 1.05 | 13.16 (Edge/65535B/Valid 65535 B) | 0.33 | 0.66 |
| ML-DSA-87 | amd64, SHA-NI off | 20.89 (Edge/33B/Valid 33 B) | 0.52 | 1.04 | 13.05 (Ctx255/64KiB/Valid 65536 B) | 0.33 | 0.65 |
| ML-DSA-87 | arm64 | 35.19 (Valid/32B/s2 32 B) | 0.88 | 1.76 | 21.04 (Valid/1KiB/s2 1024 B) | 0.53 | 1.05 |
| SLH-DSA-SHA2-128s | amd64 + SHA-NI | 2.65 (Invalid/64KiB/GarbageSig/s0 65536 B) | 0.07 | 0.13 | 2.65 (Invalid/64KiB/GarbageSig/s0 65536 B) | 0.07 | 0.13 |
| SLH-DSA-SHA2-128s | amd64, SHA-NI off | 7.54 (Valid/64KiB/s0 65536 B) | 0.19 | 0.38 | 7.54 (Valid/64KiB/s0 65536 B) | 0.19 | 0.38 |
| SLH-DSA-SHA2-128s | arm64 | 1.67 (Valid/64KiB/s0 65536 B) | 0.04 | 0.08 | 1.67 (Valid/64KiB/s0 65536 B) | 0.04 | 0.08 |
| SLH-DSA-SHA2-128f | amd64 + SHA-NI | 4.03 (Invalid/64KiB/WrongMsg/s0 65536 B) | 0.10 | 0.20 | 4.03 (Invalid/64KiB/WrongMsg/s0 65536 B) | 0.10 | 0.20 |
| SLH-DSA-SHA2-128f | amd64, SHA-NI off | 11.55 (Valid/64KiB/s0 65536 B) | 0.29 | 0.58 | 11.55 (Valid/64KiB/s0 65536 B) | 0.29 | 0.58 |
| SLH-DSA-SHA2-128f | arm64 | 2.46 (Invalid/64KiB/WrongMsg/s0 65536 B) | 0.06 | 0.12 | 2.46 (Invalid/64KiB/WrongMsg/s0 65536 B) | 0.06 | 0.12 |
| SLH-DSA-SHA2-192s | amd64 + SHA-NI | 2.34 (Invalid/64KiB/FlippedSig/s0 65536 B) | 0.06 | 0.12 | 2.34 (Invalid/64KiB/FlippedSig/s0 65536 B) | 0.06 | 0.12 |
| SLH-DSA-SHA2-192s | amd64, SHA-NI off | 5.34 (Ctx255/64KiB/WrongMsg 65536 B) | 0.13 | 0.27 | 5.34 (Ctx255/64KiB/WrongMsg 65536 B) | 0.13 | 0.27 |
| SLH-DSA-SHA2-192s | arm64 | 1.30 (Valid/64KiB/s0 65536 B) | 0.03 | 0.07 | 1.30 (Valid/64KiB/s0 65536 B) | 0.03 | 0.07 |
| SLH-DSA-SHA2-192f | amd64 + SHA-NI | 4.04 (Ctx255/64KiB/FlippedSig 65536 B) | 0.10 | 0.20 | 4.04 (Ctx255/64KiB/FlippedSig 65536 B) | 0.10 | 0.20 |
| SLH-DSA-SHA2-192f | amd64, SHA-NI off | 8.94 (Edge/1B/Valid 1 B) | 0.22 | 0.45 | 8.94 (Edge/1B/Valid 1 B) | 0.22 | 0.45 |
| SLH-DSA-SHA2-192f | arm64 | 2.20 (Ctx255/64KiB/Valid 65536 B) | 0.06 | 0.11 | 2.20 (Ctx255/64KiB/Valid 65536 B) | 0.06 | 0.11 |
| SLH-DSA-SHA2-256s | amd64 + SHA-NI | 1.91 (Edge/65535B/FlippedSig 65535 B) | 0.05 | 0.10 | 1.91 (Edge/65535B/FlippedSig 65535 B) | 0.05 | 0.10 |
| SLH-DSA-SHA2-256s | amd64, SHA-NI off | 4.04 (Edge/65535B/FlippedSig 65535 B) | 0.10 | 0.20 | 4.04 (Edge/65535B/FlippedSig 65535 B) | 0.10 | 0.20 |
| SLH-DSA-SHA2-256s | arm64 | 1.11 (Valid/64KiB/s2 65536 B) | 0.03 | 0.06 | 1.11 (Valid/64KiB/s2 65536 B) | 0.03 | 0.06 |
| SLH-DSA-SHA2-256f | amd64 + SHA-NI | 2.60 (Invalid/64KiB/WrongMsg/s0 65536 B) | 0.07 | 0.13 | 2.60 (Invalid/64KiB/WrongMsg/s0 65536 B) | 0.07 | 0.13 |
| SLH-DSA-SHA2-256f | amd64, SHA-NI off | 6.11 (Ctx255/32B/FlippedSig 32 B) | 0.15 | 0.31 | 6.11 (Ctx255/32B/FlippedSig 32 B) | 0.15 | 0.31 |
| SLH-DSA-SHA2-256f | arm64 | 1.51 (Valid/64KiB/s0 65536 B) | 0.04 | 0.08 | 1.51 (Valid/64KiB/s0 65536 B) | 0.04 | 0.08 |

Highlights:

- **Current schedule:** the highest ns/gas is ML-DSA-87 on arm64, 35.19 ns/gas: **0.88 s / 1.76 s** (25M / 50M). On amd64 the highest is 20.98 ns/gas (**0.52 s / 1.05 s**). Every SLH-DSA-SHA2 variant stays at or below 11.55 ns/gas (0.29 s / 0.58 s); the highest is SLH-DSA-SHA2-128f without SHA-NI.
- **Recommended schedule:** no sampled cell exceeds 21.04 ns/gas on arm64 (0.53 s / 1.05 s) or 13.28 ns/gas on amd64 (0.33 s / 0.66 s), by construction at most 0.8× the same gas spent on `ecrecover`.
- These are times on the CPUs measured. On a core 2× slower than the amd64 host, the current worst sampled case at 50M (1.05 s) would be about 2.1 s, a large share of the 2.5-second interval, whereas the recommended schedule's 0.66 s would become about 1.3 s. The conclusion "inside the 2.5-second interval" therefore holds only under the stated assumptions: sampled inputs, the CPU classes measured, single-thread execution, and nothing else in the block.
- **Malformed frames:** at the cheapest price a rejection can be charged (2,700 gas), 25M / 2,700 ≈ 9,300 rejected calls, at under 1 µs each, is under 10 ms. This ignores the cost of building the calldata and the calls and the memory the callers need; a rejected call also burns all the gas forwarded to it.

## 7. Malformed-Frame Rejection Costs

Each case asserts which check rejected the frame. The early rejections are built on a maximum-size ML-DSA-44 frame by truncating it or editing one header field, to show that rejection cost does not depend on the payload:

| Rejected frame | Check that rejects it (asserted) | amd64 + SHA-NI (ns) | amd64, SHA-NI off (ns) | arm64 (ns) |
|---|---|---:|---:|---:|
| input shorter than the 14-byte fixed part | `need at least` | 620 | 632 | 357 |
| version byte ≠ 0x02 | `version` | 756 | 734 | 400 |
| algorithm ID not active (0x0004) | `ErrPQVerifierDisallowedAlg` | 613 | 605 | 310 |
| context complete, but only 1 of the 2 public-key length bytes present | `truncated ctx` (needs ctxLen + 2 bytes) | 456 | 452 | 245 |
| input ends inside the public key | `truncated public key` | 471 | 478 | 252 |
| msgLen = 0 | `msgLen` range | 669 | 653 | 390 |
| msgLen = 65,537 | `msgLen` range | 753 | 711 | 415 |
| input ends inside the message | `truncated message` | 459 | 456 | 252 |

The last checks, measured per scheme and message size (range over the 27 scheme/size combinations):

| Rejected frame (last checks, per scheme and size) | Check (asserted) | amd64 + SHA-NI (ns) | amd64, SHA-NI off (ns) | arm64 (ns) |
|---|---|---:|---:|---:|
| frame one byte short of its header | `header declares` | 739–787 | 736–777 | 407–433 |
| public key one byte short, consistent header | `public key must be` | 786–903 | 787–885 | 441–512 |
| signature one byte short, consistent header | `signature must be` | 872–927 | 877–925 | 499–516 |

`Run` returns an error for each of these, so the call fails and consumes the gas forwarded to it; `RequiredGas` returns 2,700 for them. Each figure is `RequiredGas` plus `Run`, i.e. two parses and two error constructions.

## 8. Limitations

### 8.1 What this report does not establish

- **No real SHA-NI-less host.** Issue #5118 asks for measurements on real `amd64` hardware without SHA-NI (nine algorithms and the `ecrecover` baseline on the same machine). None was available. The "SHA-NI off" class is the same Zen 2 core with Go's SHA-NI path disabled: it reproduces the instruction path (§2.3) but not clock speed, cache hierarchy, AVX-512 behavior or memory subsystem of a Xeon. A real run on such a host, with the same benchmarks and the `ecrecover` baseline measured there, is still required, and so this report only advances #5118 and does not complete it.
- **The ML-DSA recommendation is decided by the arm64 row** (an Apple M1 Pro laptop, not Graviton or the Apple part the issue suggests, measured while other work was running). On amd64 alone the minimums are lower (§5). The ML-DSA values must be re-verified on real amd64 and arm64 server hardware before final pricing.
- **The SLH-DSA recommendation (unchanged) rests on the simulation**, with only 1.35× slack for SLH-DSA-SHA2-128f against the headroom rule.
- **The prices are derived for the default (assembly) build.** Under `-tags purego`, which the official builds do not set (§10.1), they do not satisfy the rule (§10.4).

### 8.2 Method limits

- **Sampled inputs, not an upper bound.** 40 cells per scheme per CPU class, three keys/messages/signatures per size. SLH-DSA verification time depends on the input, and sample spread reached 9%; the 25% headroom is meant to absorb that and unmodeled hardware differences, not to prove a bound. The time estimates of §6 inherit this.
- **Single core, single thread, no contention.** No concurrent verification, no cache pressure from a running node (state trie, p2p), no NUMA, no SMT contention beyond the idle-ish sibling.
- **No WAN, no consensus, no end-to-end block execution.** The report times the precompile boundary (`RequiredGas` + `Run`) and a hypothetical block full of it.
- **Noisy shared hosts.** The amd64 host runs other services, and the arm64 host is a laptop under load (§2.1); individual runs showed bursts of 15–60% that the pooled medians limit but cannot account for in general. Repeated runs shift individual figures by a few percent. Pass-to-pass differences are visible in the samples file; §4.7 and the sensitivity table of §5 quantify their effect on the context comparison and on the minimum `baseGas`.
- **Toolchain differences.** The amd64 binary was built with Go 1.26.12 (in a container, since the test binary needs `cgo` on linux/amd64 and cannot be cross-compiled without a C toolchain), the arm64 one with Go 1.26.0; both default build tags (assembly enabled). A `-tags purego` comparison, interleaved with the default build in its own session, is in §10.
- **ns/gas uses `ecrecover` as the unit of value**, so the result is relative: if `ecrecover` is mispriced on some CPU, so is every recommendation. The `ecrecover` baseline is built from the same Go binary and its library, which may differ from production binaries.
- **Gas is not only CPU time.** State growth, calldata, and the economic spam-deterrence role of price are outside the scope.
- **Only verification is measured**, not signing, key generation or the public-key registry.

## 9. Reproduction

Commands (run from the repository root; the same for every platform):

```bash
# precompile-level (the evm test binary needs cgo on linux/amd64)
go test -run='^$' -bench=PQVerifierCalib -benchtime=100ms -count=3 -cpu=1 ./action/protocol/execution/evm
# pkg/pqcrypto Verify (pure Go)
go test -run='^$' -bench=VerifyCalib -benchtime=100ms -count=3 -cpu=1 ./pkg/pqcrypto
# no-SHA-NI simulation, on an amd64 host that has SHA-NI
GODEBUG=cpu.sha=off go test -run='^$' -bench=PQVerifierCalib -benchtime=100ms -count=3 -cpu=1 ./action/protocol/execution/evm
# pure-Go comparison (§10): build both test binaries once, then alternate them
go test -c -o evm.default.test ./action/protocol/execution/evm
go test -c -tags purego -o evm.purego.test ./action/protocol/execution/evm
# repeat the pair three times, default first (on amd64: pinned core, GOMAXPROCS=1, nice -n 19)
for i in 1 2 3; do
  for b in default purego; do
    ./evm.$b.test -test.run='^$' -test.bench='PQVerifierCalib(Ecrecover|Valid|Invalid|Ctx255|Edge)' \
      -test.benchtime=100ms -test.count=1 -test.cpu=1 > $b-r$i.txt
  done
done
```

- **Runs used here:** `-benchtime=100ms -cpu=1` everywhere; amd64 used `-count=3` twice (two passes, pinned with `taskset` to a different idle logical CPU each time, `nice -n 19`, `GOMAXPROCS=1`); arm64 used `-count=5` twice.
- **Median:** per benchmark name, take all `ns/op` runs of all passes and take the median. The samples file lists every run.
- **Smoke run:** `go test -run='^$' -bench=. -benchtime=1x ./action/protocol/execution/evm ./pkg/pqcrypto` took about 34 s of wall-clock time on an Apple M1 Pro with Go 1.26.0 (about 17 s for the `evm` package and 14 s for `pkg/pqcrypto`, nearly all of it signing the fixtures once per case; `1x` does not avoid that). With `-tags purego` the same command took about 105 s (81 s and 24 s), because the SLH-DSA fixtures are signed with the slower portable hashing. CI does not run benchmarks, so these add nothing to its time; a shorter local smoke check is `-bench='PQVerifierCalibMalformed|PQVerifierCalibRequiredGas'`, which signs one fixture per scheme and size and takes about 4 s.
- **Optional cross-check against #5128 (closed, not merged).** The head commit of that pull request is still fetchable. To compare its `Run`-only numbers with the above, merge it at the commit this report was written against and run its benchmarks, with or without `-tags purego`:

  ```bash
  git fetch upstream pull/5128/head
  git merge --no-edit 7fc7d6e1d095bfe650e3ca05f77215566b526ce8
  go test -run='^$' -bench='BenchmarkPQVerifier(BaselineEcrecover|ShortMsg|MaxMsg)' -benchtime=100ms -count=3 -cpu=1 ./action/protocol/execution/evm
  ```

  Its numbers exclude `RequiredGas` from the loop and so run a little lower than the same cells here. Its benchmark names differ from those of this report, which are all `...Calib...`.
- **Pure-Go session (§10):** `-benchtime=100ms -count=1 -cpu=1`, three interleaved rounds (default build first, then `purego` build, in each round; the order was fixed); the median of the three runs per benchmark, as above. amd64: one pinned logical CPU, `GOMAXPROCS=1`, `nice -n 19`.
- **Raw samples:** `2026-12-pqverifier-gas-calibration-samples.csv`, one row per platform and benchmark: `platform,benchmark,gas_per_op,ns_per_op_runs` (runs separated by `;`; `benchmark` omits the `Benchmark` prefix; `VerifyCalib/...` rows are `pkg/pqcrypto`, `PQVerifierCalib...` rows the precompile). It contains no host names, addresses or paths. The pure-Go session is in a separate file, `2026-12-pqverifier-gas-calibration-purego-samples.csv`, with the same columns and the platforms `amd64-shani-default`, `amd64-shani-purego`, `arm64-default`, `arm64-purego`; it holds only the `PQVerifierCalibEcrecover`, `Valid`, `Invalid`, `Ctx255` and `Edge` benchmarks, three runs each, in round order.
- **Recomputing the pricing table.** The following script reads the samples file and recomputes the "min with 25% headroom" column for one scheme (here ML-DSA-87, whose current `baseGas` is 6,000), per platform, rounding up to the smallest integer:

```python
import csv, math, statistics

DIR = "docs/pq-benchmarks/"  # run from the repository root
GROUPS = ("Valid", "Invalid", "Ctx255", "Edge")  # BenchmarkPQVerifierCalib<group>/<alg>/...


def load(path):
    rows = {}
    with open(DIR + path) as f:
        for r in csv.DictReader(f):
            runs = [float(x) for x in r["ns_per_op_runs"].split(";")]
            rows[(r["platform"], r["benchmark"])] = (statistics.median(runs), r["gas_per_op"])
    return rows


def min_base_gas(rows, platform, alg, current_base_gas, ratio):
    """Smallest integer baseGas keeping every cell at or below `ratio` x ecrecover's ns/gas."""
    ecrecover_ns_per_gas = rows[(platform, "PQVerifierCalibEcrecover")][0] / 3000
    need = []
    for (p, name), (ns, gas) in rows.items():
        parts = name.split("/")
        if p != platform or not gas or parts[0] not in ["PQVerifierCalib" + g for g in GROUPS] or parts[1] != alg:
            continue
        words = (float(gas) - current_base_gas) / 6  # ceil(msgLen / 32)
        need.append(ns / (ratio * ecrecover_ns_per_gas) - 6 * words)
    return math.ceil(max(need))


main = load("2026-12-pqverifier-gas-calibration-samples.csv")
for platform in ("amd64-shani", "amd64-nosha", "arm64"):
    print(platform, min_base_gas(main, platform, "ML-DSA-87", 6000, 0.8))

purego = load("2026-12-pqverifier-gas-calibration-purego-samples.csv")
for platform in ("amd64-shani-default", "amd64-shani-purego", "arm64-default", "arm64-purego"):
    print(platform, min_base_gas(purego, platform, "ML-DSA-87", 6000, 0.8))
```

  Run from the repository root (the CSV paths are relative to it). The first three lines print the smallest integer ML-DSA-87 minimums of the main samples: 8,183 (amd64 + SHA-NI), 8,221 (amd64, SHA-NI off), 10,069 (arm64); the last four print those of the pure-Go session: 8,406 (amd64 default), 15,047 (amd64 purego), 10,486 (arm64 default), 11,034 (arm64 purego).

## 10. Pure-Go build (`-tags purego`) comparison

The default build uses assembly in several packages. `go test -tags purego` selects portable Go implementations instead. This section measures what that costs for the nine active algorithms and whether the recommended prices hold under it. It compares the default build with the generic Go paths on the same hardware, next to the amd64 / arm64 results.

### 10.1 What `purego` switches, from the pinned sources

Checked in the pinned sources (`github.com/cloudflare/circl v1.6.5`, the Go 1.26 standard library, the iotexproject `go-ethereum` fork), then by `go list` file selection for linux/amd64 (`sign/internal/dilithium`, `simd/keccakf1600` and the standard library's `sha256` and `sha512` packages contain assembly files in the default build and none under `purego`; circl's `internal/sha3` has none in either build) and by the symbols of the arm64 test binaries (the NEON, SHA2 and SHA-512 symbols of the default binary are absent from the `purego` one). The last column separates what the verifiers actually call from what a package merely offers. A default binary also chooses between assembly and generic Go at run time by CPU features (AVX2 for circl; SHA-NI, AVX, AVX2 and BMI2 for the standard library's SHA-2 on amd64), so an untagged build on an older CPU may already run generic Go for some of these paths.

| Component | Default build | With `-tags purego` | What the verifiers call |
|---|---|---|---|
| circl `sign/internal/dilithium` (`amd64.go`, `arm64.go`; `generic.go` under `purego`) | amd64: AVX2 assembly for NTT, inverse NTT, pointwise multiply, add, subtract, packing and norm checks, chosen at run time by the AVX2 flag. arm64: NEON assembly only for add, subtract, `PackLe16` and `MulBy2toD`; NTT, inverse NTT, pointwise multiply and the norm check are already generic Go | Generic Go | ML-DSA (all three sets), through these polynomial methods |
| circl `simd/keccakf1600` (`f1600x4_amd64.go`, `f1600x2_arm64.go`; `fallback.go` under `purego`) | 4-way AVX2 Keccak-f[1600] (amd64); 2-way NEON (arm64, darwin only) | Scalar fallback; `IsEnabledX4()` still follows the AVX2 flag, so the 4-way code path is taken with a scalar permutation | ML-DSA matrix expansion and sampling use only the 4-way entry points, selected by the AVX2 flag; nothing in ML-DSA calls the 2-way NEON permutation |
| circl `internal/sha3` | Pure-Go Keccak-f[1600] (assembly only for s390x), no `purego` constraint | Same | ML-DSA hashing and SLH-DSA-SHAKE verification (SHAKE is not measured here and is not changed by the tag) |
| standard library `crypto/internal/fips140/sha256` | amd64: SHA-NI, else AVX2, else generic; arm64: SHA2 instructions | Generic Go | SLH-DSA-SHA2: `F` and `PRF` in every set, and all functions when n = 16 |
| standard library `crypto/internal/fips140/sha512` | amd64: AVX2; arm64: SHA-512 instructions | Generic Go | SLH-DSA-SHA2-192/256: `H`, `T_l`, `H_msg` |
| `ecrecover`: the go-ethereum fork's `crypto/signature_cgo.go` calling libsecp256k1 (C) | cgo | No `purego` constraint there; the C code is outside Go build tags | Baseline: unchanged (§10.3) |

Per algorithm and CPU:

- **ML-DSA, amd64:** the AVX2 polynomial code and the 4-way permutation are replaced by generic and scalar Go; hashing is the same pure-Go Keccak in both builds. Measured purego / default: 1.17×–1.98× (median 1.79×) over the 40 cells per algorithm.
- **ML-DSA, arm64:** only add, subtract, `PackLe16` and `MulBy2toD` are NEON in the default build and the 2-way Keccak is never called, so the code predicts a much smaller difference than on amd64. Measured: 0.97×–1.15×, median about 1.02×. The cost of the individual steps was not measured.
- **SLH-DSA-SHA2, both CPUs:** SHA-256 and SHA-512 fall back to generic Go. Measured: 3.83×–5.86× on amd64 (median 4.80×) and 4.38×–6.17× on arm64 (median 5.18×).
- **`ecrecover`:** measured unchanged (§10.3).

**Official builds.** The `Makefile`, `Dockerfile` and the docker and release workflows do not set `-tags purego` (checked with grep), so the amd64 slowdown measured here applies to nodes built with the tag explicitly. The arm64 data are darwin/arm64 (Apple M1 Pro); the performance of official linux/arm64 node builds was not measured.

**Comparison with `GODEBUG=cpu.sha=off` (§2.3).** That is a run-time setting of the default binary: it stops Go from using SHA-NI for SHA-256 and leaves all other assembly in place. `-tags purego` compiles generic Go in place of the ML-DSA polynomial assembly, the SIMD Keccak and the standard library's SHA-2 assembly; circl's `internal/sha3` and the C libsecp256k1 do not change. Both were measured on the same Ryzen 5 3600, so §10 compares the default and the generic Go paths on that hardware; it is neither another CPU class nor a bound for other CPUs, and the `purego` test binary still contains the C libsecp256k1.

### 10.2 Method

- Two test binaries per CPU class, built from the same commit: the default build and `-tags purego` (amd64 in a container with Go 1.26.12 and `cgo`, arm64 on the Mac with Go 1.26.0), running the same benchmarks as §2.2 at the same `RequiredGas` + `Run` boundary: `ecrecover` plus the Valid, Invalid, Ctx255 and Edge cells of all nine algorithms (361 benchmarks per build; the malformed and component cells are not repeated).
- **Interleaved in one session:** three rounds; in each round the default binary runs once and then the `purego` binary runs once (`-benchtime=100ms -count=1 -cpu=1`). The order is fixed (default first) and was not randomized. amd64: the same Ryzen 5 3600 host as §2.1 (`GOMAXPROCS=1`, `nice -n 19`, one pinned logical CPU), load average 0.5–2.2 at the start of the runs; arm64: the Mac, not pinned, load average 4.7–14.4 over the session. Every figure is the median of the three runs of that build. The default-build figures in this section are from this session; they are not mixed into the pooled medians of §3–§7 and will differ from them slightly.
- **Stability:** the spread of the three runs of a cell is (max − min) / median. For the valid 32 B and 64 KiB cells (54 per build and CPU: 9 algorithms × 3 samples × 2 sizes) the median is 1.0% (default) / 1.2% (purego) on amd64 and 3.0% / 4.9% on arm64, the maximum 6.8% / 48.6% and 26.9% / 417.5%. Over all 361 cells the median is 1.0% / 1.2% (amd64) and 2.8% / 4.2% (arm64), the 90th percentile 3.5% / 4.3% and 8.2% / 15%. The largest values are single runs far above the other two (an arm64 SLH-DSA-SHA2-192f cell at 20.9 ms against 4.0 ms), consistent with a burst of host load, which was not recorded per run. The median of three limits the effect of one such run but does not remove it.
- Raw per-run samples: `2026-12-pqverifier-gas-calibration-purego-samples.csv`, with the classes `amd64-shani-default`, `amd64-shani-purego`, `arm64-default`, `arm64-purego` (a separate file from the samples of §9, so the earlier scripts and numbers are unaffected).

### 10.3 Results

`ecrecover` (same call boundary; the C library does not change with the tag):

| CPU | Default (µs) | purego (µs) | purego / default | ns/gas (default / purego) |
|---|---:|---:|---:|---:|
| amd64 (Ryzen 5 3600, SHA-NI) | 56.7 | 57.2 | 1.01× | 18.89 / 19.06 |
| arm64 (Apple M1 Pro) | 80.4 | 78.8 | 0.98× | 26.78 / 26.27 |

Valid signatures, sample 0, at 32 B and 64 KiB, amd64 + SHA-NI hardware (Ryzen 5 3600). Gas is the current schedule; ns/gas is ns/op ÷ gas/op.

| Algorithm | Msg | Gas | Default (µs) | purego (µs) | purego / default | Default ns/gas | purego ns/gas |
|---|---|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | 32B | 2,706 | 47.6 | 86.9 | 1.83× | 17.59 | 32.11 |
| ML-DSA-44 | 64KiB | 14,988 | 210.2 | 246.3 | 1.17× | 14.02 | 16.43 |
| ML-DSA-65 | 32B | 4,506 | 76.8 | 143.8 | 1.87× | 17.04 | 31.92 |
| ML-DSA-65 | 64KiB | 16,788 | 242.1 | 302.4 | 1.25× | 14.42 | 18.01 |
| ML-DSA-87 | 32B | 6,006 | 124.5 | 229.5 | 1.84× | 20.72 | 38.21 |
| ML-DSA-87 | 64KiB | 18,288 | 289.0 | 385.9 | 1.34× | 15.80 | 21.10 |
| SLH-DSA-SHA2-128s | 32B | 111,006 | 249.8 | 1,361.0 | 5.45× | 2.25 | 12.26 |
| SLH-DSA-SHA2-128s | 64KiB | 123,288 | 325.3 | 1,870.9 | 5.75× | 2.64 | 15.17 |
| SLH-DSA-SHA2-128f | 32B | 195,006 | 760.1 | 4,248.6 | 5.59× | 3.90 | 21.79 |
| SLH-DSA-SHA2-128f | 64KiB | 207,288 | 800.5 | 4,488.1 | 5.61× | 3.86 | 21.65 |
| SLH-DSA-SHA2-192s | 32B | 255,006 | 510.4 | 2,178.0 | 4.27× | 2.00 | 8.54 |
| SLH-DSA-SHA2-192s | 64KiB | 267,288 | 619.0 | 2,378.2 | 3.84× | 2.32 | 8.90 |
| SLH-DSA-SHA2-192f | 32B | 360,006 | 1,266.5 | 6,242.5 | 4.93× | 3.52 | 17.34 |
| SLH-DSA-SHA2-192f | 64KiB | 372,288 | 1,369.5 | 6,258.9 | 4.57× | 3.68 | 16.81 |
| SLH-DSA-SHA2-256s | 32B | 420,006 | 671.5 | 3,056.7 | 4.55× | 1.60 | 7.28 |
| SLH-DSA-SHA2-256s | 64KiB | 432,288 | 796.4 | 3,365.5 | 4.23× | 1.84 | 7.79 |
| SLH-DSA-SHA2-256f | 32B | 540,006 | 1,271.9 | 6,143.7 | 4.83× | 2.36 | 11.38 |
| SLH-DSA-SHA2-256f | 64KiB | 552,288 | 1,407.4 | 6,522.0 | 4.63× | 2.55 | 11.81 |

The same on arm64 (Apple M1 Pro):

| Algorithm | Msg | Gas | Default (µs) | purego (µs) | purego / default | Default ns/gas | purego ns/gas |
|---|---|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | 32B | 2,706 | 81.4 | 81.2 | 1.00× | 30.07 | 30.01 |
| ML-DSA-44 | 64KiB | 14,988 | 250.0 | 247.9 | 0.99× | 16.68 | 16.54 |
| ML-DSA-65 | 32B | 4,506 | 131.7 | 131.9 | 1.00× | 29.23 | 29.27 |
| ML-DSA-65 | 64KiB | 16,788 | 299.5 | 305.3 | 1.02× | 17.84 | 18.19 |
| ML-DSA-87 | 32B | 6,006 | 216.2 | 222.5 | 1.03× | 36.00 | 37.04 |
| ML-DSA-87 | 64KiB | 18,288 | 389.0 | 394.7 | 1.01× | 21.27 | 21.58 |
| SLH-DSA-SHA2-128s | 32B | 111,006 | 155.5 | 877.6 | 5.64× | 1.40 | 7.91 |
| SLH-DSA-SHA2-128s | 64KiB | 123,288 | 216.5 | 1,260.3 | 5.82× | 1.76 | 10.22 |
| SLH-DSA-SHA2-128f | 32B | 195,006 | 481.1 | 2,801.0 | 5.82× | 2.47 | 14.36 |
| SLH-DSA-SHA2-128f | 64KiB | 207,288 | 513.1 | 2,916.6 | 5.68× | 2.48 | 14.07 |
| SLH-DSA-SHA2-192s | 32B | 255,006 | 294.1 | 1,403.8 | 4.77× | 1.15 | 5.51 |
| SLH-DSA-SHA2-192s | 64KiB | 267,288 | 356.0 | 1,611.2 | 4.53× | 1.33 | 6.03 |
| SLH-DSA-SHA2-192f | 32B | 360,006 | 751.1 | 3,926.9 | 5.23× | 2.09 | 10.91 |
| SLH-DSA-SHA2-192f | 64KiB | 372,288 | 799.1 | 3,983.9 | 4.99× | 2.15 | 10.70 |
| SLH-DSA-SHA2-256s | 32B | 420,006 | 408.7 | 1,973.3 | 4.83× | 0.97 | 4.70 |
| SLH-DSA-SHA2-256s | 64KiB | 432,288 | 480.6 | 2,241.3 | 4.66× | 1.11 | 5.18 |
| SLH-DSA-SHA2-256f | 32B | 540,006 | 778.3 | 4,003.3 | 5.14× | 1.44 | 7.41 |
| SLH-DSA-SHA2-256f | 64KiB | 552,288 | 834.1 | 4,284.6 | 5.14× | 1.51 | 7.76 |

The ratio over every measured cell (valid, invalid, 255-byte context and edge-length cells, 40 per algorithm), from the samples file:

| Algorithm | amd64: purego / default over all 40 cells per algorithm (min – median – max) | arm64: purego / default over all 40 cells per algorithm (min – median – max) |
|---|---|---|
| ML-DSA-44 | 1.17× – 1.81× – 1.87× | 0.98× – 1.02× – 1.15× |
| ML-DSA-65 | 1.21× – 1.80× – 1.98× | 0.97× – 1.03× – 1.07× |
| ML-DSA-87 | 1.32× – 1.78× – 1.84× | 0.97× – 1.02× – 1.06× |
| SLH-DSA-SHA2-128s | 5.43× – 5.58× – 5.86× | 5.22× – 5.85× – 6.11× |
| SLH-DSA-SHA2-128f | 5.55× – 5.62× – 5.71× | 5.61× – 5.87× – 6.17× |
| SLH-DSA-SHA2-192s | 3.83× – 4.27× – 4.42× | 4.38× – 4.80× – 5.21× |
| SLH-DSA-SHA2-192f | 4.34× – 4.76× – 4.93× | 4.85× – 5.24× – 5.58× |
| SLH-DSA-SHA2-256s | 4.08× – 4.53× – 4.60× | 4.39× – 4.79× – 5.14× |
| SLH-DSA-SHA2-256f | 4.52× – 4.86× – 4.93× | 4.92× – 5.14× – 5.41× |

Findings: on amd64 the tag costs ML-DSA 1.83–1.87× at 32 B and 1.17–1.34× at 64 KiB (valid, sample 0); on arm64 the median over all cells is about 1.02×. It costs SLH-DSA-SHA2 3.8–6.2× on both CPUs, more than switching SHA-NI off (about 2.1–2.8×, §2.3), which changes only the SHA-256 path.

### 10.4 Do the recommended prices hold under `purego`?

The §5 rule (time per gas at most 0.8× that of `ecrecover` of the same build and CPU class, over every measured cell, on the medians of the three rounds) applied to each build of this session, at the current prices and at the recommended ones (3,900 / 6,100 / 10,100 for ML-DSA; the current price for SLH-DSA). The smallest integer `baseGas` meeting the rule is rounded up.

| Algorithm | CPU | Build | Current price: highest ns/gas (× ecrecover) | Recommended price: highest ns/gas (× ecrecover) | Smallest integer `baseGas` for 0.8× | Recommended | 0.8× holds at recommended? |
|---|---|---|---|---|---:|---:|---|
| ML-DSA-44 | amd64 | default | 17.88 (0.95×) | 13.09 (0.69×) | 3,195 | 3,900 | yes |
| ML-DSA-44 | amd64 | purego | 33.05 (1.73×) | 22.91 (1.20×) | 5,871 | 3,900 | no |
| ML-DSA-44 | arm64 | default | 30.22 (1.13×) | 20.94 (0.78×) | 3,811 | 3,900 | yes |
| ML-DSA-44 | arm64 | purego | 34.70 (1.32×) | 24.04 (0.92×) | 4,463 | 3,900 | no |
| ML-DSA-65 | amd64 | default | 17.67 (0.94×) | 13.38 (0.71×) | 5,261 | 6,100 | yes |
| ML-DSA-65 | amd64 | purego | 34.08 (1.79×) | 25.15 (1.32×) | 10,067 | 6,100 | no |
| ML-DSA-65 | arm64 | default | 29.64 (1.11×) | 21.87 (0.82×) | 6,227 | 6,100 | no |
| ML-DSA-65 | arm64 | purego | 30.28 (1.15×) | 22.34 (0.85×) | 6,487 | 6,100 | no |
| ML-DSA-87 | amd64 | default | 21.10 (1.12×) | 13.10 (0.69×) | 8,406 | 10,100 | yes |
| ML-DSA-87 | amd64 | purego | 38.21 (2.00×) | 22.71 (1.19×) | 15,047 | 10,100 | no |
| ML-DSA-87 | arm64 | default | 36.95 (1.38×) | 22.23 (0.83×) | 10,486 | 10,100 | no |
| ML-DSA-87 | arm64 | purego | 38.62 (1.47×) | 22.95 (0.87×) | 11,034 | 10,100 | no |
| SLH-DSA-SHA2-128s | amd64 | default | 2.64 (0.14×) | 2.64 (0.14×) | 18,615 | 111,000 (current) | yes |
| SLH-DSA-SHA2-128s | amd64 | purego | 15.17 (0.80×) | 15.17 (0.80×) | 110,427 | 111,000 (current) | yes |
| SLH-DSA-SHA2-128s | arm64 | default | 1.81 (0.07×) | 1.81 (0.07×) | 7,978 | 111,000 (current) | yes |
| SLH-DSA-SHA2-128s | arm64 | purego | 10.22 (0.39×) | 10.22 (0.39×) | 49,657 | 111,000 (current) | yes |
| SLH-DSA-SHA2-128f | amd64 | default | 4.02 (0.21×) | 4.02 (0.21×) | 51,303 | 195,000 (current) | yes |
| SLH-DSA-SHA2-128f | amd64 | purego | 22.72 (1.19×) | 22.72 (1.19×) | 296,640 | 195,000 (current) | no |
| SLH-DSA-SHA2-128f | arm64 | default | 2.52 (0.09×) | 2.52 (0.09×) | 22,734 | 195,000 (current) | yes |
| SLH-DSA-SHA2-128f | arm64 | purego | 14.77 (0.56×) | 14.77 (0.56×) | 136,974 | 195,000 (current) | yes |
| SLH-DSA-SHA2-192s | amd64 | default | 2.32 (0.12×) | 2.32 (0.12×) | 35,126 | 255,000 (current) | yes |
| SLH-DSA-SHA2-192s | amd64 | purego | 9.05 (0.47×) | 9.05 (0.47×) | 151,331 | 255,000 (current) | yes |
| SLH-DSA-SHA2-192s | arm64 | default | 1.33 (0.05×) | 1.33 (0.05×) | 14,194 | 255,000 (current) | yes |
| SLH-DSA-SHA2-192s | arm64 | purego | 6.03 (0.23×) | 6.03 (0.23×) | 71,510 | 255,000 (current) | yes |
| SLH-DSA-SHA2-192f | amd64 | default | 3.95 (0.21×) | 3.95 (0.21×) | 87,063 | 360,000 (current) | yes |
| SLH-DSA-SHA2-192f | amd64 | purego | 17.48 (0.92×) | 17.48 (0.92×) | 414,475 | 360,000 (current) | no |
| SLH-DSA-SHA2-192f | arm64 | default | 2.29 (0.09×) | 2.29 (0.09×) | 35,923 | 360,000 (current) | yes |
| SLH-DSA-SHA2-192f | arm64 | purego | 11.77 (0.45×) | 11.77 (0.45×) | 201,650 | 360,000 (current) | yes |
| SLH-DSA-SHA2-256s | amd64 | default | 1.88 (0.10×) | 1.88 (0.10×) | 46,556 | 420,000 (current) | yes |
| SLH-DSA-SHA2-256s | amd64 | purego | 7.94 (0.42×) | 7.94 (0.42×) | 212,926 | 420,000 (current) | yes |
| SLH-DSA-SHA2-256s | arm64 | default | 1.12 (0.04×) | 1.12 (0.04×) | 20,710 | 420,000 (current) | yes |
| SLH-DSA-SHA2-256s | arm64 | purego | 5.18 (0.20×) | 5.18 (0.20×) | 101,064 | 420,000 (current) | yes |
| SLH-DSA-SHA2-256f | amd64 | default | 2.58 (0.14×) | 2.58 (0.14×) | 88,226 | 540,000 (current) | yes |
| SLH-DSA-SHA2-256f | amd64 | purego | 12.07 (0.63×) | 12.07 (0.63×) | 427,380 | 540,000 (current) | yes |
| SLH-DSA-SHA2-256f | arm64 | default | 1.54 (0.06×) | 1.54 (0.06×) | 37,749 | 540,000 (current) | yes |
| SLH-DSA-SHA2-256f | arm64 | purego | 7.95 (0.30×) | 7.95 (0.30×) | 204,312 | 540,000 (current) | yes |

**Result: no, not for ML-DSA, and not for two SLH-DSA schemes.** Under `purego`:

- **ML-DSA at the recommended prices** reaches 1.20× / 1.32× / 1.19× `ecrecover` per gas on amd64 (ML-DSA-44 / 65 / 87), i.e. above parity and not merely above 0.8×, and 0.92× / 0.85× / 0.87× on arm64. The smallest integer prices meeting the rule are 5,871 / 10,067 / 15,047 on amd64 and 4,463 / 6,487 / 11,034 on arm64, against the recommended 3,900 / 6,100 / 10,100. At the *current* prices ML-DSA is 1.73× / 1.79× / 2.00× (amd64) and 1.32× / 1.15× / 1.47× (arm64).
- **SLH-DSA at the current prices:** SLH-DSA-SHA2-128f reaches 1.19× `ecrecover` on amd64 (needs 296,640 against 195,000) and SLH-DSA-SHA2-192f 0.92× (needs 414,475 against 360,000). SLH-DSA-SHA2-128s passes by the median (0.796×; needs 110,427 against 111,000), but in each single round the highest of its 40 cells is over 0.8× (0.81× / 1.02× / 0.81×; the cell that sets the median result is 0.81× / 0.79× / 0.81×), so this data does not settle it. The other three hold on amd64, and all six hold on arm64.
- **The same session's default arm64 build** also exceeds 0.8× at the recommended prices for ML-DSA-65 (0.82×) and ML-DSA-87 (0.83×); the other default rows hold. The arm64 `purego` rows for ML-DSA exceed the default rows by 0.03×–0.14× in each build's maximum (the two maxima may come from different cells), against a cell-wise ratio of 0.97×–1.15× (§10.3). With a fixed default-first order, one session and a laptop under load (average 4.7–14.4), this session cannot say how much of that difference is the tag.

The recommended prices and the gas constants are **not changed** by this comparison. They were derived for the default (assembly) build. For a node built with `-tags purego` (the official builds are not, §10.1) the rule of §5 would fail on the three-round medians for the three ML-DSA schemes (smallest integer `baseGas` 5,871 / 10,067 / 15,047 on amd64 and 4,463 / 6,487 / 11,034 on arm64, against the recommended 3,900 / 6,100 / 10,100) and, on amd64, for SLH-DSA-SHA2-128f (296,640 against 195,000) and SLH-DSA-SHA2-192f (414,475 against 360,000). SLH-DSA-SHA2-128s passes narrowly and the other three SLH-DSA sets pass on the medians. Whether to price for that build is a decision for the maintainers.

### 10.5 Time estimate at 25M and 50M gas, `purego`

As in §6 (a block spent entirely on the sampled input with the highest ns/gas; an estimate, not a bound), with the `purego` builds of this session:

| Algorithm | CPU | Current price: 25M / 50M | Recommended price: 25M / 50M |
|---|---|---:|---:|
| ML-DSA-44 | amd64 | 0.83 s / 1.65 s | 0.57 s / 1.15 s |
| ML-DSA-44 | arm64 | 0.87 s / 1.73 s | 0.60 s / 1.20 s |
| ML-DSA-65 | amd64 | 0.85 s / 1.70 s | 0.63 s / 1.26 s |
| ML-DSA-65 | arm64 | 0.76 s / 1.51 s | 0.56 s / 1.12 s |
| ML-DSA-87 | amd64 | 0.96 s / 1.91 s | 0.57 s / 1.14 s |
| ML-DSA-87 | arm64 | 0.97 s / 1.93 s | 0.57 s / 1.15 s |
| SLH-DSA-SHA2-128s | amd64 | 0.38 s / 0.76 s | 0.38 s / 0.76 s |
| SLH-DSA-SHA2-128s | arm64 | 0.26 s / 0.51 s | 0.26 s / 0.51 s |
| SLH-DSA-SHA2-128f | amd64 | 0.57 s / 1.14 s | 0.57 s / 1.14 s |
| SLH-DSA-SHA2-128f | arm64 | 0.37 s / 0.74 s | 0.37 s / 0.74 s |
| SLH-DSA-SHA2-192s | amd64 | 0.23 s / 0.45 s | 0.23 s / 0.45 s |
| SLH-DSA-SHA2-192s | arm64 | 0.15 s / 0.30 s | 0.15 s / 0.30 s |
| SLH-DSA-SHA2-192f | amd64 | 0.44 s / 0.87 s | 0.44 s / 0.87 s |
| SLH-DSA-SHA2-192f | arm64 | 0.29 s / 0.59 s | 0.29 s / 0.59 s |
| SLH-DSA-SHA2-256s | amd64 | 0.20 s / 0.40 s | 0.20 s / 0.40 s |
| SLH-DSA-SHA2-256s | arm64 | 0.13 s / 0.26 s | 0.13 s / 0.26 s |
| SLH-DSA-SHA2-256f | amd64 | 0.30 s / 0.60 s | 0.30 s / 0.60 s |
| SLH-DSA-SHA2-256f | arm64 | 0.20 s / 0.40 s | 0.20 s / 0.40 s |

On amd64 the highest `purego` estimate at the current prices is ML-DSA-87 (0.96 s / 1.91 s); the highest SLH-DSA one is SLH-DSA-SHA2-128f (0.57 s / 1.14 s), which already exceeds `ecrecover` parity (§10.4). With the recommended ML-DSA prices ML-DSA-87 takes 0.57 s / 1.14 s, inside the 2.5-second interval but 1.19× what the same gas spent on `ecrecover` takes.
