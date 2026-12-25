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

## Independent Lean-4-checked vectors (`standards-lean-vectors.json`)

`standards-lean-vectors.json` holds compact `ML-DSA-65` (`FIPS 204`) and
`SLH-DSA-SHA2-192s` (`FIPS 205`) key-generation and verification cross-vectors
extracted from `anthropics/crypto-notes` at commit
`a9d52cd52f439085d5bcb306a8c318cd258878e9` (`notes/000014-standards`, dual
MIT / CC0-1.0), where every vector is checked against an independent executable
Lean 4 specification of the NIST standards. `TestStandardsLeanCrossVectors`
verifies `GenerateKey` and `Verify` against this fixture.
