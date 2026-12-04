#ifndef TOKENDB_ZONE_EXTRACT_H
#define TOKENDB_ZONE_EXTRACT_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct {
    uint64_t prefix8;
    uint32_t offset;
    uint16_t length;
    uint16_t _pad;
} bucket_item_t;

typedef struct bucket_sorter bucket_sorter_t;

bucket_sorter_t *bucket_sorter_create(uint64_t memory_budget_bytes, const char *spill_dir);
void bucket_sorter_destroy(bucket_sorter_t *bs);

/* Adds a batch of handles (NUL or newline separated via offsets/lengths) to buckets. */
bool bucket_sorter_add_handle(bucket_sorter_t *bs, const char *s, uint16_t len);

/* Thread-local staging buffer for zero-contention batch insertion */
typedef struct {
    char *data;
    size_t data_used;
    size_t data_cap;
    uint32_t *offsets;
    uint16_t *lengths;
    size_t count;
    size_t cap;
} bucket_stage_t;

bool bucket_stage_init(bucket_stage_t *st, size_t cap_items, size_t cap_bytes);
void bucket_stage_free(bucket_stage_t *st);
bool bucket_stage_push(bucket_stage_t *st, const char *s, uint16_t len);
bool bucket_sorter_flush_stage(bucket_sorter_t *bs, bucket_stage_t *st);

/* Sorts & deduplicates all buckets in parallel using `workers` threads and writes
 * canonical LC_ALL=C sorted unique handles (one per line) to `output_path` (or stdout if NULL/"-"). */
bool bucket_sorter_finalize(bucket_sorter_t *bs, uint32_t workers,
                            const char *output_path, uint64_t *unique_count_out);

typedef struct {
    const char *special_file;
    const char *expected_apex;
    const char *summary_file;
    const char *error_file;
    const char *output_path;
    const char *delegation_output_path;
    const char *spill_dir;
    uint32_t workers;
    uint64_t memory_budget_bytes;
    bool sort_unique;
    bool discard_handles;
    bool relaxed;
} zone_extract_config_t;

typedef struct {
    char apex[256];
    char first_soa_serial[64];
    uint64_t records;
    uint64_t delegated_names;
    uint64_t delegation_edges;
    uint64_t excluded_owners;
    uint64_t excluded_targets;
    uint64_t unique_handles;
    double wall_time_sec;
} zone_extract_stats_t;

void zone_extract_config_init(zone_extract_config_t *cfg);

/* Extracts handles from one or more input paths (if num_inputs == 0 or inputs[0] == "-", reads stdin).
 * Supports .gz files via zlib and plain text / stdin. */
bool zone_extract_run(const zone_extract_config_t *cfg,
                      const char *const *inputs, size_t num_inputs,
                      zone_extract_stats_t *stats);

#ifdef __cplusplus
}
#endif

#endif /* TOKENDB_ZONE_EXTRACT_H */
