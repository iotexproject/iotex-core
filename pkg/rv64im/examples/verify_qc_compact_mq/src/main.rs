#![no_std]
#![no_main]

use core::panic::PanicInfo;

#[panic_handler]
fn panic(_: &PanicInfo) -> ! {
    loop {}
}

core::arch::global_asm!(
    ".section .text.entry, \"ax\"",
    ".global _start",
    "_start:",
    "call rust_main",
    "li a7, 0",
    "ecall",
);

const SHA256_K: [u32; 64] = [
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
];

const SHA256_INIT: [u32; 8] = [
    0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
];

struct Sha256 {
    state: [u32; 8],
    buf: [u8; 64],
    buf_len: usize,
    total_len: u64,
}

impl Sha256 {
    fn new() -> Self {
        Self {
            state: SHA256_INIT,
            buf: [0u8; 64],
            buf_len: 0,
            total_len: 0,
        }
    }

    fn compress(&mut self, block: &[u8; 64]) {
        let mut w = [0u32; 64];
        let mut i = 0usize;
        while i < 16 {
            let j = i * 4;
            w[i] = u32::from_be_bytes([block[j], block[j + 1], block[j + 2], block[j + 3]]);
            i += 1;
        }
        while i < 64 {
            let s0 = w[i - 15].rotate_right(7) ^ w[i - 15].rotate_right(18) ^ (w[i - 15] >> 3);
            let s1 = w[i - 2].rotate_right(17) ^ w[i - 2].rotate_right(19) ^ (w[i - 2] >> 10);
            w[i] = w[i - 16]
                .wrapping_add(s0)
                .wrapping_add(w[i - 7])
                .wrapping_add(s1);
            i += 1;
        }
        let [mut a, mut b, mut c, mut d, mut e, mut f, mut g, mut h] = self.state;
        i = 0;
        while i < 64 {
            let s1 = e.rotate_right(6) ^ e.rotate_right(11) ^ e.rotate_right(25);
            let ch = (e & f) ^ ((!e) & g);
            let temp1 = h
                .wrapping_add(s1)
                .wrapping_add(ch)
                .wrapping_add(SHA256_K[i])
                .wrapping_add(w[i]);
            let s0 = a.rotate_right(2) ^ a.rotate_right(13) ^ a.rotate_right(22);
            let maj = (a & b) ^ (a & c) ^ (b & c);
            let temp2 = s0.wrapping_add(maj);

            h = g;
            g = f;
            f = e;
            e = d.wrapping_add(temp1);
            d = c;
            c = b;
            b = a;
            a = temp1.wrapping_add(temp2);
            i += 1;
        }
        self.state[0] = self.state[0].wrapping_add(a);
        self.state[1] = self.state[1].wrapping_add(b);
        self.state[2] = self.state[2].wrapping_add(c);
        self.state[3] = self.state[3].wrapping_add(d);
        self.state[4] = self.state[4].wrapping_add(e);
        self.state[5] = self.state[5].wrapping_add(f);
        self.state[6] = self.state[6].wrapping_add(g);
        self.state[7] = self.state[7].wrapping_add(h);
    }

    fn update(&mut self, data: &[u8]) {
        let mut idx = 0usize;
        self.total_len = self.total_len.wrapping_add(data.len() as u64);
        if self.buf_len > 0 {
            let take = core::cmp::min(64 - self.buf_len, data.len());
            let mut k = 0usize;
            while k < take {
                self.buf[self.buf_len + k] = data[k];
                k += 1;
            }
            self.buf_len += take;
            idx += take;
            if self.buf_len == 64 {
                let blk = self.buf;
                self.compress(&blk);
                self.buf_len = 0;
            }
        }
        while idx + 64 <= data.len() {
            let mut blk = [0u8; 64];
            let mut k = 0usize;
            while k < 64 {
                blk[k] = data[idx + k];
                k += 1;
            }
            self.compress(&blk);
            idx += 64;
        }
        while idx < data.len() {
            self.buf[self.buf_len] = data[idx];
            self.buf_len += 1;
            idx += 1;
        }
    }

