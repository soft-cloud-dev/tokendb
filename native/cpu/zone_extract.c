#include "zone_extract.h"

#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>
#include <zlib.h>

#define EXTRACT_CHUNK_BYTES (4u * 1024u * 1024u)
#define RDATA_CACHE_SLOTS   65536u /* power of 2 */

static double wall_seconds(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (double)ts.tv_sec + (double)ts.tv_nsec * 1e-9;
}

static uint8_t g_tbl_ready = 0;
static uint8_t g_is_label_char[256];
static uint8_t g_ascii_low[256];
static uint8_t g_is_ws[256];

static void init_char_tables(void) {
    if (g_tbl_ready) return;
    memset(g_is_label_char, 0, sizeof(g_is_label_char));
    memset(g_is_ws, 0, sizeof(g_is_ws));
    for (int i = 0; i < 256; i++) {
        g_ascii_low[i] = (uint8_t)i;
    }
    for (int c = 'a'; c <= 'z'; c++) g_is_label_char[c] = 1;
    for (int c = 'A'; c <= 'Z'; c++) {
        g_is_label_char[c] = 1;
        g_ascii_low[c] = (uint8_t)(c + 32);
    }
    for (int c = '0'; c <= '9'; c++) g_is_label_char[c] = 1;
    g_is_label_char[(uint8_t)'-'] = 1;
    g_is_label_char[(uint8_t)'_'] = 1;

    g_is_ws[(uint8_t)' '] = 1;
    g_is_ws[(uint8_t)'\t'] = 1;
    g_is_ws[(uint8_t)'\v'] = 1;
    g_is_ws[(uint8_t)'\f'] = 1;
    g_is_ws[(uint8_t)'\r'] = 1;
    g_is_ws[(uint8_t)'\n'] = 1;
    g_tbl_ready = 1;
}

static uint64_t fnv1a_64(const char *s, size_t len) {
    uint64_t h = UINT64_C(14695981039346656037);
    for (size_t i = 0; i < len; i++) {
        h ^= (uint8_t)s[i];
        h *= UINT64_C(1099511628211);
    }
    return h;
}

/* ---- Special-use zones hash set ---- */
typedef struct {
    char *key;
    uint16_t len;
    uint64_t hash;
} str_slot_t;

typedef struct {
    str_slot_t *slots;
    size_t cap;
    size_t count;
} str_set_t;

static bool str_set_init(str_set_t *set, size_t cap) {
    memset(set, 0, sizeof(*set));
    set->cap = cap < 64 ? 64 : cap;
    set->slots = (str_slot_t *)calloc(set->cap, sizeof(str_slot_t));
    return set->slots != NULL;
}

static void str_set_free(str_set_t *set) {
    if (!set->slots) return;
    for (size_t i = 0; i < set->cap; i++) {
        free(set->slots[i].key);
    }
    free(set->slots);
    memset(set, 0, sizeof(*set));
}

static bool str_set_contains(const str_set_t *set, const char *s, size_t len) {
    if (set->count == 0) return false;
    uint64_t h = fnv1a_64(s, len);
    size_t mask = set->cap - 1;
    size_t idx = (size_t)h & mask;
    while (set->slots[idx].key != NULL) {
        if (set->slots[idx].hash == h && set->slots[idx].len == len &&
            memcmp(set->slots[idx].key, s, len) == 0) {
            return true;
        }
        idx = (idx + 1) & mask;
    }
    return false;
}

static bool str_set_add(str_set_t *set, const char *s, size_t len) {
    if ((set->count + 1) * 10 >= set->cap * 7) {
        size_t ncap = set->cap * 2;
        str_slot_t *ns = (str_slot_t *)calloc(ncap, sizeof(str_slot_t));
        if (!ns) return false;
        size_t mask = ncap - 1;
        for (size_t i = 0; i < set->cap; i++) {
            if (!set->slots[i].key) continue;
            size_t idx = (size_t)set->slots[i].hash & mask;
            while (ns[idx].key != NULL) idx = (idx + 1) & mask;
            ns[idx] = set->slots[i];
        }
        free(set->slots);
        set->slots = ns;
        set->cap = ncap;
    }
    uint64_t h = fnv1a_64(s, len);
    size_t mask = set->cap - 1;
    size_t idx = (size_t)h & mask;
    while (set->slots[idx].key != NULL) {
        if (set->slots[idx].hash == h && set->slots[idx].len == len &&
            memcmp(set->slots[idx].key, s, len) == 0) {
            return true;
        }
        idx = (idx + 1) & mask;
    }
    char *dup = (char *)malloc(len + 1);
    if (!dup) return false;
    memcpy(dup, s, len);
    dup[len] = '\0';
    set->slots[idx].key = dup;
    set->slots[idx].len = (uint16_t)len;
    set->slots[idx].hash = h;
    set->count++;
    return true;
}

/* ---- DNS Master Name Normalization & Canonical Key ---- */
typedef struct {
    char labels[128][128];
    uint16_t lbl_lens[128];
    int num_labels;
    bool is_hex;
} canon_key_t;

static void trim_ws(const char **p, size_t *len) {
    const char *s = *p;
    size_t l = *len;
    while (l > 0 && g_is_ws[(uint8_t)s[0]]) {
        s++;
        l--;
    }
    while (l > 0 && g_is_ws[(uint8_t)s[l - 1]]) {
        l--;
    }
    *p = s;
    *len = l;
}

static bool parse_master_name_hex(const char *val, size_t vlen,
                                  char *norm_out, size_t *norm_len_out,
                                  canon_key_t *canon_out, const char **err_code) {
    const char *s = val;
    size_t n = vlen;
    trim_ws(&s, &n);

    for (size_t i = 0; i < n; i++) {
        if ((uint8_t)s[i] > 127) {
            *err_code = "dns_name_non_ascii";
            return false;
        }
    }
    if (n == 1 && s[0] == '.') {
        *norm_len_out = 0;
        norm_out[0] = '\0';
        if (canon_out) canon_out->num_labels = 0;
        return true;
    }

    char raw_norm[128][260];
    uint16_t raw_norm_len[128];
    char raw_hex[128][128];
    uint16_t raw_hex_len[128];
    uint16_t lbl_sizes[128];
    int lbl_idx = 0;
    uint16_t lbl_len = 0;
    raw_norm_len[0] = 0;
    raw_hex_len[0] = 0;

    static const char hex_digits[] = "0123456789abcdef";

    size_t idx = 0;
    while (idx < n) {
        char c = s[idx];
        uint8_t oct = 0;
        if (c == '\\') {
            idx++;
            if (idx >= n) {
                *err_code = "dns_escape_dangling";
                return false;
            }
            if (idx + 2 < n &&
                s[idx] >= '0' && s[idx] <= '9' &&
                s[idx + 1] >= '0' && s[idx + 1] <= '9' &&
                s[idx + 2] >= '0' && s[idx + 2] <= '9') {
                int v = (s[idx] - '0') * 100 + (s[idx + 1] - '0') * 10 + (s[idx + 2] - '0');
                if (v > 255) {
                    *err_code = "dns_escape_decimal_range";
                    return false;
                }
                oct = (uint8_t)v;
                idx += 3;
            } else {
                oct = (uint8_t)s[idx];
                idx++;
            }
        } else if (c == '.') {
            if (idx == n - 1) {
                idx++;
                break;
            }
            if (lbl_len == 0) {
                *err_code = "dns_label_empty";
                return false;
            }
            lbl_sizes[lbl_idx] = lbl_len;
            lbl_idx++;
            if (lbl_idx >= 128) {
                *err_code = "dns_name_too_long";
                return false;
            }
            lbl_len = 0;
            raw_norm_len[lbl_idx] = 0;
            raw_hex_len[lbl_idx] = 0;
            idx++;
            continue;
        } else {
            oct = (uint8_t)c;
            idx++;
        }

        if (lbl_len >= 63) {
            *err_code = "dns_label_too_long";
            return false;
        }
        uint8_t low_oct = g_ascii_low[oct];
        if ((low_oct >= 'a' && low_oct <= 'z') || (low_oct >= '0' && low_oct <= '9') ||
            low_oct == '_' || low_oct == '-') {
            raw_norm[lbl_idx][raw_norm_len[lbl_idx]++] = (char)low_oct;
        } else {
            uint16_t rl = raw_norm_len[lbl_idx];
            raw_norm[lbl_idx][rl++] = '\\';
            raw_norm[lbl_idx][rl++] = (char)('0' + (low_oct / 100));
            raw_norm[lbl_idx][rl++] = (char)('0' + ((low_oct / 10) % 10));
            raw_norm[lbl_idx][rl++] = (char)('0' + (low_oct % 10));
            raw_norm_len[lbl_idx] = rl;
        }
        uint16_t hl = raw_hex_len[lbl_idx];
        raw_hex[lbl_idx][hl++] = hex_digits[low_oct >> 4];
        raw_hex[lbl_idx][hl++] = hex_digits[low_oct & 0x0F];
        raw_hex_len[lbl_idx] = hl;
        lbl_len++;
    }

    if (lbl_len == 0) {
        *err_code = "dns_label_empty";
        return false;
    }
    lbl_sizes[lbl_idx] = lbl_len;
    int total_lbls = lbl_idx + 1;

    size_t wire_len = 1;
    size_t out_pos = 0;
    for (int l = 0; l < total_lbls; l++) {
        if (lbl_sizes[l] > 63) {
            *err_code = "dns_label_too_long";
            return false;
        }
        wire_len += 1u + lbl_sizes[l];
        if (l > 0) norm_out[out_pos++] = '.';
        memcpy(norm_out + out_pos, raw_norm[l], raw_norm_len[l]);
        out_pos += raw_norm_len[l];
    }
    if (wire_len > 255) {
        *err_code = "dns_name_too_long";
        return false;
    }
    norm_out[out_pos] = '\0';
    *norm_len_out = out_pos;

    if (canon_out) {
        canon_out->num_labels = total_lbls;
        canon_out->is_hex = true;
        for (int l = 0; l < total_lbls; l++) {
            int src_i = total_lbls - 1 - l;
            uint16_t hlen = raw_hex_len[src_i];
            memcpy(canon_out->labels[l], raw_hex[src_i], hlen);
            canon_out->labels[l][hlen] = '\0';
            canon_out->lbl_lens[l] = hlen;
        }
    }
    return true;
}

