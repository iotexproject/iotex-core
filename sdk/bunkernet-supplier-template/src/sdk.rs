use core::panic::PanicInfo;

const INPUT_BASE_ADDR: usize = 0x21000;
const INPUT_LIMIT_ADDR: usize = 0x24000;
const MAX_SANDBOX_INPUT_BYTES: usize = 12288;
const HEADER_BYTES: usize = 32;
const SELECTOR_VERIFY: u64 = 1;

#[panic_handler]
fn panic(_: &PanicInfo) -> ! {
    loop {}
}

core::arch::global_asm!(
    ".section .text.entry, \"ax\"",
    ".global _start",
    "_start:",
    "li sp, 0x400000",
    "call __bunkernet_verify_entry",
    "li a7, 0",
    "ecall",
);

#[inline]
fn read_u64_le(buf: &[u8]) -> u64 {
    u64::from_le_bytes([
        buf[0], buf[1], buf[2], buf[3], buf[4], buf[5], buf[6], buf[7],
    ])
}

#[no_mangle]
pub extern "C" fn __bunkernet_verify_entry(
    frame_ptr: *const u8,
    frame_len: usize,
    _out_ptr: *mut u8,
) -> u64 {
    let ptr_addr = frame_ptr as usize;
    if ptr_addr < INPUT_BASE_ADDR || frame_len < HEADER_BYTES || frame_len > MAX_SANDBOX_INPUT_BYTES {
        return 0;
    }
    match ptr_addr.checked_add(frame_len) {
        Some(end) if end <= INPUT_LIMIT_ADDR => {}
        _ => return 0,
    }

    // SAFETY: ptr_addr..ptr_addr+frame_len is strictly bounded inside [0x21000, 0x24000).
    let frame = unsafe { core::slice::from_raw_parts(frame_ptr, frame_len) };

    let selector = read_u64_le(&frame[0..8]);
    let pk_len = read_u64_le(&frame[8..16]);
    let in_len = read_u64_le(&frame[16..24]);
    let sig_len = read_u64_le(&frame[24..32]);

    if selector != SELECTOR_VERIFY || in_len != 32 {
        return 0;
    }

    let pk_len = match usize::try_from(pk_len) {
        Ok(v) => v,
        Err(_) => return 0,
    };
    let in_len = match usize::try_from(in_len) {
        Ok(v) => v,
        Err(_) => return 0,
    };
    let sig_len = match usize::try_from(sig_len) {
        Ok(v) => v,
        Err(_) => return 0,
    };

    let digest_start = match HEADER_BYTES.checked_add(pk_len) {
        Some(v) => v,
        None => return 0,
    };
    let sig_start = match digest_start.checked_add(in_len) {
        Some(v) => v,
        None => return 0,
    };
    let total_len = match sig_start.checked_add(sig_len) {
        Some(v) => v,
        None => return 0,
    };
    if total_len != frame_len {
        return 0;
    }

    let pubkey = &frame[HEADER_BYTES..digest_start];
    let digest: &[u8; 32] = match frame[digest_start..sig_start].try_into() {
        Ok(d) => d,
        Err(_) => return 0,
    };
    let sig = &frame[sig_start..total_len];

    if crate::verify_signature(digest, pubkey, sig) {
        1
    } else {
        0
    }
}

/// Constant-time byte slice equality check.
pub fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let mut diff: u8 = 0;
    let mut i = 0;
    while i < a.len() {
        diff |= a[i] ^ b[i];
        i += 1;
    }
    diff == 0
}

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

pub const SHA256_INIT: [u32; 8] = [
    0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
];

