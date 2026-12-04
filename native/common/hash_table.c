#include "lexicon.h"

#include <stdlib.h>
#include <string.h>

static uint64_t hash_bytes(const char *s, uint16_t len, bool force_collision) {
    if (force_collision) {
        return UINT64_C(0x123456789ABCDEF0);
    }
    /* FNV-1a 64-bit + Murmur3 finalizer mixing */
    uint64_t h = UINT64_C(14695981039346656037);
    for (uint16_t i = 0; i < len; i++) {
        h ^= (uint8_t)s[i];
        h *= UINT64_C(1099511628211);
    }
    h ^= h >> 33;
    h *= UINT64_C(0xff51afd7ed558ccd);
    h ^= h >> 33;
    h *= UINT64_C(0xc4ceb9fe1a85ec53);
    h ^= h >> 33;
    return h;
}

static size_t next_pow2(size_t v) {
    if (v < 16) return 16;
    v--;
    v |= v >> 1;
    v |= v >> 2;
    v |= v >> 4;
    v |= v >> 8;
    v |= v >> 16;
#if SIZE_MAX > UINT32_MAX
    v |= v >> 32;
#endif
    return v + 1;
}

bool lex_ht_init(lex_hash_table_t *ht, size_t initial_cap, size_t initial_arena_cap,
                 uint64_t memory_budget_bytes, bool force_collision) {
    memset(ht, 0, sizeof(*ht));
    size_t cap = next_pow2(initial_cap < 1024 ? 1024 : initial_cap);
    size_t acap = initial_arena_cap < 4096 ? 4096 : initial_arena_cap;

    size_t entries_bytes = 0;
    if (!lex_mul_size(cap, sizeof(lex_entry_t), &entries_bytes)) return false;

    if (memory_budget_bytes > 0 && (uint64_t)entries_bytes + (uint64_t)acap > memory_budget_bytes) {
        /* Clamp initial sizes cleanly to fit tight memory budgets in spill tests */
        uint64_t max_entries_bytes = (memory_budget_bytes * 2) / 3;
        size_t max_cap = (size_t)(max_entries_bytes / sizeof(lex_entry_t));
        cap = 16;
        while (cap * 2 <= max_cap) cap *= 2;
        if (!lex_mul_size(cap, sizeof(lex_entry_t), &entries_bytes)) return false;
        if ((uint64_t)entries_bytes >= memory_budget_bytes) return false;
        acap = (size_t)(memory_budget_bytes - entries_bytes);
        if (acap > 4096) acap = 4096;
        if (acap < 64) return false;
    }

    ht->entries = (lex_entry_t *)calloc(cap, sizeof(lex_entry_t));
    ht->arena = (char *)malloc(acap);
    if (!ht->entries || !ht->arena) {
        free(ht->entries);
        free(ht->arena);
        memset(ht, 0, sizeof(*ht));
        return false;
    }
    ht->capacity = cap;
    ht->count = 0;
    ht->arena_used = 0;
    ht->arena_cap = acap;
    ht->memory_budget_bytes = memory_budget_bytes;
    ht->max_load_pct = 70;
    ht->force_collision = force_collision;
    return true;
}

void lex_ht_free(lex_hash_table_t *ht) {
    free(ht->entries);
    free(ht->arena);
    memset(ht, 0, sizeof(*ht));
}

void lex_ht_reset(lex_hash_table_t *ht) {
    if (ht->entries && ht->capacity > 0) {
        memset(ht->entries, 0, ht->capacity * sizeof(lex_entry_t));
    }
    ht->count = 0;
    ht->arena_used = 0;
}

size_t lex_ht_memory_bytes(const lex_hash_table_t *ht) {
    return ht->capacity * sizeof(lex_entry_t) + ht->arena_cap;
}

static lex_ht_status_t ht_rehash(lex_hash_table_t *ht, size_t new_cap) {
    size_t new_entries_bytes = 0;
    if (!lex_mul_size(new_cap, sizeof(lex_entry_t), &new_entries_bytes)) {
        return LEX_HT_ERR_OVERFLOW;
    }
    if (ht->memory_budget_bytes > 0) {
        uint64_t total = (uint64_t)new_entries_bytes + (uint64_t)ht->arena_cap;
        if (total > ht->memory_budget_bytes) {
            return LEX_HT_OOM_BUDGET;
        }
    }

    lex_entry_t *new_entries = (lex_entry_t *)calloc(new_cap, sizeof(lex_entry_t));
    if (!new_entries) {
        return LEX_HT_ERR_ALLOC;
    }

    size_t mask = new_cap - 1;
    for (size_t i = 0; i < ht->capacity; i++) {
        const lex_entry_t *src = &ht->entries[i];
        if (src->count == 0) continue;
        size_t idx = (size_t)src->hash & mask;
        while (new_entries[idx].count != 0) {
            idx = (idx + 1) & mask;
        }
        new_entries[idx] = *src;
    }

    free(ht->entries);
    ht->entries = new_entries;
    ht->capacity = new_cap;
    return LEX_HT_OK;
}

