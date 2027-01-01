#include "crypto.h"
#include <string.h>

static const uint32_t K[64] = {
    0x428a2f98u,0x71374491u,0xb5c0fbcfu,0xe9b5dba5u,0x3956c25bu,0x59f111f1u,0x923f82a4u,0xab1c5ed5u,
    0xd807aa98u,0x12835b01u,0x243185beu,0x550c7dc3u,0x72be5d74u,0x80deb1feu,0x9bdc06a7u,0xc19bf174u,
    0xe49b69c1u,0xefbe4786u,0x0fc19dc6u,0x240ca1ccu,0x2de92c6fu,0x4a7484aau,0x5cb0a9dcu,0x76f988dau,
    0x983e5152u,0xa831c66du,0xb00327c8u,0xbf597fc7u,0xc6e00bf3u,0xd5a79147u,0x06ca6351u,0x14292967u,
    0x27b70a85u,0x2e1b2138u,0x4d2c6dfcu,0x53380d13u,0x650a7354u,0x766a0abbu,0x81c2c92eu,0x92722c85u,
    0xa2bfe8a1u,0xa81a664bu,0xc24b8b70u,0xc76c51a3u,0xd192e819u,0xd6990624u,0xf40e3585u,0x106aa070u,
    0x19a4c116u,0x1e376c08u,0x2748774cu,0x34b0bcb5u,0x391c0cb3u,0x4ed8aa4au,0x5b9cca4fu,0x682e6ff3u,
    0x748f82eeu,0x78a5636fu,0x84c87814u,0x8cc70208u,0x90befffau,0xa4506cebu,0xbef9a3f7u,0xc67178f2u
};

static inline uint32_t rotr(uint32_t x, unsigned n) { return (x >> n) | (x << (32 - n)); }

static void sha256_block(sha256_ctx *c, const uint8_t p[64]) {
    uint32_t w[64], a, b, cc, d, e, f, g, h, t1, t2;
    for (int i = 0; i < 16; i++)
        w[i] = ((uint32_t)p[i*4] << 24) | ((uint32_t)p[i*4+1] << 16) |
               ((uint32_t)p[i*4+2] << 8) | (uint32_t)p[i*4+3];
    for (int i = 16; i < 64; i++) {
        uint32_t s0 = rotr(w[i-15], 7) ^ rotr(w[i-15], 18) ^ (w[i-15] >> 3);
        uint32_t s1 = rotr(w[i-2], 17) ^ rotr(w[i-2], 19) ^ (w[i-2] >> 10);
        w[i] = w[i-16] + s0 + w[i-7] + s1;
    }
    a=c->h[0]; b=c->h[1]; cc=c->h[2]; d=c->h[3]; e=c->h[4]; f=c->h[5]; g=c->h[6]; h=c->h[7];
    for (int i = 0; i < 64; i++) {
        uint32_t S1 = rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25);
        uint32_t ch = (e & f) ^ (~e & g);
        t1 = h + S1 + ch + K[i] + w[i];
        uint32_t S0 = rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22);
        uint32_t maj = (a & b) ^ (a & cc) ^ (b & cc);
        t2 = S0 + maj;
        h=g; g=f; f=e; e=d+t1; d=cc; cc=b; b=a; a=t1+t2;
    }
    c->h[0]+=a; c->h[1]+=b; c->h[2]+=cc; c->h[3]+=d;
    c->h[4]+=e; c->h[5]+=f; c->h[6]+=g; c->h[7]+=h;
}

void sha256_init(sha256_ctx *c) {
    c->h[0]=0x6a09e667u; c->h[1]=0xbb67ae85u; c->h[2]=0x3c6ef372u; c->h[3]=0xa54ff53au;
    c->h[4]=0x510e527fu; c->h[5]=0x9b05688cu; c->h[6]=0x1f83d9abu; c->h[7]=0x5be0cd19u;
    c->len = 0;
    memset(c->buf, 0, 64);
}

void sha256_update(sha256_ctx *c, const void *data, size_t n) {
    const uint8_t *p = data;
    c->len += n;
    size_t used = (size_t)(c->len - n) % 64;
    if (used) {
        size_t take = 64 - used;
        if (take > n) take = n;
        memcpy(c->buf + used, p, take);
        p += take; n -= take;
        if (used + take == 64) sha256_block(c, c->buf);
    }
    while (n >= 64) { sha256_block(c, p); p += 64; n -= 64; }
    if (n) memcpy(c->buf, p, n);
}

void sha256_final(sha256_ctx *c, uint8_t out[32]) {
    uint64_t bits = c->len * 8;
    uint8_t pad = 0x80;
    sha256_update(c, &pad, 1);
    uint8_t zero = 0;
    while (c->len % 64 != 56) sha256_update(c, &zero, 1);
    uint8_t tail[8];
    for (int i = 0; i < 8; i++) tail[i] = (uint8_t)(bits >> (56 - 8*i));
    sha256_update(c, tail, 8);
    for (int i = 0; i < 8; i++) {
        out[i*4]   = (uint8_t)(c->h[i] >> 24);
        out[i*4+1] = (uint8_t)(c->h[i] >> 16);
        out[i*4+2] = (uint8_t)(c->h[i] >> 8);
        out[i*4+3] = (uint8_t)c->h[i];
    }
}

