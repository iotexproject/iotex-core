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

with open(sys.argv[1]) as f:
    fo = json.load(f)
with open(sys.argv[2]) as f:
    ad = json.load(f)["contracts"]["PQProofVerifierAdapter.sol:PQProofVerifierAdapter"]
with open(sys.argv[3]) as f:
    ac = json.load(f)["contracts"]["IoTeXPQAccount.sol:IoTeXPQAccount"]
with open(sys.argv[4]) as f:
    fa = json.load(f)["contracts"]["IoTeXPQAccountFactory.sol:IoTeXPQAccountFactory"]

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
