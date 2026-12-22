#include "lexicon.h"
#include "viterbi.h"
#include "compound.h"

#include <assert.h>
#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

static void test_crc32_vectors(void) {
    lex_crc32_init();
    assert(lex_crc32((const uint8_t *)"123456789", 9) == 0xCBF43926u);
    assert(lex_crc32((const uint8_t *)"", 0) == 0x00000000u);
    assert(lex_crc32((const uint8_t *)"blue-car", 8) == 1810067997u);
    printf("PASS: unit_crc32\n");
}

static void test_checked_arithmetic_and_overflow(void) {
    uint64_t out = 0;
    assert(lex_add_u64(10, 20, &out) && out == 30);
    assert(!lex_add_u64(UINT64_MAX, 1, &out));
    assert(!lex_add_u64(UINT64_MAX - 5, 6, &out));

    lex_hash_table_t ht;
    assert(lex_ht_init(&ht, 1024, 4096, 1024 * 1024, false));
    assert(lex_ht_add(&ht, "overflow", 8, 8, UINT64_MAX - 1) == LEX_HT_OK);
    assert(lex_ht_add(&ht, "overflow", 8, 8, 2) == LEX_HT_ERR_OVERFLOW);
    lex_ht_free(&ht);
    printf("PASS: unit_overflow_checks\n");
}

static void test_hash_table_collisions(void) {
    lex_hash_table_t ht;
    /* Force every key to the exact same 64-bit hash */
    assert(lex_ht_init(&ht, 1024, 8192, 1024 * 1024, true));
    for (int i = 0; i < 300; i++) {
        char buf[32];
        int len = snprintf(buf, sizeof(buf), "word%03d", i);
        for (int rep = 0; rep < (i % 5) + 1; rep++) {
            assert(lex_ht_add(&ht, buf, (uint16_t)len, (uint16_t)len, 1) == LEX_HT_OK);
        }
    }
    assert(ht.count == 300);

    uint32_t *idx = NULL;
    assert(lex_ht_sorted_indices(&ht, &idx));
    for (size_t i = 0; i < ht.count; i++) {
        const lex_entry_t *e = &ht.entries[idx[i]];
        char expected[32];
        int elen = snprintf(expected, sizeof(expected), "word%03zu", i);
        assert(e->byte_length == (uint16_t)elen);
        assert(memcmp(ht.arena + e->key_offset, expected, (size_t)elen) == 0);
        assert(e->count == (uint64_t)((i % 5) + 1));
    }
    free(idx);
    lex_ht_free(&ht);
    printf("PASS: unit_hash_collisions\n");
}

static void test_quantize_boundaries(void) {
    /* p = 1.0 -> cost 0 -> 0 */
    assert(lex_quantize_cost_milli(100, 100, 0.5) == 0);
    /* Rationals within 1e-12 tie tolerance around 0.5, 1.5, 2.5 -> round to even */
    assert(lex_quantize_cost_milli(7775364ULL, 9983765ULL, 0.5) == 0);     /* 0.5 -> 0 (even) */
    assert(lex_quantize_cost_milli(4273837ULL, 9047713ULL, 0.5) == 1000);  /* 1.5 -> 2 (even) */
    assert(lex_quantize_cost_milli(734231ULL, 2562718ULL, 0.5) == 1000);   /* 2.5 -> 2 (even) */
    /* Just outside tie tolerance */
    uint64_t n = 1000000000ULL;
    uint64_t c_hi = (uint64_t)llround(exp(-0.25) * (double)n); /* q = 0.5 + 1.8e-10 > 0.5 + 1e-12 */
    assert(lex_quantize_cost_milli(c_hi, n, 0.5) == 500);
    assert(lex_quantize_cost_milli(c_hi + 1, n, 0.5) == 0);
    printf("PASS: unit_quantize\n");
}

