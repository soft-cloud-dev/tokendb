#include "lexicon.h"

#include <stdlib.h>
#include <string.h>
#include <time.h>

static double thread_cpu_seconds(void) {
    struct timespec ts;
#ifdef CLOCK_THREAD_CPUTIME_ID
    if (clock_gettime(CLOCK_THREAD_CPUTIME_ID, &ts) == 0) {
        return (double)ts.tv_sec + (double)ts.tv_nsec * 1e-9;
    }
#endif
    return 0.0;
}

bool lex_cpu_worker_init(lex_cpu_worker_t *w, uint32_t worker_id, const lex_config_t *cfg,
                         uint64_t ht_budget_bytes, lex_reducer_t *reducer,
                         lex_holdout_writer_t *holdout) {
    memset(w, 0, sizeof(*w));
    w->worker_id = worker_id;
    w->cfg = cfg;
    w->reducer = reducer;
    w->holdout = holdout;

    if (!lex_extract_ctx_init(&w->extract)) return false;

    size_t init_cap = 16384;
    size_t init_arena = 262144;
    if (!lex_ht_init(&w->ht, init_cap, init_arena, ht_budget_bytes, cfg->force_hash_collision)) {
        lex_extract_ctx_free(&w->extract);
        return false;
    }

    if (holdout) {
        w->ho_cap = 512;
        w->ho_offsets = (uint32_t *)malloc(w->ho_cap * sizeof(uint32_t));
        w->ho_lengths = (uint32_t *)malloc(w->ho_cap * sizeof(uint32_t));
        if (!w->ho_offsets || !w->ho_lengths) {
            lex_cpu_worker_free(w);
            return false;
        }
    }
    return true;
}

void lex_cpu_worker_free(lex_cpu_worker_t *w) {
    lex_extract_ctx_free(&w->extract);
    lex_ht_free(&w->ht);
    free(w->ho_offsets);
    free(w->ho_lengths);
    memset(w, 0, sizeof(*w));
}

bool lex_cpu_worker_process_batch(lex_cpu_worker_t *w, const lex_batch_t *batch, uint64_t batch_id) {
    double t0 = thread_cpu_seconds();
    const lex_config_t *cfg = w->cfg;
    size_t ho_count = 0;

    for (uint32_t i = 0; i < batch->num_handles; i++) {
        const char *h = batch->data + batch->offsets[i];
        uint32_t hlen = batch->lengths[i];
        w->total_handles++;

        if (!lex_extract_handle(&w->extract, h, hlen, cfg->min_word_len, cfg->max_word_len)) {
            return false;
        }
        if (w->extract.count == 0) continue;

        w->candidate_handles++;
        if (cfg->holdout_mod > 0 && (lex_crc32((const uint8_t *)h, hlen) % cfg->holdout_mod) == 0) {
            w->holdout_seen++;
            if (w->holdout) {
                if (ho_count == w->ho_cap) {
                    size_t ncap = w->ho_cap * 2;
                    uint32_t *no = (uint32_t *)realloc(w->ho_offsets, ncap * sizeof(uint32_t));
                    uint32_t *nl = (uint32_t *)realloc(w->ho_lengths, ncap * sizeof(uint32_t));
                    if (!no || !nl) {
                        if (no) w->ho_offsets = no;
                        if (nl) w->ho_lengths = nl;
                        return false;
                    }
                    w->ho_offsets = no;
                    w->ho_lengths = nl;
                    w->ho_cap = ncap;
                }
                w->ho_offsets[ho_count] = (uint32_t)batch->offsets[i];
                w->ho_lengths[ho_count] = hlen;
                ho_count++;
            }
            continue;
        }

        w->train_handles++;
        for (size_t wi = 0; wi < w->extract.count; wi++) {
            const lex_word_t *word = &w->extract.words[wi];
            lex_ht_status_t st = lex_ht_add(&w->ht, word->bytes, word->byte_length,
                                            word->codepoint_length, 1);
            if (st == LEX_HT_OOM_BUDGET) {
                if (w->ht.count == 0) {
                    return false;
                }
                if (!lex_reducer_spill_ht(w->reducer, &w->ht)) {
                    return false;
                }
                lex_ht_reset(&w->ht);
                st = lex_ht_add(&w->ht, word->bytes, word->byte_length,
                                word->codepoint_length, 1);
            }
            if (st != LEX_HT_OK) {
                return false;
            }
        }
    }

    if (w->holdout) {
        if (!lex_holdout_submit_batch(w->holdout, batch_id, batch->data,
                                      w->ho_offsets, w->ho_lengths, ho_count, NULL)) {
            return false;
        }
    }

    double t1 = thread_cpu_seconds();
    if (t1 >= t0) w->cpu_time_sec += (t1 - t0);
    return true;
}

bool lex_cpu_worker_finish(lex_cpu_worker_t *w) {
    if (w->ht.count == 0) return true;
    /* If spills already happened, keep remaining memory usage low by spilling or registering directly.
       Registering directly avoids extra disk I/O since worker ht stays alive until finalize completes. */
    return lex_reducer_add_ht(w->reducer, &w->ht);
}
