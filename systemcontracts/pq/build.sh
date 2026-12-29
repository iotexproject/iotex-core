#!/usr/bin/env bash
# Reproducible build script for IoTeX IIP-64 PQ account contracts.
# Requires solc 0.8.28 (via-ir, evm-version cancun, optimize runs=200, --no-cbor-metadata)
# and python3. Matches foundry.toml (`bytecode_hash = "none"`, `cbor_metadata = false`).
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
SOLC="${SOLC:-solc}"

cd "$DIR"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

python3 assemble_frameops.py > "$TMPDIR/frameops.json"
"$SOLC" --via-ir --evm-version cancun --optimize --optimize-runs 200 --no-cbor-metadata --metadata-hash none --combined-json bin,bin-runtime PQProofVerifierAdapter.sol > "$TMPDIR/adapter.json"
"$SOLC" --via-ir --evm-version cancun --optimize --optimize-runs 200 --no-cbor-metadata --metadata-hash none --combined-json bin,bin-runtime,abi IoTeXPQAccount.sol > "$TMPDIR/account.json"
"$SOLC" --via-ir --evm-version cancun --optimize --optimize-runs 200 --no-cbor-metadata --metadata-hash none --combined-json bin,bin-runtime,abi IoTeXPQAccountFactory.sol > "$TMPDIR/factory.json"

python3 - "$TMPDIR/frameops.json" "$TMPDIR/adapter.json" "$TMPDIR/account.json" "$TMPDIR/factory.json" <<'PY'
import json, sys

RC = [
    0x0000000000000001, 0x0000000000008082, 0x800000000000808A, 0x8000000080008000,
    0x000000000000808B, 0x0000000080000001, 0x8000000080008081, 0x8000000000008009,
    0x000000000000008A, 0x0000000000000088, 0x0000000080008009, 0x000000008000000A,
    0x000000008000808B, 0x800000000000008B, 0x8000000000008089, 0x8000000000008003,
    0x8000000000008002, 0x8000000000000080, 0x000000000000800A, 0x800000008000000A,
    0x8000000080008081, 0x8000000000008080, 0x0000000080000001, 0x8000000080008008,
]
ROT = [
    [0, 36, 3, 41, 18], [1, 44, 10, 45, 2], [62, 6, 43, 15, 61],
    [28, 55, 25, 21, 56], [27, 20, 39, 8, 14],
]
MASK64 = (1 << 64) - 1

def rotl64(x, n):
    return ((x << n) | (x >> (64 - n))) & MASK64 if n else x

