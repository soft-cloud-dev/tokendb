#include "lexicon.h"

#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <time.h>

#define CPU_BATCH_HANDLES 16384u
#define CPU_BATCH_BYTES   (1024u * 1024u)

static double wall_seconds(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (double)ts.tv_sec + (double)ts.tv_nsec * 1e-9;
}

static uint64_t get_peak_rss_bytes(void) {
    struct rusage ru;
    if (getrusage(RUSAGE_SELF, &ru) != 0) return 0;
#ifdef __APPLE__
    return (uint64_t)ru.ru_maxrss;
#else
    return (uint64_t)ru.ru_maxrss * 1024ULL;
#endif
}

typedef struct {
    lex_batch_t *batch;
    uint64_t batch_id;
} queue_item_t;

typedef struct {
    queue_item_t *items;
    size_t cap;
    size_t head;
    size_t tail;
    size_t count;

    lex_batch_t **free_batches;
    size_t free_count;
    size_t free_cap;

    bool eof;
    bool error;
    pthread_mutex_t mu;
    pthread_cond_t not_empty;
    pthread_cond_t not_full;
    pthread_cond_t has_free;
} batch_queue_t;

static bool bq_init(batch_queue_t *q, size_t queue_cap, size_t num_batches) {
    memset(q, 0, sizeof(*q));
    q->cap = queue_cap;
    q->items = (queue_item_t *)calloc(queue_cap, sizeof(queue_item_t));
    q->free_cap = num_batches;
    q->free_batches = (lex_batch_t **)calloc(num_batches, sizeof(lex_batch_t *));
    if (!q->items || !q->free_batches) {
        free(q->items);
        free(q->free_batches);
        return false;
    }
    for (size_t i = 0; i < num_batches; i++) {
        lex_batch_t *b = (lex_batch_t *)malloc(sizeof(lex_batch_t));
        if (!b || !lex_batch_init(b, CPU_BATCH_HANDLES, CPU_BATCH_BYTES)) {
            free(b);
            for (size_t j = 0; j < i; j++) {
                lex_batch_free(q->free_batches[j]);
                free(q->free_batches[j]);
            }
            free(q->items);
            free(q->free_batches);
            return false;
        }
        q->free_batches[q->free_count++] = b;
    }
    pthread_mutex_init(&q->mu, NULL);
    pthread_cond_init(&q->not_empty, NULL);
    pthread_cond_init(&q->not_full, NULL);
    pthread_cond_init(&q->has_free, NULL);
    return true;
}

static void bq_free(batch_queue_t *q) {
    for (size_t i = 0; i < q->free_count; i++) {
        lex_batch_free(q->free_batches[i]);
        free(q->free_batches[i]);
    }
    while (q->count > 0) {
        lex_batch_t *b = q->items[q->head].batch;
        q->head = (q->head + 1) % q->cap;
        q->count--;
        lex_batch_free(b);
        free(b);
    }
    free(q->free_batches);
    free(q->items);
    pthread_mutex_destroy(&q->mu);
    pthread_cond_destroy(&q->not_empty);
    pthread_cond_destroy(&q->not_full);
    pthread_cond_destroy(&q->has_free);
}

static lex_batch_t *bq_acquire_free(batch_queue_t *q) {
    pthread_mutex_lock(&q->mu);
    while (q->free_count == 0 && !q->error) {
        pthread_cond_wait(&q->has_free, &q->mu);
    }
    lex_batch_t *b = NULL;
    if (!q->error && q->free_count > 0) {
        b = q->free_batches[--q->free_count];
    }
    pthread_mutex_unlock(&q->mu);
    return b;
}

static void bq_release_free(batch_queue_t *q, lex_batch_t *b) {
    pthread_mutex_lock(&q->mu);
    q->free_batches[q->free_count++] = b;
    pthread_cond_signal(&q->has_free);
    pthread_mutex_unlock(&q->mu);
}

static void bq_push(batch_queue_t *q, lex_batch_t *b, uint64_t batch_id) {
    pthread_mutex_lock(&q->mu);
    while (q->count == q->cap && !q->error) {
        pthread_cond_wait(&q->not_full, &q->mu);
    }
    if (!q->error) {
        q->items[q->tail].batch = b;
        q->items[q->tail].batch_id = batch_id;
        q->tail = (q->tail + 1) % q->cap;
        q->count++;
        pthread_cond_signal(&q->not_empty);
    } else {
        q->free_batches[q->free_count++] = b;
        pthread_cond_signal(&q->has_free);
    }
    pthread_mutex_unlock(&q->mu);
}

