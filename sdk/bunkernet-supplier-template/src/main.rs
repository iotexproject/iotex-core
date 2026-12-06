#![no_std]
#![no_main]

mod sdk;

/// Custom algorithm ABC: WOTS-w16-SHA256 (Winternitz One-Time Signature, w = 16).
///
/// Key and signature layout:
/// - `pubkey` (32 bytes): `SHA256("ABC-WOTS-PK-v1" || tip_0 || ... || tip_66)`
///   where `tip_i = chain(sk_i, i, 0, 15)` over 64 message nibbles + 3 checksum nibbles.
/// - `sig` (2144 bytes = 67 * 32 bytes): `sig_0 || ... || sig_66`
///   where `sig_i = chain(sk_i, i, 0, digit_i)`.
///
/// Each chain step computes `SHA256("ABC-WOTS-CH-v1" || chain_idx || step || cur)`
/// using stack-only state (writable `.data`/`.bss` globals are rejected by `linker.ld`).
///
/// Security note: WOTS-w16 is a one-time signature (OTS) scheme; never sign two
/// different digests with the same OTS key pair.
pub fn verify_signature(digest: &[u8; 32], pubkey: &[u8], sig: &[u8]) -> bool {
    if pubkey.len() != 32 || sig.len() != 67 * 32 {
        return false;
    }

    let mut digits = [0u8; 67];
    let mut csum: u32 = 0;
    let mut i = 0usize;
    while i < 32 {
        let hi = (digest[i] >> 4) & 0x0f;
        let lo = digest[i] & 0x0f;
        digits[2 * i] = hi;
        digits[2 * i + 1] = lo;
        csum += (15 - hi as u32) + (15 - lo as u32);
        i += 1;
    }
    digits[64] = ((csum >> 8) & 0x0f) as u8;
    digits[65] = ((csum >> 4) & 0x0f) as u8;
    digits[66] = (csum & 0x0f) as u8;

    let mut pk_hasher = sdk::Sha256::new();
    pk_hasher.update(b"ABC-WOTS-PK-v1");

    // Pre-encoded 48-byte single-block template: "ABC-WOTS-CH-v1" (14B) + chain(1B) + step(1B) + cur(32B).
    let mut words: [u32; 16] = [
        u32::from_be_bytes(*b"ABC-"),
        u32::from_be_bytes(*b"WOTS"),
        u32::from_be_bytes(*b"-CH-"),
        0,
        0,
        0,
        0,
        0,
        0,
        0,
        0,
        0,
        0x8000_0000,
        0,
        0,
        48 * 8,
    ];

    let mut chain = 0usize;
    while chain < 67 {
        let base = chain * 32;
        let mut w = 0usize;
        while w < 8 {
            let off = base + w * 4;
            words[4 + w] = u32::from_be_bytes([sig[off], sig[off + 1], sig[off + 2], sig[off + 3]]);
            w += 1;
        }

        let mut step = digits[chain];
        while step < 15 {
            words[3] = u32::from_be_bytes([b'v', b'1', chain as u8, step]);
            let mut st = sdk::SHA256_INIT;
            sdk::sha256_compress_words(&mut st, &words);
            let mut k = 0usize;
            while k < 8 {
                words[4 + k] = st[k];
                k += 1;
            }
            step += 1;
        }

        let mut tip = [0u8; 32];
        let mut k = 0usize;
        while k < 8 {
            let b = words[4 + k].to_be_bytes();
            tip[k * 4] = b[0];
            tip[k * 4 + 1] = b[1];
            tip[k * 4 + 2] = b[2];
            tip[k * 4 + 3] = b[3];
            k += 1;
        }
        pk_hasher.update(&tip);
        chain += 1;
    }

    let computed_pk = pk_hasher.finalize();
    sdk::constant_time_eq(pubkey, &computed_pk)
}
