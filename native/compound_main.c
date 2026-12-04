#include "compound.h"

#include <ctype.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static void print_usage(void) {
    fprintf(stderr,
        "usage: tokendb compound <subcommand> [options]\n"
        "\n"
        "Subcommands:\n"
        "  explore  --lexicon <tsv> --anchor <word> [--profile balanced|boundary|exact]\n"
        "           [--top N] [--filter all|observed|generated|bidirectional]\n"
        "  stats    --lexicon <tsv> [--profile balanced|boundary|exact] [--top N]\n");
}

static bool parse_profile(const char *name, vit_params_t *p) {
    vit_params_init_defaults(p);
    p->top_k = 5;
    if (!name || strcmp(name, "balanced") == 0) {
        p->oov_base_milli = 8000;
        p->oov_char_milli = 3000;
        p->split_pen_milli = 1000;
        p->short_pen_milli = 0;
        return true;
    }
    if (strcmp(name, "boundary") == 0) {
        p->oov_base_milli = 6000;
        p->oov_char_milli = 3000;
        p->split_pen_milli = 2000;
        p->short_pen_milli = 0;
        return true;
    }
    if (strcmp(name, "exact") == 0) {
        p->oov_base_milli = 12000;
        p->oov_char_milli = 3000;
        p->split_pen_milli = 250;
        p->short_pen_milli = 0;
        return true;
    }
    return false;
}

