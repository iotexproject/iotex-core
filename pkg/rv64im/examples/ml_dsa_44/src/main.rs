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

const N: usize = 256;
const Q: u32 = 8380417;
const Q_INV: u64 = 4236238847;
const R_OVER_256: u64 = 41978;
const D: u32 = 13;

const K: usize = 4;
const L: usize = 4;
const ETA: u32 = 2;
const TAU: usize = 39;
const BETA: u32 = (TAU as u32) * ETA;
const GAMMA1: u32 = 1 << 17;
const GAMMA2: u32 = 95232;
const ALPHA: u32 = 2 * GAMMA2;
const OMEGA: usize = 80;

const TR_SIZE: usize = 64;
const C_TILDE_SIZE: usize = 32;
const POLY_T1_SIZE: usize = 320;
const POLY_Z_SIZE: usize = 576;
const POLY_W1_SIZE: usize = 192;
const PK_SIZE: usize = 32 + K * POLY_T1_SIZE; // 1312
const SIG_SIZE: usize = C_TILDE_SIZE + L * POLY_Z_SIZE + OMEGA + K; // 2420

const KECCAK_RC: [u64; 24] = [
    0x0000000000000001, 0x0000000000008082, 0x800000000000808a, 0x8000000080008000,
    0x000000000000808b, 0x0000000080000001, 0x8000000080008081, 0x8000000000008009,
    0x000000000000008a, 0x0000000000000088, 0x0000000080008009, 0x000000008000000a,
    0x000000008000808b, 0x800000000000008b, 0x8000000000008089, 0x8000000000008003,
    0x8000000000008002, 0x8000000000000080, 0x000000000000800a, 0x800000008000000a,
    0x8000000080008081, 0x8000000000008080, 0x0000000080000001, 0x8000000080008008,
];

const KECCAK_RHO: [u32; 25] = [
     0,  1, 62, 28, 27,
    36, 44,  6, 55, 20,
     3, 10, 43, 25, 39,
    41, 45, 15, 21,  8,
    18,  2, 61, 56, 14,
];

const KECCAK_PI: [usize; 25] = [
     0, 10, 20,  5, 15,
    16,  1, 11, 21,  6,
     7, 17,  2, 12, 22,
    23,  8, 18,  3, 13,
    14, 24,  9, 19,  4,
];

fn keccak_f1600(s: &mut [u64; 25]) {
    let mut round = 0usize;
    while round < 24 {
        let mut c = [0u64; 5];
        let mut x = 0usize;
        while x < 5 {
            c[x] = s[x] ^ s[x + 5] ^ s[x + 10] ^ s[x + 15] ^ s[x + 20];
            x += 1;
        }
        x = 0;
        while x < 5 {
            let d = c[(x + 4) % 5] ^ c[(x + 1) % 5].rotate_left(1);
            s[x] ^= d;
            s[x + 5] ^= d;
            s[x + 10] ^= d;
            s[x + 15] ^= d;
            s[x + 20] ^= d;
            x += 1;
        }

        let mut b = [0u64; 25];
        let mut i = 0usize;
        while i < 25 {
            b[KECCAK_PI[i]] = s[i].rotate_left(KECCAK_RHO[i]);
            i += 1;
        }

        let mut y = 0usize;
        while y < 25 {
            let b0 = b[y];
            let b1 = b[y + 1];
            let b2 = b[y + 2];
            let b3 = b[y + 3];
            let b4 = b[y + 4];
            s[y] = b0 ^ ((!b1) & b2);
            s[y + 1] = b1 ^ ((!b2) & b3);
            s[y + 2] = b2 ^ ((!b3) & b4);
            s[y + 3] = b3 ^ ((!b4) & b0);
            s[y + 4] = b4 ^ ((!b0) & b1);
            y += 5;
        }

        s[0] ^= KECCAK_RC[round];
        round += 1;
    }
}

struct KeccakSponge {
    state: [u64; 25],
    rate: usize,
    pos: usize,
}

impl KeccakSponge {
    fn new(rate: usize) -> Self {
        Self {
            state: [0u64; 25],
            rate,
            pos: 0,
        }
    }

    #[inline(always)]
    fn xor_byte(&mut self, idx: usize, val: u8) {
        self.state[idx >> 3] ^= (val as u64) << ((idx & 7) * 8);
    }

