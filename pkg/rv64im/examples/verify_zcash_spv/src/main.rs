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

const MODE_HEADER_ONLY: u8 = 0x01;
const MODE_DEPOSIT_SPV: u8 = 0x02;

const TX_FORMAT_SERIALIZED_V1_V4: u8 = 0x01;
const TX_FORMAT_ZIP244_V5: u8 = 0x02;

const ZCASH_MAX_MONEY: u64 = 2_100_000_000_000_000; // 21,000,000 ZEC in zatoshis
const OVERWINTER_VERSION_GROUP_ID: u32 = 0x03C4_8270;
const SAPLING_VERSION_GROUP_ID: u32 = 0x892F_2085;
const NU5_VERSION_GROUP_ID: u32 = 0x26A7_270A;

// ============================================================================
// Pure no_std SHA-256 (FIPS 180-4)
// ============================================================================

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

fn sha256d(data: &[u8]) -> [u8; 32] {
    let mut h1 = Sha256::new();
    h1.update(data);
    let d1 = h1.finalize();
    let mut h2 = Sha256::new();
    h2.update(&d1);
    h2.finalize()
}

fn sha256d_pair(a: &[u8; 32], b: &[u8; 32]) -> [u8; 32] {
    let mut h1 = Sha256::new();
    h1.update(a);
    h1.update(b);
    let d1 = h1.finalize();
    let mut h2 = Sha256::new();
    h2.update(&d1);
    h2.finalize()
}

// ============================================================================
// Pure no_std BLAKE2b (RFC 7693) with 16-byte personalization
// ============================================================================

const BLAKE2B_IV: [u64; 8] = [
    0x6a09e667f3bcc908,
    0xbb67ae8584caa73b,
    0x3c6ef372fe94f82b,
    0xa54ff53a5f1d36f1,
    0x510e527fade682d1,
    0x9b05688c2b3e6c1f,
    0x1f83d9abfb41bd6b,
    0x5be0cd19137e2179,
];

const BLAKE2B_SIGMA: [[usize; 16]; 12] = [
    [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15],
    [14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3],
    [11, 8, 12, 0, 5, 2, 15, 13, 10, 14, 3, 6, 7, 1, 9, 4],
    [7, 9, 3, 1, 13, 12, 11, 14, 2, 6, 5, 10, 4, 0, 15, 8],
    [9, 0, 5, 7, 2, 4, 10, 15, 14, 1, 11, 12, 6, 8, 3, 13],
    [2, 12, 6, 10, 0, 11, 8, 3, 4, 13, 7, 5, 15, 14, 1, 9],
    [12, 5, 1, 15, 14, 13, 4, 10, 0, 7, 6, 3, 9, 2, 8, 11],
    [13, 11, 7, 14, 12, 1, 3, 9, 5, 0, 15, 4, 8, 6, 2, 10],
    [6, 15, 14, 9, 11, 3, 0, 8, 12, 2, 13, 7, 1, 4, 10, 5],
    [10, 2, 8, 4, 7, 6, 1, 5, 15, 11, 9, 14, 3, 12, 13, 0],
    [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15],
    [14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3],
];

#[derive(Clone)]
struct Blake2b {
    h: [u64; 8],
    t_lo: u64,
    t_hi: u64,
    buf: [u8; 128],
    buf_len: usize,
    out_len: usize,
}

#[inline(always)]
fn blake2b_g(v: &mut [u64; 16], a: usize, b: usize, c: usize, d: usize, x: u64, y: u64) {
    v[a] = v[a].wrapping_add(v[b]).wrapping_add(x);
    v[d] = (v[d] ^ v[a]).rotate_right(32);
    v[c] = v[c].wrapping_add(v[d]);
    v[b] = (v[b] ^ v[c]).rotate_right(24);
    v[a] = v[a].wrapping_add(v[b]).wrapping_add(y);
    v[d] = (v[d] ^ v[a]).rotate_right(16);
    v[c] = v[c].wrapping_add(v[d]);
    v[b] = (v[b] ^ v[c]).rotate_right(63);
}

impl Blake2b {
    fn with_personal(out_len: usize, personal: &[u8; 16]) -> Self {
        let mut h = BLAKE2B_IV;
        h[0] ^= 0x0101_0000u64 ^ (out_len as u64);
        h[6] ^= u64_le(personal, 0);
        h[7] ^= u64_le(personal, 8);
        Self {
            h,
            t_lo: 0,
            t_hi: 0,
            buf: [0u8; 128],
            buf_len: 0,
            out_len,
        }
    }

