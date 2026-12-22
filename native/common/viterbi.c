#include "viterbi.h"
#include "lexicon.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static uint64_t vit_hash_str(const char *s, size_t len) {
    uint64_t h = UINT64_C(14695981039346656037);
    for (size_t i = 0; i < len; i++) {
        h ^= (uint8_t)s[i];
        h *= UINT64_C(1099511628211);
    }
    h ^= h >> 33;
    h *= UINT64_C(0xff51afd7ed558ccd);
    h ^= h >> 33;
    return h;
}

void vit_params_init_defaults(vit_params_t *p) {
    p->oov_base_milli = 8000u;
    p->oov_char_milli = 3000u;
    p->split_pen_milli = 1000u;
    p->short_pen_milli = 0u;
    p->min_word_len = 2u;
    p->top_k = 1u;
}

bool vit_lexicon_load(vit_lexicon_t *lex, const char *path) {
    memset(lex, 0, sizeof(*lex));
    lex->capacity = 262144;
    lex->entries = (vit_entry_t *)calloc(lex->capacity, sizeof(vit_entry_t));
    lex->arena_cap = 4u * 1024u * 1024u;
    lex->arena = (char *)malloc(lex->arena_cap);
    lex->max_wlen = 1u;
    if (!lex->entries || !lex->arena) {
        vit_lexicon_free(lex);
        return false;
    }

    FILE *fp = fopen(path, "r");
    if (!fp) {
        vit_lexicon_free(lex);
        return false;
    }

    char line[4096];
    int32_t cps[256];
    while (fgets(line, sizeof(line), fp) != NULL) {
        size_t len = strlen(line);
        while (len > 0 && (line[len - 1] == '\n' || line[len - 1] == '\r')) len--;
        if (len == 0 || line[0] == '#') continue;
        char *tab = (char *)memchr(line, '\t', len);
        if (!tab) continue;
        size_t wlen = (size_t)(tab - line);
        if (wlen == 0 || wlen > 255) continue;

        unsigned long cost_ul = strtoul(tab + 1, NULL, 10);
        if (cost_ul > UINT16_MAX) cost_ul = UINT16_MAX;

        if ((lex->count + 1) * 10 >= lex->capacity * 7) {
            size_t ncap = lex->capacity * 2;
            vit_entry_t *ne = (vit_entry_t *)calloc(ncap, sizeof(vit_entry_t));
            if (!ne) {
                fclose(fp);
                vit_lexicon_free(lex);
                return false;
            }
            size_t mask = ncap - 1;
            for (size_t i = 0; i < lex->capacity; i++) {
                if (lex->entries[i].byte_len == 0) continue;
                size_t idx = (size_t)lex->entries[i].hash & mask;
                while (ne[idx].byte_len != 0) idx = (idx + 1) & mask;
                ne[idx] = lex->entries[i];
            }
            free(lex->entries);
            lex->entries = ne;
            lex->capacity = ncap;
        }

        if (lex->arena_used + wlen > lex->arena_cap) {
            size_t ncap = lex->arena_cap * 2;
            while (ncap < lex->arena_used + wlen) ncap *= 2;
            char *na = (char *)realloc(lex->arena, ncap);
            if (!na) {
                fclose(fp);
                vit_lexicon_free(lex);
                return false;
            }
            lex->arena = na;
            lex->arena_cap = ncap;
        }

        bool ascii = true;
        for (size_t i = 0; i < wlen; i++) {
            if ((uint8_t)line[i] >= 128) {
                ascii = false;
                break;
            }
        }
        uint32_t cp_len = ascii ? (uint32_t)wlen : (uint32_t)lex_utf8_to_cps(line, wlen, cps, 256);
        if (cp_len > 255u) continue;
        if (cp_len > lex->max_wlen) lex->max_wlen = cp_len;

        uint64_t h = vit_hash_str(line, wlen);
        size_t mask = lex->capacity - 1;
        size_t idx = (size_t)h & mask;
        while (lex->entries[idx].byte_len != 0) idx = (idx + 1) & mask;

        memcpy(lex->arena + lex->arena_used, line, wlen);
        lex->entries[idx].hash = h;
        lex->entries[idx].offset = (uint32_t)lex->arena_used;
        lex->entries[idx].byte_len = (uint16_t)wlen;
        lex->entries[idx].cost_milli = (uint16_t)cost_ul;
        lex->entries[idx].cp_len = (uint8_t)cp_len;
        lex->arena_used += wlen;
        lex->count++;
    }

    fclose(fp);
    if (lex->max_wlen > 24u) lex->max_wlen = 24u;
    return true;
}

void vit_lexicon_free(vit_lexicon_t *lex) {
    free(lex->entries);
    free(lex->arena);
    memset(lex, 0, sizeof(*lex));
}

