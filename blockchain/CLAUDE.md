# CLAUDE.md — blockchain

Module-specific guidance for the `blockchain/` package. Read
[/AGENTS.md](../AGENTS.md) first for repo-wide rules.

## What this package does

The core block production / validation / persistence engine. Subpackages:

| Path | Purpose |
|---|---|
| `blockchain/` | Main `Blockchain` interface, block lifecycle, subscriptions |
| `blockchain/block/` | Block, Header, Body, Footer; serialization; validators |
| `blockchain/blockdao/` | Block DAO interface + receipt/log indexers |
| `blockchain/filedao/` | File-based persistence (legacy v1, v2, v2 manager) |
| `blockchain/genesis/` | Genesis config, hardfork heights |

Block lifecycle: **Propose → Validate → Commit → Finalize**.

---

## Module red lines

### Block fields are immutable after construction

- `Header.prevBlockHash`, `txRoot`, `receiptRoot`, `deltaStateDigest`,
  `baseFee`, `blobGasUsed`, `excessBlobGas`, and `logsBloom` are computed
  once and never mutated. Mutating after build invalidates the signature.
- The signature is over **`HashHeaderCore()`** (block/header.go),
  which excludes the producer pubkey and signature itself — preventing
  circular dependency. Do not change what's included in the core.
- The bloom filter (2048-bit, 3 hash functions) is part of the signed
  header. Adding new bloom-indexed event types means changing block
  production, not patching after the fact.

### `Finalize()` is one-shot

- `block.Finalize()` adds endorsements and the commit timestamp. The
  second call **returns an error** (`"the block has been finalized"`);
  do not ignore it and re-finalize over a copy. See `block.go`.

### `CommitBlock()` is idempotent; subscribers get each block once, in order

- `blockdao.PutBlock()` is idempotent: for a block the store already holds
  (same hash) it catches up the blob store and any lagging indexer and
  returns nil, so a retry finishes a block whose earlier `PutBlock` failed
  part-way.
- Whether to notify subscribers is decided in `blockchain.commitBlock`,
  not by `PutBlock`'s return value: a block is sent only if its height is
  above the last one sent (`notifiedHeight`). Before a block is committed,
  every stored block between `notifiedHeight` and it (a commit that failed
  part-way) is finished and sent first. The block store decides which heights
  are pending; the in-memory `unnotified` block is only a cache of the
  original object and is used only if its hash matches the stored block. So
  within one process, every block stored after a successful `Start` is sent
  exactly once and in height order. Blocks stored before
  `Start` are not replayed, so a block whose notification was cut off by a
  crash is not sent after the restart.
- A different block at a stored height is rejected (not stored, not sent) with
  the v2 file DAO (`ErrInvalidTipHeight`) and with stores that report an
  existing height (`blockdao.ErrBlockHashMismatch`). The legacy file DAO with
  `V2BlocksToSplitDB=0` does not reject it.
- Any change to `PutBlock` or `commitBlock` must keep these guarantees.

### Receipts are not in the block file

- Receipts and transaction logs are written to separate indexers
  (`_receiptsNS`, `_systemLogNS`). Reading a block back without the
  indexer gives you no receipts. Code that needs receipts must check the
  indexer exists.

### Subscribers can backpressure block commit

- `SendBlockToSubscribers()` does a **blocking send** into each
  subscriber's buffered channel (`pubsubmanager.go`). A slow
  subscriber whose buffer fills will stall the caller — which today is
  the commit path. Do not add subscribers that block on slow I/O or
  network calls without a bounded internal timeout.

### Genesis is loaded once via `sync.Once`

- `blockchain/genesis/genesis.go` — process-wide singleton. Runtime
  mutation of `Genesis` after `Default()` returns is a no-op for already-
  initialized callers. Pass genesis via `WithGenesisContext()`; do not
  reach for the package-level default in code paths that need overrides.

### FileDAO has multiple on-disk formats

- Legacy v1 (monolithic), v2 (split by height range), v2 manager. The file
  header carries the version tag. Code reading raw file bytes must respect
  the tag. Do not "auto-upgrade" a legacy file silently.

---

## Sentinels and gotchas

- **Test blocks are generated, not frozen.** `block/testing.go` builds
  blocks from `identityset` keys at run time. Tests that depend on a
  specific block hash will break if the builder changes; prefer behavior
  assertions over hash equality.
- **`Validate` and `Mint` both run actions**, but only `Mint` writes
  state. Validating a block produced by another node executes the same
  actions in a sandbox — be aware before adding side effects to action
  handlers.

---

## Where to look (non-obvious mappings only)

- Header signing scope (what `HashHeaderCore` excludes): `block/header.go`.
- Persistence is split across two subpackages: `blockdao/` (abstraction +
  indexers) and `filedao/` (concrete file format, v1/v2).
- Use `block/testing.go` builder only in tests; production goes through
  `block/builder.go`.
