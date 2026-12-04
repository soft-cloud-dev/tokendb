#include "lexicon.h"

#include <errno.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define MERGE_FANIN 64u

static pthread_mutex_t g_reducer_lock = PTHREAD_MUTEX_INITIALIZER;

void lex_config_init_defaults(lex_config_t *cfg) {
    memset(cfg, 0, sizeof(*cfg));
    cfg->min_word_len = 2;
    cfg->max_word_len = 24;
    cfg->k_lex = 25;
    cfg->k_lex_two_char = 200;
    cfg->cost_step = 0.5;
    cfg->holdout_mod = 200;
    cfg->holdout_max = 50000;
    cfg->workers = 4;
    cfg->memory_budget_bytes = 2048ULL * 1024ULL * 1024ULL;
    cfg->batch_handles = 131072;
    cfg->threadgroup_size = 128;
    cfg->backend = LEX_BACKEND_CPU;
    cfg->metal_mode = LEX_METAL_EXTRACT;
}

bool lex_reducer_init(lex_reducer_t *red, const lex_config_t *cfg) {
    memset(red, 0, sizeof(*red));
    red->cfg = cfg;
    red->cap_runs = 16;
    red->runs = (lex_run_file_t *)calloc(red->cap_runs, sizeof(lex_run_file_t));
    if (!red->runs) return false;
    return true;
}

void lex_reducer_free(lex_reducer_t *red) {
    if (!red) return;
    for (size_t i = 0; i < red->num_runs; i++) {
        if (red->runs[i].is_temp && red->runs[i].path) {
            unlink(red->runs[i].path);
        }
        free(red->runs[i].path);
        free(red->runs[i].mem_indices);
    }
    free(red->runs);
    memset(red, 0, sizeof(*red));
}

static char *make_run_path(lex_reducer_t *red) {
    pthread_mutex_lock(&g_reducer_lock);
    uint64_t id = red->next_run_id++;
    pthread_mutex_unlock(&g_reducer_lock);

    const char *dir = red->cfg->spill_dir;
    if (!dir || dir[0] == '\0') {
        dir = getenv("TMPDIR");
        if (!dir || dir[0] == '\0') dir = "/tmp";
    }
    size_t dlen = strlen(dir);
    while (dlen > 1 && dir[dlen - 1] == '/') dlen--;

    char *path = (char *)malloc(dlen + 64);
    if (!path) return NULL;
    snprintf(path, dlen + 64, "%.*s/tokendb_run_%lu_%llu.bin",
             (int)dlen, dir, (unsigned long)getpid(), (unsigned long long)id);
    return path;
}

static bool append_run_entry(lex_reducer_t *red, lex_run_file_t entry) {
    pthread_mutex_lock(&g_reducer_lock);
    if (red->num_runs == red->cap_runs) {
        size_t ncap = red->cap_runs * 2;
        lex_run_file_t *nr = (lex_run_file_t *)realloc(red->runs, ncap * sizeof(lex_run_file_t));
        if (!nr) {
            pthread_mutex_unlock(&g_reducer_lock);
            return false;
        }
        red->runs = nr;
        red->cap_runs = ncap;
    }
    red->runs[red->num_runs++] = entry;
    pthread_mutex_unlock(&g_reducer_lock);
    return true;
}

bool lex_reducer_add_run_file(lex_reducer_t *red, const char *path, bool is_temp) {
    char *dup = strdup(path);
    if (!dup) return false;
    lex_run_file_t entry;
    memset(&entry, 0, sizeof(entry));
    entry.path = dup;
    entry.is_temp = is_temp;
    if (!append_run_entry(red, entry)) {
        free(dup);
        return false;
    }
    return true;
}

bool lex_reducer_add_ht(lex_reducer_t *red, const lex_hash_table_t *ht) {
    if (!ht || ht->count == 0) return true;
    uint32_t *indices = NULL;
    if (!lex_ht_sorted_indices(ht, &indices)) return false;

    lex_run_file_t entry;
    memset(&entry, 0, sizeof(entry));
    entry.mem_ht = ht;
    entry.mem_indices = indices;
    entry.mem_count = ht->count;
    if (!append_run_entry(red, entry)) {
        free(indices);
        return false;
    }
    return true;
}

