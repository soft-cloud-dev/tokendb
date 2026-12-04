#ifndef TOKENDB_COMPOUND_H
#define TOKENDB_COMPOUND_H

#include "viterbi.h"

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef enum {
    COMP_OP_OBSERVED = 0,
    COMP_OP_PERMUTATION = 1,
    COMP_OP_SUBSTITUTION = 2,
    COMP_OP_COMPOSITION = 3,
    COMP_OP_CROSS_COMPOSITION = 4,
    COMP_OP_EXPANSION = 5,
    COMP_OP_REDUCTION = 6
} comp_op_t;

const char *comp_op_name(comp_op_t op);

typedef struct {
    uint32_t partner_id;
    uint32_t source_id;
    uint16_t source_cost_milli;
    uint8_t  seg_rank;
    uint8_t  num_segs;
} comp_edge_t;

typedef struct {
    uint32_t comp_ids[3];
    uint32_t source_id;
    uint16_t source_cost_milli;
    uint8_t  seg_rank;
} comp_tri_t;

typedef struct {
    uint32_t vit_slot;
    uint32_t offset;
    uint16_t byte_len;
    uint16_t cost_milli;
    uint8_t  cp_len;

    /* Recognized boundary productivity */
    uint32_t left_prod;   /* L(t) */
    uint32_t right_prod;  /* R(t) */
    uint32_t total_prod;  /* P(t) = L(t) + R(t) */
    uint32_t bidir_count; /* |{x : x->t and t->x}| */
    double   directionality; /* D(t) = (R - L) / (R + L) */
    double   reversal_rate;

    /* Raw substring match productivity (for comparison) */
    uint32_t raw_left_prod;
    uint32_t raw_right_prod;

    /* Adjacency lists (edges where this token appears at a recognized boundary) */
    comp_edge_t *left_edges;
    uint32_t num_left;
    uint32_t cap_left;

    comp_edge_t *right_edges;
    uint32_t num_right;
    uint32_t cap_right;
} comp_token_t;

typedef struct {
    const vit_lexicon_t *lex;
    comp_token_t *tokens;
    uint32_t vocab_size;
    uint32_t *slot_to_id;    /* maps vit_lexicon_t slot -> token_id (UINT32_MAX if empty) */
    uint32_t *top_prod_ids;  /* token_ids sorted descending by total_prod */
    comp_tri_t *tris;
    size_t num_tris;
    size_t cap_tris;
    uint64_t total_boundary_compounds;
    uint64_t total_raw_compounds;
    uint64_t total_directed_edges;
    const uint8_t *held_out_mask; /* optional mask of size vocab_size */
} comp_index_t;

typedef struct {
    char     name[128];
    uint16_t name_len;
    uint32_t anchor_id;
    uint32_t component_id;
    uint32_t extra_id;      /* UINT32_MAX if 2-component */
    uint32_t source_id;     /* UINT32_MAX if none */
    comp_op_t op;
    bool     is_prefix_anchor; /* true => anchor + component, false => component + anchor */
    uint16_t source_cost_milli;
    uint32_t component_cost_milli;
    bool     observed;
    uint16_t observed_cost_milli;
    uint8_t  segmentation_rank;
    bool     bidirectional_support;
    double   rank_score;
} comp_candidate_t;

typedef struct {
    uint32_t max_candidates;   /* max total returned (default 200) */
    uint32_t max_per_op;       /* cap per op (default 100) */
    uint32_t op_mask;          /* bitmask of (1u << comp_op_t), 0 = all */
    bool     include_observed;
    bool     include_generated;
} comp_gen_opts_t;

void comp_gen_opts_init(comp_gen_opts_t *opts);

bool comp_index_build(comp_index_t *idx, const vit_lexicon_t *lex,
                      const vit_params_t *vit_params, const uint8_t *held_out_mask);
void comp_index_free(comp_index_t *idx);

/* Lookup token_id by exact UTF-8 bytes; returns UINT32_MAX if not found. */
uint32_t comp_index_lookup_id(const comp_index_t *idx, const char *s, size_t len);
const char *comp_index_token_str(const comp_index_t *idx, uint32_t id, uint16_t *len_out);

/* Generates and ranks candidates for `anchor_id`. Returns count written to `out`. */
size_t comp_generate_candidates(const comp_index_t *idx, uint32_t anchor_id,
                                const comp_gen_opts_t *opts,
                                comp_candidate_t *out, size_t out_cap);

/* Directional score predicting P(a+b) vs P(b+a): >0 favors a+b, <0 favors b+a. */
double comp_directional_score(const comp_index_t *idx, uint32_t a_id, uint32_t b_id);

#ifdef __cplusplus
}
#endif

#endif /* TOKENDB_COMPOUND_H */