static void test_multilevel_fanin_merge(void) {
    char tmpdir[] = "/tmp/tokendb_unit_merge_XXXXXX";
    assert(mkdtemp(tmpdir) != NULL);

    char out_path[256];
    snprintf(out_path, sizeof(out_path), "%s/out.tsv", tmpdir);

    lex_config_t cfg;
    lex_config_init_defaults(&cfg);
    cfg.k_lex = 1;
    cfg.k_lex_two_char = 1;
    cfg.spill_dir = tmpdir;
    cfg.output_path = out_path;

    lex_reducer_t red;
    assert(lex_reducer_init(&red, &cfg));

    /* Create 140 (> 64 * 2) distinct sorted run files to force multi-pass bounded fan-in merge */
    for (int r = 0; r < 140; r++) {
        lex_hash_table_t ht;
        assert(lex_ht_init(&ht, 32, 1024, 1024 * 1024, false));
        assert(lex_ht_add(&ht, "alpha", 5, 5, 1) == LEX_HT_OK);
        assert(lex_ht_add(&ht, "beta", 4, 4, 2) == LEX_HT_OK);
        assert(lex_reducer_spill_ht(&red, &ht));
        lex_ht_free(&ht);
    }

    lex_stats_t st;
    memset(&st, 0, sizeof(st));
    assert(lex_reducer_finalize(&red, &st));
    assert(st.total_observations == 140ULL * 3ULL);
    assert(st.vocab_size == 2);
    assert(st.spill_runs > 140);

    FILE *fp = fopen(out_path, "r");
    assert(fp != NULL);
    char line[128];
    assert(fgets(line, sizeof(line), fp) != NULL);
    assert(strncmp(line, "alpha\t", 6) == 0);
    assert(fgets(line, sizeof(line), fp) != NULL);
    assert(strncmp(line, "beta\t", 5) == 0);
    assert(fgets(line, sizeof(line), fp) == NULL);
    fclose(fp);

    lex_reducer_free(&red);
    unlink(out_path);
    rmdir(tmpdir);
    printf("PASS: unit_multilevel_merge\n");
}

static void test_viterbi_topk(void) {
    char tmp[] = "/tmp/tokendb_vit_test_XXXXXX";
    int fd = mkstemp(tmp);
    assert(fd >= 0);
    FILE *fp = fdopen(fd, "w");
    assert(fp != NULL);
    fprintf(fp, "cloud\t7500\ncloudtech\t13000\ntech\t6000\nab\t8000\ncd\t8000\n");
    fclose(fp);

    vit_lexicon_t lex;
    assert(vit_lexicon_load(&lex, tmp));
    unlink(tmp);

    vit_params_t p;
    vit_params_init_defaults(&p);
    p.top_k = 5;

    vit_path_t paths[5];
    size_t n = vit_segment_topk(&lex, &p, "cloudtech", 9, paths, 5);
    assert(n >= 2);
    /* Rank 1: cloudtech (13000 + 0 split = 13000) */
    assert(paths[0].num_segments == 1);
    assert(paths[0].total_score_milli == 13000u);
    assert(paths[0].known_cost_milli == 13000u);
    assert(paths[0].split_count == 0u);
    /* Rank 2: cloud + tech (7500 + 6000 + 1000 split = 14500) */
    assert(paths[1].num_segments == 2);
    assert(paths[1].total_score_milli == 14500u);
    assert(paths[1].known_cost_milli == 13500u);
    assert(paths[1].split_count == 1u);

    /* Short-token penalty test on "abcd" (two 2-char tokens ab+cd) */
    p.short_pen_milli = 500u;
    n = vit_segment_topk(&lex, &p, "abcd", 4, paths, 5);
    assert(n >= 1);
    assert(paths[0].num_segments == 2);
    assert(paths[0].short_count == 2);
    /* 8000 + 8000 + 1000 (split) + 2*500 (short) = 18000 */
    assert(paths[0].total_score_milli == 18000u);

    vit_lexicon_free(&lex);
    printf("PASS: unit_viterbi_topk\n");
}

typedef struct {
    uint32_t score;
    uint16_t n_segs;
    uint16_t ends[16];
    uint8_t known[16];
} exh_path_t;

