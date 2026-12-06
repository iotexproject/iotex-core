# BunkerNet (ChainID = 4691) Launcher & Cryptographic Arena

Turnkey network generator, live multi-validator cluster launcher, Web3 smoke tester, and reverse-proxied Cryptographic Arena UI server for **IoTeX BunkerNet** (`ChainID = 3`, `EVMChainID = 4691 / 0x1253`).

## Quick Start

### 1. Generate Production-Grade BunkerNet Configs

```bash
go run ./tools/bunkernet-launch generate-configs \
  --out-dir /tmp/bunkernet-net \
  --validators 4 \
  --block-interval 2.5s
```

Generated artifacts per network:
- `genesis.yaml`: `ChainID = 3`, `EvmNetworkID = 4691`, `BunkerNetBlockHeight = 1`, KZG & EIP-4844 blobs disabled from block 1 (`ToBeEnabledBlockHeight = 1`, `QConStageABlockHeight = 1`), configurable IIP-66 schedule (`qConStageAHeight`, `qConDualHeight`, `qConPureHeight`), `100M` block gas limit (`80M` action gas limit for BunkerNet RV64IM ciphers up to `25M` verification ceiling and `2x` self-test vaults including `xmss_10_192`).
- `validator-<i>/pq_identity.key`: Fresh CSPRNG `SLH-DSA-SHA2-192s` identity seed persisted with `0600` permissions.
- `validator-<i>/config.yaml`: `EnablePQTLS: true`, `StrictPQTLS: true`, RollDPoS with scaled FSM timings, Gateway API enabled.
- `manifest.json`: Node ports, bootstrap multiaddr, PQ-TLS public keys, and funded devnet accounts.

### 2. Boot Live Cluster + Seed Demo Vaults + Serve Arena UI

```bash
go run ./tools/bunkernet-launch up \
  --validators 4 \
  --http-port 15014 \
  --grpc-port 14014 \
  --serve-arena 127.0.0.1:8088 \
  --seed-demo-vaults
```

Then open `http://127.0.0.1:8088` in a Web3 browser:
- Static Arena UI (`web/bunkernet-arena/`) is served on `127.0.0.1:8088` (bare `:port` defaults to loopback `127.0.0.1` with Host/Origin DNS-rebinding & 4 MiB body protections; pass `--allow-remote-arena` / `--allow-cors-origin` only for explicit remote exposure).
- `/rpc` reverse-proxies JSON-RPC to the local node (`:15014`) with strict CORS/Origin enforcement.
- `/api/relay-cipher-tx` sponsors `CipherAccountFactory.createAccount` and `PluggableCipherAccount.executeWithCipher` / `executeBatchWithCipher` transactions for the Smart Account Wallet (`0x64000B`) UI using the local devnet relayer key.
- Demo `CipherRegistry` (`0x670001`) entries and `BountyVault`s (`0x670002`) are automatically seeded from all `.bin` verifiers in `pkg/rv64im/testdata/` (the 6 Day-1 Arsenal ciphers `ml_dsa_44`, `xmss_10_192`, `lamport_ots_256`, `canary_rung1_trunc24`, `canary_rung2_tiny_lwe`, `canary_rung3_affine_leak`, plus `wots_sha256`, `toy_lattice`, `canary_hash`, and any additional `.bin` modules).

### 3. Run Automated End-to-End Web3 Smoke Test

```bash
go run ./tools/bunkernet-launch up \
  --validators 4 \
  --http-port 15014 \
  --grpc-port 14014 \
  --block-interval 500ms \
  --smoke-test
```

The smoke test verifies over live Web3 HTTP JSON-RPC:
1. `eth_chainId == "0x1253"` (`4691`)
2. `0x67000C` RV64IM sandbox `eth_call`
3. `0x670001` cipher registration (`registerArenaScheme` + `getScheme`)
4. `0x670002` vault lifecycle (`reserveChallenge` -> 24-block anchor -> `createHashVault`)
5. `backShield` & `backSword` staking
6. Paid `submitAttackTicket` & exact 20% burn delivery to `0x000000000000000000000000000000000000dEaD`
7. Paid `commitBreak` + `revealBreak` (after `MinRevealBlocks = 24`) transitioning the broken cipher to `TIER_3_QUARANTINED`
8. Global accounting conservation (`accountingTotals()`)
9. BN254 (`0x06`/`0x07`/`0x08`), KZG (`0x0a`), BLS12-381 (`0x0b`) sunset verification (while `0x02` SHA-256 works) and EIP-4844 `BlobTx` rejection
10. `CipherAccountFactory` deployment and live `PluggableCipherAccount` (`abc_wots` transfer + `ml_dsa_44` contract call & nonce increment) via relayer

## Running Tests

```bash
go test -v -count=1 ./tools/bunkernet-launch/...
```
