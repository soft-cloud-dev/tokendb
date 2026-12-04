#ifndef TOKENDB_VITERBI_H
#define TOKENDB_VITERBI_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define VIT_MAX_CPS 256u
#define VIT_MAX_K   32u

typedef struct {
    uint64_t hash;
    uint32_t offset;
    uint16_t byte_len;
    uint16_t cost_milli;
    uint8_t  cp_len;
    uint8_t  _pad[3];
} vit_entry_t;

typedef struct {
    vit_entry_t *entries;
    size_t capacity;
    size_t count;
    char *arena;
    size_t arena_used;
    size_t arena_cap;
    uint32_t max_wlen;
} vit_lexicon_t;

typedef struct {
    uint32_t oov_base_milli;  /* alpha */
    uint32_t oov_char_milli;  /* beta */
    uint32_t split_pen_milli; /* lambda per split boundary */
    uint32_t short_pen_milli; /* gamma per known 2-cp token */
    uint32_t min_word_len;    /* default 2 */
    uint32_t top_k;           /* 1..VIT_MAX_K */
} vit_params_t;

typedef struct {
    uint16_t start_cp;
    uint16_t end_cp;
    uint16_t start_byte;
    uint16_t end_byte;
    uint16_t token_cost_milli;
    uint8_t  is_known;
} vit_segment_t;

typedef struct {
    uint32_t total_score_milli;
    uint32_t known_cost_milli;
    uint16_t split_count;
    uint16_t short_count;
    uint16_t oov_chars;
    uint16_t num_segments;
    vit_segment_t segments[VIT_MAX_CPS];
} vit_path_t;

void vit_params_init_defaults(vit_params_t *p);
bool vit_lexicon_load(vit_lexicon_t *lex, const char *path);
void vit_lexicon_free(vit_lexicon_t *lex);
int32_t vit_lexicon_lookup(const vit_lexicon_t *lex, const char *s, size_t len);

/* Segments UTF-8 lowercase string `s` (of byte length `blen`) into up to `params->top_k` paths.
 * Returns number of paths populated in `out_paths` (sorted ascending by total_score_milli). */
size_t vit_segment_topk(const vit_lexicon_t *lex, const vit_params_t *params,
                        const char *s, size_t blen,
                        vit_path_t *out_paths, size_t out_cap);

#ifdef __cplusplus
}
#endif

#endif /* TOKENDB_VITERBI_H */