core::arch::global_asm!(
    r#"
.macro SHA_ROUND a, b, c, d, e, f, g, h, wi, koff
    lwu   t0, \koff(a2)
    addw  t0, t0, \h
    addw  t0, t0, \wi
    xor   t1, \f, \g
    and   t1, t1, \e
    xor   t1, t1, \g
    addw  t0, t0, t1
    srliw t1, \e, 6
    slliw t2, \e, 26
    or    t1, t1, t2
    srliw t2, \e, 11
    slliw a0, \e, 21
    or    t2, t2, a0
    xor   t1, t1, t2
    srliw t2, \e, 25
    slliw a0, \e, 7
    or    t2, t2, a0
    xor   t1, t1, t2
    addw  t0, t0, t1
    addw  \d, \d, t0
    srliw t1, \a, 2
    slliw t2, \a, 30
    or    t1, t1, t2
    srliw t2, \a, 13
    slliw a0, \a, 19
    or    t2, t2, a0
    xor   t1, t1, t2
    srliw t2, \a, 22
    slliw a0, \a, 10
    or    t2, t2, a0
    xor   t1, t1, t2
    or    t2, \a, \b
    and   t2, t2, \c
    and   a0, \a, \b
    or    t2, t2, a0
    addw  \h, t0, t1
    addw  \h, \h, t2
.endm

.macro SHA_SCHED wi, w15, w7, w2
    srliw t0, \w15, 7
    slliw t1, \w15, 25
    or    t0, t0, t1
    srliw t1, \w15, 18
    slliw t2, \w15, 14
    or    t1, t1, t2
    xor   t0, t0, t1
    srliw t1, \w15, 3
    xor   t0, t0, t1
    addw  \wi, \wi, t0
    addw  \wi, \wi, \w7
    srliw t0, \w2, 17
    slliw t1, \w2, 15
    or    t0, t0, t1
    srliw t1, \w2, 19
    slliw t2, \w2, 13
    or    t1, t1, t2
    xor   t0, t0, t1
    srliw t1, \w2, 10
    xor   t0, t0, t1
    addw  \wi, \wi, t0
.endm

.macro SHA_STEP a, b, c, d, e, f, g, h, wi, w15, w7, w2, koff
    SHA_SCHED \wi, \w15, \w7, \w2
    SHA_ROUND \a, \b, \c, \d, \e, \f, \g, \h, \wi, \koff
.endm

.section .text
.global sha256_compress_asm
sha256_compress_asm:
    addi sp, sp, -128
    sd   ra,   0(sp)
    sd   gp,   8(sp)
    sd   tp,  16(sp)
    sd   s0,  24(sp)
    sd   s1,  32(sp)
    sd   s2,  40(sp)
    sd   s3,  48(sp)
    sd   s4,  56(sp)
    sd   s5,  64(sp)
    sd   s6,  72(sp)
    sd   s7,  80(sp)
    sd   s8,  88(sp)
    sd   s9,  96(sp)
    sd   s10, 104(sp)
    sd   s11, 112(sp)
    sd   a0,  120(sp)

    lw   s0,  0(a0)
    lw   s1,  4(a0)
    lw   s2,  8(a0)
    lw   s3, 12(a0)
    lw   s4, 16(a0)
    lw   s5, 20(a0)
    lw   s6, 24(a0)
    lw   s7, 28(a0)

    lw   s8,   0(a1)
    lw   s9,   4(a1)
    lw   s10,  8(a1)
    lw   s11, 12(a1)
    lw   a3,  16(a1)
    lw   a4,  20(a1)
    lw   a5,  24(a1)
    lw   a6,  28(a1)
    lw   a7,  32(a1)
    lw   t3,  36(a1)
    lw   t4,  40(a1)
    lw   t5,  44(a1)
    lw   t6,  48(a1)
    lw   gp,  52(a1)
    lw   tp,  56(a1)
    lw   ra,  60(a1)

    SHA_ROUND s0, s1, s2, s3, s4, s5, s6, s7, s8,   0
    SHA_ROUND s7, s0, s1, s2, s3, s4, s5, s6, s9,   4
    SHA_ROUND s6, s7, s0, s1, s2, s3, s4, s5, s10,  8
    SHA_ROUND s5, s6, s7, s0, s1, s2, s3, s4, s11, 12
    SHA_ROUND s4, s5, s6, s7, s0, s1, s2, s3, a3,  16
    SHA_ROUND s3, s4, s5, s6, s7, s0, s1, s2, a4,  20
    SHA_ROUND s2, s3, s4, s5, s6, s7, s0, s1, a5,  24
    SHA_ROUND s1, s2, s3, s4, s5, s6, s7, s0, a6,  28
    SHA_ROUND s0, s1, s2, s3, s4, s5, s6, s7, a7,  32
    SHA_ROUND s7, s0, s1, s2, s3, s4, s5, s6, t3,  36
    SHA_ROUND s6, s7, s0, s1, s2, s3, s4, s5, t4,  40
    SHA_ROUND s5, s6, s7, s0, s1, s2, s3, s4, t5,  44
    SHA_ROUND s4, s5, s6, s7, s0, s1, s2, s3, t6,  48
    SHA_ROUND s3, s4, s5, s6, s7, s0, s1, s2, gp,  52
    SHA_ROUND s2, s3, s4, s5, s6, s7, s0, s1, tp,  56
    SHA_ROUND s1, s2, s3, s4, s5, s6, s7, s0, ra,  60

    SHA_STEP s0, s1, s2, s3, s4, s5, s6, s7, s8,  s9,  t3,  tp,   64
    SHA_STEP s7, s0, s1, s2, s3, s4, s5, s6, s9,  s10, t4,  ra,   68
    SHA_STEP s6, s7, s0, s1, s2, s3, s4, s5, s10, s11, t5,  s8,   72
    SHA_STEP s5, s6, s7, s0, s1, s2, s3, s4, s11, a3,  t6,  s9,   76
    SHA_STEP s4, s5, s6, s7, s0, s1, s2, s3, a3,  a4,  gp,  s10,  80
    SHA_STEP s3, s4, s5, s6, s7, s0, s1, s2, a4,  a5,  tp,  s11,  84
    SHA_STEP s2, s3, s4, s5, s6, s7, s0, s1, a5,  a6,  ra,  a3,   88
    SHA_STEP s1, s2, s3, s4, s5, s6, s7, s0, a6,  a7,  s8,  a4,   92
    SHA_STEP s0, s1, s2, s3, s4, s5, s6, s7, a7,  t3,  s9,  a5,   96
    SHA_STEP s7, s0, s1, s2, s3, s4, s5, s6, t3,  t4,  s10, a6,  100
    SHA_STEP s6, s7, s0, s1, s2, s3, s4, s5, t4,  t5,  s11, a7,  104
    SHA_STEP s5, s6, s7, s0, s1, s2, s3, s4, t5,  t6,  a3,  t3,  108
    SHA_STEP s4, s5, s6, s7, s0, s1, s2, s3, t6,  gp,  a4,  t4,  112
    SHA_STEP s3, s4, s5, s6, s7, s0, s1, s2, gp,  tp,  a5,  t5,  116
    SHA_STEP s2, s3, s4, s5, s6, s7, s0, s1, tp,  ra,  a6,  t6,  120
    SHA_STEP s1, s2, s3, s4, s5, s6, s7, s0, ra,  s8,  a7,  gp,  124

    SHA_STEP s0, s1, s2, s3, s4, s5, s6, s7, s8,  s9,  t3,  tp,  128
    SHA_STEP s7, s0, s1, s2, s3, s4, s5, s6, s9,  s10, t4,  ra,  132
    SHA_STEP s6, s7, s0, s1, s2, s3, s4, s5, s10, s11, t5,  s8,  136
    SHA_STEP s5, s6, s7, s0, s1, s2, s3, s4, s11, a3,  t6,  s9,  140
    SHA_STEP s4, s5, s6, s7, s0, s1, s2, s3, a3,  a4,  gp,  s10, 144
    SHA_STEP s3, s4, s5, s6, s7, s0, s1, s2, a4,  a5,  tp,  s11, 148
    SHA_STEP s2, s3, s4, s5, s6, s7, s0, s1, a5,  a6,  ra,  a3,  152
    SHA_STEP s1, s2, s3, s4, s5, s6, s7, s0, a6,  a7,  s8,  a4,  156
    SHA_STEP s0, s1, s2, s3, s4, s5, s6, s7, a7,  t3,  s9,  a5,  160
    SHA_STEP s7, s0, s1, s2, s3, s4, s5, s6, t3,  t4,  s10, a6,  164
    SHA_STEP s6, s7, s0, s1, s2, s3, s4, s5, t4,  t5,  s11, a7,  168
    SHA_STEP s5, s6, s7, s0, s1, s2, s3, s4, t5,  t6,  a3,  t3,  172
    SHA_STEP s4, s5, s6, s7, s0, s1, s2, s3, t6,  gp,  a4,  t4,  176
    SHA_STEP s3, s4, s5, s6, s7, s0, s1, s2, gp,  tp,  a5,  t5,  180
    SHA_STEP s2, s3, s4, s5, s6, s7, s0, s1, tp,  ra,  a6,  t6,  184
    SHA_STEP s1, s2, s3, s4, s5, s6, s7, s0, ra,  s8,  a7,  gp,  188

    SHA_STEP s0, s1, s2, s3, s4, s5, s6, s7, s8,  s9,  t3,  tp,  192
    SHA_STEP s7, s0, s1, s2, s3, s4, s5, s6, s9,  s10, t4,  ra,  196
    SHA_STEP s6, s7, s0, s1, s2, s3, s4, s5, s10, s11, t5,  s8,  200
    SHA_STEP s5, s6, s7, s0, s1, s2, s3, s4, s11, a3,  t6,  s9,  204
    SHA_STEP s4, s5, s6, s7, s0, s1, s2, s3, a3,  a4,  gp,  s10, 208
    SHA_STEP s3, s4, s5, s6, s7, s0, s1, s2, a4,  a5,  tp,  s11, 212
    SHA_STEP s2, s3, s4, s5, s6, s7, s0, s1, a5,  a6,  ra,  a3,  216
    SHA_STEP s1, s2, s3, s4, s5, s6, s7, s0, a6,  a7,  s8,  a4,  220
    SHA_STEP s0, s1, s2, s3, s4, s5, s6, s7, a7,  t3,  s9,  a5,  224
    SHA_STEP s7, s0, s1, s2, s3, s4, s5, s6, t3,  t4,  s10, a6,  228
    SHA_STEP s6, s7, s0, s1, s2, s3, s4, s5, t4,  t5,  s11, a7,  232
    SHA_STEP s5, s6, s7, s0, s1, s2, s3, s4, t5,  t6,  a3,  t3,  236
    SHA_STEP s4, s5, s6, s7, s0, s1, s2, s3, t6,  gp,  a4,  t4,  240
    SHA_STEP s3, s4, s5, s6, s7, s0, s1, s2, gp,  tp,  a5,  t5,  244
    SHA_STEP s2, s3, s4, s5, s6, s7, s0, s1, tp,  ra,  a6,  t6,  248
    SHA_STEP s1, s2, s3, s4, s5, s6, s7, s0, ra,  s8,  a7,  gp,  252

    ld   a0, 120(sp)
    lw   t0,  0(a0)
    lw   t1,  4(a0)
    lw   t2,  8(a0)
    lw   a3, 12(a0)
    addw s0, s0, t0
    addw s1, s1, t1
    addw s2, s2, t2
    addw s3, s3, a3
    sw   s0,  0(a0)
    sw   s1,  4(a0)
    sw   s2,  8(a0)
    sw   s3, 12(a0)

    lw   t0, 16(a0)
    lw   t1, 20(a0)
    lw   t2, 24(a0)
    lw   a3, 28(a0)
    addw s4, s4, t0
    addw s5, s5, t1
    addw s6, s6, t2
    addw s7, s7, a3
    sw   s4, 16(a0)
    sw   s5, 20(a0)
    sw   s6, 24(a0)
    sw   s7, 28(a0)

    ld   ra,   0(sp)
    ld   gp,   8(sp)
    ld   tp,  16(sp)
    ld   s0,  24(sp)
    ld   s1,  32(sp)
    ld   s2,  40(sp)
    ld   s3,  48(sp)
    ld   s4,  56(sp)
    ld   s5,  64(sp)
    ld   s6,  72(sp)
    ld   s7,  80(sp)
    ld   s8,  88(sp)
    ld   s9,  96(sp)
    ld   s10, 104(sp)
    ld   s11, 112(sp)
    addi sp, sp, 128
    ret
    "#
);

