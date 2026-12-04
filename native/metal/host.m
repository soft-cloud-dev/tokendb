#import <Foundation/Foundation.h>
#import <Metal/Metal.h>
#include <mach-o/dyld.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <time.h>

#include "lexicon.h"
#include "metal_types.h"

#define NUM_RING_SLOTS 3u
#define MAX_GPU_HANDLE_LEN 4096u
#define DEFAULT_GPU_BATCH_BYTES (16u * 1024u * 1024u)

static double wall_seconds(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (double)ts.tv_sec + (double)ts.tv_nsec * 1e-9;
}

static uint64_t get_peak_rss_bytes(void) {
    struct rusage ru;
    if (getrusage(RUSAGE_SELF, &ru) != 0) return 0;
    return (uint64_t)ru.ru_maxrss;
}

static double get_process_cpu_seconds(void) {
    struct rusage ru;
    if (getrusage(RUSAGE_SELF, &ru) != 0) return 0.0;
    return (double)ru.ru_utime.tv_sec + (double)ru.ru_utime.tv_usec * 1e-6 +
           (double)ru.ru_stime.tv_sec + (double)ru.ru_stime.tv_usec * 1e-6;
}

static bool is_gpu_eligible_handle(const char *h, uint32_t len, uint32_t min_wlen, uint32_t *out_cap) {
    if (len == 0 || len > MAX_GPU_HANDLE_LEN) return false;
    if (memchr(h, '-', len) == NULL) return false;

    for (uint32_t i = 0; i < len; i++) {
        uint8_t c = (uint8_t)h[i];
        if (c == 0 || c >= 128) return false;
    }

    /* Check if any dot-delimited label starts with xn-- (case-insensitive) */
    uint32_t pos = 0;
    while (pos < len) {
        uint32_t rem = len - pos;
        if (rem > 4 &&
            (h[pos] == 'x' || h[pos] == 'X') &&
            (h[pos + 1] == 'n' || h[pos + 1] == 'N') &&
            h[pos + 2] == '-' && h[pos + 3] == '-') {
            return false;
        }
        const char *dot = (const char *)memchr(h + pos, '.', rem);
        if (!dot) break;
        pos = (uint32_t)(dot - h) + 1u;
    }

    uint32_t cap = (min_wlen >= 2u) ? (len / 2u) : ((len + 1u) / 2u);
    if (cap == 0u) cap = 1u;
    *out_cap = cap;
    return true;
}

static NSString *read_text_file(NSString *path) {
    NSError *err = nil;
    return [NSString stringWithContentsOfFile:path encoding:NSUTF8StringEncoding error:&err];
}

static NSString *find_shader_dir(const lex_config_t *cfg) {
    NSFileManager *fm = [NSFileManager defaultManager];
    if (cfg && cfg->shader_dir && cfg->shader_dir[0] != '\0') {
        NSString *explicitDir = [NSString stringWithUTF8String:cfg->shader_dir];
        NSString *probe = [explicitDir stringByAppendingPathComponent:@"extract.metal"];
        return [fm fileExistsAtPath:probe] ? explicitDir : nil;
    }

    NSMutableArray<NSString *> *candidates = [NSMutableArray array];
    [candidates addObject:@"native/metal"];
    [candidates addObject:@"metal"];

    char exe_buf[4096];
    uint32_t exe_sz = sizeof(exe_buf);
    if (_NSGetExecutablePath(exe_buf, &exe_sz) == 0) {
        NSString *exePath = [[NSString stringWithUTF8String:exe_buf] stringByStandardizingPath];
        NSString *exeDir = [exePath stringByDeletingLastPathComponent];
        [candidates addObject:[exeDir stringByAppendingPathComponent:@"metal"]];
        [candidates addObject:[[exeDir stringByDeletingLastPathComponent] stringByAppendingPathComponent:@"native/metal"]];
        [candidates addObject:[exeDir stringByAppendingPathComponent:@"../native/metal"]];
    }

    for (NSString *dir in candidates) {
        NSString *probe = [dir stringByAppendingPathComponent:@"extract.metal"];
        if ([fm fileExistsAtPath:probe]) {
            return dir;
        }
    }
    return nil;
}

static NSString *strip_include_metal_types(NSString *src) {
    NSArray<NSString *> *lines = [src componentsSeparatedByString:@"\n"];
    NSMutableArray<NSString *> *kept = [NSMutableArray arrayWithCapacity:[lines count]];
    for (NSString *ln in lines) {
        if ([ln rangeOfString:@"#include \"metal_types.h\""].location != NSNotFound) {
            continue;
        }
        [kept addObject:ln];
    }
    return [kept componentsJoinedByString:@"\n"];
}

static id<MTLLibrary> compile_metal_library(id<MTLDevice> dev, const lex_config_t *cfg, NSError **out_err) {
    NSString *sdir = find_shader_dir(cfg);
    if (!sdir) {
        if (out_err) {
            *out_err = [NSError errorWithDomain:@"TokenDBMetal" code:1
                                       userInfo:@{NSLocalizedDescriptionKey: @"Could not locate native/metal shader directory"}];
        }
        return nil;
    }

    NSString *incDir = [[sdir stringByDeletingLastPathComponent] stringByAppendingPathComponent:@"include"];
    NSString *typesPath = [incDir stringByAppendingPathComponent:@"metal_types.h"];
    if (![[NSFileManager defaultManager] fileExistsAtPath:typesPath]) {
        typesPath = @"native/include/metal_types.h";
    }
    NSString *typesSrc = read_text_file(typesPath);
    if (!typesSrc) {
        if (out_err) {
            *out_err = [NSError errorWithDomain:@"TokenDBMetal" code:2
                                       userInfo:@{NSLocalizedDescriptionKey: @"Could not read metal_types.h"}];
        }
        return nil;
    }

    NSArray<NSString *> *files = @[@"extract.metal", @"scan.metal", @"compact.metal", @"radix_sort.metal", @"reduce.metal"];
    NSMutableString *combined = [NSMutableString string];
    [combined appendString:@"#define __METAL_VERSION__ 1\n"];
    [combined appendString:typesSrc];
    [combined appendString:@"\n"];

    for (NSString *fn in files) {
        NSString *p = [sdir stringByAppendingPathComponent:fn];
        NSString *s = read_text_file(p);
        if (!s) {
            if (out_err) {
                NSString *msg = [NSString stringWithFormat:@"Could not read shader file: %@", p];
                *out_err = [NSError errorWithDomain:@"TokenDBMetal" code:3
                                           userInfo:@{NSLocalizedDescriptionKey: msg}];
            }
            return nil;
        }
        [combined appendString:@"\n// ---- "];
        [combined appendString:fn];
        [combined appendString:@" ----\n"];
        [combined appendString:strip_include_metal_types(s)];
        [combined appendString:@"\n"];
    }

    MTLCompileOptions *opts = [[MTLCompileOptions alloc] init];
    if (@available(macOS 15.0, *)) {
        opts.mathMode = MTLMathModeSafe;
    }
    return [dev newLibraryWithSource:combined options:opts error:out_err];
}