static bool bq_pop(batch_queue_t *q, lex_batch_t **out_b, uint64_t *out_id) {
    pthread_mutex_lock(&q->mu);
    while (q->count == 0 && !q->eof && !q->error) {
        pthread_cond_wait(&q->not_empty, &q->mu);
    }
    if (q->count == 0 || q->error) {
        pthread_mutex_unlock(&q->mu);
        return false;
    }
    *out_b = q->items[q->head].batch;
    *out_id = q->items[q->head].batch_id;
    q->head = (q->head + 1) % q->cap;
    q->count--;
    pthread_cond_signal(&q->not_full);
    pthread_mutex_unlock(&q->mu);
    return true;
}

static void bq_set_done(batch_queue_t *q, bool error) {
    pthread_mutex_lock(&q->mu);
    if (error) q->error = true;
    q->eof = true;
    pthread_cond_broadcast(&q->not_empty);
    pthread_cond_broadcast(&q->not_full);
    pthread_cond_broadcast(&q->has_free);
    pthread_mutex_unlock(&q->mu);
}

typedef struct {
    lex_cpu_worker_t *worker;
    batch_queue_t *queue;
    bool ok;
} worker_thread_arg_t;

static void *worker_thread_main(void *arg) {
    worker_thread_arg_t *wa = (worker_thread_arg_t *)arg;
    wa->ok = true;
    lex_batch_t *b = NULL;
    uint64_t batch_id = 0;
    while (bq_pop(wa->queue, &b, &batch_id)) {
        bool ok = lex_cpu_worker_process_batch(wa->worker, b, batch_id);
        bq_release_free(wa->queue, b);
        if (!ok) {
            wa->ok = false;
            bq_set_done(wa->queue, true);
            return NULL;
        }
    }
    return NULL;
}