static int cmd_explore(int argc, char **argv) {
    const char *lex_path = NULL;
    const char *anchor = NULL;
    const char *profile = "boundary";
    const char *filter = "all";
    uint32_t top_n = 30;

    for (int i = 0; i < argc; i++) {
        if (strcmp(argv[i], "--lexicon") == 0 && i + 1 < argc) {
            lex_path = argv[++i];
        } else if (strcmp(argv[i], "--anchor") == 0 && i + 1 < argc) {
            anchor = argv[++i];
        } else if (strcmp(argv[i], "--profile") == 0 && i + 1 < argc) {
            profile = argv[++i];
        } else if (strcmp(argv[i], "--filter") == 0 && i + 1 < argc) {
            filter = argv[++i];
        } else if (strcmp(argv[i], "--top") == 0 && i + 1 < argc) {
            long v = strtol(argv[++i], NULL, 10);
            if (v <= 0 || v > 10000) {
                fprintf(stderr, "error: invalid --top value\n");
                return 2;
            }
            top_n = (uint32_t)v;
        } else {
            fprintf(stderr, "error: unknown or incomplete option: %s\n", argv[i]);
            return 2;
        }
    }

    if (!lex_path || !anchor) {
        print_usage();
        return 2;
    }

    vit_params_t vp;
    if (!parse_profile(profile, &vp)) {
        fprintf(stderr, "error: unknown profile '%s' (expected balanced|boundary|exact)\n", profile);
        return 2;
    }

    bool want_obs = true, want_gen = true, want_bidir = false;
    if (strcmp(filter, "all") == 0) {
        want_obs = true; want_gen = true;
    } else if (strcmp(filter, "observed") == 0) {
        want_obs = true; want_gen = false;
    } else if (strcmp(filter, "generated") == 0) {
        want_obs = false; want_gen = true;
    } else if (strcmp(filter, "bidirectional") == 0) {
        want_obs = true; want_gen = true; want_bidir = true;
    } else {
        fprintf(stderr, "error: unknown filter '%s'\n", filter);
        return 2;
    }

    vit_lexicon_t lex;
    if (!vit_lexicon_load(&lex, lex_path)) {
        fprintf(stderr, "error: failed to load lexicon '%s'\n", lex_path);
        return 1;
    }

    comp_index_t idx;
    if (!comp_index_build(&idx, &lex, &vp, NULL)) {
        fprintf(stderr, "error: failed to build compound index\n");
        vit_lexicon_free(&lex);
        return 1;
    }

    uint32_t anchor_id = comp_index_lookup_id(&idx, anchor, strlen(anchor));
    if (anchor_id == UINT32_MAX) {
        fprintf(stderr, "error: anchor token '%s' not found in lexicon (%u tokens)\n",
                anchor, idx.vocab_size);
        comp_index_free(&idx);
        vit_lexicon_free(&lex);
        return 1;
    }

    const comp_token_t *tok = &idx.tokens[anchor_id];
    printf("=== Lexical Overview: %s (profile=%s) ===\n", anchor, profile);
    printf("Cost:              %.3f (milli=%u, cp_len=%u)\n",
           (double)tok->cost_milli / 1000.0, tok->cost_milli, tok->cp_len);
    printf("Left prod L(t):    %u   (raw substring: %u)\n", tok->left_prod, tok->raw_left_prod);
    printf("Right prod R(t):   %u   (raw substring: %u)\n", tok->right_prod, tok->raw_right_prod);
    printf("Total prod P(t):   %u\n", tok->total_prod);
    printf("Directionality D:  %+.3f  %s\n", tok->directionality,
           tok->directionality > 0.25 ? "(prefix-leaning: <anchor>+X)" :
           (tok->directionality < -0.25 ? "(suffix-leaning: X+<anchor>)" : "(balanced)"));
    printf("Bidirectional:     %u edges (reversal rate %.2f%%)\n\n",
           tok->bidir_count, tok->reversal_rate * 100.0);

    comp_gen_opts_t opts;
    comp_gen_opts_init(&opts);
    opts.max_candidates = (top_n > 200u) ? (top_n * 4u) : 1000u;
    if (opts.max_candidates > 4000u) opts.max_candidates = 4000u;
    opts.max_per_op = opts.max_candidates;
    opts.include_observed = want_obs;
    opts.include_generated = want_gen;

    comp_candidate_t *cands = calloc(opts.max_candidates, sizeof(*cands));
    if (!cands) {
        fprintf(stderr, "error: out of memory\n");
        comp_index_free(&idx);
        vit_lexicon_free(&lex);
        return 1;
    }

    size_t n = comp_generate_candidates(&idx, anchor_id, &opts, cands, opts.max_candidates);

    printf("=== Compound Explorer (filter=%s, top=%u) ===\n", filter, top_n);
    printf("%-4s %-24s %-16s %-13s %-18s %-18s %-5s %-8s\n",
           "Rank", "Candidate", "Component", "Status", "Op", "Provenance", "Bidir", "Score");
    printf("%-4s %-24s %-16s %-13s %-18s %-18s %-5s %-8s\n",
           "----", "------------------------", "----------------", "-------------",
           "------------------", "------------------", "-----", "--------");

    uint32_t shown = 0;
    for (size_t i = 0; i < n && shown < top_n; i++) {
        const comp_candidate_t *c = &cands[i];
        if (want_bidir && !c->bidirectional_support) continue;

        char comp_buf[64];
        uint16_t c1_len = 0, c2_len = 0, src_len = 0;
        const char *c1 = comp_index_token_str(&idx, c->component_id, &c1_len);
        const char *c2 = (c->extra_id != UINT32_MAX)
                         ? comp_index_token_str(&idx, c->extra_id, &c2_len) : NULL;
        const char *src = (c->source_id != UINT32_MAX)
                          ? comp_index_token_str(&idx, c->source_id, &src_len) : NULL;

        if (c2) {
            snprintf(comp_buf, sizeof(comp_buf), "%.*s+%.*s",
                     (int)c1_len, c1, (int)c2_len, c2);
        } else {
            snprintf(comp_buf, sizeof(comp_buf), "%s%.*s",
                     c->is_prefix_anchor ? "+" : "~", (int)c1_len, c1);
        }

        char status_buf[32];
        if (c->observed) {
            snprintf(status_buf, sizeof(status_buf), "obs(%.2f)",
                     (double)c->observed_cost_milli / 1000.0);
        } else {
            snprintf(status_buf, sizeof(status_buf), "generated");
        }

        char prov_buf[48];
        if (src) {
            snprintf(prov_buf, sizeof(prov_buf), "%.*s(r%u)",
                     (int)src_len, src, (unsigned)c->segmentation_rank);
        } else {
            snprintf(prov_buf, sizeof(prov_buf), "-");
        }

        shown++;
        printf("%-4u %-24.*s %-16.16s %-13s %-18s %-18.18s %-5s %8.3f\n",
               shown,
               (int)c->name_len, c->name,
               comp_buf,
               status_buf,
               comp_op_name(c->op),
               prov_buf,
               c->bidirectional_support ? "yes" : "no",
               c->rank_score);
    }

    free(cands);
    comp_index_free(&idx);
    vit_lexicon_free(&lex);
    return 0;
}

