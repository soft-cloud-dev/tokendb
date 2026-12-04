#include "compound.h"

#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

const char *comp_op_name(comp_op_t op) {
    switch (op) {
        case COMP_OP_OBSERVED:          return "observed";
        case COMP_OP_PERMUTATION:       return "permutation";
        case COMP_OP_SUBSTITUTION:      return "substitution";
        case COMP_OP_COMPOSITION:       return "composition";
        case COMP_OP_CROSS_COMPOSITION: return "cross_composition";
        case COMP_OP_EXPANSION:         return "expansion";
        case COMP_OP_REDUCTION:         return "reduction";
        default:                        return "unknown";
    }
}

void comp_gen_opts_init(comp_gen_opts_t *opts) {
    opts->max_candidates = 200u;
    opts->max_per_op = 80u;
    opts->op_mask = 0u; /* all ops */
    opts->include_observed = true;
    opts->include_generated = true;
}

static uint64_t hash_bytes(const char *s, size_t len) {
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

static uint32_t lookup_slot_for_str(const vit_lexicon_t *lex, const char *s, size_t len) {
    if (lex->count == 0 || len == 0) return UINT32_MAX;
    uint64_t h = hash_bytes(s, len);
    size_t mask = lex->capacity - 1;
    size_t pos = (size_t)h & mask;
    for (;;) {
        const vit_entry_t *e = &lex->entries[pos];
        if (e->byte_len == 0) return UINT32_MAX;
        if (e->hash == h && e->byte_len == len &&
            memcmp(lex->arena + e->offset, s, len) == 0) {
            return (uint32_t)pos;
        }
        pos = (pos + 1) & mask;
    }
}

uint32_t comp_index_lookup_id(const comp_index_t *idx, const char *s, size_t len) {
    uint32_t slot = lookup_slot_for_str(idx->lex, s, len);
    if (slot == UINT32_MAX) return UINT32_MAX;
    return idx->slot_to_id[slot];
}

const char *comp_index_token_str(const comp_index_t *idx, uint32_t id, uint16_t *len_out) {
    if (id >= idx->vocab_size) {
        if (len_out) *len_out = 0;
        return "";
    }
    if (len_out) *len_out = idx->tokens[id].byte_len;
    return idx->lex->arena + idx->tokens[id].offset;
}

static const comp_index_t *g_cmp_idx = NULL;
static int cmp_tok_lex(const void *pa, const void *pb) {
    const comp_token_t *a = (const comp_token_t *)pa;
    const comp_token_t *b = (const comp_token_t *)pb;
    uint16_t ml = a->byte_len < b->byte_len ? a->byte_len : b->byte_len;
    int c = memcmp(g_cmp_idx->lex->arena + a->offset, g_cmp_idx->lex->arena + b->offset, ml);
    if (c != 0) return c;
    return (a->byte_len < b->byte_len) ? -1 : (a->byte_len > b->byte_len ? 1 : 0);
}

static bool add_edge(comp_edge_t **arr, uint32_t *cnt, uint32_t *cap, comp_edge_t edge) {
    for (uint32_t i = 0; i < *cnt; i++) {
        if ((*arr)[i].partner_id == edge.partner_id) {
            if (edge.num_segs < (*arr)[i].num_segs ||
                (edge.num_segs == (*arr)[i].num_segs && edge.source_cost_milli < (*arr)[i].source_cost_milli)) {
                (*arr)[i] = edge;
            }
            return true;
        }
    }
    if (*cnt == *cap) {
        uint32_t ncap = (*cap == 0) ? 8u : (*cap * 2u);
        comp_edge_t *na = (comp_edge_t *)realloc(*arr, ncap * sizeof(comp_edge_t));
        if (!na) return false;
        *arr = na;
        *cap = ncap;
    }
    (*arr)[(*cnt)++] = edge;
    return true;
}

static int cmp_edge_by_partner(const void *pa, const void *pb) {
    const comp_edge_t *a = (const comp_edge_t *)pa;
    const comp_edge_t *b = (const comp_edge_t *)pb;
    return (a->partner_id < b->partner_id) ? -1 : (a->partner_id > b->partner_id ? 1 : 0);
}

static bool has_partner_sorted(const comp_edge_t *edges, uint32_t n, uint32_t partner_id) {
    uint32_t lo = 0, hi = n;
    while (lo < hi) {
        uint32_t mid = lo + (hi - lo) / 2u;
        if (edges[mid].partner_id < partner_id) lo = mid + 1u;
        else if (edges[mid].partner_id > partner_id) hi = mid;
        else return true;
    }
    return false;
}

static int cmp_id_by_prod_desc(const void *pa, const void *pb) {
    uint32_t ia = *(const uint32_t *)pa;
    uint32_t ib = *(const uint32_t *)pb;
    const comp_token_t *a = &g_cmp_idx->tokens[ia];
    const comp_token_t *b = &g_cmp_idx->tokens[ib];
    if (a->total_prod != b->total_prod) return (a->total_prod > b->total_prod) ? -1 : 1;
    if (a->cost_milli != b->cost_milli) return (a->cost_milli < b->cost_milli) ? -1 : 1;
    return (ia < ib) ? -1 : (ia > ib ? 1 : 0);
}

bool comp_index_build(comp_index_t *idx, const vit_lexicon_t *lex,
                      const vit_params_t *vit_params, const uint8_t *held_out_mask) {
    memset(idx, 0, sizeof(*idx));
    idx->lex = lex;
    idx->vocab_size = (uint32_t)lex->count;
    idx->held_out_mask = held_out_mask;
    if (idx->vocab_size == 0) return true;

    idx->tokens = (comp_token_t *)calloc(idx->vocab_size, sizeof(comp_token_t));
    idx->slot_to_id = (uint32_t *)malloc(lex->capacity * sizeof(uint32_t));
    idx->top_prod_ids = (uint32_t *)malloc(idx->vocab_size * sizeof(uint32_t));
    if (!idx->tokens || !idx->slot_to_id || !idx->top_prod_ids) {
        comp_index_free(idx);
        return false;
    }
    memset(idx->slot_to_id, 0xFF, lex->capacity * sizeof(uint32_t));

    uint32_t t = 0;
    for (size_t s = 0; s < lex->capacity; s++) {
        if (lex->entries[s].byte_len == 0) continue;
        idx->tokens[t].vit_slot = (uint32_t)s;
        idx->tokens[t].offset = lex->entries[s].offset;
        idx->tokens[t].byte_len = lex->entries[s].byte_len;
        idx->tokens[t].cost_milli = lex->entries[s].cost_milli;
        idx->tokens[t].cp_len = lex->entries[s].cp_len;
        t++;
    }

    g_cmp_idx = idx;
    qsort(idx->tokens, idx->vocab_size, sizeof(comp_token_t), cmp_tok_lex);
    for (uint32_t i = 0; i < idx->vocab_size; i++) {
        idx->slot_to_id[idx->tokens[i].vit_slot] = i;
        idx->top_prod_ids[i] = i;
    }

    vit_params_t vp = *vit_params;
    if (vp.top_k < 5u) vp.top_k = 5u;

    vit_path_t paths[VIT_MAX_K];

    for (uint32_t wid = 0; wid < idx->vocab_size; wid++) {
        if (held_out_mask && held_out_mask[wid]) continue;

        const char *w = lex->arena + idx->tokens[wid].offset;
        uint16_t wlen = idx->tokens[wid].byte_len;
        uint16_t wcost = idx->tokens[wid].cost_milli;

        /* 1. Raw substring prefix/suffix splits (for baseline comparison) */
        if (wlen >= 4u) {
            bool raw_found = false;
            for (uint16_t split = 2u; split + 2u <= wlen; split++) {
                uint32_t lid = comp_index_lookup_id(idx, w, split);
                if (lid == UINT32_MAX || (held_out_mask && held_out_mask[lid])) continue;
                uint32_t rid = comp_index_lookup_id(idx, w + split, wlen - split);
                if (rid == UINT32_MAX || (held_out_mask && held_out_mask[rid])) continue;
                idx->tokens[lid].raw_right_prod++;
                idx->tokens[rid].raw_left_prod++;
                raw_found = true;
            }
            if (raw_found) idx->total_raw_compounds++;
        }

        /* 2. Recognized Top-K Viterbi decomposition (best multi-segment all-known path) */
        size_t np = vit_segment_topk(lex, &vp, w, wlen, paths, VIT_MAX_K);
        for (size_t r = 0; r < np; r++) {
            const vit_path_t *p = &paths[r];
            if (p->num_segments < 2u) continue;
            bool all_known = true;
            uint32_t seg_ids[64];
            if (p->num_segments > 64u) continue;
            for (uint16_t k = 0; k < p->num_segments; k++) {
                if (!p->segments[k].is_known) {
                    all_known = false;
                    break;
                }
                const char *sp = w + p->segments[k].start_byte;
                size_t sl = p->segments[k].end_byte - p->segments[k].start_byte;
                uint32_t sid = comp_index_lookup_id(idx, sp, sl);
                if (sid == UINT32_MAX || (held_out_mask && held_out_mask[sid])) {
                    all_known = false;
                    break;
                }
                seg_ids[k] = sid;
            }
            if (!all_known) continue;

            idx->total_boundary_compounds++;
            for (uint16_t k = 0; k + 1u < p->num_segments; k++) {
                uint32_t lid = seg_ids[k];
                uint32_t rid = seg_ids[k + 1u];

                comp_edge_t re = { rid, wid, wcost, (uint8_t)(r + 1u), (uint8_t)p->num_segments };
                comp_edge_t le = { lid, wid, wcost, (uint8_t)(r + 1u), (uint8_t)p->num_segments };
                if (!add_edge(&idx->tokens[lid].right_edges, &idx->tokens[lid].num_right,
                              &idx->tokens[lid].cap_right, re) ||
                    !add_edge(&idx->tokens[rid].left_edges, &idx->tokens[rid].num_left,
                              &idx->tokens[rid].cap_left, le)) {
                    comp_index_free(idx);
                    return false;
                }
                idx->total_directed_edges++;
            }

            if (p->num_segments == 3u) {
                if (idx->num_tris == idx->cap_tris) {
                    size_t ncap = idx->cap_tris ? idx->cap_tris * 2u : 1024u;
                    comp_tri_t *nt = (comp_tri_t *)realloc(idx->tris, ncap * sizeof(comp_tri_t));
                    if (!nt) {
                        comp_index_free(idx);
                        return false;
                    }
                    idx->tris = nt;
                    idx->cap_tris = ncap;
                }
                comp_tri_t *tr = &idx->tris[idx->num_tris++];
                tr->comp_ids[0] = seg_ids[0];
                tr->comp_ids[1] = seg_ids[1];
                tr->comp_ids[2] = seg_ids[2];
                tr->source_id = wid;
                tr->source_cost_milli = wcost;
                tr->seg_rank = (uint8_t)(r + 1u);
            }
            break; /* use top recognized multi-segment decomposition per lexicon word */
        }
    }

    /* Sort adjacency lists by partner_id and compute productivity & directionality metrics */
    for (uint32_t i = 0; i < idx->vocab_size; i++) {
        comp_token_t *tk = &idx->tokens[i];
        if (tk->num_left > 1u) {
            qsort(tk->left_edges, tk->num_left, sizeof(comp_edge_t), cmp_edge_by_partner);
        }
        if (tk->num_right > 1u) {
            qsort(tk->right_edges, tk->num_right, sizeof(comp_edge_t), cmp_edge_by_partner);
        }
        tk->left_prod = tk->num_left;
        tk->right_prod = tk->num_right;
        tk->total_prod = tk->left_prod + tk->right_prod;
        if (tk->total_prod > 0u) {
            tk->directionality = (double)((int64_t)tk->right_prod - (int64_t)tk->left_prod) /
                                 (double)tk->total_prod;
        }
        uint32_t bi = 0u;
        for (uint32_t r = 0; r < tk->num_right; r++) {
            if (has_partner_sorted(tk->left_edges, tk->num_left, tk->right_edges[r].partner_id)) {
                bi++;
            }
        }
        tk->bidir_count = bi;
        uint32_t union_cnt = tk->left_prod + tk->right_prod - bi;
        tk->reversal_rate = (union_cnt > 0u) ? ((double)bi / (double)union_cnt) : 0.0;
    }

    qsort(idx->top_prod_ids, idx->vocab_size, sizeof(uint32_t), cmp_id_by_prod_desc);
    return true;
}

void comp_index_free(comp_index_t *idx) {
    if (!idx) return;
    if (idx->tokens) {
        for (uint32_t i = 0; i < idx->vocab_size; i++) {
            free(idx->tokens[i].left_edges);
            free(idx->tokens[i].right_edges);
        }
        free(idx->tokens);
    }
    free(idx->slot_to_id);
    free(idx->top_prod_ids);
    free(idx->tris);
    memset(idx, 0, sizeof(*idx));
}

double comp_directional_score(const comp_index_t *idx, uint32_t a_id, uint32_t b_id) {
    if (a_id >= idx->vocab_size || b_id >= idx->vocab_size) return 0.0;
    const comp_token_t *a = &idx->tokens[a_id];
    const comp_token_t *b = &idx->tokens[b_id];

    /* Forward (a + b): a prefers right position (R(a), D(a) > 0), b prefers left position (L(b), D(b) < 0) */
    double fwd = log1p((double)a->right_prod) + log1p((double)b->left_prod) +
                 1.5 * a->directionality - 1.5 * b->directionality;
    double rev = log1p((double)b->right_prod) + log1p((double)a->left_prod) +
                 1.5 * b->directionality - 1.5 * a->directionality;
    return fwd - rev;
}

/* ---- Candidate generation & ranking ---- */
typedef struct {
    comp_candidate_t *arr;
    size_t count;
    size_t cap;
} cand_list_t;

static double score_candidate(const comp_index_t *idx, uint32_t left_id, uint32_t right_id,
                              comp_op_t op, uint16_t source_cost_milli, uint8_t seg_rank,
                              bool bidir, uint16_t len) {
    const comp_token_t *l = &idx->tokens[left_id];
    const comp_token_t *r = &idx->tokens[right_id];

    /* Higher is better */
    double comp_cost_norm = ((double)l->cost_milli + (double)r->cost_milli) / 1000.0;
    double src_bonus = (source_cost_milli > 0u) ? (16.0 - (double)source_cost_milli / 1000.0) : 0.0;
    double prod_score = 1.4 * log1p((double)l->right_prod) + 1.4 * log1p((double)r->left_prod);
    double dir_score = 1.8 * (l->directionality - r->directionality); /* + when l is prefix-like, r suffix-like */
    double bidir_bonus = bidir ? 2.5 : 0.0;
    double rank_pen = (seg_rank > 1u) ? (0.6 * (double)(seg_rank - 1u)) : 0.0;
    double len_pen = 0.05 * (double)len;
    /* Down-weight very short 2-char inflectional affixes (-er, -en, -es, -us) relative to full word stems */
    double short_affix_pen = 0.0;
    if (l->cp_len <= 2u) short_affix_pen += 2.0;
    if (r->cp_len <= 2u) short_affix_pen += 2.0;
    double exp_pen = (op == COMP_OP_EXPANSION) ? 2.0 : 0.0;

    return 25.0 - comp_cost_norm + 0.6 * src_bonus + prod_score + dir_score +
           bidir_bonus - rank_pen - len_pen - short_affix_pen - exp_pen;
}

static bool cand_list_push(const comp_index_t *idx, cand_list_t *cl,
                           const char *name, size_t nlen,
                           uint32_t anchor_id, uint32_t comp_id, uint32_t extra_id,
                           uint32_t source_id, comp_op_t op, bool is_prefix_anchor,
                           uint16_t source_cost, uint8_t seg_rank, bool bidir,
                           const comp_gen_opts_t *opts) {
    if (nlen == 0 || nlen >= sizeof(cl->arr[0].name)) return true;
    if (opts->op_mask && !(opts->op_mask & (1u << (uint32_t)op))) return true;

    for (size_t i = 0; i < cl->count; i++) {
        if (cl->arr[i].name_len == nlen && memcmp(cl->arr[i].name, name, nlen) == 0) {
            return true;
        }
    }

    uint32_t obs_id = comp_index_lookup_id(idx, name, nlen);
    bool observed = (obs_id != UINT32_MAX && !(idx->held_out_mask && idx->held_out_mask[obs_id]));
    if (observed && !opts->include_observed) return true;
    if (!observed && !opts->include_generated) return true;

    if (cl->count == cl->cap) {
        size_t ncap = cl->cap ? cl->cap * 2u : 256u;
        comp_candidate_t *na = (comp_candidate_t *)realloc(cl->arr, ncap * sizeof(comp_candidate_t));
        if (!na) return false;
        cl->arr = na;
        cl->cap = ncap;
    }

    comp_candidate_t *c = &cl->arr[cl->count++];
    memset(c, 0, sizeof(*c));
    memcpy(c->name, name, nlen);
    c->name[nlen] = '\0';
    c->name_len = (uint16_t)nlen;
    c->anchor_id = anchor_id;
    c->component_id = comp_id;
    c->extra_id = extra_id;
    c->source_id = source_id;
    c->op = op;
    c->is_prefix_anchor = is_prefix_anchor;
    c->source_cost_milli = source_cost;
    c->component_cost_milli = (uint32_t)idx->tokens[anchor_id].cost_milli +
                              (uint32_t)idx->tokens[comp_id].cost_milli +
                              ((extra_id != UINT32_MAX) ? (uint32_t)idx->tokens[extra_id].cost_milli : 0u);
    c->observed = observed;
    c->observed_cost_milli = observed ? idx->tokens[obs_id].cost_milli : 0u;
    c->segmentation_rank = seg_rank;
    c->bidirectional_support = bidir;

    uint32_t lid = is_prefix_anchor ? anchor_id : comp_id;
    uint32_t rid = is_prefix_anchor ? comp_id : anchor_id;
    c->rank_score = score_candidate(idx, lid, rid, op, source_cost, seg_rank, bidir, (uint16_t)nlen);
    return true;
}

/* Select up to `k` lowest-cost (highest-frequency) edges without sorting in place */
static uint32_t pick_top_edges(const comp_edge_t *edges, uint32_t n, comp_edge_t *out, uint32_t k) {
    uint32_t m = 0;
    for (uint32_t i = 0; i < n; i++) {
        if (m < k) {
            out[m++] = edges[i];
            uint32_t j = m - 1u;
            while (j > 0 && out[j].source_cost_milli < out[j - 1u].source_cost_milli) {
                comp_edge_t tmp = out[j];
                out[j] = out[j - 1u];
                out[j - 1u] = tmp;
                j--;
            }
        } else if (edges[i].source_cost_milli < out[k - 1u].source_cost_milli) {
            out[k - 1u] = edges[i];
            uint32_t j = k - 1u;
            while (j > 0 && out[j].source_cost_milli < out[j - 1u].source_cost_milli) {
                comp_edge_t tmp = out[j];
                out[j] = out[j - 1u];
                out[j - 1u] = tmp;
                j--;
            }
        }
    }
    return m;
}

static int cmp_edge_by_cost(const void *pa, const void *pb) {
    const comp_edge_t *a = (const comp_edge_t *)pa;
    const comp_edge_t *b = (const comp_edge_t *)pb;
    if (a->source_cost_milli != b->source_cost_milli) {
        return (a->source_cost_milli < b->source_cost_milli) ? -1 : 1;
    }
    return (a->partner_id < b->partner_id) ? -1 : (a->partner_id > b->partner_id ? 1 : 0);
}

static int cmp_cand_desc(const void *pa, const void *pb) {
    const comp_candidate_t *a = (const comp_candidate_t *)pa;
    const comp_candidate_t *b = (const comp_candidate_t *)pb;
    if (a->rank_score > b->rank_score) return -1;
    if (a->rank_score < b->rank_score) return 1;
    return strcmp(a->name, b->name);
}

size_t comp_generate_candidates(const comp_index_t *idx, uint32_t anchor_id,
                                const comp_gen_opts_t *opts,
                                comp_candidate_t *out, size_t out_cap) {
    if (anchor_id >= idx->vocab_size || out_cap == 0) return 0;

    comp_gen_opts_t def_opts;
    if (!opts) {
        comp_gen_opts_init(&def_opts);
        opts = &def_opts;
    }

    const comp_token_t *anc = &idx->tokens[anchor_id];
    const char *astr = idx->lex->arena + anc->offset;
    uint16_t alen = anc->byte_len;

    cand_list_t cl = { NULL, 0, 0 };
    char buf[256];

    /* Copy & sort edges by source frequency (lowest cost first) */
    uint32_t nr = anc->num_right;
    uint32_t nl = anc->num_left;
    comp_edge_t *re_sorted = nr ? (comp_edge_t *)malloc(nr * sizeof(comp_edge_t)) : NULL;
    comp_edge_t *le_sorted = nl ? (comp_edge_t *)malloc(nl * sizeof(comp_edge_t)) : NULL;
    if (nr && re_sorted) {
        memcpy(re_sorted, anc->right_edges, nr * sizeof(comp_edge_t));
        qsort(re_sorted, nr, sizeof(comp_edge_t), cmp_edge_by_cost);
    }
    if (nl && le_sorted) {
        memcpy(le_sorted, anc->left_edges, nl * sizeof(comp_edge_t));
        qsort(le_sorted, nl, sizeof(comp_edge_t), cmp_edge_by_cost);
    }

    /* 0. Observed 2-part compounds (or 3+-part adjacent pair reductions) */
    for (uint32_t i = 0; i < nr && i < opts->max_per_op; i++) {
        uint16_t plen = 0;
        const char *ps = comp_index_token_str(idx, re_sorted[i].partner_id, &plen);
        if (alen + plen < sizeof(buf)) {
            memcpy(buf, astr, alen);
            memcpy(buf + alen, ps, plen);
            uint32_t obs_id = comp_index_lookup_id(idx, buf, alen + plen);
            bool is_obs = (obs_id != UINT32_MAX && !(idx->held_out_mask && idx->held_out_mask[obs_id]));
            comp_op_t op = is_obs ? COMP_OP_OBSERVED : COMP_OP_REDUCTION;
            bool bidir = has_partner_sorted(anc->left_edges, nl, re_sorted[i].partner_id);
            cand_list_push(idx, &cl, buf, alen + plen, anchor_id, re_sorted[i].partner_id,
                           UINT32_MAX, re_sorted[i].source_id, op, true,
                           re_sorted[i].source_cost_milli, re_sorted[i].seg_rank, bidir, opts);
        }
    }
    for (uint32_t i = 0; i < nl && i < opts->max_per_op; i++) {
        uint16_t plen = 0;
        const char *ps = comp_index_token_str(idx, le_sorted[i].partner_id, &plen);
        if (plen + alen < sizeof(buf)) {
            memcpy(buf, ps, plen);
            memcpy(buf + plen, astr, alen);
            uint32_t obs_id = comp_index_lookup_id(idx, buf, plen + alen);
            bool is_obs = (obs_id != UINT32_MAX && !(idx->held_out_mask && idx->held_out_mask[obs_id]));
            comp_op_t op = is_obs ? COMP_OP_OBSERVED : COMP_OP_REDUCTION;
            bool bidir = has_partner_sorted(anc->right_edges, nr, le_sorted[i].partner_id);
            cand_list_push(idx, &cl, buf, plen + alen, anchor_id, le_sorted[i].partner_id,
                           UINT32_MAX, le_sorted[i].source_id, op, false,
                           le_sorted[i].source_cost_milli, le_sorted[i].seg_rank, bidir, opts);
        }
    }

    /* 1. Permutation: x+t -> t+x, t+x -> x+t */
    uint32_t perm_cnt = 0;
    for (uint32_t i = 0; i < nl && perm_cnt < opts->max_per_op; i++) {
        uint32_t pid = le_sorted[i].partner_id;
        if (pid == anchor_id) continue;
        uint16_t plen = 0;
        const char *ps = comp_index_token_str(idx, pid, &plen);
        if (alen + plen < sizeof(buf)) {
            memcpy(buf, astr, alen);
            memcpy(buf + alen, ps, plen);
            if (cand_list_push(idx, &cl, buf, alen + plen, anchor_id, pid, UINT32_MAX,
                               le_sorted[i].source_id, COMP_OP_PERMUTATION, true,
                               le_sorted[i].source_cost_milli, le_sorted[i].seg_rank, false, opts)) {
                perm_cnt++;
            }
        }
    }
    for (uint32_t i = 0; i < nr && perm_cnt < opts->max_per_op; i++) {
        uint32_t pid = re_sorted[i].partner_id;
        if (pid == anchor_id) continue;
        uint16_t plen = 0;
        const char *ps = comp_index_token_str(idx, pid, &plen);
        if (plen + alen < sizeof(buf)) {
            memcpy(buf, ps, plen);
            memcpy(buf + plen, astr, alen);
            if (cand_list_push(idx, &cl, buf, plen + alen, anchor_id, pid, UINT32_MAX,
                               re_sorted[i].source_id, COMP_OP_PERMUTATION, false,
                               re_sorted[i].source_cost_milli, re_sorted[i].seg_rank, false, opts)) {
                perm_cnt++;
            }
        }
    }

    /* 2. Substitution / Cross-composition via highest-frequency co-occurring partners */
    uint32_t sub_cnt = 0;
    uint32_t seed_limit = (nr < 16u) ? nr : 16u;
    for (uint32_t i = 0; i < seed_limit && sub_cnt < opts->max_per_op; i++) {
        uint32_t c_id = re_sorted[i].partner_id;
        const comp_token_t *ctk = &idx->tokens[c_id];
        comp_edge_t top_a[8];
        uint32_t alt_anchors = pick_top_edges(ctk->left_edges, ctk->num_left, top_a, 8u);
        for (uint32_t a = 0; a < alt_anchors && sub_cnt < opts->max_per_op; a++) {
            uint32_t a2 = top_a[a].partner_id;
            if (a2 == anchor_id) continue;
            const comp_token_t *a2tk = &idx->tokens[a2];
            comp_edge_t top_r[8];
            uint32_t alt_r = pick_top_edges(a2tk->right_edges, a2tk->num_right, top_r, 8u);
            for (uint32_t k = 0; k < alt_r && sub_cnt < opts->max_per_op; k++) {
                uint32_t c2 = top_r[k].partner_id;
                if (c2 == anchor_id || c2 == c_id) continue;
                uint16_t c2len = 0;
                const char *c2s = comp_index_token_str(idx, c2, &c2len);
                if (alen + c2len < sizeof(buf)) {
                    memcpy(buf, astr, alen);
                    memcpy(buf + alen, c2s, c2len);
                    cand_list_push(idx, &cl, buf, alen + c2len, anchor_id, c2, c_id,
                                   top_r[k].source_id, COMP_OP_SUBSTITUTION, true,
                                   top_r[k].source_cost_milli, top_r[k].seg_rank, false, opts);
                    sub_cnt++;
                }
            }
        }
    }

    seed_limit = (nl < 16u) ? nl : 16u;
    for (uint32_t i = 0; i < seed_limit && sub_cnt < opts->max_per_op; i++) {
        uint32_t c_id = le_sorted[i].partner_id;
        const comp_token_t *ctk = &idx->tokens[c_id];
        comp_edge_t top_a[8];
        uint32_t alt_anchors = pick_top_edges(ctk->right_edges, ctk->num_right, top_a, 8u);
        for (uint32_t a = 0; a < alt_anchors && sub_cnt < opts->max_per_op; a++) {
            uint32_t a2 = top_a[a].partner_id;
            if (a2 == anchor_id) continue;
            const comp_token_t *a2tk = &idx->tokens[a2];
            comp_edge_t top_l[8];
            uint32_t alt_l = pick_top_edges(a2tk->left_edges, a2tk->num_left, top_l, 8u);
            for (uint32_t k = 0; k < alt_l && sub_cnt < opts->max_per_op; k++) {
                uint32_t c2 = top_l[k].partner_id;
                if (c2 == anchor_id || c2 == c_id) continue;
                uint16_t c2len = 0;
                const char *c2s = comp_index_token_str(idx, c2, &c2len);
                if (c2len + alen < sizeof(buf)) {
                    memcpy(buf, c2s, c2len);
                    memcpy(buf + c2len, astr, alen);
                    cand_list_push(idx, &cl, buf, c2len + alen, anchor_id, c2, c_id,
                                   top_l[k].source_id, COMP_OP_CROSS_COMPOSITION, false,
                                   top_l[k].source_cost_milli, top_l[k].seg_rank, false, opts);
                    sub_cnt++;
                }
            }
        }
    }

    /* 3. Composition with globally productive tokens */
    uint32_t comp_cnt = 0;
    uint32_t prod_limit = idx->vocab_size < 256u ? idx->vocab_size : 256u;
    for (uint32_t pi = 0; pi < prod_limit && comp_cnt < opts->max_per_op; pi++) {
        uint32_t pid = idx->top_prod_ids[pi];
        if (idx->tokens[pid].total_prod == 0u) break;
        if (pid == anchor_id) continue;
        uint16_t plen = 0;
        const char *ps = comp_index_token_str(idx, pid, &plen);
        if (alen + plen < sizeof(buf)) {
            memcpy(buf, astr, alen);
            memcpy(buf + alen, ps, plen);
            cand_list_push(idx, &cl, buf, alen + plen, anchor_id, pid, UINT32_MAX,
                           UINT32_MAX, COMP_OP_COMPOSITION, true, 0u, 0u, false, opts);
            memcpy(buf, ps, plen);
            memcpy(buf + plen, astr, alen);
            cand_list_push(idx, &cl, buf, plen + alen, anchor_id, pid, UINT32_MAX,
                           UINT32_MAX, COMP_OP_COMPOSITION, false, 0u, 0u, false, opts);
            comp_cnt += 2u;
        }
    }

    /* 4. Expansion (anchor + c1 + c2) via top-frequency right partners */
    uint32_t exp_cnt = 0;
    uint32_t exp_seeds = (nr < 8u) ? nr : 8u;
    for (uint32_t i = 0; i < exp_seeds && exp_cnt < opts->max_per_op / 2u; i++) {
        uint32_t c1 = re_sorted[i].partner_id;
        const comp_token_t *c1tk = &idx->tokens[c1];
        uint16_t c1len = 0;
        const char *c1s = comp_index_token_str(idx, c1, &c1len);
        comp_edge_t top_r2[4];
        uint32_t r2lim = pick_top_edges(c1tk->right_edges, c1tk->num_right, top_r2, 4u);
        for (uint32_t k = 0; k < r2lim; k++) {
            uint32_t c2 = top_r2[k].partner_id;
            if (c2 == anchor_id || c2 == c1) continue;
            uint16_t c2len = 0;
            const char *c2s = comp_index_token_str(idx, c2, &c2len);
            if (alen + c1len + c2len < sizeof(buf)) {
                memcpy(buf, astr, alen);
                memcpy(buf + alen, c1s, c1len);
                memcpy(buf + alen + c1len, c2s, c2len);
                cand_list_push(idx, &cl, buf, alen + c1len + c2len, anchor_id, c1, c2,
                               re_sorted[i].source_id, COMP_OP_EXPANSION, true,
                               re_sorted[i].source_cost_milli, re_sorted[i].seg_rank, false, opts);
                exp_cnt++;
            }
        }
    }

    /* 5. Reduction from 3-segment compounds containing anchor */
    uint32_t red_cnt = 0;
    for (size_t ti = 0; ti < idx->num_tris && red_cnt < opts->max_per_op / 2u; ti++) {
        const comp_tri_t *tr = &idx->tris[ti];
        if (tr->comp_ids[0] == anchor_id) {
            uint16_t rlen = 0;
            const char *rs = comp_index_token_str(idx, tr->comp_ids[2], &rlen);
            if (alen + rlen < sizeof(buf)) {
                memcpy(buf, astr, alen);
                memcpy(buf + alen, rs, rlen);
                cand_list_push(idx, &cl, buf, alen + rlen, anchor_id, tr->comp_ids[2],
                               tr->comp_ids[1], tr->source_id, COMP_OP_REDUCTION, true,
                               tr->source_cost_milli, tr->seg_rank, false, opts);
                red_cnt++;
            }
        } else if (tr->comp_ids[2] == anchor_id) {
            uint16_t llen = 0;
            const char *ls = comp_index_token_str(idx, tr->comp_ids[0], &llen);
            if (llen + alen < sizeof(buf)) {
                memcpy(buf, ls, llen);
                memcpy(buf + llen, astr, alen);
                cand_list_push(idx, &cl, buf, llen + alen, anchor_id, tr->comp_ids[0],
                               tr->comp_ids[1], tr->source_id, COMP_OP_REDUCTION, false,
                               tr->source_cost_milli, tr->seg_rank, false, opts);
                red_cnt++;
            }
        }
    }

    free(re_sorted);
    free(le_sorted);

    if (cl.count > 1) {
        qsort(cl.arr, cl.count, sizeof(comp_candidate_t), cmp_cand_desc);
    }

    size_t emit = cl.count;
    if (opts->max_candidates > 0 && emit > opts->max_candidates) emit = opts->max_candidates;
    if (emit > out_cap) emit = out_cap;
    if (emit > 0) memcpy(out, cl.arr, emit * sizeof(comp_candidate_t));
    free(cl.arr);
    return emit;
}