bool lex_run_cpu(const lex_config_t *cfg, lex_stats_t *stats) {
    memset(stats, 0, sizeof(*stats));
    double t_start = wall_seconds();
    lex_crc32_init();

    uint32_t workers = cfg->workers ? cfg->workers : 1;
    uint64_t ht_budget = 0;
    if (cfg->memory_budget_bytes > 0) {
        /* Reserve modest headroom for batch buffers & extraction scratch */
        uint64_t queue_reserve = (uint64_t)workers * 2ULL * CPU_BATCH_BYTES;
        uint64_t avail = (cfg->memory_budget_bytes > queue_reserve + 65536ULL)
                             ? (cfg->memory_budget_bytes - queue_reserve)
                             : cfg->memory_budget_bytes;
        ht_budget = avail / workers;
        if (ht_budget < 4096ULL) ht_budget = 4096ULL;
    }

    lex_reader_t *reader = lex_reader_open(cfg->input_path);
    if (!reader) return false;

    lex_reducer_t reducer;
    if (!lex_reducer_init(&reducer, cfg)) {
        lex_reader_close(reader);
        return false;
    }

    lex_holdout_writer_t *holdout = NULL;
    if (cfg->holdout_path && cfg->holdout_path[0] != '\0') {
        holdout = lex_holdout_open(cfg->holdout_path, cfg->holdout_max);
        if (!holdout) {
            lex_reducer_free(&reducer);
            lex_reader_close(reader);
            return false;
        }
    }

    lex_cpu_worker_t *w_arr = (lex_cpu_worker_t *)calloc(workers, sizeof(lex_cpu_worker_t));
    if (!w_arr) {
        if (holdout) lex_holdout_close(holdout);
        lex_reducer_free(&reducer);
        lex_reader_close(reader);
        return false;
    }

    bool ok = true;
    for (uint32_t i = 0; i < workers; i++) {
        if (!lex_cpu_worker_init(&w_arr[i], i, cfg, ht_budget, &reducer, holdout)) {
            for (uint32_t j = 0; j < i; j++) lex_cpu_worker_free(&w_arr[j]);
            free(w_arr);
            if (holdout) lex_holdout_close(holdout);
            lex_reducer_free(&reducer);
            lex_reader_close(reader);
            return false;
        }
    }

    double t_ext_start = wall_seconds();

    if (workers == 1) {
        /* Fast single-threaded loop without thread/queue overhead */
        lex_batch_t batch;
        if (!lex_batch_init(&batch, CPU_BATCH_HANDLES, CPU_BATCH_BYTES)) {
            ok = false;
        } else {
            uint64_t batch_id = 0;
            int rc;
            while ((rc = lex_reader_next_batch(reader, &batch, CPU_BATCH_HANDLES, CPU_BATCH_BYTES)) > 0) {
                if (!lex_cpu_worker_process_batch(&w_arr[0], &batch, batch_id++)) {
                    ok = false;
                    break;
                }
            }
            if (rc < 0) ok = false;
            lex_batch_free(&batch);
        }
    } else {
        size_t q_cap = (size_t)workers * 2;
        size_t num_batches = q_cap + workers + 1;
        batch_queue_t q;
        if (!bq_init(&q, q_cap, num_batches)) {
            ok = false;
        } else {
            pthread_t *threads = (pthread_t *)calloc(workers, sizeof(pthread_t));
            worker_thread_arg_t *args = (worker_thread_arg_t *)calloc(workers, sizeof(worker_thread_arg_t));
            if (!threads || !args) {
                ok = false;
            } else {
                uint32_t spawned = 0;
                for (uint32_t i = 0; i < workers; i++) {
                    args[i].worker = &w_arr[i];
                    args[i].queue = &q;
                    args[i].ok = true;
                    if (pthread_create(&threads[i], NULL, worker_thread_main, &args[i]) != 0) {
                        ok = false;
                        bq_set_done(&q, true);
                        break;
                    }
                    spawned++;
                }

                uint64_t batch_id = 0;
                while (ok) {
                    lex_batch_t *b = bq_acquire_free(&q);
                    if (!b) {
                        ok = false;
                        break;
                    }
                    int rc = lex_reader_next_batch(reader, b, CPU_BATCH_HANDLES, CPU_BATCH_BYTES);
                    if (rc < 0) {
                        bq_release_free(&q, b);
                        ok = false;
                        bq_set_done(&q, true);
                        break;
                    }
                    if (rc == 0) {
                        bq_release_free(&q, b);
                        break;
                    }
                    bq_push(&q, b, batch_id++);
                }

                bq_set_done(&q, !ok);
                for (uint32_t i = 0; i < spawned; i++) {
                    pthread_join(threads[i], NULL);
                    if (!args[i].ok) ok = false;
                }
            }
            free(threads);
            free(args);
            bq_free(&q);
        }
    }

    lex_reader_close(reader);

    if (holdout) {
        /* Read saved count before close frees hw */
        if (!lex_holdout_close(holdout)) ok = false;
    }

    for (uint32_t i = 0; i < workers; i++) {
        stats->total_handles += w_arr[i].total_handles;
        stats->candidate_handles += w_arr[i].candidate_handles;
        stats->train_handles += w_arr[i].train_handles;
        stats->holdout_seen += w_arr[i].holdout_seen;
        stats->cpu_time_sec += w_arr[i].cpu_time_sec;
        if (ok && !lex_cpu_worker_finish(&w_arr[i])) {
            ok = false;
        }
    }
    stats->holdout_saved = (cfg->holdout_path && cfg->holdout_path[0] != '\0')
                               ? (stats->holdout_seen < cfg->holdout_max ? stats->holdout_seen : cfg->holdout_max)
                               : 0;

    double t_red_start = wall_seconds();
    stats->extract_time_sec = t_red_start - t_ext_start;

    if (ok && !lex_reducer_finalize(&reducer, stats)) {
        ok = false;
    }

    double t_end = wall_seconds();
    stats->reduce_time_sec = t_end - t_red_start;
    stats->wall_time_sec = t_end - t_start;
    stats->peak_rss_bytes = get_peak_rss_bytes();

    for (uint32_t i = 0; i < workers; i++) lex_cpu_worker_free(&w_arr[i]);
    free(w_arr);
    lex_reducer_free(&reducer);
    return ok;
}
