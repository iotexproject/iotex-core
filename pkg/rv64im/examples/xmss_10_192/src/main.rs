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

const N: usize = 24;
const W: u32 = 16;
const LEN1: usize = 48;
const LEN: usize = 51;
const HEIGHT: usize = 10;
const OID_XMSS_SHA2_10_192: u32 = 0x0000_000D;
const PK_SIZE: usize = 4 + 2 * N; // 52
const SIG_SIZE: usize = 4 + N + LEN * N + HEIGHT * N; // 1492

const SHA256_INIT: [u32; 8] = [
    0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
    0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
];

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

#[inline(always)]
fn sha256_compress_words(state: &mut [u32; 8], w_in: &[u32; 16]) {
    unsafe { sha256_compress_asm(state.as_mut_ptr(), w_in.as_ptr(), SHA256_K.as_ptr()) };
}

#[inline(always)]
fn words_to_node24(st: &[u32; 8]) -> [u32; 6] {
    [st[0], st[1], st[2], st[3], st[4], st[5]]
}

#[inline(always)]
fn bytes_to_node24(b: &[u8]) -> [u32; 6] {
    [
        u32::from_be_bytes([b[0], b[1], b[2], b[3]]),
        u32::from_be_bytes([b[4], b[5], b[6], b[7]]),
        u32::from_be_bytes([b[8], b[9], b[10], b[11]]),
        u32::from_be_bytes([b[12], b[13], b[14], b[15]]),
        u32::from_be_bytes([b[16], b[17], b[18], b[19]]),
        u32::from_be_bytes([b[20], b[21], b[22], b[23]]),
    ]
}

#[inline(always)]
fn xmss_f(key: &[u32; 6], m: &[u32; 6]) -> [u32; 6] {
    let mut st = SHA256_INIT;
    let w = [
        0,
        key[0], key[1], key[2], key[3], key[4], key[5],
        m[0], m[1], m[2], m[3], m[4], m[5],
        0x8000_0000,
        0,
        52 * 8,
    ];
    sha256_compress_words(&mut st, &w);
    words_to_node24(&st)
}

#[inline(always)]
fn xmss_prf(seed: &[u32; 6], addr: &[u32; 8]) -> [u32; 6] {
    let mut st = SHA256_INIT;
    let w1 = [
        3,
        seed[0], seed[1], seed[2], seed[3], seed[4], seed[5],
        addr[0], addr[1], addr[2], addr[3], addr[4], addr[5], addr[6], addr[7],
        0x8000_0000,
    ];
    sha256_compress_words(&mut st, &w1);
    let mut w2 = [0u32; 16];
    w2[15] = 60 * 8;
    sha256_compress_words(&mut st, &w2);
    words_to_node24(&st)
}

#[inline(always)]
fn xmss_h(key: &[u32; 6], left: &[u32; 6], right: &[u32; 6]) -> [u32; 6] {
    let mut st = SHA256_INIT;
    let w1 = [
        1,
        key[0], key[1], key[2], key[3], key[4], key[5],
        left[0], left[1], left[2], left[3], left[4], left[5],
        right[0], right[1], right[2],
    ];
    sha256_compress_words(&mut st, &w1);
    let mut w2 = [0u32; 16];
    w2[0] = right[3];
    w2[1] = right[4];
    w2[2] = right[5];
    w2[3] = 0x8000_0000;
    w2[15] = 76 * 8;
    sha256_compress_words(&mut st, &w2);
    words_to_node24(&st)
}

fn rand_hash(left: [u32; 6], right: [u32; 6], seed: &[u32; 6], addr: &mut [u32; 8]) -> [u32; 6] {
    addr[7] = 0;
    let key = xmss_prf(seed, addr);
    addr[7] = 1;
    let bm0 = xmss_prf(seed, addr);
    addr[7] = 2;
    let bm1 = xmss_prf(seed, addr);
    let mut l = [0u32; 6];
    let mut r = [0u32; 6];
    let mut i = 0usize;
    while i < 6 {
        l[i] = left[i] ^ bm0[i];
        r[i] = right[i] ^ bm1[i];
        i += 1;
    }
    xmss_h(&key, &l, &r)
}

