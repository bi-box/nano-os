#ifndef NANO_HUB_CRYPTO_H
#define NANO_HUB_CRYPTO_H

#include <stddef.h>
#include <stdint.h>

typedef struct {
    uint32_t h[8];
    uint64_t len;
    uint8_t buf[64];
} sha256_ctx;

void sha256_init(sha256_ctx *c);
void sha256_update(sha256_ctx *c, const void *data, size_t n);
void sha256_final(sha256_ctx *c, uint8_t out[32]);
void hmac_sha256(const uint8_t *key, size_t klen, const uint8_t *msg, size_t mlen, uint8_t out[32]);
void pbkdf2_sha256(const uint8_t *pw, size_t plen, const uint8_t *salt, size_t slen,
                   int iter, int key_len, uint8_t *out);
int hex_decode(const char *s, uint8_t *out, size_t max);
void hex_encode(const uint8_t *in, size_t n, char *out);
int ct_equal(const uint8_t *a, const uint8_t *b, size_t n);

#endif
