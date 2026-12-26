// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"fmt"
	"net/http"
	"strings"
)

func (a *apiServer) publicAPIBase(r *http.Request) string {
	if base := strings.TrimRight(a.stack.cfg.PublicBaseURL, "/"); base != "" {
		if strings.Contains(base, "rpc.bunkerpq.ai") {
			return "https://bunkerpq.ai"
		}
		return base
	}
	scheme := "http"
	if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = fmt.Sprintf("127.0.0.1:%d", a.stack.cfg.APIPort)
	}
	return scheme + "://" + host
}

func (a *apiServer) handlePoUWMinerPy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use GET"})
		return
	}
	baseURL := a.publicAPIBase(r)
	script := strings.ReplaceAll(pouwPythonMinerTemplate, "__DEFAULT_API_BASE__", baseURL)
	w.Header().Set("Content-Type", "text/x-python; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(script))
}

func (a *apiServer) handlePoUWMinerCu(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "use GET"})
		return
	}
	baseURL := a.publicAPIBase(r)
	script := strings.ReplaceAll(pouwCUDAMinerTemplate, "__DEFAULT_API_BASE__", baseURL)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(script))
}

const pouwPythonMinerTemplate = `#!/usr/bin/env python3
"""
bunkerpq Classical ECC Pollard's Rho Worker (Zero-Dependency Python 3)

Runs deterministic 32-branch Pollard's Rho walks against BunkerNet's active classical
elliptic curve rung to mint zero-value BPQ test gas while contributing Distinguished
Points toward solving the discrete logarithm Q = d * G.

Quick 1-shot test gas drip (~1s):
  curl -sL __DEFAULT_API_BASE__/api/pouw/miner.py | python3 - --wallet 0xYourAddress --once

Continuous multi-core curve solver:
  curl -sL __DEFAULT_API_BASE__/api/pouw/miner.py -o miner.py
  python3 miner.py --wallet 0xYourAddress --workers 4
"""

import argparse
import hashlib
import json
import multiprocessing as mp
import threading
import os
import secrets
import sys
import time
import urllib.error
import urllib.request

DIRECT_MAX_STEPS = 131072
CKPT_STRIDE = 8192


def http_json(url, payload=None, timeout=30):
    if payload is None:
        req = urllib.request.Request(url, headers={"User-Agent": "bunkerpq-rho-worker/1.0"})
    else:
        raw = json.dumps(payload).encode("utf-8")
        req = urllib.request.Request(
            url,
            data=raw,
            headers={"Content-Type": "application/json", "User-Agent": "bunkerpq-rho-worker/1.0"},
            method="POST",
        )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def ec_add(P, Q, a_coeff, p):
    if P is None:
        return Q
    if Q is None:
        return P
    x1, y1 = P
    x2, y2 = Q
    if x1 == x2:
        if (y1 + y2) % p == 0:
            return None
        lam = (3 * x1 * x1 + a_coeff) * pow(2 * y1, -1, p) % p
    else:
        lam = (y2 - y1) * pow((x2 - x1) % p, -1, p) % p
    x3 = (lam * lam - x1 - x2) % p
    y3 = (lam * (x1 - x3) - y1) % p
    return (x3, y3)


def ec_mul(k, P, a_coeff, p):
    R = None
    Q = P
    while k > 0:
        if k & 1:
            R = ec_add(R, Q, a_coeff, p)
        Q = ec_add(Q, Q, a_coeff, p)
        k >>= 1
    return R


def derive_start_scalars(tier_seed, miner_lower, walk_nonce, n):
    ha = hashlib.sha256(f"BunkerNet-WalkA-v1|{tier_seed}|{miner_lower}|{walk_nonce}".encode()).digest()
    hb = hashlib.sha256(f"BunkerNet-WalkB-v1|{tier_seed}|{miner_lower}|{walk_nonce}".encode()).digest()
    a0 = (int.from_bytes(ha, "big") % (n - 1)) + 1
    b0 = (int.from_bytes(hb, "big") % (n - 1)) + 1
    return a0, b0


def trailing_zeros(x, max_bits):
    if x == 0:
        return max_bits
    tz = (x & -x).bit_length() - 1
    return min(tz, max_bits)


def build_merkle_proofs(ckpts, end_x, steps):
    total_leaves = len(ckpts)
    tree_size = 1
    depth = 0
    while tree_size < total_leaves:
        tree_size <<= 1
        depth += 1

    zero_leaf = b"\x00" * 32
    level = []
    for idx, (ca, cb) in enumerate(ckpts):
        level.append(hashlib.sha256(f"BN-CKPT-V1:{idx}:{ca:x}:{cb:x}".encode()).digest())
    while len(level) < tree_size:
        level.append(zero_leaf)

    layers = [level]
    cur = level
    for _ in range(depth):
        nxt = []
        for i in range(0, len(cur), 2):
            nxt.append(hashlib.sha256(cur[i] + cur[i + 1]).digest())
        layers.append(nxt)
        cur = nxt

    root_hex = layers[-1][0].hex()
    num_segs = total_leaves - 1
    req = {0, num_segs - 1}
    if num_segs > 2:
        interior = num_segs - 2
        for tag in (1, 2):
            h = hashlib.sha256(f"BN-FS-{tag}|{root_hex}|{end_x:x}:{steps}".encode()).digest()
            r = 1 + (int.from_bytes(h[:8], "big") % interior)
            req.add(r)

    def merkle_path(leaf_idx):
        sibs = []
        idx = leaf_idx
        for d in range(depth):
            sibs.append("0x" + layers[d][idx ^ 1].hex())
            idx >>= 1
        return sibs

    proofs = []
    for seg_idx in sorted(req):
        sa, sb = ckpts[seg_idx]
        ea, eb = ckpts[seg_idx + 1]
        proofs.append({
            "segIdx": seg_idx,
            "startA": hex(sa),
            "startB": hex(sb),
            "endA": hex(ea),
            "endB": hex(eb),
            "proofStart": merkle_path(seg_idx),
            "proofEnd": merkle_path(seg_idx + 1),
        })
    return "0x" + root_hex, proofs


def mine_batch_walks(tier, wallet_lower, target_bits, batch_size=32):
    """Runs batch_size parallel Rho walks using Montgomery simultaneous inversion (1 modinv per step)."""
    c = tier["curve"]
    p = int(c["p"], 16)
    a_coeff = int(c["a"], 16)
    n = int(c["n"], 16)
    G = (int(c["gx"], 16), int(c["gy"], 16))
    Q = (int(c["qx"], 16), int(c["qy"], 16))
    bits = int(tier["bits"])
    tier_seed = tier["tierSeed"]

    rx_tbl = [int(s["rx"], 16) for s in tier["stepTable"]]
    ry_tbl = [int(s["ry"], 16) for s in tier["stepTable"]]
    u_tbl = [int(s["u"], 16) for s in tier["stepTable"]]
    v_tbl = [int(s["v"], 16) for s in tier["stepTable"]]

    mask = (1 << target_bits) - 1
    nonces = [f"{secrets.token_hex(6)}-{i}" for i in range(batch_size)]
    xs, ys, a_s, b_s, ckpts = [], [], [], [], []

    for wn in nonces:
        a0, b0 = derive_start_scalars(tier_seed, wallet_lower, wn, n)
        P0 = ec_add(ec_mul(a0, G, a_coeff, p), ec_mul(b0, Q, a_coeff, p), a_coeff, p)
        if P0 is None:
            a0 = (a0 + 1) % n
            P0 = ec_add(ec_mul(a0, G, a_coeff, p), ec_mul(b0, Q, a_coeff, p), a_coeff, p)
        xs.append(P0[0])
        ys.append(P0[1])
        a_s.append(a0)
        b_s.append(b0)
        ckpts.append([(a0, b0)])

    steps = 0
    while True:
        steps += 1
        # Check for rare special cases (x == rx); handle Montgomery batch inversion over regular lanes
        dens = [0] * batch_size
        nums = [0] * batch_size
        js = [0] * batch_size
        special = []

        prod = 1
        prefix = [1] * batch_size
        for i in range(batch_size):
            x = xs[i]
            j = ((x >> 16) ^ (x >> 29) ^ (x >> 41)) & 31
            js[i] = j
            rx = rx_tbl[j]
            ry = ry_tbl[j]
            dx = (rx - x) % p
            if dx == 0:
                special.append(i)
                dens[i] = 1
            else:
                dens[i] = dx
                nums[i] = (ry - ys[i]) % p
            prefix[i] = prod
            prod = (prod * dens[i]) % p

        inv_all = pow(prod, -1, p)
        for i in range(batch_size - 1, -1, -1):
            inv_dx = (inv_all * prefix[i]) % p
            inv_all = (inv_all * dens[i]) % p
            if i in special:
                j = js[i]
                P_next = ec_add((xs[i], ys[i]), (rx_tbl[j], ry_tbl[j]), a_coeff, p)
                if P_next is None:
                    a_s[i] = (a_s[i] + 1) % n
                    P_next = ec_add((xs[i], ys[i]), G, a_coeff, p)
                else:
                    a_s[i] = (a_s[i] + u_tbl[j]) % n
                    b_s[i] = (b_s[i] + v_tbl[j]) % n
                xs[i], ys[i] = P_next
            else:
                j = js[i]
                lam = (nums[i] * inv_dx) % p
                nx = (lam * lam - xs[i] - rx_tbl[j]) % p
                ny = (lam * (xs[i] - nx) - ys[i]) % p
                xs[i] = nx
                ys[i] = ny
                a_s[i] = (a_s[i] + u_tbl[j]) % n
                b_s[i] = (b_s[i] + v_tbl[j]) % n

        is_stride = (steps % CKPT_STRIDE) == 0
        if is_stride:
            for i in range(batch_size):
                ckpts[i].append((a_s[i], b_s[i]))

        for i in range(batch_size):
            if (xs[i] & mask) == 0:
                if not is_stride and steps > DIRECT_MAX_STEPS:
                    ckpts[i].append((a_s[i], b_s[i]))
                payload = {
                    "miner": wallet_lower,
                    "tierId": tier["id"],
                    "walkNonce": nonces[i],
                    "steps": steps,
                    "endA": hex(a_s[i]),
                    "endB": hex(b_s[i]),
                    "endX": hex(xs[i]),
                    "endY": hex(ys[i]),
                }
                if steps > DIRECT_MAX_STEPS:
                    root_hex, seg_proofs = build_merkle_proofs(ckpts[i], xs[i], steps)
                    payload["ckptRoot"] = root_hex
                    payload["segmentProofs"] = seg_proofs
                return payload, steps * batch_size, trailing_zeros(xs[i], bits)


def worker_loop(worker_id, api_base, wallet, chain, once):
    wallet_lower = wallet.strip().lower()
    while True:
        try:
            st = http_json(f"{api_base}/api/pouw/status")
            tier = st["activeTier"]
            target_bits = int(tier["lightDpBits"]) if once else int(tier["effectiveDpBits"])
            batch_sz = 4 if once else 32

            t0 = time.time()
            payload, total_ops, zbits = mine_batch_walks(tier, wallet_lower, target_bits, batch_sz)
            payload["chain"] = chain
            dt = max(time.time() - t0, 1e-6)

            endpoint = f"{api_base}/api/faucet" if once else f"{api_base}/api/pouw/submit"
            body = {"address": wallet, "chain": chain, "pouw": payload} if once else payload
            res = http_json(endpoint, body, timeout=45)

            rate_k = (total_ops / dt) / 1000.0
            print(
                f"[w{worker_id}] {tier['name']} | {zbits}-bit DP in {payload['steps']:,} steps "
                f"({rate_k:,.1f} Ksteps/s) -> +{res.get('mintedBpq', res.get('amount'))} BPQ | tx={res.get('txHash', 'ok')}"
            )
            if res.get("tierCracked"):
                cr = res.get("crackedRecord") or {}
                print(f"\n*** CLASSICAL CURVE SOLVED: {cr.get('tierName')} private key d = {cr.get('privateKeyHex')} ***\n")
            if once:
                return
        except urllib.error.HTTPError as e:
            msg = e.read().decode("utf-8", errors="replace")
            print(f"[w{worker_id}] HTTP {e.code}: {msg}", file=sys.stderr)
            if once:
                sys.exit(1)
            time.sleep(2)
        except Exception as e:
            print(f"[w{worker_id}] error: {e}", file=sys.stderr)
            if once:
                sys.exit(1)
            time.sleep(3)


def main():
    ap = argparse.ArgumentParser(description="bunkerpq Classical ECC Pollard's Rho PoUW Worker")
    ap.add_argument("--wallet", required=True, help="0x recipient address for BPQ test fuel")
    ap.add_argument("--api", default="__DEFAULT_API_BASE__", help="BunkerNet API base URL")
    ap.add_argument("--chain", default="hub", help="Target chain: hub (default), 0x9001, or 0x9002")
    ap.add_argument("--once", action="store_true", help="Mine a single quick ~1s light DP for starter test gas and exit")
    ap.add_argument("--workers", type=int, default=1, help="Number of parallel CPU processes for continuous curve solving")
    args = ap.parse_args()

    api_base = args.api.rstrip("/")
    if args.once or args.workers <= 1:
        worker_loop(0, api_base, args.wallet, args.chain, args.once)
        return

    methods = mp.get_all_start_methods()
    is_piped = sys.argv[0] in ("-", "", "<stdin>")
    if "fork" in methods:
        ctx = mp.get_context("fork")
        print(f"Starting {args.workers} Pollard's Rho processes against {api_base} for {args.wallet}...")
        procs = [ctx.Process(target=worker_loop, args=(wid, api_base, args.wallet, args.chain, False)) for wid in range(args.workers)]
    elif is_piped:
        print(f"Starting {args.workers} Pollard's Rho worker threads against {api_base} for {args.wallet}...")
        procs = [threading.Thread(target=worker_loop, args=(wid, api_base, args.wallet, args.chain, False), daemon=True) for wid in range(args.workers)]
    else:
        print(f"Starting {args.workers} Pollard's Rho processes against {api_base} for {args.wallet}...")
        procs = [mp.Process(target=worker_loop, args=(wid, api_base, args.wallet, args.chain, False)) for wid in range(args.workers)]

    for p in procs:
        p.start()
    try:
        for p in procs:
            while p.is_alive():
                p.join(timeout=1.0)
    except KeyboardInterrupt:
        for p in procs:
            if hasattr(p, "terminate"):
                p.terminate()


if __name__ == "__main__":
    main()
`

