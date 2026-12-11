# BunkerNet engines

Standalone Go engines for IIP-67 and IIP-64. They do not register precompiles in
an EVM or activate a hardfork. The embedding protocol must gate activation.

| Address | Engine |
| --- | --- |
| `0x67000C` | `SandboxPrecompile` |
| `0x670001` | `CipherRegistry` |
| `0x670002` | `BountyVaultRegistry` |
| `0x64000B` | `PQVerifier` |

`PackSandboxCall`, `PackRegistryCall`, and `PackVaultCall` encode standard Solidity
calls. Their exported ABI definitions also decode results. `PackPQInput` encodes
the IIP-64 byte frame. Registry and vault calls use a per-call `CallContext`;
`To` must equal the engine's address. A nil `Value` means zero.

## Backend contract

Call value must already be transferred to `CallContext.To`, as in the EVM.
The caller must snapshot the complete backend before value transfer and revert
that snapshot on any error. Registry deposits are moved to the bounty registry,
which holds all accounted funds. `Transfer` is a primitive balance update with
no callbacks, and an individual failed transfer must have no effects.
Successful payments, including burns to `0x000000000000000000000000000000000000dEaD`,
are included in cumulative accounting. Check `VerifyConservation` after calls.
The test backend demonstrates the enclosing transaction boundary.

The engines validate and stage storage, accounting and logs before applying
transfers. An enclosing snapshot remains necessary if a later transfer fails.
The backend must supply authenticated canonical block hashes, finality, and the
current consensus-installed delegate snapshot. Snapshot keys must represent
currently live authority, with the appropriate authentication algorithm for the
activated consensus stage; these engines cannot infer revoked keys or stage
activation from the interface. The snapshot hash uses the IIP-66 authority
projection and is checked before accepting signatures.

Read-only calls never seed or update storage. Getters synthesize the native
SLH-DSA-SHA2-192s anchor until the first successful mutation. Existing vaults use
their pinned identity and code after quarantine; new authorization through
PQVerifier reads the current tier. `EnsureSeeded` is an explicit mutating helper.

`AuthorizeGovernance` is mandatory for governed enactment. It receives the
complete proposed record, including its computed code hash. It must authenticate
the constitutional authorization and anchor security floor. Enactment accepts
fresh governed IDs into SHADOW or ANCHOR; ordinary COMBINER/ACTIVE admission uses
the promotion league. Future effective heights are supported. Broken or
quarantined entries cannot acquire a scheduled tier.

## Versioned bytes payloads

The public draft specifies transcripts and checks but does not provide a complete
wire schema for its opaque `bytes` arguments. This package uses the following
explicit ABI profiles. These are implementation profiles, not additional claims
about the public specification. Integer fields use standard Solidity ABI encoding;
the cryptographic transcripts themselves use the specification's fixed-width,
big-endian concatenations.

* Delegate attestations: one byte containing snapshot slot `0..23`, followed by
  the signature. Classical signatures use canonical low-s `r || s || v`, with
  `v` equal to 27 or 28, over the EIP-191 digest. Native signatures use the exact
  `IoTeX-PQ-Quarantine-v1` context. Duplicate slots are rejected.
* `PackCanaryRegistration`: `abi.encode(uint8 version=1, uint8 action,
  uint64 epoch, uint64 slot, bytes publicKey, uint64 anchorBlock,
  bytes testSigA, bytes testSigB)`. Action 0 reserves the key with zero anchor and
  empty signatures; action 1 materializes the same key at the recorded R+24
  anchor with all four self-tests. The caller must be that slot's operator.
* `PackCanaryProof`: `abi.encode(uint8 version=1, uint8 action, uint64 epoch,
  uint64 slot, uint64 commitId, bytes32 commitHash, bytes32 salt, bytes proof)`.
  Action 0 admits a commitment with the exact quadratic bond; ID, salt and proof
  are zero/empty. `revealCanaryBreak` is payable for that action. Action 1 reveals
  with zero call value and zero `commitHash`. Action 2 prunes expired bonds, with
  no call value. Commit IDs start at 1 per canary. Evidence uses the current
  epoch only. Cleanup of an older cohort also refunds its live bonds, since those
  commitments can no longer reveal under this profile.
* `PackPromotionVeto`: `abi.encode(uint8 version=1, uint64 epoch,
  bytes32 validatorSetHash, uint64 deadlineBlock, bytes32 defectReportHash,
  bytes[] signatures)`. The profile admits only the H02 predicate/build defect
  category. The immutable proposal supplies the remaining transcript fields.
  As requested by this engine's interface, a valid veto immediately transfers
  the full promotion bond to the burn sink.

`ChallengeConfigHash`, `SelfTestDigests`, `TargetDigest`, `CommitHash`,
`QuarantineDigest`, `CanaryTarget`, `CanaryCommit` and `DelegateSetHash` expose
transcript construction. `PackCollisionProof` produces the unique accepted
`abi.encode(bytes,bytes)` collision encoding.

## PubKey-ID cache

`CipherRegistry` hosts a write-once, content-addressed public key cache (IIP-67
§3.5). `registerPubKey(schemeId, pubKey)` stores a key under
`PubKeyID = keccak256("IOTEX_BUNKERNET_PUBKEY_V1" || uint16_be(schemeId) || pubKey)`
after checking the scheme is a live signature scheme and the key fits both its
registered bounds and `MaxPubKeyBytes` (128 KiB). Re-registration is a no-op.
`getPubKey`, `getPubKeyInfo` and `verifyByKeyId` read the cache;
`verifyByKeyId` shares `PQVerifier`'s dispatch and metering, so results and
verification gas match the inline `0x64000B` call. Fresh registration charges
`GasPubKeyRegisterBase + GasPubKeyStoreByte * len`; loads charge
`GasPubKeyLoadBase + GasPubKeyLoadWord * words`. The cache does not lift
verifier limits: sandbox ABI v1 still bounds RV64IM key and signature framing.

## Exposure and settlement

A qualified vault must supply a corpus URI beginning with `sha256:` and 64 hex
digits committing to public source, build recipe, ELF and ABI artifacts. An
optional location may follow. Uncommitted vaults still support the full bounty
lifecycle but do not qualify for promotion. A hash commitment is not proof that
artifacts are available or reproducible.

Exposure uses deterministic interval endpoints, capped Rau-block integrals, and
union duration rather than summing overlapping vault lifetimes. Top-up exposure
starts at inclusion and requires the original minimum lock to remain. Ticket
fees and slashed bonds do not count as qualified principal. All monetary state
is checked as uint256 before committing.

Sword distributions on a break remain locked until the original vault expiry.
Shield distributions on survival become pull credits. Integer pro-rata shares
are rounded down; the final backer in deterministic insertion order receives the
remaining Rau. If the winning side has no backers, its pool goes to the creator,
subject to the same lock. The creator receives defender yield on a break.

Storage uses versioned, deterministic struct encodings in Keccak-keyed 32-byte
chunks. This reference engine rewrites its registry and ledger and scans exposure
endpoints. Each blob is capped at 64 MiB. Stateful gas estimates conservatively
include storage and verification costs. For deployment at scale, an embedding
implementation needs checkpointed/indexed storage and gas-bounded expiry work;
this package does not claim production-scale history complexity. Sandbox and
PQVerifier instances should be retained across `RequiredGas` and `Run`; their
bounded invocation caches avoid executing the same RV64IM invocation twice.

Public specifications: [IIP-67](https://github.com/iotexproject/iips/pull/95),
[IIP-64](https://github.com/iotexproject/iips/pull/72).
