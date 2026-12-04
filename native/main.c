#include "lexicon.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static bool parse_u64(const char *s, uint64_t *out) {
    if (!s || s[0] == '\0' || s[0] == '-') return false;
    errno = 0;
    char *end = NULL;
    unsigned long long v = strtoull(s, &end, 10);
    if (errno != 0 || !end || *end != '\0') return false;
    *out = (uint64_t)v;
    return true;
}

static bool write_meta_file(const char *path, const lex_stats_t *st) {
    FILE *fp = fopen(path, "w");
    if (!fp) return false;
    fprintf(fp, "total_handles=%llu\n", (unsigned long long)st->total_handles);
    fprintf(fp, "candidate_handles=%llu\n", (unsigned long long)st->candidate_handles);
    fprintf(fp, "train_handles=%llu\n", (unsigned long long)st->train_handles);
    fprintf(fp, "holdout_seen=%llu\n", (unsigned long long)st->holdout_seen);
    fprintf(fp, "holdout_saved=%llu\n", (unsigned long long)st->holdout_saved);
    fprintf(fp, "total_observations=%llu\n", (unsigned long long)st->total_observations);
    fprintf(fp, "unfiltered_vocab=%llu\n", (unsigned long long)st->unfiltered_vocab);
    fprintf(fp, "vocab_size=%llu\n", (unsigned long long)st->vocab_size);
    fprintf(fp, "spill_runs=%llu\n", (unsigned long long)st->spill_runs);
    fprintf(fp, "spill_bytes=%llu\n", (unsigned long long)st->spill_bytes);
    fprintf(fp, "peak_rss_bytes=%llu\n", (unsigned long long)st->peak_rss_bytes);
    fprintf(fp, "metal_buffer_bytes=%llu\n", (unsigned long long)st->metal_buffer_bytes);
    fprintf(fp, "gpu_handles=%llu\n", (unsigned long long)st->gpu_handles);
    fprintf(fp, "cpu_fallback_handles=%llu\n", (unsigned long long)st->cpu_fallback_handles);
    fprintf(fp, "gpu_tokens_emitted=%llu\n", (unsigned long long)st->gpu_tokens_emitted);
    fprintf(fp, "wall_time_sec=%.6f\n", st->wall_time_sec);
    fprintf(fp, "cpu_time_sec=%.6f\n", st->cpu_time_sec);
    fprintf(fp, "gpu_time_sec=%.6f\n", st->gpu_time_sec);
    fprintf(fp, "extract_time_sec=%.6f\n", st->extract_time_sec);
    fprintf(fp, "sort_time_sec=%.6f\n", st->sort_time_sec);
    fprintf(fp, "reduce_time_sec=%.6f\n", st->reduce_time_sec);
    bool ok = (fflush(fp) == 0);
    if (fclose(fp) != 0) ok = false;
    return ok;
}

static void print_usage(const char *argv0) {
    fprintf(stderr,
            "Usage: %s [options] [input_file]\n"
            "Options:\n"
            "  --backend cpu|metal          Execution backend (default: cpu)\n"
            "  --metal-mode extract|reduce  Metal pipeline mode (default: extract)\n"
            "  --workers N                  CPU worker threads (default: 4)\n"
            "  --memory-mib N               Memory budget in MiB (default: 2048)\n"
            "  --memory-bytes N             Memory budget in bytes\n"
            "  --batch-handles N            Batch size in handles (default: 131072)\n"
            "  --threadgroup-size N         Metal threadgroup size: 64|128|256 (default: 128)\n"
            "  --input PATH                 Input handle stream (default: stdin)\n"
            "  --output PATH                Output lexicon TSV (default: stdout)\n"
            "  --holdout PATH               Optional holdout handles output file\n"
            "  --counts PATH                Optional unfiltered DF counts output\n"
            "  --meta PATH                  Optional summary metrics output\n"
            "  --spill-dir DIR              Directory for temporary spill runs\n"
            "  --shader-dir DIR             Directory containing .metal shaders\n"
            "  --min-word-len N             Minimum word code points (default: 2)\n"
            "  --max-word-len N             Maximum word code points (default: 24)\n"
            "  --k-lex N                    Minimum DF threshold (default: 25)\n"
            "  --k-lex-two-char N           Minimum DF for 2-char words (default: 200)\n"
            "  --cost-step F                Cost quantization step (default: 0.5)\n"
            "  --holdout-mod N              Holdout CRC32 modulus (default: 200, 0 disables)\n"
            "  --holdout-max N              Max holdout records saved (default: 50000)\n"
            "  --force-hash-collision       Force hash collisions for testing\n"
            "  --check-metal                Exit 0 if Metal is available, 1 otherwise\n"
            "  --help                       Show this help\n",
            argv0);
}

