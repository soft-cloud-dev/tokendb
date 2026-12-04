#include "lexicon.h"

#include <stdlib.h>
#include <string.h>

bool lex_extract_ctx_init(lex_extract_ctx_t *ctx) {
    memset(ctx, 0, sizeof(*ctx));
    ctx->capacity = 32;
    ctx->words = (lex_word_t *)malloc(ctx->capacity * sizeof(lex_word_t));
    ctx->cp_cap = 256;
    ctx->cp_buf1 = (int32_t *)malloc(ctx->cp_cap * sizeof(int32_t));
    ctx->cp_buf2 = (int32_t *)malloc(ctx->cp_cap * sizeof(int32_t));
    ctx->cp_buf3 = (int32_t *)malloc(ctx->cp_cap * sizeof(int32_t));
    ctx->lbl_cap = 512;
    ctx->lbl_buf = (char *)malloc(ctx->lbl_cap);
    if (!ctx->words || !ctx->cp_buf1 || !ctx->cp_buf2 || !ctx->cp_buf3 || !ctx->lbl_buf) {
        lex_extract_ctx_free(ctx);
        return false;
    }
    return true;
}

void lex_extract_ctx_free(lex_extract_ctx_t *ctx) {
    free(ctx->words);
    free(ctx->cp_buf1);
    free(ctx->cp_buf2);
    free(ctx->cp_buf3);
    free(ctx->lbl_buf);
    memset(ctx, 0, sizeof(*ctx));
}

static bool ensure_cp_cap(lex_extract_ctx_t *ctx, size_t need) {
    if (need <= ctx->cp_cap) return true;
    size_t new_cap = ctx->cp_cap;
    while (new_cap < need) {
        if (new_cap > SIZE_MAX / 2) return false;
        new_cap *= 2;
    }
    int32_t *b1 = (int32_t *)realloc(ctx->cp_buf1, new_cap * sizeof(int32_t));
    int32_t *b2 = (int32_t *)realloc(ctx->cp_buf2, new_cap * sizeof(int32_t));
    int32_t *b3 = (int32_t *)realloc(ctx->cp_buf3, new_cap * sizeof(int32_t));
    if (!b1 || !b2 || !b3) {
        if (b1) ctx->cp_buf1 = b1;
        if (b2) ctx->cp_buf2 = b2;
        if (b3) ctx->cp_buf3 = b3;
        return false;
    }
    ctx->cp_buf1 = b1;
    ctx->cp_buf2 = b2;
    ctx->cp_buf3 = b3;
    ctx->cp_cap = new_cap;
    return true;
}

static bool ensure_lbl_cap(lex_extract_ctx_t *ctx, size_t need) {
    if (need <= ctx->lbl_cap) return true;
    size_t new_cap = ctx->lbl_cap;
    while (new_cap < need) {
        if (new_cap > SIZE_MAX / 2) return false;
        new_cap *= 2;
    }
    char *b = (char *)realloc(ctx->lbl_buf, new_cap);
    if (!b) return false;
    ctx->lbl_buf = b;
    ctx->lbl_cap = new_cap;
    return true;
}

static bool add_unique_word(lex_extract_ctx_t *ctx, const char *w, uint16_t byte_len, uint16_t cp_len) {
    for (size_t i = 0; i < ctx->count; i++) {
        if (ctx->words[i].byte_length == byte_len &&
            memcmp(ctx->words[i].bytes, w, byte_len) == 0) {
            return true;
        }
    }
    if (ctx->count == ctx->capacity) {
        if (ctx->capacity > SIZE_MAX / 2) return false;
        size_t new_cap = ctx->capacity * 2;
        lex_word_t *nw = (lex_word_t *)realloc(ctx->words, new_cap * sizeof(lex_word_t));
        if (!nw) return false;
        ctx->words = nw;
        ctx->capacity = new_cap;
    }
    lex_word_t *dst = &ctx->words[ctx->count++];
    memcpy(dst->bytes, w, byte_len);
    dst->byte_length = byte_len;
    dst->codepoint_length = cp_len;
    return true;
}

static bool is_xn_prefix(const char *s, size_t len) {
    return len > 4 &&
           (s[0] == 'x' || s[0] == 'X') &&
           (s[1] == 'n' || s[1] == 'N') &&
           s[2] == '-' && s[3] == '-';
}

