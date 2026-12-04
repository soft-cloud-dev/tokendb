#include "metal_types.h"

static inline bool gpu_keys_equal(gpu_key_t a, gpu_key_t b) {
    for (uint i = 0u; i < 24u; i++) {
        if (a.bytes[i] != b.bytes[i]) return false;
    }
    return true;
}

kernel void k05_detect_boundaries(
    device const gpu_key_t *keys_sorted [[buffer(0)]],
    device uint *is_head                [[buffer(1)]],
    constant gpu_params_t &params       [[buffer(2)]],
    uint tid                            [[thread_position_in_grid]])
{
    if (tid >= params.num_tokens) return;
    if (tid == 0u) {
        is_head[0] = 1u;
    } else {
        is_head[tid] = gpu_keys_equal(keys_sorted[tid - 1u], keys_sorted[tid]) ? 0u : 1u;
    }
}

kernel void k05_collect_run_starts(
    device const uint *is_head          [[buffer(0)]],
    device const uint *head_ids         [[buffer(1)]],
    device uint *run_starts             [[buffer(2)]],
    device gpu_status_t *status         [[buffer(3)]],
    constant gpu_params_t &params       [[buffer(4)]],
    uint tid                            [[thread_position_in_grid]])
{
    if (tid >= params.num_tokens) return;
    if (is_head[tid] != 0u) {
        run_starts[head_ids[tid]] = tid;
    }
    if (tid == params.num_tokens - 1u) {
        status->unique_keys = head_ids[tid] + is_head[tid];
    }
}

kernel void k05_emit_reduced_runs(
    device const gpu_key_t *keys_sorted   [[buffer(0)]],
    device const uint *run_starts         [[buffer(1)]],
    device gpu_reduced_entry_t *out_runs  [[buffer(2)]],
    device const gpu_status_t *status     [[buffer(3)]],
    constant gpu_params_t &params         [[buffer(4)]],
    uint tid                              [[thread_position_in_grid]])
{
    uint n_unique = status->unique_keys;
    if (tid >= n_unique) return;
    uint start = run_starts[tid];
    uint end = (tid + 1u < n_unique) ? run_starts[tid + 1u] : params.num_tokens;
    gpu_reduced_entry_t e;
    e.key = keys_sorted[start];
    e.count = end - start;
    out_runs[tid] = e;
}
