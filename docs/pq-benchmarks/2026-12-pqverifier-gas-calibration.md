# PQVerifier (`0x64000B`) Gas Calibration Report: amd64 (with and without SHA-NI) and arm64

- **Report Date:** 2026-12-21 (UTC)
- **Issue:** [#5118](https://github.com/iotexproject/iotex-core/issues/5118) (calibrate the IIP-64 §3.4 gas schedule)
- **Evaluated Baseline:** `iotex-core` `master` at `343fe7854` (the `PQVerifier` precompile from [#5111](https://github.com/iotexproject/iotex-core/pull/5111), behind `ToBeEnabled`), plus the ns/gas benchmarks of [#5128](https://github.com/iotexproject/iotex-core/pull/5128) (not yet merged; applied locally) and the benchmarks added alongside this report
- **Authoritative Mainnet Baseline:** **2.5-second block interval**; block gas limits of **25M** (Wake) and **50M** (Tsunami)
- **Scope:** measurement and recommendation only. No consensus code, no gas constant and no on-chain behavior is changed by this report or its PR.

---

## 1. Summary

- **ML-DSA is under-priced relative to `ecrecover`; SLH-DSA-SHA2 is over-priced on every CPU class measured.** Against `ecrecover` (3,000 gas, measured in the same run on the same CPU), the current ML-DSA schedule costs up to **1.35×** more time per gas (ML-DSA-87, 32 B, arm64) and up to **1.10×** on amd64. All six SLH-DSA-SHA2 variants cost at most **0.58×** `ecrecover` per gas, even on amd64 without SHA-NI.
- **Recommended change (ML-DSA only):** `baseGas` 2,700 → **3,900** (ML-DSA-44), 4,500 → **6,300** (ML-DSA-65), 6,000 → **10,200** (ML-DSA-87); the per-word charge (6 gas per 32-byte word) stays. SLH-DSA-SHA2 `baseGas` values are **kept as they are**: they could be lowered by 1.7–5× on this data, but the no-SHA-NI row is a simulation (see §8), so lowering them should wait for a measurement on real SHA-NI-less hardware.
- **Worst-case block time (all gas spent on verifications, single thread):** under the **current** schedule the worst case is **0.89 s at 25M gas** and **1.79 s at 50M gas** (ML-DSA-87, arm64); under the **recommended** schedule it is **0.53 s at 25M** and **1.05 s at 50M**, i.e. at most 0.8× the time that the same gas spent on `ecrecover` would take. Both are inside the 2.5-second block interval, but the current 50M worst case consumes about 72% of it before any other block work.
- **SHA-NI matters only for SLH-DSA-SHA2**, where switching it off made verification **2.2–2.9× slower**. ML-DSA and SLH-DSA-SHAKE use Keccak and are unaffected.
- **Malformed frames are cheap to reject** (0.15–0.5 µs, independent of payload size) and carry no DoS risk at the current 2,700-gas `PQVerifierMalformedInputGas`.

## 2. Hardware, Method and Scope

### 2.1 CPU classes

| Class | CPU | Cores used | SHA-256 acceleration | OS / toolchain | Host state |
|---|---|---|---|---|---|
| amd64 + SHA-NI | AMD Ryzen 5 3600 (Zen 2), 6 cores / 12 threads, up to 4.2 GHz | 1 logical CPU, `GOMAXPROCS=1`, `nice -n 19` | `sha_ni` + `AVX2` | Linux, Go 1.26.12, `cgo` build | shared host, load average ≈1.3–2.7 on 12 threads (other services running) |
| amd64, SHA-NI off | same machine, same pinned CPU | same | `GODEBUG=cpu.sha=off`: Go falls back to its `AVX2` SHA-256 path | same | same |
| arm64 | Apple M1 Pro, 8 performance + 2 efficiency cores | `-cpu 1` (`GOMAXPROCS=1`), not pinned | ARMv8 `FEAT_SHA256` | macOS, Go 1.26.0 | developer laptop, load average ≈5 on 10 cores |

`ML-DSA` and `SLH-DSA` verification is single-threaded; the EVM executes the transactions of a block serially, so single-core timing is the relevant quantity.

### 2.2 Method

- Every number is the **median of 5** runs of `-benchtime=200ms` (amd64) or `-benchtime=300ms` (arm64), `-cpu=1`. Fixtures are deterministic (`pqDeterministicSign`); signing is outside the timed region.
- `ns/gas` is `ns/op ÷ gas/op`, with `gas/op` the current `RequiredGas`. The `ecrecover` baseline is `0x01` priced at 3,000 gas, measured by the same binary in the same run, so every ratio below is taken **within one CPU class**.
- **Invalid-signature cases.** *Wrong msg*: a well-formed frame whose last message byte was flipped; every stage of verification runs and fails at the end, which is the worst-case rejection path (it costs the same as a valid signature). *Garbage sig*: an all-`0xFF` signature of the right length; this is the fast-fail candidate. ML-DSA rejects it before the expensive part (60–70% of the full cost, independent of message length); SLH-DSA has no early exit (full cost).
- **Malformed frames** are rejected by `Run` before any cryptography. *Length mismatch* and *wrong sig size* are the two checks performed last, after the whole frame has been walked, so they bound the parsing work; §7 lists the earlier rejections.
- The **context string** (0 to 255 bytes): a 255-byte context changes the cost of a 32-byte verification by −3% to +6% across all 9 schemes and 3 CPU classes (e.g. ML-DSA-65 80.0 µs vs 78.3 µs, SLH-DSA-SHA2-192s 519 µs vs 500 µs on amd64 + SHA-NI), i.e. within the noise of this setup. No separate context charge is needed.

### 2.3 Is the `GODEBUG` simulation of a CPU without SHA-NI valid?

Checked against the sources pinned by `go.mod` (`github.com/cloudflare/circl v1.6.5`, Go 1.26) and then measured.

- circl's SLH-DSA-SHA2 does **not** carry its own SHA-2 code: `sign/slhdsa` imports the standard library `crypto/sha256` (used for `F` and `PRF` in every parameter set, and for all functions when n = 16) and `crypto/sha512` (used for `H`, `T_l`, `H_msg` when n = 24 or 32). The standard library's `crypto/internal/fips140/sha256` dispatches on amd64 as SHA-NI, else AVX2, else generic; `GODEBUG=cpu.sha=off` clears `internal/cpu.X86.HasSHA`, which selects the AVX2 path. That is the same instruction path a Xeon without SHA-NI (such as Cascade Lake, which has AVX2 and AVX-512 but no SHA extensions) takes. `crypto/sha512` has no SHA-NI path on amd64 (AVX2 only), so it is unaffected by the switch.
- ML-DSA (circl's `internal/sha3`) and SLH-DSA-SHAKE (`golang.org/x/crypto/sha3`) use Keccak (`SHAKE256`), which no SHA-2 instruction accelerates; the switch cannot change their timing.
- **Measured on the amd64 machine:** with the switch off, SLH-DSA-SHA2 verification became **2.16–2.87× slower** (table below) while ML-DSA changed by ≤2% (noise), and pkg/pqcrypto's SLH-DSA-SHAKE-192s verified in 1.27 ms vs 1.24 ms, i.e. no change. The simulation therefore takes effect and acts only where it should. (The binary prints `GODEBUG sys/cpu: unknown cpu feature "sha"` at start-up; that message comes from `golang.org/x/sys/cpu`, which has no such option, and is unrelated to the standard library's switch, which did apply.)

| Algorithm (32 B, valid) | amd64 + SHA-NI (µs) | amd64, SHA-NI off (µs) | Slowdown | arm64 (µs) |
|---|---:|---:|---:|---:|
| ML-DSA-44 | 47.3 | 47.5 | 1.00× | 80.6 |
| ML-DSA-65 | 78.3 | 80.1 | 1.02× | 129.9 |
| ML-DSA-87 | 126.1 | 127.1 | 1.01× | 214.8 |
| SLH-DSA-SHA2-128s | 248.8 | 707.3 | 2.84× | 153.8 |
| SLH-DSA-SHA2-128f | 760.7 | 2,185.2 | 2.87× | 466.3 |
| SLH-DSA-SHA2-192s | 500.3 | 1,080.4 | 2.16× | 284.1 |
| SLH-DSA-SHA2-192f | 1,270.1 | 3,116.1 | 2.45× | 755.5 |
| SLH-DSA-SHA2-256s | 693.8 | 1,593.3 | 2.30× | 415.6 |
| SLH-DSA-SHA2-256f | 1,287.9 | 3,257.0 | 2.53× | 781.0 |

### 2.4 Benchmark coverage

[#5128](https://github.com/iotexproject/iotex-core/pull/5128) adds `pqverifier_bench_test.go` in `action/protocol/execution/evm`: the `ecrecover` baseline, and `PQVerifier` `Run` for all 9 active algorithms with a **valid** signature at **32 B** (`BenchmarkPQVerifierShortMsg`) and **64 KiB** (`BenchmarkPQVerifierMaxMsg`), both with the 16-byte test context, reporting `gas/op` and `ns/gas`. This work only fills the gaps in the issue's list; it adds files and leaves that one untouched:

| Issue requirement | #5128 | This work |
|---|---|---|
| Precompile `Run`, 9 algorithms, valid, 32 B | yes | uses it |
| Precompile `Run`, valid, 64 KiB | yes | uses it |
| Precompile `Run`, valid, **1 KiB** | no | `BenchmarkPQVerifierCalibValid/*/1KiB` |
| Context string (**255 bytes**) | no | `BenchmarkPQVerifierCalibValid/*/32B-ctx255` |
| **Invalid** signatures (worst-case rejection, fast-fail), all sizes | no | `BenchmarkPQVerifierCalibInvalid` |
| **Malformed framing** | no | `BenchmarkPQVerifierCalibMalformed` |
| Verifier alone (parse and `Run` overhead) | no | `BenchmarkPQVerifierCalibVerifyOnly`, `...CalibRequiredGas` |
| `pkg/pqcrypto` `Verify` directly | no | `BenchmarkVerifyCalib` (`pkg/pqcrypto/calib_bench_test.go`) |

`pkg/pqcrypto` implements only ML-DSA-65, SLH-DSA-SHA2-192s and SLH-DSA-SHAKE-192s (the last one is reserved, not active, in the precompile; it is reported only as a Keccak-based SLH-DSA data point); the other six schemes call circl directly from the precompile and are covered by `...CalibVerifyOnly`. The precompile's active table is the 3 ML-DSA sets plus the 6 SLH-DSA-**SHA2** sets; the SHAKE variants named in the issue background are disallowed (`0x0020`–`0x0025`).

The valid 32 B and 64 KiB cells of §4 come from #5128's benchmarks, run from a local, uncommitted copy of its file; all other cells come from this work's benchmarks.

---

## 3. `ecrecover` Baseline

| CPU class | ecrecover (µs) | ns/gas (÷3,000) | 25M gas of ecrecover (s) | 50M gas of ecrecover (s) |
|---|---:|---:|---:|---:|
| amd64 + SHA-NI | 57.5 | 19.18 | 0.48 | 0.96 |
| amd64, SHA-NI off (`GODEBUG=cpu.sha=off`) | 58.4 | 19.48 | 0.49 | 0.97 |
| arm64 (Apple M1 Pro) | 79.3 | 26.42 | 0.66 | 1.32 |

At 25M gas the whole block is 8,333 `ecrecover` calls: about half a second on either amd64 class and two thirds of a second on the arm64 laptop.

## 4. Measured Latency

Median of 5 runs, single core. Gas is the **current** schedule (`baseGas + 6 × ⌈msgLen/32⌉`). *Valid ns/gas* is to be compared with the `ecrecover` ns/gas of §3 for the same CPU class.

### 4.1 amd64 + SHA-NI (AMD Ryzen 5 3600)

| Algorithm | Msg | Valid (µs) | Invalid, wrong msg (µs) | Invalid, garbage sig (µs) | Malformed, length mismatch (ns) | Malformed, wrong sig size (ns) | Gas (current) | Valid ns/gas |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | 32B | 47.3 | 47.0 | 28.8 | 405 | 478 | 2,706 | 17.50 |
| ML-DSA-44 | 1KiB | 50.1 | 51.0 | 29.2 | 400 | 474 | 2,892 | 17.33 |
| ML-DSA-44 | 64KiB | 210.3 | 210.7 | 28.4 | 409 | 475 | 14,988 | 14.03 |
| ML-DSA-65 | 32B | 78.3 | 77.8 | 51.6 | 404 | 474 | 4,506 | 17.37 |
| ML-DSA-65 | 1KiB | 81.7 | 79.8 | 52.2 | 406 | 474 | 4,692 | 17.42 |
| ML-DSA-65 | 64KiB | 245.3 | 241.4 | 52.7 | 401 | 471 | 16,788 | 14.61 |
| ML-DSA-87 | 32B | 126.1 | 126.0 | 88.1 | 401 | 470 | 6,006 | 21.00 |
| ML-DSA-87 | 1KiB | 131.0 | 127.4 | 87.2 | 413 | 480 | 6,192 | 21.15 |
| ML-DSA-87 | 64KiB | 291.0 | 290.0 | 86.4 | 409 | 473 | 18,288 | 15.91 |
| SLH-DSA-SHA2-128s | 32B | 248.8 | 284.3 | 254.6 | 406 | 478 | 111,006 | 2.24 |
| SLH-DSA-SHA2-128s | 1KiB | 258.2 | 264.9 | 264.3 | 399 | 476 | 111,192 | 2.32 |
| SLH-DSA-SHA2-128s | 64KiB | 324.3 | 309.6 | 312.1 | 405 | 477 | 123,288 | 2.63 |
| SLH-DSA-SHA2-128f | 32B | 760.7 | 735.8 | 754.4 | 410 | 478 | 195,006 | 3.90 |
| SLH-DSA-SHA2-128f | 1KiB | 766.8 | 763.0 | 759.7 | 404 | 485 | 195,192 | 3.93 |
| SLH-DSA-SHA2-128f | 64KiB | 833.3 | 792.8 | 819.7 | 406 | 483 | 207,288 | 4.02 |
| SLH-DSA-SHA2-192s | 32B | 500.3 | 529.4 | 546.1 | 408 | 479 | 255,006 | 1.96 |
| SLH-DSA-SHA2-192s | 1KiB | 524.7 | 521.3 | 527.9 | 407 | 480 | 255,192 | 2.06 |
| SLH-DSA-SHA2-192s | 64KiB | 638.6 | 634.5 | 624.5 | 400 | 487 | 267,288 | 2.39 |
| SLH-DSA-SHA2-192f | 32B | 1,270.1 | 1,293.8 | 1,314.6 | 410 | 483 | 360,006 | 3.53 |
| SLH-DSA-SHA2-192f | 1KiB | 1,285.9 | 1,287.1 | 1,324.5 | 400 | 482 | 360,192 | 3.57 |
| SLH-DSA-SHA2-192f | 64KiB | 1,401.0 | 1,428.5 | 1,434.2 | 409 | 478 | 372,288 | 3.76 |
| SLH-DSA-SHA2-256s | 32B | 693.8 | 692.6 | 692.1 | 412 | 482 | 420,006 | 1.65 |
| SLH-DSA-SHA2-256s | 1KiB | 717.4 | 692.0 | 708.5 | 406 | 481 | 420,192 | 1.71 |
| SLH-DSA-SHA2-256s | 64KiB | 822.8 | 809.1 | 780.2 | 408 | 479 | 432,288 | 1.90 |
| SLH-DSA-SHA2-256f | 32B | 1,287.9 | 1,304.5 | 1,295.0 | 408 | 481 | 540,006 | 2.39 |
| SLH-DSA-SHA2-256f | 1KiB | 1,280.7 | 1,303.1 | 1,341.9 | 409 | 482 | 540,192 | 2.37 |
| SLH-DSA-SHA2-256f | 64KiB | 1,435.5 | 1,407.1 | 1,399.8 | 402 | 480 | 552,288 | 2.60 |

### 4.2 amd64, SHA-NI off (`GODEBUG=cpu.sha=off`, same CPU)

| Algorithm | Msg | Valid (µs) | Invalid, wrong msg (µs) | Invalid, garbage sig (µs) | Malformed, length mismatch (ns) | Malformed, wrong sig size (ns) | Gas (current) | Valid ns/gas |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | 32B | 47.5 | 47.6 | 28.9 | 409 | 472 | 2,706 | 17.55 |
| ML-DSA-44 | 1KiB | 50.3 | 50.5 | 28.8 | 402 | 484 | 2,892 | 17.38 |
| ML-DSA-44 | 64KiB | 210.3 | 211.6 | 28.7 | 411 | 472 | 14,988 | 14.03 |
| ML-DSA-65 | 32B | 80.1 | 78.6 | 51.8 | 403 | 485 | 4,506 | 17.78 |
| ML-DSA-65 | 1KiB | 81.3 | 79.8 | 51.2 | 407 | 474 | 4,692 | 17.33 |
| ML-DSA-65 | 64KiB | 242.5 | 241.2 | 52.6 | 408 | 476 | 16,788 | 14.45 |
| ML-DSA-87 | 32B | 127.1 | 126.1 | 87.1 | 404 | 480 | 6,006 | 21.16 |
| ML-DSA-87 | 1KiB | 130.6 | 128.5 | 87.6 | 404 | 478 | 6,192 | 21.09 |
| ML-DSA-87 | 64KiB | 290.2 | 290.7 | 87.6 | 420 | 503 | 18,288 | 15.87 |
| SLH-DSA-SHA2-128s | 32B | 707.3 | 793.7 | 715.8 | 412 | 482 | 111,006 | 6.37 |
| SLH-DSA-SHA2-128s | 1KiB | 728.4 | 739.7 | 740.5 | 409 | 478 | 111,192 | 6.55 |
| SLH-DSA-SHA2-128s | 64KiB | 911.1 | 881.3 | 884.4 | 403 | 473 | 123,288 | 7.39 |
| SLH-DSA-SHA2-128f | 32B | 2,185.2 | 2,108.6 | 2,144.8 | 414 | 483 | 195,006 | 11.21 |
| SLH-DSA-SHA2-128f | 1KiB | 2,182.4 | 2,164.1 | 2,137.6 | 408 | 484 | 195,192 | 11.18 |
| SLH-DSA-SHA2-128f | 64KiB | 2,332.6 | 2,226.8 | 2,350.4 | 411 | 485 | 207,288 | 11.25 |
| SLH-DSA-SHA2-192s | 32B | 1,080.4 | 1,145.7 | 1,173.1 | 410 | 482 | 255,006 | 4.24 |
| SLH-DSA-SHA2-192s | 1KiB | 1,110.2 | 1,106.1 | 1,128.1 | 413 | 486 | 255,192 | 4.35 |
| SLH-DSA-SHA2-192s | 64KiB | 1,205.6 | 1,246.5 | 1,218.2 | 413 | 482 | 267,288 | 4.51 |
| SLH-DSA-SHA2-192f | 32B | 3,116.1 | 3,124.5 | 3,202.7 | 408 | 479 | 360,006 | 8.66 |
| SLH-DSA-SHA2-192f | 1KiB | 3,211.9 | 3,108.8 | 3,223.1 | 419 | 496 | 360,192 | 8.92 |
| SLH-DSA-SHA2-192f | 64KiB | 3,237.2 | 3,356.7 | 3,272.5 | 409 | 476 | 372,288 | 8.70 |
| SLH-DSA-SHA2-256s | 32B | 1,593.3 | 1,585.6 | 1,581.8 | 411 | 482 | 420,006 | 3.79 |
| SLH-DSA-SHA2-256s | 1KiB | 1,652.8 | 1,579.7 | 1,613.4 | 410 | 480 | 420,192 | 3.93 |
| SLH-DSA-SHA2-256s | 64KiB | 1,729.6 | 1,689.8 | 1,621.7 | 403 | 480 | 432,288 | 4.00 |
| SLH-DSA-SHA2-256f | 32B | 3,257.0 | 3,205.3 | 3,185.2 | 406 | 490 | 540,006 | 6.03 |
| SLH-DSA-SHA2-256f | 1KiB | 3,177.0 | 3,199.0 | 3,391.9 | 405 | 482 | 540,192 | 5.88 |
| SLH-DSA-SHA2-256f | 64KiB | 3,436.7 | 3,288.8 | 3,256.7 | 410 | 482 | 552,288 | 6.22 |

### 4.3 arm64 (Apple M1 Pro)

| Algorithm | Msg | Valid (µs) | Invalid, wrong msg (µs) | Invalid, garbage sig (µs) | Malformed, length mismatch (ns) | Malformed, wrong sig size (ns) | Gas (current) | Valid ns/gas |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | 32B | 80.6 | 80.5 | 47.2 | 216 | 262 | 2,706 | 29.78 |
| ML-DSA-44 | 1KiB | 83.2 | 85.1 | 46.6 | 225 | 268 | 2,892 | 28.75 |
| ML-DSA-44 | 64KiB | 245.9 | 245.1 | 47.0 | 229 | 274 | 14,988 | 16.41 |
| ML-DSA-65 | 32B | 129.9 | 130.1 | 87.0 | 221 | 265 | 4,506 | 28.82 |
| ML-DSA-65 | 1KiB | 130.6 | 136.9 | 85.8 | 220 | 263 | 4,692 | 27.83 |
| ML-DSA-65 | 64KiB | 293.3 | 294.0 | 83.7 | 216 | 261 | 16,788 | 17.47 |
| ML-DSA-87 | 32B | 214.8 | 212.8 | 153.2 | 220 | 261 | 6,006 | 35.76 |
| ML-DSA-87 | 1KiB | 215.5 | 214.7 | 151.2 | 216 | 257 | 6,192 | 34.80 |
| ML-DSA-87 | 64KiB | 383.0 | 382.4 | 151.4 | 217 | 252 | 18,288 | 20.94 |
| SLH-DSA-SHA2-128s | 32B | 153.8 | 172.5 | 158.0 | 217 | 274 | 111,006 | 1.39 |
| SLH-DSA-SHA2-128s | 1KiB | 160.0 | 163.2 | 162.2 | 228 | 279 | 111,192 | 1.44 |
| SLH-DSA-SHA2-128s | 64KiB | 208.4 | 200.6 | 203.6 | 238 | 263 | 123,288 | 1.69 |
| SLH-DSA-SHA2-128f | 32B | 466.3 | 449.3 | 456.2 | 224 | 265 | 195,006 | 2.39 |
| SLH-DSA-SHA2-128f | 1KiB | 470.6 | 463.8 | 474.9 | 218 | 265 | 195,192 | 2.41 |
| SLH-DSA-SHA2-128f | 64KiB | 515.5 | 519.5 | 524.4 | 220 | 265 | 207,288 | 2.49 |
| SLH-DSA-SHA2-192s | 32B | 284.1 | 307.2 | 306.3 | 218 | 277 | 255,006 | 1.11 |
| SLH-DSA-SHA2-192s | 1KiB | 292.2 | 298.2 | 298.0 | 223 | 297 | 255,192 | 1.15 |
| SLH-DSA-SHA2-192s | 64KiB | 351.3 | 358.6 | 359.0 | 236 | 263 | 267,288 | 1.31 |
| SLH-DSA-SHA2-192f | 32B | 755.5 | 750.6 | 758.4 | 220 | 261 | 360,006 | 2.10 |
| SLH-DSA-SHA2-192f | 1KiB | 752.9 | 758.3 | 770.7 | 220 | 268 | 360,192 | 2.09 |
| SLH-DSA-SHA2-192f | 64KiB | 835.1 | 818.0 | 809.5 | 229 | 269 | 372,288 | 2.24 |
| SLH-DSA-SHA2-256s | 32B | 415.6 | 403.2 | 405.8 | 224 | 297 | 420,006 | 0.99 |
| SLH-DSA-SHA2-256s | 1KiB | 424.9 | 404.1 | 422.8 | 246 | 301 | 420,192 | 1.01 |
| SLH-DSA-SHA2-256s | 64KiB | 482.4 | 466.7 | 458.3 | 226 | 274 | 432,288 | 1.12 |
| SLH-DSA-SHA2-256f | 32B | 781.0 | 763.9 | 761.6 | 237 | 278 | 540,006 | 1.45 |
| SLH-DSA-SHA2-256f | 1KiB | 850.0 | 775.3 | 816.0 | 217 | 259 | 540,192 | 1.57 |
| SLH-DSA-SHA2-256f | 64KiB | 843.7 | 825.1 | 828.8 | 215 | 258 | 552,288 | 1.53 |

### 4.4 Findings from the tables

1. **Cost is flat in message length for small messages.** From 32 B to 1 KiB every scheme moves by ≤4% on amd64 (≤9% on the noisier arm64 row); the message-dependent part only shows at 64 KiB (ML-DSA: +163–167 µs on amd64, ≈2.5 ns/byte; SLH-DSA: +70–205 µs).
2. **Invalid signatures cost the same as valid ones, within ±14%.** The worst-case rejection path (*wrong msg*) runs the whole verification. The differences go both ways and are largest for SLH-DSA-SHA2-128s (wrong msg 12–14% slower than the valid fixture on all three CPU classes at 32 B), consistent with the digest-dependent length of the WOTS+ chain completions in SLH-DSA verification; the maximum-of-three rule of §5 absorbs it.
3. **ML-DSA has a real fast-fail path** for malformed signature bytes (*garbage sig*: 29 µs vs 47 µs for ML-DSA-44 on amd64); an attacker who wants maximum cost per gas will use a well-formed but wrong signature, so pricing is set by the full path.
4. **SLH-DSA has no fast-fail path**: a garbage signature costs the same as a valid one.
5. **Malformed frames cost 0.4–0.5 µs on amd64 (0.2–0.3 µs on arm64) at every size**, including 64 KiB messages and the largest signatures; `RequiredGas` (which parses the frame as well) costs 76 ns on amd64.
6. **Run-to-run and binary-to-binary variance is about ±5–10%**: `pkg/pqcrypto`'s ML-DSA-65 verified in 71 µs in its own (pure-Go cross-compiled) test binary versus 78 µs through the precompile in the `evm` test binary on the same pinned CPU; `...CalibVerifyOnly` and the `Run` path agree within about 5% in the same binary, so the precompile's framing overhead is negligible.

---

## 5. Gas Recommendation

Rule used: for every scheme, every message length measured (32 B, 1 KiB, 64 KiB), every CPU class, and the slower of {valid, wrong msg, garbage sig}, the time per gas must be at most **0.8×** that of `ecrecover` measured on the same CPU class (25% headroom for hardware that is slower than what was measured), with the per-word charge unchanged. Solving that for `baseGas` gives:

| Algorithm | Current `baseGas` | Min `baseGas` at ecrecover parity (worst platform) | Min `baseGas` with 25% headroom (worst platform) | Min with 25% headroom, amd64 only | Recommended `baseGas` |
|---|---:|---:|---:|---:|---:|
| ML-DSA-44 | 2,700 | 3,044 | 3,834 | 3,131 | 3,900 |
| ML-DSA-65 | 4,500 | 4,989 | 6,285 | 5,134 | 6,300 |
| ML-DSA-87 | 6,000 | 8,122 | 10,154 | 8,343 | 10,200 |
| SLH-DSA-SHA2-128s | 111,000 | 40,742 | 50,929 | 50,929 | 111,000 (unchanged) |
| SLH-DSA-SHA2-128f | 195,000 | 112,190 | 140,239 | 140,239 | 195,000 (unchanged) |
| SLH-DSA-SHA2-192s | 255,000 | 60,224 | 75,282 | 75,282 | 255,000 (unchanged) |
| SLH-DSA-SHA2-192f | 360,000 | 165,289 | 206,659 | 206,659 | 360,000 (unchanged) |
| SLH-DSA-SHA2-256s | 420,000 | 84,666 | 105,881 | 105,881 | 420,000 (unchanged) |
| SLH-DSA-SHA2-256f | 540,000 | 173,960 | 217,497 | 217,497 | 540,000 (unchanged) |

"At ecrecover parity" means the verification costs exactly as much time per gas as `ecrecover`; the 25%-headroom column is the smallest `baseGas` meeting the 0.8× rule; "amd64 only" drops the arm64 row (the arm64 ratio is what pushes the ML-DSA numbers up, because `ecrecover` is relatively cheaper there). Recommended values are the 25%-headroom minimum rounded up to the next 100.

**Proposed IIP-64 §3.4 formulas** (`gas = baseGas + 6 × ⌈msgLen / 32⌉`; frame size and context length need no separate charge):

| Algorithm | Current `baseGas` | Recommended `baseGas` |
|---|---:|---:|
| ML-DSA-44 | 2,700 | **3,900** |
| ML-DSA-65 | 4,500 | **6,300** |
| ML-DSA-87 | 6,000 | **10,200** |
| SLH-DSA-SHA2-128s | 111,000 | 111,000 (unchanged) |
| SLH-DSA-SHA2-128f | 195,000 | 195,000 (unchanged) |
| SLH-DSA-SHA2-192s | 255,000 | 255,000 (unchanged) |
| SLH-DSA-SHA2-192f | 360,000 | 360,000 (unchanged) |
| SLH-DSA-SHA2-256s | 420,000 | 420,000 (unchanged) |
| SLH-DSA-SHA2-256f | 540,000 | 540,000 (unchanged) |

**Per-word charge (6 gas per 32-byte word).** The marginal cost of one extra message word, expressed in gas at `ecrecover` parity (gas per word, from the 32 B → 64 KiB difference), is:

| Algorithm | amd64 + SHA-NI | amd64, SHA-NI off | arm64 |
|---|---:|---:|---:|
| ML-DSA-44 | 4.2 | 4.1 | 3.1 |
| ML-DSA-65 | 4.3 | 4.1 | 3.0 |
| ML-DSA-87 | 4.2 | 4.1 | 3.1 |
| SLH-DSA-SHA2-128s | 1.0 | 2.9 | 0.7 |
| SLH-DSA-SHA2-128f | 1.8 | 4.1 | 1.1 |
| SLH-DSA-SHA2-192s | 2.4 | 1.8 | 1.0 |
| SLH-DSA-SHA2-192f | 3.0 | 3.9 | 1.4 |
| SLH-DSA-SHA2-256s | 3.3 | 3.4 | 1.2 |
| SLH-DSA-SHA2-256f | 3.3 | 4.5 | 1.2 |

It is at most 4.5 gas per word everywhere, so 6 gas per word keeps at least 1.3× headroom on the marginal cost and no change is recommended. (The tightest cell is SLH-DSA-SHA2-256f without SHA-NI at 4.5; that scheme's `baseGas` is far above its floor, so its total price is not close to the limit. If SLH-DSA `baseGas` values are ever lowered, revisit this column first.)

**On lowering SLH-DSA.** The "min at parity" column shows the current SLH-DSA prices are 1.7–5.0× above the time-per-gas parity floor on this data. They are not recommended for change yet because (a) the no-SHA-NI class here is a Zen 2 core at up to 4.2 GHz with SHA-NI turned off, not a Xeon; a 2.8 GHz Cascade Lake core measured by [#5113](https://github.com/iotexproject/iotex-core/pull/5113) reports 1.48 ms for SLH-DSA-SHA2-192s verification versus 1.08 ms measured here, a 37% difference in absolute time (the ratio to `ecrecover` may absorb part of it, but that was not measured); (b) price also deters spam and bounds calldata cost, which this report does not model; (c) lowering a price is not urgent, raising one that is too low is.

## 6. Worst-Case Block Execution Time

The bound: a block whose entire gas limit is spent on `0x64000B` verifications of one scheme at the message length that is cheapest per gas, executed back to back on one core: `time = gasLimit × (worst ns/gas)`. It ignores the transaction intrinsic gas, calldata gas and EVM overhead of the calls (all of which make the real worst case smaller) and ignores the rest of block processing. The worst `ns/gas` is the maximum over the three message lengths and over valid, wrong-msg and garbage-sig inputs. Compare with the **2.5-second** block interval and with the same gas spent on `ecrecover` (§3: 0.48 s / 0.96 s on amd64, 0.66 s / 1.32 s on arm64).

| Algorithm | CPU class | Current: worst ns/gas | Current: 25M (s) | Current: 50M (s) | Recommended: worst ns/gas | Recommended: 25M (s) | Recommended: 50M (s) |
|---|---|---:|---:|---:|---:|---:|---:|
| ML-DSA-44 | amd64 + SHA-NI | 17.63 (1KiB) | 0.44 | 0.88 | 13.02 (64KiB) | 0.33 | 0.65 |
| ML-DSA-44 | amd64, SHA-NI off | 17.59 (32B) | 0.44 | 0.88 | 13.07 (64KiB) | 0.33 | 0.65 |
| ML-DSA-44 | arm64 | 29.78 (32B) | 0.74 | 1.49 | 20.80 (1KiB) | 0.52 | 1.04 |
| ML-DSA-65 | amd64 + SHA-NI | 17.42 (1KiB) | 0.44 | 0.87 | 13.20 (64KiB) | 0.33 | 0.66 |
| ML-DSA-65 | amd64, SHA-NI off | 17.78 (32B) | 0.44 | 0.89 | 13.05 (64KiB) | 0.33 | 0.65 |
| ML-DSA-65 | arm64 | 29.18 (1KiB) | 0.73 | 1.46 | 21.09 (1KiB) | 0.53 | 1.05 |
| ML-DSA-87 | amd64 + SHA-NI | 21.15 (1KiB) | 0.53 | 1.06 | 12.94 (64KiB) | 0.32 | 0.65 |
| ML-DSA-87 | amd64, SHA-NI off | 21.16 (32B) | 0.53 | 1.06 | 12.93 (64KiB) | 0.32 | 0.65 |
| ML-DSA-87 | arm64 | 35.76 (32B) | 0.89 | 1.79 | 21.04 (32B) | 0.53 | 1.05 |
| SLH-DSA-SHA2-128s | amd64 + SHA-NI | 2.63 (64KiB) | 0.07 | 0.13 | 2.63 (64KiB) | 0.07 | 0.13 |
| SLH-DSA-SHA2-128s | amd64, SHA-NI off | 7.39 (64KiB) | 0.18 | 0.37 | 7.39 (64KiB) | 0.18 | 0.37 |
| SLH-DSA-SHA2-128s | arm64 | 1.69 (64KiB) | 0.04 | 0.08 | 1.69 (64KiB) | 0.04 | 0.08 |
| SLH-DSA-SHA2-128f | amd64 + SHA-NI | 4.02 (64KiB) | 0.10 | 0.20 | 4.02 (64KiB) | 0.10 | 0.20 |
| SLH-DSA-SHA2-128f | amd64, SHA-NI off | 11.34 (64KiB) | 0.28 | 0.57 | 11.34 (64KiB) | 0.28 | 0.57 |
| SLH-DSA-SHA2-128f | arm64 | 2.53 (64KiB) | 0.06 | 0.13 | 2.53 (64KiB) | 0.06 | 0.13 |
| SLH-DSA-SHA2-192s | amd64 + SHA-NI | 2.39 (64KiB) | 0.06 | 0.12 | 2.39 (64KiB) | 0.06 | 0.12 |
| SLH-DSA-SHA2-192s | amd64, SHA-NI off | 4.66 (64KiB) | 0.12 | 0.23 | 4.66 (64KiB) | 0.12 | 0.23 |
| SLH-DSA-SHA2-192s | arm64 | 1.34 (64KiB) | 0.03 | 0.07 | 1.34 (64KiB) | 0.03 | 0.07 |
| SLH-DSA-SHA2-192f | amd64 + SHA-NI | 3.85 (64KiB) | 0.10 | 0.19 | 3.85 (64KiB) | 0.10 | 0.19 |
| SLH-DSA-SHA2-192f | amd64, SHA-NI off | 9.02 (64KiB) | 0.23 | 0.45 | 9.02 (64KiB) | 0.23 | 0.45 |
| SLH-DSA-SHA2-192f | arm64 | 2.24 (64KiB) | 0.06 | 0.11 | 2.24 (64KiB) | 0.06 | 0.11 |
| SLH-DSA-SHA2-256s | amd64 + SHA-NI | 1.90 (64KiB) | 0.05 | 0.10 | 1.90 (64KiB) | 0.05 | 0.10 |
| SLH-DSA-SHA2-256s | amd64, SHA-NI off | 4.00 (64KiB) | 0.10 | 0.20 | 4.00 (64KiB) | 0.10 | 0.20 |
| SLH-DSA-SHA2-256s | arm64 | 1.12 (64KiB) | 0.03 | 0.06 | 1.12 (64KiB) | 0.03 | 0.06 |
| SLH-DSA-SHA2-256f | amd64 + SHA-NI | 2.60 (64KiB) | 0.06 | 0.13 | 2.60 (64KiB) | 0.06 | 0.13 |
| SLH-DSA-SHA2-256f | amd64, SHA-NI off | 6.28 (1KiB) | 0.16 | 0.31 | 6.28 (1KiB) | 0.16 | 0.31 |
| SLH-DSA-SHA2-256f | arm64 | 1.57 (1KiB) | 0.04 | 0.08 | 1.57 (1KiB) | 0.04 | 0.08 |

Highlights:

- **Current schedule:** the worst case is ML-DSA-87 on arm64 at 35.76 ns/gas: **0.89 s (25M) / 1.79 s (50M)**. On amd64 the worst case is ML-DSA-87 at 21.2 ns/gas (**0.53 s / 1.06 s**); ML-DSA-44 and ML-DSA-65 are at 17.4–17.8 ns/gas (0.44 s / 0.89 s). Every SLH-DSA-SHA2 variant stays below 0.3 s / 0.6 s on all three classes; the slowest per gas is SLH-DSA-SHA2-128f without SHA-NI at 11.3 ns/gas (0.28 s / 0.57 s).
- **Recommended schedule:** no cell exceeds 21.1 ns/gas, i.e. **0.53 s at 25M and 1.05 s at 50M** in the worst case (arm64), at most 0.8× the same gas spent on `ecrecover`.
- Under both schedules a block filled with verifications fits the 2.5-second interval on all three CPU classes. These are times on the CPUs measured: on a core 2× slower than the amd64 host the current ML-DSA-87 worst case at 50M (1.06 s) would be about 2.1 s, which leaves little of the 2.5-second interval, whereas the recommended schedule's 0.65 s would become about 1.3 s.
- **Malformed frames:** the cheapest way to burn gas on a rejection is 2,700 gas per call; 25M / 2,700 ≈ 9,300 rejected calls × ≤0.5 µs ≈ **5 ms**, negligible. Rejections of an actually *signed* but invalid frame are charged the full price, as in the table.

## 7. Malformed-Frame Rejection Costs

The earlier rejections, built on a 64 KiB ML-DSA-44 frame to show that rejection cost does not depend on the payload (the late-stage *length mismatch* and *wrong sig size* rejections are in §4):

| Rejection | amd64 + SHA-NI (ns) | amd64, SHA-NI off (ns) | arm64 (ns) |
|---|---:|---:|---:|
| input shorter than the 14-byte fixed part | 345 | 347 | 181 |
| version byte ≠ 0x02 | 381 | 379 | 198 |
| algorithm ID not active (0x0004) | 312 | 315 | 156 |
| ctxLen runs past the end of the frame | 397 | 399 | 215 |
| msgLen = 0 | 369 | 369 | 191 |
| msgLen = 65,537 | 392 | 393 | 208 |

`Run` returns an error for each of these, so the call fails and consumes the gas forwarded to it; `RequiredGas` returns 2,700 for them.

## 8. Limitations

- **The "no SHA-NI" class is a simulation.** It is the same Zen 2 core with Go's SHA-NI path disabled, not an older Xeon: clock speed, cache hierarchy, AVX-512 behavior and memory subsystem all differ. The AVX2 SHA-256 code path is the one a Cascade Lake-class Xeon runs, and the 2.2–2.9× slowdown is the measured effect of the instruction set alone, but absolute microsecond figures for that CPU class should not be read from this report. A rerun on real SHA-NI-less hardware is the way to close this.
- **Single core, single thread, no contention.** No concurrent verification, no cache pressure from a running node (state trie, p2p), no NUMA effects, no SMT contention (the pinned logical CPU's sibling was idle but the machine was running other services at load average 1.3–2.7).
- **No WAN, no consensus, no end-to-end block execution.** The report times the precompile (parse + verify + result copy) and a hypothetical block full of it; it does not run actual blocks, p2p propagation, or other work in the 2.5-second interval.
- **arm64 numbers come from a busy developer laptop** (load average ≈5 on 10 cores, an Apple M1 Pro, not the Graviton or newer Apple parts the issue suggests); they are medians of 5 runs and the `ecrecover` baseline was measured in the same run, but the arm64 row is the noisiest. It also determines the ML-DSA recommendation, which is why the amd64-only column is shown; on amd64 alone the ML-DSA minimums are 3,131 / 5,134 / 8,343.
- **Toolchain differences.** The amd64 binary was built with Go 1.26.12 (in a container, since the test binary needs `cgo` and cannot be cross-compiled without a C toolchain), the arm64 one with Go 1.26.0; both default build tags (assembly enabled). #5128 additionally compares `-tags purego`; that is not repeated here.
- **The ns/gas ratio uses `ecrecover` as the unit of value.** That makes the result relative: if `ecrecover` itself is mispriced on some CPU, so is every recommendation here. The 3,000-gas price is the mainnet constant being compared against.
- **Gas is not only CPU time.** State growth, calldata, and the economic spam-deterrence role of price are outside the scope.
- **Only verification is measured**, not signing, key generation or the public-key registry. Message lengths between the three measured points are interpolated linearly, which the measurements support (flat to 1 KiB, linear after).

## 9. Reproduction

```bash
# precompile-level (needs cgo on linux/amd64; includes the #5128 benchmarks once merged)
go test -run='^$' -bench=PQVerifier -benchtime=200ms -count=5 -cpu=1 ./action/protocol/execution/evm
# pkg/pqcrypto Verify (pure Go)
go test -run='^$' -bench=VerifyCalib -benchtime=200ms -count=5 -cpu=1 ./pkg/pqcrypto
# no-SHA-NI simulation on an amd64 host that has it
GODEBUG=cpu.sha=off go test -run='^$' -bench=PQVerifier -benchtime=200ms -count=5 -cpu=1 ./action/protocol/execution/evm
# smoke run (CI-safe, about 5 s)
go test -run='^$' -bench=. -benchtime=1x ./action/protocol/execution/evm ./pkg/pqcrypto
```

The `ecrecover` and valid-32 B / valid-64 KiB benchmarks (`BenchmarkPQVerifierBaselineEcrecover`, `...ShortMsg`, `...MaxMsg`) are #5128's; until it merges, the evm-package `-bench=PQVerifier` run contains only this work's `...Calib*` benchmarks and the `ns/gas` ratios need the baseline from that PR.