void hmac_sha256(const uint8_t *key, size_t klen, const uint8_t *msg, size_t mlen, uint8_t out[32]) {
    uint8_t k[64], ipad[64], opad[64], inner[32];
    memset(k, 0, 64);
    if (klen > 64) {
        sha256_ctx c; sha256_init(&c); sha256_update(&c, key, klen); sha256_final(&c, k);
    } else memcpy(k, key, klen);
    for (int i = 0; i < 64; i++) { ipad[i] = k[i] ^ 0x36; opad[i] = k[i] ^ 0x5c; }
    sha256_ctx c; sha256_init(&c);
    sha256_update(&c, ipad, 64); sha256_update(&c, msg, mlen); sha256_final(&c, inner);
    sha256_init(&c); sha256_update(&c, opad, 64); sha256_update(&c, inner, 32); sha256_final(&c, out);
}

static void sha256_compress_32(const sha256_ctx *base, const uint8_t in[32], uint8_t out[32]) {
    sha256_ctx c = *base;
    /* base already consumed 64 bytes (ipad/opad); finalize 64+32 = 96 bytes (768 bits) in 1 block. */
    uint8_t blk[64];
    memcpy(blk, in, 32);
    blk[32] = 0x80;
    memset(blk + 33, 0, 29);
    blk[62] = 0x03;
    blk[63] = 0x00;
    sha256_block(&c, blk);
    for (int i = 0; i < 8; i++) {
        out[i*4]   = (uint8_t)(c.h[i] >> 24);
        out[i*4+1] = (uint8_t)(c.h[i] >> 16);
        out[i*4+2] = (uint8_t)(c.h[i] >> 8);
        out[i*4+3] = (uint8_t)c.h[i];
    }
}

void pbkdf2_sha256(const uint8_t *pw, size_t plen, const uint8_t *salt, size_t slen,
                   int iter, int key_len, uint8_t *out) {
    /* Precompute HMAC ipad & opad SHA-256 states once -> cuts PBKDF2 work in half (2x faster login). */
    uint8_t k[64], ipad[64], opad[64];
    memset(k, 0, 64);
    if (plen > 64) {
        sha256_ctx kc; sha256_init(&kc); sha256_update(&kc, pw, plen); sha256_final(&kc, k);
    } else memcpy(k, pw, plen);
    for (int i = 0; i < 64; i++) { ipad[i] = k[i] ^ 0x36; opad[i] = k[i] ^ 0x5c; }
    sha256_ctx ictx, octx;
    sha256_init(&ictx); sha256_update(&ictx, ipad, 64);
    sha256_init(&octx); sha256_update(&octx, opad, 64);

    uint8_t u[32], t[32], inner[32], be[4];
    int blocks = (key_len + 31) / 32;
    for (int block = 1; block <= blocks; block++) {
        be[0]=(uint8_t)(block>>24); be[1]=(uint8_t)(block>>16); be[2]=(uint8_t)(block>>8); be[3]=(uint8_t)block;
        sha256_ctx c = ictx;
        sha256_update(&c, salt, slen);
        sha256_update(&c, be, 4);
        sha256_final(&c, inner);
        sha256_compress_32(&octx, inner, u);
        memcpy(t, u, 32);
        for (int i = 1; i < iter; i++) {
            sha256_compress_32(&ictx, u, inner);
            sha256_compress_32(&octx, inner, u);
            for (int x = 0; x < 32; x++) t[x] ^= u[x];
        }
        int n = key_len - (block - 1) * 32;
        if (n > 32) n = 32;
        memcpy(out + (block - 1) * 32, t, (size_t)n);
    }
}

static int hexval(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

int hex_decode(const char *s, uint8_t *out, size_t max) {
    size_t n = 0;
    while (s[0] && s[1]) {
        int a = hexval(s[0]), b = hexval(s[1]);
        if (a < 0 || b < 0 || n >= max) return -1;
        out[n++] = (uint8_t)((a << 4) | b);
        s += 2;
    }
    return (int)n;
}

void hex_encode(const uint8_t *in, size_t n, char *out) {
    static const char *h = "0123456789abcdef";
    for (size_t i = 0; i < n; i++) {
        out[i*2] = h[in[i] >> 4];
        out[i*2+1] = h[in[i] & 15];
    }
    out[n*2] = '\0';
}

int ct_equal(const uint8_t *a, const uint8_t *b, size_t n) {
    uint8_t d = 0;
    for (size_t i = 0; i < n; i++) d |= a[i] ^ b[i];
    return d == 0;
}
