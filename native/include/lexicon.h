#ifndef TOKENDB_LEXICON_H
#define TOKENDB_LEXICON_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/* Hash table entry (Section 5.4). */
typedef struct {
    uint64_t hash;
    uint64_t count;
    uint32_t key_offset;
    uint16_t byte_length;
    uint16_t codepoint_length;
} lex_entry_t;

typedef enum {
    LEX_BACKEND_CPU = 0,
    LEX_BACKEND_METAL = 1
} lex_backend_t;

typedef enum {
    LEX_METAL_EXTRACT = 0,
    LEX_METAL_REDUCE = 1
} lex_metal_mode_t;

typedef struct {
    uint32_t min_word_len;
    uint32_t max_word_len;
    uint64_t k_lex;
    uint64_t k_lex_two_char;
    double cost_step;
    uint32_t holdout_mod;
    uint64_t holdout_max;
    uint32_t workers;
    uint64_t memory_budget_bytes;
    uint32_t batch_handles;
    uint32_t threadgroup_size;
    lex_backend_t backend;
    lex_metal_mode_t metal_mode;
    const char *input_path;
    const char *output_path;
    const char *holdout_path;
    const char *counts_path;
    const char *meta_path;
    const char *spill_dir;
    const char *shader_dir;
    bool force_hash_collision;
} lex_config_t;

typedef struct {
    uint64_t total_handles;
    uint64_t candidate_handles;
    uint64_t train_handles;
    uint64_t holdout_seen;
    uint64_t holdout_saved;
    uint64_t total_observations;
    uint64_t unfiltered_vocab;
    uint64_t vocab_size;
    uint64_t spill_runs;
    uint64_t spill_bytes;
    uint64_t peak_rss_bytes;
    uint64_t metal_buffer_bytes;
    uint64_t gpu_handles;
    uint64_t cpu_fallback_handles;
    uint64_t gpu_tokens_emitted;
    double wall_time_sec;
    double cpu_time_sec;
    double gpu_time_sec;
    double extract_time_sec;
    double sort_time_sec;
    double reduce_time_sec;
} lex_stats_t;

/* Default configuration matching Section 2.3 and Section 6.11. */
void lex_config_init_defaults(lex_config_t *cfg);

/* Checked arithmetic helpers. */
static inline bool lex_add_u64(uint64_t a, uint64_t b, uint64_t *out) {
    if (a > UINT64_MAX - b) return false;
    *out = a + b;
    return true;
}

static inline bool lex_mul_size(size_t a, size_t b, size_t *out) {
    if (a != 0 && b > SIZE_MAX / a) return false;
    *out = a * b;
    return true;
}

/* ---- CRC32 (native/common/crc32.c) ---- */
void lex_crc32_init(void);
uint32_t lex_crc32(const uint8_t *data, size_t len);

/* ---- Unicode 15.1.0 & IDNA2003 (native/common/unicode.c) ---- */
bool lex_is_latin_cp(int32_t cp);
bool lex_is_idna_np_ok(int32_t cp);
bool lex_is_idna_d1(int32_t cp);
bool lex_is_idna_d2(int32_t cp);

size_t lex_utf8_to_cps(const char *s, size_t len, int32_t *cps, size_t cap);
size_t lex_cps_to_utf8(const int32_t *cps, size_t n, char *out, size_t out_cap);
size_t lex_nfc_cps(const int32_t *cps, size_t n, int32_t *out, size_t out_cap);
size_t lex_lower_latin_cps(const int32_t *cps, size_t n, int32_t *out, size_t out_cap);

/* Decodes an xn-- label per awk/unicode/punycode.awk semantics.
 * Returns byte length written to out (which equals len and copies label if invalid/unchanged). */
size_t lex_decode_idna_label(const char *label, size_t len, char *out, size_t out_cap);

/* ---- Word Extraction (native/common/extract.c) ---- */
#define LEX_MAX_HANDLE_BYTES 4096
#define LEX_MAX_WORD_CPOINTS 24
#define LEX_MAX_WORD_BYTES 128

