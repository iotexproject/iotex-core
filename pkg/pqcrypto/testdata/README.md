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

| Input (`gen-val/json-files/…/internalProjection.json`) | git blob |
|---|---|
| `ML-DSA-keyGen-FIPS204` | `62cf76872b5332f87652cc5859644fd598b2f750` |
| `ML-DSA-sigVer-FIPS204` | `37f40ec1fdc19f52ce9b8f3a04db5925c64e0f8f` |
| `SLH-DSA-keyGen-FIPS205` | `bd99c97086a6f4fc4f5dfb88df70de62befb7dae` |
| `SLH-DSA-sigVer-FIPS205` | `0805107118f6d2c171f15b005e0b2bb0ec1ddcc1` |

`gen_acvp.go` selects the groups, keeping the NIST field values unchanged,
and writes the files reproducibly:

```sh
git clone https://github.com/usnistgov/ACVP-Server
git -C ACVP-Server checkout 112690e8484dba7077709a05b1f3af58ddefdd5d
go run gen_acvp.go ACVP-Server/gen-val/json-files
```
