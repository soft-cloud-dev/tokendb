#include "zone_extract.h"

#include <errno.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define NUM_BUCKETS 256u
#define BUCKET_MAX_ARENA (256u * 1024u * 1024u)

static inline uint64_t make_prefix8(const char *s, uint16_t len) {
    uint64_t v = 0;
    uint16_t n = len < 8 ? len : 8;
    for (uint16_t i = 0; i < n; i++) {
        v |= ((uint64_t)(uint8_t)s[i]) << (56 - i * 8);
    }
    return v;
}

typedef struct {
    pthread_mutex_t mu;
    char *arena;
    uint32_t arena_used;
    uint32_t arena_cap;
    bucket_item_t *items;
    size_t count;
    size_t cap;
    FILE *spill_fp;
    char *spill_path;
    uint64_t spilled_count;
    uint64_t spilled_bytes;
} primary_bucket_t;

struct bucket_sorter {
    primary_bucket_t buckets[NUM_BUCKETS];
    uint64_t memory_budget_bytes;
    char *spill_dir;
    pthread_mutex_t mem_mu;
    uint64_t total_mem_bytes;
};

bool bucket_stage_init(bucket_stage_t *st, size_t cap_items, size_t cap_bytes) {
    memset(st, 0, sizeof(*st));
    st->cap = cap_items < 256 ? 256 : cap_items;
    st->data_cap = cap_bytes < 4096 ? 4096 : cap_bytes;
    st->offsets = (uint32_t *)malloc(st->cap * sizeof(uint32_t));
    st->lengths = (uint16_t *)malloc(st->cap * sizeof(uint16_t));
    st->data = (char *)malloc(st->data_cap);
    if (!st->offsets || !st->lengths || !st->data) {
        bucket_stage_free(st);
        return false;
    }
    return true;
}

void bucket_stage_free(bucket_stage_t *st) {
    free(st->offsets);
    free(st->lengths);
    free(st->data);
    memset(st, 0, sizeof(*st));
}

bool bucket_stage_push(bucket_stage_t *st, const char *s, uint16_t len) {
    if (len == 0) return true;
    if (st->count == st->cap) {
        size_t ncap = st->cap * 2;
        uint32_t *no = (uint32_t *)realloc(st->offsets, ncap * sizeof(uint32_t));
        uint16_t *nl = (uint16_t *)realloc(st->lengths, ncap * sizeof(uint16_t));
        if (!no || !nl) {
            if (no) st->offsets = no;
            if (nl) st->lengths = nl;
            return false;
        }
        st->offsets = no;
        st->lengths = nl;
        st->cap = ncap;
    }
    if (st->data_used + len > st->data_cap) {
        size_t ncap = st->data_cap;
        while (ncap < st->data_used + len) ncap *= 2;
        char *nd = (char *)realloc(st->data, ncap);
        if (!nd) return false;
        st->data = nd;
        st->data_cap = ncap;
    }
    st->offsets[st->count] = (uint32_t)st->data_used;
    st->lengths[st->count] = len;
    memcpy(st->data + st->data_used, s, len);
    st->data_used += len;
    st->count++;
    return true;
}

bucket_sorter_t *bucket_sorter_create(uint64_t memory_budget_bytes, const char *spill_dir) {
    bucket_sorter_t *bs = (bucket_sorter_t *)calloc(1, sizeof(*bs));
    if (!bs) return NULL;
    bs->memory_budget_bytes = memory_budget_bytes ? memory_budget_bytes : (2048ULL * 1024ULL * 1024ULL);
    const char *dir = spill_dir;
    if (!dir || dir[0] == '\0') {
        dir = getenv("TMPDIR");
        if (!dir || dir[0] == '\0') dir = "/tmp";
    }
    bs->spill_dir = strdup(dir);
    if (!bs->spill_dir) {
        free(bs);
        return NULL;
    }
    pthread_mutex_init(&bs->mem_mu, NULL);
    for (uint32_t i = 0; i < NUM_BUCKETS; i++) {
        pthread_mutex_init(&bs->buckets[i].mu, NULL);
    }
    return bs;
}

void bucket_sorter_destroy(bucket_sorter_t *bs) {
    if (!bs) return;
    for (uint32_t i = 0; i < NUM_BUCKETS; i++) {
        primary_bucket_t *b = &bs->buckets[i];
        if (b->spill_fp) fclose(b->spill_fp);
        if (b->spill_path) {
            unlink(b->spill_path);
            free(b->spill_path);
        }
        free(b->arena);
        free(b->items);
        pthread_mutex_destroy(&b->mu);
    }
    pthread_mutex_destroy(&bs->mem_mu);
    free(bs->spill_dir);
    free(bs);
}