    #[inline(always)]
    fn get_byte(&self, idx: usize) -> u8 {
        ((self.state[idx >> 3] >> ((idx & 7) * 8)) & 0xff) as u8
    }

    fn absorb(&mut self, data: &[u8]) {
        let mut i = 0usize;
        if self.pos == 0 {
            while i + self.rate <= data.len() {
                let words = self.rate / 8;
                let mut w = 0usize;
                while w < words {
                    let b = &data[i + w * 8..i + w * 8 + 8];
                    self.state[w] ^= u64::from_le_bytes([
                        b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7],
                    ]);
                    w += 1;
                }
                keccak_f1600(&mut self.state);
                i += self.rate;
            }
        }
        while i < data.len() {
            self.xor_byte(self.pos, data[i]);
            self.pos += 1;
            if self.pos == self.rate {
                keccak_f1600(&mut self.state);
                self.pos = 0;
            }
            i += 1;
        }
    }

    fn finalize(&mut self, ds: u8) {
        self.xor_byte(self.pos, ds);
        self.xor_byte(self.rate - 1, 0x80);
        keccak_f1600(&mut self.state);
        self.pos = 0;
    }

    fn squeeze_block(&mut self, out: &mut [u8]) {
        let words = self.rate / 8;
        let mut w = 0usize;
        while w < words {
            let bytes = self.state[w].to_le_bytes();
            let base = w * 8;
            out[base] = bytes[0];
            out[base + 1] = bytes[1];
            out[base + 2] = bytes[2];
            out[base + 3] = bytes[3];
            out[base + 4] = bytes[4];
            out[base + 5] = bytes[5];
            out[base + 6] = bytes[6];
            out[base + 7] = bytes[7];
            w += 1;
        }
        keccak_f1600(&mut self.state);
    }

    fn squeeze(&mut self, out: &mut [u8]) {
        let mut i = 0usize;
        while i < out.len() {
            if self.pos == self.rate {
                keccak_f1600(&mut self.state);
                self.pos = 0;
            }
            out[i] = self.get_byte(self.pos);
            self.pos += 1;
            i += 1;
        }
    }
}

const ZETAS: [u32; N] = [
    4193792, 25847, 5771523, 7861508, 237124, 7602457, 7504169, 466468,
    1826347, 2353451, 8021166, 6288512, 3119733, 5495562, 3111497, 2680103,
    2725464, 1024112, 7300517, 3585928, 7830929, 7260833, 2619752, 6271868,
    6262231, 4520680, 6980856, 5102745, 1757237, 8360995, 4010497, 280005,
    2706023, 95776, 3077325, 3530437, 6718724, 4788269, 5842901, 3915439,
    4519302, 5336701, 3574422, 5512770, 3539968, 8079950, 2348700, 7841118,
    6681150, 6736599, 3505694, 4558682, 3507263, 6239768, 6779997, 3699596,
    811944, 531354, 954230, 3881043, 3900724, 5823537, 2071892, 5582638,
    4450022, 6851714, 4702672, 5339162, 6927966, 3475950, 2176455, 6795196,
    7122806, 1939314, 4296819, 7380215, 5190273, 5223087, 4747489, 126922,
    3412210, 7396998, 2147896, 2715295, 5412772, 4686924, 7969390, 5903370,
    7709315, 7151892, 8357436, 7072248, 7998430, 1349076, 1852771, 6949987,
    5037034, 264944, 508951, 3097992, 44288, 7280319, 904516, 3958618,
    4656075, 8371839, 1653064, 5130689, 2389356, 8169440, 759969, 7063561,
    189548, 4827145, 3159746, 6529015, 5971092, 8202977, 1315589, 1341330,
    1285669, 6795489, 7567685, 6940675, 5361315, 4499357, 4751448, 3839961,
    2091667, 3407706, 2316500, 3817976, 5037939, 2244091, 5933984, 4817955,
    266997, 2434439, 7144689, 3513181, 4860065, 4621053, 7183191, 5187039,
    900702, 1859098, 909542, 819034, 495491, 6767243, 8337157, 7857917,
    7725090, 5257975, 2031748, 3207046, 4823422, 7855319, 7611795, 4784579,
    342297, 286988, 5942594, 4108315, 3437287, 5038140, 1735879, 203044,
    2842341, 2691481, 5790267, 1265009, 4055324, 1247620, 2486353, 1595974,
    4613401, 1250494, 2635921, 4832145, 5386378, 1869119, 1903435, 7329447,
    7047359, 1237275, 5062207, 6950192, 7929317, 1312455, 3306115, 6417775,
    7100756, 1917081, 5834105, 7005614, 1500165, 777191, 2235880, 3406031,
    7838005, 5548557, 6709241, 6533464, 5796124, 4656147, 594136, 4603424,
    6366809, 2432395, 2454455, 8215696, 1957272, 3369112, 185531, 7173032,
    5196991, 162844, 1616392, 3014001, 810149, 1652634, 4686184, 6581310,
    5341501, 3523897, 3866901, 269760, 2213111, 7404533, 1717735, 472078,
    7953734, 1723600, 6577327, 1910376, 6712985, 7276084, 8119771, 4546524,
    5441381, 6144432, 7959518, 6094090, 183443, 7403526, 1612842, 4834730,
    7826001, 3919660, 8332111, 7018208, 3937738, 1400424, 7534263, 1976782,
];

