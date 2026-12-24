# BunkerNet Supplier Template (`ABC` — WOTS-w16-SHA256)

Zero-boilerplate `#![no_std]` Rust starter kit for publishing and testing custom cryptographic algorithms on BunkerNet (`IIP-67` / `IIP-64`).

You only write one safe Rust function in `src/main.rs`:

```rust
pub fn verify_signature(digest: &[u8; 32], pubkey: &[u8], sig: &[u8]) -> bool
```

`src/sdk.rs` handles `_start`, stack initialization, bounds-checked frame parsing from `0x21000` (`[0x21000, 0x24000)`), setting `a0` (`1` = valid, `0` = invalid), and halting via `ecall` (`a7 = 0`).

### Stateless RV64IM Execution Model (Stack-Only State)

BunkerNet loads each RV64IM module as a flat binary into read-only code/rodata memory (`[0x1000, 0x21000)`), with read/write memory restricted to the stack (`[0x24000, 0x400000)`). Because the flat loader does not relocate ELF `.data` or zero-initialize `.bss`, `linker.ld` and `build.sh` reject any non-empty `.data`, `.sdata`, `.bss`, or `.sbss` sections at build time. Keep all intermediate buffers on the stack.

### Cryptography Note (`WOTS-w16-SHA256`)

The reference `ABC` verifier implements Winternitz One-Time Signatures (**WOTS-w16-SHA256**):
- `pubkey` (`32` bytes): `SHA256("ABC-WOTS-PK-v1" || tip_0 || ... || tip_66)` over `64` message nibbles + `3` big-endian checksum nibbles.
- `sig` (`2144` bytes): `67 * 32`-byte chain preimages (`SHA256("ABC-WOTS-CH-v1" || chain_idx || step || x)`).
- **One-Time Signature (OTS) discipline:** `ABC` is cryptographically unforgeable for **one signature per keypair**, but reusing the same WOTS-w16 keypair to sign two distinct digests reveals intermediate hash chains. Never reuse a WOTS-w16 keypair across multiple wallet transactions or production vaults; use a stateless/stateful many-time scheme such as `ml_dsa_44` or `xmss_10_192` for multi-transaction wallets (see Section 6).

---

## Prerequisites

- Rust nightly toolchain (`rust-src` and `llvm-tools`, tested with `rustc 1.96.0-nightly`)
- Target `riscv64imac-unknown-none-elf`:
  ```bash
  rustup target add riscv64imac-unknown-none-elf
  rustup component add rust-src llvm-tools
  ```
- `ioctl` built from this repository (`go build ./tools/ioctl`)

---

## 1. Build the RV64IM Flat Binary

```bash
cd sdk/bunkernet-supplier-template
./build.sh
```

Output: `build/abc.bin` (pure RV64IM binary, 4-byte aligned, `< 128 KiB`, verified zero writable global sections). A checked-in reproducible fixture is also kept at `testdata/abc.bin`.

---

## 2. Test Locally in the RV64IM Sandbox (Zero RPC)

Sample WOTS-w16 test vector verified against `testdata/abc.bin`:
- `--digest`: `0x9a0ab1d6b9c121804409a011120cc40693e4bdb271da5b14818f2e0164353cb2`
- `--pubkey`: `0x81e4d0ef4ff23d2c4449e02feeeb4670aa4e58478b6c00112dadf3343d29edd1`
- `--sig`: `testdata/abc.sig.hex` (`2144` bytes)

Run both the positive check and automatic 1-bit-flipped negative self-tests locally:

```bash
./ioctl bunkernet test-sandbox \
  --local \
  --elf sdk/bunkernet-supplier-template/build/abc.bin \
  --digest 0x9a0ab1d6b9c121804409a011120cc40693e4bdb271da5b14818f2e0164353cb2 \
  --pubkey 0x81e4d0ef4ff23d2c4449e02feeeb4670aa4e58478b6c00112dadf3343d29edd1 \
  --sig "$(cat sdk/bunkernet-supplier-template/testdata/abc.sig.hex)"
```

You can also run the same test against a live node's `0x67000C` Sandbox precompile by omitting `--local`, or inspect raw calldata with `--offline -o json`.

---

## 3. Publish Cipher on `CipherRegistry` (`0x670001`)