static bool open_bucket_spill(bucket_sorter_t *bs, primary_bucket_t *b, uint32_t b_idx) {
    if (b->spill_fp) return true;
    size_t dlen = strlen(bs->spill_dir);
    while (dlen > 1 && bs->spill_dir[dlen - 1] == '/') dlen--;
    b->spill_path = (char *)malloc(dlen + 64);
    if (!b->spill_path) return false;
    snprintf(b->spill_path, dlen + 64, "%.*s/tokendb_bkt_%lu_%02x.bin",
             (int)dlen, bs->spill_dir, (unsigned long)getpid(), b_idx);
    b->spill_fp = fopen(b->spill_path, "wb");
    return b->spill_fp != NULL;
}

static bool spill_bucket_locked(bucket_sorter_t *bs, primary_bucket_t *b, uint32_t b_idx) {
    if (b->count == 0) return true;
    if (!open_bucket_spill(bs, b, b_idx)) return false;

    for (size_t i = 0; i < b->count; i++) {
        uint16_t len = b->items[i].length;
        if (fwrite(&len, sizeof(len), 1, b->spill_fp) != 1) return false;
        if (fwrite(b->arena + b->items[i].offset, 1, len, b->spill_fp) != len) return false;
        b->spilled_bytes += sizeof(len) + len;
    }
    b->spilled_count += b->count;

    uint64_t freed = (uint64_t)b->arena_cap + (uint64_t)b->cap * sizeof(bucket_item_t);
    free(b->arena);
    free(b->items);
    b->arena = NULL;
    b->items = NULL;
    b->arena_used = 0;
    b->arena_cap = 0;
    b->count = 0;
    b->cap = 0;

    pthread_mutex_lock(&bs->mem_mu);
    if (bs->total_mem_bytes >= freed) bs->total_mem_bytes -= freed;
    else bs->total_mem_bytes = 0;
    pthread_mutex_unlock(&bs->mem_mu);
    return true;
}

static bool bucket_append_locked(bucket_sorter_t *bs, primary_bucket_t *b, uint32_t b_idx,
                                 const char *s, uint16_t len) {
    if (b->arena_used > BUCKET_MAX_ARENA - len ||
        (b->spill_fp != NULL && b->arena_used > 4u * 1024u * 1024u)) {
        if (!spill_bucket_locked(bs, b, b_idx)) return false;
    }

    uint64_t mem_delta = 0;
    if (b->count == b->cap) {
        size_t ncap = b->cap ? b->cap * 2 : 1024;
        bucket_item_t *ni = (bucket_item_t *)realloc(b->items, ncap * sizeof(bucket_item_t));
        if (!ni) return false;
        mem_delta += (uint64_t)(ncap - b->cap) * sizeof(bucket_item_t);
        b->items = ni;
        b->cap = ncap;
    }
    if ((uint64_t)b->arena_used + len > b->arena_cap) {
        uint64_t ncap64 = b->arena_cap ? (uint64_t)b->arena_cap * 2 : 16384;
        while (ncap64 < (uint64_t)b->arena_used + len) ncap64 *= 2;
        if (ncap64 > BUCKET_MAX_ARENA) ncap64 = BUCKET_MAX_ARENA;
        if (ncap64 < (uint64_t)b->arena_used + len) {
            if (!spill_bucket_locked(bs, b, b_idx)) return false;
            return bucket_append_locked(bs, b, b_idx, s, len);
        }
        char *na = (char *)realloc(b->arena, (size_t)ncap64);
        if (!na) return false;
        mem_delta += ncap64 - b->arena_cap;
        b->arena = na;
        b->arena_cap = (uint32_t)ncap64;
    }

    if (mem_delta > 0) {
        pthread_mutex_lock(&bs->mem_mu);
        bs->total_mem_bytes += mem_delta;
        bool over = (bs->total_mem_bytes > bs->memory_budget_bytes);
        pthread_mutex_unlock(&bs->mem_mu);
        if (over && b->arena_used >= 65536u) {
            if (!spill_bucket_locked(bs, b, b_idx)) return false;
            return bucket_append_locked(bs, b, b_idx, s, len);
        }
    }

    uint32_t off = b->arena_used;
    memcpy(b->arena + off, s, len);
    b->arena_used += len;
    b->items[b->count].prefix8 = make_prefix8(s, len);
    b->items[b->count].offset = off;
    b->items[b->count].length = len;
    b->items[b->count]._pad = 0;
    b->count++;
    return true;
}

