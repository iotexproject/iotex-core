# BunkerNet Supplier Template (`ABC`)

Zero-boilerplate `#![no_std]` Rust starter kit for publishing and testing custom cryptographic algorithms on BunkerNet (`IIP-67` / `IIP-64`).

You only write one safe Rust function in `src/main.rs`:

```rust
pub fn verify_signature(digest: &[u8; 32], pubkey: &[u8], sig: &[u8]) -> bool
```

`src/sdk.rs` handles `_start`, stack initialization, bounds-checked frame parsing from `0x21000` (`[0x21000, 0x24000)`), setting `a0` (`1` = valid, `0` = invalid), and halting via `ecall` (`a7 = 0`).

---

## Prerequisites

- Rust nightly with `rust-src` and `llvm-tools`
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

Output: `build/abc.bin` (pure RV64IM binary, 4-byte aligned, `< 128 KiB`).

---

## 2. Test Locally in the RV64IM Sandbox (Zero RPC)

`ABC` uses:
- `pubkey` (32 bytes): `SHA256("ABC-PK-v1" || secret)`
- `sig` (64 bytes): `r[32] || tag[32]`, where `tag = SHA256("ABC-SIG-v1" || pubkey || digest || r)`

Sample test vector:
- `--digest`: `0x6e84153844e6f51a600fc43b2d704cbda56d8f85dc01548db91792f8d3f771e4`
- `--pubkey`: `0xe15b1047a4e796ab0d02b46ef0310da1d6bce8e1cb8ab9d6a43f758b2f704abf`
- `--sig`: `0xb8e27831deb2df60a7a9b000e4412dbe9d74eadbc19cbadb715a3736d4451f48755c6a183b526065bbc2053fdab0e24a0e3f95b8e371ff51b18f332dd43c6904`

Run both the positive check and automatic 1-bit-flipped negative self-tests locally:

```bash
./ioctl bunkernet test-sandbox \
  --local \
  --elf sdk/bunkernet-supplier-template/build/abc.bin \
  --digest 0x6e84153844e6f51a600fc43b2d704cbda56d8f85dc01548db91792f8d3f771e4 \
  --pubkey 0xe15b1047a4e796ab0d02b46ef0310da1d6bce8e1cb8ab9d6a43f758b2f704abf \
  --sig 0xb8e27831deb2df60a7a9b000e4412dbe9d74eadbc19cbadb715a3736d4451f48755c6a183b526065bbc2053fdab0e24a0e3f95b8e371ff51b18f332dd43c6904
```

You can also run the same test against a live node's `0x67000C` Sandbox precompile by omitting `--local`, or inspect raw calldata with `--offline -o json`.

---

## 3. Publish Cipher on `CipherRegistry` (`0x670001`)

```bash
./ioctl bunkernet publish-cipher \
  --elf sdk/bunkernet-supplier-template/build/abc.bin \
  --pubkey-size 32 \
  --sig-size 64 \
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
     --pubkey 0xe15b1047a4e796ab0d02b46ef0310da1d6bce8e1cb8ab9d6a43f758b2f704abf \
     --wait -y -s supplier
   ```
2. Wait at least `24` blocks (`AnchorDelayBlocks`), query `SelfTestA` and `SelfTestB`:
   ```bash
   ./ioctl bunkernet digests \
     --scheme-id 32768 \
     --anchor <ANCHOR_BLOCK> \
     --pubkey 0xe15b1047a4e796ab0d02b46ef0310da1d6bce8e1cb8ab9d6a43f758b2f704abf
   ```
3. Sign `SelfTestA` and `SelfTestB`, then finalize the vault with `>= 10000 IOTX`:
   ```bash
   ./ioctl bunkernet create-vault \
     --phase create \
     --scheme-id 32768 \
     --anchor <ANCHOR_BLOCK> \
     --lock-until <LOCK_UNTIL_BLOCK> \
     --bounty 10000 \
     --pubkey 0xe15b1047a4e796ab0d02b46ef0310da1d6bce8e1cb8ab9d6a43f758b2f704abf \
     --sig-a 0x... \
     --sig-b 0x... \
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

Because `ABC` omits key binding on `r`, a whitehat challenger can compute `TargetDigest`:
```bash
./ioctl bunkernet digests --vault-id 1 --challenger challenger
```
and forge `sig = r || SHA256("ABC-SIG-v1" || pubkey || targetDigest || r)`.

Submit an anti-frontrunning commit-reveal break (or direct attack ticket via `submit-break` with 40% jackpot / 40% shield yield / 20% `0x...dEaD` burn):
```bash
# 1. Commit (locks quadratic ClaimBond, hides proof via CommitHash)
./ioctl bunkernet commit-break --vault-id 1 --proof 0x<FORGED_SIG> --wait -y -s challenger

