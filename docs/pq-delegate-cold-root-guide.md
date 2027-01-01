# Delegate cold-root key ceremony (SLH-DSA-SHA2-192s) — rehearsal runbook

Audience: IoTeX delegates and major stakeholders rehearsing the offline
post-quantum **cold root** key described in IIP-65 and IIP-66.

Scope: offline tooling and operator practice only. Nothing here touches chain
state, consensus or any on-chain format.

**Required `ioctl` version.** Use an `ioctl` built from a revision that
contains iotex-core PR #5136 (`go build -o ./bin/ioctl ./tools/ioctl`, or
`make ioctl`). `generate`, `sign` and `verify` exist on earlier `master`
builds, but `inspect --pubkey-file`, the Keccak fields and the bounded file
reads used below do not. Flags are exactly those of `ioctl pqkey <cmd> --help`.

Status of the referenced standards: IIP-64 and IIP-66 are both **Draft**
(both last updated 2026-12-16 in the copies this guide was checked against,
iotexproject/iips commit `532d341`). How the online consensus sub-root is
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

- The cold root keyfile and its passphrase never leave the offline environment.
  Do not copy either to a networked host, not even temporarily.
- A cold-root keyfile is not an ECDSA key. The `ioctl pqkey` commands never talk to a node.
- Only public data (public key hex, fingerprints, hashes) is carried to online
  systems or published.

## 2. What `ioctl pqkey` stores

`generate` writes one JSON keyfile (mode `0600`, atomic write) holding the
public key, its fingerprints and the private key encrypted with scrypt
(N=32768, r=8, p=1) + AES-256-GCM. The private key never appears on stdout.
`inspect` reads the keyfile and shows the public key, fingerprints and the
recognised encryption parameters; by default it does not decrypt and needs no
passphrase. It shows the encryption as `scrypt (...) / aes-256-gcm` only when
the file declares exactly those; anything else is shown as `unrecognized`.

## 3. Preparation

1. Use a dedicated machine that has never been, and will not be, connected to
   a network (remove or disable Wi-Fi/Ethernet/Bluetooth). Boot from a trusted
   live image if possible.
2. Copy over only the `ioctl` binary, `jq` and a SHA-256 tool (`shasum` on
   macOS, `sha256sum` on Linux; the commands below use `shasum -a 256`),
   together with the standard `awk`, `diff`, `cp` and `wc`. Verify the `ioctl`
   checksum against a build you made yourself from the tagged source, and
   check on the offline machine that each tool runs (`ioctl pqkey --help`,
   `jq --version`, `shasum -a 256 </dev/null`) before you need it.
3. Create a **RAM-backed** working directory (a tmpfs mount on Linux, a RAM
   disk on macOS), mounted so only you can access it, and `cd` into it. Confirm
   with `df .` / `mount` that it is the RAM volume before continuing. Then:

   ```sh
   umask 077
   mkdir cold record
   ```
4. Choose a high-entropy passphrase and write it **on paper** for the sealed
   backup. Type it only at the interactive, no-echo prompts below; it is never
   passed on the command line, so it stays out of shell history.

## 4. Generate the cold root

```sh
ioctl pqkey generate --scheme SLH-DSA-SHA2-192s --out cold/root.pqkey.json
```

`generate` prompts twice for the passphrase (no echo). `--scheme` defaults to
`SLH-DSA-SHA2-192s`; `--scheme 0x0012` is equivalent. It refuses to overwrite
an existing file unless `--force` is given. It prints the public key and its
SHA-256 / SHA-512 fingerprints.

Create the **public record** (all public data) used for every later check:

```sh
ioctl pqkey inspect -o json cold/root.pqkey.json | jq -r .message.public_key > record/cold.pub.hex
ioctl pqkey inspect -o json cold/root.pqkey.json \
  | jq -r '.message | [.alg_id, .fingerprint_sha256, .keccak256_pubkey, .key_hash] | .[]' > record/ids.txt
cat record/ids.txt
```

`record/ids.txt` has four lines, in this order: `alg_id`,
`fingerprint_sha256`, `keccak256_pubkey`, `key_hash`.

