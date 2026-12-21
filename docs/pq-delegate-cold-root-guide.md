# Delegate cold-root key ceremony (SLH-DSA-SHA2-192s) — rehearsal runbook

Audience: IoTeX delegates and major stakeholders rehearsing the offline
post-quantum **cold root** key described in IIP-65 and IIP-66.

Scope: offline tooling and operator practice only. Nothing here touches chain
state, consensus or any on-chain format. Every command below was run against
`ioctl` built from `master` (`go build -o ./bin/ioctl ./tools/ioctl`, or
`make ioctl`); flags are exactly those of `ioctl pqkey <cmd> --help`.

Status of the referenced standards: how the online consensus sub-root is
derived from the cold root, and the on-chain registration format, are
**pending IIP-66 finalization**. This guide does not define them. It only
covers producing, backing up, verifying and restoring the cold root keyfile.

## 1. Three kinds of key — do not mix them

| Key | Algorithm | Where it lives | Purpose | Touches the network? |
|---|---|---|---|---|
| **Cold root** | SLH-DSA-SHA2-192s (`0x0012`) | Air-gapped machine + encrypted offline backups | Root of trust for the delegate; used rarely, offline | Never |
| **Online consensus sub-root** | Pending IIP-66 finalization | The consensus node | Day-to-day consensus signing | Yes |
| **ECDSA operator key** | secp256k1 (classical) | Operator wallet / ops tooling | Staking, candidate and transfer actions as today | Yes |

Rules:

- The cold root keyfile and its password never leave the offline environment.
  Do not copy either to a networked host, not even temporarily.
- A cold-root keyfile is not an ECDSA key. The `ioctl pqkey` commands never talk to a node.
- Only public data (public key hex, fingerprints, hashes) is carried to online
  systems or published.

## 2. What `ioctl pqkey` stores

`generate` writes one JSON keyfile (mode `0600`, atomic write) holding the
public key, its fingerprints and the private key encrypted with scrypt
(N=32768, r=8, p=1) + AES-256-GCM. The private key never appears on stdout.
`inspect` reads only the public fields; it does not decrypt and needs no
password.

## 3. Preparation

1. Use a dedicated machine that has never been, and will not be, connected to
   a network (remove or disable Wi-Fi/Ethernet/Bluetooth). Boot from a trusted
   live image if possible.
2. Copy only the `ioctl` binary over (verify its checksum against a build you
   made yourself from the tagged source).
3. Create a RAM-backed working directory (tmpfs / RAM disk) so the password file
   never reaches disk, and set `umask 077`:

   ```sh
   umask 077
   mkdir -p ./cold
   ```
4. Choose a high-entropy password (passphrase) and write it **on paper** for the
   sealed backup. For the rehearsal the commands below use `--password-file`:

   ```sh
   printf '%s' '<your passphrase>' > pw.txt     # RAM disk only; shred afterwards
   ```

   Without `--password-file`, `generate` prompts twice on the terminal instead;
   prefer that for a real ceremony so the passphrase never touches a file.

## 4. Generate the cold root

```sh
ioctl pqkey generate --scheme SLH-DSA-SHA2-192s --out cold/root.pqkey.json --password-file pw.txt
```

`--scheme` defaults to `SLH-DSA-SHA2-192s`; `--scheme 0x0012` is equivalent.
`generate` refuses to overwrite an existing file unless `--force` is given.
The command prints the public key and its SHA-256 / SHA-512 fingerprints.

Extract the public key into a file you can carry to other machines:

```sh
ioctl pqkey inspect -o json cold/root.pqkey.json | jq -r .message.public_key > cold.pub.hex
```

## 5. Record and cross-check the identifiers

```sh
ioctl pqkey inspect cold/root.pqkey.json
```

(`ioctl pqkey inspect --pubkey-file cold.pub.hex --scheme SLH-DSA-SHA2-192s`
prints the same fields from the public-key file alone.)

Fields to record (in `-o json` the names are the ones in parentheses):