bool bucket_sorter_add_handle(bucket_sorter_t *bs, const char *s, uint16_t len) {
    if (len == 0) return true;
    uint32_t b_idx = (uint8_t)s[0];
    primary_bucket_t *b = &bs->buckets[b_idx];
    pthread_mutex_lock(&b->mu);
    bool ok = bucket_append_locked(bs, b, b_idx, s, len);
    pthread_mutex_unlock(&b->mu);
    return ok;
}

bool bucket_sorter_flush_stage(bucket_sorter_t *bs, bucket_stage_t *st) {
    if (st->count == 0) return true;
    /* Group by primary byte in stage so each bucket lock is acquired once per flush */
    uint32_t counts[NUM_BUCKETS];
    memset(counts, 0, sizeof(counts));
    for (size_t i = 0; i < st->count; i++) {
        uint8_t b0 = (uint8_t)st->data[st->offsets[i]];
        counts[b0]++;
    }

    uint32_t pos[NUM_BUCKETS];
    uint32_t sum = 0;
    for (uint32_t b = 0; b < NUM_BUCKETS; b++) {
        pos[b] = sum;
        sum += counts[b];
    }

    uint32_t *order = (uint32_t *)malloc(st->count * sizeof(uint32_t));
    if (!order) return false;
    for (size_t i = 0; i < st->count; i++) {
        uint8_t b0 = (uint8_t)st->data[st->offsets[i]];
        order[pos[b0]++] = (uint32_t)i;
    }

    uint32_t start = 0;
    bool ok = true;
    for (uint32_t b_idx = 0; b_idx < NUM_BUCKETS; b_idx++) {
        uint32_t cnt = counts[b_idx];
        if (cnt == 0) continue;
        primary_bucket_t *b = &bs->buckets[b_idx];
        pthread_mutex_lock(&b->mu);
        for (uint32_t k = 0; k < cnt; k++) {
            uint32_t idx = order[start + k];
            if (!bucket_append_locked(bs, b, b_idx,
                                      st->data + st->offsets[idx],
                                      st->lengths[idx])) {
                ok = false;
                break;
            }
        }
        pthread_mutex_unlock(&b->mu);
        if (!ok) break;
        start += cnt;
    }

    free(order);
    st->count = 0;
    st->data_used = 0;
    return ok;
}

static inline int cmp_bucket_items(const bucket_item_t *a, const bucket_item_t *b, const char *arena) {
    if (a->prefix8 != b->prefix8) {
        return (a->prefix8 < b->prefix8) ? -1 : 1;
    }
    if (a->length <= 8 && b->length <= 8) {
        if (a->length != b->length) return (a->length < b->length) ? -1 : 1;
        return 0;
    }
    uint16_t ml = a->length < b->length ? a->length : b->length;
    if (ml > 8) {
        int c = memcmp(arena + a->offset + 8, arena + b->offset + 8, ml - 8);
        if (c != 0) return c;
    }
    if (a->length != b->length) return (a->length < b->length) ? -1 : 1;
    return 0;
}

static void sort_items_range(bucket_item_t *arr, size_t lo, size_t hi, const char *arena) {
    if (lo >= hi) return;
    size_t stack_lo[64], stack_hi[64];
    size_t sp = 0;
    stack_lo[sp] = lo;
    stack_hi[sp] = hi;
    sp++;

    while (sp > 0) {
        sp--;
        size_t l = stack_lo[sp];
        size_t h = stack_hi[sp];
        while (l < h) {
            if (h - l <= 24) {
                for (size_t i = l + 1; i <= h; i++) {
                    bucket_item_t key = arr[i];
                    size_t j = i;
                    while (j > l && cmp_bucket_items(&arr[j - 1], &key, arena) > 0) {
                        arr[j] = arr[j - 1];
                        j--;
                    }
                    arr[j] = key;
                }
                break;
            }

            size_t mid = l + (h - l) / 2;
            bucket_item_t piv = arr[mid];
            size_t i = l;
            size_t j = h;
            for (;;) {
                while (cmp_bucket_items(&arr[i], &piv, arena) < 0) i++;
                while (cmp_bucket_items(&arr[j], &piv, arena) > 0) j--;
                if (i >= j) break;
                bucket_item_t tmp = arr[i];
                arr[i] = arr[j];
                arr[j] = tmp;
                i++;
                j--;
            }

            if (j - l < h - (j + 1)) {
                if (j + 1 < h) {
                    stack_lo[sp] = j + 1;
                    stack_hi[sp] = h;
                    sp++;
                }
                h = j;
            } else {
                if (l < j) {
                    stack_lo[sp] = l;
                    stack_hi[sp] = j;
                    sp++;
                }
                l = j + 1;
            }
        }
    }
}