typedef struct {
    char bytes[LEX_MAX_WORD_BYTES];
    uint16_t byte_length;
    uint16_t codepoint_length;
} lex_word_t;

typedef struct {
    lex_word_t *words;
    size_t count;
    size_t capacity;
    /* Scratch buffers to avoid per-handle allocations */
    int32_t *cp_buf1;
    int32_t *cp_buf2;
    int32_t *cp_buf3;
    size_t cp_cap;
    char *lbl_buf;
    size_t lbl_cap;
} lex_extract_ctx_t;

bool lex_extract_ctx_init(lex_extract_ctx_t *ctx);
void lex_extract_ctx_free(lex_extract_ctx_t *ctx);

/* Extracts deduplicated, normalized words for a single handle.
 * Returns false only on internal/memory error; returns true with ctx->count >= 0 otherwise. */
bool lex_extract_handle(lex_extract_ctx_t *ctx,
                        const char *handle, size_t len,
                        uint32_t min_wlen, uint32_t max_wlen);

/* ---- Open-addressing Hash Table (native/common/hash_table.c) ---- */
typedef enum {
    LEX_HT_OK = 0,
    LEX_HT_OOM_BUDGET = 1,
    LEX_HT_ERR_OVERFLOW = 2,
    LEX_HT_ERR_ALLOC = 3
} lex_ht_status_t;

typedef struct {
    lex_entry_t *entries;
    size_t capacity;
    size_t count;
    char *arena;
    size_t arena_used;
    size_t arena_cap;
    uint64_t memory_budget_bytes;
    uint32_t max_load_pct; /* e.g. 70 */
    bool force_collision;
} lex_hash_table_t;

bool lex_ht_init(lex_hash_table_t *ht, size_t initial_cap, size_t initial_arena_cap,
                 uint64_t memory_budget_bytes, bool force_collision);
void lex_ht_free(lex_hash_table_t *ht);
void lex_ht_reset(lex_hash_table_t *ht);
size_t lex_ht_memory_bytes(const lex_hash_table_t *ht);

lex_ht_status_t lex_ht_add(lex_hash_table_t *ht,
                           const char *key, uint16_t byte_len, uint16_t cp_len,
                           uint64_t delta);

/* Canonical bytewise sort of active entries into out_indices (length ht->count). */
bool lex_ht_sorted_indices(const lex_hash_table_t *ht, uint32_t **out_indices);

/* ---- Quantization (native/common/quantize.c) ---- */
uint64_t lex_quantize_cost_milli(uint64_t count, uint64_t total_obs, double cost_step);

/* ---- Streaming Reader (native/common/reader.c) ---- */
typedef struct {
    uint64_t seq_start;
    uint32_t num_handles;
    char *data;
    uint64_t *offsets;  /* length num_handles */
    uint32_t *lengths;  /* length num_handles */
    size_t data_used;
    size_t data_cap;
    uint32_t cap_handles;
} lex_batch_t;

typedef struct lex_reader lex_reader_t;

lex_reader_t *lex_reader_open(const char *path);
void lex_reader_close(lex_reader_t *r);
/* Fills batch with up to max_handles and max_bytes. Returns 1 if batch has handles, 0 on EOF, -1 on error. */
int lex_reader_next_batch(lex_reader_t *r, lex_batch_t *batch, uint32_t max_handles, size_t max_bytes);
bool lex_batch_init(lex_batch_t *batch, uint32_t cap_handles, size_t cap_bytes);
void lex_batch_free(lex_batch_t *batch);

/* ---- Spill Runs & Global Reducer (native/common/reducer.c) ---- */
typedef struct {
    char *path;
    bool is_temp;
    const lex_hash_table_t *mem_ht;
    uint32_t *mem_indices;
    size_t mem_count;
} lex_run_file_t;

