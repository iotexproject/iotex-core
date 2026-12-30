# NIST ACVP vectors

Each `acvp-*.json.gz` file holds the NIST ACVP test cases for one parameter
set that `pkg/pqcrypto` implements:

| File | Parameter set | `keyGen` (AFT) | `sigVer` (external, pure) |
|---|---|---|---|
| `acvp-mldsa65.json.gz` | ML-DSA-65 (`0x0002`) | 25 | 15 (12 invalid) |
| `acvp-slhdsa-sha2-192s.json.gz` | SLH-DSA-SHA2-192s (`0x0012`) | 10 | 14 (12 invalid) |
| `acvp-slhdsa-shake-192s.json.gz` | SLH-DSA-SHAKE-192s (`0x0022`) | 10 | 14 (12 invalid) |

`TestACVPKeyGen` derives each key pair from the vector's seed through
`GenerateKey` and compares both encodings. `TestACVPSigVer` runs every
`sigVer` case through `Verify`: valid signatures verify, and modified
messages, modified signature components and wrong-length signatures are
rejected.

Only the external, pure signature interface is used by IoTeX (IIP-64 §3.2),
so the pre-hash, internal and external-mu groups are left out. `sigGen`
cases are left out as well: `Sign` is hedged, and its output is checked by
round-trip tests against the ACVP-validated `Verify`.

## Provenance

The vectors come from `usnistgov/ACVP-Server` at commit
`112690e8484dba7077709a05b1f3af58ddefdd5d`:

| Input (`gen-val/json-files/…/internalProjection.json`) | git blob | SHA-256 |
|---|---|---|
| `ML-DSA-keyGen-FIPS204` | `62cf76872b5332f87652cc5859644fd598b2f750` | `6027a0ad263de2fa4a96a6bc086b17daa494dcadeb4a51e31b1258225c1d382f` |
| `ML-DSA-sigVer-FIPS204` | `37f40ec1fdc19f52ce9b8f3a04db5925c64e0f8f` | `85827fd9f058d617b956301d342f2792d66ff188987ccce87f014f0bdb282457` |
| `SLH-DSA-keyGen-FIPS205` | `bd99c97086a6f4fc4f5dfb88df70de62befb7dae` | `d7c53a1b6450087047b57aae83a5a51a0ac89ecdb23ebe071e83fbb69ae9d920` |
| `SLH-DSA-sigVer-FIPS205` | `0805107118f6d2c171f15b005e0b2bb0ec1ddcc1` | `a013fc2104f4ed4799d96d51141f65b965969b2cf10646626a021b6d456ce792` |

`gen_acvp.go` pins both hashes of every input. It checks all four files
before writing anything and exits with an error naming the file and both
hashes if any of them differs, so the commit it stamps into each fixture's
`source` field is only claimed for the exact NIST inputs above. It then
selects the groups, keeping the NIST field values unchanged, and writes the
files reproducibly:

```sh
git clone https://github.com/usnistgov/ACVP-Server
git -C ACVP-Server checkout 112690e8484dba7077709a05b1f3af58ddefdd5d
go run gen_acvp.go ACVP-Server/gen-val/json-files
```

## Independent Lean-4-checked third-party vectors (`standards-lean-vectors.json`)

`standards-lean-vectors.json` holds five compact third-party test vectors
collected by `anthropics/crypto-notes` at commit
`a9d52cd52f439085d5bcb306a8c318cd258878e9` (`notes/000014-standards`), where
they were cross-checked against an independent executable Lean 4 specification
of FIPS 204 and FIPS 205. These vectors originate from third-party test suites
and retain their respective upstream licenses:

| Count | Case | Parameter set | Upstream origin | License |
|---:|---|---|---|---|
| 1 | `keygen` | `ML-DSA-65` | NIST ACVP via BoringSSL | Apache-2.0 |
| 2 | `keygen` | `SLH-DSA-SHA2-192s` | NIST ACVP | NIST software notice (17 U.S.C. § 105; not subject to US copyright) |
| 1 | `verify` (valid) | `ML-DSA-65` | `pyca/cryptography` (`cryptography_vectors`) | Apache-2.0 OR BSD-3-Clause |
| 1 | `verify` (invalid, 1,951-byte pk) | `ML-DSA-65` | Wycheproof | Apache-2.0 |

There is **no SLH-DSA verification vector** in this fixture (SLH-DSA
verification vectors are covered by the ACVP bundles above).
`TestStandardsLeanCrossVectors` checks `GenerateKey` and `Verify` against this
fixture, including asserting `ErrInvalidPublicKey` on the 1,951-byte Wycheproof
public key.