static bool load_spilled_bucket(primary_bucket_t *b) {
    if (!b->spill_fp) return true;
    if (fflush(b->spill_fp) != 0) return false;
    if (fclose(b->spill_fp) != 0) {
        b->spill_fp = NULL;
        return false;
    }
    b->spill_fp = NULL;

    FILE *fp = fopen(b->spill_path, "rb");
    if (!fp) return false;

    size_t total_cnt = (size_t)b->spilled_count + b->count;
    if (total_cnt > b->cap) {
        bucket_item_t *ni = (bucket_item_t *)realloc(b->items, total_cnt * sizeof(bucket_item_t));
        if (!ni) {
            fclose(fp);
            return false;
        }
        b->items = ni;
        b->cap = total_cnt;
    }

    size_t need_arena = (size_t)b->arena_used + (size_t)b->spilled_bytes;
    if (need_arena > b->arena_cap) {
        char *na = (char *)realloc(b->arena, need_arena);
        if (!na) {
            fclose(fp);
            return false;
        }
        b->arena = na;
        b->arena_cap = (uint32_t)need_arena;
    }

    uint16_t len = 0;
    while (fread(&len, sizeof(len), 1, fp) == 1) {
        if (fread(b->arena + b->arena_used, 1, len, fp) != len) {
            fclose(fp);
            return false;
        }
        b->items[b->count].prefix8 = make_prefix8(b->arena + b->arena_used, len);
        b->items[b->count].offset = b->arena_used;
        b->items[b->count].length = len;
        b->items[b->count]._pad = 0;
        b->arena_used += len;
        b->count++;
    }
    fclose(fp);
    unlink(b->spill_path);
    free(b->spill_path);
    b->spill_path = NULL;
    return true;
}

static bool sort_and_dedup_bucket(primary_bucket_t *b, char **out_buf, size_t *out_len,
                                  uint64_t *unique_cnt) {
    *out_buf = NULL;
    *out_len = 0;
    *unique_cnt = 0;

    if (!load_spilled_bucket(b)) return false;
    if (b->count == 0) return true;

    /* 2nd-level MSD bucket split on byte 1 when bucket has >= 4096 items */
    if (b->count >= 4096) {
        size_t hist[256];
        memset(hist, 0, sizeof(hist));
        for (size_t i = 0; i < b->count; i++) {
            uint8_t b1 = (uint8_t)((b->items[i].prefix8 >> 48) & 0xFFu);
            hist[b1]++;
        }
        size_t off[256], cur[256];
        size_t sum = 0;
        for (size_t c = 0; c < 256; c++) {
            off[c] = sum;
            cur[c] = sum;
            sum += hist[c];
        }
        bucket_item_t *tmp = (bucket_item_t *)malloc(b->count * sizeof(bucket_item_t));
        if (!tmp) return false;
        for (size_t i = 0; i < b->count; i++) {
            uint8_t b1 = (uint8_t)((b->items[i].prefix8 >> 48) & 0xFFu);
            tmp[cur[b1]++] = b->items[i];
        }
        memcpy(b->items, tmp, b->count * sizeof(bucket_item_t));
        free(tmp);

        for (size_t c = 0; c < 256; c++) {
            if (hist[c] > 1) {
                sort_items_range(b->items, off[c], off[c] + hist[c] - 1, b->arena);
            }
        }
    } else if (b->count > 1) {
        sort_items_range(b->items, 0, b->count - 1, b->arena);
    }

    /* Deduplicate and serialize unique lines */
    size_t est_bytes = b->arena_used + b->count;
    char *obuf = (char *)malloc(est_bytes);
    if (!obuf) return false;

    size_t opos = 0;
    uint64_t ucnt = 0;
    const bucket_item_t *prev = NULL;
    for (size_t i = 0; i < b->count; i++) {
        const bucket_item_t *cur = &b->items[i];
        if (prev && cmp_bucket_items(prev, cur, b->arena) == 0) {
            continue;
        }
        memcpy(obuf + opos, b->arena + cur->offset, cur->length);
        opos += cur->length;
        obuf[opos++] = '\n';
        ucnt++;
        prev = cur;
    }

    free(b->arena);
    free(b->items);
    b->arena = NULL;
    b->items = NULL;
    b->arena_cap = 0;
    b->cap = 0;
    b->count = 0;

    *out_buf = obuf;
    *out_len = opos;
    *unique_cnt = ucnt;
    return true;
}

