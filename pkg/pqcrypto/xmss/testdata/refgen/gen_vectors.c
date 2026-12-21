/*
 * gen_vectors drives the XMSS reference implementation (XMSS/xmss-reference,
 * the C code by the RFC 8391 authors) to produce known-answer vectors for
 * pkg/pqcrypto/xmss. See ../README.md and gen.sh; this file is compiled
 * against the reference sources only and is not part of the Go build.
 *
 * Usage: gen_vectors <set> <idx>...
 *
 *   set "sha2_16_192": XMSS-SHA2_16_192, OID 0x0000000E (xmss_parse_oid)
 *   set "sha2_4_192":  the same SP 800-208 SHA-256/192 functions with h = 4,
 *                      built by hand (no registered OID; the vectors carry
 *                      OID 0 and the Go tests use a matching test-only set)
 *
 * The key pair is derived with xmssmt_core_seed_keypair from the fixed seed
 * seed[i] = i (i = 0..71): SK_SEED || SK_PRF || PUB_SEED. Each listed leaf is
 * signed by setting the secret key's index to it and calling xmss_core_sign;
 * every signature is checked with xmss_core_sign_open. For each signature a
 * fixed set of single-change mutations is verified as well, and the
 * reference's result is recorded so the Go tests can compare outcomes.
 *
 * Output: one JSON object per line on stdout:
 *   {"set":..,"oid":..,"height":..,"seed":hex,"pk":hex}                (once)
 *   {"idx":..,"msg":hex,"sig":hex,"ok":0,"neg":[{...},...]}            (per idx)
 */
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "../params.h"
#include "../utils.h"
#include "../xmss_core.h"

static void print_hex(const unsigned char *b, unsigned long long len)
{
    unsigned long long i;
    for (i = 0; i < len; i++) {
        printf("%02x", b[i]);
    }
}

/* Message for leaf idx: its length cycles through the sizes below (0, 1, a
 * 32-byte digest, the 76-byte IIP-66 VOTE_MSG and two longer ones) and its
 * bytes are a fixed function of idx and position. */
static unsigned long long msg_for(unsigned char *m, unsigned long long idx)
{
    static const unsigned long long lens[] = {0, 1, 32, 76, 135, 1000};
    unsigned long long mlen = lens[idx % (sizeof(lens) / sizeof(lens[0]))];
    unsigned long long j;
    for (j = 0; j < mlen; j++) {
        m[j] = (unsigned char)((j * 31 + idx * 7 + 3) & 0xff);
    }
    return mlen;
}

/* Verifies sig (sig_bytes) over m (mlen) under pk with the reference. */
static int ref_verify(const xmss_params *params, const unsigned char *pk,
                      const unsigned char *sig, const unsigned char *m,
                      unsigned long long mlen)
{
    unsigned long long smlen = params->sig_bytes + mlen;
    unsigned char *sm = malloc(smlen);
    unsigned char *mout = malloc(smlen);
    unsigned long long moutlen = 0;
    int ret;

    memcpy(sm, sig, params->sig_bytes);
    memcpy(sm + params->sig_bytes, m, mlen);
    ret = xmss_core_sign_open(params, mout, &moutlen, sm, smlen, pk);
    free(sm);
    free(mout);
    return ret;
}

