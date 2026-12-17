# `ioctl pqkey` backward-compatibility fixtures

`legacy-slh-dsa-*` were produced by `ioctl pqkey` as merged in #5106, before
it delegated to `pkg/pqcrypto`. `TestLegacySLHDSAKeyfileCompatibility` checks
that the current code still inspects, decrypts and signs with these keyfiles,
and still accepts the signatures made by the original code.

| File | Contents |
|---|---|
| `legacy-slh-dsa-sha2-192s.pqkey.json` | SLH-DSA-SHA2-192s (`0x0012`) keyfile |
| `legacy-slh-dsa-sha2-192s.sig.json` | its detached signature |
| `legacy-slh-dsa-shake-192s.pqkey.json` | SLH-DSA-SHAKE-192s (`0x0022`) keyfile |
| `legacy-slh-dsa-shake-192s.sig.json` | its detached signature |

The signatures cover the message `iotex-legacy-payload` (hex
`696f7465782d6c65676163792d7061796c6f6164`) with context `iotex:legacy:v1`.

> These are **test vectors only**. The keyfile password is
> `legacy-5106-pass` and the scrypt work factor is lowered (N=1024) so the
> tests run quickly. Never use these keys for anything else.