typedef struct {
    const lex_config_t *cfg;
    lex_run_file_t *runs;
    size_t num_runs;
    size_t cap_runs;
    uint64_t next_run_id;
    uint64_t spill_runs;
    uint64_t spill_bytes;
} lex_reducer_t;

bool lex_reducer_init(lex_reducer_t *red, const lex_config_t *cfg);
void lex_reducer_free(lex_reducer_t *red);

/* Spills a hash table as a sorted binary run file and registers it with reducer. */
bool lex_reducer_spill_ht(lex_reducer_t *red, const lex_hash_table_t *ht);

/* Registers an in-memory hash table directly with reducer (zero disk I/O).
 * Caller must keep ht alive until lex_reducer_finalize completes. */
bool lex_reducer_add_ht(lex_reducer_t *red, const lex_hash_table_t *ht);

/* Spills an array of sorted (key, byte_len, cp_len, count) entries (e.g. from GPU). */
typedef struct {
    const char *key;
    uint16_t byte_len;
    uint16_t cp_len;
    uint64_t count;
} lex_kv_item_t;

/* Writes sorted items to a spill run file. Items MUST already be sorted in canonical bytewise order. */
bool lex_reducer_add_sorted_items(lex_reducer_t *red, const lex_kv_item_t *items, size_t n);

/* Registers an existing run file path with reducer. */
bool lex_reducer_add_run_file(lex_reducer_t *red, const char *path, bool is_temp);

/* Performs bounded-fan-in k-way merge, calculates N, filters by k_lex/k_lex_two_char,
 * quantizes costs, and writes canonical UTF-8 TSV output (plus optional counts_path). */
bool lex_reducer_finalize(lex_reducer_t *red, lex_stats_t *stats);

/* ---- Holdout Coordinator ---- */
typedef struct lex_holdout_writer lex_holdout_writer_t;
lex_holdout_writer_t *lex_holdout_open(const char *path, uint64_t max_records);
bool lex_holdout_close(lex_holdout_writer_t *hw);
/* Submits holdout candidates for a batch with monotonically increasing batch_id (0, 1, 2, ...).
 * Buffers out-of-order batches and flushes in strict input order up to max_records. */
bool lex_holdout_submit_batch(lex_holdout_writer_t *hw,
                              uint64_t batch_id,
                              const char *data, const uint32_t *offsets, const uint32_t *lengths,
                              size_t n, uint64_t *saved_out);

/* ---- CPU Worker (native/cpu/worker.c) ---- */
typedef struct {
    uint32_t worker_id;
    const lex_config_t *cfg;
    lex_extract_ctx_t extract;
    lex_hash_table_t ht;
    lex_reducer_t *reducer;
    lex_holdout_writer_t *holdout;
    uint32_t *ho_offsets;
    uint32_t *ho_lengths;
    size_t ho_cap;
    uint64_t total_handles;
    uint64_t candidate_handles;
    uint64_t train_handles;
    uint64_t holdout_seen;
    double cpu_time_sec;
} lex_cpu_worker_t;

bool lex_cpu_worker_init(lex_cpu_worker_t *w, uint32_t worker_id, const lex_config_t *cfg,
                         uint64_t ht_budget_bytes, lex_reducer_t *reducer,
                         lex_holdout_writer_t *holdout);
void lex_cpu_worker_free(lex_cpu_worker_t *w);
bool lex_cpu_worker_process_batch(lex_cpu_worker_t *w, const lex_batch_t *batch, uint64_t batch_id);
bool lex_cpu_worker_finish(lex_cpu_worker_t *w);

/* ---- Backends ---- */
bool lex_run_cpu(const lex_config_t *cfg, lex_stats_t *stats);

#ifdef TOKENDB_ENABLE_METAL
bool lex_run_metal(const lex_config_t *cfg, lex_stats_t *stats);
bool lex_metal_is_available(void);
#endif

#ifdef __cplusplus
}
#endif

#endif /* TOKENDB_LEXICON_H */