int main(int argc, char **argv)
{
    xmss_params params;
    uint32_t oid = 0;
    unsigned char seed[72];
    unsigned char *pk, *sk, *sk_work, *sig, *m, *m2, *pk2;
    unsigned long long i, mlen, smlen;
    int a, ret;

    if (argc < 2) {
        fprintf(stderr, "usage: %s <set> <idx>...\n", argv[0]);
        return 2;
    }
    if (!strcmp(argv[1], "sha2_16_192")) {
        oid = 0x0000000e;
        if (xmss_parse_oid(&params, oid)) {
            return 1;
        }
    }
    else if (!strcmp(argv[1], "sha2_4_192")) {
        memset(&params, 0, sizeof(params));
        params.func = XMSS_SHA2;
        params.n = 24;
        params.padding_len = 4;
        params.full_height = 4;
        params.d = 1;
        params.wots_w = 16;
        if (xmss_xmssmt_initialize_params(&params)) {
            return 1;
        }
    }
    else {
        fprintf(stderr, "unknown set %s\n", argv[1]);
        return 2;
    }

    for (i = 0; i < sizeof(seed); i++) {
        seed[i] = (unsigned char)i;
    }
    pk = malloc(params.pk_bytes);
    pk2 = malloc(params.pk_bytes);
    sk = malloc(params.sk_bytes);
    sk_work = malloc(params.sk_bytes);
    m = malloc(2000);
    m2 = malloc(2001);
    if (xmssmt_core_seed_keypair(&params, pk, sk, seed)) {
        return 1;
    }

    printf("{\"set\":\"%s\",\"oid\":%u,\"height\":%u,\"seed\":\"", argv[1],
           oid, params.full_height);
    print_hex(seed, sizeof(seed));
    printf("\",\"pk\":\"%08x", oid);
    print_hex(pk, params.pk_bytes);
    printf("\"}\n");
    fflush(stdout);

    for (a = 2; a < argc; a++) {
        unsigned long long idx = strtoull(argv[a], NULL, 10);
        static const struct { unsigned long long off; unsigned char x; } flips[] = {
            {0, 0x80},              /* index, top byte */
            {1, 0x01},              /* index bit 16: idx + 2^16, outside h = 16 */
            {3, 0x01},              /* index, lowest bit */
            {4, 0x01},              /* r */
            {28, 0x80},             /* first WOTS+ chain value */
            {28 + 1224 - 1, 0x01},  /* last WOTS+ chain value */
            {28 + 1224, 0x01},      /* first authentication path node */
            {0, 0},                 /* last byte (set below) */
        };
        unsigned int f, nflips = sizeof(flips) / sizeof(flips[0]);

        memcpy(sk_work, sk, params.sk_bytes);
        ull_to_bytes(sk_work, params.index_bytes, idx);
        mlen = msg_for(m, idx);
        sig = malloc(params.sig_bytes + mlen);
        ret = xmss_core_sign(&params, sk_work, sig, &smlen, m, mlen);
        if (ret != 0 || smlen != params.sig_bytes + mlen) {
            fprintf(stderr, "sign failed at %llu: %d\n", idx, ret);
            return 1;
        }
        ret = ref_verify(&params, pk, sig, m, mlen);
        if (ret != 0) {
            fprintf(stderr, "reference rejects its own signature at %llu\n", idx);
            return 1;
        }

        printf("{\"idx\":%llu,\"msg\":\"", idx);
        print_hex(m, mlen);
        printf("\",\"sig\":\"");
        print_hex(sig, params.sig_bytes);
        printf("\",\"ok\":%d,\"neg\":[", ret);

        /* Single bit flips in the signature. */
        for (f = 0; f < nflips; f++) {
            unsigned long long off = flips[f].off;
            unsigned char x = flips[f].x;
            if (x == 0) {
                off = params.sig_bytes - 1;
                x = 0x40;
            }
            if (off >= params.sig_bytes) {
                continue;
            }
            sig[off] ^= x;
            ret = ref_verify(&params, pk, sig, m, mlen);
            sig[off] ^= x;
            printf("%s{\"kind\":\"sig\",\"off\":%llu,\"xor\":%u,\"ref\":%d}",
                   f ? "," : "", off, x, ret);
        }
        /* Modified message: append one byte, then flip the first byte. */
        memcpy(m2, m, mlen);
        m2[mlen] = 0x00;
        ret = ref_verify(&params, pk, sig, m2, mlen + 1);
        printf(",{\"kind\":\"msg_append\",\"ref\":%d}", ret);
        if (mlen > 0) {
            m2[0] ^= 0x01;
            ret = ref_verify(&params, pk, sig, m2, mlen);
            printf(",{\"kind\":\"msg_flip0\",\"ref\":%d}", ret);
        }
        /* Modified public key: flip a root bit, then a PUB_SEED bit. */
        memcpy(pk2, pk, params.pk_bytes);
        pk2[0] ^= 0x01;
        ret = ref_verify(&params, pk2, sig, m, mlen);
        printf(",{\"kind\":\"pk\",\"off\":%u,\"xor\":1,\"ref\":%d}", 4 + 0, ret);
        pk2[0] ^= 0x01;
        pk2[params.n] ^= 0x01;
        ret = ref_verify(&params, pk2, sig, m, mlen);
        printf(",{\"kind\":\"pk\",\"off\":%u,\"xor\":1,\"ref\":%d}", 4 + params.n, ret);
        printf("]}\n");
        fflush(stdout);
        free(sig);
    }
    return 0;
}
