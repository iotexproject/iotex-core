# IoTeX Post-Quantum Benchmarks & Stress-Test Reports

This directory records empirical performance, hardware, networking, gas, and storage measurements supporting the IoTeX Layer-1 post-quantum transition ([IIP-63](https://github.com/iotexproject/iips/blob/master/iip-63.md) through [IIP-67](https://github.com/iotexproject/iips/blob/master/iip-67.md)).

## Reporting Conventions

- **Authoritative Mainnet baseline:** IoTeX Mainnet produces blocks on a nominal **2.5-second interval** (`1,440` blocks/epoch = `1` hour; `34,560` blocks/day; `12,614,400` blocks/year) across **36 consensus delegates** (rotating **24 active block producers** per epoch, `17/24` quorum). When an experiment runs on a different test cadence, both the measured cadence and the 2.5-second Mainnet projection are stated explicitly.
- **Hardware transparency:** Every report states exact CPU microarchitecture, SHA/crypto instruction-set support (`SHA-NI`, `AVX2`, ARMv8 Crypto), vCPU allocation, and co-location caveats so readers know what is production-faithful and what is host-bounded.
- **Spec vs. prototype clarity:** Reports distinguish shipped `master` capabilities from prototype/experimental measurements and never imply Mainnet activation of ungated features.

## Reports

| Date | Report | Scope |
|---|---|---|
| 2026-12-14 | [2026-12-24node-wan-stress-test.md](./2026-12-24node-wan-stress-test.md) | 24-validator, 3-region US WAN end-to-end pure-hash consensus (`Stage 0/A -> Stage B -> Stage C`), cloud Xeon `SHA-NI` analysis, storage projections (2.5s Mainnet), experimental smart-account benchmarks, and production engineering findings |