int32_t vit_lexicon_lookup(const vit_lexicon_t *lex, const char *s, size_t len) {
    if (lex->count == 0) return -1;
    uint64_t h = vit_hash_str(s, len);
    size_t mask = lex->capacity - 1;
    size_t idx = (size_t)h & mask;
    for (;;) {
        const vit_entry_t *e = &lex->entries[idx];
        if (e->byte_len == 0) return -1;
        if (e->hash == h && e->byte_len == len &&
            memcmp(lex->arena + e->offset, s, len) == 0) {
            return (int32_t)e->cost_milli;
        }
        idx = (idx + 1) & mask;
    }
}

static size_t utf8_byte_offsets(const char *s, size_t blen, uint16_t *boff, size_t max_cps) {
    bool ascii = true;
    for (size_t i = 0; i < blen; i++) {
        uint8_t c = (uint8_t)s[i];
        if (c < 'a' || c > 'z') {
            ascii = false;
            break;
        }
    }
    if (ascii) {
        size_t n = blen < max_cps ? blen : max_cps;
        for (size_t i = 0; i <= n; i++) boff[i] = (uint16_t)i;
        return n;
    }
    size_t pos = 0;
    size_t n = 0;
    boff[0] = 0;
    while (pos < blen && n < max_cps) {
        uint8_t b = (uint8_t)s[pos];
        size_t adv = 1;
        if (b >= 194 && b <= 223) adv = 2;
        else if (b >= 224 && b <= 239) adv = 3;
        else if (b >= 240 && b <= 244) adv = 4;
        if (pos + adv > blen) adv = blen - pos;
        pos += adv;
        boff[++n] = (uint16_t)pos;
    }
    return n;
}

typedef struct {
    uint32_t cost;
    uint16_t prev_pos;
    uint8_t  prev_rank;
    uint8_t  is_known;
    uint16_t token_cost;
} dp_node_t;

typedef struct {
    int64_t  key;
    uint16_t pos;
    uint8_t  rank;
} oov_cand_t;

static void insert_dp_node(dp_node_t *arr, uint8_t *cnt, uint32_t max_k, dp_node_t cand) {
    uint8_t n = *cnt;
    if (n == max_k && cand.cost >= arr[n - 1].cost) return;

    size_t pos = n;
    while (pos > 0 && cand.cost < arr[pos - 1].cost) {
        if (pos < max_k) arr[pos] = arr[pos - 1];
        pos--;
    }
    if (pos < max_k) {
        arr[pos] = cand;
        if (n < max_k) (*cnt)++;
    }
}

static void insert_oov_cand(oov_cand_t *arr, uint8_t *cnt, uint32_t max_k, oov_cand_t cand) {
    uint8_t n = *cnt;
    if (n == max_k && cand.key >= arr[n - 1].key) return;

    size_t pos = n;
    while (pos > 0 && cand.key < arr[pos - 1].key) {
        if (pos < max_k) arr[pos] = arr[pos - 1];
        pos--;
    }
    if (pos < max_k) {
        arr[pos] = cand;
        if (n < max_k) (*cnt)++;
    }
}

