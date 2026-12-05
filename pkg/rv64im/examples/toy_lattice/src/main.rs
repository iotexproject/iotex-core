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

const Q: i64 = 257;
const NORM_BOUND: i16 = 96;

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

fn read_u64_le(b: &[u8]) -> u64 {
    u64::from_le_bytes([b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7]])
}

#[no_mangle]
pub extern "C" fn rust_main(frame_ptr: *const u8, frame_len: usize, _out_ptr: *mut u8) -> u64 {
    if frame_len < 32 || frame_len > 12288 {
        return 0;
    }
    let frame = unsafe { core::slice::from_raw_parts(frame_ptr, frame_len) };
    let selector = read_u64_le(&frame[0..8]);
    let pk_len = read_u64_le(&frame[8..16]) as usize;
    let in_len = read_u64_le(&frame[16..24]) as usize;
    let aux_len = read_u64_le(&frame[24..32]) as usize;

    // Toy SIS-style lattice verifier (q=257, 16x32):
    // pk = seed_A[16] || t[32] (16 u16_le < 257) = 48 bytes
    // input = digest[32]
    // sig = w[32] (16 u16_le < 257) || z[64] (32 i16_le, |z_j| <= 96) = 96 bytes
    if selector != 1 || pk_len != 48 || in_len != 32 || aux_len != 96 {
        return 0;
    }
    if 32 + pk_len + in_len + aux_len != frame_len {
        return 0;
    }

    let pk = &frame[32..80];
    let seed_a = &pk[0..16];
    let t_bytes = &pk[16..48];
    let digest = &frame[80..112];
    let sig = &frame[112..208];
    let w_bytes = &sig[0..32];
    let z_bytes = &sig[32..96];

    let mut t = [0i64; 16];
    let mut w = [0i64; 16];
    let mut i = 0usize;
    while i < 16 {
        let tv = u16::from_le_bytes([t_bytes[2 * i], t_bytes[2 * i + 1]]) as i64;
        let wv = u16::from_le_bytes([w_bytes[2 * i], w_bytes[2 * i + 1]]) as i64;
        if tv >= Q || wv >= Q {
            return 0;
        }
        t[i] = tv;
        w[i] = wv;
        i += 1;
    }

    let mut z = [0i64; 32];
    let mut j = 0usize;
    while j < 32 {
        let zv = i16::from_le_bytes([z_bytes[2 * j], z_bytes[2 * j + 1]]);
        if zv < -NORM_BOUND || zv > NORM_BOUND {
            return 0;
        }
        z[j] = zv as i64;
        j += 1;
    }

    let mut ch = Sha256::new();
    ch.update(b"IoTeX-ToyLattice-v1");
    ch.update(pk);
    ch.update(digest);
    ch.update(w_bytes);
    let c_digest = ch.finalize();
    let c = ((c_digest[0] as i64) % 15) + 1;

    let mut ok = 1u64;
    i = 0;
    while i < 16 {
        let mut h0 = Sha256::new();
        h0.update(b"TOY-A");
        h0.update(seed_a);
        h0.update(&[i as u8, 0]);
        let row0 = h0.finalize();

        let mut h1 = Sha256::new();
        h1.update(b"TOY-A");
        h1.update(seed_a);
        h1.update(&[i as u8, 1]);
        let row1 = h1.finalize();

        let mut acc: i64 = 0;
        j = 0;
        while j < 16 {
            let a0 = (u16::from_le_bytes([row0[2 * j], row0[2 * j + 1]]) as i64) % Q;
            let a1 = (u16::from_le_bytes([row1[2 * j], row1[2 * j + 1]]) as i64) % Q;
            acc += a0 * z[j];
            acc += a1 * z[16 + j];
            j += 1;
        }
        acc -= c * t[i];
        let lhs = ((acc % Q) + Q) % Q;
        if lhs != w[i] {
            ok = 0;
        }
        i += 1;
    }
    ok
}