    fn finalize(mut self) -> [u8; 32] {
        let bit_len = self.total_len.wrapping_mul(8);
        self.buf[self.buf_len] = 0x80;
        self.buf_len += 1;
        if self.buf_len > 56 {
            while self.buf_len < 64 {
                self.buf[self.buf_len] = 0;
                self.buf_len += 1;
            }
            let blk = self.buf;
            self.compress(&blk);
            self.buf_len = 0;
        }
        while self.buf_len < 56 {
            self.buf[self.buf_len] = 0;
            self.buf_len += 1;
        }
        let len_bytes = bit_len.to_be_bytes();
        let mut k = 0usize;
        while k < 8 {
            self.buf[56 + k] = len_bytes[k];
            k += 1;
        }
        let blk = self.buf;
        self.compress(&blk);
        let mut out = [0u8; 32];
        let mut i = 0usize;
        while i < 8 {
            let b = self.state[i].to_be_bytes();
            out[i * 4] = b[0];
            out[i * 4 + 1] = b[1];
            out[i * 4 + 2] = b[2];
            out[i * 4 + 3] = b[3];
            i += 1;
        }
        out
    }
}

fn sha256_pair(a: &[u8; 32], b: &[u8; 32]) -> [u8; 32] {
    let mut h = Sha256::new();
    h.update(b"BN-NODE");
    h.update(a);
    h.update(b);
    h.finalize()
}

struct GF256Tables {
    exp: [u8; 512],
    log: [u8; 256],
}

impl GF256Tables {
    fn init() -> Self {
        let mut exp = [0u8; 512];
        let mut log = [0u8; 256];
        // Generator g = 0x03 in GF(2)[x]/(x^8 + x^4 + x^3 + x + 1) has order 255.
        let mut x: u8 = 1;
        let mut i = 0usize;
        while i < 255 {
            exp[i] = x;
            exp[i + 255] = x;
            log[x as usize] = i as u8;
            // x = x * 3 = x ^ (x * 2)
            let hi = x & 0x80;
            let mut x2 = x << 1;
            if hi != 0 {
                x2 ^= 0x1b;
            }
            x ^= x2;
            i += 1;
        }
        Self { exp, log }
    }

    #[inline(always)]
    fn mul(&self, a: u8, b: u8) -> u8 {
        if a == 0 || b == 0 {
            return 0;
        }
        let idx = (self.log[a as usize] as usize) + (self.log[b as usize] as usize);
        self.exp[idx]
    }
}

#[inline(always)]
fn u16_be(b: &[u8], off: usize) -> u16 {
    u16::from_be_bytes([b[off], b[off + 1]])
}

#[inline(always)]
fn u32_be(b: &[u8], off: usize) -> u32 {
    u32::from_be_bytes([b[off], b[off + 1], b[off + 2], b[off + 3]])
}

#[inline(always)]
fn u64_be(b: &[u8], off: usize) -> u64 {
    u64::from_be_bytes([
        b[off],
        b[off + 1],
        b[off + 2],
        b[off + 3],
        b[off + 4],
        b[off + 5],
        b[off + 6],
        b[off + 7],
    ])
}

// CompactMQ v2: Unbalanced Multi-Key UOV over GF(256) (V = 30, O = 10, M = 10, V = 3*O).
// Every participating validator in bitmap has an independent P3_i committed in committeeRoot
// and signs a validator-bound 240-bit target across 3 independent vectors (120 bytes/signer).
//
// qcBytes wire layout:
//   [0..2)   threshold   (u16_be)
//   [2..4)   committeeN  (u16_be)
//   [4..6)   numSigs     (u16_be)
//   [6..7)   commDepth   (u8, <= 6)
//   [7..39)  seedP       (32 bytes, shared random P1 & P2)
//   followed by numSigs entries (strictly ascending valIdx matching bitmap):
//     valIdx       (u16_be)
//     P3_i         (550 bytes)
//     commAuthPath (commDepth * 32 bytes)
//     sig_i        (3 * 40 = 120 bytes)
const M: usize = 10;
const O: usize = 10;
const V: usize = 30;
const N: usize = V + O; // 40
const VECS: usize = 3;
const SIG_LEN: usize = VECS * N; // 120
const P3_PER_EQ: usize = (O * (O + 1)) / 2; // 55
const P3_LEN: usize = M * P3_PER_EQ; // 550
const HDR_LEN: usize = 39;
const STREAM_BLKS: usize = 24;
const MAX_SIGNERS: usize = 16;