typedef struct {
    uint16_t byte_len;
    uint16_t cp_len;
    uint64_t count;
} spill_hdr_t;

static bool write_spill_record(FILE *fp, const char *key, uint16_t byte_len, uint16_t cp_len, uint64_t count,
                               uint64_t *bytes_written) {
    spill_hdr_t h;
    h.byte_len = byte_len;
    h.cp_len = cp_len;
    h.count = count;
    if (fwrite(&h, sizeof(h), 1, fp) != 1) return false;
    if (fwrite(key, 1, byte_len, fp) != byte_len) return false;
    *bytes_written += sizeof(h) + byte_len;
    return true;
}

bool lex_reducer_spill_ht(lex_reducer_t *red, const lex_hash_table_t *ht) {
    if (!ht || ht->count == 0) return true;

    uint32_t *indices = NULL;
    if (!lex_ht_sorted_indices(ht, &indices)) return false;

    char *path = make_run_path(red);
    if (!path) {
        free(indices);
        return false;
    }

    FILE *fp = fopen(path, "wb");
    if (!fp) {
        free(path);
        free(indices);
        return false;
    }

    uint64_t written = 0;
    bool ok = true;
    for (size_t i = 0; i < ht->count; i++) {
        const lex_entry_t *e = &ht->entries[indices[i]];
        if (!write_spill_record(fp, ht->arena + e->key_offset,
                                e->byte_length, e->codepoint_length, e->count, &written)) {
            ok = false;
            break;
        }
    }
    if (fflush(fp) != 0) ok = false;
    if (fclose(fp) != 0) ok = false;
    free(indices);

    if (!ok) {
        unlink(path);
        free(path);
        return false;
    }

    pthread_mutex_lock(&g_reducer_lock);
    red->spill_runs++;
    red->spill_bytes += written;
    pthread_mutex_unlock(&g_reducer_lock);

    if (!lex_reducer_add_run_file(red, path, true)) {
        unlink(path);
        free(path);
        return false;
    }
    free(path);
    return true;
}

bool lex_reducer_add_sorted_items(lex_reducer_t *red, const lex_kv_item_t *items, size_t n) {
    if (n == 0) return true;
    char *path = make_run_path(red);
    if (!path) return false;

    FILE *fp = fopen(path, "wb");
    if (!fp) {
        free(path);
        return false;
    }

    uint64_t written = 0;
    bool ok = true;
    for (size_t i = 0; i < n; i++) {
        if (!write_spill_record(fp, items[i].key, items[i].byte_len, items[i].cp_len,
                                items[i].count, &written)) {
            ok = false;
            break;
        }
    }
    if (fflush(fp) != 0) ok = false;
    if (fclose(fp) != 0) ok = false;

    if (!ok) {
        unlink(path);
        free(path);
        return false;
    }

    pthread_mutex_lock(&g_reducer_lock);
    red->spill_runs++;
    red->spill_bytes += written;
    pthread_mutex_unlock(&g_reducer_lock);

    if (!lex_reducer_add_run_file(red, path, true)) {
        unlink(path);
        free(path);
        return false;
    }
    free(path);
    return true;
}

typedef struct {
    FILE *fp;
    const lex_hash_table_t *mem_ht;
    const uint32_t *mem_indices;
    size_t mem_count;
    size_t mem_pos;
    bool valid;
    bool err;
    uint16_t byte_len;
    uint16_t cp_len;
    uint64_t count;
    char key[LEX_MAX_WORD_BYTES + 1];
} run_cursor_t;