```bash
./ioctl bunkernet publish-cipher \
  --elf sdk/bunkernet-supplier-template/build/abc.bin \
  --pubkey-size 32 \
  --sig-size 2144 \
  --witness-mode forgery \
  --corpus-uri sha256:0000000000000000000000000000000000000000000000000000000000000001 \
  --wait -y -s supplier
```

Note the assigned `SchemeID` (e.g. `32768`).

---

## 4. Create a Bounty Vault on `BountyVaultRegistry` (`0x670002`)

Vault creation uses a 2-step anchor reservation to prevent self-test grinding:

1. Reserve challenge anchor:
   ```bash
   ./ioctl bunkernet create-vault \
     --phase reserve \
     --scheme-id 32768 \
     --witness-mode forgery \
     --pubkey 0x<CIPHER_PUBKEY_HEX> \
     --wait -y -s supplier
   ```
2. Wait at least `24` blocks (`AnchorDelayBlocks`), query `SelfTestA` and `SelfTestB`:
   ```bash
   ./ioctl bunkernet digests \
     --scheme-id 32768 \
     --anchor <ANCHOR_BLOCK> \
     --pubkey 0x<CIPHER_PUBKEY_HEX>
   ```
3. Sign `SelfTestA` and `SelfTestB` using your many-time scheme signer (for WOTS-w16 OTS ciphers, prefer a few-time/many-time scheme such as `ml_dsa_44` for 2-digest self-tests), then finalize the vault with `>= 10000 IOTX`:
   ```bash
   ./ioctl bunkernet create-vault \
     --phase create \
     --scheme-id 32768 \
     --anchor <ANCHOR_BLOCK> \
     --lock-until <LOCK_UNTIL_BLOCK> \
     --bounty 10000 \
     --pubkey 0x<CIPHER_PUBKEY_HEX> \
     --sig-a 0x<SIG_A_HEX> \
     --sig-b 0x<SIG_B_HEX> \
     --corpus-uri sha256:0000000000000000000000000000000000000000000000000000000000000001 \
     --wait -y -s supplier
   ```

---

## 5. Shield/Sword Staking & Whitehat Break Flow

Defenders and challengers stake on `0x670002`:
```bash
./ioctl bunkernet back-shield --vault-id 1 --amount 500 -y -s defender
./ioctl bunkernet back-sword  --vault-id 1 --amount 500 -y -s challenger
```

To challenge a vulnerable or canary scheme in a bounty vault, compute the binding `TargetDigest`:
```bash
./ioctl bunkernet digests --vault-id 1 --challenger challenger
```

When a challenger discovers a mathematical break or valid witness against a vulnerable vault target, submit an anti-frontrunning commit-reveal break (40% jackpot / 40% shield yield / 20% `0x...dEaD` burn):
```bash
# 1. Commit (locks quadratic ClaimBond, hides proof via CommitHash)
./ioctl bunkernet commit-break --vault-id 1 --proof 0x<WITNESS_HEX> --wait -y -s challenger

# 2. Wait 24..1440 blocks, then reveal to claim the jackpot
./ioctl bunkernet reveal-break --vault-id 1 --commit-id 1 --salt 0x<SALT> --proof 0x<WITNESS_HEX> --wait -y -s challenger

# 3. Inspect scheme tier, jackpot, pools, and accounting
./ioctl bunkernet status --scheme-id 32768 --vault-id 1
```

---

## 6. Drive an Ethereum-Compatible Smart Account (`PluggableCipherAccount`)

Once a many-time post-quantum scheme (such as `ml_dsa_44`) is registered on `CipherRegistry` (`0x670001`), any user can hold a deterministic `0x...` Ethereum address (via 45-byte `EIP-1167` `CREATE2` proxy clones or `EIP-7702` delegated EOA mode), receive native `IOTX`, `ERC-20`, `ERC-721`, and `ERC-1155` tokens, run atomic batches (`executeBatchWithCipher`), deploy contracts (`deployCreate2WithCipher`), validate `ERC-1271` & `ERC-4337` v0.7 operations, and rotate active or recovery keys without losing funds.

> **Secret hygiene:** Never pass private seeds on command-line arguments. Store seeds in `0600`-permissioned files (`chmod 600`) or pass `--seed-file -` via stdin.

