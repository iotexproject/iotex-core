# NIST ACVP External Pure `sigVer` Vectors for `0x64000B` (`PQVerifier`)

`acvp-pqverifier.json.gz` contains the official NIST ACVP external pure-interface
`sigVer` test vectors for all nine active IIP-64 §2.2 `0x64000B` algorithms
(129 cases total: 21 valid, 84 canonical-length invalid, 24 non-canonical-length):

- `0x0001` `ML-DSA-44`: 15 cases (3 valid, 12 invalid)
- `0x0002` `ML-DSA-65`: 15 cases (3 valid, 12 invalid)
- `0x0003` `ML-DSA-87`: 15 cases (3 valid, 12 invalid)
- `0x0010` `SLH-DSA-SHA2-128s`: 14 cases (2 valid, 12 invalid)
- `0x0011` `SLH-DSA-SHA2-128f`: 14 cases (2 valid, 12 invalid)
- `0x0012` `SLH-DSA-SHA2-192s`: 14 cases (2 valid, 12 invalid)
- `0x0013` `SLH-DSA-SHA2-192f`: 14 cases (2 valid, 12 invalid)
- `0x0014` `SLH-DSA-SHA2-256s`: 14 cases (2 valid, 12 invalid)
- `0x0015` `SLH-DSA-SHA2-256f`: 14 cases (2 valid, 12 invalid)

## Provenance

Extracted from `usnistgov/ACVP-Server` at commit
`112690e8484dba7077709a05b1f3af58ddefdd5d` (identical to
`pkg/pqcrypto/testdata/README.md`):

- `gen-val/json-files/ML-DSA-sigVer-FIPS204/internalProjection.json`:
  git blob `37f40ec1fdc19f52ce9b8f3a04db5925c64e0f8f`,
  SHA-256 `85827fd9f058d617b956301d342f2792d66ff188987ccce87f014f0bdb282457`
- `gen-val/json-files/SLH-DSA-sigVer-FIPS205/internalProjection.json`:
  git blob `0805107118f6d2c171f15b005e0b2bb0ec1ddcc1`,
  SHA-256 `a013fc2104f4ed4799d96d51141f65b965969b2cf10646626a021b6d456ce792`

To reproduce (using the shared pinned NIST extractor in `pkg/pqcrypto/testdata/gen_acvp.go`):

```sh
git clone https://github.com/usnistgov/ACVP-Server
git -C ACVP-Server checkout 112690e8484dba7077709a05b1f3af58ddefdd5d
(cd pkg/pqcrypto/testdata && go run gen_acvp.go -pqverifier ../../../action/protocol/execution/evm/testdata/acvp-pqverifier.json.gz /path/to/ACVP-Server/gen-val/json-files)
```