static bool cursor_next(run_cursor_t *c) {
    if (c->mem_ht) {
        if (c->mem_pos >= c->mem_count) {
            c->valid = false;
            return false;
        }
        const lex_entry_t *e = &c->mem_ht->entries[c->mem_indices[c->mem_pos++]];
        if (e->byte_length == 0 || e->byte_length > LEX_MAX_WORD_BYTES) {
            c->valid = false;
            c->err = true;
            return false;
        }
        memcpy(c->key, c->mem_ht->arena + e->key_offset, e->byte_length);
        c->key[e->byte_length] = '\0';
        c->byte_len = e->byte_length;
        c->cp_len = e->codepoint_length;
        c->count = e->count;
        c->valid = true;
        return true;
    }

    spill_hdr_t h;
    size_t n = fread(&h, 1, sizeof(h), c->fp);
    if (n == 0) {
        c->valid = false;
        if (ferror(c->fp)) c->err = true;
        return false;
    }
    if (n != sizeof(h) || h.byte_len == 0 || h.byte_len > LEX_MAX_WORD_BYTES) {
        c->valid = false;
        c->err = true;
        return false;
    }
    if (fread(c->key, 1, h.byte_len, c->fp) != h.byte_len) {
        c->valid = false;
        c->err = true;
        return false;
    }
    c->key[h.byte_len] = '\0';
    c->byte_len = h.byte_len;
    c->cp_len = h.cp_len;
    c->count = h.count;
    c->valid = true;
    return true;
}

static int cmp_cursors(const run_cursor_t *a, const run_cursor_t *b) {
    uint16_t ml = a->byte_len < b->byte_len ? a->byte_len : b->byte_len;
    int c = memcmp(a->key, b->key, ml);
    if (c != 0) return c;
    if (a->byte_len < b->byte_len) return -1;
    if (a->byte_len > b->byte_len) return 1;
    return 0;
}

static void heap_sift_down(run_cursor_t **heap, size_t n, size_t idx) {
    for (;;) {
        size_t l = 2 * idx + 1;
        size_t r = 2 * idx + 2;
        size_t smallest = idx;
        if (l < n && cmp_cursors(heap[l], heap[smallest]) < 0) smallest = l;
        if (r < n && cmp_cursors(heap[r], heap[smallest]) < 0) smallest = r;
        if (smallest == idx) break;
        run_cursor_t *tmp = heap[idx];
        heap[idx] = heap[smallest];
        heap[smallest] = tmp;
        idx = smallest;
    }
}

typedef bool (*merged_emit_fn)(void *ctx, const char *key, uint16_t byte_len, uint16_t cp_len, uint64_t count);

static bool merge_runs(lex_run_file_t *runs, size_t nruns, merged_emit_fn emit, void *ctx) {
    run_cursor_t *cursors = (run_cursor_t *)calloc(nruns, sizeof(run_cursor_t));
    run_cursor_t **heap = (run_cursor_t **)calloc(nruns, sizeof(run_cursor_t *));
    if (!cursors || !heap) {
        free(cursors);
        free(heap);
        return false;
    }

    size_t heap_n = 0;
    bool ok = true;
    for (size_t i = 0; i < nruns; i++) {
        if (runs[i].mem_ht) {
            cursors[i].mem_ht = runs[i].mem_ht;
            cursors[i].mem_indices = runs[i].mem_indices;
            cursors[i].mem_count = runs[i].mem_count;
            cursors[i].mem_pos = 0;
        } else {
            cursors[i].fp = fopen(runs[i].path, "rb");
            if (!cursors[i].fp) {
                ok = false;
                break;
            }
        }
        if (cursor_next(&cursors[i])) {
            heap[heap_n++] = &cursors[i];
        } else if (cursors[i].err) {
            ok = false;
            break;
        }
    }

    if (ok && heap_n > 0) {
        for (size_t i = heap_n / 2; i > 0; i--) {
            heap_sift_down(heap, heap_n, i - 1);
        }

        char cur_key[LEX_MAX_WORD_BYTES + 1];
        while (heap_n > 0) {
            run_cursor_t *top = heap[0];
            uint16_t cur_blen = top->byte_len;
            uint16_t cur_cplen = top->cp_len;
            memcpy(cur_key, top->key, cur_blen);
            cur_key[cur_blen] = '\0';
            uint64_t sum = 0;

            while (heap_n > 0) {
                run_cursor_t *c = heap[0];
                if (c->byte_len != cur_blen || memcmp(c->key, cur_key, cur_blen) != 0) {
                    break;
                }
                if (!lex_add_u64(sum, c->count, &sum)) {
                    ok = false;
                    break;
                }
                if (cursor_next(c)) {
                    heap_sift_down(heap, heap_n, 0);
                } else {
                    if (c->err) {
                        ok = false;
                        break;
                    }
                    heap[0] = heap[--heap_n];
                    if (heap_n > 0) heap_sift_down(heap, heap_n, 0);
                }
            }
            if (!ok) break;
            if (!emit(ctx, cur_key, cur_blen, cur_cplen, sum)) {
                ok = false;
                break;
            }
        }
    }

    for (size_t i = 0; i < nruns; i++) {
        if (cursors[i].fp) fclose(cursors[i].fp);
    }
    free(cursors);
    free(heap);
    return ok;
}