static size_t vit_segment_top1_fast(const vit_lexicon_t *lex, const vit_params_t *p,
                                    const char *s, const uint16_t *boff, size_t n,
                                    vit_path_t *out_path) {
    uint32_t cost[VIT_MAX_CPS + 1];
    uint16_t back[VIT_MAX_CPS + 1];
    uint16_t tcost[VIT_MAX_CPS + 1];
    uint8_t is_known[VIT_MAX_CPS + 1];

    cost[0] = 0u;
    back[0] = 0u;
    tcost[0] = 0u;
    is_known[0] = 0u;

    /* oov_min tracks min over valid j <= i - min_oov_len (0 or known-ending j):
       cost[j] + (j>0 ? split_pen : 0) + oov_base - j * oov_char */
    const uint32_t INF = UINT32_MAX / 2u;
    uint32_t min_w = p->min_word_len;
    uint32_t min_oov = (min_w >= 2u) ? min_w : 1u;
    uint32_t max_w = lex->max_wlen;
    int64_t oov_min = 0;
    uint16_t oov_prev = 0u;
    bool oov_valid = false;

    for (size_t i = 1; i <= n; i++) {
        if (i >= min_oov) {
            size_t cj = i - min_oov;
            if (cj == 0u) {
                int64_t vo0 = (int64_t)p->oov_base_milli;
                if (!oov_valid || vo0 < oov_min) {
                    oov_min = vo0;
                    oov_prev = 0u;
                    oov_valid = true;
                }
            } else if (is_known[cj] && cost[cj] < INF) {
                int64_t vo = (int64_t)cost[cj] + (int64_t)p->split_pen_milli +
                             (int64_t)p->oov_base_milli - (int64_t)cj * (int64_t)p->oov_char_milli;
                if (!oov_valid || vo < oov_min) {
                    oov_min = vo;
                    oov_prev = (uint16_t)cj;
                    oov_valid = true;
                }
            }
        }

        uint32_t best = INF;
        uint16_t prev = 0u;
        uint16_t tc = 0u;
        uint8_t known = 0u;
        if (oov_valid) {
            int64_t best64 = oov_min + (int64_t)i * (int64_t)p->oov_char_milli;
            best = (best64 < 0) ? 0u : (uint32_t)best64;
            prev = oov_prev;
        }

        if (i >= min_w) {
            size_t lo = (i > max_w) ? (i - max_w) : 0u;
            size_t hi = i - min_w;
            for (size_t j = lo; j <= hi; j++) {
                if (j > 0u && cost[j] >= INF) continue;
                int32_t wc = vit_lexicon_lookup(lex, s + boff[j], (size_t)(boff[i] - boff[j]));
                if (wc < 0) continue;
                uint32_t v = cost[j] + (uint32_t)wc +
                             (j > 0 ? p->split_pen_milli : 0u) +
                             ((i - j == 2u) ? p->short_pen_milli : 0u);
                if (v < best) {
                    best = v;
                    prev = (uint16_t)j;
                    tc = (uint16_t)wc;
                    known = 1u;
                }
            }
        }

        cost[i] = best;
        back[i] = prev;
        tcost[i] = tc;
        is_known[i] = known;
    }

    vit_segment_t rev[VIT_MAX_CPS];
    size_t rc = 0;
    uint32_t known_sum = 0u;
    uint16_t short_cnt = 0u;
    uint16_t oov_chars = 0u;

    for (size_t i = n; i > 0;) {
        size_t j = back[i];
        vit_segment_t seg;
        seg.start_cp = (uint16_t)j;
        seg.end_cp = (uint16_t)i;
        seg.start_byte = boff[j];
        seg.end_byte = boff[i];
        seg.token_cost_milli = tcost[i];
        seg.is_known = is_known[i];
        rev[rc++] = seg;
        if (is_known[i]) {
            known_sum += tcost[i];
            if (i - j == 2u) short_cnt++;
        } else {
            oov_chars += (uint16_t)(i - j);
        }
        i = j;
    }

    out_path->total_score_milli = cost[n];
    out_path->known_cost_milli = known_sum;
    out_path->split_count = (rc > 0) ? (uint16_t)(rc - 1u) : 0u;
    out_path->short_count = short_cnt;
    out_path->oov_chars = oov_chars;
    out_path->num_segments = (uint16_t)rc;
    for (size_t k = 0; k < rc; k++) {
        out_path->segments[k] = rev[rc - 1u - k];
    }
    return 1u;
}