static lex_ht_status_t ht_grow_arena(lex_hash_table_t *ht, size_t min_need) {
    size_t new_acap = ht->arena_cap;
    while (new_acap < min_need) {
        if (new_acap > SIZE_MAX / 2) return LEX_HT_ERR_OVERFLOW;
        new_acap *= 2;
    }
    if (new_acap > UINT32_MAX) {
        new_acap = UINT32_MAX;
        if (new_acap < min_need) return LEX_HT_OOM_BUDGET;
    }
    if (ht->memory_budget_bytes > 0) {
        uint64_t entries_bytes = (uint64_t)ht->capacity * sizeof(lex_entry_t);
        if (entries_bytes >= ht->memory_budget_bytes) return LEX_HT_OOM_BUDGET;
        uint64_t avail = ht->memory_budget_bytes - entries_bytes;
        if ((uint64_t)new_acap > avail) {
            if ((uint64_t)min_need <= avail) {
                new_acap = (size_t)avail;
            } else {
                return LEX_HT_OOM_BUDGET;
            }
        }
    }
    char *new_arena = (char *)realloc(ht->arena, new_acap);
    if (!new_arena) return LEX_HT_ERR_ALLOC;
    ht->arena = new_arena;
    ht->arena_cap = new_acap;
    return LEX_HT_OK;
}

lex_ht_status_t lex_ht_add(lex_hash_table_t *ht,
                           const char *key, uint16_t byte_len, uint16_t cp_len,
                           uint64_t delta) {
    if (delta == 0 || byte_len == 0) return LEX_HT_OK;

    uint64_t h = hash_bytes(key, byte_len, ht->force_collision);
    size_t mask = ht->capacity - 1;
    size_t idx = (size_t)h & mask;

    for (;;) {
        lex_entry_t *e = &ht->entries[idx];
        if (e->count == 0) {
            break;
        }
        if (e->hash == h && e->byte_length == byte_len &&
            memcmp(ht->arena + e->key_offset, key, byte_len) == 0) {
            if (!lex_add_u64(e->count, delta, &e->count)) {
                return LEX_HT_ERR_OVERFLOW;
            }
            return LEX_HT_OK;
        }
        idx = (idx + 1) & mask;
    }

    /* New key: check load factor before inserting */
    if ((ht->count + 1) * 100 > ht->capacity * ht->max_load_pct) {
        if (ht->capacity > SIZE_MAX / 2) return LEX_HT_ERR_OVERFLOW;
        lex_ht_status_t st = ht_rehash(ht, ht->capacity * 2);
        if (st != LEX_HT_OK) return st;
        mask = ht->capacity - 1;
        idx = (size_t)h & mask;
        while (ht->entries[idx].count != 0) {
            idx = (idx + 1) & mask;
        }
    }

    /* Check arena capacity */
    if (ht->arena_used > (size_t)UINT32_MAX - byte_len) {
        return LEX_HT_OOM_BUDGET;
    }
    size_t need_arena = ht->arena_used + byte_len;
    if (need_arena > ht->arena_cap) {
        lex_ht_status_t st = ht_grow_arena(ht, need_arena);
        if (st != LEX_HT_OK) return st;
    }

    uint32_t offset = (uint32_t)ht->arena_used;
    memcpy(ht->arena + offset, key, byte_len);
    ht->arena_used = need_arena;

    lex_entry_t *e = &ht->entries[idx];
    e->hash = h;
    e->count = delta;
    e->key_offset = offset;
    e->byte_length = byte_len;
    e->codepoint_length = cp_len;
    ht->count++;
    return LEX_HT_OK;
}

static const lex_hash_table_t *g_sort_ht = NULL;

static int cmp_entry_idx(const void *pa, const void *pb) {
    uint32_t ia = *(const uint32_t *)pa;
    uint32_t ib = *(const uint32_t *)pb;
    const lex_entry_t *ea = &g_sort_ht->entries[ia];
    const lex_entry_t *eb = &g_sort_ht->entries[ib];
    uint16_t min_len = ea->byte_length < eb->byte_length ? ea->byte_length : eb->byte_length;
    int c = memcmp(g_sort_ht->arena + ea->key_offset,
                   g_sort_ht->arena + eb->key_offset,
                   min_len);
    if (c != 0) return c;
    if (ea->byte_length < eb->byte_length) return -1;
    if (ea->byte_length > eb->byte_length) return 1;
    return 0;
}