const INV_ZETAS: [u32; N] = [
    6403635, 846154, 6979993, 4442679, 1362209, 48306, 4460757, 554416,
    3545687, 6767575, 976891, 8196974, 2286327, 420899, 2235985, 2939036,
    3833893, 260646, 1104333, 1667432, 6470041, 1803090, 6656817, 426683,
    7908339, 6662682, 975884, 6167306, 8110657, 4513516, 4856520, 3038916,
    1799107, 3694233, 6727783, 7570268, 5366416, 6764025, 8217573, 3183426,
    1207385, 8194886, 5011305, 6423145, 164721, 5925962, 5948022, 2013608,
    3776993, 7786281, 3724270, 2584293, 1846953, 1671176, 2831860, 542412,
    4974386, 6144537, 7603226, 6880252, 1374803, 2546312, 6463336, 1279661,
    1962642, 5074302, 7067962, 451100, 1430225, 3318210, 7143142, 1333058,
    1050970, 6476982, 6511298, 2994039, 3548272, 5744496, 7129923, 3767016,
    6784443, 5894064, 7132797, 4325093, 7115408, 2590150, 5688936, 5538076,
    8177373, 6644538, 3342277, 4943130, 4272102, 2437823, 8093429, 8038120,
    3595838, 768622, 525098, 3556995, 5173371, 6348669, 3122442, 655327,
    522500, 43260, 1613174, 7884926, 7561383, 7470875, 6521319, 7479715,
    3193378, 1197226, 3759364, 3520352, 4867236, 1235728, 5945978, 8113420,
    3562462, 2446433, 6136326, 3342478, 4562441, 6063917, 4972711, 6288750,
    4540456, 3628969, 3881060, 3019102, 1439742, 812732, 1584928, 7094748,
    7039087, 7064828, 177440, 2409325, 1851402, 5220671, 3553272, 8190869,
    1316856, 7620448, 210977, 5991061, 3249728, 6727353, 8578, 3724342,
    4421799, 7475901, 1100098, 8336129, 5282425, 7871466, 8115473, 3343383,
    1430430, 6527646, 7031341, 381987, 1308169, 22981, 1228525, 671102,
    2477047, 411027, 3693493, 2967645, 5665122, 6232521, 983419, 4968207,
    8253495, 3632928, 3157330, 3190144, 1000202, 4083598, 6441103, 1257611,
    1585221, 6203962, 4904467, 1452451, 3041255, 3677745, 1528703, 3930395,
    2797779, 6308525, 2556880, 4479693, 4499374, 7426187, 7849063, 7568473,
    4680821, 1600420, 2140649, 4873154, 3821735, 4874723, 1643818, 1699267,
    539299, 6031717, 300467, 4840449, 2867647, 4805995, 3043716, 3861115,
    4464978, 2537516, 3592148, 1661693, 4849980, 5303092, 8284641, 5674394,
    8100412, 4369920, 19422, 6623180, 3277672, 1399561, 3859737, 2118186,
    2108549, 5760665, 1119584, 549488, 4794489, 1079900, 7356305, 5654953,
    5700314, 5268920, 2884855, 5260684, 2091905, 359251, 6026966, 6554070,
    7913949, 876248, 777960, 8143293, 518909, 2608894, 8354570, 4186625,
];