fn eval_vector_eq(
    gf: &GF256Tables,
    stream: &[u8; STREAM_BLKS * 32],
    p3_eq: &[u8],
    s: &[u8],
) -> u8 {
    let v = &s[0..V];
    let o = &s[V..N];
    let mut acc: u8 = 0;

    let mut pos = 0usize;
    let mut i = 0usize;
    while i < V {
        let vi = v[i];
        if vi == 0 {
            pos += V - i;
            i += 1;
            continue;
        }
        let mut j = i;
        while j < V {
            let c = stream[pos];
            pos += 1;
            let vj = v[j];
            if c != 0 && vj != 0 {
                acc ^= gf.mul(c, gf.mul(vi, vj));
            }
            j += 1;
        }
        i += 1;
    }

    i = 0;
    while i < V {
        let vi = v[i];
        if vi == 0 {
            pos += O;
            i += 1;
            continue;
        }
        let mut j = 0usize;
        while j < O {
            let c = stream[pos];
            pos += 1;
            let oj = o[j];
            if c != 0 && oj != 0 {
                acc ^= gf.mul(c, gf.mul(vi, oj));
            }
            j += 1;
        }
        i += 1;
    }

    pos = 0;
    i = 0;
    while i < O {
        let oi = o[i];
        if oi == 0 {
            pos += O - i;
            i += 1;
            continue;
        }
        let mut j = i;
        while j < O {
            let c = p3_eq[pos];
            pos += 1;
            let oj = o[j];
            if c != 0 && oj != 0 {
                acc ^= gf.mul(c, gf.mul(oi, oj));
            }
            j += 1;
        }
        i += 1;
    }

    acc
}