static bool accept_cps_fragment(lex_extract_ctx_t *ctx, size_t seg_s, size_t seg_e,
                                uint32_t min_wlen, uint32_t max_wlen) {
    if (seg_s >= seg_e) return true;
    size_t seg_len = seg_e - seg_s;
    /* Lowercasing may expand U+0130 (1 cp -> 2 cps) */
    if (!ensure_cp_cap(ctx, seg_len * 2 + 4)) return false;

    size_t low_n = lex_lower_latin_cps(ctx->cp_buf2 + seg_s, seg_len, ctx->cp_buf1, ctx->cp_cap);
    size_t nfc_n = lex_nfc_cps(ctx->cp_buf1, low_n, ctx->cp_buf3, ctx->cp_cap);
    if (nfc_n < min_wlen || nfc_n > max_wlen) return true;

    for (size_t i = 0; i < nfc_n; i++) {
        if (!lex_is_latin_cp(ctx->cp_buf3[i])) return true;
    }

    char wbuf[LEX_MAX_WORD_BYTES];
    size_t blen = lex_cps_to_utf8(ctx->cp_buf3, nfc_n, wbuf, sizeof(wbuf));
    if (blen == 0 || blen > LEX_MAX_WORD_BYTES) return true;
    return add_unique_word(ctx, wbuf, (uint16_t)blen, (uint16_t)nfc_n);
}

bool lex_extract_handle(lex_extract_ctx_t *ctx,
                        const char *handle, size_t len,
                        uint32_t min_wlen, uint32_t max_wlen) {
    ctx->count = 0;
    if (len == 0 || memchr(handle, '-', len) == NULL) {
        return true;
    }

    size_t pos = 0;
    while (pos < len) {
        const char *dot = (const char *)memchr(handle + pos, '.', len - pos);
        size_t lbl_end = dot ? (size_t)(dot - handle) : len;
        size_t lbl_len = lbl_end - pos;
        const char *lbl = handle + pos;
        pos = dot ? (lbl_end + 1) : len;

        if (lbl_len == 0 || memchr(lbl, '-', lbl_len) == NULL) {
            continue;
        }

        if (!is_xn_prefix(lbl, lbl_len)) {
            bool ascii_alpha_hyphen = true;
            for (size_t i = 0; i < lbl_len; i++) {
                uint8_t c = (uint8_t)lbl[i];
                if (!((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-')) {
                    ascii_alpha_hyphen = false;
                    break;
                }
            }
            if (ascii_alpha_hyphen) {
                size_t fstart = 0;
                for (size_t i = 0; i <= lbl_len; i++) {
                    if (i == lbl_len || lbl[i] == '-') {
                        size_t flen = i - fstart;
                        if (flen >= min_wlen && flen <= max_wlen && flen <= LEX_MAX_WORD_BYTES) {
                            char wbuf[LEX_MAX_WORD_BYTES];
                            for (size_t k = 0; k < flen; k++) {
                                uint8_t ch = (uint8_t)lbl[fstart + k];
                                wbuf[k] = (char)((ch >= 'A' && ch <= 'Z') ? (ch + 32) : ch);
                            }
                            if (!add_unique_word(ctx, wbuf, (uint16_t)flen, (uint16_t)flen)) {
                                return false;
                            }
                        }
                        fstart = i + 1;
                    }
                }
                continue;
            }
        }

        /* Slow path: Punycode / UTF-8 / mixed */
        size_t need_lbl = lbl_len * 4 + 16;
        if (!ensure_lbl_cap(ctx, need_lbl)) return false;

        const char *dec_ptr;
        size_t dec_len;
        if (is_xn_prefix(lbl, lbl_len)) {
            dec_len = lex_decode_idna_label(lbl, lbl_len, ctx->lbl_buf, ctx->lbl_cap);
            dec_ptr = ctx->lbl_buf;
        } else {
            dec_ptr = lbl;
            dec_len = lbl_len;
        }

        if (memchr(dec_ptr, '-', dec_len) == NULL) {
            continue;
        }

        if (!ensure_cp_cap(ctx, dec_len * 2 + 8)) return false;
        size_t raw_n = lex_utf8_to_cps(dec_ptr, dec_len, ctx->cp_buf1, ctx->cp_cap);
        size_t nfc_n = lex_nfc_cps(ctx->cp_buf1, raw_n, ctx->cp_buf2, ctx->cp_cap);

        size_t seg_s = 0;
        for (size_t i = 0; i < nfc_n; i++) {
            if (ctx->cp_buf2[i] == 45) {
                if (!accept_cps_fragment(ctx, seg_s, i, min_wlen, max_wlen)) return false;
                seg_s = i + 1;
            }
        }
        if (!accept_cps_fragment(ctx, seg_s, nfc_n, min_wlen, max_wlen)) return false;
    }

    return true;
}