static int cmp_exh(const void *pa, const void *pb) {
    const exh_path_t *a = (const exh_path_t *)pa;
    const exh_path_t *b = (const exh_path_t *)pb;
    if (a->score < b->score) return -1;
    if (a->score > b->score) return 1;
    return 0;
}

static void enum_dfs(const vit_lexicon_t *lex, const vit_params_t *p,
                     const char *s, size_t n, size_t pos, bool prev_oov,
                     uint32_t cur_score, uint16_t depth,
                     uint16_t *ends, uint8_t *known,
                     exh_path_t *out, size_t *out_n, size_t out_cap) {
    if (pos == n) {
        if (*out_n < out_cap) {
            exh_path_t *e = &out[(*out_n)++];
            e->score = cur_score;
            e->n_segs = depth;
            for (uint16_t i = 0; i < depth; i++) {
                e->ends[i] = ends[i];
                e->known[i] = known[i];
            }
        }
        return;
    }
    uint32_t bpen = (pos > 0) ? p->split_pen_milli : 0u;
    for (size_t nxt = pos + 1; nxt <= n; nxt++) {
        size_t slen = nxt - pos;
        /* OOV transition (only if prev was NOT OOV and span meets min_oov_len) */
        size_t min_oov = (p->min_word_len >= 2u) ? p->min_word_len : 1u;
        if (!prev_oov && slen >= min_oov) {
            ends[depth] = (uint16_t)nxt;
            known[depth] = 0;
            uint32_t oc = p->oov_base_milli + (uint32_t)slen * p->oov_char_milli;
            enum_dfs(lex, p, s, n, nxt, true, cur_score + bpen + oc, depth + 1,
                     ends, known, out, out_n, out_cap);
        }
        /* Known transition */
        if (slen >= p->min_word_len) {
            int32_t wc = vit_lexicon_lookup(lex, s + pos, slen);
            if (wc >= 0) {
                ends[depth] = (uint16_t)nxt;
                known[depth] = 1;
                uint32_t sp = (slen == 2u) ? p->short_pen_milli : 0u;
                enum_dfs(lex, p, s, n, nxt, false, cur_score + bpen + (uint32_t)wc + sp, depth + 1,
                         ends, known, out, out_n, out_cap);
            }
        }
    }
}

static void test_viterbi_exhaustive_vs_topk(void) {
    char tmp[] = "/tmp/tokendb_vit_exh_XXXXXX";
    int fd = mkstemp(tmp);
    assert(fd >= 0);
    FILE *fp = fdopen(fd, "w");
    assert(fp != NULL);
    /* Equal-score ties (ab+cd vs abcd vs abc+d? ab=5000, cd=5000, bc=5000, abcd=11000) */
    fprintf(fp, "ab\t5000\ncd\t5000\nbc\t5000\nabc\t7000\nbcd\t7000\nabcd\t11000\nxyz\t14000\n");
    fclose(fp);

    vit_lexicon_t lex;
    assert(vit_lexicon_load(&lex, tmp));
    unlink(tmp);

    const char *inputs[] = {"abcd", "abxcd", "abxyz"};
    uint32_t ks[] = {1, 3, 5, 10};
    exh_path_t exh[4096];

    for (size_t ii = 0; ii < 3; ii++) {
        const char *s = inputs[ii];
        size_t slen = strlen(s);
        for (size_t ki = 0; ki < 4; ki++) {
            vit_params_t p;
            vit_params_init_defaults(&p);
            p.oov_base_milli = 6000;
            p.oov_char_milli = 2500;
            p.split_pen_milli = 1000;
            p.short_pen_milli = 500;
            p.top_k = ks[ki];

            size_t exh_n = 0;
            uint16_t ends[16];
            uint8_t known[16];
            enum_dfs(&lex, &p, s, slen, 0, false, 0, 0, ends, known, exh, &exh_n, 4096);
            qsort(exh, exh_n, sizeof(exh_path_t), cmp_exh);

            vit_path_t got[16];
            size_t got_n = vit_segment_topk(&lex, &p, s, slen, got, 16);
            size_t exp_n = exh_n < ks[ki] ? exh_n : ks[ki];
            assert(got_n == exp_n);

            /* Verify exact scores match top-K exhaustive scores and paths are all unique */
            for (size_t r = 0; r < got_n; r++) {
                assert(got[r].total_score_milli == exh[r].score);
                if (r > 0) assert(got[r].total_score_milli >= got[r - 1].total_score_milli);
                for (size_t prev_r = 0; prev_r < r; prev_r++) {
                    bool identical = (got[r].num_segments == got[prev_r].num_segments);
                    if (identical) {
                        for (uint16_t sg = 0; sg < got[r].num_segments; sg++) {
                            if (got[r].segments[sg].end_cp != got[prev_r].segments[sg].end_cp ||
                                got[r].segments[sg].is_known != got[prev_r].segments[sg].is_known) {
                                identical = false;
                                break;
                            }
                        }
                    }
                    assert(!identical);
                }
            }
        }
    }

    vit_lexicon_free(&lex);
    printf("PASS: unit_viterbi_exhaustive\n");
}