| Field | Meaning |
|---|---|
| Algorithm ID (`alg_id`) | `0x0012` for SLH-DSA-SHA2-192s |
| Public Key (`public_key`) | 48 raw bytes, hex |
| SHA-256 / SHA-512 Fingerprint (`fingerprint_sha256`, `fingerprint_sha512`) | Tooling fingerprints of the raw public key; short enough to read aloud |
| keccak256(pubkey) (`keccak256_pubkey`) | `keccak256(pk)` — IIP-66 `authKeyHash` |
| IIP-64 keyHash (`key_hash`) | `keccak256(uint16_be(algID) \|\| keccak256(pk))` — IIP-64 `keyHash` |

IIP-64 and IIP-66 currently define the public-key hash differently (see the
PR description for iotex-core #5122). `inspect` prints both; the formulas are
shown next to each value. **State explicitly which field you are comparing
whenever you read a value out-of-band.** Until the maintainers settle on one,
compare `keccak256_pubkey` for IIP-66 related checks and `key_hash` for
IIP-64 related checks, and always also compare `fingerprint_sha256`.

## 6. Encrypted backup

The keyfile is already encrypted, so a backup is a byte-exact copy of it. Make
at least two copies on separate offline media kept in separate physical
locations; store the passphrase separately from the media.

```sh
cp -p cold/root.pqkey.json usb/root.pqkey.json
shasum -a 256 cold/root.pqkey.json usb/root.pqkey.json     # the two digests must match
```

Also keep a plain text record of the public key, fingerprints and hashes from
section 5 with each copy; they are public and let you detect a wrong or
substituted keyfile later.

## 7. Out-of-band fingerprint verification

Never trust a fingerprint that travelled over the same channel as the key.

1. Read the SHA-256 fingerprint (and the `keccak256_pubkey` / `key_hash` you
   will rely on) aloud, or show it on a printed sheet, to a second operator.
2. The second operator derives the values themselves from the public key file
   on an independent machine and compares them character by character:

   ```sh
   ioctl pqkey inspect --pubkey-file cold.pub.hex --scheme SLH-DSA-SHA2-192s
   ```
3. Only then publish the public key / hash anywhere. Publish the field name
   together with the value.

## 8. Restore drill (do this before relying on any backup)

Run on a **clean offline machine** (or at least a fresh working directory and
shell) using only the backup copy and the passphrase from its separate
location:

```sh
mkdir restore && cp usb/root.pqkey.json restore/root.pqkey.json

# 1. The public fields match what you recorded (no password needed)
ioctl pqkey inspect restore/root.pqkey.json

# 2. The private key decrypts and matches the public key
ioctl pqkey inspect restore/root.pqkey.json --verify-private --password-file pw.txt
#    -> "Private Key Check:   verified=true"

# 3. Sign / verify round trip
printf 'iotex cold root drill\n' > msg.txt
ioctl pqkey sign --key restore/root.pqkey.json --in msg.txt --ctx drill-v1 \
  --out restore/msg.sig.json --password-file pw.txt

#    verify against the public key recorded out-of-band, not the keyfile
ioctl pqkey verify --pubkey "0x$(cat cold.pub.hex)" \
  --sig-file restore/msg.sig.json --in msg.txt --ctx drill-v1
#    -> "FIPS 205 SLH-DSA Signature Valid"
```

Pass criteria: the identifiers equal those recorded in section 5; `verified=true`;
verification succeeds. Optionally confirm the negative cases fail: changing
`msg.txt` makes `verify` print `SLH-DSA signature verification failed` (exit
code 1), and a wrong password prints `wrong password or corrupted ciphertext`.

`sign` is verify-before-release: it only outputs a signature that verifies
against the keyfile's public key. Signing is hedged (randomised) by default;
add `--deterministic` for reproducible signatures.

`verify` always requires the expected signer to be pinned with `--key` or
`--pubkey`; the `public_key` inside a signature file is never trusted by itself.

When finished, remove the working copies (`shred`/secure erase where available,
or power off a RAM disk) and keep only the sealed media.

## 9. Input handling of `ioctl pqkey inspect`

- Inputs must be regular files (a named pipe is also accepted so that process
  substitution works); directories, devices and sockets are rejected.
- A keyfile is limited to 64 KiB and a `--pubkey-file` to 8 KiB.
- Malformed, truncated, wrong-length or unknown-algorithm inputs give a short
  error and never echo file contents.

## 10. Not covered (pending)

- Deriving or certifying the online consensus sub-root from the cold root: pending IIP-66 finalization.
- On-chain registration format of the cold root / sub-root: pending IIP-66 finalization.