size_t vit_segment_topk(const vit_lexicon_t *lex, const vit_params_t *p,
                        const char *s, size_t blen,
                        vit_path_t *out_paths, size_t out_cap) {
    if (blen == 0 || out_cap == 0) return 0;

    uint16_t boff[VIT_MAX_CPS + 1];
    size_t n = utf8_byte_offsets(s, blen, boff, VIT_MAX_CPS);
    if (n < p->min_word_len) return 0;

    uint32_t K = p->top_k;
    if (K < 1u) K = 1u;
    if (K > VIT_MAX_K) K = VIT_MAX_K;
    if (K > out_cap) K = (uint32_t)out_cap;

    if (K == 1u) {
        return vit_segment_top1_fast(lex, p, s, boff, n, &out_paths[0]);
    }

    size_t stride = K;
    size_t num_states = n + 1u;
    dp_node_t stack_nodes[65u * VIT_MAX_K];
    dp_node_t *nodes_flat = stack_nodes;
    dp_node_t *heap_nodes = NULL;
    if (num_states > 65u) {
        heap_nodes = (dp_node_t *)malloc(num_states * stride * sizeof(dp_node_t));
        if (!heap_nodes) return 0;
        nodes_flat = heap_nodes;
    }
    #define DP_AT(pos, rnk) (nodes_flat[(pos) * stride + (rnk)])

    uint8_t counts[VIT_MAX_CPS + 1];
    memset(counts, 0, num_states);

    DP_AT(0, 0).cost = 0u;
    DP_AT(0, 0).prev_pos = 0u;
    DP_AT(0, 0).prev_rank = 0u;
    DP_AT(0, 0).is_known = 0u;
    DP_AT(0, 0).token_cost = 0u;
    counts[0] = 1u;

    oov_cand_t oov_best[VIT_MAX_K];
    uint8_t oov_cnt = 0u;

    uint32_t min_w = p->min_word_len;
    uint32_t min_oov = (min_w >= 2u) ? min_w : 1u;
    uint32_t max_w = lex->max_wlen;

    for (size_t i = 1; i <= n; i++) {
        /* 0. Delay-push candidate OOV start positions cj = i - min_oov so OOV spans satisfy len >= min_oov */
        if (i >= min_oov) {
            size_t cj = i - min_oov;
            if (cj == 0u) {
                oov_cand_t oc;
                oc.key = (int64_t)p->oov_base_milli;
                oc.pos = 0u;
                oc.rank = 0u;
                insert_oov_cand(oov_best, &oov_cnt, K, oc);
            } else {
                const dp_node_t *row_c = &DP_AT(cj, 0);
                for (uint8_t r = 0; r < counts[cj]; r++) {
                    if (!row_c[r].is_known) continue;
                    oov_cand_t oc;
                    oc.key = (int64_t)row_c[r].cost + (int64_t)p->split_pen_milli +
                             (int64_t)p->oov_base_milli - (int64_t)cj * (int64_t)p->oov_char_milli;
                    oc.pos = (uint16_t)cj;
                    oc.rank = r;
                    insert_oov_cand(oov_best, &oov_cnt, K, oc);
                }
            }
        }

        dp_node_t *row_i = &DP_AT(i, 0);
        /* 1. OOV transitions from top-K valid OOV prefixes */
        for (uint8_t oc = 0; oc < oov_cnt; oc++) {
            int64_t c64 = oov_best[oc].key + (int64_t)i * (int64_t)p->oov_char_milli;
            dp_node_t cand;
            cand.cost = (c64 < 0) ? 0u : (uint32_t)c64;
            cand.prev_pos = oov_best[oc].pos;
            cand.prev_rank = oov_best[oc].rank;
            cand.is_known = 0u;
            cand.token_cost = 0u;
            insert_dp_node(row_i, &counts[i], K, cand);
        }

        /* 2. Known token transitions */
        if (i >= min_w) {
            size_t lo = (i > max_w) ? (i - max_w) : 0u;
            size_t hi = i - min_w;
            for (size_t j = lo; j <= hi; j++) {
                if (counts[j] == 0u) continue;
                int32_t wc = vit_lexicon_lookup(lex, s + boff[j], (size_t)(boff[i] - boff[j]));
                if (wc < 0) continue;
                uint32_t edge = (uint32_t)wc +
                                (j > 0 ? p->split_pen_milli : 0u) +
                                ((i - j == 2u) ? p->short_pen_milli : 0u);
                const dp_node_t *row_j = &DP_AT(j, 0);
                for (uint8_t r = 0; r < counts[j]; r++) {
                    dp_node_t cand;
                    cand.cost = row_j[r].cost + edge;
                    cand.prev_pos = (uint16_t)j;
                    cand.prev_rank = r;
                    cand.is_known = 1u;
                    cand.token_cost = (uint16_t)wc;
                    insert_dp_node(row_i, &counts[i], K, cand);
                }
            }
        }
    }

    size_t res_n = counts[n];
    for (size_t r = 0; r < res_n; r++) {
        vit_segment_t rev[VIT_MAX_CPS];
        size_t rc = 0;
        uint32_t known_sum = 0u;
        uint16_t short_cnt = 0u;
        uint16_t oov_chars = 0u;

        size_t cur_pos = n;
        uint8_t cur_rank = (uint8_t)r;
        while (cur_pos > 0) {
            const dp_node_t *nd = &DP_AT(cur_pos, cur_rank);
            size_t prev_pos = nd->prev_pos;
            vit_segment_t seg;
            seg.start_cp = (uint16_t)prev_pos;
            seg.end_cp = (uint16_t)cur_pos;
            seg.start_byte = boff[prev_pos];
            seg.end_byte = boff[cur_pos];
            seg.token_cost_milli = nd->token_cost;
            seg.is_known = nd->is_known;
            rev[rc++] = seg;
            if (nd->is_known) {
                known_sum += nd->token_cost;
                if (cur_pos - prev_pos == 2u) short_cnt++;
            } else {
                oov_chars += (uint16_t)(cur_pos - prev_pos);
            }
            cur_rank = nd->prev_rank;
            cur_pos = prev_pos;
        }

        vit_path_t *op = &out_paths[r];
        op->total_score_milli = DP_AT(n, r).cost;
        op->known_cost_milli = known_sum;
        op->split_count = (rc > 0) ? (uint16_t)(rc - 1u) : 0u;
        op->short_count = short_cnt;
        op->oov_chars = oov_chars;
        op->num_segments = (uint16_t)rc;
        for (size_t k = 0; k < rc; k++) {
            op->segments[k] = rev[rc - 1u - k];
        }
    }
    #undef DP_AT
    free(heap_nodes);
    return res_n;
}