typedef struct {
    id<MTLDevice> dev;
    id<MTLCommandQueue> queue;
    id<MTLComputePipelineState> pso_extract;
    id<MTLComputePipelineState> pso_mask;
    id<MTLComputePipelineState> pso_scan_blocks;
    id<MTLComputePipelineState> pso_add_offsets;
    id<MTLComputePipelineState> pso_write_total;
    id<MTLComputePipelineState> pso_compact;
    id<MTLComputePipelineState> pso_radix_hist;
    id<MTLComputePipelineState> pso_radix_scatter;
    id<MTLComputePipelineState> pso_detect_bounds;
    id<MTLComputePipelineState> pso_collect_starts;
    id<MTLComputePipelineState> pso_emit_reduced;
    uint32_t max_buf_len;
} metal_pipelines_t;

static id<MTLComputePipelineState> make_pso(id<MTLDevice> dev, id<MTLLibrary> lib, NSString *name, NSError **err) {
    id<MTLFunction> fn = [lib newFunctionWithName:name];
    if (!fn) {
        if (err) {
            NSString *msg = [NSString stringWithFormat:@"Missing Metal kernel function: %@", name];
            *err = [NSError errorWithDomain:@"TokenDBMetal" code:4 userInfo:@{NSLocalizedDescriptionKey: msg}];
        }
        return nil;
    }
    return [dev newComputePipelineStateWithFunction:fn error:err];
}

static uint32_t choose_tg_size(id<MTLComputePipelineState> pso, uint32_t requested) {
    NSUInteger max_tg = [pso maxTotalThreadsPerThreadgroup];
    uint32_t tg = requested;
    while (tg > max_tg && tg > 1u) {
        tg >>= 1u;
    }
    if (tg == 0u) tg = 1u;
    return tg;
}

static bool init_pipelines(metal_pipelines_t *mp, const lex_config_t *cfg) {
    *mp = (metal_pipelines_t){0};
    mp->dev = MTLCreateSystemDefaultDevice();
    if (!mp->dev) {
        fprintf(stderr, "error: no Metal GPU device available\n");
        return false;
    }
    mp->queue = [mp->dev newCommandQueue];
    if (!mp->queue) {
        fprintf(stderr, "error: failed to create MTLCommandQueue\n");
        return false;
    }
    NSUInteger maxb = [mp->dev maxBufferLength];
    mp->max_buf_len = (maxb > (NSUInteger)UINT32_MAX) ? UINT32_MAX : (uint32_t)maxb;

    NSError *err = nil;
    id<MTLLibrary> lib = compile_metal_library(mp->dev, cfg, &err);
    if (!lib) {
        fprintf(stderr, "error: Metal library compile failed: %s\n",
                err ? [[err localizedDescription] UTF8String] : "unknown");
        return false;
    }

    mp->pso_extract = make_pso(mp->dev, lib, @"k01_extract_ascii", &err);
    mp->pso_mask = make_pso(mp->dev, lib, @"mask_token_counts", &err);
    mp->pso_scan_blocks = make_pso(mp->dev, lib, @"scan_blocks_u32", &err);
    mp->pso_add_offsets = make_pso(mp->dev, lib, @"add_block_offsets_u32", &err);
    mp->pso_write_total = make_pso(mp->dev, lib, @"write_total_compacted", &err);
    mp->pso_compact = make_pso(mp->dev, lib, @"k02_k03_compact_and_encode", &err);
    mp->pso_radix_hist = make_pso(mp->dev, lib, @"radix_histogram", &err);
    mp->pso_radix_scatter = make_pso(mp->dev, lib, @"radix_scatter", &err);
    mp->pso_detect_bounds = make_pso(mp->dev, lib, @"k05_detect_boundaries", &err);
    mp->pso_collect_starts = make_pso(mp->dev, lib, @"k05_collect_run_starts", &err);
    mp->pso_emit_reduced = make_pso(mp->dev, lib, @"k05_emit_reduced_runs", &err);

    if (!mp->pso_extract || !mp->pso_mask || !mp->pso_scan_blocks || !mp->pso_add_offsets ||
        !mp->pso_write_total || !mp->pso_compact || !mp->pso_radix_hist || !mp->pso_radix_scatter ||
        !mp->pso_detect_bounds || !mp->pso_collect_starts || !mp->pso_emit_reduced) {
        fprintf(stderr, "error: Metal pipeline creation failed: %s\n",
                err ? [[err localizedDescription] UTF8String] : "unknown");
        return false;
    }
    return true;
}

typedef enum {
    SLOT_FREE = 0,
    SLOT_CPU_WRITING = 1,
    SLOT_GPU_RUNNING = 2,
    SLOT_CPU_READING = 3
} slot_state_t;

typedef struct {
    slot_state_t state;
    uint64_t batch_id;
    lex_batch_t raw_batch;

    uint32_t num_gpu_handles;
    uint32_t input_bytes_used;
    uint32_t total_span_slots;

    uint32_t *gpu_to_batch_idx;
    int32_t *batch_to_gpu_idx;
    uint32_t *ho_offsets;
    uint32_t *ho_lengths;
    size_t ho_cap;

    id<MTLBuffer> input_buf;
    id<MTLBuffer> handles_buf;
    id<MTLBuffer> spans_buf;
    id<MTLBuffer> counts_buf;
    id<MTLBuffer> mask_buf;
    id<MTLBuffer> prefix_buf;
    id<MTLBuffer> status_buf;
    id<MTLBuffer> params_buf;

    /* Reduce mode buffers */
    id<MTLBuffer> keys_a_buf;
    id<MTLBuffer> keys_b_buf;
    id<MTLBuffer> scan_tmp1_buf;
    id<MTLBuffer> scan_tmp2_buf;
    id<MTLBuffer> hist_buf;
    id<MTLBuffer> hist_offsets_buf;
    id<MTLBuffer> is_head_buf;
    id<MTLBuffer> head_ids_buf;
    id<MTLBuffer> run_starts_buf;
    id<MTLBuffer> reduced_buf;

    size_t input_buf_cap;
    size_t handles_buf_cap;
    size_t spans_buf_cap;
    size_t keys_cap;
    size_t scan_tmp_cap;
    size_t hist_cap;

    uint64_t allocated_bytes;
    id<MTLCommandBuffer> cb;
} metal_slot_t;