#[inline(always)]
fn mont_reduce_le2q(x: u64) -> u32 {
    let m = (x.wrapping_mul(Q_INV)) & 0xffff_ffff;
    ((x.wrapping_add(m.wrapping_mul(Q as u64))) >> 32) as u32
}

#[inline(always)]
fn reduce_le2q(x: u32) -> u32 {
    let x1 = x >> 23;
    let x2 = x & 0x7fffff;
    x2.wrapping_add(x1 << 13).wrapping_sub(x1)
}

#[inline(always)]
fn le2q_mod_q(mut x: u32) -> u32 {
    x = x.wrapping_sub(Q);
    let mask = ((x as i32) >> 31) as u32;
    x.wrapping_add(mask & Q)
}

fn ntt(p: &mut [u32; N]) {
    let mut k = 0usize;
    let mut l = N / 2;
    while l > 0 {
        let mut offset = 0usize;
        while offset < N - l {
            k += 1;
            let zeta = ZETAS[k] as u64;
            let mut j = offset;
            while j < offset + l {
                let t = mont_reduce_le2q(zeta * (p[j + l] as u64));
                p[j + l] = p[j] + (2 * Q - t);
                p[j] += t;
                j += 1;
            }
            offset += 2 * l;
        }
        l >>= 1;
    }
}

fn inv_ntt(p: &mut [u32; N]) {
    let mut k = 0usize;
    let mut l = 1usize;
    while l < N {
        let mut offset = 0usize;
        while offset < N - l {
            let zeta = INV_ZETAS[k] as u64;
            k += 1;
            let mut j = offset;
            while j < offset + l {
                let t = p[j];
                p[j] = t + p[j + l];
                let diff = (t as u64) + (256 * (Q as u64)) - (p[j + l] as u64);
                p[j + l] = mont_reduce_le2q(zeta * diff);
                j += 1;
            }
            offset += 2 * l;
        }
        l <<= 1;
    }
    let mut j = 0usize;
    while j < N {
        p[j] = mont_reduce_le2q(R_OVER_256 * (p[j] as u64));
        j += 1;
    }
}

fn unpack_t1(p: &mut [u32; N], buf: &[u8]) {
    let mut i = 0usize;
    let mut j = 0usize;
    while i < POLY_T1_SIZE {
        p[j] = ((buf[i] as u32) | ((buf[i + 1] as u32) << 8)) & 0x3ff;
        p[j + 1] = (((buf[i + 1] >> 2) as u32) | ((buf[i + 2] as u32) << 6)) & 0x3ff;
        p[j + 2] = (((buf[i + 2] >> 4) as u32) | ((buf[i + 3] as u32) << 4)) & 0x3ff;
        p[j + 3] = (((buf[i + 3] >> 6) as u32) | ((buf[i + 4] as u32) << 2)) & 0x3ff;
        i += 5;
        j += 4;
    }
}

fn unpack_z_and_check(p: &mut [u32; N], buf: &[u8]) -> bool {
    let bound = GAMMA1 - BETA;
    let mut i = 0usize;
    let mut j = 0usize;
    while i < POLY_Z_SIZE {
        let p0 = (buf[i] as u32) | ((buf[i + 1] as u32) << 8) | (((buf[i + 2] & 0x03) as u32) << 16);
        let p1 = ((buf[i + 2] >> 2) as u32) | ((buf[i + 3] as u32) << 6) | (((buf[i + 4] & 0x0f) as u32) << 14);
        let p2 = ((buf[i + 4] >> 4) as u32) | ((buf[i + 5] as u32) << 4) | (((buf[i + 6] & 0x3f) as u32) << 12);
        let p3 = ((buf[i + 6] >> 6) as u32) | ((buf[i + 7] as u32) << 2) | ((buf[i + 8] as u32) << 10);

        let vals = [p0, p1, p2, p3];
        let mut k = 0usize;
        while k < 4 {
            let signed = (GAMMA1 as i32) - (vals[k] as i32);
            let abs_v = if signed < 0 { -signed } else { signed } as u32;
            if abs_v >= bound {
                return false;
            }
            p[j + k] = if signed < 0 {
                (signed + (Q as i32)) as u32
            } else {
                signed as u32
            };
            k += 1;
        }
        i += 9;
        j += 4;
    }
    true
}