bool lex_ht_sorted_indices(const lex_hash_table_t *ht, uint32_t **out_indices) {
    *out_indices = NULL;
    if (ht->count == 0) return true;
    uint32_t *arr = (uint32_t *)malloc(ht->count * sizeof(uint32_t));
    if (!arr) return false;
    size_t n = 0;
    for (size_t i = 0; i < ht->capacity; i++) {
        if (ht->entries[i].count != 0) {
            arr[n++] = (uint32_t)i;
        }
    }
    /* Note: qsort_r differs between macOS and Linux; use simple in-file mergesort/quicksort
       or mutex if needed. Here we write a thread-safe iterative/recursive sort! */
    (void)cmp_entry_idx;
    (void)g_sort_ht;

    /* Thread-safe 3-way / Hoare quicksort over arr[0..n-1] */
    if (n > 1) {
        size_t *stack_lo = (size_t *)malloc(64 * sizeof(size_t));
        size_t *stack_hi = (size_t *)malloc(64 * sizeof(size_t));
        size_t stack_cap = 64;
        if (!stack_lo || !stack_hi) {
            free(stack_lo);
            free(stack_hi);
            free(arr);
            return false;
        }
        size_t sp = 0;
        stack_lo[sp] = 0;
        stack_hi[sp] = n - 1;
        sp++;

        while (sp > 0) {
            sp--;
            size_t lo = stack_lo[sp];
            size_t hi = stack_hi[sp];
            while (lo < hi) {
                if (hi - lo <= 16) {
                    /* Insertion sort for small subarrays */
                    for (size_t i = lo + 1; i <= hi; i++) {
                        uint32_t key_idx = arr[i];
                        const lex_entry_t *ek = &ht->entries[key_idx];
                        const char *kp = ht->arena + ek->key_offset;
                        size_t j = i;
                        while (j > lo) {
                            const lex_entry_t *ej = &ht->entries[arr[j - 1]];
                            uint16_t ml = ej->byte_length < ek->byte_length ? ej->byte_length : ek->byte_length;
                            int c = memcmp(ht->arena + ej->key_offset, kp, ml);
                            if (c < 0 || (c == 0 && ej->byte_length <= ek->byte_length)) break;
                            arr[j] = arr[j - 1];
                            j--;
                        }
                        arr[j] = key_idx;
                    }
                    break;
                }
                size_t mid = lo + (hi - lo) / 2;
                uint32_t piv = arr[mid];
                const lex_entry_t *ep = &ht->entries[piv];
                const char *pp = ht->arena + ep->key_offset;
                uint16_t plen = ep->byte_length;

                size_t i = lo;
                size_t j = hi;
                for (;;) {
                    for (;;) {
                        const lex_entry_t *ei = &ht->entries[arr[i]];
                        uint16_t ml = ei->byte_length < plen ? ei->byte_length : plen;
                        int c = memcmp(ht->arena + ei->key_offset, pp, ml);
                        if (c > 0 || (c == 0 && ei->byte_length >= plen)) break;
                        i++;
                    }
                    for (;;) {
                        const lex_entry_t *ej = &ht->entries[arr[j]];
                        uint16_t ml = ej->byte_length < plen ? ej->byte_length : plen;
                        int c = memcmp(ht->arena + ej->key_offset, pp, ml);
                        if (c < 0 || (c == 0 && ej->byte_length <= plen)) break;
                        j--;
                    }
                    if (i >= j) break;
                    uint32_t tmp = arr[i];
                    arr[i] = arr[j];
                    arr[j] = tmp;
                    i++;
                    j--;
                }

                /* Partition is [lo..j] and [j+1..hi] */
                if (j - lo < hi - (j + 1)) {
                    if (j + 1 < hi) {
                        if (sp == stack_cap) {
                            stack_cap *= 2;
                            stack_lo = (size_t *)realloc(stack_lo, stack_cap * sizeof(size_t));
                            stack_hi = (size_t *)realloc(stack_hi, stack_cap * sizeof(size_t));
                        }
                        stack_lo[sp] = j + 1;
                        stack_hi[sp] = hi;
                        sp++;
                    }
                    hi = j;
                } else {
                    if (lo < j) {
                        if (sp == stack_cap) {
                            stack_cap *= 2;
                            stack_lo = (size_t *)realloc(stack_lo, stack_cap * sizeof(size_t));
                            stack_hi = (size_t *)realloc(stack_hi, stack_cap * sizeof(size_t));
                        }
                        stack_lo[sp] = lo;
                        stack_hi[sp] = j;
                        sp++;
                    }
                    lo = j + 1;
                }
            }
        }
        free(stack_lo);
        free(stack_hi);
    }

    *out_indices = arr;
    return true;
}