fn h_msg(r: &[u8], root: &[u8], idx: u32, msg: &[u8]) -> [u8; N] {
    let mut st = SHA256_INIT;
    let mut buf = [0u8; 64];
    let mut buf_len = 0usize;
    let mut total_len = 0u64;

    let mut feed = |data: &[u8]| {
        total_len += data.len() as u64;
        let mut i = 0usize;
        while i < data.len() {
            buf[buf_len] = data[i];
            buf_len += 1;
            if buf_len == 64 {
                let mut w = [0u32; 16];
                let mut k = 0usize;
                while k < 16 {
                    w[k] = u32::from_be_bytes([buf[4 * k], buf[4 * k + 1], buf[4 * k + 2], buf[4 * k + 3]]);
                    k += 1;
                }
                sha256_compress_words(&mut st, &w);
                buf_len = 0;
            }
            i += 1;
        }
    };

    feed(&[0, 0, 0, 2]);
    feed(r);
    feed(root);
    feed(&[0u8; N - 4]);
    feed(&idx.to_be_bytes());
    feed(msg);

    buf[buf_len] = 0x80;
    buf_len += 1;
    if buf_len > 56 {
        while buf_len < 64 {
            buf[buf_len] = 0;
            buf_len += 1;
        }
        let mut w = [0u32; 16];
        let mut k = 0usize;
        while k < 16 {
            w[k] = u32::from_be_bytes([buf[4 * k], buf[4 * k + 1], buf[4 * k + 2], buf[4 * k + 3]]);
            k += 1;
        }
        sha256_compress_words(&mut st, &w);
        buf_len = 0;
    }
    while buf_len < 56 {
        buf[buf_len] = 0;
        buf_len += 1;
    }
    let len_bytes = (total_len * 8).to_be_bytes();
    let mut k = 0usize;
    while k < 8 {
        buf[56 + k] = len_bytes[k];
        k += 1;
    }
    let mut w = [0u32; 16];
    k = 0;
    while k < 16 {
        w[k] = u32::from_be_bytes([buf[4 * k], buf[4 * k + 1], buf[4 * k + 2], buf[4 * k + 3]]);
        k += 1;
    }
    sha256_compress_words(&mut st, &w);

    let mut out = [0u8; N];
    k = 0;
    while k < 6 {
        let b = st[k].to_be_bytes();
        out[4 * k] = b[0];
        out[4 * k + 1] = b[1];
        out[4 * k + 2] = b[2];
        out[4 * k + 3] = b[3];
        k += 1;
    }
    out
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

    if selector != 1 || pk_len != PK_SIZE || in_len == 0 || in_len > 4096 || aux_len != SIG_SIZE {
        return 0;
    }
    if 32 + pk_len + in_len + aux_len != frame_len {
        return 0;
    }

    let pk = &frame[32..32 + PK_SIZE];
    let msg = &frame[32 + PK_SIZE..32 + PK_SIZE + in_len];
    let sig = &frame[32 + PK_SIZE + in_len..frame_len];

    let oid = u32::from_be_bytes([pk[0], pk[1], pk[2], pk[3]]);
    if oid != OID_XMSS_SHA2_10_192 {
        return 0;
    }
    let root_bytes = &pk[4..4 + N];
    let pub_seed = bytes_to_node24(&pk[4 + N..4 + 2 * N]);

    let mut idx = u32::from_be_bytes([sig[0], sig[1], sig[2], sig[3]]);
    if idx >= (1u32 << HEIGHT) {
        return 0;
    }
    let r_bytes = &sig[4..4 + N];
    let wots_sig = &sig[4 + N..4 + N + LEN * N];
    let auth_path = &sig[4 + N + LEN * N..SIG_SIZE];

    let digest = h_msg(r_bytes, root_bytes, idx, msg);

    let mut lengths = [0u32; LEN];
    let mut checksum = 0u32;
    let mut i = 0usize;
    while i < N {
        let hi = (digest[i] >> 4) as u32;
        let lo = (digest[i] & 0x0f) as u32;
        lengths[2 * i] = hi;
        lengths[2 * i + 1] = lo;
        checksum += 30 - hi - lo;
        i += 1;
    }
    lengths[LEN1] = checksum >> 8;
    lengths[LEN1 + 1] = (checksum >> 4) & 15;
    lengths[LEN1 + 2] = checksum & 15;

    let mut ots = [[0u32; 6]; LEN];
    let mut addr = [0u32; 8];
    addr[4] = idx;
    i = 0;
    while i < LEN {
        addr[5] = i as u32;
        let mut val = bytes_to_node24(&wots_sig[i * N..(i + 1) * N]);
        let mut step = lengths[i];
        while step < W - 1 {
            addr[6] = step;
            addr[7] = 0;
            let key = xmss_prf(&pub_seed, &addr);
            addr[7] = 1;
            let mask = xmss_prf(&pub_seed, &addr);
            let mut k = 0usize;
            while k < 6 {
                val[k] ^= mask[k];
                k += 1;
            }
            val = xmss_f(&key, &val);
            step += 1;
        }
        ots[i] = val;
        i += 1;
    }

    let mut l_addr = [0u32; 8];
    l_addr[3] = 1;
    l_addr[4] = idx;
    let mut count = LEN;
    let mut l_height = 0u32;
    while count > 1 {
        l_addr[5] = l_height;
        let half = count / 2;
        let mut k = 0usize;
        while k < half {
            l_addr[6] = k as u32;
            ots[k] = rand_hash(ots[2 * k], ots[2 * k + 1], &pub_seed, &mut l_addr);
            k += 1;
        }
        if count % 2 != 0 {
            ots[half] = ots[count - 1];
        }
        count = (count + 1) / 2;
        l_height += 1;
    }
    let mut value = ots[0];

    let mut m_addr = [0u32; 8];
    m_addr[3] = 2;
    let mut level = 0usize;
    while level < HEIGHT {
        let sibling = bytes_to_node24(&auth_path[level * N..(level + 1) * N]);
        m_addr[5] = level as u32;
        m_addr[6] = idx >> 1;
        if (idx & 1) == 0 {
            value = rand_hash(value, sibling, &pub_seed, &mut m_addr);
        } else {
            value = rand_hash(sibling, value, &pub_seed, &mut m_addr);
        }
        idx >>= 1;
        level += 1;
    }

    let root = bytes_to_node24(root_bytes);
    let mut diff = 0u32;
    i = 0;
    while i < 6 {
        diff |= value[i] ^ root[i];
        i += 1;
    }
    if diff == 0 {
        1
    } else {
        0
    }
}