fn unpack_hint(hint: &mut [[u8; N]; K], buf: &[u8]) -> bool {
    let mut prev_sop = 0usize;
    let mut i = 0usize;
    while i < K {
        let sop = buf[OMEGA + i] as usize;
        if sop < prev_sop || sop > OMEGA {
            return false;
        }
        let mut j = prev_sop;
        while j < sop {
            if j > prev_sop && buf[j] <= buf[j - 1] {
                return false;
            }
            hint[i][buf[j] as usize] = 1;
            j += 1;
        }
        prev_sop = sop;
        i += 1;
    }
    let mut j = prev_sop;
    while j < OMEGA {
        if buf[j] != 0 {
            return false;
        }
        j += 1;
    }
    true
}

fn sample_in_ball(c: &mut [u32; N], seed: &[u8]) {
    let mut h = KeccakSponge::new(136);
    h.absorb(seed);
    h.finalize(0x1f);
    let mut buf = [0u8; 136];
    h.squeeze_block(&mut buf);

    let mut signs = u64::from_le_bytes([
        buf[0], buf[1], buf[2], buf[3], buf[4], buf[5], buf[6], buf[7],
    ]);
    let mut off = 8usize;
    let mut i = N - TAU;
    while i < N {
        let mut b: usize;
        loop {
            if off >= 136 {
                h.squeeze_block(&mut buf);
                off = 0;
            }
            b = buf[off] as usize;
            off += 1;
            if b <= i {
                break;
            }
        }
        c[i] = c[b];
        let neg_mask = 0u32.wrapping_sub((signs & 1) as u32);
        c[b] = 1 ^ (neg_mask & (1 | (Q - 1)));
        signs >>= 1;
        i += 1;
    }
}

fn expand_a_mul_acc(acc: &mut [u32; N], rho: &[u8], i_idx: u8, j_idx: u8, z_hat: &[u32; N]) {
    let mut h = KeccakSponge::new(168);
    h.absorb(rho);
    h.absorb(&[j_idx, i_idx]);
    h.finalize(0x1f);

    let mut buf = [0u8; 168];
    let mut idx = 0usize;
    while idx < N {
        h.squeeze_block(&mut buf);
        let mut off = 0usize;
        while off < 168 && idx < N {
            let t = ((buf[off] as u32)
                | ((buf[off + 1] as u32) << 8)
                | ((buf[off + 2] as u32) << 16))
                & 0x7fffff;
            if t < Q {
                acc[idx] += mont_reduce_le2q((t as u64) * (z_hat[idx] as u64));
                idx += 1;
            }
            off += 3;
        }
    }
}

#[inline(always)]
fn decompose(a: u32) -> (u32, u32) {
    let mut a1 = (a + 127) >> 7;
    a1 = ((a1 * 11275) + (1 << 23)) >> 24;
    a1 ^= (((43i32.wrapping_sub(a1 as i32)) >> 31) as u32) & a1;
    let mut a0_plus_q = a.wrapping_sub(a1 * ALPHA);
    a0_plus_q = a0_plus_q.wrapping_add(
        ((((a0_plus_q.wrapping_sub((Q - 1) / 2)) as i32) >> 31) as u32) & Q,
    );
    (a0_plus_q, a1)
}

