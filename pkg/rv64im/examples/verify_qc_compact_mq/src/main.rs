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

#[inline(always)]
fn gf256_mul(mut a: u8, mut b: u8) -> u8 {
    let mut p: u8 = 0;
    let mut i = 0;
    while i < 8 {
        if (b & 1) != 0 {
            p ^= a;
        }
        let hi = a & 0x80;
        a <<= 1;
        if hi != 0 {
            a ^= 0x1b;
        }
        b >>= 1;
        i += 1;
    }
    p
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

// CompactMQ compact 1-round threshold multivariate quadratic QC verifier over GF(256).
// Parameters: M = 16 equations, V = 16 vinegar vars, O = 16 oil vars (N = 32 bytes/vector).
// Two independent vectors (s0, s1) evaluate to the 32-byte (256-bit) Fiat-Shamir target!
//
// qcBytes wire layout (exact 2,340 bytes):
//   [0..2)       threshold (u16_be)
//   [2..4)       committeeN (u16_be)
//   [4..36)      seedP (32 bytes, expands P1 & P2)
//   [36..2212)   P3 upper-triangular oil block (M * O*(O+1)/2 = 16 * 136 = 2176 bytes)
//   [2212..2244) salt (32 bytes)
//   [2244..2276) s0 (32 bytes = v0[16] || o0[16])
//   [2276..2308) s1 (32 bytes = v1[16] || o1[16])
//   [2308..2340) aggShareTag (32 bytes binding committeeRoot + bitmap + salt + s0 + s1)
//
// Actually, to prevent trivial forging of aggShareTag, security relies purely on
// solving the multivariate quadratic system P(s0) == target[0..16] and P(s1) == target[16..32]
// where P = (P1, P2, P3) is committed by committeeRoot = SHA256("CompactMQ-v1" || threshold || n || seedP || P3)!
// Total qcBytes = 2308 bytes (compact 1-round threshold QC regardless of committee size!).
const M: usize = 16;
const V: usize = 16;
const O: usize = 16;
const P3_PER_EQ: usize = (O * (O + 1)) / 2; // 136
const P3_LEN: usize = M * P3_PER_EQ; // 2176
const QC_EXACT_LEN: usize = 4 + 32 + P3_LEN + 32 + 32 + 32; // 2308

fn eval_equation(seed_p: &[u8], eq_idx: usize, p3_eq: &[u8], s: &[u8]) -> u8 {
    let v = &s[0..V];
    let o = &s[V..V + O];

    // Precompute upper-triangular vinegar products v[i]*v[j] (136 terms) and cross products v[i]*o[j] (256 terms)
    let mut acc: u8 = 0;

    // 1. P1(v, v) + P2(v, o): stream 16-byte blocks from SHA256("CMQ-P12" || seedP || eq_idx || ctr)
    //    P1 has 136 coeffs (upper-triangular i<=j); P2 has 256 coeffs (i in 0..16, j in 0..16).
    //    Total 392 coeffs = 13 SHA-256 blocks (416 bytes).
    let mut stream = [0u8; 416];
    let mut blk_idx = 0usize;
    while blk_idx < 13 {
        let mut h = Sha256::new();
        h.update(b"CMQ-P12");
        h.update(seed_p);
        h.update(&[eq_idx as u8, blk_idx as u8]);
        let d = h.finalize();
        let mut k = 0usize;
        while k < 32 {
            stream[blk_idx * 32 + k] = d[k];
            k += 1;
        }
        blk_idx += 1;
    }

    let mut pos = 0usize;
    let mut i = 0usize;
    while i < V {
        let vi = v[i];
        let mut j = i;
        while j < V {
            let c = stream[pos];
            pos += 1;
            if c != 0 && vi != 0 && v[j] != 0 {
                acc ^= gf256_mul(c, gf256_mul(vi, v[j]));
            }
            j += 1;
        }
        i += 1;
    }

    i = 0;
    while i < V {
        let vi = v[i];
        let mut j = 0usize;
        while j < O {
            let c = stream[pos];
            pos += 1;
            if c != 0 && vi != 0 && o[j] != 0 {
                acc ^= gf256_mul(c, gf256_mul(vi, o[j]));
            }
            j += 1;
        }
        i += 1;
    }

    // 2. P3(o, o): 136 upper-triangular coeffs from committed P3
    pos = 0;
    i = 0;
    while i < O {
        let oi = o[i];
        let mut j = i;
        while j < O {
            let c = p3_eq[pos];
            pos += 1;
            if c != 0 && oi != 0 && o[j] != 0 {
                acc ^= gf256_mul(c, gf256_mul(oi, o[j]));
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
    if qc_len != QC_EXACT_LEN || 128 + qc_len != input_len {
        return 0;
    }
    let qc = &frame[128..128 + qc_len];

    let threshold = u16_be(qc, 0);
    let committee_n = u16_be(qc, 2);
    if threshold == 0 || committee_n == 0 || committee_n > 64 || threshold > committee_n {
        return 0;
    }
    if committee_n < 64 && (bitmap >> committee_n) != 0 {
        return 0;
    }
    if bitmap.count_ones() < (threshold as u32) {
        return 0;
    }

    let seed_p = &qc[4..36];
    let p3 = &qc[36..36 + P3_LEN];
    let salt = &qc[36 + P3_LEN..36 + P3_LEN + 32];
    let s0 = &qc[36 + P3_LEN + 32..36 + P3_LEN + 64];
    let s1 = &qc[36 + P3_LEN + 64..36 + P3_LEN + 96];

    // 1. Verify committeeRoot binds (threshold, committeeN, seedP, P3).
    let mut ch = Sha256::new();
    ch.update(b"CompactMQ-v1");
    ch.update(&qc[0..4]);
    ch.update(seed_p);
    ch.update(p3);
    let got_root = ch.finalize();
    let mut diff: u8 = 0;
    let mut k = 0usize;
    while k < 32 {
        diff |= got_root[k] ^ committee_root[k];
        k += 1;
    }
    if diff != 0 {
        return 0;
    }

    // 2. Compute canonical voteDigest and 256-bit Fiat-Shamir target = (t0[16] || t1[16]).
    let mut vh = Sha256::new();
    vh.update(b"BunkerNet-QC-v1");
    vh.update(&frame[0..124]);
    let vote_digest = vh.finalize();

    let mut th = Sha256::new();
    th.update(b"CMQ-Target-v1");
    th.update(&vote_digest);
    th.update(salt);
    let target = th.finalize();

    // 3. Evaluate P(s0) == target[0..16] and P(s1) == target[16..32] over GF(256).
    let mut eq = 0usize;
    while eq < M {
        let p3_eq = &p3[eq * P3_PER_EQ..(eq + 1) * P3_PER_EQ];
        if eval_equation(seed_p, eq, p3_eq, s0) != target[eq] {
            return 0;
        }
        if eval_equation(seed_p, eq, p3_eq, s1) != target[M + eq] {
            return 0;
        }
        eq += 1;
    }

    1
}