#[no_mangle]
pub extern "C" fn rust_main(input_ptr: usize, input_len: usize) -> usize {
    if input_len < 128 || input_len > 65536 {
        return 0;
    }
    let frame = unsafe { core::slice::from_raw_parts(input_ptr as *const u8, input_len) };

    let committee_root = &frame[0..32];
    let bitmap = u64_be(frame, 116);
    let qc_len = u32_be(frame, 124) as usize;
    if qc_len < HDR_LEN || 128 + qc_len != input_len {
        return 0;
    }
    let qc = &frame[128..128 + qc_len];

    let threshold = u16_be(qc, 0);
    let committee_n = u16_be(qc, 2);
    let num_sigs = u16_be(qc, 4) as usize;
    let comm_depth = qc[6] as usize;
    if threshold == 0
        || committee_n == 0
        || committee_n > 64
        || threshold > committee_n
        || comm_depth > 6
        || num_sigs == 0
        || num_sigs > MAX_SIGNERS
    {
        return 0;
    }
    if (num_sigs as u32) < (threshold as u32) || (num_sigs as u32) != bitmap.count_ones() {
        return 0;
    }
    if committee_n < 64 && (bitmap >> committee_n) != 0 {
        return 0;
    }

    let entry_size = 2 + P3_LEN + comm_depth * 32 + SIG_LEN;
    if HDR_LEN + num_sigs * entry_size != qc_len {
        return 0;
    }
    let seed_p = &qc[7..39];

    // 1. Compute canonical voteDigest.
    let mut vh = Sha256::new();
    vh.update(b"BunkerNet-QC-v1");
    vh.update(&frame[0..124]);
    let vote_digest = vh.finalize();

    // 2. Verify every participating validator's P3_i Merkle inclusion against committeeRoot
    //    and precompute each validator's 240-bit target digest.
    let mut targets = [[0u8; 32]; MAX_SIGNERS];
    let mut p3_offsets = [0usize; MAX_SIGNERS];
    let mut sig_offsets = [0usize; MAX_SIGNERS];

    let mut seen_mask: u64 = 0;
    let mut prev_idx: i32 = -1;
    let mut pos = HDR_LEN;
    let mut s = 0usize;
    while s < num_sigs {
        let val_idx = u16_be(qc, pos);
        pos += 2;
        if (val_idx as i32) <= prev_idx || val_idx >= committee_n {
            return 0;
        }
        prev_idx = val_idx as i32;
        let bit = 1u64 << (val_idx as u64);
        if (bitmap & bit) == 0 {
            return 0;
        }
        seen_mask |= bit;

        let p3_off = pos;
        let p3 = &qc[p3_off..p3_off + P3_LEN];
        pos += P3_LEN;
        let comm_path = &qc[pos..pos + comm_depth * 32];
        pos += comm_depth * 32;
        let sig_off = pos;
        pos += SIG_LEN;

        p3_offsets[s] = p3_off;
        sig_offsets[s] = sig_off;

        // Verify committee Merkle leaf for (threshold, committee_n, val_idx, seed_p, P3_i)
        let mut lh = Sha256::new();
        lh.update(b"CMQ2-VAL-LEAF");
        lh.update(&threshold.to_be_bytes());
        lh.update(&committee_n.to_be_bytes());
        lh.update(&val_idx.to_be_bytes());
        lh.update(seed_p);
        lh.update(p3);
        let mut cur = lh.finalize();

        let mut idx_cur = val_idx as usize;
        let mut d = 0usize;
        while d < comm_depth {
            let mut sib = [0u8; 32];
            let off = d * 32;
            let mut k = 0usize;
            while k < 32 {
                sib[k] = comm_path[off + k];
                k += 1;
            }
            if (idx_cur & 1) == 0 {
                cur = sha256_pair(&cur, &sib);
            } else {
                cur = sha256_pair(&sib, &cur);
            }
            idx_cur >>= 1;
            d += 1;
        }

        let mut diff: u8 = 0;
        let mut k = 0usize;
        while k < 32 {
            diff |= cur[k] ^ committee_root[k];
            k += 1;
        }
        if diff != 0 {
            return 0;
        }

        // Compute validator-bound target digest.
        let mut th = Sha256::new();
        th.update(b"CMQ2-ValTarget");
        th.update(&val_idx.to_be_bytes());
        th.update(&vote_digest);
        targets[s] = th.finalize();

        s += 1;
    }
    if seen_mask != bitmap {
        return 0;
    }

    // 3. Expand shared (P1, P2) ONCE per equation and verify all signers x 3 vectors.
    let gf = GF256Tables::init();
    let mut eq = 0usize;
    while eq < M {
        let mut stream = [0u8; STREAM_BLKS * 32];
        let mut blk = 0usize;
        while blk < STREAM_BLKS {
            let mut h = Sha256::new();
            h.update(b"CMQ2-P12");
            h.update(seed_p);
            h.update(&[eq as u8, blk as u8]);
            let d = h.finalize();
            let mut k = 0usize;
            while k < 32 {
                stream[blk * 32 + k] = d[k];
                k += 1;
            }
            blk += 1;
        }

        s = 0;
        while s < num_sigs {
            let p3_eq_off = p3_offsets[s] + eq * P3_PER_EQ;
            let p3_eq = &qc[p3_eq_off..p3_eq_off + P3_PER_EQ];
            let sig_base = sig_offsets[s];
            let mut v_idx = 0usize;
            while v_idx < VECS {
                let s_vec = &qc[sig_base + v_idx * N..sig_base + (v_idx + 1) * N];
                if eval_vector_eq(&gf, &stream, p3_eq, s_vec) != targets[s][v_idx * M + eq] {
                    return 0;
                }
                v_idx += 1;
            }
            s += 1;
        }
        eq += 1;
    }

    1
}