def keccak256(data: bytes) -> bytes:
    rate = 136
    padded = bytearray(data)
    padded.append(0x01)
    while len(padded) % rate != 0:
        padded.append(0x00)
    padded[-1] |= 0x80
    S = [[0] * 5 for _ in range(5)]
    for off in range(0, len(padded), rate):
        block = padded[off:off + rate]
        for i in range(rate // 8):
            S[i % 5][i // 5] ^= int.from_bytes(block[8 * i:8 * i + 8], "little")
        for rc in RC:
            C = [S[x][0] ^ S[x][1] ^ S[x][2] ^ S[x][3] ^ S[x][4] for x in range(5)]
            D = [C[(x - 1) % 5] ^ rotl64(C[(x + 1) % 5], 1) for x in range(5)]
            for x in range(5):
                for y in range(5):
                    S[x][y] ^= D[x]
            B = [[0] * 5 for _ in range(5)]
            for x in range(5):
                for y in range(5):
                    B[y][(2 * x + 3 * y) % 5] = rotl64(S[x][y], ROT[x][y])
            for x in range(5):
                for y in range(5):
                    S[x][y] = B[x][y] ^ ((~B[(x + 1) % 5][y] & MASK64) & B[(x + 2) % 5][y])
            S[0][0] ^= rc
    out = b"".join(S[i % 5][i // 5].to_bytes(8, "little") for i in range(4))
    return out

assert keccak256(b"").hex() == "c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470"
assert keccak256(b"abc").hex() == "4e03657aea45a94fc7d47ba826c8d667c0d1e6e33a64a036ec44f58fa12d6c45"

def eip55(addr20: bytes) -> str:
    h = addr20.hex()
    kh = keccak256(h.encode("ascii")).hex()
    return "0x" + "".join(c.upper() if int(kh[i], 16) >= 8 else c for i, c in enumerate(h))

def create2(deployer20: bytes, salt32: bytes, init_code: bytes) -> bytes:
    return keccak256(b"\xff" + deployer20 + salt32 + keccak256(init_code))[12:]

with open(sys.argv[1]) as f:
    fo = json.load(f)
with open(sys.argv[2]) as f:
    ad = json.load(f)["contracts"]["PQProofVerifierAdapter.sol:PQProofVerifierAdapter"]
with open(sys.argv[3]) as f:
    ac = json.load(f)["contracts"]["IoTeXPQAccount.sol:IoTeXPQAccount"]
with open(sys.argv[4]) as f:
    fa = json.load(f)["contracts"]["IoTeXPQAccountFactory.sol:IoTeXPQAccountFactory"]

# Canonical EIP-2470 Deterministic Deployment Proxy (0x4e59b44847b379578588920cA78FbF26c0B4956C) + zero salt
create2_deployer_hex = "0x4e59b44847b379578588920cA78FbF26c0B4956C"
create2_deployer = bytes.fromhex(create2_deployer_hex[2:])
zero_salt = b"\x00" * 32

adapter_addr_b = create2(create2_deployer, zero_salt, bytes.fromhex(ad["bin"]))
frameops_addr_b = create2(create2_deployer, zero_salt, bytes.fromhex(fo["creation"]))

# Empty-key constructor ABI encoding for IoTeXPQAccount(adapterAddr, frameOpsAddr, emptyKey, emptyKey, false, 0, "", ""):
account_empty_ctor_args = b"".join(
    w.to_bytes(32, "big")
    for w in [
        int.from_bytes(adapter_addr_b, "big"),
        int.from_bytes(frameops_addr_b, "big"),
        0x100,  # offset to primary KeySpec
        0x160,  # offset to secondary KeySpec
        0,      # lockHybridPolicy = false
        0,      # deadlineBlock = 0
        0x1c0,  # offset to primaryPopSig
        0x1e0,  # offset to secondaryPopSig
        0, 0x40, 0,  # primary: algID=0, offset(pubKey)=0x40, len(pubKey)=0
        0, 0x40, 0,  # secondary: algID=0, offset(pubKey)=0x40, len(pubKey)=0
        0,           # len(primaryPopSig)=0
        0,           # len(secondaryPopSig)=0
    ]
)
account_singleton_init = bytes.fromhex(ac["bin"]) + account_empty_ctor_args
canonical_account_init_code_hash = "0x" + keccak256(account_singleton_init).hex()
account_singleton_addr_b = create2(create2_deployer, zero_salt, account_singleton_init)

factory_ctor_args = adapter_addr_b.rjust(32, b"\x00") + frameops_addr_b.rjust(32, b"\x00")
factory_init = bytes.fromhex(fa["bin"]) + factory_ctor_args
factory_addr_b = create2(create2_deployer, zero_salt, factory_init)

adapter_addr = eip55(adapter_addr_b)
frameops_addr = eip55(frameops_addr_b)
account_singleton_addr = eip55(account_singleton_addr_b)
factory_addr = eip55(factory_addr_b)

abi_json = json.dumps(ac["abi"], separators=(",", ":"))
factory_abi_json = json.dumps(fa["abi"], separators=(",", ":"))

out = f'''// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package pq contains the compiled bytecode and ABI artifacts for IoTeX's
// IIP-64 post-quantum account contracts (PQProofVerifierAdapter,
// EIP8141FrameOps, IoTeXPQAccount, and IoTeXPQAccountFactory), compiled with
// solc 0.8.28 (via_ir = true, evm_version = cancun, optimize = true,
// runs = 200, metadata_hash = none, no_cbor_metadata = true).
//
// Pinned upstream baseline: ethereum/go-ethereum#36378 (hegota-devnet-0@189a6185d).
// Regenerate with: SOLC=/path/to/solc-0.8.28 ./build.sh
package pq

import (
\t"encoding/hex"
\t"strings"

\t"github.com/ethereum/go-ethereum/accounts/abi"
)

// Canonical Arachnid deterministic deployment proxy parameters and resulting
// Mainnet/Testnet CREATE2 addresses (IIP-64 §10.1, salt = bytes32(0)).
//
// In IoTeXPQAccount, setting lockHybridPolicy (isHybridRequired) holds
// monotonically while the Core Hash Anchor algorithm (secondaryAlgID) stays
// enabled in the governance oracle at 0x64000c, permitting grace-period
// downgradeToSingleKey migration only if governance disables secondaryAlgID.
const (
\tCanonicalCreate2Deployer    = "{create2_deployer_hex}"
\tCanonicalCreate2Salt        = "0x0000000000000000000000000000000000000000000000000000000000000000"
\tPQProofVerifierAdapterAddr  = "{adapter_addr}"
\tEIP8141FrameOpsAddr         = "{frameops_addr}"
\tIoTeXPQAccountSingletonAddr = "{account_singleton_addr}"
\tIoTeXPQAccountFactoryAddr   = "{factory_addr}"
\tCanonicalAccountInitCodeHash = "{canonical_account_init_code_hash}"
)

// EIP8141FrameOpsBin is the creation bytecode ({fo["creation_bytes"]} B) for the stateless
// EIP-8141/EIP-7851 opcode helper (0x01: TXPARAM(0x08), 0x02: HASCLAIM,
// 0x03: APPROVE, 0x04: SETSELFDELEGATE), assembled by assemble_frameops.py.
const EIP8141FrameOpsBin = "{fo["creation"]}"

// EIP8141FrameOpsRuntimeBin is the deployed runtime bytecode ({fo["runtime_bytes"]} B) of EIP8141FrameOps.
const EIP8141FrameOpsRuntimeBin = "{fo["runtime"]}"

// PQProofVerifierAdapterBin is the creation bytecode ({len(bytes.fromhex(ad["bin"]))} B) of PQProofVerifierAdapter.sol.
const PQProofVerifierAdapterBin = "{ad["bin"]}"

// PQProofVerifierAdapterRuntimeBin is the deployed runtime bytecode ({len(bytes.fromhex(ad["bin-runtime"]))} B) of PQProofVerifierAdapter.sol.
const PQProofVerifierAdapterRuntimeBin = "{ad["bin-runtime"]}"

// IoTeXPQAccountBin is the creation bytecode ({len(bytes.fromhex(ac["bin"]))} B) of IoTeXPQAccount.sol.
const IoTeXPQAccountBin = "{ac["bin"]}"

// IoTeXPQAccountRuntimeBin is the deployed runtime bytecode ({len(bytes.fromhex(ac["bin-runtime"]))} B) of IoTeXPQAccount.sol.
const IoTeXPQAccountRuntimeBin = "{ac["bin-runtime"]}"

// IoTeXPQAccountABIJSON is the JSON ABI of IoTeXPQAccount.sol.
const IoTeXPQAccountABIJSON = `{abi_json}`

// IoTeXPQAccountFactoryBin is the creation bytecode ({len(bytes.fromhex(fa["bin"]))} B) of IoTeXPQAccountFactory.sol.
const IoTeXPQAccountFactoryBin = "{fa["bin"]}"

// IoTeXPQAccountFactoryRuntimeBin is the deployed runtime bytecode ({len(bytes.fromhex(fa["bin-runtime"]))} B) of IoTeXPQAccountFactory.sol.
const IoTeXPQAccountFactoryRuntimeBin = "{fa["bin-runtime"]}"

// IoTeXPQAccountFactoryABIJSON is the JSON ABI of IoTeXPQAccountFactory.sol.
const IoTeXPQAccountFactoryABIJSON = `{factory_abi_json}`

// MustDecodeHex decodes a hex bytecode string (with or without 0x prefix).
func MustDecodeHex(s string) []byte {{
\ts = strings.TrimPrefix(s, "0x")
\tb, err := hex.DecodeString(s)
\tif err != nil {{
\t\tpanic(err)
\t}}
\treturn b
}}

// IoTeXPQAccountABI parses and returns the Go ABI of IoTeXPQAccount.sol.
func IoTeXPQAccountABI() abi.ABI {{
\tparsed, err := abi.JSON(strings.NewReader(IoTeXPQAccountABIJSON))
\tif err != nil {{
\t\tpanic(err)
\t}}
\treturn parsed
}}

// IoTeXPQAccountFactoryABI parses and returns the Go ABI of IoTeXPQAccountFactory.sol.
func IoTeXPQAccountFactoryABI() abi.ABI {{
\tparsed, err := abi.JSON(strings.NewReader(IoTeXPQAccountFactoryABIJSON))
\tif err != nil {{
\t\tpanic(err)
\t}}
\treturn parsed
}}
'''

with open("pq_contracts.go", "w") as f:
    f.write(out)

print(f"Generated pq_contracts.go: FrameOps={fo['runtime_bytes']}B, Adapter={len(bytes.fromhex(ad['bin-runtime']))}B, Account={len(bytes.fromhex(ac['bin-runtime']))}B, Factory={len(bytes.fromhex(fa['bin-runtime']))}B")
PY
gofmt -w pq_contracts.go