1. Prepare `0600` `0x`-hex (or exact-length raw binary) seed files for your active `ml_dsa_44` wallet key and cold `SLH-DSA-192s` (`0x0012`) recovery key:
   ```bash
   umask 077
   printf "0x%s\n" "$(head -c 32 /dev/urandom | xxd -p -c 64)" > active_mldsa.seed
   printf "0x%s\n" "$(head -c 72 /dev/urandom | xxd -p -c 144)" > recovery_slh.seed
   chmod 600 active_mldsa.seed recovery_slh.seed
   ```
2. Deploy `CipherAccountFactory` (one-time per chain; deploys the factory-bound `EIP-1167` `accountImplementation` and `EIP-7702` `implementation` singletons):
   ```bash
   ./ioctl bunkernet account deploy-factory --wait -y -s relayer
   ```
3. Derive and verify your counterfactual `0x...` account address directly against the deployed factory on-chain (or add `--offline` for local prediction):
   ```bash
   ./ioctl bunkernet account address \
     --factory 0x<FACTORY_ADDRESS> \
     --scheme-id <MLDSA_SCHEME_ID> \
     --cipher ml_dsa_44 \
     --seed-file ./active_mldsa.seed \
     --recovery-scheme-id 0x0012 \
     --recovery-pubkey 0x<SLH_DSA_48B_PUBKEY>
   ```
4. Deploy the 45-byte `EIP-1167` proxy clone (validates scheme kind, active tier, and key lengths against `0x670001`):
   ```bash
   ./ioctl bunkernet account create \
     --factory 0x<FACTORY_ADDRESS> \
     --scheme-id <MLDSA_SCHEME_ID> \
     --cipher ml_dsa_44 \
     --seed-file ./active_mldsa.seed \
     --recovery-scheme-id 0x0012 \
     --recovery-pubkey 0x<SLH_DSA_48B_PUBKEY> \
     --amount 20 \
     --wait -y -s relayer
   ```
5. Execute transfers, atomic batches, or contract deployments signed natively with `--seed-file` (`abc`, `ml_dsa_44`, `lamport_ots_256`, or `slh_dsa_192s` auto-detected from `0x670001`), submitted by any relayer (stateful `xmss_10_192` uses an external stateful signer via `account digest` + `--sig`):
   ```bash
   # Single native IOTX or ERC-20 call (auto-detects cipher from 0x670001)
   ./ioctl bunkernet account exec \
     --account 0x<ACCOUNT_ADDRESS> \
     --to 0x<RECIPIENT_OR_CONTRACT> \
     --amount 5 \
     --seed-file ./active_mldsa.seed \
     --wait -y -s relayer

   # Atomic batch execution from address(this)
   ./ioctl bunkernet account batch \
     --account 0x<ACCOUNT_ADDRESS> \
     --calls-json '[{"to":"0x<ERC20>","value":"0","data":"0xa9059cbb..."},{"to":"0x<RECIPIENT>","value":"1000000000000000000","data":"0x"}]' \
     --seed-file ./active_mldsa.seed \
     --wait -y -s relayer

   # Deterministic contract deployment directly from address(this)
   ./ioctl bunkernet account deploy \
     --account 0x<ACCOUNT_ADDRESS> \
     --bytecode 0x<CONTRACT_INITCODE> \
     --salt 0x<SALT_32B> \
     --seed-file ./active_mldsa.seed \
     --wait -y -s relayer
   ```
   (To sign offline with an external HSM/air-gapped signer, run `ioctl bunkernet account digest ...` and pass `--sig 0x...`.)
6. Keyless-lossless rotation (active cipher or recovery key):
   ```bash
   # Rotate active key via SLH-DSA-192s recovery when active cipher is quarantined
   ./ioctl bunkernet account rotate \
     --account 0x<ACCOUNT_ADDRESS> \
     --new-scheme-id 0x0012 \
     --new-pubkey 0x<NEW_ACTIVE_PUBKEY> \
     --recovery-seed-file ./recovery_slh.seed \
     --wait -y -s relayer

   # Rotate or revoke recovery key itself (or pass --quarantined-active with active --seed-file if recovery was quarantined)
   ./ioctl bunkernet account rotate-recovery \
     --account 0x<ACCOUNT_ADDRESS> \
     --new-recovery-scheme-id <NEW_RECOVERY_SCHEME_ID> \
     --new-recovery-pubkey 0x<NEW_RECOVERY_PUBKEY> \
     --seed-file ./recovery_slh.seed \
     --wait -y -s relayer
   ```