# 2. Wait 24..1440 blocks, then reveal to claim the jackpot
./ioctl bunkernet reveal-break --vault-id 1 --commit-id 1 --salt 0x<SALT> --proof 0x<FORGED_SIG> --wait -y -s challenger

# 3. Inspect scheme tier, jackpot, pools, and accounting
./ioctl bunkernet status --scheme-id 32768 --vault-id 1
```

---

## 6. Drive an Ethereum-Compatible Smart Account with `ABC` (`PluggableCipherAccount`)

Once `ABC` is published on `CipherRegistry` (`0x670001`), any user can hold a standard `0x...` Ethereum address (including counterfactual `CREATE2` pre-funding or `EIP-7702` delegated EOA mode), send/receive native `IOTX`, call Solidity contracts (e.g. `ERC-20`), and validate `ERC-1271` signatures — authorized purely by `ABC` via `PQVerifier` (`0x64000B`) and rotatable via `SLH-DSA-SHA2-192s` (`0x0012`) if `ABC` is quarantined.

1. Deploy `CipherAccountFactory` (one-time per chain; also deploys the `EIP-7702` `PluggableCipherAccount` implementation):
   ```bash
   ./ioctl bunkernet account deploy-factory --wait -y -s relayer
   ```
2. Predict your counterfactual `0x...` account address before sending any funds (optionally binding a `0x0012` recovery key):
   ```bash
   ./ioctl bunkernet account address \
     --factory 0x<FACTORY_ADDRESS> \
     --scheme-id 32768 \
     --abc-secret "my-abc-secret" \
     --recovery-scheme-id 0x0012 \
     --recovery-pubkey 0x<SLH_DSA_48B_PUBKEY>
   ```
3. Deploy and initialize the smart account (pre-funded or funded via `--amount`):
   ```bash
   ./ioctl bunkernet account create \
     --factory 0x<FACTORY_ADDRESS> \
     --scheme-id 32768 \
     --abc-secret "my-abc-secret" \
     --recovery-scheme-id 0x0012 \
     --recovery-pubkey 0x<SLH_DSA_48B_PUBKEY> \
     --amount 20 \
     --wait -y -s relayer
   ```
4. Execute a native `IOTX` transfer or Solidity contract call (e.g. `ERC-20` `transfer`), signed with `ABC` and submitted by any relayer:
   ```bash
   # Native IOTX transfer (using --abc-secret convenience or --sig 0x... over `ioctl bunkernet account digest`)
   ./ioctl bunkernet account exec \
     --account 0x<ACCOUNT_ADDRESS> \
     --to 0x<RECIPIENT> \
     --amount 5 \
     --abc-secret "my-abc-secret" \
     --wait -y -s relayer

   # Arbitrary Solidity contract call (pass ABI-encoded calldata in --data and --sig from your external cipher signer)
   ./ioctl bunkernet account digest \
     --account 0x<ACCOUNT_ADDRESS> \
     --to 0x<ERC20_CONTRACT> \
     --data 0xa9059cbb...
   ./ioctl bunkernet account exec \
     --account 0x<ACCOUNT_ADDRESS> \
     --to 0x<ERC20_CONTRACT> \
     --data 0xa9059cbb... \
     --sig 0x<64B_ABC_OR_CUSTOM_CIPHER_SIG> \
     --wait -y -s relayer
   ```
5. Keyless-lossless rotation if `ABC` is quarantined in `0x670001`:
   ```bash
   ./ioctl bunkernet account rotate \
     --account 0x<ACCOUNT_ADDRESS> \
     --new-scheme-id <NEW_SCHEME_ID> \
     --new-pubkey 0x<NEW_PUBKEY> \
     --recovery-slh-seed 0x<72B_SLH_DSA_SEED> \
     --wait -y -s relayer
   ```
   (Or pass `--recovery-pubkey` and `--sig` over `ioctl bunkernet account digest --mode rotate ...` for any recovery scheme.)