typedef struct {
    bucket_sorter_t *bs;
    pthread_mutex_t mu;
    pthread_cond_t cond;
    uint32_t next_sort_bucket;
    uint32_t next_write_bucket;
    char *ready_buf[NUM_BUCKETS];
    size_t ready_len[NUM_BUCKETS];
    bool ready_flag[NUM_BUCKETS];
    FILE *out_fp;
    uint64_t unique_total;
    bool err;
} finalize_ctx_t;

static void *finalize_worker_main(void *arg) {
    finalize_ctx_t *fc = (finalize_ctx_t *)arg;
    for (;;) {
        pthread_mutex_lock(&fc->mu);
        if (fc->err || fc->next_sort_bucket >= NUM_BUCKETS) {
            pthread_mutex_unlock(&fc->mu);
            break;
        }
        uint32_t b_idx = fc->next_sort_bucket++;
        pthread_mutex_unlock(&fc->mu);

        char *obuf = NULL;
        size_t olen = 0;
        uint64_t ucnt = 0;
        if (!sort_and_dedup_bucket(&fc->bs->buckets[b_idx], &obuf, &olen, &ucnt)) {
            pthread_mutex_lock(&fc->mu);
            fc->err = true;
            pthread_cond_broadcast(&fc->cond);
            pthread_mutex_unlock(&fc->mu);
            break;
        }

        pthread_mutex_lock(&fc->mu);
        fc->ready_buf[b_idx] = obuf;
        fc->ready_len[b_idx] = olen;
        fc->ready_flag[b_idx] = true;
        fc->unique_total += ucnt;

        while (!fc->err && fc->next_write_bucket < NUM_BUCKETS &&
               fc->ready_flag[fc->next_write_bucket]) {
            uint32_t wb = fc->next_write_bucket;
            char *wbuf = fc->ready_buf[wb];
            size_t wlen = fc->ready_len[wb];
            fc->ready_buf[wb] = NULL;
            fc->ready_len[wb] = 0;
            fc->next_write_bucket++;
            pthread_mutex_unlock(&fc->mu);

            if (wlen > 0) {
                if (fwrite(wbuf, 1, wlen, fc->out_fp) != wlen) {
                    pthread_mutex_lock(&fc->mu);
                    fc->err = true;
                    pthread_cond_broadcast(&fc->cond);
                    pthread_mutex_unlock(&fc->mu);
                    free(wbuf);
                    return NULL;
                }
            }
            free(wbuf);
            pthread_mutex_lock(&fc->mu);
        }
        pthread_mutex_unlock(&fc->mu);
    }
    return NULL;
}

bool bucket_sorter_finalize(bucket_sorter_t *bs, uint32_t workers,
                            const char *output_path, uint64_t *unique_count_out) {
    FILE *out_fp = NULL;
    bool close_out = false;
    if (!output_path || strcmp(output_path, "-") == 0) {
        out_fp = stdout;
    } else {
        out_fp = fopen(output_path, "wb");
        if (!out_fp) return false;
        close_out = true;
    }
    setvbuf(out_fp, NULL, _IOFBF, 1024 * 1024);

    if (workers < 1) workers = 1;
    if (workers > 64) workers = 64;

    finalize_ctx_t fc;
    memset(&fc, 0, sizeof(fc));
    fc.bs = bs;
    fc.out_fp = out_fp;
    pthread_mutex_init(&fc.mu, NULL);
    pthread_cond_init(&fc.cond, NULL);

    if (workers == 1) {
        finalize_worker_main(&fc);
    } else {
        pthread_t *threads = (pthread_t *)calloc(workers, sizeof(pthread_t));
        if (!threads) {
            fc.err = true;
        } else {
            uint32_t spawned = 0;
            for (uint32_t i = 0; i < workers; i++) {
                if (pthread_create(&threads[i], NULL, finalize_worker_main, &fc) != 0) {
                    fc.err = true;
                    break;
                }
                spawned++;
            }
            for (uint32_t i = 0; i < spawned; i++) {
                pthread_join(threads[i], NULL);
            }
            free(threads);
        }
    }

    for (uint32_t i = 0; i < NUM_BUCKETS; i++) {
        free(fc.ready_buf[i]);
    }
    bool ok = !fc.err;
    if (fflush(out_fp) != 0) ok = false;
    if (close_out && fclose(out_fp) != 0) ok = false;
    if (unique_count_out) *unique_count_out = fc.unique_total;

    pthread_mutex_destroy(&fc.mu);
    pthread_cond_destroy(&fc.cond);
    return ok;
}
