# XMSS reference vectors

Known-answer vectors for `pkg/pqcrypto/xmss`, produced by the C reference
implementation written by the RFC 8391 authors,
[XMSS/xmss-reference](https://github.com/XMSS/xmss-reference) (CC0), at commit
`171ccbd26f098542a67eb5d2b128281c80bd71a6` (2021-03-16). That code implements
the NIST SP 800-208 192-bit parameter sets natively (`xmss_parse_oid`: OID
`0x0000000E` is XMSS-SHA2_16_192 with `n = 24` and a 4-byte domain prefix,
WOTS+ keys from `PRF_keygen`), so no change to its cryptography was needed.

| File | Parameter set | Leaves signed |
|---|---|---|
| `vectors-sha2_16_192.jsonl` | XMSS-SHA2_16_192, OID `0x0000000E` (`0x0030`) | 0, 1, 2, 1023, 32767, 32768, 59999, 60000, 65533, 65534, 65535 |
| `vectors-sha2_4_192.jsonl` | the same SHA-256/192 functions with `h = 4` (test-only, OID field 0) | all 16 |

Each file is JSON lines. The first line holds the key: the 72-byte seed
`SK_SEED || SK_PRF || PUB_SEED` (byte `i` is `i`), and the public key
`OID || root || SEED`. Each further line holds one signature: the leaf, the
message (its length cycles through 0, 1, 32, 76, 135 and 1,000 bytes), the
1,636-byte signature, the reference's own verification result (`ok: 0`), and
`neg`: single changes (index, `r`, WOTS+ chain, authentication path and last
byte bit flips, an appended or changed message byte, a changed public key
root or seed) with the reference's verification result for each (`ref: -1`,
rejected, for all of them).

How the tests use them:

- `TestVectorsVerify` (always runs): every h = 16 signature verifies through
  `Verify`, `LeafIndex` returns its leaf, and every `neg` case is rejected.
- `TestVectorsSmallTree` (always runs): rebuilds the h = 4 key from the seed,
  matches the public key, signs all 16 leaves in order through `Sign`, matches
  every signature byte for byte, checks the `neg` cases, then expects
  `ErrLeavesExhausted`.
- `TestVectorsFullTree` (skipped with `-short`; CI runs it in the `xmss`
  job of `.github/workflows/ci.yaml`): rebuilds the full h = 16 tree from the
  seed, matches the public key and every listed signature byte for byte,
  then checks that leaf 65,535 signs and verifies and that the next `Sign`
  fails closed.
- `FuzzXMSSVerify` seeds its corpus with these signatures and boundary
  mutations of them; for the reference key and messages it accepts exactly
  the reference signatures.

## One patch to the reference

`xmss_core_sign` in the reference refuses to make a valid signature with the
last leaf, `2^h - 1`: when it reaches that index it wipes the secret key,
writes index `0xFFFFFFFF` and signs with the wiped seeds. RFC 8391 and IIP-66
§2 allow every leaf in `[0, 2^h - 1]`, and this package signs leaf 65,535, so
`refgen/last-leaf.diff` changes only that comparison from `>=` to `>` (the
reference still refuses any index above `2^h - 1`). Nothing else in the
reference is modified; verification (`xmss_core_sign_open`) is untouched.

## Regenerating

`refgen/gen.sh` clones the reference at the pinned commit in a
`debian:bookworm-slim` container, applies the patch, compiles
`refgen/gen_vectors.c` against it with the distribution's OpenSSL (`-lcrypto`,
the reference's SHA-256), and rewrites both files. It replaces a file only
after every generator process exited successfully and printed the shared
key header plus exactly the line of its own leaf. The output is
deterministic: rerunning it must leave the files unchanged. The h = 16 set
recomputes the whole tree for each signature (the reference's `xmss_core.c`
keeps no tree), so it takes about 12 minutes with the leaves signed in
parallel.

```sh
pkg/pqcrypto/xmss/testdata/refgen/gen.sh
```

| File | SHA-256 |
|---|---|
| `vectors-sha2_16_192.jsonl` | `9394efaf97b2f63ca1baa20a8c03877c8578c511616d72d5d77e838a436c444b` |
| `vectors-sha2_4_192.jsonl` | `9eebbb949e8991ba218cfc77973c54252ef3878761325b2563412beae0322b7f` |
| patched reference `xmss_core.c` | `c890496940b8d9d1547ff9abf6d6f60d8cec0a3e131aa1600824c7a26cf423d8` |