int main(int argc, char **argv) {
    lex_config_t cfg;
    lex_config_init_defaults(&cfg);

    for (int i = 1; i < argc; i++) {
        const char *arg = argv[i];
        if (strcmp(arg, "--help") == 0 || strcmp(arg, "-h") == 0) {
            print_usage(argv[0]);
            return 0;
        } else if (strcmp(arg, "--check-metal") == 0) {
#ifdef TOKENDB_ENABLE_METAL
            return lex_metal_is_available() ? 0 : 1;
#else
            return 1;
#endif
        } else if (strcmp(arg, "--force-hash-collision") == 0) {
            cfg.force_hash_collision = true;
        } else if (arg[0] == '-' && arg[1] != '\0') {
            if (i + 1 >= argc) {
                fprintf(stderr, "error: missing argument for %s\n", arg);
                return 2;
            }
            const char *val = argv[++i];
            uint64_t u64 = 0;
            if (strcmp(arg, "--backend") == 0) {
                if (strcmp(val, "cpu") == 0) cfg.backend = LEX_BACKEND_CPU;
                else if (strcmp(val, "metal") == 0) cfg.backend = LEX_BACKEND_METAL;
                else {
                    fprintf(stderr, "error: unknown backend: %s\n", val);
                    return 2;
                }
            } else if (strcmp(arg, "--metal-mode") == 0) {
                if (strcmp(val, "extract") == 0) cfg.metal_mode = LEX_METAL_EXTRACT;
                else if (strcmp(val, "reduce") == 0) cfg.metal_mode = LEX_METAL_REDUCE;
                else {
                    fprintf(stderr, "error: unknown metal mode: %s\n", val);
                    return 2;
                }
            } else if (strcmp(arg, "--workers") == 0) {
                if (!parse_u64(val, &u64) || u64 < 1 || u64 > 256) {
                    fprintf(stderr, "error: invalid --workers: %s\n", val);
                    return 2;
                }
                cfg.workers = (uint32_t)u64;
            } else if (strcmp(arg, "--memory-mib") == 0) {
                if (!parse_u64(val, &u64) || u64 > 1048576ULL) {
                    fprintf(stderr, "error: invalid --memory-mib: %s\n", val);
                    return 2;
                }
                cfg.memory_budget_bytes = u64 * 1024ULL * 1024ULL;
            } else if (strcmp(arg, "--memory-bytes") == 0) {
                if (!parse_u64(val, &u64)) {
                    fprintf(stderr, "error: invalid --memory-bytes: %s\n", val);
                    return 2;
                }
                cfg.memory_budget_bytes = u64;
            } else if (strcmp(arg, "--batch-handles") == 0) {
                if (!parse_u64(val, &u64) || u64 < 1 || u64 > 16777216ULL) {
                    fprintf(stderr, "error: invalid --batch-handles: %s\n", val);
                    return 2;
                }
                cfg.batch_handles = (uint32_t)u64;
            } else if (strcmp(arg, "--threadgroup-size") == 0) {
                if (!parse_u64(val, &u64) || (u64 != 64 && u64 != 128 && u64 != 256)) {
                    fprintf(stderr, "error: invalid --threadgroup-size (expected 64|128|256): %s\n", val);
                    return 2;
                }
                cfg.threadgroup_size = (uint32_t)u64;
            } else if (strcmp(arg, "--input") == 0) {
                cfg.input_path = val;
            } else if (strcmp(arg, "--output") == 0) {
                cfg.output_path = val;
            } else if (strcmp(arg, "--holdout") == 0) {
                cfg.holdout_path = val;
            } else if (strcmp(arg, "--counts") == 0) {
                cfg.counts_path = val;
            } else if (strcmp(arg, "--meta") == 0) {
                cfg.meta_path = val;
            } else if (strcmp(arg, "--spill-dir") == 0) {
                cfg.spill_dir = val;
            } else if (strcmp(arg, "--shader-dir") == 0) {
                cfg.shader_dir = val;
            } else if (strcmp(arg, "--min-word-len") == 0) {
                if (!parse_u64(val, &u64) || u64 < 1 || u64 > LEX_MAX_WORD_CPOINTS) {
                    fprintf(stderr, "error: invalid --min-word-len: %s\n", val);
                    return 2;
                }
                cfg.min_word_len = (uint32_t)u64;
            } else if (strcmp(arg, "--max-word-len") == 0) {
                if (!parse_u64(val, &u64) || u64 < 1 || u64 > LEX_MAX_WORD_CPOINTS) {
                    fprintf(stderr, "error: invalid --max-word-len: %s\n", val);
                    return 2;
                }
                cfg.max_word_len = (uint32_t)u64;
            } else if (strcmp(arg, "--k-lex") == 0) {
                if (!parse_u64(val, &u64) || u64 < 1) {
                    fprintf(stderr, "error: invalid --k-lex: %s\n", val);
                    return 2;
                }
                cfg.k_lex = u64;
            } else if (strcmp(arg, "--k-lex-two-char") == 0) {
                if (!parse_u64(val, &u64) || u64 < 1) {
                    fprintf(stderr, "error: invalid --k-lex-two-char: %s\n", val);
                    return 2;
                }
                cfg.k_lex_two_char = u64;
            } else if (strcmp(arg, "--cost-step") == 0) {
                char *end = NULL;
                double d = strtod(val, &end);
                if (!end || *end != '\0' || d <= 0.0) {
                    fprintf(stderr, "error: invalid --cost-step: %s\n", val);
                    return 2;
                }
                cfg.cost_step = d;
            } else if (strcmp(arg, "--holdout-mod") == 0) {
                if (!parse_u64(val, &u64) || u64 > UINT32_MAX) {
                    fprintf(stderr, "error: invalid --holdout-mod: %s\n", val);
                    return 2;
                }
                cfg.holdout_mod = (uint32_t)u64;
            } else if (strcmp(arg, "--holdout-max") == 0) {
                if (!parse_u64(val, &u64)) {
                    fprintf(stderr, "error: invalid --holdout-max: %s\n", val);
                    return 2;
                }
                cfg.holdout_max = u64;
            } else {
                fprintf(stderr, "error: unknown option: %s\n", arg);
                return 2;
            }
        } else {
            if (!cfg.input_path) {
                cfg.input_path = arg;
            } else {
                fprintf(stderr, "error: unexpected positional argument: %s\n", arg);
                return 2;
            }
        }
    }

    if (cfg.min_word_len > cfg.max_word_len) {
        fprintf(stderr, "error: --min-word-len cannot exceed --max-word-len\n");
        return 2;
    }

    lex_stats_t stats;
    bool ok = false;
    if (cfg.backend == LEX_BACKEND_CPU) {
        ok = lex_run_cpu(&cfg, &stats);
    } else {
#ifdef TOKENDB_ENABLE_METAL
        ok = lex_run_metal(&cfg, &stats);
#else
        fprintf(stderr, "error: Metal backend not compiled into this binary\n");
        return 1;
#endif
    }

    if (!ok) {
        fprintf(stderr, "error: lexicon build failed\n");
        return 1;
    }

    if (cfg.meta_path && cfg.meta_path[0] != '\0') {
        if (!write_meta_file(cfg.meta_path, &stats)) {
            fprintf(stderr, "error: failed writing meta file: %s\n", cfg.meta_path);
            return 1;
        }
    }

    return 0;
}