    fn compress(&mut self, block: &[u8; 128], is_last: bool) {
        let mut m = [0u64; 16];
        let mut i = 0usize;
        while i < 16 {
            m[i] = u64_le(block, i * 8);
            i += 1;
        }
        let mut v = [
            self.h[0],
            self.h[1],
            self.h[2],
            self.h[3],
            self.h[4],
            self.h[5],
            self.h[6],
            self.h[7],
            BLAKE2B_IV[0],
            BLAKE2B_IV[1],
            BLAKE2B_IV[2],
            BLAKE2B_IV[3],
            BLAKE2B_IV[4] ^ self.t_lo,
            BLAKE2B_IV[5] ^ self.t_hi,
            if is_last {
                BLAKE2B_IV[6] ^ u64::MAX
            } else {
                BLAKE2B_IV[6]
            },
            BLAKE2B_IV[7],
        ];

        let mut r = 0usize;
        while r < 12 {
            let s = &BLAKE2B_SIGMA[r];
            blake2b_g(&mut v, 0, 4, 8, 12, m[s[0]], m[s[1]]);
            blake2b_g(&mut v, 1, 5, 9, 13, m[s[2]], m[s[3]]);
            blake2b_g(&mut v, 2, 6, 10, 14, m[s[4]], m[s[5]]);
            blake2b_g(&mut v, 3, 7, 11, 15, m[s[6]], m[s[7]]);
            blake2b_g(&mut v, 0, 5, 10, 15, m[s[8]], m[s[9]]);
            blake2b_g(&mut v, 1, 6, 11, 12, m[s[10]], m[s[11]]);
            blake2b_g(&mut v, 2, 7, 8, 13, m[s[12]], m[s[13]]);
            blake2b_g(&mut v, 3, 4, 9, 14, m[s[14]], m[s[15]]);
            r += 1;
        }

        i = 0;
        while i < 8 {
            self.h[i] ^= v[i] ^ v[i + 8];
            i += 1;
        }
    }

    #[inline(always)]
    fn add_counter(&mut self, inc: u64) {
        let (nl, carry) = self.t_lo.overflowing_add(inc);
        self.t_lo = nl;
        if carry {
            self.t_hi = self.t_hi.wrapping_add(1);
        }
    }

    fn update(&mut self, data: &[u8]) {
        if data.is_empty() {
            return;
        }
        let mut idx = 0usize;
        if self.buf_len == 128 {
            self.add_counter(128);
            let blk = self.buf;
            self.compress(&blk, false);
            self.buf_len = 0;
        }
        if self.buf_len > 0 {
            let take = core::cmp::min(128 - self.buf_len, data.len());
            let mut k = 0usize;
            while k < take {
                self.buf[self.buf_len + k] = data[k];
                k += 1;
            }
            self.buf_len += take;
            idx += take;
            if self.buf_len == 128 && idx < data.len() {
                self.add_counter(128);
                let blk = self.buf;
                self.compress(&blk, false);
                self.buf_len = 0;
            }
        }
        while idx + 128 < data.len() {
            let mut blk = [0u8; 128];
            let mut k = 0usize;
            while k < 128 {
                blk[k] = data[idx + k];
                k += 1;
            }
            self.add_counter(128);
            self.compress(&blk, false);
            idx += 128;
        }
        while idx < data.len() {
            self.buf[self.buf_len] = data[idx];
            self.buf_len += 1;
            idx += 1;
        }
    }

    fn finalize_into(mut self, out: &mut [u8]) {
        self.add_counter(self.buf_len as u64);
        let mut k = self.buf_len;
        while k < 128 {
            self.buf[k] = 0;
            k += 1;
        }
        let blk = self.buf;
        self.compress(&blk, true);

        let mut full_out = [0u8; 64];
        let mut i = 0usize;
        while i < 8 {
            let b = self.h[i].to_le_bytes();
            let j = i * 8;
            full_out[j] = b[0];
            full_out[j + 1] = b[1];
            full_out[j + 2] = b[2];
            full_out[j + 3] = b[3];
            full_out[j + 4] = b[4];
            full_out[j + 5] = b[5];
            full_out[j + 6] = b[6];
            full_out[j + 7] = b[7];
            i += 1;
        }
        let n = core::cmp::min(self.out_len, out.len());
        i = 0;
        while i < n {
            out[i] = full_out[i];
            i += 1;
        }
    }
}

fn blake2b_256(personal: &[u8; 16], data: &[u8]) -> [u8; 32] {
    let mut h = Blake2b::with_personal(32, personal);
    h.update(data);
    let mut out = [0u8; 32];
    h.finalize_into(&mut out);
    out
}

// ============================================================================
// Alignment-safe integer & CompactSize helpers
// ============================================================================

