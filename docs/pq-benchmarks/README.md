# IoTeX Post-Quantum Benchmarks & Stress-Test Reports

This directory records empirical performance, hardware, networking, gas, and storage measurements supporting the IoTeX Layer-1 post-quantum transition (`Draft` [IIP-63](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-63.md) through [IIP-67](https://github.com/iotexproject/iips/blob/8dc24dae7bdc1eaf3e4287be3e89254a865bf85f/iip-67.md)).

## Reporting Conventions

- **Authoritative Mainnet baseline:** IoTeX Mainnet produces blocks on a nominal **2.5-second interval** (`1,440` blocks/epoch = `1` hour; `34,560` blocks/day; `12,614,400` blocks/year) across **36 consensus delegates** (rotating **24 active block producers** per epoch, `17/24` quorum) with a **`25,000,000` Wake block gas limit**. When an experiment runs on a different test cadence, both the measured cadence and the 2.5-second Mainnet projection are stated explicitly.
- **Hardware transparency:** Every report states exact CPU microarchitecture, SHA/crypto instruction-set support (`SHA-NI`, `AVX2`, ARMv8 Crypto), vCPU allocation, and co-location caveats so readers know what is production-representative and what is host- or prototype-bounded.
- **Spec vs. prototype clarity:** Reports distinguish shipped `master` capabilities from prototype/experimental measurements, explicitly mark informative prototype reports that are not release evidence under IIP-66 §9, and never imply Mainnet activation of ungated features.

## Reports

| Date | Report | Scope |
|---|---|---|
| 2026-12-14 | [2026-12-14-24node-wan-stress-test.md](./2026-12-14-24node-wan-stress-test.md) | Informative prototype report (not release evidence): 24-validator, 3-region US WAN prototype pure-hash consensus (`Stage 0/A -> Stage B -> Stage C`), cloud Xeon `SHA-NI` analysis, raw storage projections (2.5s Mainnet), experimental smart-account prototype gas, and production engineering findings |