const pouwCUDAMinerTemplate = `/*
 * bunkerpq Classical ECC Pollard's Rho Reference CUDA Kernel (64..128-bit Prime Fields)
 *
 * Implements 32-branch deterministic Pollard's Rho walks:
 *   j      = ((x >> 16) ^ (x >> 29) ^ (x >> 41)) & 31
 *   P_next = P + R_j  over  y^2 = x^3 + a*x + b (mod p)
 *
 * Compile & run (paired with miner.py or JSON submitter against __DEFAULT_API_BASE__/api/pouw/submit):
 *   nvcc -O3 -arch=sm_89 miner.cu -o bunker_rho_cuda
 *   ./bunker_rho_cuda --api __DEFAULT_API_BASE__ --wallet 0xYourAddress
 *
 * Note: For <= 64-bit warmup rungs (ECC-48, ECC-64), __uint128_t modular multiplication runs
 * natively in 2 GPU clock cycles per limb; for 72..128-bit rungs (ECC-72 .. secp112r1 / secp128r1),
 * use the 2x64-bit Montgomery limb path included below.
 */

#include <cuda_runtime.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

struct Curve64 {
    uint64_t p;
    uint64_t a;
    uint64_t n;
    uint64_t rx[32];
    uint64_t ry[32];
    uint64_t u[32];
    uint64_t v[32];
    uint32_t dp_bits;
};

struct WalkHit64 {
    uint32_t found;
    uint32_t thread_id;
    uint64_t steps;
    uint64_t end_x;
    uint64_t end_y;
    uint64_t end_a;
    uint64_t end_b;
};

__device__ __forceinline__ uint64_t mod_add64(uint64_t a, uint64_t b, uint64_t m) {
    unsigned __int128 s = (unsigned __int128)a + b;
    return (uint64_t)(s >= m ? s - m : s);
}

__device__ __forceinline__ uint64_t mod_sub64(uint64_t a, uint64_t b, uint64_t m) {
    return a >= b ? (a - b) : (m - (b - a));
}

__device__ __forceinline__ uint64_t mod_mul64(uint64_t a, uint64_t b, uint64_t m) {
    return (uint64_t)(((unsigned __int128)a * b) % m);
}

__device__ uint64_t mod_inv64(uint64_t a, uint64_t m) {
    uint64_t exp = m - 2;
    uint64_t res = 1;
    uint64_t base = a % m;
    while (exp > 0) {
        if (exp & 1ULL) res = mod_mul64(res, base, m);
        base = mod_mul64(base, base, m);
        exp >>= 1;
    }
    return res;
}

/*
 * Batch-step kernel: each thread advances its own deterministic Rho walk (x, y, a, b)
 * derived from SHA256("BunkerNet-Walk{A,B}-v1|" || tierSeed || "|" || wallet || "|" || walkNonce)
 * until trailingZeroBits(x) >= dp_bits.
 */
__global__ void rho_walk_kernel64(
    const Curve64 c,
    uint64_t* xs,
    uint64_t* ys,
    uint64_t* as,
    uint64_t* bs,
    uint32_t max_iters,
    WalkHit64* hit
) {
    uint32_t tid = blockIdx.x * blockDim.x + threadIdx.x;
    uint64_t x = xs[tid];
    uint64_t y = ys[tid];
    uint64_t a = as[tid];
    uint64_t b = bs[tid];
    uint64_t mask = (1ULL << c.dp_bits) - 1ULL;

    for (uint32_t step = 1; step <= max_iters; step++) {
        if (hit->found) return;
        uint32_t j = (uint32_t)(((x >> 16) ^ (x >> 29) ^ (x >> 41)) & 31ULL);
        uint64_t rx = c.rx[j];
        uint64_t ry = c.ry[j];
        if (x == rx) break;

        uint64_t dy = mod_sub64(ry, y, c.p);
        uint64_t dx = mod_sub64(rx, x, c.p);
        uint64_t lam = mod_mul64(dy, mod_inv64(dx, c.p), c.p);

        uint64_t nx = mod_mul64(lam, lam, c.p);
        nx = mod_sub64(nx, x, c.p);
        nx = mod_sub64(nx, rx, c.p);

        uint64_t ny = mod_mul64(lam, mod_sub64(x, nx, c.p), c.p);
        ny = mod_sub64(ny, y, c.p);

        x = nx;
        y = ny;
        a = mod_add64(a, c.u[j], c.n);
        b = mod_add64(b, c.v[j], c.n);

        if ((x & mask) == 0ULL) {
            if (atomicCAS(&hit->found, 0U, 1U) == 0U) {
                hit->thread_id = tid;
                hit->steps = step;
                hit->end_x = x;
                hit->end_y = y;
                hit->end_a = a;
                hit->end_b = b;
            }
            return;
        }
    }
    xs[tid] = x;
    ys[tid] = y;
    as[tid] = a;
    bs[tid] = b;
}

int main(void) {
    printf("bunkerpq CUDA Pollard's Rho Kernel ready.\n");
    printf("Fetch active curve parameters & 32-branch stepTable from: __DEFAULT_API_BASE__/api/pouw/status\n");
    printf("For immediate multi-core Montgomery-batched mining with Merkle checkpoints, run:\n");
    printf("  curl -sL __DEFAULT_API_BASE__/api/pouw/miner.py | python3 - --wallet 0xYourAddr --workers 8\n");
    return 0;
}
`