typedef struct {
    FILE *fp;
    uint64_t written;
} intermediate_emit_ctx_t;

static bool intermediate_emit(void *vctx, const char *key, uint16_t byte_len, uint16_t cp_len, uint64_t count) {
    intermediate_emit_ctx_t *ctx = (intermediate_emit_ctx_t *)vctx;
    return write_spill_record(ctx->fp, key, byte_len, cp_len, count, &ctx->written);
}

typedef struct {
    uint64_t count;
    uint32_t offset;
    uint16_t byte_len;
} kept_word_t;

typedef struct {
    const lex_config_t *cfg;
    FILE *counts_fp;
    uint64_t total_observations;
    uint64_t unfiltered_vocab;
    kept_word_t *kept;
    size_t kept_n;
    size_t kept_cap;
    char *arena;
    size_t arena_used;
    size_t arena_cap;
} final_emit_ctx_t;

static bool final_emit(void *vctx, const char *key, uint16_t byte_len, uint16_t cp_len, uint64_t count) {
    final_emit_ctx_t *ctx = (final_emit_ctx_t *)vctx;
    if (!lex_add_u64(ctx->total_observations, count, &ctx->total_observations)) {
        return false;
    }
    ctx->unfiltered_vocab++;

    if (ctx->counts_fp) {
        if (fprintf(ctx->counts_fp, "%.*s\t%llu\n", (int)byte_len, key, (unsigned long long)count) < 0) {
            return false;
        }
    }

    uint64_t req = (cp_len == 2) ? ctx->cfg->k_lex_two_char : ctx->cfg->k_lex;
    if (count < req) return true;

    if (ctx->kept_n == ctx->kept_cap) {
        size_t ncap = (ctx->kept_cap == 0) ? 4096 : ctx->kept_cap * 2;
        kept_word_t *nk = (kept_word_t *)realloc(ctx->kept, ncap * sizeof(kept_word_t));
        if (!nk) return false;
        ctx->kept = nk;
        ctx->kept_cap = ncap;
    }
    if (ctx->arena_used > (size_t)UINT32_MAX - byte_len) return false;
    if (ctx->arena_used + byte_len > ctx->arena_cap) {
        size_t ncap = (ctx->arena_cap == 0) ? 65536 : ctx->arena_cap * 2;
        while (ncap < ctx->arena_used + byte_len) {
            if (ncap > SIZE_MAX / 2) return false;
            ncap *= 2;
        }
        if (ncap > UINT32_MAX) ncap = UINT32_MAX;
        char *na = (char *)realloc(ctx->arena, ncap);
        if (!na) return false;
        ctx->arena = na;
        ctx->arena_cap = ncap;
    }

    uint32_t off = (uint32_t)ctx->arena_used;
    memcpy(ctx->arena + off, key, byte_len);
    ctx->arena_used += byte_len;
    ctx->kept[ctx->kept_n].count = count;
    ctx->kept[ctx->kept_n].offset = off;
    ctx->kept[ctx->kept_n].byte_len = byte_len;
    ctx->kept_n++;
    return true;
}