static bool normalize_name_fast(const char *val, size_t vlen,
                                char *norm_out, size_t *norm_len_out,
                                canon_key_t *canon_out, const char **err_code) {
    const char *s = val;
    size_t n = vlen;
    trim_ws(&s, &n);
    if (n > 0 && s[n - 1] == '.') {
        /* Check fast path ^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*\.?$ */
        size_t stripped = n - 1;
        if (stripped > 0 && stripped <= 253) {
            bool fast_ok = true;
            size_t lbl_start = 0;
            int num_lbl = 0;
            for (size_t i = 0; i <= stripped; i++) {
                if (i == stripped || s[i] == '.') {
                    size_t ll = i - lbl_start;
                    if (ll == 0 || ll > 63) {
                        fast_ok = false;
                        break;
                    }
                    if (canon_out) {
                        if (num_lbl >= 128) {
                            fast_ok = false;
                            break;
                        }
                        num_lbl++;
                    }
                    lbl_start = i + 1;
                } else if (!g_is_label_char[(uint8_t)s[i]]) {
                    fast_ok = false;
                    break;
                }
            }
            if (fast_ok) {
                for (size_t i = 0; i < stripped; i++) {
                    norm_out[i] = (char)g_ascii_low[(uint8_t)s[i]];
                }
                norm_out[stripped] = '\0';
                *norm_len_out = stripped;
                if (canon_out) {
                    canon_out->is_hex = false;
                    /* Fill labels in reverse order */
                    int total_l = 0;
                    for (size_t i = 0; i < stripped; i++) {
                        if (norm_out[i] == '.') total_l++;
                    }
                    total_l++;
                    canon_out->num_labels = total_l;
                    size_t ls = 0;
                    int idx = 0;
                    for (size_t i = 0; i <= stripped; i++) {
                        if (i == stripped || norm_out[i] == '.') {
                            size_t ll = i - ls;
                            int dst = total_l - 1 - idx;
                            memcpy(canon_out->labels[dst], norm_out + ls, ll);
                            canon_out->labels[dst][ll] = '\0';
                            canon_out->lbl_lens[dst] = (uint16_t)ll;
                            idx++;
                            ls = i + 1;
                        }
                    }
                }
                return true;
            }
        }
    } else if (n > 0 && n <= 253) {
        bool fast_ok = true;
        size_t lbl_start = 0;
        for (size_t i = 0; i <= n; i++) {
            if (i == n || s[i] == '.') {
                size_t ll = i - lbl_start;
                if (ll == 0 || ll > 63) {
                    fast_ok = false;
                    break;
                }
                lbl_start = i + 1;
            } else if (!g_is_label_char[(uint8_t)s[i]]) {
                fast_ok = false;
                break;
            }
        }
        if (fast_ok) {
            for (size_t i = 0; i < n; i++) {
                norm_out[i] = (char)g_ascii_low[(uint8_t)s[i]];
            }
            norm_out[n] = '\0';
            *norm_len_out = n;
            if (canon_out) {
                canon_out->is_hex = false;
                int total_l = 1;
                for (size_t i = 0; i < n; i++) {
                    if (norm_out[i] == '.') total_l++;
                }
                canon_out->num_labels = total_l;
                size_t ls = 0;
                int idx = 0;
                for (size_t i = 0; i <= n; i++) {
                    if (i == n || norm_out[i] == '.') {
                        size_t ll = i - ls;
                        int dst = total_l - 1 - idx;
                        memcpy(canon_out->labels[dst], norm_out + ls, ll);
                        canon_out->labels[dst][ll] = '\0';
                        canon_out->lbl_lens[dst] = (uint16_t)ll;
                        idx++;
                        ls = i + 1;
                    }
                }
            }
            return true;
        }
    }

    return parse_master_name_hex(val, vlen, norm_out, norm_len_out, canon_out, err_code);
}

static bool canon_lt(const canon_key_t *cur, const canon_key_t *prev) {
    static const char hex_digits[] = "0123456789abcdef";
    int m = (cur->num_labels < prev->num_labels) ? cur->num_labels : prev->num_labels;
    for (int i = 0; i < m; i++) {
        const char *a = cur->labels[i];
        uint16_t al = cur->lbl_lens[i];
        const char *b = prev->labels[i];
        uint16_t bl = prev->lbl_lens[i];

        char hex_a[256], hex_b[256];
        if (!cur->is_hex && prev->is_hex) {
            for (uint16_t k = 0; k < al; k++) {
                uint8_t ch = (uint8_t)a[k];
                hex_a[2 * k] = hex_digits[ch >> 4];
                hex_a[2 * k + 1] = hex_digits[ch & 0x0F];
            }
            a = hex_a;
            al *= 2;
        } else if (cur->is_hex && !prev->is_hex) {
            for (uint16_t k = 0; k < bl; k++) {
                uint8_t ch = (uint8_t)b[k];
                hex_b[2 * k] = hex_digits[ch >> 4];
                hex_b[2 * k + 1] = hex_digits[ch & 0x0F];
            }
            b = hex_b;
            bl *= 2;
        }
        uint16_t ml = al < bl ? al : bl;
        int cmp = memcmp(a, b, ml);
        if (cmp < 0) return true;
        if (cmp > 0) return false;
        if (al < bl) return true;
        if (al > bl) return false;
    }
    return cur->num_labels < prev->num_labels;
}

typedef struct {
    bool has_special;
    bool special_has_root;
    str_set_t special_set;
    str_set_t special_tlds;

    char apex[1024];
    size_t apex_len;
    char apex_suffix[1028];
    size_t apex_sfx_len;
    char apex_dot[1030];
    size_t apex_dot_len;
    size_t apex_pfx_max;
    bool apex_is_special;
    char first_soa_serial[64];
} zone_shared_t;

static bool load_special_zones(zone_shared_t *zs, const char *special_file, const char **err_code) {
    if (!special_file || special_file[0] == '\0') return true;
    FILE *fp = fopen(special_file, "r");
    if (!fp) {
        *err_code = "special_zones_io";
        return false;
    }
    if (!str_set_init(&zs->special_set, 256) || !str_set_init(&zs->special_tlds, 64)) {
        fclose(fp);
        *err_code = "oom";
        return false;
    }

    char line[4096];
    while (fgets(line, sizeof(line), fp) != NULL) {
        size_t len = strlen(line);
        if (len > 0 && line[len - 1] == '\n') len--;
        if (len > 0 && line[len - 1] == '\r') len--;
        const char *p = line;
        trim_ws(&p, &len);
        if (len == 0 || p[0] == '#') continue;
        const char *bar = (const char *)memchr(p, '|', len);
        if (bar) len = (size_t)(bar - p);

        char norm[1024];
        size_t nlen = 0;
        if (!normalize_name_fast(p, len, norm, &nlen, NULL, err_code)) {
            fclose(fp);
            return false;
        }
        if (!str_set_add(&zs->special_set, norm, nlen)) {
            fclose(fp);
            *err_code = "oom";
            return false;
        }
        if (nlen == 0) {
            zs->special_has_root = true;
        } else {
            const char *dot = NULL;
            for (size_t i = nlen; i > 0; i--) {
                if (norm[i - 1] == '.') {
                    dot = norm + i;
                    break;
                }
            }
            const char *tld = dot ? dot : norm;
            size_t tlen = nlen - (size_t)(tld - norm);
            if (!str_set_add(&zs->special_tlds, tld, tlen)) {
                fclose(fp);
                *err_code = "oom";
                return false;
            }
        }
        zs->has_special = true;
    }
    fclose(fp);
    return true;
}

static bool in_special_zone(const zone_shared_t *zs, const char *name, size_t nlen) {
    if (!zs->has_special) return false;
    if (zs->special_has_root) return true;
    const char *tld = name;
    size_t tlen = nlen;
    for (size_t i = nlen; i > 0; i--) {
        if (name[i - 1] == '.') {
            tld = name + i;
            tlen = nlen - i;
            break;
        }
    }
    if (!str_set_contains(&zs->special_tlds, tld, tlen)) return false;
    if (str_set_contains(&zs->special_set, name, nlen)) return true;

    const char *rest = name;
    size_t rlen = nlen;
    for (;;) {
        const char *dot = (const char *)memchr(rest, '.', rlen);
        if (!dot) break;
        size_t adv = (size_t)(dot - rest) + 1;
        rest += adv;
        rlen -= adv;
        if (str_set_contains(&zs->special_set, rest, rlen)) return true;
    }
    return false;
}

static const char *classify_record_fields(const char *raw, size_t len) {
    const char *p = raw;
    size_t tl = len;
    trim_ws(&p, &tl);
    if (tl == 0) return "record_blank";
    if (p[0] == ';' || p[0] == '#') return "record_fields_comment";
    if (p[0] == '$') return "record_fields_directive";
    bool has_tab = (memchr(raw, '\t', len) != NULL);
    bool has_space_ctrl = false;
    for (size_t i = 0; i < len; i++) {
        uint8_t c = (uint8_t)raw[i];
        if (c == ' ' || c == '\v' || c == '\f') {
            has_space_ctrl = true;
            break;
        }
    }
    if (!has_tab) {
        return has_space_ctrl ? "record_fields_space_delimited" : "record_fields_missing_tabs";
    }
    return has_space_ctrl ? "record_fields_mixed_delimiters" : "record_fields_partial_tabs";
}

static bool extract_soa_serial(const char *rdata, size_t len, char *out, size_t out_cap) {
    size_t pos = 0;
    int tc = 0;
    const char *tok = NULL;
    size_t tlen = 0;
    while (pos < len) {
        while (pos < len && g_is_ws[(uint8_t)rdata[pos]]) pos++;
        if (pos >= len) break;
        size_t s = pos;
        while (pos < len && !g_is_ws[(uint8_t)rdata[pos]]) pos++;
        tc++;
        if (tc == 3) {
            tok = rdata + s;
            tlen = pos - s;
            break;
        }
    }
    if (tc < 3 || tlen == 0 || tlen >= out_cap) return false;
    size_t start = 0;
    if (tok[0] == '+' || tok[0] == '-') {
        if (tlen == 1) return false;
        if (tok[0] == '+') start = 1;
    }
    for (size_t i = (tok[0] == '+' || tok[0] == '-') ? 1 : 0; i < tlen; i++) {
        if (tok[i] < '0' || tok[i] > '9') return false;
    }
    size_t clen = tlen - start;
    memcpy(out, tok + start, clen);
    out[clen] = '\0';
    return true;
}