#[inline(always)]
fn u16_le(b: &[u8], off: usize) -> u16 {
    u16::from_le_bytes([b[off], b[off + 1]])
}

#[inline(always)]
fn u32_le(b: &[u8], off: usize) -> u32 {
    u32::from_le_bytes([b[off], b[off + 1], b[off + 2], b[off + 3]])
}

#[inline(always)]
fn u64_le(b: &[u8], off: usize) -> u64 {
    u64::from_le_bytes([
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

#[inline(always)]
fn i64_le(b: &[u8], off: usize) -> i64 {
    i64::from_le_bytes([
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

#[inline(always)]
fn bytes_eq(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let mut diff: u8 = 0;
    let mut i = 0usize;
    while i < a.len() {
        diff |= a[i] ^ b[i];
        i += 1;
    }
    diff == 0
}

fn read_compact_size(b: &[u8], pos: &mut usize) -> Option<usize> {
    if *pos >= b.len() {
        return None;
    }
    let first = b[*pos];
    *pos += 1;
    match first {
        0x00..=0xfc => Some(first as usize),
        0xfd => {
            if *pos + 2 > b.len() {
                return None;
            }
            let v = u16_le(b, *pos) as usize;
            *pos += 2;
            if v < 0xfd {
                return None;
            }
            Some(v)
        }
        0xfe => {
            if *pos + 4 > b.len() {
                return None;
            }
            let v = u32_le(b, *pos) as usize;
            *pos += 4;
            if v < 0x1_0000 {
                return None;
            }
            Some(v)
        }
        0xff => {
            if *pos + 8 > b.len() {
                return None;
            }
            let v = u64_le(b, *pos);
            *pos += 8;
            if v < 0x1_0000_0000 || v > (usize::MAX as u64) {
                return None;
            }
            Some(v as usize)
        }
    }
}

// ============================================================================
// Zcash Compact Target (nBits) Expansion & 256-bit LE Comparison
// ============================================================================

fn expand_compact_target_le(n_compact: u32) -> Option<[u8; 32]> {
    let n_size = ((n_compact >> 24) & 0xff) as usize;
    let n_word = n_compact & 0x007f_ffff;
    if n_word == 0 {
        return None;
    }
    // Reject negative compact targets (sign bit 0x00800000).
    if (n_compact & 0x0080_0000) != 0 {
        return None;
    }

    let b0 = (n_word & 0xff) as u8;
    let b1 = ((n_word >> 8) & 0xff) as u8;
    let b2 = ((n_word >> 16) & 0xff) as u8;

    let mut target = [0u8; 32];
    let bytes = [b0, b1, b2];
    let mut k = 0usize;
    while k < 3 {
        let bk = bytes[k];
        if n_size + k >= 3 {
            let pos = n_size + k - 3;
            if pos >= 32 {
                if bk != 0 {
                    return None; // 256-bit target overflow
                }
            } else {
                target[pos] = bk;
            }
        }
        k += 1;
    }

    let mut any_nonzero = false;
    let mut i = 0usize;
    while i < 32 {
        if target[i] != 0 {
            any_nonzero = true;
            break;
        }
        i += 1;
    }
    if !any_nonzero {
        return None;
    }
    Some(target)
}

#[inline(always)]
fn u256_le_lte(a: &[u8; 32], b: &[u8; 32]) -> bool {
    let mut i = 32usize;
    while i > 0 {
        i -= 1;
        if a[i] < b[i] {
            return true;
        }
        if a[i] > b[i] {
            return false;
        }
    }
    true
}

// ============================================================================
// Zcash Equihash (200, 9) & (48, 5) Wagner Collision-Tree + PoW Verifier
// ============================================================================

fn unpack_indices(sol: &[u8], index_bits: usize, out: &mut [u32], count: usize) -> bool {
    if sol.len() * 8 != count * index_bits {
        return false;
    }
    let mask: u32 = (1u32 << index_bits) - 1;
    let mut acc_val: u64 = 0;
    let mut acc_bits: usize = 0;
    let mut out_idx = 0usize;
    let mut i = 0usize;
    while i < sol.len() {
        acc_val = (acc_val << 8) | (sol[i] as u64);
        acc_bits += 8;
        if acc_bits >= index_bits {
            acc_bits -= index_bits;
            if out_idx >= count {
                return false;
            }
            out[out_idx] = ((acc_val >> acc_bits) as u32) & mask;
            out_idx += 1;
        }
        i += 1;
    }
    out_idx == count && acc_bits == 0
}

fn check_all_distinct(indices: &[u32], count: usize) -> bool {
    let mut sorted = [0u32; 512];
    let mut i = 0usize;
    while i < count {
        sorted[i] = indices[i];
        i += 1;
    }
    // Shellsort with Ciura gaps for O(N log N) zero-recursion sorting of <= 512 elements.
    let gaps: [usize; 6] = [132, 57, 23, 10, 4, 1];
    let mut g_idx = 0usize;
    while g_idx < gaps.len() {
        let gap = gaps[g_idx];
        i = gap;
        while i < count {
            let tmp = sorted[i];
            let mut j = i;
            while j >= gap && sorted[j - gap] > tmp {
                sorted[j] = sorted[j - gap];
                j -= gap;
            }
            sorted[j] = tmp;
            i += 1;
        }
        g_idx += 1;
    }
    i = 1;
    while i < count {
        if sorted[i - 1] == sorted[i] {
            return false;
        }
        i += 1;
    }
    true
}

fn expand_chunks(raw_leaf: &[u8], c_bits: usize, num_chunks: usize, out: &mut [u32; 10]) {
    let mask: u32 = (1u32 << c_bits) - 1;
    let mut acc_val: u64 = 0;
    let mut acc_bits: usize = 0;
    let mut out_idx = 0usize;
    let mut i = 0usize;
    while i < raw_leaf.len() {
        acc_val = (acc_val << 8) | (raw_leaf[i] as u64);
        acc_bits += 8;
        while acc_bits >= c_bits && out_idx < num_chunks {
            acc_bits -= c_bits;
            out[out_idx] = ((acc_val >> acc_bits) as u32) & mask;
            out_idx += 1;
        }
        i += 1;
    }
}

fn verify_zcash_header_and_equihash(
    n: u32,
    k: u32,
    max_target_nbits: u32,
    raw_header: &[u8],
) -> Option<[u8; 32]> {
    // Support Zcash Mainnet/Testnet (200, 9) and Zcash Regtest (48, 5).
    let (num_indices, c_bits, sol_len, per_hash, leaf_bytes, hash_out_len) =
        if n == 200 && k == 9 {
            (512usize, 20usize, 1344usize, 2u32, 25usize, 50usize)
        } else if n == 48 && k == 5 {
            (32usize, 8usize, 36usize, 10u32, 6usize, 60usize)
        } else {
            return None;
        };

    if raw_header.len() <= 140 {
        return None;
    }
    let header140 = &raw_header[0..140];
    let mut pos = 140usize;
    let parsed_sol_len = read_compact_size(raw_header, &mut pos)?;
    if parsed_sol_len != sol_len || pos + sol_len != raw_header.len() {
        return None;
    }
    let sol = &raw_header[pos..pos + sol_len];

    // 1. Verify PoW difficulty target FIRST (fast reject before 512 BLAKE2b hashes).
    let header_nbits = u32_le(header140, 104);
    let header_target = expand_compact_target_le(header_nbits)?;
    if max_target_nbits != 0 {
        let ceiling_target = expand_compact_target_le(max_target_nbits)?;
        if !u256_le_lte(&header_target, &ceiling_target) {
            return None;
        }
    }
    let block_hash = sha256d(raw_header);
    if !u256_le_lte(&block_hash, &header_target) {
        return None;
    }

    // 2. Unpack compressed (c_bits + 1)-bit big-endian solution indices & enforce uniqueness.
    let mut indices = [0u32; 512];
    if !unpack_indices(sol, c_bits + 1, &mut indices, num_indices) {
        return None;
    }
    if !check_all_distinct(&indices, num_indices) {
        return None;
    }

    // 3. Seed personalized BLAKE2b state ("ZcashPoW" || u32_le(n) || u32_le(k)) with 140-byte header.
    let n_le = n.to_le_bytes();
    let k_le = k.to_le_bytes();
    let personal: [u8; 16] = [
        b'Z', b'c', b'a', b's', b'h', b'P', b'o', b'W', n_le[0], n_le[1], n_le[2], n_le[3],
        k_le[0], k_le[1], k_le[2], k_le[3],
    ];
    let mut base_state = Blake2b::with_personal(hash_out_len, &personal);
    base_state.update(header140);

    // 4. Single-pass post-order Wagner collision-tree verification across all K levels:
    //    - Verifies c_bits collision equality at every internal merge node
    //    - Verifies strict canonical subtree ordering (min(left) < min(right)) at every level
    //    - Verifies full N-bit XOR sum == 0 at the root
    let k_usize = k as usize;
    let num_chunks = k_usize + 1;
    let mut pending = [[0u32; 10]; 10];
    let mut pending_min_idx = [0u32; 10];
    let mut cached_g: u32 = u32::MAX;
    let mut digest_buf = [0u8; 64];

    let mut leaf = 0usize;
    while leaf < num_indices {
        let idx = indices[leaf];
        let g = idx / per_hash;
        if g != cached_g {
            let mut st = base_state.clone();
            st.update(&g.to_le_bytes());
            st.finalize_into(&mut digest_buf[0..hash_out_len]);
            cached_g = g;
        }
        let start = ((idx % per_hash) as usize) * leaf_bytes;
        let mut row = [0u32; 10];
        expand_chunks(
            &digest_buf[start..start + leaf_bytes],
            c_bits,
            num_chunks,
            &mut row,
        );
        let mut cur_min_idx = idx;

        let mut height = 0usize;
        while ((leaf >> height) & 1) == 1 {
            let rem_chunks = num_chunks - height;
            // Collision check on leading c_bits chunk at this height.
            if pending[height][0] != row[0] {
                return None;
            }
            // Canonical Wagner tree index order check (left subtree min < right subtree min).
            if pending_min_idx[height] >= cur_min_idx {
                return None;
            }
            cur_min_idx = pending_min_idx[height];

            // Trim collided chunk and XOR remaining chunks.
            let mut c = 0usize;
            while c + 1 < rem_chunks {
                row[c] = pending[height][c + 1] ^ row[c + 1];
                c += 1;
            }
            row[rem_chunks - 1] = 0;
            height += 1;
        }

        let rem_chunks = num_chunks - height;
        let mut c = 0usize;
        while c < rem_chunks {
            pending[height][c] = row[c];
            c += 1;
        }
        pending_min_idx[height] = cur_min_idx;
        leaf += 1;
    }

    // Root holds the final remaining c_bits chunk after K trims; must be 0.
    if pending[k_usize][0] != 0 {
        return None;
    }

    Some(block_hash)
}

// ============================================================================
// Zcash Transaction Output & Bounty Tag Inspection (v1-v4 SHA256d + v5 ZIP-244)
// ============================================================================

fn check_vault_and_memo_outputs(
    vouts_slice: &[u8],
    vout_count: usize,
    require_exact_slice: bool,
    deposit_vout_idx: usize,
    memo_vout_idx: usize,
    expected_zatoshis: u64,
    expected_vault_p2sh: &[u8],
    expected_bounty_tag: &[u8; 53],
) -> Option<usize> {
    if deposit_vout_idx == memo_vout_idx
        || deposit_vout_idx >= vout_count
        || memo_vout_idx >= vout_count
    {
        return None;
    }
    let mut pos = 0usize;
    let mut deposit_ok = false;
    let mut memo_ok = false;

    let mut i = 0usize;
    while i < vout_count {
        if pos + 8 > vouts_slice.len() {
            return None;
        }
        let val_i64 = i64_le(vouts_slice, pos);
        pos += 8;
        if val_i64 < 0 {
            return None;
        }
        let zatoshis = val_i64 as u64;
        if zatoshis > ZCASH_MAX_MONEY {
            return None;
        }
        let script_len = read_compact_size(vouts_slice, &mut pos)?;
        if pos + script_len > vouts_slice.len() {
            return None;
        }
        let script = &vouts_slice[pos..pos + script_len];
        pos += script_len;

        if i == deposit_vout_idx {
            // Standard Zcash P2SH scriptPubKey: OP_HASH160 (0xa9) PUSH20 (0x14) <20B> OP_EQUAL (0x87)
            if zatoshis < expected_zatoshis
                || script.len() != 23
                || script[0] != 0xa9
                || script[1] != 0x14
                || script[22] != 0x87
                || !bytes_eq(&script[2..22], expected_vault_p2sh)
            {
                return None;
            }
            deposit_ok = true;
        } else if i == memo_vout_idx {
            // Canonical OP_RETURN (0x6a) PUSH53 (0x35) <53-byte BNKZEC01 tag>
            if script.len() != 55
                || script[0] != 0x6a
                || script[1] != 0x35
                || !bytes_eq(&script[2..55], expected_bounty_tag)
            {
                return None;
            }
            memo_ok = true;
        }
        i += 1;
    }

    if require_exact_slice && pos != vouts_slice.len() {
        return None;
    }
    if !deposit_ok || !memo_ok {
        return None;
    }
    Some(pos)
}

fn verify_serialized_v1_v4_tx(
    raw_tx: &[u8],
    deposit_vout_idx: usize,
    memo_vout_idx: usize,
    expected_zatoshis: u64,
    expected_vault_p2sh: &[u8],
    expected_bounty_tag: &[u8; 53],
) -> Option<[u8; 32]> {
    if raw_tx.len() < 10 {
        return None;
    }
    let hdr = u32_le(raw_tx, 0);
    let overwintered = (hdr >> 31) != 0;
    let version = hdr & 0x7fff_ffff;
    let mut pos = 4usize;

    if overwintered {
        if pos + 4 > raw_tx.len() {
            return None;
        }
        let vg = u32_le(raw_tx, pos);
        pos += 4;
        if version == 3 {
            if vg != OVERWINTER_VERSION_GROUP_ID {
                return None;
            }
        } else if version == 4 {
            if vg != SAPLING_VERSION_GROUP_ID {
                return None;
            }
        } else {
            return None;
        }
    } else if version != 1 && version != 2 {
        return None;
    }

    let vin_count = read_compact_size(raw_tx, &mut pos)?;
    if vin_count == 0 {
        return None;
    }
    let mut i = 0usize;
    while i < vin_count {
        if pos + 36 > raw_tx.len() {
            return None;
        }
        pos += 36;
        let script_len = read_compact_size(raw_tx, &mut pos)?;
        if pos + script_len + 4 > raw_tx.len() {
            return None;
        }
        pos += script_len + 4;
        i += 1;
    }

    let vout_count = read_compact_size(raw_tx, &mut pos)?;
    if vout_count < 2 {
        return None;
    }
    let consumed = check_vault_and_memo_outputs(
        &raw_tx[pos..],
        vout_count,
        false,
        deposit_vout_idx,
        memo_vout_idx,
        expected_zatoshis,
        expected_vault_p2sh,
        expected_bounty_tag,
    )?;
    pos += consumed;

    // nLockTime (4B)
    if pos + 4 > raw_tx.len() {
        return None;
    }
    pos += 4;

    if !overwintered {
        if version == 1 {
            if pos != raw_tx.len() {
                return None;
            }
        } else if pos < raw_tx.len() {
            // v2 Sprout nJoinSplit
            let n_js = read_compact_size(raw_tx, &mut pos)?;
            let js_bytes = n_js.checked_mul(1802)?;
            let extra = if n_js > 0 { 96usize } else { 0usize };
            if pos.checked_add(js_bytes)?.checked_add(extra)? != raw_tx.len() {
                return None;
            }
        }
    } else {
        // nExpiryHeight (4B)
        if pos + 4 > raw_tx.len() {
            return None;
        }
        pos += 4;
        if version == 3 {
            let n_js = read_compact_size(raw_tx, &mut pos)?;
            let js_bytes = n_js.checked_mul(1802)?;
            let extra = if n_js > 0 { 96usize } else { 0usize };
            if pos.checked_add(js_bytes)?.checked_add(extra)? != raw_tx.len() {
                return None;
            }
        } else {
            // v4 Sapling: valueBalance (8B) + vShieldedSpend + vShieldedOutput + vJoinSplit + optional bindingSig
            if pos + 8 > raw_tx.len() {
                return None;
            }
            pos += 8;
            let n_spend = read_compact_size(raw_tx, &mut pos)?;
            pos = pos.checked_add(n_spend.checked_mul(384)?)?;
            if pos > raw_tx.len() {
                return None;
            }
            let n_out = read_compact_size(raw_tx, &mut pos)?;
            pos = pos.checked_add(n_out.checked_mul(948)?)?;
            if pos > raw_tx.len() {
                return None;
            }
            let n_js = read_compact_size(raw_tx, &mut pos)?;
            pos = pos.checked_add(n_js.checked_mul(1698)?)?;
            if n_js > 0 {
                pos = pos.checked_add(96)?;
            }
            if n_spend > 0 || n_out > 0 {
                pos = pos.checked_add(64)?;
            }
            if pos != raw_tx.len() {
                return None;
            }
        }
    }

    Some(sha256d(raw_tx))
}

fn verify_zip244_v5_tx(
    witness: &[u8],
    pos: &mut usize,
    deposit_vout_idx: usize,
    expected_zatoshis: u64,
    expected_vault_p2sh: &[u8],
    expected_bounty_tag: &[u8; 53],
) -> Option<([u8; 32], usize)> {
    // header20 (20B) + prevoutsDigest (32B) + sequenceDigest (32B) + saplingDigest (32B) + orchardDigest (32B) + voutCount (4B) + rawVoutsLen (4B)
    if *pos + 156 > witness.len() {
        return None;
    }
    let header20 = &witness[*pos..*pos + 20];
    *pos += 20;
    let ver = u32_le(header20, 0);
    let vg = u32_le(header20, 4);
    if ver != 0x8000_0005 || vg != NU5_VERSION_GROUP_ID {
        return None;
    }
    let branch_id = &header20[8..12];

    let prevouts_digest = &witness[*pos..*pos + 32];
    *pos += 32;
    let sequence_digest = &witness[*pos..*pos + 32];
    *pos += 32;
    let sapling_digest = &witness[*pos..*pos + 32];
    *pos += 32;
    let orchard_digest = &witness[*pos..*pos + 32];
    *pos += 32;

    let vout_count = u32_be(witness, *pos) as usize;
    *pos += 4;
    let raw_vouts_len = u32_be(witness, *pos) as usize;
    *pos += 4;
    if vout_count < 2 || *pos + raw_vouts_len + 4 > witness.len() {
        return None;
    }
    let raw_vouts = &witness[*pos..*pos + raw_vouts_len];
    *pos += raw_vouts_len;

    let memo_vout_idx = u32_be(witness, *pos) as usize;
    *pos += 4;

    check_vault_and_memo_outputs(
        raw_vouts,
        vout_count,
        true,
        deposit_vout_idx,
        memo_vout_idx,
        expected_zatoshis,
        expected_vault_p2sh,
        expected_bounty_tag,
    )?;

    let header_digest = blake2b_256(b"ZTxIdHeadersHash", header20);
    let outputs_digest = blake2b_256(b"ZTxIdOutputsHash", raw_vouts);

    let mut transp_pre = [0u8; 96];
    let mut k = 0usize;
    while k < 32 {
        transp_pre[k] = prevouts_digest[k];
        transp_pre[32 + k] = sequence_digest[k];
        transp_pre[64 + k] = outputs_digest[k];
        k += 1;
    }
    let transparent_digest = blake2b_256(b"ZTxIdTranspaHash", &transp_pre);

    let mut txid_pers = [0u8; 16];
    let prefix = b"ZcashTxHash_";
    k = 0;
    while k < 12 {
        txid_pers[k] = prefix[k];
        k += 1;
    }
    txid_pers[12] = branch_id[0];
    txid_pers[13] = branch_id[1];
    txid_pers[14] = branch_id[2];
    txid_pers[15] = branch_id[3];

    let mut root_pre = [0u8; 128];
    k = 0;
    while k < 32 {
        root_pre[k] = header_digest[k];
        root_pre[32 + k] = transparent_digest[k];
        root_pre[64 + k] = sapling_digest[k];
        root_pre[96 + k] = orchard_digest[k];
        k += 1;
    }
    let txid = blake2b_256(&txid_pers, &root_pre);
    Some((txid, memo_vout_idx))
}

#[inline(always)]
fn write_output_hash(output_ptr: usize, hash: &[u8; 32]) {
    let mut k = 0usize;
    while k < 32 {
        unsafe {
            core::ptr::write_volatile((output_ptr + k) as *mut u8, hash[k]);
        }
        k += 1;
    }
}

#[no_mangle]
pub extern "C" fn rust_main(input_ptr: usize, input_len: usize, output_ptr: usize) -> usize {
    if input_len < 17 || input_len > 12288 {
        return 0;
    }
    let frame = unsafe { core::slice::from_raw_parts(input_ptr as *const u8, input_len) };
    let mode = frame[0];

    if mode == MODE_HEADER_ONLY {
        let n = u32_be(frame, 1);
        let k = u32_be(frame, 5);
        let max_target_nbits = u32_be(frame, 9);
        let raw_hdr_len = u32_be(frame, 13) as usize;
        if 17 + raw_hdr_len != input_len {
            return 0;
        }
        let block_hash = match verify_zcash_header_and_equihash(
            n,
            k,
            max_target_nbits,
            &frame[17..17 + raw_hdr_len],
        ) {
            Some(h) => h,
            None => return 0,
        };
        write_output_hash(output_ptr, &block_hash);
        return 1;
    }

    if mode != MODE_DEPOSIT_SPV || input_len < 127 {
        return 0;
    }

    // Trusted 122-byte public header packed by ZcashBountyRegistry.sol:
    //   [0]        mode = 0x02 (u8)
    //   [1..5)     equihashN (u32_be)
    //   [5..9)     equihashK (u32_be)
    //   [9..13)    maxTargetNBits (u32_be)
    //   [13..45)   expectedTxid (bytes32, wire LE)
    //   [45..49)   depositVoutIdx (u32_be)
    //   [49..57)   expectedZatoshis (u64_be)
    //   [57..77)   expectedVaultP2SH (bytes20)
    //   [77..85)   bunkerChainId (u64_be)
    //   [85]       targetKind (u8: 1=CipherVault, 2=ConsensusSubnet)
    //   [86..90)   targetId (u32_be)
    //   [90..122)  pinnedVerifierCodeHash (bytes32)
    let n = u32_be(frame, 1);
    let k = u32_be(frame, 5);
    let max_target_nbits = u32_be(frame, 9);
    let expected_txid = &frame[13..45];
    let deposit_vout_idx = u32_be(frame, 45) as usize;
    let expected_zatoshis = u64_be(frame, 49);
    let expected_vault_p2sh = &frame[57..77];
    let target_kind = frame[85];
    let target_id = u32_be(frame, 86);
    if expected_zatoshis == 0
        || expected_zatoshis > ZCASH_MAX_MONEY
        || (target_kind != 1 && target_kind != 2)
        || target_id == 0
    {
        return 0;
    }

    // Build canonical 53-byte BunkerNet Zcash bounty OP_RETURN payload:
    // "BNKZEC01" (8B) || bunkerChainId (8B_be) || targetKind (1B) || targetId (4B_be) || pinnedVerifierCodeHash (32B)
    let mut expected_tag = [0u8; 53];
    let magic = b"BNKZEC01";
    let mut m = 0usize;
    while m < 8 {
        expected_tag[m] = magic[m];
        m += 1;
    }
    m = 0;
    while m < 45 {
        expected_tag[8 + m] = frame[77 + m];
        m += 1;
    }

    // Parse untrusted SPV witness starting at offset 122.
    let mut pos = 122usize;
    if pos + 4 > input_len {
        return 0;
    }
    let raw_hdr_len = u32_be(frame, pos) as usize;
    pos += 4;
    if raw_hdr_len < 141 || pos + raw_hdr_len >= input_len {
        return 0;
    }
    let raw_header = &frame[pos..pos + raw_hdr_len];
    pos += raw_hdr_len;

    // 1. Verify Zcash block header Equihash + PoW difficulty.
    let block_hash =
        match verify_zcash_header_and_equihash(n, k, max_target_nbits, raw_header) {
            Some(h) => h,
            None => return 0,
        };
    let header_merkle_root = &raw_header[36..68];

    // 2. Parse & verify transaction outputs + txid.
    if pos >= input_len {
        return 0;
    }
    let tx_format = frame[pos];
    pos += 1;

    let computed_txid: [u8; 32];
    if tx_format == TX_FORMAT_SERIALIZED_V1_V4 {
        if pos + 8 > input_len {
            return 0;
        }
        let tx_len = u32_be(frame, pos) as usize;
        pos += 4;
        if tx_len < 10 || pos + tx_len + 4 > input_len {
            return 0;
        }
        let raw_tx = &frame[pos..pos + tx_len];
        pos += tx_len;
        let memo_vout_idx = u32_be(frame, pos) as usize;
        pos += 4;
        computed_txid = match verify_serialized_v1_v4_tx(
            raw_tx,
            deposit_vout_idx,
            memo_vout_idx,
            expected_zatoshis,
            expected_vault_p2sh,
            &expected_tag,
        ) {
            Some(t) => t,
            None => return 0,
        };
    } else if tx_format == TX_FORMAT_ZIP244_V5 {
        let (t, _memo_idx) = match verify_zip244_v5_tx(
            frame,
            &mut pos,
            deposit_vout_idx,
            expected_zatoshis,
            expected_vault_p2sh,
            &expected_tag,
        ) {
            Some(v) => v,
            None => return 0,
        };
        computed_txid = t;
    } else {
        return 0;
    }

    if !bytes_eq(&computed_txid, expected_txid) {
        return 0;
    }

    // 3. Verify SHA256d Merkle inclusion proof into verified block header's hashMerkleRoot.
    if pos + 5 > input_len {
        return 0;
    }
    let tx_index = u32_be(frame, pos);
    pos += 4;
    let merkle_depth = frame[pos] as usize;
    pos += 1;
    if merkle_depth > 32 || pos + merkle_depth * 32 != input_len {
        return 0;
    }
    if merkle_depth < 32 && (tx_index >> (merkle_depth as u32)) != 0 {
        return 0;
    }

    let mut cur = computed_txid;
    let mut idx = tx_index;
    let mut d = 0usize;
    while d < merkle_depth {
        let mut sib = [0u8; 32];
        let mut k_idx = 0usize;
        while k_idx < 32 {
            sib[k_idx] = frame[pos + k_idx];
            k_idx += 1;
        }
        pos += 32;
        if (idx & 1) == 0 {
            cur = sha256d_pair(&cur, &sib);
        } else {
            cur = sha256d_pair(&sib, &cur);
        }
        idx >>= 1;
        d += 1;
    }

    if !bytes_eq(&cur, header_merkle_root) {
        return 0;
    }

    write_output_hash(output_ptr, &block_hash);
    1
}