bool lex_reducer_finalize(lex_reducer_t *red, lex_stats_t *stats) {
    const lex_config_t *cfg = red->cfg;

    /* Bounded-fan-in multi-pass merge while num_runs > MERGE_FANIN */
    while (red->num_runs > MERGE_FANIN) {
        size_t batch = MERGE_FANIN;
        char *out_path = make_run_path(red);
        if (!out_path) return false;

        FILE *fp = fopen(out_path, "wb");
        if (!fp) {
            free(out_path);
            return false;
        }
        intermediate_emit_ctx_t ictx = { fp, 0 };
        bool ok = merge_runs(red->runs, batch, intermediate_emit, &ictx);
        if (fflush(fp) != 0) ok = false;
        if (fclose(fp) != 0) ok = false;
        if (!ok) {
            unlink(out_path);
            free(out_path);
            return false;
        }
        red->spill_runs++;
        red->spill_bytes += ictx.written;

        for (size_t i = 0; i < batch; i++) {
            if (red->runs[i].is_temp && red->runs[i].path) {
                unlink(red->runs[i].path);
            }
            free(red->runs[i].path);
            free(red->runs[i].mem_indices);
        }
        size_t rem = red->num_runs - batch;
        memmove(red->runs, red->runs + batch, rem * sizeof(lex_run_file_t));
        red->num_runs = rem;

        if (!lex_reducer_add_run_file(red, out_path, true)) {
            unlink(out_path);
            free(out_path);
            return false;
        }
        free(out_path);
    }

    FILE *counts_fp = NULL;
    if (cfg->counts_path && cfg->counts_path[0] != '\0') {
        counts_fp = fopen(cfg->counts_path, "w");
        if (!counts_fp) return false;
    }

    final_emit_ctx_t fctx;
    memset(&fctx, 0, sizeof(fctx));
    fctx.cfg = cfg;
    fctx.counts_fp = counts_fp;

    bool ok = true;
    if (red->num_runs > 0) {
        ok = merge_runs(red->runs, red->num_runs, final_emit, &fctx);
    }

    if (counts_fp) {
        if (fflush(counts_fp) != 0) ok = false;
        if (fclose(counts_fp) != 0) ok = false;
    }

    if (!ok) {
        free(fctx.kept);
        free(fctx.arena);
        return false;
    }

    FILE *out_fp = NULL;
    bool close_out = false;
    if (!cfg->output_path || strcmp(cfg->output_path, "-") == 0) {
        out_fp = stdout;
    } else {
        out_fp = fopen(cfg->output_path, "w");
        if (!out_fp) {
            free(fctx.kept);
            free(fctx.arena);
            return false;
        }
        close_out = true;
    }

    for (size_t i = 0; i < fctx.kept_n; i++) {
        uint64_t cost_milli = lex_quantize_cost_milli(fctx.kept[i].count,
                                                      fctx.total_observations,
                                                      cfg->cost_step);
        if (fprintf(out_fp, "%.*s\t%llu\n",
                    (int)fctx.kept[i].byte_len,
                    fctx.arena + fctx.kept[i].offset,
                    (unsigned long long)cost_milli) < 0) {
            ok = false;
            break;
        }
    }

    if (fflush(out_fp) != 0) ok = false;
    if (close_out && fclose(out_fp) != 0) ok = false;

    stats->total_observations = fctx.total_observations;
    stats->unfiltered_vocab = fctx.unfiltered_vocab;
    stats->vocab_size = fctx.kept_n;
    stats->spill_runs = red->spill_runs;
    stats->spill_bytes = red->spill_bytes;

    free(fctx.kept);
    free(fctx.arena);
    return ok;
}

/* ---- Holdout Coordinator ---- */
typedef struct holdout_pending {
    uint64_t batch_id;
    char *buf;
    size_t buf_len;
    size_t count;
    struct holdout_pending *next;
} holdout_pending_t;

struct lex_holdout_writer {
    FILE *fp;
    uint64_t max_records;
    uint64_t saved;
    uint64_t next_batch_id;
    pthread_mutex_t mu;
    holdout_pending_t *head;
    bool err;
};

lex_holdout_writer_t *lex_holdout_open(const char *path, uint64_t max_records) {
    if (!path || path[0] == '\0') return NULL;
    FILE *fp = fopen(path, "w");
    if (!fp) return NULL;
    lex_holdout_writer_t *hw = (lex_holdout_writer_t *)calloc(1, sizeof(*hw));
    if (!hw) {
        fclose(fp);
        return NULL;
    }
    hw->fp = fp;
    hw->max_records = max_records;
    pthread_mutex_init(&hw->mu, NULL);
    return hw;
}

