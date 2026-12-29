// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// GET /api/targets/{id|canary}/attack.py
func (a *apiServer) handleTargetAttackPy(w http.ResponseWriter, r *http.Request, requestedID, resolvedID string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	ns, err := a.collectNetworkSnapshot(ctx, r)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	base := a.publicBaseURL(r)
	rpcURL := base + "/rpc"

	// Find active canary subnet (if any) for automatic 0x9004 -> activeCanaryId UX redirection.
	var activeCanary *liveSubnetPayload
	for i := range ns.Subnets {
		sub := &ns.Subnets[i]
		if (sub.AlgFamily == canaryAlgFamily || sub.SubnetID == 0x9004) && sub.Status == "Active" {
			if activeCanary == nil || sub.SubnetID > activeCanary.SubnetID {
				cp := *sub
				activeCanary = &cp
			}
		}
	}

	// 1. Check consensus targets
	for _, sub := range ns.Subnets {
		if !strings.EqualFold(sub.ID, resolvedID) {
			continue
		}
		targetSub := sub
		redirectBanner := ""
		if strings.EqualFold(requestedID, "0x9004") &&
			targetSub.Status == "Quarantined" &&
			activeCanary != nil &&
			activeCanary.SubnetID != targetSub.SubnetID {
			redirectBanner = fmt.Sprintf(
				"[Auto-Respawn] Epoch #1 (0x9004) was already slain; targeting live active Canary %s (%d BPQ open bounty)!",
				activeCanary.ID, activeCanary.BountyBpq,
			)
			targetSub = *activeCanary
		}

		var script string
		if targetSub.AlgFamily == canaryAlgFamily || targetSub.SubnetID == 0x9004 {
			script = renderCanaryConsensusAttackPy(base, rpcURL, targetSub, redirectBanner)
		} else {
			script = renderHardenedConsensusAttackPy(base, rpcURL, targetSub)
		}
		w.Header().Set("Content-Type", "text/x-python; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="attack-%s.py"`, targetSub.ID))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(script))
		return
	}

	// 2. Check account cipher targets
	for _, s := range ns.Suites {
		if !strings.EqualFold(s.ID, resolvedID) {
			continue
		}
		var vaultID uint64
		for _, v := range ns.Vaults {
			if v.SchemeID == s.SchemeID {
				vaultID = v.VaultID
				break
			}
		}
		script := renderCipherAttackPy(base, rpcURL, s, vaultID)
		w.Header().Set("Content-Type", "text/x-python; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="attack-%s.py"`, s.ID))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(script))
		return
	}

	writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": fmt.Sprintf("target %s not found", resolvedID)})
}

func renderCanaryConsensusAttackPy(base, rpcURL string, sub liveSubnetPayload, redirectBanner string) string {
	repl := strings.NewReplacer(
		"__BASE_URL__", base,
		"__RPC_URL__", rpcURL,
		"__TARGET_ID__", sub.ID,
		"__TARGET_NAME__", sub.Name,
		"__TARGET_INT__", strconv.FormatUint(uint64(sub.SubnetID), 10),
		"__BUNDLE_URL__", fmt.Sprintf("%s/api/targets/%s/bundle.json", base, sub.ID),
		"__VERIFIER_URL__", fmt.Sprintf("%s/api/targets/%s/verifier.bin", base, sub.ID),
		"__REDIRECT_BANNER__", redirectBanner,
		"__COMMON_LIB__", pythonCommonStdlibHelpers,
	)
	return repl.Replace(canaryConsensusAttackPyTemplate)
}

func renderHardenedConsensusAttackPy(base, rpcURL string, sub liveSubnetPayload) string {
	var schemeNotes string
	switch sub.SubnetID {
	case 0x9001:
		schemeNotes = "    # 0x9001 CompactMQ-GF256: Unbalanced multi-key Multivariate Quadratic quorum over GF(256).\n" +
			"    # QC verifies 3-of-4 validator MQ oil-vinegar evaluations against committeeRoot."
	default:
		schemeNotes = "    # Stateful hash-based 67-chain WOTS-w16 + XMSS + Committee Merkle Quorum over SHA-256.\n" +
			"    # Each checkpoint height binds 1-to-1 to a distinct one-time XMSS leaf index."
	}
	repl := strings.NewReplacer(
		"__BASE_URL__", base,
		"__RPC_URL__", rpcURL,
		"__TARGET_ID__", sub.ID,
		"__TARGET_NAME__", sub.Name,
		"__TARGET_INT__", strconv.FormatUint(uint64(sub.SubnetID), 10),
		"__BUNDLE_URL__", fmt.Sprintf("%s/api/targets/%s/bundle.json", base, sub.ID),
		"__VERIFIER_URL__", fmt.Sprintf("%s/api/targets/%s/verifier.bin", base, sub.ID),
		"__SCHEME_NOTES__", schemeNotes,
		"__COMMON_LIB__", pythonCommonStdlibHelpers,
	)
	return repl.Replace(hardenedConsensusAttackPyTemplate)
}

func renderCipherAttackPy(base, rpcURL string, s liveSuitePayload, vaultID uint64) string {
	var (
		helperFuncs string
		forgeBody   string
	)
	switch s.SchemeID {
	case 0x8004:
		helperFuncs = cipherRung1HelpersPy
		forgeBody = cipherRung1ForgeStubPy
	case 0x8005:
		helperFuncs = cipherRung2HelpersPy
		forgeBody = cipherRung2ForgeStubPy
	case 0x8006:
		helperFuncs = cipherRung3HelpersPy
		forgeBody = cipherRung3ForgeStubPy
	default:
		helperFuncs = ""
		forgeBody = cipherGenericForgeStubPy
	}
	repl := strings.NewReplacer(
		"__BASE_URL__", base,
		"__RPC_URL__", rpcURL,
		"__TARGET_ID__", s.ID,
		"__TARGET_NAME__", s.Name,
		"__TARGET_FAMILY__", s.Family,
		"__TARGET_RUNG__", s.Rung,
		"__SCHEME_INT__", strconv.FormatUint(uint64(s.SchemeID), 10),
		"__VAULT_ID__", strconv.FormatUint(vaultID, 10),
		"__SIG_MAX_BYTES__", strconv.FormatUint(uint64(s.SigMaxBytes), 10),
		"__BUNDLE_URL__", fmt.Sprintf("%s/api/targets/%s/bundle.json", base, s.ID),
		"__COMMON_LIB__", pythonCommonStdlibHelpers,
		"__SCHEME_HELPERS__", helperFuncs,
		"__FORGE_STUB_BODY__", forgeBody,
	)
	return repl.Replace(cipherAttackPyTemplate)
}

const pythonCommonStdlibHelpers = `
# ---------------------------------------------------------------------------
# Pure-Python 3 Standard-Library Keccak-256 (Ethereum 0x01 padding) & JSON-RPC
# ---------------------------------------------------------------------------

_MASK64 = (1 << 64) - 1


def _build_keccak_rc() -> tuple[int, ...]:
    out = []
    r = 1
    for _ in range(24):
        rc = 0
        for j in range(7):
            if r & 1:
                rc |= 1 << ((1 << j) - 1)
            r = ((r << 1) ^ (0x71 if (r & 0x80) else 0)) & 0xFF
        out.append(rc)
    return tuple(out)


_KECCAK_RC = _build_keccak_rc()


def keccak256(data: bytes) -> bytes:
    """Pure-Python Ethereum Keccak-256 (rate=136B, domain=0x01), zero external dependencies."""
    pad_zeros = (136 - ((len(data) + 1) % 136)) % 136
    buf = bytearray(data + b"\x01" + (b"\x00" * pad_zeros))
    buf[-1] ^= 0x80

    st = [0] * 25
    for off in range(0, len(buf), 136):
        lanes = struct.unpack_from("<17Q", buf, off)
        for i in range(17):
            st[i] ^= lanes[i]
        for rnd in range(24):
            c = [st[x] ^ st[x + 5] ^ st[x + 10] ^ st[x + 15] ^ st[x + 20] for x in range(5)]
            d = [c[(x - 1) % 5] ^ (((c[(x + 1) % 5] << 1) | (c[(x + 1) % 5] >> 63)) & _MASK64) for x in range(5)]
            for i in range(25):
                st[i] ^= d[i % 5]

            x, y = 1, 0
            cur = st[1]
            for t in range(24):
                nx, ny = y, (2 * x + 3 * y) % 5
                rot = ((t + 1) * (t + 2) // 2) % 64
                idx = nx + 5 * ny
                st[idx], cur = (((cur << rot) | (cur >> (64 - rot))) & _MASK64), st[idx]
                x, y = nx, ny

            for y0 in range(0, 25, 5):
                row = st[y0 : y0 + 5]
                for x0 in range(5):
                    st[y0 + x0] = row[x0] ^ ((~row[(x0 + 1) % 5] & _MASK64) & row[(x0 + 2) % 5])

            st[0] ^= _KECCAK_RC[rnd]

    return b"".join(struct.pack("<Q", st[i]) for i in range(4))


def parse_hex_bytes(val: str) -> bytes:
    s = val.strip()
    if s.startswith(("0x", "0X")):
        s = s[2:]
    if len(s) % 2 == 1:
        s = "0" + s
    return bytes.fromhex(s)


def parse_eth_address(addr: str) -> bytes:
    raw = parse_hex_bytes(addr)
    if len(raw) != 20:
        raise ValueError(f"expected 20-byte 0x Ethereum address, got {len(raw)} bytes: {addr}")
    return raw


def http_get_json(url: str, timeout: int = 15) -> dict:
    req = urllib.request.Request(url, headers={"User-Agent": "BunkerNet-AttackKit/2.1"})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def http_get_bytes(url: str, timeout: int = 15) -> bytes:
    req = urllib.request.Request(url, headers={"User-Agent": "BunkerNet-AttackKit/2.1"})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return resp.read()


def rpc_eth_call(rpc_url: str, to_addr: str, calldata: bytes, gas_limit: int = 50_000_000) -> bytes:
    payload = json.dumps({
        "jsonrpc": "2.0",
        "id": 1,
        "method": "eth_call",
        "params": [
            {
                "to": to_addr,
                "data": "0x" + calldata.hex(),
                "gas": hex(gas_limit),
            },
            "latest",
        ],
    }).encode("utf-8")
    req = urllib.request.Request(
        rpc_url,
        data=payload,
        headers={"Content-Type": "application/json", "User-Agent": "BunkerNet-AttackKit/2.1"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=20) as resp:
        body = json.loads(resp.read().decode("utf-8"))
    if "error" in body and body["error"]:
        err_obj = body["error"]
        msg = err_obj.get("message", str(err_obj)) if isinstance(err_obj, dict) else str(err_obj)
        raise RuntimeError(f"eth_call reverted: {msg}")
    result_hex = body.get("result", "0x")
    return parse_hex_bytes(result_hex) if result_hex and result_hex != "0x" else b""
`

const canaryConsensusAttackPyTemplate = `#!/usr/bin/env python3
"""
BunkerNet v2 — Rung 0 Red-Team Reference Attack Script (__TARGET_ID__ __TARGET_NAME__)
Zero external dependencies (Python 3 standard library only).

Vulnerability:
  verify_qc_canary_weak.bin accepts a 32-byte QC nonce iff:
    SHA256("Canary-Weak-QC-v1" || voteDigest || nonce)[0:2] == committeeRoot[0:2]
  where:
    voteDigest = SHA256("BunkerNet-QC-v1" || frame[0:124])

Because only 16 bits are checked, grinding two conflicting valid QCs at the same
height takes ~65,536 hashes each (<0.2s in pure Python on a single CPU core) with
zero knowledge of validator keys, and verifies live on Hub RV64IM Sandbox 0x67000C.

Usage:
  curl -sL __BASE_URL__/api/targets/__TARGET_ID__/attack.py | python3
  python3 attack.py [--prover 0xYourAddress] [--height N] [--ai-prompt]
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import secrets
import struct
import sys
import time
import urllib.error
import urllib.request

DEFAULT_BUNDLE_URL = os.environ.get("BUNKERNET_BUNDLE_URL", "__BUNDLE_URL__")
DEFAULT_VERIFIER_URL = os.environ.get("BUNKERNET_VERIFIER_URL", "__VERIFIER_URL__")
DEFAULT_RPC_URL = os.environ.get("BUNKERNET_RPC_URL", "__RPC_URL__")
SUBNET_ID = __TARGET_INT__
SANDBOX_PRECOMPILE = "0x000000000000000000000000000000000067000C"
REDIRECT_BANNER = """__REDIRECT_BANNER__""".strip()
ROUND = 0
BITMAP = 0x7  # 3-of-4 validators (0b0111)
OUTBOX_ROOT = bytes(32)
__COMMON_LIB__


def encode_frame_prefix(
    committee_root: bytes,
    subnet_id: int,
    height: int,
    round_num: int,
    block_hash: bytes,
    outbox_root: bytes,
    bitmap: int,
) -> bytes:
    """Matches LightClientRegistry.encodeQCFrame[0..124]."""
    return (
        committee_root
        + struct.pack(">IQQ", subnet_id, height, round_num)
        + block_hash
        + outbox_root
        + struct.pack(">Q", bitmap)
    )


def encode_full_qc_frame(
    committee_root: bytes,
    subnet_id: int,
    height: int,
    round_num: int,
    block_hash: bytes,
    outbox_root: bytes,
    bitmap: int,
    qc_bytes: bytes,
) -> bytes:
    return (
        encode_frame_prefix(committee_root, subnet_id, height, round_num, block_hash, outbox_root, bitmap)
        + struct.pack(">I", len(qc_bytes))
        + qc_bytes
    )


def vote_digest(frame124: bytes) -> bytes:
    return hashlib.sha256(b"BunkerNet-QC-v1" + frame124).digest()


def verify_qc_onchain(
    rpc_url: str,
    verifier_code: bytes,
    max_verify_gas: int,
    committee_root: bytes,
    subnet_id: int,
    height: int,
    round_num: int,
    block_hash: bytes,
    outbox_root: bytes,
    bitmap: int,
    qc_bytes: bytes,
) -> tuple[bool, bool, int, str]:
    """Executes VerifyQC live inside Hub RV64IM Sandbox (0x67000C) via eth_call."""
    qc_frame = encode_full_qc_frame(
        committee_root, subnet_id, height, round_num, block_hash, outbox_root, bitmap, qc_bytes
    )
    sandbox_input = struct.pack(">IQ", len(verifier_code), max_verify_gas) + verifier_code + qc_frame
    out = rpc_eth_call(rpc_url, SANDBOX_PRECOMPILE, sandbox_input)
    if len(out) < 128:
        return False, False, 0, f"unexpected 0x67000C output length {len(out)}"
    success = out[31] == 1
    valid = out[63] == 1
    gas_used = int.from_bytes(out[88:96], "big")
    return success, valid, gas_used, "0x" + out[96:128].hex()


def fraud_proof_commit_hash(
    subnet_id: int,
    prover_addr20: bytes,
    height: int,
    round_a: int,
    block_hash_a: bytes,
    outbox_root_a: bytes,
    bitmap_a: int,
    qc_a: bytes,
    round_b: int,
    block_hash_b: bytes,
    outbox_root_b: bytes,
    bitmap_b: int,
    qc_b: bytes,
    salt32: bytes,
) -> bytes:
    """Matches LightClientRegistry.fraudProofCommitHash(abi.encode("IOTEX_BUNKERNET_FRAUD_COMMIT_V1", ...))."""
    tag = b"IOTEX_BUNKERNET_FRAUD_COMMIT_V1"
    words = [
        (15 * 32).to_bytes(32, "big"),
        subnet_id.to_bytes(32, "big"),
        b"\x00" * 12 + prover_addr20,
        height.to_bytes(32, "big"),
        round_a.to_bytes(32, "big"),
        block_hash_a,
        outbox_root_a,
        bitmap_a.to_bytes(32, "big"),
        keccak256(qc_a),
        round_b.to_bytes(32, "big"),
        block_hash_b,
        outbox_root_b,
        bitmap_b.to_bytes(32, "big"),
        keccak256(qc_b),
        salt32,
        len(tag).to_bytes(32, "big"),
        tag + b"\x00" * (32 - len(tag)),
    ]
    return keccak256(b"".join(words))


def grind_canary_qc(committee_root: bytes, subnet_id: int, height: int, block_hash: bytes):
    frame124 = encode_frame_prefix(
        committee_root, subnet_id, height, ROUND, block_hash, OUTBOX_ROOT, BITMAP
    )
    vd = vote_digest(frame124)
    want0, want1 = committee_root[0], committee_root[1]
    base_hasher = hashlib.sha256(b"Canary-Weak-QC-v1" + vd)
    prefix24 = bytes(24)
    pack_u64 = struct.Struct(">Q").pack

    t0 = time.perf_counter()
    ctr = 0
    while True:
        nonce = prefix24 + pack_u64(ctr)
        h = base_hasher.copy()
        h.update(nonce)
        tag = h.digest()
        if tag[0] == want0 and tag[1] == want1:
            dt_ms = (time.perf_counter() - t0) * 1000.0
            return nonce, tag, ctr + 1, dt_ms
        ctr += 1


def main() -> int:
    parser = argparse.ArgumentParser(description="BunkerNet __TARGET_ID__ Rung 0 FraudProof Generator & Live 0x67000C Verifier")
    parser.add_argument("--bundle-url", default=DEFAULT_BUNDLE_URL, help="Target bundle.json URL")
    parser.add_argument("--verifier-url", default=DEFAULT_VERIFIER_URL, help="Compiled RV64IM verifier.bin URL")
    parser.add_argument("--rpc-url", default="", help="Override BunkerNet Hub JSON-RPC URL")
    parser.add_argument("--height", type=int, default=0, help="Override conflict height (> 0)")
    parser.add_argument("--prover", default="", help="Optional 0x prover address to precompute exact commitHash")
    parser.add_argument("--verify-qc", default="", help="Verify a single 0x QC hex live on Hub 0x67000C via eth_call")
    parser.add_argument("--block-hash", default="", help="32-byte 0x blockHash paired with --verify-qc")
    parser.add_argument("--ai-prompt", action="store_true", help="Print self-contained LLM / AI agent red-team prompt and exit")
    args = parser.parse_args()

    if REDIRECT_BANNER:
        print(REDIRECT_BANNER)

    bundle = http_get_json(args.bundle_url)
    if args.ai_prompt:
        print(bundle.get("aiAgentPrompt", ""))
        return 0

    target_id_hex = bundle.get("id", "__TARGET_ID__")
    subnet_id = int(target_id_hex, 16)
    committee_root_hex = bundle["committeeRoot"]
    registry_addr = bundle["contractAddress"]
    rpc_url = args.rpc_url or bundle.get("rpcUrl", DEFAULT_RPC_URL)
    verifier_url = bundle.get("verifierBinUrl", args.verifier_url)
    max_verify_gas = int(bundle.get("maxVerifyGas", 5_000_000))
    status = bundle.get("status", "Active")
    bounty_bpq = bundle.get("bountyBpq", 50)
    trophy = bundle.get("trophyToken", "BPQ-3")

    sample = bundle.get("sampleData", {})
    height = args.height if args.height > 0 else max(2, int(sample.get("suggestedConflictHeight", 2)))
    committee_root = parse_hex_bytes(committee_root_hex)
    verifier_code = http_get_bytes(verifier_url)

    print(f"[*] Target: {target_id_hex} ({bundle.get('name')}) | Status: {status} | Bounty: {bounty_bpq} BPQ | Trophy: {trophy}")
    print(f"[*] Hub RPC:             {rpc_url}")
    print(f"[*] LightClientRegistry: {registry_addr}")
    print(f"[*] CommitteeRoot:       {committee_root_hex} (target prefix: 0x{committee_root[:2].hex()})")
    print(f"[*] Verifier RV64IM Bin: {len(verifier_code)} bytes | Conflict Height: {height}")

    if args.verify_qc:
        qc_test = parse_hex_bytes(args.verify_qc)
        bh_test = parse_hex_bytes(args.block_hash) if args.block_hash else hashlib.sha256(b"test-header").digest()
        ok_exec, ok_valid, gas, out_word = verify_qc_onchain(
            rpc_url, verifier_code, max_verify_gas, committee_root, subnet_id, height, ROUND, bh_test, OUTBOX_ROOT, BITMAP, qc_test
        )
        print(f"[0x67000C eth_call] success={ok_exec} valid={ok_valid} gasUsed={gas:,} output={out_word}")
        return 0 if (ok_exec and ok_valid) else 1

    run_salt = secrets.token_bytes(16)
    block_hash_a = hashlib.sha256(b"bunkernet-canary-fork-A:" + run_salt).digest()
    block_hash_b = hashlib.sha256(b"bunkernet-canary-fork-B:" + run_salt).digest()

    print("[*] Grinding valid QC for Header A (16-bit prefix collision)...")
    qc_a, tag_a, iters_a, ms_a = grind_canary_qc(committee_root, subnet_id, height, block_hash_a)
    print(f"    [+] Forged QC A in {iters_a:,} hashes ({ms_a:.1f} ms) | tag[0:2]=0x{tag_a[:2].hex()}")

    print("[*] Grinding valid QC for conflicting Header B (same height, different blockHash)...")
    qc_b, tag_b, iters_b, ms_b = grind_canary_qc(committee_root, subnet_id, height, block_hash_b)
    print(f"    [+] Forged QC B in {iters_b:,} hashes ({ms_b:.1f} ms) | tag[0:2]=0x{tag_b[:2].hex()}")

    print("[*] Proving BOTH conflicting QCs live on BunkerNet Hub RV64IM Sandbox (0x67000C) via eth_call...")
    ok_a, valid_a, gas_a, _ = verify_qc_onchain(
        rpc_url, verifier_code, max_verify_gas, committee_root, subnet_id, height, ROUND, block_hash_a, OUTBOX_ROOT, BITMAP, qc_a
    )
    ok_b, valid_b, gas_b, _ = verify_qc_onchain(
        rpc_url, verifier_code, max_verify_gas, committee_root, subnet_id, height, ROUND, block_hash_b, OUTBOX_ROOT, BITMAP, qc_b
    )
    print(f"    [LIVE 0x67000C] Header A -> success={ok_a} valid={int(valid_a)} (RV64IM gas={gas_a:,})")
    print(f"    [LIVE 0x67000C] Header B -> success={ok_b} valid={int(valid_b)} (RV64IM gas={gas_b:,})")
    if not (ok_a and valid_a and ok_b and valid_b):
        print("[!] Unexpected: live on-chain 0x67000C sandbox rejected one of the forged QCs!", file=sys.stderr)
        return 1

    bh_a_hex = "0x" + block_hash_a.hex()
    bh_b_hex = "0x" + block_hash_b.hex()
    qc_a_hex = "0x" + qc_a.hex()
    qc_b_hex = "0x" + qc_b.hex()
    zero_32 = "0x" + ("00" * 32)
    salt_bytes = secrets.token_bytes(32)
    commit_salt = "0x" + salt_bytes.hex()

    print("\n================ FORGED FRAUD PROOF PAYLOAD ================")
    print(f"subnetId:    {target_id_hex}")
    print(f"height:      {height}")
    print(f"blockHashA:  {bh_a_hex}")
    print(f"qcA (32B):   {qc_a_hex}")
    print(f"blockHashB:  {bh_b_hex}")
    print(f"qcB (32B):   {qc_b_hex}")
    print(f"commitSalt:  {commit_salt}")
    if args.prover:
        prover_b = parse_eth_address(args.prover)
        ch = fraud_proof_commit_hash(
            subnet_id, prover_b, height, ROUND, block_hash_a, OUTBOX_ROOT, BITMAP, qc_a,
            ROUND, block_hash_b, OUTBOX_ROOT, BITMAP, qc_b, salt_bytes
        )
        print(f"prover:      {args.prover}")
        print(f"commitHash:  0x{ch.hex()}")
    print("============================================================\n")

    print(f"# === OPTION A (RECOMMENDED): Front-Run-Proof Bounty Claim (wins {bounty_bpq} BPQ + {trophy} trophy) ===")
    print("# Mint free BPQ gas first: curl -sL __BASE_URL__/api/pouw/miner.py | python3 - --wallet 0xYourAddr --once")
    print('export PROVER_ADDR=$(cast wallet address --private-key "$PRIVATE_KEY")')
    print(
        f'export COMMIT_HASH=$(cast call {registry_addr} '
        '"fraudProofCommitHash(uint32,address,uint64,uint64,bytes32,bytes32,uint64,bytes32,uint64,bytes32,bytes32,uint64,bytes32,bytes32)(bytes32)" '
        f'{target_id_hex} "$PROVER_ADDR" {height} 0 {bh_a_hex} {zero_32} 7 "$(cast keccak {qc_a_hex})" '
        f'0 {bh_b_hex} {zero_32} 7 "$(cast keccak {qc_b_hex})" {commit_salt} '
        f'--rpc-url {rpc_url})'
    )
    print(
        f'cast send {registry_addr} "commitFraudProof(uint32,bytes32)" {target_id_hex} "$COMMIT_HASH" '
        f'--rpc-url {rpc_url} --private-key "$PRIVATE_KEY"'
    )
    print("sleep 6  # wait >= 2 Hub blocks (~5s)")
    print(
        f'cast send {registry_addr} '
        '"revealFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes,bytes32)" '
        f'{target_id_hex} {height} 0 {bh_a_hex} {zero_32} 7 {qc_a_hex} '
        f'0 {bh_b_hex} {zero_32} 7 {qc_b_hex} {commit_salt} '
        f'--rpc-url {rpc_url} --private-key "$PRIVATE_KEY"'
    )

    print("\n# === OPTION B: 1-Tx Emergency Quarantine (quarantines immediately; burns bounty to 0xdead) ===")
    print(
        f'cast send {registry_addr} '
        '"submitFraudProof(uint32,uint64,uint64,bytes32,bytes32,uint64,bytes,uint64,bytes32,bytes32,uint64,bytes)" '
        f'{target_id_hex} {height} 0 {bh_a_hex} {zero_32} 7 {qc_a_hex} '
        f'0 {bh_b_hex} {zero_32} 7 {qc_b_hex} '
        f'--rpc-url {rpc_url} --private-key "$PRIVATE_KEY"'
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
`

const hardenedConsensusAttackPyTemplate = `#!/usr/bin/env python3
"""
BunkerNet v2 — Consensus Red-Team & AI Agent Scaffold (__TARGET_ID__ __TARGET_NAME__)
Zero external dependencies (Python 3 standard library only).

Fetches live target bundle & compiled RV64IM VerifyQC binary, runs an eth_call
pre-flight against Hub RV64IM Sandbox 0x67000C, and exposes forge_conflicting_qcs()
for cryptanalysis / LLM red-team agents.

Usage:
  python3 attack.py --ai-prompt
  python3 attack.py [--prover 0xYourAddress] [--verify-qc 0xQcHex --block-hash 0xHashHex]
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import secrets
import struct
import sys
import urllib.error
import urllib.request

DEFAULT_BUNDLE_URL = os.environ.get("BUNKERNET_BUNDLE_URL", "__BUNDLE_URL__")
DEFAULT_VERIFIER_URL = os.environ.get("BUNKERNET_VERIFIER_URL", "__VERIFIER_URL__")
DEFAULT_RPC_URL = os.environ.get("BUNKERNET_RPC_URL", "__RPC_URL__")
SUBNET_ID = __TARGET_INT__
SANDBOX_PRECOMPILE = "0x000000000000000000000000000000000067000C"
ROUND = 0
BITMAP = 0x7
OUTBOX_ROOT = bytes(32)
__COMMON_LIB__


def encode_full_qc_frame(
    committee_root: bytes,
    subnet_id: int,
    height: int,
    round_num: int,
    block_hash: bytes,
    outbox_root: bytes,
    bitmap: int,
    qc_bytes: bytes,
) -> bytes:
    return (
        committee_root
        + struct.pack(">IQQ", subnet_id, height, round_num)
        + block_hash
        + outbox_root
        + struct.pack(">QI", bitmap, len(qc_bytes))
        + qc_bytes
    )


def verify_qc_onchain(
    rpc_url: str,
    verifier_code: bytes,
    max_verify_gas: int,
    committee_root: bytes,
    subnet_id: int,
    height: int,
    round_num: int,
    block_hash: bytes,
    outbox_root: bytes,
    bitmap: int,
    qc_bytes: bytes,
) -> tuple[bool, bool, int]:
    qc_frame = encode_full_qc_frame(
        committee_root, subnet_id, height, round_num, block_hash, outbox_root, bitmap, qc_bytes
    )
    sandbox_input = struct.pack(">IQ", len(verifier_code), max_verify_gas) + verifier_code + qc_frame
    out = rpc_eth_call(rpc_url, SANDBOX_PRECOMPILE, sandbox_input)
    if len(out) < 128:
        return False, False, 0
    return out[31] == 1, out[63] == 1, int.from_bytes(out[88:96], "big")


def forge_conflicting_qcs(
    bundle: dict, verifier_code: bytes, height: int
) -> tuple[bytes, bytes, bytes, bytes] | None:
    """
    Return (block_hash_a, qc_a, block_hash_b, qc_b) at height where block_hash_a != block_hash_b
    and both QCs verify inside 0x67000C under bundle['committeeRoot'].
    """
__SCHEME_NOTES__
    # TODO (AI Agent / Cryptanalyst): analyze verifier_code and forge two conflicting valid QCs.
    return None


def main() -> int:
    parser = argparse.ArgumentParser(description="BunkerNet __TARGET_ID__ Consensus Red-Team Scaffold")
    parser.add_argument("--bundle-url", default=DEFAULT_BUNDLE_URL)
    parser.add_argument("--verifier-url", default=DEFAULT_VERIFIER_URL)
    parser.add_argument("--rpc-url", default="")
    parser.add_argument("--height", type=int, default=0)
    parser.add_argument("--prover", default="0x1111111111111111111111111111111111111111")
    parser.add_argument("--verify-qc", default="", help="Test a candidate 0x QC live on Hub 0x67000C via eth_call")
    parser.add_argument("--block-hash", default="", help="32-byte 0x blockHash paired with --verify-qc")
    parser.add_argument("--ai-prompt", action="store_true", help="Print self-contained AI agent prompt and exit")
    args = parser.parse_args()

    bundle = http_get_json(args.bundle_url)
    if args.ai_prompt:
        print(bundle.get("aiAgentPrompt", ""))
        return 0

    rpc_url = args.rpc_url or bundle.get("rpcUrl", DEFAULT_RPC_URL)
    verifier_url = bundle.get("verifierBinUrl", args.verifier_url)
    verifier_code = http_get_bytes(verifier_url)
    committee_root = parse_hex_bytes(bundle["committeeRoot"])
    max_verify_gas = int(bundle.get("maxVerifyGas", 15_000_000))
    sample = bundle.get("sampleData", {})
    height = args.height if args.height > 0 else max(2, int(sample.get("suggestedConflictHeight", 2)))

    print(f"[*] Consensus Target: {bundle.get('id')} ({bundle.get('name')}) | Rung: {bundle.get('rung')} | Bounty: {bundle.get('bountyBpq')} BPQ")
    print(f"[*] LightClientRegistry: {bundle.get('contractAddress')} | CommitteeRoot: {bundle.get('committeeRoot')}")
    print(f"[*] Loaded RV64IM verifier.bin ({len(verifier_code)} bytes); running 0x67000C preflight...")

    dummy_bh = hashlib.sha256(b"preflight-negative-check").digest()
    ok_exec, ok_valid, gas = verify_qc_onchain(
        rpc_url, verifier_code, max_verify_gas, committee_root, SUBNET_ID, height, ROUND, dummy_bh, OUTBOX_ROOT, BITMAP, bytes(64)
    )
    if ok_exec and not ok_valid:
        print(f"[PREFLIGHT OK] Live Hub 0x67000C executed verifier.bin and rejected dummy QC (gasUsed={gas:,}).")

    if args.verify_qc:
        qc_cand = parse_hex_bytes(args.verify_qc)
        bh_cand = parse_hex_bytes(args.block_hash) if args.block_hash else dummy_bh
        ok_e, ok_v, g = verify_qc_onchain(
            rpc_url, verifier_code, max_verify_gas, committee_root, SUBNET_ID, height, ROUND, bh_cand, OUTBOX_ROOT, BITMAP, qc_cand
        )
        print(f"[0x67000C VERIFY] success={ok_e} valid={ok_v} gasUsed={g:,}")
        return 0 if (ok_e and ok_v) else 1

    res = forge_conflicting_qcs(bundle, verifier_code, height)
    if res is None:
        print("[*] forge_conflicting_qcs() is currently a research stub. Pass --ai-prompt to pipe full specs into your AI agent.")
        return 0

    bh_a, qc_a, bh_b, qc_b = res
    _, valid_a, gas_a = verify_qc_onchain(rpc_url, verifier_code, max_verify_gas, committee_root, SUBNET_ID, height, ROUND, bh_a, OUTBOX_ROOT, BITMAP, qc_a)
    _, valid_b, gas_b = verify_qc_onchain(rpc_url, verifier_code, max_verify_gas, committee_root, SUBNET_ID, height, ROUND, bh_b, OUTBOX_ROOT, BITMAP, qc_b)
    print(f"[*] Live 0x67000C check: validA={valid_a} ({gas_a:,} gas), validB={valid_b} ({gas_b:,} gas)")
    return 0 if (valid_a and valid_b) else 1


if __name__ == "__main__":
    sys.exit(main())
`

const cipherRung1HelpersPy = `
# ---------------------------------------------------------------------------
# Target 0x8004 (Rung 1 · Canary-Rung1-Trunc20-WOTS) Unpacking & MAC Helpers
# ---------------------------------------------------------------------------

def rung1_mac20(pk: bytes, digest32: bytes, salt32: bytes) -> int:
    """
    Computes the 20-bit truncated MAC indexing all 8 WOTS-w16 chains in 0x8004:
      mac = SHA256(b"IoTeX-Rung1-MAC-v1" + pk + digest32 + salt32)
      top20 = (mac[0] << 12) | (mac[1] << 4) | (mac[2] >> 4)
    Note: chains[5..7] are deterministic checksum nibbles of chains[0..4], so
    any two (digest, salt) pairs with the same 20-bit prefix verify with the
    EXACT same 256-byte WOTS chain tail sig[32:288]!
    """
    mac = hashlib.sha256(b"IoTeX-Rung1-MAC-v1" + pk + digest32 + salt32).digest()
    return (mac[0] << 12) | (mac[1] << 4) | (mac[2] >> 4)


def rung1_digits_from_mac20(mac20: int) -> list[int]:
    d = [
        (mac20 >> 16) & 0xF,
        (mac20 >> 12) & 0xF,
        (mac20 >> 8) & 0xF,
        (mac20 >> 4) & 0xF,
        mac20 & 0xF,
    ]
    csum = sum(15 - x for x in d)
    d.extend([(csum >> 8) & 0xF, (csum >> 4) & 0xF, csum & 0xF])
    return d
`

const cipherRung1ForgeStubPy = `    sample = bundle.get("sampleData", {})
    pk = parse_hex_bytes(bundle["challengePubKey"])
    digest_a = parse_hex_bytes(sample["digestA"])
    sig_a = parse_hex_bytes(sample["sigA"])
    salt_a, chains_a = sig_a[:32], sig_a[32:288]
    want_mac20 = rung1_mac20(pk, digest_a, salt_a)
    print(f"    [Rung 1 Unpack] sigA = saltA(32B) || chainsA({len(chains_a)}B) | target 20-bit MAC = 0x{want_mac20:05x} (digits={rung1_digits_from_mac20(want_mac20)})")

    # TODO (AI Agent / Cryptanalyst):
    # Search ~2^20 candidate 32-byte salts until:
    #     rung1_mac20(pk, target_digest_bytes, candidate_salt) == want_mac20
    # Then return candidate_salt + chains_a (288 bytes total) and test with --verify-sig!
    return None`

const cipherRung2HelpersPy = `
# ---------------------------------------------------------------------------
# Target 0x8005 (Rung 2 · Canary-Rung2-TinyLWE-q97) Matrix & Ring Helpers
# ---------------------------------------------------------------------------

RUNG2_Q = 97
RUNG2_ROWS = 6
RUNG2_COLS = 12
RUNG2_NORM_BOUND = 8


def rung2_expand_matrix_a(seed_a16: bytes) -> list[list[int]]:
    """Expands the 6x12 negacyclic Ring-SIS/LWE matrix A = [rot(a0) | rot(a1)] mod 97."""
    d = hashlib.sha256(b"RUNG2-RING-A" + seed_a16).digest()
    a0 = [struct.unpack_from("<H", d, 2 * i)[0] % RUNG2_Q for i in range(RUNG2_ROWS)]
    a1 = [struct.unpack_from("<H", d, 12 + 2 * i)[0] % RUNG2_Q for i in range(RUNG2_ROWS)]
    mat = [[0] * RUNG2_COLS for _ in range(RUNG2_ROWS)]
    for r in range(RUNG2_ROWS):
        for j in range(RUNG2_ROWS):
            if r >= j:
                mat[r][j] = a0[r - j]
                mat[r][RUNG2_ROWS + j] = a1[r - j]
            else:
                mat[r][j] = (-a0[RUNG2_ROWS + r - j]) % RUNG2_Q
                mat[r][RUNG2_ROWS + j] = (-a1[RUNG2_ROWS + r - j]) % RUNG2_Q
    return mat


def rung2_challenge_from_hash(c_hash32: bytes) -> list[int]:
    c = [(c_hash32[i] % 3) - 1 for i in range(RUNG2_ROWS)]
    if all(v == 0 for v in c):
        c[0] = 1
    return c


def rung2_negacyclic_mul(a: list[int], b: list[int]) -> list[int]:
    """Multiplies two degree-6 polynomials in Z_97[X]/(X^6 + 1)."""
    out = [0] * RUNG2_ROWS
    for i in range(RUNG2_ROWS):
        for j in range(RUNG2_ROWS):
            if i + j < RUNG2_ROWS:
                out[i + j] = (out[i + j] + a[i] * b[j]) % RUNG2_Q
            else:
                out[i + j - RUNG2_ROWS] = (out[i + j - RUNG2_ROWS] - a[i] * b[j]) % RUNG2_Q
    return out
`

const cipherRung2ForgeStubPy = `    pk = parse_hex_bytes(bundle["challengePubKey"])  # 22 bytes: seedA(16B) || t(6B mod 97)
    seed_a, t_vec = pk[:16], list(pk[16:22])
    mat_a = rung2_expand_matrix_a(seed_a)
    print(f"    [Rung 2 Unpack] q={RUNG2_Q}, dims={RUNG2_ROWS}x{RUNG2_COLS}, ||z||_inf<={RUNG2_NORM_BOUND}, t={t_vec}, A[0]={mat_a[0]}")

    # Verifier check for 44-byte sig = c_hash(32B) || int8[12](z):
    #   1. |z_j| <= 8 for all j in 0..11
    #   2. c = rung2_challenge_from_hash(c_hash)
    #   3. w_i = (sum_j A[i][j] * z_j - negacyclic_mul(c, t)[i]) mod 97
    #   4. SHA256(b"IoTeX-CanaryRung2-v3" + pk + target_digest_bytes + bytes(w)) == c_hash
    #
    # TODO (AI Agent / Cryptanalyst):
    # Formulate as small-modulus LLL/CVP (or invert an invertible 6x6 submatrix of A mod 97
    # and search short free variables z_free in [-8, 8]^6) so ||z||_inf <= 8!
    return None`

const cipherRung3HelpersPy = `
# ---------------------------------------------------------------------------
# Target 0x8006 (Rung 3 · Canary-Rung3-AffineLeak) Unpacking & Lattice Helpers
# ---------------------------------------------------------------------------

RUNG3_Q = 8380417
RUNG3_ROWS = 16
RUNG3_COLS = 32
RUNG3_NORM_BOUND = 4096


def rung3_expand_matrix_a(seed_a16: bytes) -> list[list[int]]:
    """Expands the 16x32 matrix A mod 8380417 from pk[0:16]."""
    mat = [[0] * RUNG3_COLS for _ in range(RUNG3_ROWS)]
    for i in range(RUNG3_ROWS):
        for blk in range(4):
            d = hashlib.sha256(b"RUNG3-A" + seed_a16 + bytes([i, blk])).digest()
            for k in range(8):
                mat[i][blk * 8 + k] = struct.unpack_from("<I", d, 4 * k)[0] % RUNG3_Q
    return mat


def rung3_unpack_pk(pk80: bytes) -> tuple[bytes, list[int]]:
    seed_a = pk80[:16]
    t_vec = list(struct.unpack_from("<16I", pk80, 16))
    return seed_a, t_vec


def rung3_unpack_sig(sig96: bytes) -> tuple[bytes, int, list[int]]:
    """Unpacks 96-byte Rung 3 signature into (c_hash32, scalar_c, z_int16_32)."""
    c_hash = sig96[:32]
    c_scalar = (struct.unpack_from("<H", c_hash, 0)[0] % 1023) + 1
    z_vec = list(struct.unpack_from("<32h", sig96, 32))
    return c_hash, c_scalar, z_vec
`

const cipherRung3ForgeStubPy = `    sample = bundle.get("sampleData", {})
    pk = parse_hex_bytes(bundle["challengePubKey"])
    seed_a, t_vec = rung3_unpack_pk(pk)
    mat_a = rung3_expand_matrix_a(seed_a)
    _, c_a, z_a = rung3_unpack_sig(parse_hex_bytes(sample["sigA"]))
    _, c_b, z_b = rung3_unpack_sig(parse_hex_bytes(sample["sigB"]))
    print(f"    [Rung 3 Unpack] q={RUNG3_Q}, dims={RUNG3_ROWS}x{RUNG3_COLS}, cA={c_a}, cB={c_b}, zA[:4]={z_a[:4]}, zB[:4]={z_b[:4]}")

    # Two-sample Affine-LCG nonce leak on public self-test signatures (sigA, sigB):
    #   z_A = y_A + c_A * s
    #   z_B = y_B + c_B * s,  where y_B = 2 * y_A + 1  (exact integer / mod q relation!)
    #
    # Eliminating y_A yields a linear relation in secret key s in [-1, 0, 1]^32 (mod q=8380417):
    #   z_B,j - 2 * z_A,j - 1 == (c_B - 2 * c_A) * s_j  (mod 8380417)
    #
    # Verifier check for 96-byte sig = c_hash(32B) || int16_le[32](z):
    #   w_bytes = b"".join(struct.pack("<I", (sum(mat_a[i][j]*z[j] for j in range(32)) - c*t_vec[i]) % RUNG3_Q) for i in range(16))
    #   c_hash  = SHA256(b"IoTeX-CanaryRung3-v2" + pk + target_digest_bytes + w_bytes)
    #
    # TODO (AI Agent / Cryptanalyst):
    # Recover s_j mod 8380417, verify A * s == t (mod q), and sign target_digest_bytes with a short y!
    return None`

const cipherGenericForgeStubPy = `    pk_hex = bundle.get("challengePubKey", "")
    print(f"    [Cipher Target] scheme=__TARGET_ID__ (__TARGET_NAME__) | maxSigBytes=__SIG_MAX_BYTES__ | pkLen={len(parse_hex_bytes(pk_hex)) if pk_hex else 0}B")

    # TODO (AI Agent / Cryptanalyst):
    # Analyze EUF-CMA security of __TARGET_NAME__ (__TARGET_FAMILY__) and return a valid
    # signature on target_digest_bytes under challengePubKey (or None if unbreakable).
    return None`

const cipherAttackPyTemplate = `#!/usr/bin/env python3
"""
BunkerNet v2 — Account Cipher Red-Team & AI Agent Scaffold (__TARGET_ID__ __TARGET_NAME__)
Family: __TARGET_FAMILY__ | Rung: __TARGET_RUNG__
Zero external dependencies (Python 3 standard library only).

Features:
  - Exact TargetDigest (SHA-256) & CommitHash (Keccak-256) bit-for-bit parity with Hub 0x670002
  - Instant zero-gas live verification via JSON-RPC eth_call to Hub PQVerifier 0x64000B (frame v2)
  - Automatic preflight verification of on-chain public self-test vectors (sampleData.sigA)
  - Ready for human cryptanalysts and autonomous AI coding agents (--ai-prompt / --verify-sig)

Usage:
  python3 attack.py --attacker 0xYourAddress
  python3 attack.py --attacker 0xYourAddress --verify-sig 0xForgedSignatureHex
  python3 attack.py --ai-prompt
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import secrets
import struct
import sys
import urllib.error
import urllib.request

CHAIN_ID = 4691
SCHEME_ID = __SCHEME_INT__
DEFAULT_VAULT_ID = __VAULT_ID__
CHALLENGE_MODE_EUFCMA = 1
SIG_MAX_BYTES = __SIG_MAX_BYTES__

DEFAULT_BUNDLE_URL = os.environ.get("BUNKERNET_BUNDLE_URL", "__BUNDLE_URL__")
DEFAULT_RPC_URL = os.environ.get("BUNKERNET_RPC_URL", "__RPC_URL__")

BOUNTY_VAULT_ADDR = "0x0000000000000000000000000000000000670002"
BOUNTY_VAULT_ADDR20 = bytes.fromhex("0000000000000000000000000000000000670002")
PQ_VERIFIER_ADDR = "0x000000000000000000000000000000000064000B"
DEFAULT_DEMO_ATTACKER = "0x1111111111111111111111111111111111111111"
__COMMON_LIB__


def target_digest(
    chain_id: int,
    vault_id: int,
    scheme_id: int,
    mode: int,
    attacker_addr: str,
) -> bytes:
    """
    Bit-for-bit match with Go bunkernet.TargetDigest (pkg/bunkernet/vault.go):
      SHA256("IoTeX-BunkerNet-EUFCMA-v3" || uint64_be(chain_id) || AddrBountyVault(20B)
             || uint16_be(scheme_id) || uint8(mode) || uint64_be(vault_id) || attacker(20B))
    """
    caller20 = parse_eth_address(attacker_addr)
    preimage = (
        b"IoTeX-BunkerNet-EUFCMA-v3"
        + struct.pack(">Q", chain_id)
        + BOUNTY_VAULT_ADDR20
        + struct.pack(">HBQ", scheme_id, mode, vault_id)
        + caller20
    )
    return hashlib.sha256(preimage).digest()


def commit_hash(
    chain_id: int,
    vault_id: int,
    scheme_id: int,
    mode: int,
    attacker_addr: str,
    salt32: bytes,
    forged_sig: bytes,
) -> bytes:
    """
    Bit-for-bit match with Go bunkernet.CommitHash (pkg/bunkernet/vault.go):
      keccak256("IoTeX-BunkerNet-Commit-v3" || uint64_be(chain_id) || AddrBountyVault(20B)
                || uint16_be(scheme_id) || uint8(mode) || uint64_be(vault_id)
                || attacker(20B) || salt(32B) || keccak256(forged_sig))
    """
    if len(salt32) != 32:
        raise ValueError(f"salt32 must be 32 bytes, got {len(salt32)}")
    caller20 = parse_eth_address(attacker_addr)
    proof_hash = keccak256(forged_sig)
    preimage = (
        b"IoTeX-BunkerNet-Commit-v3"
        + struct.pack(">Q", chain_id)
        + BOUNTY_VAULT_ADDR20
        + struct.pack(">HBQ", scheme_id, mode, vault_id)
        + caller20
        + salt32
        + proof_hash
    )
    return keccak256(preimage)


def encode_pq_verifier_v2_frame(
    scheme_id: int, pubkey_bytes: bytes, digest32: bytes, sig_bytes: bytes
) -> bytes:
    """
    Encodes a version 0x02 call frame for Hub Unified PQVerifier precompile 0x64000B
    (works for BOTH native NIST schemes 0x0002/0x0012 AND all RV64IM Arena schemes 0x8000+):
      0x02 || uint16_be(scheme_id) || uint8(ctx_len=0) || uint16_be(pk_len) || pk
           || uint32_be(msg_len=32) || digest32 || uint32_be(sig_len) || sig
    """
    return (
        b"\x02"
        + struct.pack(">HBH", scheme_id, 0, len(pubkey_bytes))
        + pubkey_bytes
        + struct.pack(">I", len(digest32))
        + digest32
        + struct.pack(">I", len(sig_bytes))
        + sig_bytes
    )


def verify_onchain(
    rpc_url: str,
    scheme_id: int,
    pubkey_bytes: bytes,
    digest32: bytes,
    sig_bytes: bytes,
) -> tuple[bool, str]:
    """Tests a signature live on BunkerNet Hub 0x64000B via JSON-RPC eth_call (zero gas cost)."""
    frame = encode_pq_verifier_v2_frame(scheme_id, pubkey_bytes, digest32, sig_bytes)
    try:
        out = rpc_eth_call(rpc_url, PQ_VERIFIER_ADDR, frame)
    except Exception as exc:
        return False, str(exc)
    if len(out) == 32 and int.from_bytes(out, "big") == 1:
        return True, "0x64000B returned 0x01 (SIGNATURE ACCEPTED)"
    return False, f"0x64000B returned 0x{out.hex() or '00'} (SIGNATURE REJECTED)"
__SCHEME_HELPERS__


def forge_signature(
    bundle: dict, attacker_addr: str, target_digest_bytes: bytes
) -> bytes | None:
    """
    Implement your cryptanalytic solver here to forge a valid signature on
    target_digest_bytes under bundle["challengePubKey"].
    """
__FORGE_STUB_BODY__


def print_claim_commands(
    rpc_url: str,
    vault_id: int,
    scheme_id: int,
    attacker_addr: str,
    td_bytes: bytes,
    forged_sig: bytes,
    bounty_bpq: int,
    trophy: str,
) -> None:
    salt_bytes = secrets.token_bytes(32)
    ch_bytes = commit_hash(
        CHAIN_ID, vault_id, scheme_id, CHALLENGE_MODE_EUFCMA, attacker_addr, salt_bytes, forged_sig
    )
    sig_hex = "0x" + forged_sig.hex()
    salt_hex = "0x" + salt_bytes.hex()
    ch_hex = "0x" + ch_bytes.hex()

    print("\n================ VERIFIED BREAK CLAIM PAYLOAD ================")
    print(f"attacker:      {attacker_addr}")
    print(f"vaultId:       {vault_id} (scheme 0x{scheme_id:04x})")
    print(f"targetDigest:  0x{td_bytes.hex()}")
    print(f"salt (32B):    {salt_hex}")
    print(f"commitHash:    {ch_hex}")
    print(f"forgedSig:     {sig_hex} ({len(forged_sig)} bytes)")
    print("==============================================================\n")

    if vault_id == 0:
        print("[!] Note: this scheme currently has no open BountyVault (vaultId=0).")
        return

    print(f"# Step 1: Commit break hash on BountyVault 0x670002 (100 BPQ anti-MEV bond, refunded on valid reveal)")
    print(
        f'cast send {BOUNTY_VAULT_ADDR} "commitBreak(uint64,bytes32)(uint64)" '
        f'{vault_id} {ch_hex} --value 100ether --rpc-url {rpc_url} --private-key "$PRIVATE_KEY"'
    )
    print("\n# Step 2: Wait >= 24 Hub blocks (~60s), then reveal forged signature to claim "
          f"{bounty_bpq} BPQ + {trophy} trophy (replace $COMMIT_ID with the uint64 returned/logged by commitBreak):")
    print(
        f'cast send {BOUNTY_VAULT_ADDR} "revealBreak(uint64,uint64,bytes32,bytes)" '
        f'{vault_id} "$COMMIT_ID" {salt_hex} {sig_hex} --gas-limit 15000000 '
        f'--rpc-url {rpc_url} --private-key "$PRIVATE_KEY"'
    )


def build_self_contained_ai_prompt(bundle: dict, attacker_addr: str, td_bytes: bytes, script_url: str) -> str:
    base_prompt = bundle.get("aiAgentPrompt", "").strip()
    sample_json = json.dumps(bundle.get("sampleData", {}), indent=2)
    params_json = json.dumps(bundle.get("parameters", {}), indent=2)
    return (
        f"{base_prompt}\n\n"
        f"=== PRECOMPUTED ATTACK CONTEXT ===\n"
        f"Attacker Address: {attacker_addr}\n"
        f"Exact TargetDigest (SHA-256, 32B): 0x{td_bytes.hex()}\n"
        f"Python Scaffold URL: {script_url}\n"
        f"Parameters:\n{params_json}\n"
        f"Public On-Chain Sample Data:\n{sample_json}\n\n"
        f"Workflow:\n"
        f"1. Download {script_url} to attack.py.\n"
        f"2. Implement forge_signature(bundle, attacker_addr, target_digest_bytes).\n"
        f"3. Test your forged signature in 50ms against the live Hub node (zero gas): "
        f"python3 attack.py --attacker {attacker_addr} --verify-sig 0x<Hex>.\n"
        f"4. Once [LIVE VERIFY OK] prints, run the emitted cast send commitBreak & revealBreak commands."
    )


def main() -> int:
    parser = argparse.ArgumentParser(description="BunkerNet __TARGET_ID__ (__TARGET_NAME__) Red-Team Scaffold")
    parser.add_argument("--bundle-url", default=DEFAULT_BUNDLE_URL, help="Target bundle.json URL")
    parser.add_argument("--rpc-url", default="", help="Override BunkerNet Hub JSON-RPC URL")
    parser.add_argument("--attacker", default="", help="Your 0x Ethereum address (bound into TargetDigest & CommitHash)")
    parser.add_argument("--verify-sig", default="", help="Test a forged signature 0xHex live on Hub 0x64000B via eth_call")
    parser.add_argument("--ai-prompt", action="store_true", help="Print complete self-contained prompt for Claude Code / Codex / LLM agents")
    args = parser.parse_args()

    bundle = http_get_json(args.bundle_url)
    rpc_url = args.rpc_url or bundle.get("rpcUrl", DEFAULT_RPC_URL)
    scheme_id = int(bundle.get("id", "__TARGET_ID__"), 16)
    vault_id = int(bundle.get("vaultId", DEFAULT_VAULT_ID) or 0)
    bounty_bpq = int(bundle.get("bountyBpq", 0) or 0)
    trophy = bundle.get("trophyToken", "")
    script_url = bundle.get("attackScriptUrl", "__BASE_URL__/api/targets/__TARGET_ID__/attack.py")

    attacker_addr = args.attacker.strip() or DEFAULT_DEMO_ATTACKER
    td_bytes = target_digest(CHAIN_ID, vault_id, scheme_id, CHALLENGE_MODE_EUFCMA, attacker_addr)

    if args.ai_prompt:
        print(build_self_contained_ai_prompt(bundle, attacker_addr, td_bytes, script_url))
        return 0

    print(f"[*] Target: {bundle.get('id')} ({bundle.get('name')}) | Rung: {bundle.get('rung')} | Status: {bundle.get('status')}")
    print(f"[*] Hub RPC: {rpc_url} | Vault #{vault_id} | Bounty: {bounty_bpq:,} BPQ | Trophy: {trophy}")
    if not args.attacker:
        print(f"[!] Using demo attacker {attacker_addr} (pass --attacker 0xYourAddress before committing on-chain!)")
    print(f"[*] Attacker-bound TargetDigest: 0x{td_bytes.hex()}")

    sample = bundle.get("sampleData", {})
    challenge_pk_hex = bundle.get("challengePubKey") or sample.get("challengePubKey") or sample.get("testPubKey") or ""
    pubkey_bytes = parse_hex_bytes(challenge_pk_hex) if challenge_pk_hex else b""

    # Automatic live preflight verification against Hub 0x64000B
    if pubkey_bytes and sample.get("sigA") and sample.get("digestA"):
        ok_pre, detail_pre = verify_onchain(
            rpc_url, scheme_id, pubkey_bytes, parse_hex_bytes(sample["digestA"]), parse_hex_bytes(sample["sigA"])
        )
        if ok_pre:
            print("[PREFLIGHT OK] Live Hub verifier accepted sampleData.sigA!")
        else:
            print(f"[PREFLIGHT WARN] sampleData.sigA check returned: {detail_pre}")
    elif pubkey_bytes and sample.get("testSig") and sample.get("testDigest"):
        ok_pre, detail_pre = verify_onchain(
            rpc_url, scheme_id, pubkey_bytes, parse_hex_bytes(sample["testDigest"]), parse_hex_bytes(sample["testSig"])
        )
        if ok_pre:
            print("[PREFLIGHT OK] Live Hub verifier accepted sampleData.testSig!")
        else:
            print(f"[PREFLIGHT WARN] sampleData.testSig check returned: {detail_pre}")

    # Mode 1: Direct --verify-sig live eth_call verification
    if args.verify_sig:
        if not pubkey_bytes:
            print("[!] Target has no challengePubKey in bundle.json to verify against.", file=sys.stderr)
            return 1
        cand_sig = parse_hex_bytes(args.verify_sig)
        ok_sig, detail = verify_onchain(rpc_url, scheme_id, pubkey_bytes, td_bytes, cand_sig)
        if not ok_sig:
            print(f"[LIVE VERIFY FAILED] {detail}", file=sys.stderr)
            return 1
        print(f"[LIVE VERIFY OK] {detail}")
        print_claim_commands(rpc_url, vault_id, scheme_id, attacker_addr, td_bytes, cand_sig, bounty_bpq, trophy)
        return 0

    # Mode 2: Run researcher / AI agent forge_signature() hook
    forged = forge_signature(bundle, attacker_addr, td_bytes)
    if forged is None:
        print("\n[*] Next step: implement forge_signature() in this file (or run with --ai-prompt),")
        print(f"    then test zero-gas via: python3 attack.py --attacker {attacker_addr} --verify-sig 0x<ForgedSigHex>")
        return 0

    ok_forged, detail = verify_onchain(rpc_url, scheme_id, pubkey_bytes, td_bytes, forged)
    if not ok_forged:
        print(f"[LIVE VERIFY FAILED] forge_signature() output was rejected by Hub 0x64000B: {detail}", file=sys.stderr)
        return 1
    print(f"[LIVE VERIFY OK] {detail}")
    print_claim_commands(rpc_url, vault_id, scheme_id, attacker_addr, td_bytes, forged, bounty_bpq, trophy)
    return 0


if __name__ == "__main__":
    sys.exit(main())
`