typedef struct {
    uint64_t hash;
    char *rdata;
    uint16_t rdata_len;
    char *target;
    uint16_t target_len;
    bool is_special;
} rdata_cache_entry_t;

typedef struct {
    rdata_cache_entry_t *slots;
    size_t count;
} rdata_cache_t;

static bool rdata_cache_init(rdata_cache_t *rc) {
    rc->slots = (rdata_cache_entry_t *)calloc(RDATA_CACHE_SLOTS, sizeof(rdata_cache_entry_t));
    rc->count = 0;
    return rc->slots != NULL;
}

static void rdata_cache_clear(rdata_cache_t *rc) {
    for (size_t i = 0; i < RDATA_CACHE_SLOTS; i++) {
        free(rc->slots[i].rdata);
        free(rc->slots[i].target);
        rc->slots[i].rdata = NULL;
        rc->slots[i].target = NULL;
        rc->slots[i].rdata_len = 0;
    }
    rc->count = 0;
}

static void rdata_cache_free(rdata_cache_t *rc) {
    if (rc->slots) {
        rdata_cache_clear(rc);
        free(rc->slots);
        rc->slots = NULL;
    }
}

static bool parse_single_name_rdata(const zone_shared_t *zs, rdata_cache_t *rc,
                                    const char *rdata, size_t rlen,
                                    char *target_out, size_t *tlen_out,
                                    bool *special_out, const char **err_code) {
    uint64_t h = fnv1a_64(rdata, rlen);
    size_t mask = RDATA_CACHE_SLOTS - 1;
    size_t idx = (size_t)h & mask;
    size_t probes = 0;
    while (rc->slots[idx].rdata != NULL && probes < 16) {
        if (rc->slots[idx].hash == h && rc->slots[idx].rdata_len == rlen &&
            memcmp(rc->slots[idx].rdata, rdata, rlen) == 0) {
            memcpy(target_out, rc->slots[idx].target, rc->slots[idx].target_len + 1);
            *tlen_out = rc->slots[idx].target_len;
            *special_out = rc->slots[idx].is_special;
            return true;
        }
        idx = (idx + 1) & mask;
        probes++;
    }

    /* Fast path: length <= 64, lowercase [a-z0-9_-] labels ending with single '.' */
    if (rlen >= 2 && rlen <= 64 && rdata[rlen - 1] == '.') {
        bool fast_ok = true;
        size_t stripped = rlen - 1;
        size_t ls = 0;
        for (size_t i = 0; i <= stripped; i++) {
            if (i == stripped || rdata[i] == '.') {
                if (i == ls) {
                    fast_ok = false;
                    break;
                }
                ls = i + 1;
            } else {
                uint8_t c = (uint8_t)rdata[i];
                if (!((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-')) {
                    fast_ok = false;
                    break;
                }
            }
        }
        if (fast_ok) {
            memcpy(target_out, rdata, stripped);
            target_out[stripped] = '\0';
            *tlen_out = stripped;
            *special_out = in_special_zone(zs, target_out, stripped);
            goto cache_insert;
        }
    }

    {
        const char *source = NULL;
        size_t slen = 0;
        if (memchr(rdata, '\\', rlen) == NULL) {
            size_t pos = 0;
            while (pos < rlen) {
                while (pos < rlen && g_is_ws[(uint8_t)rdata[pos]]) pos++;
                if (pos >= rlen) break;
                size_t s = pos;
                while (pos < rlen && !g_is_ws[(uint8_t)rdata[pos]]) pos++;
                if (source != NULL) {
                    *err_code = "ns_rdata_extra";
                    return false;
                }
                source = rdata + s;
                slen = pos - s;
            }
            if (source == NULL) {
                *err_code = "ns_target_empty";
                return false;
            }
        } else {
            const char *p = rdata;
            size_t plen = rlen;
            trim_ws(&p, &plen);
            if (plen == 0) {
                *err_code = "ns_target_empty";
                return false;
            }
            bool escaped = false;
            size_t i = 0;
            source = p;
            slen = plen;
            while (i < plen) {
                char c = p[i];
                if (escaped) {
                    if (i + 2 < plen &&
                        p[i] >= '0' && p[i] <= '9' &&
                        p[i + 1] >= '0' && p[i + 1] <= '9' &&
                        p[i + 2] >= '0' && p[i + 2] <= '9') {
                        i += 3;
                    } else {
                        i++;
                    }
                    escaped = false;
                    continue;
                }
                if (c == '\\') {
                    escaped = true;
                    i++;
                    continue;
                }
                if (g_is_ws[(uint8_t)c]) {
                    for (size_t k = i; k < plen; k++) {
                        if (!g_is_ws[(uint8_t)p[k]]) {
                            *err_code = "ns_rdata_extra";
                            return false;
                        }
                    }
                    slen = i;
                    break;
                }
                i++;
            }
            if (escaped) {
                *err_code = "ns_target_escape_dangling";
                return false;
            }
        }

        if (!normalize_name_fast(source, slen, target_out, tlen_out, NULL, err_code)) {
            return false;
        }
        if (*tlen_out == 0) {
            *err_code = "ns_target_root";
            return false;
        }
        *special_out = in_special_zone(zs, target_out, *tlen_out);
    }

cache_insert:
    if (rc->count >= RDATA_CACHE_SLOTS / 2) {
        rdata_cache_clear(rc);
    }
    idx = (size_t)h & mask;
    while (rc->slots[idx].rdata != NULL) {
        idx = (idx + 1) & mask;
    }
    rc->slots[idx].hash = h;
    rc->slots[idx].rdata = (char *)malloc(rlen + 1);
    rc->slots[idx].target = (char *)malloc(*tlen_out + 1);
    if (rc->slots[idx].rdata && rc->slots[idx].target) {
        memcpy(rc->slots[idx].rdata, rdata, rlen);
        rc->slots[idx].rdata[rlen] = '\0';
        rc->slots[idx].rdata_len = (uint16_t)rlen;
        memcpy(rc->slots[idx].target, target_out, *tlen_out + 1);
        rc->slots[idx].target_len = (uint16_t)*tlen_out;
        rc->slots[idx].is_special = *special_out;
        rc->count++;
    } else {
        free(rc->slots[idx].rdata);
        free(rc->slots[idx].target);
        rc->slots[idx].rdata = NULL;
        rc->slots[idx].target = NULL;
    }
    return true;
}

/* ---- Chunk processing & queue ---- */
typedef struct {
    uint64_t chunk_id;
    char *buf;
    size_t len;
    size_t cap;

    /* Per-chunk outputs & boundary metadata */
    char *out_buf;
    size_t out_len;
    char *deleg_buf;
    size_t deleg_len;

    uint64_t records;
    uint64_t delegated_names;
    uint64_t delegation_edges;
    uint64_t excluded_owners;
    uint64_t excluded_targets;

    bool has_ns_owners;
    char first_owner[1024];
    size_t first_owner_len;
    canon_key_t first_canon;
    char last_owner[1024];
    size_t last_owner_len;
    canon_key_t last_canon;
    bool plain_order_ok;
    bool canon_order_ok;

    uint32_t soa_count;
    bool first_record_is_soa;
    bool last_record_is_soa;
    bool saw_after_final_soa;

    const char *err_code;
} extract_chunk_t;

typedef struct {
    const zone_extract_config_t *cfg;
    const zone_shared_t *zs;
    bucket_sorter_t *sorter;

    extract_chunk_t **queue;
    size_t q_cap;
    size_t q_head;
    size_t q_tail;
    size_t q_count;

    extract_chunk_t **done_list;
    size_t done_cap;
    size_t done_count;

    bool eof;
    bool failed;
    const char *err_code;
    pthread_mutex_t mu;
    pthread_cond_t not_empty;
    pthread_cond_t not_full;
} extract_pool_t;

typedef struct {
    char *items[256];
    uint16_t lens[256];
    bool is_spec[256];
    size_t count;
    /* Overflow dynamic array if > 256 targets */
    char **dyn_items;
    uint16_t *dyn_lens;
    bool *dyn_spec;
    size_t dyn_cap;
} target_set_t;

static void ts_reset(target_set_t *ts) {
    for (size_t i = 0; i < ts->count; i++) {
        if (i < 256) {
            free(ts->items[i]);
            ts->items[i] = NULL;
        } else {
            free(ts->dyn_items[i - 256]);
            ts->dyn_items[i - 256] = NULL;
        }
    }
    ts->count = 0;
}

static void ts_free(target_set_t *ts) {
    ts_reset(ts);
    free(ts->dyn_items);
    free(ts->dyn_lens);
    free(ts->dyn_spec);
    memset(ts, 0, sizeof(*ts));
}

static bool ts_add(target_set_t *ts, const char *t, size_t tlen, bool is_spec, bool *added_new) {
    *added_new = false;
    for (size_t i = 0; i < ts->count; i++) {
        const char *ep = (i < 256) ? ts->items[i] : ts->dyn_items[i - 256];
        uint16_t el = (i < 256) ? ts->lens[i] : ts->dyn_lens[i - 256];
        if (el == tlen && memcmp(ep, t, tlen) == 0) {
            return true;
        }
    }
    char *dup = (char *)malloc(tlen + 1);
    if (!dup) return false;
    memcpy(dup, t, tlen);
    dup[tlen] = '\0';

    if (ts->count < 256) {
        ts->items[ts->count] = dup;
        ts->lens[ts->count] = (uint16_t)tlen;
        ts->is_spec[ts->count] = is_spec;
        ts->count++;
        *added_new = true;
        return true;
    }
    size_t di = ts->count - 256;
    if (di == ts->dyn_cap) {
        size_t ncap = ts->dyn_cap ? ts->dyn_cap * 2 : 256;
        char **ni = (char **)realloc(ts->dyn_items, ncap * sizeof(char *));
        uint16_t *nl = (uint16_t *)realloc(ts->dyn_lens, ncap * sizeof(uint16_t));
        bool *ns = (bool *)realloc(ts->dyn_spec, ncap * sizeof(bool));
        if (!ni || !nl || !ns) {
            if (ni) ts->dyn_items = ni;
            if (nl) ts->dyn_lens = nl;
            if (ns) ts->dyn_spec = ns;
            free(dup);
            return false;
        }
        ts->dyn_items = ni;
        ts->dyn_lens = nl;
        ts->dyn_spec = ns;
        ts->dyn_cap = ncap;
    }
    ts->dyn_items[di] = dup;
    ts->dyn_lens[di] = (uint16_t)tlen;
    ts->dyn_spec[di] = is_spec;
    ts->count++;
    *added_new = true;
    return true;
}

typedef struct {
    const char *f1; size_t l1;
    const char *f3; size_t l3;
    const char *f4; size_t l4;
    const char *f5; size_t l5;
} master_fields_t;

static bool split_master_fields(const char *line, size_t llen, bool relaxed, master_fields_t *out) {
    const char *end = line + llen;
    if (!relaxed) {
        const char *t1 = (const char *)memchr(line, '\t', llen);
        if (!t1) return false;
        out->f1 = line;
        out->l1 = (size_t)(t1 - line);

        const char *p = t1 + 1;
        while (p < end && *p == '\t') p++;
        const char *t2 = (const char *)memchr(p, '\t', (size_t)(end - p));
        if (!t2) return false;

        p = t2 + 1;
        while (p < end && *p == '\t') p++;
        const char *t3 = (const char *)memchr(p, '\t', (size_t)(end - p));
        if (!t3) return false;
        out->f3 = p;
        out->l3 = (size_t)(t3 - p);

        p = t3 + 1;
        while (p < end && *p == '\t') p++;
        const char *t4 = (const char *)memchr(p, '\t', (size_t)(end - p));
        if (!t4) return false;
        out->f4 = p;
        out->l4 = (size_t)(t4 - p);

        p = t4 + 1;
        while (p < end && *p == '\t') p++;
        out->f5 = p;
        out->l5 = (size_t)(end - p);
        return true;
    }

    /* Relaxed RFC 1035 whitespace delimiters (spaces or tabs between fields 1..4) */
    const char *p = line;
    while (p < end && (*p == ' ' || *p == '\t')) p++;
    out->f1 = p;
    while (p < end && *p != ' ' && *p != '\t') p++;
    out->l1 = (size_t)(p - out->f1);
    if (out->l1 == 0 || p >= end) return false;

    while (p < end && (*p == ' ' || *p == '\t')) p++;
    const char *f2 = p;
    while (p < end && *p != ' ' && *p != '\t') p++;
    if (p == f2 || p >= end) return false;

    while (p < end && (*p == ' ' || *p == '\t')) p++;
    out->f3 = p;
    while (p < end && *p != ' ' && *p != '\t') p++;
    out->l3 = (size_t)(p - out->f3);
    if (out->l3 == 0 || p >= end) return false;

    while (p < end && (*p == ' ' || *p == '\t')) p++;
    out->f4 = p;
    while (p < end && *p != ' ' && *p != '\t') p++;
    out->l4 = (size_t)(p - out->f4);
    if (out->l4 == 0 || p >= end) return false;

    while (p < end && (*p == ' ' || *p == '\t')) p++;
    out->f5 = p;
    out->l5 = (size_t)(end - p);
    return out->l5 > 0;
}

static bool append_line_buf(char **buf, size_t *used, size_t *cap, const char *s, size_t len) {
    if (*used + len + 1 > *cap) {
        size_t ncap = *cap ? *cap : 64u * 1024u;
        while (*used + len + 1 > ncap) {
            if (ncap > SIZE_MAX / 2) return false;
            ncap *= 2;
        }
        char *nb = (char *)realloc(*buf, ncap);
        if (!nb) return false;
        *buf = nb;
        *cap = ncap;
    }
    memcpy(*buf + *used, s, len);
    *used += len;
    (*buf)[(*used)++] = '\n';
    return true;
}

static bool process_chunk(const zone_extract_config_t *cfg, const zone_shared_t *zs,
                          extract_chunk_t *c, rdata_cache_t *rc,
                          bucket_sorter_t *sorter, bucket_stage_t *stage) {
    char *out_buf = NULL;
    size_t out_used = 0;
    size_t out_cap = 0;
    if (!cfg->sort_unique && !cfg->discard_handles) {
        out_cap = 256u * 1024u;
        out_buf = (char *)malloc(out_cap);
        if (!out_buf) {
            c->err_code = "oom";
            return false;
        }
    }
    char *deleg_buf = NULL;
    size_t deleg_used = 0;
    size_t deleg_cap = 0;
    bool want_deleg = (cfg->delegation_output_path && cfg->delegation_output_path[0] != '\0');
    if (want_deleg) {
        deleg_cap = 256u * 1024u;
        deleg_buf = (char *)malloc(deleg_cap);
        if (!deleg_buf) {
            free(out_buf);
            c->err_code = "oom";
            return false;
        }
    }

    char last_owner_raw[1024];
    size_t last_owner_raw_len = 0;
    bool has_last_owner_raw = false;
    char last_owner[1024];
    size_t last_owner_len = 0;

    bool has_cur_owner = false;
    char cur_owner[1024];
    size_t cur_owner_len = 0;
    target_set_t targets;
    memset(&targets, 0, sizeof(targets));
    size_t cur_targets_special = 0;

    bool has_prev_ns = false;
    char prev_ns_owner[1024];
    size_t prev_ns_len = 0;
    canon_key_t prev_canon;
    memset(&prev_canon, 0, sizeof(prev_canon));
    c->plain_order_ok = true;
    c->canon_order_ok = true;

    bool local_saw_final_soa = false;

    const char *p = c->buf;
    const char *end = c->buf + c->len;
    while (p < end) {
        const char *nl = (const char *)memchr(p, '\n', (size_t)(end - p));
        const char *line_end = nl ? nl : end;
        size_t llen = (size_t)(line_end - p);
        const char *line = p;
        p = nl ? (nl + 1) : end;

        /* Split into tabs: need at least 5 fields */
        master_fields_t mf;
        if (!split_master_fields(line, llen, cfg->relaxed, &mf)) {
            size_t rlen = llen;
            if (rlen > 0 && line[rlen - 1] == '\r') rlen--;
            const char *rc_code = (rlen == 0) ? "record_blank" : classify_record_fields(line, rlen);
            if (cfg->relaxed && (strcmp(rc_code, "record_blank") == 0 ||
                                 strcmp(rc_code, "record_fields_comment") == 0 ||
                                 strcmp(rc_code, "record_fields_directive") == 0)) {
                continue;
            }
            c->err_code = rc_code;
            ts_free(&targets);
            free(out_buf);
            free(deleg_buf);
            return false;
        }

        const char *owner_raw = mf.f1;
        size_t owner_raw_len = mf.l1;
        const char *rrclass = mf.f3;
        size_t rrclass_len = mf.l3;
        const char *rrtype = mf.f4;
        size_t rrtype_len = mf.l4;
        const char *rdata = mf.f5;
        size_t rdata_len = mf.l5;
        if (rdata_len > 0 && rdata[rdata_len - 1] == '\r') rdata_len--;

        c->records++;
        if (local_saw_final_soa) {
            c->saw_after_final_soa = true;
            c->err_code = "after_final_soa";
            ts_free(&targets);
            free(out_buf);
            free(deleg_buf);
            return false;
        }

        bool is_in = (rrclass_len == 2 &&
                      (rrclass[0] == 'I' || rrclass[0] == 'i') &&
                      (rrclass[1] == 'N' || rrclass[1] == 'n'));
        bool is_ns = (rrtype_len == 2 &&
                      (rrtype[0] == 'N' || rrtype[0] == 'n') &&
                      (rrtype[1] == 'S' || rrtype[1] == 's'));
        bool is_soa = (rrtype_len == 3 &&
                       (rrtype[0] == 'S' || rrtype[0] == 's') &&
                       (rrtype[1] == 'O' || rrtype[1] == 'o') &&
                       (rrtype[2] == 'A' || rrtype[2] == 'a'));

        if (!is_soa && (!is_in || !is_ns)) {
            c->last_record_is_soa = false;
            continue;
        }

        char owner[1024];
        size_t owner_len = 0;
        if (has_last_owner_raw && owner_raw_len == last_owner_raw_len &&
            memcmp(owner_raw, last_owner_raw, owner_raw_len) == 0) {
            memcpy(owner, last_owner, last_owner_len + 1);
            owner_len = last_owner_len;
        } else if (zs->apex_dot_len > 0 && owner_raw_len > zs->apex_dot_len &&
                   owner_raw_len <= zs->apex_pfx_max &&
                   memcmp(owner_raw + owner_raw_len - zs->apex_dot_len, zs->apex_dot, zs->apex_dot_len) == 0) {
            size_t plen = owner_raw_len - zs->apex_dot_len;
            bool lower_fast = true;
            for (size_t k = 0; k < plen; k++) {
                uint8_t ch = (uint8_t)owner_raw[k];
                if (!((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-')) {
                    lower_fast = false;
                    break;
                }
            }
            if (lower_fast) {
                memcpy(owner, owner_raw, plen);
                owner[plen] = '.';
                memcpy(owner + plen + 1, zs->apex, zs->apex_len + 1);
                owner_len = plen + 1 + zs->apex_len;
            } else {
                if (!normalize_name_fast(owner_raw, owner_raw_len, owner, &owner_len, NULL, &c->err_code)) {
                    ts_free(&targets);
                    free(out_buf);
                    free(deleg_buf);
                    return false;
                }
            }
            if (owner_raw_len < sizeof(last_owner_raw)) {
                memcpy(last_owner_raw, owner_raw, owner_raw_len);
                last_owner_raw_len = owner_raw_len;
                memcpy(last_owner, owner, owner_len + 1);
                last_owner_len = owner_len;
                has_last_owner_raw = true;
            }
        } else {
            if (!normalize_name_fast(owner_raw, owner_raw_len, owner, &owner_len, NULL, &c->err_code)) {
                ts_free(&targets);
                free(out_buf);
                free(deleg_buf);
                return false;
            }
            if (owner_raw_len < sizeof(last_owner_raw)) {
                memcpy(last_owner_raw, owner_raw, owner_raw_len);
                last_owner_raw_len = owner_raw_len;
                memcpy(last_owner, owner, owner_len + 1);
                last_owner_len = owner_len;
                has_last_owner_raw = true;
            }
        }

        if (is_soa) {
            if (!is_in || owner_len != zs->apex_len || memcmp(owner, zs->apex, zs->apex_len) != 0) {
                c->err_code = "soa_owner_class";
                ts_free(&targets);
                free(out_buf);
                free(deleg_buf);
                return false;
            }
            char ser[64];
            if (!extract_soa_serial(rdata, rdata_len, ser, sizeof(ser))) {
                c->err_code = "soa_serial_invalid";
                ts_free(&targets);
                free(out_buf);
                free(deleg_buf);
                return false;
            }
            if (strcmp(ser, zs->first_soa_serial) != 0) {
                c->err_code = "soa_serial_mismatch";
                ts_free(&targets);
                free(out_buf);
                free(deleg_buf);
                return false;
            }
            if (c->records == 1) c->first_record_is_soa = true;
            c->soa_count++;
            c->last_record_is_soa = true;
            /* Flush current owner before final SOA */
            if (has_cur_owner && targets.count > 0) {
                goto flush_before_soa;
            }
            local_saw_final_soa = true;
            continue;

        flush_before_soa:
            local_saw_final_soa = true;
            goto do_flush_owner_soa;
        }

        c->last_record_is_soa = false;
        if (owner_len == zs->apex_len && memcmp(owner, zs->apex, zs->apex_len) == 0) {
            continue;
        }

        if (!has_cur_owner || cur_owner_len != owner_len || memcmp(cur_owner, owner, owner_len) != 0) {
            if (owner_len <= zs->apex_sfx_len ||
                memcmp(owner + owner_len - zs->apex_sfx_len, zs->apex_suffix, zs->apex_sfx_len) != 0) {
                c->err_code = "ns_owner_outside_apex";
                ts_free(&targets);
                free(out_buf);
                free(deleg_buf);
                return false;
            }

            canon_key_t cur_canon;
            char dummy_norm[1024];
            size_t dummy_len = 0;
            if (c->canon_order_ok) {
                if (!normalize_name_fast(owner_raw, owner_raw_len, dummy_norm, &dummy_len, &cur_canon, &c->err_code)) {
                    ts_free(&targets);
                    free(out_buf);
                    free(deleg_buf);
                    return false;
                }
            }

            if (has_prev_ns) {
                size_t ml = owner_len < prev_ns_len ? owner_len : prev_ns_len;
                int pcmp = memcmp(owner, prev_ns_owner, ml);
                if (pcmp < 0 || (pcmp == 0 && owner_len < prev_ns_len)) {
                    c->plain_order_ok = false;
                }
                if (c->canon_order_ok && canon_lt(&cur_canon, &prev_canon)) {
                    c->canon_order_ok = false;
                }
                if (!c->plain_order_ok && !c->canon_order_ok) {
                    c->err_code = "ns_owner_order";
                    ts_free(&targets);
                    free(out_buf);
                    free(deleg_buf);
                    return false;
                }
            } else {
                c->has_ns_owners = true;
                memcpy(c->first_owner, owner, owner_len + 1);
                c->first_owner_len = owner_len;
                if (c->canon_order_ok) c->first_canon = cur_canon;
            }

            if (has_cur_owner && targets.count > 0) {
            do_flush_owner_soa:
                {
                    if (want_deleg && cur_owner_len > zs->apex_sfx_len) {
                        size_t dlen = cur_owner_len - zs->apex_sfx_len;
                        if (!append_line_buf(&deleg_buf, &deleg_used, &deleg_cap, cur_owner, dlen)) {
                            c->err_code = "oom";
                            ts_free(&targets);
                            free(out_buf);
                            free(deleg_buf);
                            return false;
                        }
                    }
                    size_t excl = 0;
                    if (zs->has_special && (zs->apex_is_special || cur_targets_special > 0)) {
                        if (zs->apex_is_special && in_special_zone(zs, cur_owner, cur_owner_len)) {
                            c->excluded_owners++;
                            goto owner_flushed;
                        }
                        excl = cur_targets_special;
                        if (excl == targets.count) {
                            c->excluded_targets += excl;
                            goto owner_flushed;
                        }
                        c->excluded_targets += excl;
                    }
                    uint64_t retained = targets.count - excl;
                    c->delegated_names++;
                    c->delegation_edges += retained;
                    if (!cfg->discard_handles && cur_owner_len > zs->apex_sfx_len) {
                        size_t hlen = cur_owner_len - zs->apex_sfx_len;
                        if (cfg->sort_unique) {
                            if (!bucket_stage_push(stage, cur_owner, (uint16_t)hlen)) {
                                c->err_code = "oom";
                                ts_free(&targets);
                                free(out_buf);
                                free(deleg_buf);
                                return false;
                            }
                        } else {
                            if (!append_line_buf(&out_buf, &out_used, &out_cap, cur_owner, hlen)) {
                                c->err_code = "oom";
                                ts_free(&targets);
                                free(out_buf);
                                free(deleg_buf);
                                return false;
                            }
                        }
                    }
                }
            owner_flushed:
                ts_reset(&targets);
                cur_targets_special = 0;
                has_cur_owner = false;
                if (local_saw_final_soa) continue;
            }

            has_cur_owner = true;
            memcpy(cur_owner, owner, owner_len + 1);
            cur_owner_len = owner_len;
            has_prev_ns = true;
            memcpy(prev_ns_owner, owner, owner_len + 1);
            prev_ns_len = owner_len;
            if (c->canon_order_ok) prev_canon = cur_canon;
        }

        char target[1024];
        size_t tlen = 0;
        bool tspec = false;
        if (!parse_single_name_rdata(zs, rc, rdata, rdata_len, target, &tlen, &tspec, &c->err_code)) {
            ts_free(&targets);
            free(out_buf);
            free(deleg_buf);
            return false;
        }
        bool added_new = false;
        if (!ts_add(&targets, target, tlen, tspec, &added_new)) {
            c->err_code = "oom";
            ts_free(&targets);
            free(out_buf);
            free(deleg_buf);
            return false;
        }
        if (added_new && tspec) cur_targets_special++;
    }

    if (has_cur_owner && targets.count > 0) {
        if (want_deleg && cur_owner_len > zs->apex_sfx_len) {
            size_t dlen = cur_owner_len - zs->apex_sfx_len;
            if (!append_line_buf(&deleg_buf, &deleg_used, &deleg_cap, cur_owner, dlen)) {
                c->err_code = "oom";
                ts_free(&targets);
                free(out_buf);
                free(deleg_buf);
                return false;
            }
        }
        size_t excl = 0;
        if (zs->has_special && (zs->apex_is_special || cur_targets_special > 0)) {
            if (zs->apex_is_special && in_special_zone(zs, cur_owner, cur_owner_len)) {
                c->excluded_owners++;
                goto final_flushed;
            }
            excl = cur_targets_special;
            if (excl == targets.count) {
                c->excluded_targets += excl;
                goto final_flushed;
            }
            c->excluded_targets += excl;
        }
        uint64_t retained = targets.count - excl;
        c->delegated_names++;
        c->delegation_edges += retained;
        if (!cfg->discard_handles && cur_owner_len > zs->apex_sfx_len) {
            size_t hlen = cur_owner_len - zs->apex_sfx_len;
            if (cfg->sort_unique) {
                if (!bucket_stage_push(stage, cur_owner, (uint16_t)hlen)) {
                    c->err_code = "oom";
                    ts_free(&targets);
                    free(out_buf);
                    free(deleg_buf);
                    return false;
                }
            } else {
                if (!append_line_buf(&out_buf, &out_used, &out_cap, cur_owner, hlen)) {
                    c->err_code = "oom";
                    ts_free(&targets);
                    free(out_buf);
                    free(deleg_buf);
                    return false;
                }
            }
        }
    }

final_flushed:
    if (c->has_ns_owners) {
        memcpy(c->last_owner, prev_ns_owner, prev_ns_len + 1);
        c->last_owner_len = prev_ns_len;
        if (c->canon_order_ok) c->last_canon = prev_canon;
    }

    if (cfg->sort_unique && !cfg->discard_handles && stage->count > 0) {
        if (!bucket_sorter_flush_stage(sorter, stage)) {
            c->err_code = "oom";
            ts_free(&targets);
            free(out_buf);
            free(deleg_buf);
            return false;
        }
    }

    ts_free(&targets);
    c->out_buf = out_buf;
    c->out_len = out_used;
    c->deleg_buf = deleg_buf;
    c->deleg_len = deleg_used;
    return true;
}

static void *extract_worker_main(void *arg) {
    extract_pool_t *pool = (extract_pool_t *)arg;
    rdata_cache_t rc;
    bucket_stage_t stage;
    if (!rdata_cache_init(&rc) || !bucket_stage_init(&stage, 16384, 512 * 1024)) {
        rdata_cache_free(&rc);
        bucket_stage_free(&stage);
        pthread_mutex_lock(&pool->mu);
        pool->failed = true;
        pool->err_code = "oom";
        pthread_cond_broadcast(&pool->not_full);
        pthread_mutex_unlock(&pool->mu);
        return NULL;
    }

    for (;;) {
        pthread_mutex_lock(&pool->mu);
        while (pool->q_count == 0 && !pool->eof && !pool->failed) {
            pthread_cond_wait(&pool->not_empty, &pool->mu);
        }
        if (pool->failed || (pool->q_count == 0 && pool->eof)) {
            pthread_mutex_unlock(&pool->mu);
            break;
        }
        extract_chunk_t *c = pool->queue[pool->q_head];
        pool->q_head = (pool->q_head + 1) % pool->q_cap;
        pool->q_count--;
        pthread_cond_signal(&pool->not_full);
        pthread_mutex_unlock(&pool->mu);

        bool ok = process_chunk(pool->cfg, pool->zs, c, &rc, pool->sorter, &stage);
        free(c->buf);
        c->buf = NULL;

        pthread_mutex_lock(&pool->mu);
        if (!ok) {
            pool->failed = true;
            if (!pool->err_code) pool->err_code = c->err_code ? c->err_code : "extract_failed";
            free(c->out_buf);
            c->out_buf = NULL;
            free(c->deleg_buf);
            c->deleg_buf = NULL;
            free(c);
            pthread_cond_broadcast(&pool->not_empty);
            pthread_cond_broadcast(&pool->not_full);
            pthread_mutex_unlock(&pool->mu);
            break;
        }
        if (pool->done_count == pool->done_cap) {
            size_t ncap = pool->done_cap ? pool->done_cap * 2 : 64;
            extract_chunk_t **nl = (extract_chunk_t **)realloc(pool->done_list, ncap * sizeof(extract_chunk_t *));
            if (!nl) {
                pool->failed = true;
                pool->err_code = "oom";
                free(c->out_buf);
                c->out_buf = NULL;
                free(c->deleg_buf);
                c->deleg_buf = NULL;
                free(c);
                pthread_cond_broadcast(&pool->not_full);
                pthread_mutex_unlock(&pool->mu);
                break;
            }
            pool->done_list = nl;
            pool->done_cap = ncap;
        }
        pool->done_list[pool->done_count++] = c;
        pthread_mutex_unlock(&pool->mu);
    }

    rdata_cache_free(&rc);
    bucket_stage_free(&stage);
    return NULL;
}

/* ---- Input stream abstraction (plain fd or gzip via zlib) ---- */
typedef struct {
    bool is_gz;
    bool is_z_stream;
    int fd;
    bool close_fd;
    gzFile gz;
    z_stream zst;
    uint8_t inbuf[262144];
    size_t in_pos;
    size_t in_len;
    bool fd_eof;
    uint8_t prebuf[2];
    size_t pre_pos;
    size_t pre_len;
    bool eof;
    bool err;
} zstream_t;

static bool zstream_open(zstream_t *zs, const char *path) {
    memset(zs, 0, sizeof(*zs));
    if (!path || strcmp(path, "-") == 0) {
        zs->fd = STDIN_FILENO;
        zs->close_fd = false;
    } else {
        zs->fd = open(path, O_RDONLY);
        if (zs->fd < 0) return false;
        zs->close_fd = true;
    }
    /* Peek first 2 bytes to detect gzip magic 1f 8b */
    ssize_t n = 0;
    while (n < 2) {
        ssize_t r = read(zs->fd, zs->prebuf + n, (size_t)(2 - n));
        if (r < 0) {
            if (errno == EINTR) continue;
            if (zs->close_fd) close(zs->fd);
            return false;
        }
        if (r == 0) break;
        n += r;
    }
    zs->pre_len = (size_t)n;
    if (n == 2 && zs->prebuf[0] == 0x1f && zs->prebuf[1] == 0x8b) {
        if (zs->close_fd || lseek(zs->fd, 0, SEEK_SET) == 0) {
            lseek(zs->fd, 0, SEEK_SET);
            zs->gz = gzdopen(zs->fd, "rb");
            if (!zs->gz) {
                if (zs->close_fd) close(zs->fd);
                return false;
            }
            zs->is_gz = true;
            zs->close_fd = false; /* gzclose closes fd */
            gzbuffer(zs->gz, 1024u * 1024u);
            zs->pre_pos = zs->pre_len;
        } else {
            /* Non-seekable gzip stream on stdin: use zlib z_stream starting from prebuf */
            zs->zst.zalloc = Z_NULL;
            zs->zst.zfree = Z_NULL;
            zs->zst.opaque = Z_NULL;
            if (inflateInit2(&zs->zst, 16 + MAX_WBITS) != Z_OK) {
                return false;
            }
            memcpy(zs->inbuf, zs->prebuf, 2);
            zs->in_pos = 0;
            zs->in_len = 2;
            zs->pre_pos = zs->pre_len;
            zs->is_z_stream = true;
        }
    }
    return true;
}

static ssize_t zstream_read(zstream_t *zs, char *buf, size_t cap) {
    if (zs->eof || zs->err) return 0;
    size_t copied = 0;
    if (!zs->is_gz && !zs->is_z_stream && zs->pre_pos < zs->pre_len) {
        size_t avail = zs->pre_len - zs->pre_pos;
        size_t take = avail < cap ? avail : cap;
        memcpy(buf, zs->prebuf + zs->pre_pos, take);
        zs->pre_pos += take;
        copied += take;
        if (copied == cap) return (ssize_t)copied;
    }

    if (zs->is_gz) {
        int r = gzread(zs->gz, buf + copied, (unsigned int)(cap - copied));
        if (r < 0) {
            zs->err = true;
            return -1;
        }
        if (r == 0) {
            int errnum = Z_OK;
            gzerror(zs->gz, &errnum);
            if (errnum != Z_OK && errnum != Z_STREAM_END) {
                zs->err = true;
                return -1;
            }
            zs->eof = true;
        }
        return (ssize_t)(copied + (size_t)r);
    }

    if (zs->is_z_stream) {
        zs->zst.next_out = (Bytef *)(buf + copied);
        zs->zst.avail_out = (uInt)(cap - copied);
        while (zs->zst.avail_out > 0 && !zs->eof) {
            if (zs->in_pos >= zs->in_len && !zs->fd_eof) {
                ssize_t r = read(zs->fd, zs->inbuf, sizeof(zs->inbuf));
                if (r < 0) {
                    if (errno == EINTR) continue;
                    zs->err = true;
                    return -1;
                }
                if (r == 0) zs->fd_eof = true;
                zs->in_pos = 0;
                zs->in_len = (size_t)r;
            }
            if (zs->in_pos >= zs->in_len && zs->fd_eof) {
                zs->err = true;
                return -1;
            }
            zs->zst.next_in = zs->inbuf + zs->in_pos;
            zs->zst.avail_in = (uInt)(zs->in_len - zs->in_pos);
            int rc = inflate(&zs->zst, Z_NO_FLUSH);
            zs->in_pos = zs->in_len - zs->zst.avail_in;
            if (rc == Z_STREAM_END) {
                if (inflateReset(&zs->zst) != Z_OK) {
                    zs->err = true;
                    return -1;
                }
                /* Handle trailing EOF or concatenated gzip members */
                if (zs->in_pos >= zs->in_len && !zs->fd_eof) {
                    ssize_t r = read(zs->fd, zs->inbuf, sizeof(zs->inbuf));
                    if (r < 0 && errno != EINTR) {
                        zs->err = true;
                        return -1;
                    }
                    if (r == 0) {
                        zs->fd_eof = true;
                        zs->eof = true;
                    } else if (r > 0) {
                        zs->in_pos = 0;
                        zs->in_len = (size_t)r;
                    }
                } else if (zs->in_pos >= zs->in_len && zs->fd_eof) {
                    zs->eof = true;
                }
            } else if (rc != Z_OK && rc != Z_BUF_ERROR) {
                zs->err = true;
                return -1;
            }
        }
        return (ssize_t)(cap - zs->zst.avail_out);
    }

    for (;;) {
        ssize_t r = read(zs->fd, buf + copied, cap - copied);
        if (r < 0) {
            if (errno == EINTR) continue;
            zs->err = true;
            return -1;
        }
        if (r == 0) zs->eof = true;
        return (ssize_t)(copied + (size_t)r);
    }
}

static void zstream_close(zstream_t *zs) {
    if (zs->is_gz && zs->gz) {
        gzclose(zs->gz);
    } else if (zs->is_z_stream) {
        inflateEnd(&zs->zst);
    } else if (zs->close_fd && zs->fd >= 0) {
        close(zs->fd);
    }
    memset(zs, 0, sizeof(*zs));
}

static int cmp_chunks_by_id(const void *pa, const void *pb) {
    const extract_chunk_t *a = *(const extract_chunk_t *const *)pa;
    const extract_chunk_t *b = *(const extract_chunk_t *const *)pb;
    if (a->chunk_id < b->chunk_id) return -1;
    if (a->chunk_id > b->chunk_id) return 1;
    return 0;
}

static void write_fail_code(const zone_extract_config_t *cfg, const char *code) {
    if (cfg->error_file && cfg->error_file[0] != '\0') {
        FILE *fp = fopen(cfg->error_file, "w");
        if (fp) {
            fprintf(fp, "%s\n", code);
            fclose(fp);
        }
    } else {
        fprintf(stderr, "TOKENDB_REASON:%s\n", code);
    }
}

void zone_extract_config_init(zone_extract_config_t *cfg) {
    memset(cfg, 0, sizeof(*cfg));
    cfg->workers = 8;
    cfg->memory_budget_bytes = 2048ULL * 1024ULL * 1024ULL;
    cfg->sort_unique = false;
    cfg->discard_handles = false;
}

static bool extract_single_file(const zone_extract_config_t *cfg, const char *path,
                                const zone_shared_t *zs_tmpl, bucket_sorter_t *sorter,
                                FILE *unsorted_out_fp, FILE *deleg_out_fp, zone_extract_stats_t *file_stats) {
    zone_shared_t zs = *zs_tmpl;
    memset(file_stats, 0, sizeof(*file_stats));

    zstream_t zf;
    if (!zstream_open(&zf, path)) {
        write_fail_code(cfg, "zone_io");
        return false;
    }

    size_t rbuf_cap = EXTRACT_CHUNK_BYTES + 1024u * 1024u;
    char *rbuf = (char *)malloc(rbuf_cap);
    if (!rbuf) {
        zstream_close(&zf);
        write_fail_code(cfg, "oom");
        return false;
    }
    size_t rbuf_len = 0;

    /* Read until we have at least the first full line to initialize apex / SOA */
    for (;;) {
        if (memchr(rbuf, '\n', rbuf_len) != NULL) break;
        if (rbuf_len == rbuf_cap) {
            rbuf_cap *= 2;
            char *nb = (char *)realloc(rbuf, rbuf_cap);
            if (!nb) {
                free(rbuf);
                zstream_close(&zf);
                write_fail_code(cfg, "oom");
                return false;
            }
            rbuf = nb;
        }
        ssize_t r = zstream_read(&zf, rbuf + rbuf_len, rbuf_cap - rbuf_len);
        if (r < 0) {
            free(rbuf);
            zstream_close(&zf);
            write_fail_code(cfg, "corrupt_gzip");
            return false;
        }
        if (r == 0) break;
        rbuf_len += (size_t)r;
    }

    if (rbuf_len == 0) {
        free(rbuf);
        zstream_close(&zf);
        write_fail_code(cfg, "zone_empty");
        return false;
    }

    /* Inspect first line to determine apex & first SOA serial */
    const char *err_code = NULL;
    const char *first_nl = (const char *)memchr(rbuf, '\n', rbuf_len);
    size_t flen = first_nl ? (size_t)(first_nl - rbuf) : rbuf_len;
    master_fields_t mf1;
    if (!split_master_fields(rbuf, flen, cfg->relaxed, &mf1)) {
        size_t rl = flen;
        if (rl > 0 && rbuf[rl - 1] == '\r') rl--;
        err_code = (rl == 0) ? "record_blank" : classify_record_fields(rbuf, rl);
        free(rbuf);
        zstream_close(&zf);
        write_fail_code(cfg, err_code);
        return false;
    }

    size_t owner1_len = mf1.l1;
    const char *rrclass1 = mf1.f3;
    size_t rrclass1_len = mf1.l3;
    const char *rrtype1 = mf1.f4;
    size_t rrtype1_len = mf1.l4;
    const char *rdata1 = mf1.f5;
    size_t rdata1_len = mf1.l5;
    if (rdata1_len > 0 && rdata1[rdata1_len - 1] == '\r') rdata1_len--;

    bool is_in1 = (rrclass1_len == 2 && (rrclass1[0] == 'I' || rrclass1[0] == 'i') &&
                   (rrclass1[1] == 'N' || rrclass1[1] == 'n'));
    bool is_soa1 = (rrtype1_len == 3 && (rrtype1[0] == 'S' || rrtype1[0] == 's') &&
                    (rrtype1[1] == 'O' || rrtype1[1] == 'o') &&
                    (rrtype1[2] == 'A' || rrtype1[2] == 'a'));

    if (is_in1 && is_soa1) {
        if (!normalize_name_fast(rbuf, owner1_len, zs.apex, &zs.apex_len, NULL, &err_code)) {
            free(rbuf);
            zstream_close(&zf);
            write_fail_code(cfg, err_code);
            return false;
        }
        if (!extract_soa_serial(rdata1, rdata1_len, zs.first_soa_serial, sizeof(zs.first_soa_serial))) {
            free(rbuf);
            zstream_close(&zf);
            write_fail_code(cfg, "soa_serial_invalid");
            return false;
        }
    } else if (cfg->expected_apex && cfg->expected_apex[0] != '\0') {
        if (!normalize_name_fast(cfg->expected_apex, strlen(cfg->expected_apex),
                                 zs.apex, &zs.apex_len, NULL, &err_code)) {
            free(rbuf);
            zstream_close(&zf);
            write_fail_code(cfg, err_code);
            return false;
        }
        strcpy(zs.first_soa_serial, "NA");
    } else {
        free(rbuf);
        zstream_close(&zf);
        write_fail_code(cfg, "apex_hint_missing");
        return false;
    }

    snprintf(zs.apex_suffix, sizeof(zs.apex_suffix), ".%s", zs.apex);
    zs.apex_sfx_len = zs.apex_len + 1;
    if (memchr(zs.apex, '\\', zs.apex_len) == NULL) {
        snprintf(zs.apex_dot, sizeof(zs.apex_dot), ".%s.", zs.apex);
        zs.apex_dot_len = zs.apex_sfx_len + 1;
        size_t rmax = (253 > zs.apex_sfx_len) ? (253 - zs.apex_sfx_len) : 0;
        if (rmax > 63) rmax = 63;
        zs.apex_pfx_max = rmax + zs.apex_dot_len;
    }
    if (zs.has_special) {
        if (zs.special_has_root) {
            zs.apex_is_special = true;
        } else {
            const char *tld = zs.apex;
            size_t tlen = zs.apex_len;
            for (size_t i = zs.apex_len; i > 0; i--) {
                if (zs.apex[i - 1] == '.') {
                    tld = zs.apex + i;
                    tlen = zs.apex_len - i;
                    break;
                }
            }
            zs.apex_is_special = str_set_contains(&zs.special_tlds, tld, tlen);
        }
    }

    uint32_t workers = cfg->workers ? cfg->workers : 1;
    extract_pool_t pool;
    memset(&pool, 0, sizeof(pool));
    pool.cfg = cfg;
    pool.zs = &zs;
    pool.sorter = sorter;
    pool.q_cap = workers * 2 + 2;
    pool.queue = (extract_chunk_t **)calloc(pool.q_cap, sizeof(extract_chunk_t *));
    pthread_mutex_init(&pool.mu, NULL);
    pthread_cond_init(&pool.not_empty, NULL);
    pthread_cond_init(&pool.not_full, NULL);

    pthread_t *threads = (pthread_t *)calloc(workers, sizeof(pthread_t));
    uint32_t spawned = 0;
    for (uint32_t i = 0; i < workers; i++) {
        if (pthread_create(&threads[i], NULL, extract_worker_main, &pool) != 0) {
            pthread_mutex_lock(&pool.mu);
            pool.failed = true;
            pool.err_code = "thread_create";
            pthread_mutex_unlock(&pool.mu);
            break;
        }
        spawned++;
    }

    /* Skip first SOA line if we already parsed it above, OR pass whole buffer starting from line 2 if SOA1 */
    size_t pos_offset = 0;
    uint32_t init_soa_count = 0;
    if (is_in1 && is_soa1) {
        init_soa_count = 1;
        file_stats->records = 1;
        if (first_nl) {
            pos_offset = (size_t)(first_nl + 1 - rbuf);
            if (pos_offset > 0 && pos_offset < rbuf_len) {
                memmove(rbuf, rbuf + pos_offset, rbuf_len - pos_offset);
                rbuf_len -= pos_offset;
            } else {
                rbuf_len = 0;
            }
        } else {
            rbuf_len = 0;
        }
    }

    uint64_t next_chunk_id = 0;
    for (;;) {
        while (rbuf_len < EXTRACT_CHUNK_BYTES && !zf.eof) {
            if (rbuf_cap - rbuf_len < 65536) {
                rbuf_cap *= 2;
                char *nb = (char *)realloc(rbuf, rbuf_cap);
                if (!nb) {
                    pthread_mutex_lock(&pool.mu);
                    pool.failed = true;
                    pool.err_code = "oom";
                    pthread_mutex_unlock(&pool.mu);
                    break;
                }
                rbuf = nb;
            }
            ssize_t r = zstream_read(&zf, rbuf + rbuf_len, rbuf_cap - rbuf_len);
            if (r < 0) {
                pthread_mutex_lock(&pool.mu);
                pool.failed = true;
                pool.err_code = "corrupt_gzip";
                pthread_mutex_unlock(&pool.mu);
                break;
            }
            if (r == 0) break;
            rbuf_len += (size_t)r;
        }

        if (pool.failed || rbuf_len == 0) break;

        size_t cut = rbuf_len;
        if (!zf.eof) {
            /* Find last newline inside EXTRACT_CHUNK_BYTES (or rbuf_len) */
            const char *last_nl = NULL;
            for (size_t i = rbuf_len; i > 0; i--) {
                if (rbuf[i - 1] == '\n') {
                    last_nl = rbuf + (i - 1);
                    break;
                }
            }
            if (!last_nl) {
                /* Single line longer than buffer: keep reading until '\n' or EOF */
                continue;
            }
            cut = (size_t)(last_nl + 1 - rbuf);

            /* Extend chunk boundary so we don't split consecutive records of the same owner! */
            /* Find owner_raw of the last line ending at `cut` */
            size_t last_ls = cut - 1;
            while (last_ls > 0 && rbuf[last_ls - 1] != '\n') last_ls--;
            size_t last_llen = (cut - 1) - last_ls;
            size_t last_olen = 0;
            while (last_olen < last_llen && rbuf[last_ls + last_olen] != '\t' &&
                   (!cfg->relaxed || rbuf[last_ls + last_olen] != ' ')) {
                last_olen++;
            }
            if (last_olen < last_llen) {
                for (;;) {
                    /* Look at next line starting at `cut` */
                    const char *next_nl = (const char *)memchr(rbuf + cut, '\n', rbuf_len - cut);
                    while (!next_nl && !zf.eof) {
                        if (rbuf_cap - rbuf_len < 65536) {
                            rbuf_cap *= 2;
                            char *nb = (char *)realloc(rbuf, rbuf_cap);
                            if (!nb) break;
                            rbuf = nb;
                        }
                        ssize_t r = zstream_read(&zf, rbuf + rbuf_len, rbuf_cap - rbuf_len);
                        if (r <= 0) break;
                        rbuf_len += (size_t)r;
                        next_nl = (const char *)memchr(rbuf + cut, '\n', rbuf_len - cut);
                    }
                    size_t next_end = next_nl ? (size_t)(next_nl + 1 - rbuf) : rbuf_len;
                    if (next_end <= cut) break;
                    size_t next_llen = next_end - cut;
                    size_t nolen = 0;
                    while (nolen < next_llen && rbuf[cut + nolen] != '\t' &&
                           (!cfg->relaxed || rbuf[cut + nolen] != ' ')) {
                        nolen++;
                    }
                    if (nolen < next_llen && nolen == last_olen &&
                        memcmp(rbuf + last_ls, rbuf + cut, nolen) == 0 &&
                        (next_end < EXTRACT_CHUNK_BYTES * 4)) {
                        cut = next_end;
                    } else {
                        break;
                    }
                }
            }
        }

        extract_chunk_t *c = (extract_chunk_t *)calloc(1, sizeof(extract_chunk_t));
        if (!c) {
            pthread_mutex_lock(&pool.mu);
            pool.failed = true;
            pool.err_code = "oom";
            pthread_mutex_unlock(&pool.mu);
            break;
        }
        c->chunk_id = next_chunk_id++;
        c->len = cut;
        c->buf = (char *)malloc(cut);
        if (!c->buf) {
            free(c);
            pthread_mutex_lock(&pool.mu);
            pool.failed = true;
            pool.err_code = "oom";
            pthread_mutex_unlock(&pool.mu);
            break;
        }
        memcpy(c->buf, rbuf, cut);

        size_t rem = rbuf_len - cut;
        if (rem > 0) memmove(rbuf, rbuf + cut, rem);
        rbuf_len = rem;

        pthread_mutex_lock(&pool.mu);
        while (pool.q_count == pool.q_cap && !pool.failed) {
            pthread_cond_wait(&pool.not_full, &pool.mu);
        }
        if (pool.failed) {
            pthread_mutex_unlock(&pool.mu);
            free(c->buf);
            free(c);
            break;
        }
        pool.queue[pool.q_tail] = c;
        pool.q_tail = (pool.q_tail + 1) % pool.q_cap;
        pool.q_count++;
        pthread_cond_signal(&pool.not_empty);
        pthread_mutex_unlock(&pool.mu);
    }

    pthread_mutex_lock(&pool.mu);
    pool.eof = true;
    pthread_cond_broadcast(&pool.not_empty);
    pthread_cond_broadcast(&pool.not_full);
    pthread_mutex_unlock(&pool.mu);

    for (uint32_t i = 0; i < spawned; i++) {
        pthread_join(threads[i], NULL);
    }
    free(threads);
    free(rbuf);
    zstream_close(&zf);

    bool ok = !pool.failed;
    if (ok && pool.done_count > 1) {
        qsort(pool.done_list, pool.done_count, sizeof(extract_chunk_t *), cmp_chunks_by_id);
    }

    /* Validate SOA completeness & cross-chunk owner ordering, and flush unsorted output if requested */
    uint32_t total_soa = init_soa_count;
    bool global_last_is_soa = (init_soa_count == 1);
    bool global_plain_ok = true;
    bool global_canon_ok = true;
    bool has_prev_chunk_ns = false;
    char prev_chunk_last[1024];
    size_t prev_chunk_last_len = 0;
    canon_key_t prev_chunk_canon;
    memset(&prev_chunk_canon, 0, sizeof(prev_chunk_canon));

    for (size_t i = 0; i < pool.done_count; i++) {
        extract_chunk_t *c = pool.done_list[i];
        if (ok) {
            if (total_soa >= 2 && c->records > 0) {
                ok = false;
                pool.err_code = "after_final_soa";
            } else {
                total_soa += c->soa_count;
                if (total_soa > 2) {
                    ok = false;
                    pool.err_code = "soa_excess";
                }
            }
            if (ok && c->records > 0) {
                global_last_is_soa = c->last_record_is_soa;
            }
            if (ok && c->has_ns_owners) {
                if (!c->plain_order_ok) global_plain_ok = false;
                if (!c->canon_order_ok) global_canon_ok = false;
                if (has_prev_chunk_ns) {
                    size_t ml = c->first_owner_len < prev_chunk_last_len ? c->first_owner_len : prev_chunk_last_len;
                    int pcmp = memcmp(c->first_owner, prev_chunk_last, ml);
                    if (pcmp < 0 || (pcmp == 0 && c->first_owner_len < prev_chunk_last_len)) {
                        global_plain_ok = false;
                    }
                    if (global_canon_ok && canon_lt(&c->first_canon, &prev_chunk_canon)) {
                        global_canon_ok = false;
                    }
                }
                if (!global_plain_ok && !global_canon_ok) {
                    ok = false;
                    pool.err_code = "ns_owner_order";
                }
                memcpy(prev_chunk_last, c->last_owner, c->last_owner_len + 1);
                prev_chunk_last_len = c->last_owner_len;
                prev_chunk_canon = c->last_canon;
                has_prev_chunk_ns = true;
            }
            if (ok && !cfg->sort_unique && !cfg->discard_handles && c->out_len > 0) {
                if (fwrite(c->out_buf, 1, c->out_len, unsorted_out_fp) != c->out_len) {
                    ok = false;
                    pool.err_code = "write_error";
                }
            }
            if (ok && deleg_out_fp && c->deleg_len > 0) {
                if (fwrite(c->deleg_buf, 1, c->deleg_len, deleg_out_fp) != c->deleg_len) {
                    ok = false;
                    pool.err_code = "write_error";
                }
            }
            file_stats->records += c->records;
            file_stats->delegated_names += c->delegated_names;
            file_stats->delegation_edges += c->delegation_edges;
            file_stats->excluded_owners += c->excluded_owners;
            file_stats->excluded_targets += c->excluded_targets;
        }
        free(c->out_buf);
        free(c->deleg_buf);
        free(c->buf);
        free(c);
    }
    free(pool.done_list);
    free(pool.queue);
    pthread_mutex_destroy(&pool.mu);
    pthread_cond_destroy(&pool.not_empty);
    pthread_cond_destroy(&pool.not_full);

    if (ok) {
        if (total_soa == 0) {
            ok = false;
            pool.err_code = "soa_missing";
        } else if (!cfg->relaxed && !global_last_is_soa) {
            ok = false;
            pool.err_code = "soa_final_missing";
        }
    }

    if (!ok) {
        write_fail_code(cfg, pool.err_code ? pool.err_code : "extract_failed");
        return false;
    }

    snprintf(file_stats->apex, sizeof(file_stats->apex), "%s", zs.apex);
    snprintf(file_stats->first_soa_serial, sizeof(file_stats->first_soa_serial), "%s", zs.first_soa_serial);
    return true;
}

bool zone_extract_run(const zone_extract_config_t *cfg,
                      const char *const *inputs, size_t num_inputs,
                      zone_extract_stats_t *stats) {
    init_char_tables();
    double t0 = wall_seconds();
    zone_extract_stats_t total_st;
    memset(&total_st, 0, sizeof(total_st));

    zone_shared_t zs_tmpl;
    memset(&zs_tmpl, 0, sizeof(zs_tmpl));
    const char *err_code = NULL;
    if (!load_special_zones(&zs_tmpl, cfg->special_file, &err_code)) {
        write_fail_code(cfg, err_code ? err_code : "special_zones_io");
        str_set_free(&zs_tmpl.special_set);
        str_set_free(&zs_tmpl.special_tlds);
        return false;
    }

    bucket_sorter_t *sorter = NULL;
    if (cfg->sort_unique && !cfg->discard_handles) {
        sorter = bucket_sorter_create(cfg->memory_budget_bytes, cfg->spill_dir);
        if (!sorter) {
            str_set_free(&zs_tmpl.special_set);
            str_set_free(&zs_tmpl.special_tlds);
            write_fail_code(cfg, "oom");
            return false;
        }
    }

    FILE *unsorted_fp = NULL;
    bool close_unsorted = false;
    if (!cfg->sort_unique && !cfg->discard_handles) {
        if (!cfg->output_path || strcmp(cfg->output_path, "-") == 0) {
            unsorted_fp = stdout;
        } else {
            unsorted_fp = fopen(cfg->output_path, "wb");
            if (!unsorted_fp) {
                bucket_sorter_destroy(sorter);
                str_set_free(&zs_tmpl.special_set);
                str_set_free(&zs_tmpl.special_tlds);
                write_fail_code(cfg, "output_open");
                return false;
            }
            close_unsorted = true;
        }
        setvbuf(unsorted_fp, NULL, _IOFBF, 1024 * 1024);
    }

    FILE *deleg_fp = NULL;
    bool close_deleg = false;
    if (cfg->delegation_output_path && cfg->delegation_output_path[0] != '\0') {
        if (strcmp(cfg->delegation_output_path, "-") == 0) {
            deleg_fp = stdout;
        } else {
            deleg_fp = fopen(cfg->delegation_output_path, "wb");
            if (!deleg_fp) {
                if (close_unsorted && unsorted_fp) fclose(unsorted_fp);
                bucket_sorter_destroy(sorter);
                str_set_free(&zs_tmpl.special_set);
                str_set_free(&zs_tmpl.special_tlds);
                write_fail_code(cfg, "delegation_output_open");
                return false;
            }
            close_deleg = true;
        }
        setvbuf(deleg_fp, NULL, _IOFBF, 1024 * 1024);
    }

    const char *stdin_list[1] = { "-" };
    if (num_inputs == 0) {
        inputs = stdin_list;
        num_inputs = 1;
    }

    FILE *sum_fp = NULL;
    if (cfg->summary_file && cfg->summary_file[0] != '\0') {
        sum_fp = fopen(cfg->summary_file, "w");
        if (!sum_fp) {
            if (close_deleg && deleg_fp) fclose(deleg_fp);
            if (close_unsorted && unsorted_fp) fclose(unsorted_fp);
            bucket_sorter_destroy(sorter);
            str_set_free(&zs_tmpl.special_set);
            str_set_free(&zs_tmpl.special_tlds);
            write_fail_code(cfg, "summary_open");
            return false;
        }
    }

    bool ok = true;
    for (size_t i = 0; i < num_inputs; i++) {
        zone_extract_stats_t fst;
        if (!extract_single_file(cfg, inputs[i], &zs_tmpl, sorter, unsorted_fp, deleg_fp, &fst)) {
            ok = false;
            break;
        }
        if (i == 0) {
            snprintf(total_st.apex, sizeof(total_st.apex), "%s", fst.apex);
            snprintf(total_st.first_soa_serial, sizeof(total_st.first_soa_serial), "%s", fst.first_soa_serial);
        }
        total_st.records += fst.records;
        total_st.delegated_names += fst.delegated_names;
        total_st.delegation_edges += fst.delegation_edges;
        total_st.excluded_owners += fst.excluded_owners;
        total_st.excluded_targets += fst.excluded_targets;
        if (sum_fp) {
            fprintf(sum_fp, "%s|%s|%llu|%llu|%llu|%llu|%llu\n",
                    fst.apex, fst.first_soa_serial,
                    (unsigned long long)fst.records,
                    (unsigned long long)fst.delegated_names,
                    (unsigned long long)fst.delegation_edges,
                    (unsigned long long)fst.excluded_owners,
                    (unsigned long long)fst.excluded_targets);
        }
    }

    if (sum_fp) {
        if (fflush(sum_fp) != 0) ok = false;
        if (fclose(sum_fp) != 0) ok = false;
    }
    if (unsorted_fp) {
        if (fflush(unsorted_fp) != 0) ok = false;
        if (close_unsorted && fclose(unsorted_fp) != 0) ok = false;
    }
    if (deleg_fp) {
        if (fflush(deleg_fp) != 0) ok = false;
        if (close_deleg && fclose(deleg_fp) != 0) ok = false;
    }

    if (ok && cfg->sort_unique && !cfg->discard_handles) {
        if (!bucket_sorter_finalize(sorter, cfg->workers ? cfg->workers : 8,
                                    cfg->output_path, &total_st.unique_handles)) {
            ok = false;
            write_fail_code(cfg, "sort_write_error");
        }
    } else if (ok) {
        total_st.unique_handles = total_st.delegated_names;
    }

    bucket_sorter_destroy(sorter);
    str_set_free(&zs_tmpl.special_set);
    str_set_free(&zs_tmpl.special_tlds);

    total_st.wall_time_sec = wall_seconds() - t0;
    if (stats) *stats = total_st;
    return ok;
}