static bool holdout_flush_buf(lex_holdout_writer_t *hw, const char *buf, size_t buf_len, size_t count) {
    if (count == 0 || hw->saved >= hw->max_records) return true;
    uint64_t rem = hw->max_records - hw->saved;
    if (count <= rem) {
        if (fwrite(buf, 1, buf_len, hw->fp) != buf_len) return false;
        hw->saved += count;
    } else {
        size_t pos = 0;
        uint64_t written = 0;
        while (written < rem && pos < buf_len) {
            const char *nl = (const char *)memchr(buf + pos, '\n', buf_len - pos);
            size_t line_len = nl ? (size_t)(nl - (buf + pos) + 1) : (buf_len - pos);
            if (fwrite(buf + pos, 1, line_len, hw->fp) != line_len) return false;
            pos += line_len;
            written++;
        }
        hw->saved += written;
    }
    return true;
}

bool lex_holdout_submit_batch(lex_holdout_writer_t *hw,
                              uint64_t batch_id,
                              const char *data, const uint32_t *offsets, const uint32_t *lengths,
                              size_t n, uint64_t *saved_out) {
    if (!hw) return true;

    /* Pre-serialize outside lock */
    char *buf = NULL;
    size_t buf_len = 0;
    if (n > 0) {
        for (size_t i = 0; i < n; i++) buf_len += lengths[i] + 1;
        buf = (char *)malloc(buf_len);
        if (!buf) return false;
        size_t pos = 0;
        for (size_t i = 0; i < n; i++) {
            if (lengths[i] > 0) {
                memcpy(buf + pos, data + offsets[i], lengths[i]);
                pos += lengths[i];
            }
            buf[pos++] = '\n';
        }
    }

    pthread_mutex_lock(&hw->mu);
    if (hw->err) {
        pthread_mutex_unlock(&hw->mu);
        free(buf);
        return false;
    }

    if (batch_id == hw->next_batch_id) {
        if (buf && !holdout_flush_buf(hw, buf, buf_len, n)) {
            hw->err = true;
            pthread_mutex_unlock(&hw->mu);
            free(buf);
            return false;
        }
        free(buf);
        hw->next_batch_id++;

        while (hw->head && hw->head->batch_id == hw->next_batch_id) {
            holdout_pending_t *p = hw->head;
            hw->head = p->next;
            if (p->buf && !holdout_flush_buf(hw, p->buf, p->buf_len, p->count)) {
                hw->err = true;
                free(p->buf);
                free(p);
                pthread_mutex_unlock(&hw->mu);
                return false;
            }
            free(p->buf);
            free(p);
            hw->next_batch_id++;
        }
    } else {
        if (hw->saved >= hw->max_records) {
            free(buf);
            buf = NULL;
            buf_len = 0;
            n = 0;
        }
        holdout_pending_t *node = (holdout_pending_t *)malloc(sizeof(*node));
        if (!node) {
            hw->err = true;
            pthread_mutex_unlock(&hw->mu);
            free(buf);
            return false;
        }
        node->batch_id = batch_id;
        node->buf = buf;
        node->buf_len = buf_len;
        node->count = n;
        /* Insert sorted by batch_id */
        holdout_pending_t **pp = &hw->head;
        while (*pp && (*pp)->batch_id < batch_id) {
            pp = &(*pp)->next;
        }
        node->next = *pp;
        *pp = node;
    }

    if (saved_out) *saved_out = hw->saved;
    pthread_mutex_unlock(&hw->mu);
    return true;
}

bool lex_holdout_close(lex_holdout_writer_t *hw) {
    if (!hw) return true;
    bool ok = !hw->err;
    holdout_pending_t *p = hw->head;
    while (p) {
        if (ok && p->buf) {
            if (!holdout_flush_buf(hw, p->buf, p->buf_len, p->count)) ok = false;
        }
        holdout_pending_t *nxt = p->next;
        free(p->buf);
        free(p);
        p = nxt;
    }
    if (fflush(hw->fp) != 0) ok = false;
    if (fclose(hw->fp) != 0) ok = false;
    pthread_mutex_destroy(&hw->mu);
    free(hw);
    return ok;
}