static int cmd_stats(int argc, char **argv) {
    const char *lex_path = NULL;
    const char *profile = "boundary";
    uint32_t top_n = 20;

    for (int i = 0; i < argc; i++) {
        if (strcmp(argv[i], "--lexicon") == 0 && i + 1 < argc) {
            lex_path = argv[++i];
        } else if (strcmp(argv[i], "--profile") == 0 && i + 1 < argc) {
            profile = argv[++i];
        } else if (strcmp(argv[i], "--top") == 0 && i + 1 < argc) {
            long v = strtol(argv[++i], NULL, 10);
            if (v <= 0 || v > 1000) {
                fprintf(stderr, "error: invalid --top value\n");
                return 2;
            }
            top_n = (uint32_t)v;
        } else {
            fprintf(stderr, "error: unknown or incomplete option: %s\n", argv[i]);
            return 2;
        }
    }

    if (!lex_path) {
        print_usage();
        return 2;
    }

    vit_params_t vp;
    if (!parse_profile(profile, &vp)) {
        fprintf(stderr, "error: unknown profile '%s'\n", profile);
        return 2;
    }

    vit_lexicon_t lex;
    if (!vit_lexicon_load(&lex, lex_path)) {
        fprintf(stderr, "error: failed to load lexicon '%s'\n", lex_path);
        return 1;
    }

    comp_index_t idx;
    if (!comp_index_build(&idx, &lex, &vp, NULL)) {
        fprintf(stderr, "error: failed to build compound index\n");
        vit_lexicon_free(&lex);
        return 1;
    }

    printf("=== TokenDB Compound Index Stats (profile=%s) ===\n", profile);
    printf("Vocabulary size:           %u\n", idx.vocab_size);
    printf("Boundary-segmented tokens: %llu\n", (unsigned long long)idx.total_boundary_compounds);
    printf("Raw substring matches:     %llu\n", (unsigned long long)idx.total_raw_compounds);
    printf("Directed adjacency edges:  %llu\n", (unsigned long long)idx.total_directed_edges);
    printf("3-component compounds:     %zu\n\n", idx.num_tris);

    printf("Top %u productive anchors:\n", top_n);
    printf("%-16s %-7s %-6s %-6s %-7s %-7s %-6s %-7s %-7s %-7s\n",
           "Token", "Cost", "L(t)", "R(t)", "P(t)", "D(t)", "Bidir", "Rev%", "RawL", "RawR");
    uint32_t lim = top_n < idx.vocab_size ? top_n : idx.vocab_size;
    for (uint32_t i = 0; i < lim; i++) {
        uint32_t id = idx.top_prod_ids[i];
        const comp_token_t *t = &idx.tokens[id];
        uint16_t len = 0;
        const char *s = comp_index_token_str(&idx, id, &len);
        printf("%-16.*s %6.3f  %-6u %-6u %-7u %+6.3f  %-6u %6.2f%% %-7u %-7u\n",
               (int)len, s,
               (double)t->cost_milli / 1000.0,
               t->left_prod, t->right_prod, t->total_prod,
               t->directionality, t->bidir_count,
               t->reversal_rate * 100.0,
               t->raw_left_prod, t->raw_right_prod);
    }

    comp_index_free(&idx);
    vit_lexicon_free(&lex);
    return 0;
}

int main(int argc, char **argv) {
    if (argc < 2) {
        print_usage();
        return 2;
    }
    if (strcmp(argv[1], "explore") == 0) {
        return cmd_explore(argc - 2, argv + 2);
    }
    if (strcmp(argv[1], "stats") == 0) {
        return cmd_stats(argc - 2, argv + 2);
    }
    print_usage();
    return 2;
}