fn use_hint_and_pack_w1(r: &[u32; N], hint: &[u8; N], out: &mut [u8]) {
    let mut w1 = [0u32; N];
    let mut i = 0usize;
    while i < N {
        let (r0_plus_q, mut r1) = decompose(r[i]);
        if hint[i] != 0 {
            if r0_plus_q > Q {
                r1 = if r1 == 43 { 0 } else { r1 + 1 };
            } else {
                r1 = if r1 == 0 { 43 } else { r1 - 1 };
            }
        }
        w1[i] = r1;
        i += 1;
    }

    let mut out_i = 0usize;
    let mut j = 0usize;
    while out_i < POLY_W1_SIZE {
        out[out_i] = (w1[j] as u8) | ((w1[j + 1] as u8) << 6);
        out[out_i + 1] = ((w1[j + 1] >> 2) as u8) | ((w1[j + 2] as u8) << 4);
        out[out_i + 2] = ((w1[j + 2] >> 4) as u8) | ((w1[j + 3] as u8) << 2);
        out_i += 3;
        j += 4;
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

    if selector != 1 || pk_len != PK_SIZE || in_len == 0 || in_len > 4096 || aux_len != SIG_SIZE {
        return 0;
    }
    if 32 + pk_len + in_len + aux_len != frame_len {
        return 0;
    }

    let pk = &frame[32..32 + PK_SIZE];
    let msg = &frame[32 + PK_SIZE..32 + PK_SIZE + in_len];
    let sig = &frame[32 + PK_SIZE + in_len..frame_len];

    let rho = &pk[0..32];
    let t1_bytes = &pk[32..PK_SIZE];
    let c_tilde = &sig[0..C_TILDE_SIZE];
    let z_bytes = &sig[C_TILDE_SIZE..C_TILDE_SIZE + L * POLY_Z_SIZE];
    let hint_bytes = &sig[C_TILDE_SIZE + L * POLY_Z_SIZE..SIG_SIZE];

    let mut z_hat = [[0u32; N]; L];
    let mut j = 0usize;
    while j < L {
        if !unpack_z_and_check(&mut z_hat[j], &z_bytes[j * POLY_Z_SIZE..(j + 1) * POLY_Z_SIZE]) {
            return 0;
        }
        ntt(&mut z_hat[j]);
        j += 1;
    }

    let mut hint = [[0u8; N]; K];
    if !unpack_hint(&mut hint, hint_bytes) {
        return 0;
    }

    // tr = SHAKE256(pk, 64)
    let mut tr = [0u8; TR_SIZE];
    let mut h_tr = KeccakSponge::new(136);
    h_tr.absorb(pk);
    h_tr.finalize(0x1f);
    h_tr.squeeze(&mut tr);

    // mu = SHAKE256(tr || 0x00 || 0x00 || msg, 64)
    let mut mu = [0u8; 64];
    let mut h_mu = KeccakSponge::new(136);
    h_mu.absorb(&tr);
    h_mu.absorb(&[0u8, 0u8]);
    h_mu.absorb(msg);
    h_mu.finalize(0x1f);
    h_mu.squeeze(&mut mu);

    // c_hat = NTT(SampleInBall(c_tilde))
    let mut c_hat = [0u32; N];
    sample_in_ball(&mut c_hat, c_tilde);
    ntt(&mut c_hat);

    let mut w1_packed = [0u8; K * POLY_W1_SIZE];
    let mut i = 0usize;
    while i < K {
        let mut az = [0u32; N];
        j = 0;
        while j < L {
            expand_a_mul_acc(&mut az, rho, i as u8, j as u8, &z_hat[j]);
            j += 1;
        }

        let mut t1 = [0u32; N];
        unpack_t1(&mut t1, &t1_bytes[i * POLY_T1_SIZE..(i + 1) * POLY_T1_SIZE]);
        let mut idx = 0usize;
        while idx < N {
            t1[idx] <<= D;
            idx += 1;
        }
        ntt(&mut t1);

        idx = 0;
        while idx < N {
            let ct1 = mont_reduce_le2q((t1[idx] as u64) * (c_hat[idx] as u64));
            az[idx] = reduce_le2q(az[idx] + (2 * Q - ct1));
            idx += 1;
        }
        inv_ntt(&mut az);
        idx = 0;
        while idx < N {
            az[idx] = le2q_mod_q(az[idx]);
            idx += 1;
        }

        use_hint_and_pack_w1(&az, &hint[i], &mut w1_packed[i * POLY_W1_SIZE..(i + 1) * POLY_W1_SIZE]);
        i += 1;
    }

    let mut cp = [0u8; C_TILDE_SIZE];
    let mut h_cp = KeccakSponge::new(136);
    h_cp.absorb(&mu);
    h_cp.absorb(&w1_packed);
    h_cp.finalize(0x1f);
    h_cp.squeeze(&mut cp);

    let mut diff = 0u8;
    let mut k = 0usize;
    while k < C_TILDE_SIZE {
        diff |= cp[k] ^ c_tilde[k];
        k += 1;
    }
    if diff == 0 {
        1
    } else {
        0
    }
}