*Optional non-interactive passphrase file (bash).* Only if you must script a step, and
only after confirming the working directory is the RAM volume, write the
passphrase with no echo and owner-only permissions, then delete it:

```sh
umask 077
IFS= read -rs -p 'passphrase: ' PW && printf '%s' "$PW" > pw.txt; unset PW; echo
# ... pass --password-file pw.txt ...
rm -P pw.txt 2>/dev/null || shred -u pw.txt
```

A password file is limited to 4 KiB and must be a regular file or named pipe.

## 5. Record and cross-check the identifiers

```sh
ioctl pqkey inspect cold/root.pqkey.json
```

(`ioctl pqkey inspect --pubkey-file record/cold.pub.hex --scheme SLH-DSA-SHA2-192s`
prints the same identifier fields from the public-key file alone; it has no
`kdf` / `cipher` fields and its title says "Public Key" instead of "Keyfile".)

Fields to record (in `-o json` the names are the ones in parentheses):

| Field | Meaning |
|---|---|
| Algorithm ID (`alg_id`) | `0x0012` for SLH-DSA-SHA2-192s |
| Public Key (`public_key`) | 48 raw bytes, hex |
| SHA-256 / SHA-512 Fingerprint (`fingerprint_sha256`, `fingerprint_sha512`) | Tooling fingerprints of the raw public key; short enough to read aloud |
| keccak256(pubkey) (`keccak256_pubkey`) | `keccak256(pk)` |
| IIP-64 keyHash (`key_hash`) | `keccak256(uint16_be(algID) \|\| keccak256(pk))` |

**Which hash is which.** The two Draft IIPs define different public-key hashes
for different roles:

- IIP-64 (Draft, §4.4 "Strict Enrollment vs. Rotation Authorization Rules") defines
  `keyHash(id, pk) = Keccak256(uint16_be(id) || keccak256(pk))`, used by
  `PQKeyRegistry` for key and bundle uniqueness.
- IIP-66 (Draft, §6.1 "Immutable Epoch-Start Validator-Set Snapshot") defines
  `authKeyHash = keccak256(canonicalPublicKeyBytes)` for the active slots of the
  validator-set snapshot (the snapshot-pinned `effectiveSubRoot`), with the
  algorithm carried separately as `authAlgId`.

`inspect` prints both formulas applied to the key you give it, so you can
check whichever one a given system asks for. The IIP-66 draft applies
`authKeyHash` to the active slot's key, not specifically to the cold root;
whether and where a cold-root hash is used on-chain is pending IIP-66
finalization, so treat both values as reference identifiers for now. Always
write down the **field name together with the value**, and when comparing
out-of-band, say which field you are comparing. Always also compare
`fingerprint_sha256`.

## 6. Encrypted backup (everything needed to restore)

The keyfile is already encrypted, so its backup is a byte-exact copy. Put the
following on each of at least two offline media kept in separate physical
locations:

| Item | Why |
|---|---|
| `root.pqkey.json` (encrypted keyfile) | The only copy of the private key |
| `cold.pub.hex` and `ids.txt` (public record) | Trusted reference to check the restored key against; also print `ids.txt` on paper |
| `ioctl.version` | Source revision (git tag / commit, containing PR #5136) the `ioctl` was built from |
| `ioctl.sha256` | SHA-256 of the `ioctl` binary used |
| `SHA256SUMS` | Digests of the files above, generated from the **source** files |

The **passphrase** goes on paper, sealed and stored separately from the media.
Never on the same medium.

Stage the set in the RAM working directory first. The digests are generated
here, from the source files, and are what every copy is checked against:

```sh
mkdir stage
cp cold/root.pqkey.json record/cold.pub.hex record/ids.txt stage/
printf '%s\n' '<git tag or commit of the ioctl build>' > stage/ioctl.version
shasum -a 256 "$(command -v ioctl)" | awk '{print $1}' > stage/ioctl.sha256
(cd stage && shasum -a 256 root.pqkey.json cold.pub.hex ids.txt ioctl.version ioctl.sha256 > SHA256SUMS)
```

Then **for each medium, separately**: mount it, confirm it is the intended
device (`df "$MEDIA"` must show the medium, not the RAM disk), set `MEDIA` to
the confirmed mount point, and run the block. The same `MEDIA` variable is used
for both macOS (for example `/Volumes/BACKUP1`) and Linux (for example
`/mnt/backup1`) mount points. The block stops at the first failed check:

```sh
MEDIA=/path/to/confirmed/mount      # set once per medium; check with: df "$MEDIA"
(
  set -eu
  [ -d "$MEDIA" ] && [ -w "$MEDIA" ]
  mkdir "$MEDIA/coldroot"                       # fails if a backup is already there
  cp -p stage/root.pqkey.json stage/cold.pub.hex stage/ids.txt \
        stage/ioctl.version stage/ioctl.sha256 stage/SHA256SUMS "$MEDIA/coldroot/"
  sync
  # check the copies on the medium against the digests generated from the source
  (cd "$MEDIA/coldroot" && shasum -a 256 -c "$OLDPWD/stage/SHA256SUMS")
  # on media with POSIX permissions the encrypted file must still be 0600
  perm=$(stat -c %a "$MEDIA/coldroot/root.pqkey.json" 2>/dev/null || stat -f %Lp "$MEDIA/coldroot/root.pqkey.json")
  echo "root.pqkey.json mode on medium: $perm"
  [ "$perm" = 600 ] || echo "WARNING: not 0600; expected only on FAT/exFAT media"
) && echo BACKUP-OK || echo BACKUP-FAILED
```

If the output is not `BACKUP-OK`, treat that medium as unusable and redo it.
Unmount each medium only after `BACKUP-OK`. Delete `stage/` when all media are
done.

## 7. Out-of-band fingerprint verification

Never trust a fingerprint that travelled over the same channel as the key.

1. Read the SHA-256 fingerprint, `alg_id` and the Keccak field(s) you will rely
   on aloud, or show them on a printed sheet, to a second operator. Name each
   field.
2. The second operator derives the values themselves from the public key file
   on an independent machine and compares them character by character:

   ```sh
   ioctl pqkey inspect --pubkey-file cold.pub.hex --scheme SLH-DSA-SHA2-192s
   ```
3. Only then publish the public key / hash anywhere, together with the field name.

## 8. Restore drill (do this before relying on any backup)

Start from a **clean offline machine** (fresh boot, no leftovers from the
ceremony) with the `ioctl` binary from the recorded revision and the following
in hand: one backup medium, the sealed passphrase, and the printed `ids.txt`.

1. **Mount the backup medium read-only** (for example `mount -o ro <device> <mountpoint>`
   on Linux, or read-only from Disk Utility on macOS), check it is the medium
   you expect, and set the confirmed mount point once:

   ```sh
   MEDIA=/path/to/confirmed/mount      # same variable on macOS and Linux; check with: df "$MEDIA"
   ```
2. **Pre-check, then copy into a fresh private working directory** on a RAM
   volume, owner-only. The pre-check runs before anything is copied: every
   expected file must be a regular file (not a symlink, FIFO or device) of
   plausible size. The files are read by their fixed names, never by names
   taken from the medium's own manifest. Any failure stops the drill:

   ```sh
   umask 077
   mkdir restore && chmod 700 restore
   (
     set -eu
     for f in root.pqkey.json cold.pub.hex ids.txt ioctl.version ioctl.sha256 SHA256SUMS; do
       p="$MEDIA/coldroot/$f"
       [ -f "$p" ] && [ ! -L "$p" ] || { echo "not a regular file: $f"; exit 1; }
       [ "$(wc -c < "$p")" -le 65536 ] || { echo "too large: $f"; exit 1; }
     done
     for f in root.pqkey.json cold.pub.hex ids.txt ioctl.version ioctl.sha256 SHA256SUMS; do
       cp "$MEDIA/coldroot/$f" "restore/$f"
     done
     cd restore
     for f in root.pqkey.json cold.pub.hex ids.txt ioctl.version ioctl.sha256; do
       want=$(awk -v n="$f" '$2 == n {print $1}' SHA256SUMS)
       got=$(shasum -a 256 "$f" | awk '{print $1}')
       [ -n "$want" ] && [ "$want" = "$got" ] || { echo "digest mismatch: $f"; exit 1; }
     done
     # the ioctl in use must be the one recorded at backup time
     [ "$(shasum -a 256 "$(command -v ioctl)" | awk '{print $1}')" = "$(cat ioctl.sha256)" ] \
       || { echo "ioctl binary differs from the recorded one"; exit 1; }
     chmod 600 root.pqkey.json cold.pub.hex ids.txt ioctl.version ioctl.sha256 SHA256SUMS
   ) && echo RESTORE-COPY-OK || echo RESTORE-COPY-FAILED
   cd restore
   ls -l                # all files must be owner-only (-rw-------)
   ```
   Stop if the output is not `RESTORE-COPY-OK`. (Check against a different
   backup medium instead.) On media without POSIX permissions (FAT/exFAT) the
   originals will not show `0600`; that is why the working copy is made in
   the private directory with the permissions set and checked here.
3. **Trusted public record.** The reference values are the printed `ids.txt`
   and the one on the medium. They must agree with each other:

   ```sh
   cat ids.txt          # compare with the printed sheet by eye, line by line
   ```
4. **Check the identity before decrypting** (no passphrase involved):

   ```sh
   ioctl pqkey inspect -o json root.pqkey.json \
     | jq -r '.message | [.alg_id, .fingerprint_sha256, .keccak256_pubkey, .key_hash] | .[]' > restored-ids.txt
   diff ids.txt restored-ids.txt && echo IDENTITY-MATCH
   ```
   `alg_id` must be `0x0012`; `fingerprint_sha256`, `keccak256_pubkey` and
   `key_hash` must all match. Stop here if anything differs.
5. **Decrypt and check**, typing the passphrase at the prompt:

   ```sh
   ioctl pqkey inspect root.pqkey.json --verify-private
   #    -> "Private Key Check:   verified=true"
   ```
6. **Sign / verify round trip.** Sign with the restored keyfile (passphrase
   prompt), then verify against the public key from the trusted record, not the
   keyfile:

   ```sh
   printf 'iotex cold root drill\n' > msg.txt
   ioctl pqkey sign --key root.pqkey.json --in msg.txt --ctx drill-v1 --out msg.sig.json
   ioctl pqkey verify --pubkey "0x$(cat cold.pub.hex)" --scheme SLH-DSA-SHA2-192s --sig-file msg.sig.json --in msg.txt --ctx drill-v1
   #    -> "FIPS 205 SLH-DSA Signature Valid"
   ```

Pass criteria: `IDENTITY-MATCH`; `verified=true`; `Signature Valid`.
Optionally confirm the negative cases fail: changing `msg.txt` makes `verify`
print `SLH-DSA signature verification failed` (exit code 1), and a wrong
passphrase prints `wrong password or corrupted ciphertext`.

`sign` is verify-before-release: it only outputs a signature that verifies
against the keyfile's public key. Signing is hedged (randomised) by default;
add `--deterministic` for reproducible signatures. `verify` always requires the
expected signer to be pinned with `--key` or `--pubkey`; the `public_key`
inside a signature file is never trusted by itself.

When finished, remove the working copies (`shred`/secure erase where
available, or power off the RAM disk), unmount the medium and seal it again.

## 9. Input handling of `ioctl pqkey inspect`

- Inputs must be regular files (a named pipe is also accepted so that process
  substitution works); directories, devices and sockets are rejected.
- A keyfile is limited to 64 KiB, a `--pubkey-file` to 8 KiB and a password file
  to 4 KiB. These are **byte limits, not read timeouts**: a pipe is read until
  its writer closes it or the limit is exceeded, so a writer that stays open
  and silent blocks the command. Feed pipes only from a trusted producer that
  closes its end.
- Malformed, truncated, wrong-length or unknown-algorithm inputs give a short
  error that does not echo file contents (an unknown scheme name is shown
  clipped to 64 bytes); control characters in a file path
  are escaped in the text output.

## 10. Not covered (pending)

- Deriving or certifying the online consensus sub-root from the cold root: pending IIP-66 finalization.
- On-chain registration format of the cold root / sub-root: pending IIP-66 finalization.