static void test_compound_index_and_gen(void) {
    char tmppath[] = "/tmp/tokendb_unit_comp_XXXXXX";
    int fd = mkstemp(tmppath);
    assert(fd >= 0);
    FILE *fp = fdopen(fd, "w");
    assert(fp != NULL);

    /* Construct a synthetic lexicon to test:
     * 1. Raw substring vs recognized Viterbi boundary separation ("weber" vs "web"+"design")
     * 2. Productivity L/R/P, Directionality D, Bidirectional + Reversal rate
     * 3. Ops: permutation, substitution, composition, expansion, reduction + held_out_mask
     */
    const char *entries[] = {
        "web\t6.000",
        "cloud\t6.000",
        "app\t6.500",
        "design\t7.000",
        "hub\t7.000",
        "lab\t7.000",
        "core\t7.500",
        "weber\t10.000",       /* raw substring "web" exists, "er" does not -> must NOT create right edge for web */
        "webdesign\t12.000",   /* recognized: web + design */
        "webapp\t11.500",      /* recognized: web + app */
        "appweb\t12.500",      /* recognized: app + web -> bidirectional with webapp! */
        "webhub\t12.000",      /* recognized: web + hub */
        "cloudapp\t12.000",    /* recognized: cloud + app */
        "cloudhub\t12.000",    /* recognized: cloud + hub */
        "cloudlab\t12.000",    /* recognized: cloud + lab (supports substitution web+lab) */
        "designhub\t13.000",   /* recognized: design + hub (supports expansion web+design+hub) */
        "webcorehub\t14.000",  /* recognized 3-seg: web + core + hub -> reduction web+hub */
        "hubweb\t13.500",      /* marked held-out in masked test */
        NULL
    };
    for (int i = 0; entries[i]; i++) {
        fprintf(fp, "%s\n", entries[i]);
    }
    fclose(fp);

    vit_lexicon_t lex;
    assert(vit_lexicon_load(&lex, tmppath));
    unlink(tmppath);

    vit_params_t vp;
    vit_params_init_defaults(&vp);
    vp.oov_base_milli = 6000;
    vp.oov_char_milli = 3000;
    vp.split_pen_milli = 2000;
    vp.short_pen_milli = 0;
    vp.top_k = 5;

    /* Mask out "hubweb" so it must be treated as unseen/generated */
    uint8_t *mask = calloc(lex.count, 1);
    assert(mask != NULL);
    /* Build once unmasked just to grab vocab slot/index, or inspect tokens after unmasked build */
    comp_index_t idx_full;
    assert(comp_index_build(&idx_full, &lex, &vp, NULL));

    uint32_t web_id = comp_index_lookup_id(&idx_full, "web", 3);
    uint32_t hubweb_id = comp_index_lookup_id(&idx_full, "hubweb", 6);
    uint32_t hub_id = comp_index_lookup_id(&idx_full, "hub", 3);
    assert(web_id != UINT32_MAX && hubweb_id != UINT32_MAX && hub_id != UINT32_MAX);

    const comp_token_t *web_full = &idx_full.tokens[web_id];
    /* "web" right partners in full index: design, app, hub (from webhub + 3-seg? wait: webcorehub adds web->core).
     * Notice "weber" has length 5; "er" is not in lex, so even raw_right_prod shouldn't count "weber".
     * Right edges for web: design, app, hub, core (4). Left edges: app, hub (2). */
    assert(web_full->right_prod >= 3);
    assert(web_full->left_prod >= 1);
    assert(web_full->bidir_count >= 1); /* appweb & webapp */
    assert(web_full->reversal_rate > 0.0);

    /* Now build masked index with hubweb hidden */
    mask[hubweb_id] = 1;
    comp_index_t idx;
    assert(comp_index_build(&idx, &lex, &vp, mask));

    uint32_t m_web = comp_index_lookup_id(&idx, "web", 3);
    uint32_t m_app = comp_index_lookup_id(&idx, "app", 3);
    uint32_t m_lab = comp_index_lookup_id(&idx, "lab", 3);
    assert(m_web != UINT32_MAX && m_app != UINT32_MAX && m_lab != UINT32_MAX);

    const comp_token_t *wtk = &idx.tokens[m_web];
    /* In masked index, hubweb is hidden -> only app->web on left; right has app, design, hub, core */
    assert(wtk->left_prod == 1);
    assert(wtk->right_prod >= 3);
    assert(wtk->directionality > 0.0); /* prefix-leaning R > L */
    assert(wtk->bidir_count == 1);     /* app */

    /* Generate candidates for web with all ops enabled */
    comp_gen_opts_t opts;
    comp_gen_opts_init(&opts);
    opts.max_candidates = 500;
    opts.max_per_op = 200;
    comp_candidate_t cands[256];
    size_t nc = comp_generate_candidates(&idx, m_web, &opts, cands, 256);
    assert(nc > 0);

    bool found_webapp_obs = false;
    bool found_hubweb_gen_perm = false;
    bool found_weblab_gen = false;
    bool found_exp_webdesignhub = false;

    for (size_t i = 0; i < nc; i++) {
        if (strcmp(cands[i].name, "webapp") == 0) {
            assert(cands[i].observed);
            assert(cands[i].op == COMP_OP_OBSERVED);
            assert(cands[i].bidirectional_support);
            found_webapp_obs = true;
        } else if (strcmp(cands[i].name, "hubweb") == 0) {
            /* Held-out masking must prevent hubweb from appearing as observed */
            assert(!cands[i].observed);
            assert(cands[i].op == COMP_OP_PERMUTATION);
            found_hubweb_gen_perm = true;
        } else if (strcmp(cands[i].name, "weblab") == 0) {
            assert(!cands[i].observed);
            found_weblab_gen = true;
        } else if (strcmp(cands[i].name, "webdesignhub") == 0) {
            assert(!cands[i].observed);
            assert(cands[i].op == COMP_OP_EXPANSION);
            found_exp_webdesignhub = true;
        }
    }
    assert(found_webapp_obs);
    assert(found_hubweb_gen_perm);
    assert(found_weblab_gen);
    assert(found_exp_webdesignhub);

    /* Directional score symmetry breaking: web is prefix-leaning (D>0), hub has only left edges (D<0) */
    uint32_t m_hub = comp_index_lookup_id(&idx, "hub", 3);
    assert(m_hub != UINT32_MAX);
    double dscore = comp_directional_score(&idx, m_web, m_hub);
    assert(dscore > 0.0);
    assert(fabs(dscore + comp_directional_score(&idx, m_hub, m_web)) < 1e-9);

    comp_index_free(&idx);
    comp_index_free(&idx_full);
    free(mask);
    vit_lexicon_free(&lex);
    printf("PASS: unit_compound_index_and_gen\n");
}

int main(void) {
    test_crc32_vectors();
    test_checked_arithmetic_and_overflow();
    test_hash_table_collisions();
    test_quantize_boundaries();
    test_multilevel_fanin_merge();
    test_viterbi_topk();
    test_viterbi_exhaustive_vs_topk();
    test_compound_index_and_gen();
    printf("All C unit tests passed.\n");
    return 0;
}