extern "C" {
    fn sha256_compress_asm(state: *mut u32, block_words: *const u32, k_ptr: *const u32);
}

/// Compresses a single 16-word big-endian SHA-256 block into `state`.
pub fn sha256_compress_words(state: &mut [u32; 8], words: &[u32; 16]) {
    // SAFETY: state is [u32; 8], words is [u32; 16], SHA256_K is [u32; 64] in .rodata.
    unsafe {
        sha256_compress_asm(state.as_mut_ptr(), words.as_ptr(), SHA256_K.as_ptr());
    }
}

/// Minimal `#![no_std]` SHA-256 helper for RV64IM signature verifiers.
pub struct Sha256 {
    state: [u32; 8],
    buf: [u8; 64],
    buf_len: usize,
    total_len: u64,
}

impl Sha256 {
    pub fn new() -> Self {
        Self {
            state: SHA256_INIT,
            buf: [0u8; 64],
            buf_len: 0,
            total_len: 0,
        }
    }

    fn compress(&mut self, block: &[u8; 64]) {
        let mut w = [0u32; 16];
        let mut i = 0;
        while i < 16 {
            let j = i * 4;
            w[i] = u32::from_be_bytes([block[j], block[j + 1], block[j + 2], block[j + 3]]);
            i += 1;
        }
        sha256_compress_words(&mut self.state, &w);
    }

    pub fn update(&mut self, data: &[u8]) {
        let mut idx = 0;
        self.total_len = self.total_len.wrapping_add(data.len() as u64);
        if self.buf_len > 0 {
            let take = core::cmp::min(64 - self.buf_len, data.len());
            let mut k = 0;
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
            let mut k = 0;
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

    pub fn finalize(mut self) -> [u8; 32] {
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
        let mut k = 0;
        while k < 8 {
            self.buf[56 + k] = len_bytes[k];
            k += 1;
        }
        let blk = self.buf;
        self.compress(&blk);

        let mut out = [0u8; 32];
        let mut i = 0;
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