static id<MTLBuffer> alloc_shared_buf(id<MTLDevice> dev, size_t bytes, uint32_t max_buf_len,
                                      uint64_t *track_bytes) {
    if (bytes == 0) bytes = 64;
    if (bytes > max_buf_len) return nil;
    id<MTLBuffer> b = [dev newBufferWithLength:bytes options:MTLResourceStorageModeShared];
    if (b && track_bytes) *track_bytes += [b length];
    return b;
}

static bool ensure_slot_extract_buffers(metal_pipelines_t *mp, metal_slot_t *s,
                                        uint32_t need_handles, uint32_t need_bytes, uint32_t need_spans,
                                        bool reduce_mode) {
    if (need_handles > s->handles_buf_cap) {
        size_t ncap = s->handles_buf_cap ? s->handles_buf_cap : 4096;
        while (ncap < need_handles) ncap *= 2;
        if (ncap > UINT32_MAX / sizeof(handle_t)) return false;

        if (s->handles_buf) s->allocated_bytes -= [s->handles_buf length];
        if (s->counts_buf) s->allocated_bytes -= [s->counts_buf length];
        if (s->mask_buf) s->allocated_bytes -= [s->mask_buf length];
        if (s->prefix_buf) s->allocated_bytes -= [s->prefix_buf length];

        s->handles_buf = alloc_shared_buf(mp->dev, ncap * sizeof(handle_t), mp->max_buf_len, &s->allocated_bytes);
        s->counts_buf = alloc_shared_buf(mp->dev, ncap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
        s->mask_buf = alloc_shared_buf(mp->dev, ncap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
        s->prefix_buf = alloc_shared_buf(mp->dev, ncap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
        if (!s->handles_buf || !s->counts_buf || !s->mask_buf || !s->prefix_buf) return false;

        free(s->gpu_to_batch_idx);
        free(s->batch_to_gpu_idx);
        s->gpu_to_batch_idx = (uint32_t *)malloc(ncap * sizeof(uint32_t));
        s->batch_to_gpu_idx = (int32_t *)malloc(ncap * sizeof(int32_t));
        if (!s->gpu_to_batch_idx || !s->batch_to_gpu_idx) return false;
        s->handles_buf_cap = ncap;
    }

    if (need_bytes > s->input_buf_cap) {
        size_t ncap = s->input_buf_cap ? s->input_buf_cap : (4u * 1024u * 1024u);
        while (ncap < need_bytes) ncap *= 2;
        if (ncap > UINT32_MAX) return false;
        if (s->input_buf) s->allocated_bytes -= [s->input_buf length];
        s->input_buf = alloc_shared_buf(mp->dev, ncap, mp->max_buf_len, &s->allocated_bytes);
        if (!s->input_buf) return false;
        s->input_buf_cap = ncap;
    }

    if (need_spans > s->spans_buf_cap) {
        size_t ncap = s->spans_buf_cap ? s->spans_buf_cap : (256u * 1024u);
        while (ncap < need_spans) ncap *= 2;
        if (ncap > UINT32_MAX / sizeof(token_span_t)) return false;
        if (s->spans_buf) s->allocated_bytes -= [s->spans_buf length];
        s->spans_buf = alloc_shared_buf(mp->dev, ncap * sizeof(token_span_t), mp->max_buf_len, &s->allocated_bytes);
        if (!s->spans_buf) return false;
        s->spans_buf_cap = ncap;
    }

    if (!s->status_buf) {
        s->status_buf = alloc_shared_buf(mp->dev, sizeof(gpu_status_t), mp->max_buf_len, &s->allocated_bytes);
        if (!s->status_buf) return false;
    }
    if (!s->params_buf) {
        s->params_buf = alloc_shared_buf(mp->dev, sizeof(gpu_params_t), mp->max_buf_len, &s->allocated_bytes);
        if (!s->params_buf) return false;
    }

    if (reduce_mode) {
        if (s->scan_tmp_cap < 65536u) {
            size_t tcap = 65536u;
            s->scan_tmp1_buf = alloc_shared_buf(mp->dev, tcap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
            s->scan_tmp2_buf = alloc_shared_buf(mp->dev, tcap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
            if (!s->scan_tmp1_buf || !s->scan_tmp2_buf) return false;
            s->scan_tmp_cap = tcap;
        }
    }
    return true;
}

static bool ensure_slot_reduce_buffers(metal_pipelines_t *mp, metal_slot_t *s,
                                       uint32_t num_tokens, uint32_t tg_size) {
    if (num_tokens > s->keys_cap) {
        size_t ncap = s->keys_cap ? s->keys_cap : 65536u;
        while (ncap < num_tokens) ncap *= 2;
        if (ncap > UINT32_MAX / sizeof(gpu_reduced_entry_t)) return false;

        if (s->keys_a_buf) s->allocated_bytes -= [s->keys_a_buf length];
        if (s->keys_b_buf) s->allocated_bytes -= [s->keys_b_buf length];
        if (s->is_head_buf) s->allocated_bytes -= [s->is_head_buf length];
        if (s->head_ids_buf) s->allocated_bytes -= [s->head_ids_buf length];
        if (s->run_starts_buf) s->allocated_bytes -= [s->run_starts_buf length];
        if (s->reduced_buf) s->allocated_bytes -= [s->reduced_buf length];

        s->keys_a_buf = alloc_shared_buf(mp->dev, ncap * sizeof(gpu_key_t), mp->max_buf_len, &s->allocated_bytes);
        s->keys_b_buf = alloc_shared_buf(mp->dev, ncap * sizeof(gpu_key_t), mp->max_buf_len, &s->allocated_bytes);
        s->is_head_buf = alloc_shared_buf(mp->dev, ncap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
        s->head_ids_buf = alloc_shared_buf(mp->dev, ncap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
        s->run_starts_buf = alloc_shared_buf(mp->dev, ncap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
        s->reduced_buf = alloc_shared_buf(mp->dev, ncap * sizeof(gpu_reduced_entry_t), mp->max_buf_len, &s->allocated_bytes);

        if (!s->keys_a_buf || !s->keys_b_buf || !s->is_head_buf ||
            !s->head_ids_buf || !s->run_starts_buf || !s->reduced_buf) {
            return false;
        }
        s->keys_cap = ncap;
    }

    uint32_t tile_size = tg_size * 4u;
    uint32_t num_groups = (num_tokens + tile_size - 1u) / tile_size;
    if (num_groups == 0u) num_groups = 1u;
    size_t need_hist = (size_t)256u * (size_t)num_groups;
    if (need_hist > s->hist_cap) {
        size_t ncap = s->hist_cap ? s->hist_cap : 65536u;
        while (ncap < need_hist) ncap *= 2;
        if (s->hist_buf) s->allocated_bytes -= [s->hist_buf length];
        if (s->hist_offsets_buf) s->allocated_bytes -= [s->hist_offsets_buf length];
        s->hist_buf = alloc_shared_buf(mp->dev, ncap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
        s->hist_offsets_buf = alloc_shared_buf(mp->dev, ncap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
        if (!s->hist_buf || !s->hist_offsets_buf) return false;
        s->hist_cap = ncap;
    }

    size_t max_scan_in = (need_hist > num_tokens) ? need_hist : num_tokens;
    if (s->num_gpu_handles > max_scan_in) max_scan_in = s->num_gpu_handles;
    size_t need_scan = (max_scan_in / tg_size) * 2u + 512u;
    if (need_scan > s->scan_tmp_cap) {
        size_t ncap = s->scan_tmp_cap ? s->scan_tmp_cap : 65536u;
        while (ncap < need_scan) ncap *= 2;
        if (s->scan_tmp1_buf) s->allocated_bytes -= [s->scan_tmp1_buf length];
        if (s->scan_tmp2_buf) s->allocated_bytes -= [s->scan_tmp2_buf length];
        s->scan_tmp1_buf = alloc_shared_buf(mp->dev, ncap * sizeof(uint32_t), mp->max_buf_len, &s->allocated_bytes);
        s->scan_tmp2_buf = alloc_shared_buf(mp->dev, 64u, mp->max_buf_len, &s->allocated_bytes);
        if (!s->scan_tmp1_buf || !s->scan_tmp2_buf) return false;
        s->scan_tmp_cap = ncap;
    }
    return true;
}

static void encode_scan_u32_rec(metal_pipelines_t *mp, id<MTLCommandBuffer> cb,
                                id<MTLBuffer> in_buf, NSUInteger in_off,
                                id<MTLBuffer> out_buf, NSUInteger out_off,
                                id<MTLBuffer> tmp_buf, NSUInteger tmp_off_bytes,
                                uint32_t count, uint32_t tg_req) {
    if (count == 0u) return;
    uint32_t tg = choose_tg_size(mp->pso_scan_blocks, tg_req);
    uint32_t nblocks = (count + tg - 1u) / tg;

    {
        id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
        [enc setComputePipelineState:mp->pso_scan_blocks];
        [enc setBuffer:in_buf offset:in_off atIndex:0];
        [enc setBuffer:out_buf offset:out_off atIndex:1];
        [enc setBuffer:tmp_buf offset:tmp_off_bytes atIndex:2];
        [enc setBytes:&count length:sizeof(count) atIndex:3];
        [enc dispatchThreadgroups:MTLSizeMake(nblocks, 1, 1) threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
        [enc endEncoding];
    }

    if (nblocks <= 1u) return;

    NSUInteger next_tmp_off = tmp_off_bytes + (NSUInteger)nblocks * sizeof(uint32_t);
    /* Align to 16 bytes for Metal buffer offset alignment safety */
    next_tmp_off = (next_tmp_off + 15u) & ~(NSUInteger)15u;

    encode_scan_u32_rec(mp, cb,
                        tmp_buf, tmp_off_bytes,
                        tmp_buf, tmp_off_bytes,
                        tmp_buf, next_tmp_off,
                        nblocks, tg_req);

    {
        id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
        [enc setComputePipelineState:mp->pso_add_offsets];
        [enc setBuffer:out_buf offset:out_off atIndex:0];
        [enc setBuffer:tmp_buf offset:tmp_off_bytes atIndex:1];
        [enc setBytes:&count length:sizeof(count) atIndex:2];
        [enc dispatchThreadgroups:MTLSizeMake(nblocks, 1, 1) threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
        [enc endEncoding];
    }
}

static void encode_scan_u32(metal_pipelines_t *mp, id<MTLCommandBuffer> cb,
                            id<MTLBuffer> in_buf, id<MTLBuffer> out_buf,
                            id<MTLBuffer> tmp1_buf, id<MTLBuffer> tmp2_buf,
                            uint32_t count, uint32_t tg_req) {
    (void)tmp2_buf;
    encode_scan_u32_rec(mp, cb, in_buf, 0, out_buf, 0, tmp1_buf, 0, count, tg_req);
}

static bool prepare_slot_and_submit_k01(metal_pipelines_t *mp, metal_slot_t *s,
                                        const lex_config_t *cfg) {
    uint32_t n = s->raw_batch.num_handles;
    uint32_t est_bytes = (uint32_t)(s->raw_batch.data_used < UINT32_MAX ? s->raw_batch.data_used : UINT32_MAX);
    uint32_t est_spans = (est_bytes / 2u) + n + 64u;

    if (!ensure_slot_extract_buffers(mp, s, n ? n : 1u, est_bytes ? est_bytes : 64u,
                                     est_spans, cfg->metal_mode == LEX_METAL_REDUCE)) {
        return false;
    }

    uint8_t *dst_bytes = (uint8_t *)[s->input_buf contents];
    handle_t *dst_handles = (handle_t *)[s->handles_buf contents];
    uint32_t g_cnt = 0;
    uint32_t byte_off = 0;
    uint32_t span_off = 0;

    for (uint32_t i = 0; i < n; i++) {
        const char *h = s->raw_batch.data + s->raw_batch.offsets[i];
        uint32_t hlen = s->raw_batch.lengths[i];
        uint32_t cap = 0;
        if (is_gpu_eligible_handle(h, hlen, cfg->min_word_len, &cap) &&
            (uint64_t)byte_off + hlen <= s->input_buf_cap &&
            (uint64_t)span_off + cap <= s->spans_buf_cap) {
            memcpy(dst_bytes + byte_off, h, hlen);
            dst_handles[g_cnt].offset = byte_off;
            dst_handles[g_cnt].length = hlen;
            dst_handles[g_cnt].output_offset = span_off;
            dst_handles[g_cnt].output_capacity = cap;
            s->gpu_to_batch_idx[g_cnt] = i;
            s->batch_to_gpu_idx[i] = (int32_t)g_cnt;
            g_cnt++;
            byte_off += hlen;
            span_off += cap;
        } else {
            s->batch_to_gpu_idx[i] = -1;
        }
    }

    s->num_gpu_handles = g_cnt;
    s->input_bytes_used = byte_off;
    s->total_span_slots = span_off;

    gpu_status_t *st = (gpu_status_t *)[s->status_buf contents];
    memset(st, 0, sizeof(*st));

    if (g_cnt == 0u) {
        s->cb = nil;
        return true;
    }

    gpu_params_t *params = (gpu_params_t *)[s->params_buf contents];
    memset(params, 0, sizeof(*params));
    params->num_handles = g_cnt;
    params->min_word_len = cfg->min_word_len;
    params->max_word_len = cfg->max_word_len;

    id<MTLCommandBuffer> cb = [mp->queue commandBuffer];
    if (!cb) return false;
    id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
    if (!enc) return false;

    uint32_t tg = choose_tg_size(mp->pso_extract, cfg->threadgroup_size);
    uint32_t ngroups = (g_cnt + tg - 1u) / tg;

    [enc setComputePipelineState:mp->pso_extract];
    [enc setBuffer:s->input_buf offset:0 atIndex:0];
    [enc setBuffer:s->handles_buf offset:0 atIndex:1];
    [enc setBuffer:s->spans_buf offset:0 atIndex:2];
    [enc setBuffer:s->counts_buf offset:0 atIndex:3];
    [enc setBuffer:s->status_buf offset:0 atIndex:4];
    [enc setBuffer:s->params_buf offset:0 atIndex:5];
    [enc dispatchThreadgroups:MTLSizeMake(ngroups, 1, 1) threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
    [enc endEncoding];

    [cb commit];
    s->cb = cb;
    return true;
}

typedef struct {
    metal_pipelines_t *mp;
    const lex_config_t *cfg;
    metal_slot_t slots[NUM_RING_SLOTS];

    /* Ring coordination */
    pthread_mutex_t mu;
    pthread_cond_t cond;
    uint32_t gpu_queue[NUM_RING_SLOTS];
    uint32_t gq_head;
    uint32_t gq_tail;
    uint32_t gq_count;
    bool prod_done;
    bool err;

    /* Consumer state */
    lex_extract_ctx_t extract_ctx;
    lex_hash_table_t ht;
    lex_reducer_t *reducer;
    lex_holdout_writer_t *holdout;

    /* Accumulated stats */
    lex_stats_t stats;
} metal_ctx_t;

static bool ht_add_with_spill(metal_ctx_t *mc, const char *key, uint16_t blen, uint16_t cplen, uint64_t delta) {
    lex_ht_status_t st = lex_ht_add(&mc->ht, key, blen, cplen, delta);
    if (st == LEX_HT_OOM_BUDGET) {
        if (mc->ht.count == 0) return false;
        if (!lex_reducer_spill_ht(mc->reducer, &mc->ht)) return false;
        lex_ht_reset(&mc->ht);
        st = lex_ht_add(&mc->ht, key, blen, cplen, delta);
    }
    return st == LEX_HT_OK;
}

static bool run_metal_reduce_phase2(metal_ctx_t *mc, metal_slot_t *s, uint32_t total_compacted) {
    metal_pipelines_t *mp = mc->mp;
    uint32_t tg_req = mc->cfg->threadgroup_size;
    uint32_t tg_sort = choose_tg_size(mp->pso_radix_hist, tg_req);
    if (!ensure_slot_reduce_buffers(mp, s, total_compacted, tg_sort)) {
        return false;
    }

    uint32_t g_cnt = s->num_gpu_handles;
    uint32_t tile_size = tg_sort * 4u;
    uint32_t num_radix_groups = (total_compacted + tile_size - 1u) / tile_size;
    if (num_radix_groups == 0u) num_radix_groups = 1u;

    gpu_params_t params_base;
    memset(&params_base, 0, sizeof(params_base));
    params_base.num_handles = g_cnt;
    params_base.min_word_len = mc->cfg->min_word_len;
    params_base.max_word_len = mc->cfg->max_word_len;
    params_base.num_tokens = total_compacted;
    params_base.num_groups = num_radix_groups;

    id<MTLCommandBuffer> cb = [mp->queue commandBuffer];
    if (!cb) return false;

    /* 1. Mask counts + prefix sum + compact & encode keys */
    {
        uint32_t tg = choose_tg_size(mp->pso_mask, tg_req);
        uint32_t ng = (g_cnt + tg - 1u) / tg;
        id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
        [enc setComputePipelineState:mp->pso_mask];
        [enc setBuffer:s->counts_buf offset:0 atIndex:0];
        [enc setBuffer:s->mask_buf offset:0 atIndex:1];
        [enc setBuffer:s->prefix_buf offset:0 atIndex:2]; /* temporary masked counts */
        [enc setBytes:&params_base length:sizeof(params_base) atIndex:3];
        [enc dispatchThreadgroups:MTLSizeMake(ng, 1, 1) threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
        [enc endEncoding];
    }

    encode_scan_u32(mp, cb, s->prefix_buf, s->prefix_buf,
                    s->scan_tmp1_buf, s->scan_tmp2_buf, g_cnt, tg_req);

    {
        uint32_t tg = choose_tg_size(mp->pso_compact, tg_req);
        uint32_t ng = (g_cnt + tg - 1u) / tg;
        id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
        [enc setComputePipelineState:mp->pso_compact];
        [enc setBuffer:s->input_buf offset:0 atIndex:0];
        [enc setBuffer:s->handles_buf offset:0 atIndex:1];
        [enc setBuffer:s->spans_buf offset:0 atIndex:2];
        [enc setBuffer:s->counts_buf offset:0 atIndex:3];
        [enc setBuffer:s->mask_buf offset:0 atIndex:4];
        [enc setBuffer:s->prefix_buf offset:0 atIndex:5];
        [enc setBuffer:s->keys_a_buf offset:0 atIndex:6];
        [enc setBytes:&params_base length:sizeof(params_base) atIndex:7];
        [enc dispatchThreadgroups:MTLSizeMake(ng, 1, 1) threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
        [enc endEncoding];
    }

    /* 2. 24-pass stable LSD radix sort (bytes 23 down to 0, ending in keys_a_buf) */
    double t_sort_0 = wall_seconds();
    id<MTLBuffer> cur_in = s->keys_a_buf;
    id<MTLBuffer> cur_out = s->keys_b_buf;
    uint32_t hist_elems = 256u * num_radix_groups;

    for (int pass = 23; pass >= 0; pass--) {
        gpu_params_t p = params_base;
        p.pass_byte = (uint32_t)pass;

        {
            uint32_t tg = choose_tg_size(mp->pso_radix_hist, tg_sort);
            id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
            [enc setComputePipelineState:mp->pso_radix_hist];
            [enc setBuffer:cur_in offset:0 atIndex:0];
            [enc setBuffer:s->hist_buf offset:0 atIndex:1];
            [enc setBytes:&p length:sizeof(p) atIndex:2];
            [enc dispatchThreadgroups:MTLSizeMake(num_radix_groups, 1, 1)
                 threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
            [enc endEncoding];
        }

        encode_scan_u32(mp, cb, s->hist_buf, s->hist_offsets_buf,
                        s->scan_tmp1_buf, s->scan_tmp2_buf, hist_elems, tg_req);

        {
            uint32_t tg = choose_tg_size(mp->pso_radix_scatter, tg_sort);
            id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
            [enc setComputePipelineState:mp->pso_radix_scatter];
            [enc setBuffer:cur_in offset:0 atIndex:0];
            [enc setBuffer:cur_out offset:0 atIndex:1];
            [enc setBuffer:s->hist_offsets_buf offset:0 atIndex:2];
            [enc setBytes:&p length:sizeof(p) atIndex:3];
            [enc dispatchThreadgroups:MTLSizeMake(num_radix_groups, 1, 1)
                 threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
            [enc endEncoding];
        }

        id<MTLBuffer> tmp = cur_in;
        cur_in = cur_out;
        cur_out = tmp;
    }

    /* 3. Segmented reduction on cur_in (== keys_a_buf) */
    {
        uint32_t tg = choose_tg_size(mp->pso_detect_bounds, tg_req);
        uint32_t ng = (total_compacted + tg - 1u) / tg;
        id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
        [enc setComputePipelineState:mp->pso_detect_bounds];
        [enc setBuffer:cur_in offset:0 atIndex:0];
        [enc setBuffer:s->is_head_buf offset:0 atIndex:1];
        [enc setBytes:&params_base length:sizeof(params_base) atIndex:2];
        [enc dispatchThreadgroups:MTLSizeMake(ng, 1, 1) threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
        [enc endEncoding];
    }

    encode_scan_u32(mp, cb, s->is_head_buf, s->head_ids_buf,
                    s->scan_tmp1_buf, s->scan_tmp2_buf, total_compacted, tg_req);

    {
        uint32_t tg = choose_tg_size(mp->pso_collect_starts, tg_req);
        uint32_t ng = (total_compacted + tg - 1u) / tg;
        id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
        [enc setComputePipelineState:mp->pso_collect_starts];
        [enc setBuffer:s->is_head_buf offset:0 atIndex:0];
        [enc setBuffer:s->head_ids_buf offset:0 atIndex:1];
        [enc setBuffer:s->run_starts_buf offset:0 atIndex:2];
        [enc setBuffer:s->status_buf offset:0 atIndex:3];
        [enc setBytes:&params_base length:sizeof(params_base) atIndex:4];
        [enc dispatchThreadgroups:MTLSizeMake(ng, 1, 1) threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
        [enc endEncoding];
    }

    {
        uint32_t tg = choose_tg_size(mp->pso_emit_reduced, tg_req);
        uint32_t ng = (total_compacted + tg - 1u) / tg;
        id<MTLComputeCommandEncoder> enc = [cb computeCommandEncoder];
        [enc setComputePipelineState:mp->pso_emit_reduced];
        [enc setBuffer:cur_in offset:0 atIndex:0];
        [enc setBuffer:s->run_starts_buf offset:0 atIndex:1];
        [enc setBuffer:s->reduced_buf offset:0 atIndex:2];
        [enc setBuffer:s->status_buf offset:0 atIndex:3];
        [enc setBytes:&params_base length:sizeof(params_base) atIndex:4];
        [enc dispatchThreadgroups:MTLSizeMake(ng, 1, 1) threadsPerThreadgroup:MTLSizeMake(tg, 1, 1)];
        [enc endEncoding];
    }

    [cb commit];
    [cb waitUntilCompleted];
    double t_sort_1 = wall_seconds();
    mc->stats.sort_time_sec += (t_sort_1 - t_sort_0);

    if ([cb status] != MTLCommandBufferStatusCompleted || [cb error] != nil) {
        fprintf(stderr, "error: Metal reduce command buffer failed: %s\n",
                [cb error] ? [[[cb error] localizedDescription] UTF8String] : "unknown");
        return false;
    }

    if ([cb GPUEndTime] > [cb GPUStartTime]) {
        mc->stats.gpu_time_sec += ([cb GPUEndTime] - [cb GPUStartTime]);
    }

    const gpu_status_t *st = (const gpu_status_t *)[s->status_buf contents];
    if (st->error_code != GPU_STATUS_OK) {
        fprintf(stderr, "error: Metal reduce kernel error code %u\n", st->error_code);
        return false;
    }

    uint32_t n_unique = st->unique_keys;
    const gpu_reduced_entry_t *entries = (const gpu_reduced_entry_t *)[s->reduced_buf contents];
    for (uint32_t i = 0; i < n_unique; i++) {
        uint16_t wlen = 0;
        while (wlen < 24u && entries[i].key.bytes[wlen] != 0u) wlen++;
        if (wlen == 0u) continue;
        if (!ht_add_with_spill(mc, (const char *)entries[i].key.bytes, wlen, wlen, entries[i].count)) {
            return false;
        }
    }
    return true;
}

static bool consume_slot(metal_ctx_t *mc, metal_slot_t *s) {
    if (s->cb != nil) {
        [s->cb waitUntilCompleted];
        if ([s->cb status] != MTLCommandBufferStatusCompleted || [s->cb error] != nil) {
            fprintf(stderr, "error: Metal extract command buffer failed: %s\n",
                    [s->cb error] ? [[[s->cb error] localizedDescription] UTF8String] : "unknown");
            return false;
        }
        if ([s->cb GPUEndTime] > [s->cb GPUStartTime]) {
            mc->stats.gpu_time_sec += ([s->cb GPUEndTime] - [s->cb GPUStartTime]);
        }
        s->cb = nil;

        const gpu_status_t *st = (const gpu_status_t *)[s->status_buf contents];
        if (st->error_code != GPU_STATUS_OK) {
            fprintf(stderr, "error: Metal extract kernel error %u on handle %u\n",
                    st->error_code, st->overflow_handle);
            return false;
        }
    }

    uint32_t n = s->raw_batch.num_handles;
    const uint32_t *token_counts = s->counts_buf ? (const uint32_t *)[s->counts_buf contents] : NULL;
    const token_span_t *spans = s->spans_buf ? (const token_span_t *)[s->spans_buf contents] : NULL;
    const handle_t *handles = s->handles_buf ? (const handle_t *)[s->handles_buf contents] : NULL;
    const uint8_t *in_bytes = s->input_buf ? (const uint8_t *)[s->input_buf contents] : NULL;
    uint32_t *mask = s->mask_buf ? (uint32_t *)[s->mask_buf contents] : NULL;

    size_t ho_count = 0;
    uint32_t total_compacted = 0;
    bool reduce_mode = (mc->cfg->metal_mode == LEX_METAL_REDUCE);

    for (uint32_t i = 0; i < n; i++) {
        const char *h = s->raw_batch.data + s->raw_batch.offsets[i];
        uint32_t hlen = s->raw_batch.lengths[i];
        mc->stats.total_handles++;

        int32_t g_idx = s->batch_to_gpu_idx[i];
        if (g_idx >= 0) {
            mc->stats.gpu_handles++;
            uint32_t cnt = token_counts[g_idx];
            mc->stats.gpu_tokens_emitted += cnt;
            if (cnt == 0u) {
                if (mask) mask[g_idx] = 0u;
                continue;
            }
            mc->stats.candidate_handles++;
            if (mc->cfg->holdout_mod > 0 &&
                (lex_crc32((const uint8_t *)h, hlen) % mc->cfg->holdout_mod) == 0u) {
                mc->stats.holdout_seen++;
                if (mask) mask[g_idx] = 0u;
                if (mc->holdout) {
                    if (ho_count == s->ho_cap) {
                        size_t ncap = s->ho_cap ? s->ho_cap * 2 : 512;
                        uint32_t *no = (uint32_t *)realloc(s->ho_offsets, ncap * sizeof(uint32_t));
                        uint32_t *nl = (uint32_t *)realloc(s->ho_lengths, ncap * sizeof(uint32_t));
                        if (!no || !nl) {
                            if (no) s->ho_offsets = no;
                            if (nl) s->ho_lengths = nl;
                            return false;
                        }
                        s->ho_offsets = no;
                        s->ho_lengths = nl;
                        s->ho_cap = ncap;
                    }
                    s->ho_offsets[ho_count] = (uint32_t)s->raw_batch.offsets[i];
                    s->ho_lengths[ho_count] = hlen;
                    ho_count++;
                }
                continue;
            }

            mc->stats.train_handles++;
            if (reduce_mode) {
                mask[g_idx] = 1u;
                total_compacted += cnt;
            } else {
                uint32_t out_off = handles[g_idx].output_offset;
                char wbuf[LEX_MAX_WORD_BYTES];
                for (uint32_t k = 0; k < cnt; k++) {
                    token_span_t sp = spans[out_off + k];
                    for (uint32_t b = 0; b < sp.length; b++) {
                        uint8_t c = in_bytes[sp.offset + b];
                        wbuf[b] = (char)((c >= 'A' && c <= 'Z') ? (c | 0x20u) : c);
                    }
                    if (!ht_add_with_spill(mc, wbuf, (uint16_t)sp.length, (uint16_t)sp.length, 1ULL)) {
                        return false;
                    }
                }
            }
        } else {
            /* CPU fallback path */
            mc->stats.cpu_fallback_handles++;
            if (!lex_extract_handle(&mc->extract_ctx, h, hlen,
                                    mc->cfg->min_word_len, mc->cfg->max_word_len)) {
                return false;
            }
            if (mc->extract_ctx.count == 0) continue;

            mc->stats.candidate_handles++;
            if (mc->cfg->holdout_mod > 0 &&
                (lex_crc32((const uint8_t *)h, hlen) % mc->cfg->holdout_mod) == 0u) {
                mc->stats.holdout_seen++;
                if (mc->holdout) {
                    if (ho_count == s->ho_cap) {
                        size_t ncap = s->ho_cap ? s->ho_cap * 2 : 512;
                        uint32_t *no = (uint32_t *)realloc(s->ho_offsets, ncap * sizeof(uint32_t));
                        uint32_t *nl = (uint32_t *)realloc(s->ho_lengths, ncap * sizeof(uint32_t));
                        if (!no || !nl) {
                            if (no) s->ho_offsets = no;
                            if (nl) s->ho_lengths = nl;
                            return false;
                        }
                        s->ho_offsets = no;
                        s->ho_lengths = nl;
                        s->ho_cap = ncap;
                    }
                    s->ho_offsets[ho_count] = (uint32_t)s->raw_batch.offsets[i];
                    s->ho_lengths[ho_count] = hlen;
                    ho_count++;
                }
                continue;
            }

            mc->stats.train_handles++;
            for (size_t wi = 0; wi < mc->extract_ctx.count; wi++) {
                const lex_word_t *w = &mc->extract_ctx.words[wi];
                if (!ht_add_with_spill(mc, w->bytes, w->byte_length, w->codepoint_length, 1ULL)) {
                    return false;
                }
            }
        }
    }

    if (mc->holdout) {
        if (!lex_holdout_submit_batch(mc->holdout, s->batch_id, s->raw_batch.data,
                                      s->ho_offsets, s->ho_lengths, ho_count, NULL)) {
            return false;
        }
    }

    if (reduce_mode && s->num_gpu_handles > 0u && total_compacted > 0u) {
        if (!run_metal_reduce_phase2(mc, s, total_compacted)) {
            return false;
        }
    }
    return true;
}

static void *consumer_thread_main(void *arg) {
    metal_ctx_t *mc = (metal_ctx_t *)arg;
    for (;;) {
        pthread_mutex_lock(&mc->mu);
        while (mc->gq_count == 0 && !mc->prod_done && !mc->err) {
            pthread_cond_wait(&mc->cond, &mc->mu);
        }
        if (mc->err || (mc->gq_count == 0 && mc->prod_done)) {
            pthread_mutex_unlock(&mc->mu);
            break;
        }
        uint32_t slot_idx = mc->gpu_queue[mc->gq_head];
        mc->gq_head = (mc->gq_head + 1u) % NUM_RING_SLOTS;
        mc->gq_count--;
        metal_slot_t *s = &mc->slots[slot_idx];
        s->state = SLOT_CPU_READING;
        pthread_mutex_unlock(&mc->mu);

        bool ok = consume_slot(mc, s);

        pthread_mutex_lock(&mc->mu);
        if (!ok) mc->err = true;
        s->state = SLOT_FREE;
        pthread_cond_broadcast(&mc->cond);
        pthread_mutex_unlock(&mc->mu);

        if (!ok) break;
    }
    return NULL;
}

bool lex_metal_is_available(void) {
    @autoreleasepool {
        id<MTLDevice> dev = MTLCreateSystemDefaultDevice();
        return dev != nil;
    }
}

bool lex_run_metal(const lex_config_t *cfg, lex_stats_t *stats) {
    @autoreleasepool {
        memset(stats, 0, sizeof(*stats));
        double t_start = wall_seconds();
        double cpu_start = get_process_cpu_seconds();
        lex_crc32_init();

        metal_pipelines_t mp;
        if (!init_pipelines(&mp, cfg)) {
            return false;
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

        metal_ctx_t mc = {0};
        mc.mp = &mp;
        mc.cfg = cfg;
        mc.reducer = &reducer;
        mc.holdout = holdout;
        pthread_mutex_init(&mc.mu, NULL);
        pthread_cond_init(&mc.cond, NULL);

        bool ok = lex_extract_ctx_init(&mc.extract_ctx);
        uint64_t ht_budget = cfg->memory_budget_bytes ? (cfg->memory_budget_bytes / 2ULL) : 0ULL;
        if (cfg->memory_budget_bytes > 0 && ht_budget < 4096ULL) ht_budget = 4096ULL;
        if (ok && !lex_ht_init(&mc.ht, 65536u, 1024u * 1024u, ht_budget, cfg->force_hash_collision)) {
            ok = false;
        }

        uint32_t batch_handles = cfg->batch_handles ? cfg->batch_handles : 131072u;
        for (uint32_t i = 0; ok && i < NUM_RING_SLOTS; i++) {
            if (!lex_batch_init(&mc.slots[i].raw_batch, batch_handles, 4u * 1024u * 1024u)) {
                ok = false;
            }
        }

        double t_ext_start = wall_seconds();
        pthread_t consumer;
        bool consumer_started = false;
        if (ok) {
            if (pthread_create(&consumer, NULL, consumer_thread_main, &mc) != 0) {
                ok = false;
            } else {
                consumer_started = true;
            }
        }

        uint64_t batch_id = 0;
        while (ok) {
            /* Acquire a FREE slot */
            pthread_mutex_lock(&mc.mu);
            int free_idx = -1;
            for (;;) {
                if (mc.err) {
                    ok = false;
                    break;
                }
                for (uint32_t i = 0; i < NUM_RING_SLOTS; i++) {
                    if (mc.slots[i].state == SLOT_FREE) {
                        free_idx = (int)i;
                        break;
                    }
                }
                if (free_idx >= 0) {
                    mc.slots[free_idx].state = SLOT_CPU_WRITING;
                    break;
                }
                pthread_cond_wait(&mc.cond, &mc.mu);
            }
            pthread_mutex_unlock(&mc.mu);
            if (!ok || free_idx < 0) break;

            metal_slot_t *s = &mc.slots[free_idx];
            int rc = lex_reader_next_batch(reader, &s->raw_batch, batch_handles, DEFAULT_GPU_BATCH_BYTES);
            if (rc <= 0) {
                if (rc < 0) ok = false;
                pthread_mutex_lock(&mc.mu);
                s->state = SLOT_FREE;
                if (!ok) mc.err = true;
                pthread_cond_broadcast(&mc.cond);
                pthread_mutex_unlock(&mc.mu);
                break;
            }

            s->batch_id = batch_id++;
            if (!prepare_slot_and_submit_k01(&mp, s, cfg)) {
                ok = false;
                pthread_mutex_lock(&mc.mu);
                s->state = SLOT_FREE;
                mc.err = true;
                pthread_cond_broadcast(&mc.cond);
                pthread_mutex_unlock(&mc.mu);
                break;
            }

            pthread_mutex_lock(&mc.mu);
            s->state = SLOT_GPU_RUNNING;
            mc.gpu_queue[mc.gq_tail] = (uint32_t)free_idx;
            mc.gq_tail = (mc.gq_tail + 1u) % NUM_RING_SLOTS;
            mc.gq_count++;
            pthread_cond_broadcast(&mc.cond);
            pthread_mutex_unlock(&mc.mu);
        }

        pthread_mutex_lock(&mc.mu);
        mc.prod_done = true;
        if (!ok) mc.err = true;
        pthread_cond_broadcast(&mc.cond);
        pthread_mutex_unlock(&mc.mu);

        if (consumer_started) {
            pthread_join(consumer, NULL);
        }
        if (mc.err) ok = false;

        lex_reader_close(reader);
        if (holdout) {
            if (!lex_holdout_close(holdout)) ok = false;
        }

        uint64_t total_metal_buf = 0;
        for (uint32_t i = 0; i < NUM_RING_SLOTS; i++) {
            total_metal_buf += mc.slots[i].allocated_bytes;
        }

        if (ok && mc.ht.count > 0) {
            if (!lex_reducer_add_ht(&reducer, &mc.ht)) {
                ok = false;
            }
        }

        double t_red_start = wall_seconds();
        mc.stats.extract_time_sec = t_red_start - t_ext_start;

        if (ok && !lex_reducer_finalize(&reducer, &mc.stats)) {
            ok = false;
        }

        double t_end = wall_seconds();
        double cpu_end = get_process_cpu_seconds();
        mc.stats.reduce_time_sec = t_end - t_red_start;
        mc.stats.wall_time_sec = t_end - t_start;
        if (cpu_end >= cpu_start) mc.stats.cpu_time_sec = cpu_end - cpu_start;
        mc.stats.metal_buffer_bytes = total_metal_buf;
        mc.stats.peak_rss_bytes = get_peak_rss_bytes();
        mc.stats.holdout_saved = (cfg->holdout_path && cfg->holdout_path[0] != '\0')
                                     ? (mc.stats.holdout_seen < cfg->holdout_max ? mc.stats.holdout_seen : cfg->holdout_max)
                                     : 0;
        *stats = mc.stats;

        for (uint32_t i = 0; i < NUM_RING_SLOTS; i++) {
            lex_batch_free(&mc.slots[i].raw_batch);
            free(mc.slots[i].gpu_to_batch_idx);
            free(mc.slots[i].batch_to_gpu_idx);
            free(mc.slots[i].ho_offsets);
            free(mc.slots[i].ho_lengths);
        }
        lex_extract_ctx_free(&mc.extract_ctx);
        lex_ht_free(&mc.ht);
        pthread_mutex_destroy(&mc.mu);
        pthread_cond_destroy(&mc.cond);
        lex_reducer_free(&reducer);
        return ok;
    }
}
