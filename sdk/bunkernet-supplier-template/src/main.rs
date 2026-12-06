#![no_std]
#![no_main]

mod sdk;

/// Custom algorithm ABC: a minimal hash-commitment signature verifier.
///
/// Key and signature layout:
/// - `pubkey` (32 bytes): `SHA256("ABC-PK-v1" || secret)`
/// - `sig` (64 bytes): `r[32] || tag[32]`, where
///   `tag = SHA256("ABC-SIG-v1" || pubkey || digest || r)`
///
/// Note: Because `r` is not bound to `secret` through `pubkey`, ABC is an
/// intentionally educational scheme for testing the full BunkerNet lifecycle
/// (self-test pass -> vault creation -> whitehat forgery & bounty claim).
pub fn verify_signature(digest: &[u8; 32], pubkey: &[u8], sig: &[u8]) -> bool {
    if pubkey.len() != 32 || sig.len() != 64 {
        return false;
    }

    let commitment = &sig[0..32];
    let tag = &sig[32..64];

    let mut hasher = sdk::Sha256::new();
    hasher.update(b"ABC-SIG-v1");
    hasher.update(pubkey);
    hasher.update(digest);
    hasher.update(commitment);
    let expected = hasher.finalize();

    sdk::constant_time_eq(tag, &expected)
}
