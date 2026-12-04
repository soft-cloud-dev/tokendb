#include "zone_extract.h"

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

static void print_usage(const char *argv0) {
    fprintf(stderr,
            "Usage: %s [options] [zone_file ...]\n"
            "Options:\n"
            "  --special-zones PATH   Locally-served DNS zones list\n"
            "  --expected-apex APEX   Expected zone apex when first record is not SOA\n"
            "  --summary PATH         Write zone summary line(s)\n"
            "  --error-file PATH         Write failure reason code on error\n"
            "  --output PATH             Output handles file (default: stdout)\n"
            "  --delegation-output PATH  Output pre-exclusion handles file\n"
            "  --spill-dir DIR           Temporary directory for bucket spills\n"
            "  --workers N            Worker threads (default: 8)\n"
            "  --memory-mib N         Bucket sort memory budget in MiB (default: 2048)\n"
            "  --sort                 Run parallel 256-way MSD bucket sort + dedup\n"
            "  --relaxed              Allow space/tab delimiters and single-SOA zones\n"
            "  --discard-handles      Validate zone without emitting handles\n"
            "  --help                 Show this help\n",
            argv0);
}

int main(int argc, char **argv) {
    zone_extract_config_t cfg;
    zone_extract_config_init(&cfg);

    const char **inputs = (const char **)calloc((size_t)(argc > 1 ? argc : 1), sizeof(char *));
    if (!inputs) return 1;
    size_t num_inputs = 0;

    for (int i = 1; i < argc; i++) {
        const char *arg = argv[i];
        if (strcmp(arg, "--help") == 0 || strcmp(arg, "-h") == 0) {
            print_usage(argv[0]);
            free(inputs);
            return 0;
        } else if (strcmp(arg, "--sort") == 0) {
            cfg.sort_unique = true;
        } else if (strcmp(arg, "--relaxed") == 0) {
            cfg.relaxed = true;
        } else if (strcmp(arg, "--discard-handles") == 0) {
            cfg.discard_handles = true;
        } else if (arg[0] == '-' && arg[1] != '\0') {
            if (i + 1 >= argc) {
                fprintf(stderr, "error: missing argument for %s\n", arg);
                free(inputs);
                return 2;
            }
            const char *val = argv[++i];
            uint64_t u64 = 0;
            if (strcmp(arg, "--special-zones") == 0) {
                cfg.special_file = val;
            } else if (strcmp(arg, "--expected-apex") == 0) {
                cfg.expected_apex = val;
            } else if (strcmp(arg, "--summary") == 0) {
                cfg.summary_file = val;
            } else if (strcmp(arg, "--error-file") == 0) {
                cfg.error_file = val;
            } else if (strcmp(arg, "--output") == 0) {
                cfg.output_path = val;
            } else if (strcmp(arg, "--delegation-output") == 0) {
                cfg.delegation_output_path = val;
            } else if (strcmp(arg, "--spill-dir") == 0) {
                cfg.spill_dir = val;
            } else if (strcmp(arg, "--workers") == 0) {
                if (!parse_u64(val, &u64) || u64 < 1 || u64 > 256) {
                    fprintf(stderr, "error: invalid --workers: %s\n", val);
                    free(inputs);
                    return 2;
                }
                cfg.workers = (uint32_t)u64;
            } else if (strcmp(arg, "--memory-mib") == 0) {
                if (!parse_u64(val, &u64) || u64 < 1) {
                    fprintf(stderr, "error: invalid --memory-mib: %s\n", val);
                    free(inputs);
                    return 2;
                }
                cfg.memory_budget_bytes = u64 * 1024ULL * 1024ULL;
            } else {
                fprintf(stderr, "error: unknown option: %s\n", arg);
                free(inputs);
                return 2;
            }
        } else {
            inputs[num_inputs++] = arg;
        }
    }

    zone_extract_stats_t st;
    bool ok = zone_extract_run(&cfg, inputs, num_inputs, &st);
    free(inputs);
    return ok ? 0 : 2;
}
