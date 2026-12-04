#include "metal_types.h"

kernel void mask_token_counts(
    device const uint *token_counts   [[buffer(0)]],
    device const uint *training_mask  [[buffer(1)]],
    device uint *masked_counts        [[buffer(2)]],
    constant gpu_params_t &params     [[buffer(3)]],
    uint tid                          [[thread_position_in_grid]])
{
    if (tid >= params.num_handles) return;
    masked_counts[tid] = (training_mask[tid] != 0u) ? token_counts[tid] : 0u;
}

kernel void scan_blocks_u32(
    device const uint *in_arr         [[buffer(0)]],
    device uint *out_arr              [[buffer(1)]],
    device uint *block_sums           [[buffer(2)]],
    constant uint &count              [[buffer(3)]],
    uint gid                          [[thread_position_in_grid]],
    uint lid                          [[thread_position_in_threadgroup]],
    uint group_id                     [[threadgroup_position_in_grid]],
    uint tg_size                      [[threads_per_threadgroup]])
{
    threadgroup uint sdata[256];
    uint val = (gid < count) ? in_arr[gid] : 0u;
    sdata[lid] = val;
    threadgroup_barrier(mem_flags::mem_threadgroup);

    for (uint offset = 1u; offset < tg_size; offset <<= 1u) {
        uint t = (lid >= offset) ? sdata[lid - offset] : 0u;
        threadgroup_barrier(mem_flags::mem_threadgroup);
        sdata[lid] += t;
        threadgroup_barrier(mem_flags::mem_threadgroup);
    }

    uint excl = sdata[lid] - val;
    if (gid < count) {
        out_arr[gid] = excl;
    }
    if (lid == tg_size - 1u) {
        block_sums[group_id] = sdata[lid];
    }
}

kernel void add_block_offsets_u32(
    device uint *arr                  [[buffer(0)]],
    device const uint *block_offsets  [[buffer(1)]],
    constant uint &count              [[buffer(2)]],
    uint gid                          [[thread_position_in_grid]],
    uint group_id                     [[threadgroup_position_in_grid]])
{
    if (gid >= count) return;
    arr[gid] += block_offsets[group_id];
}

kernel void write_total_compacted(
    device const uint *prefix_offsets [[buffer(0)]],
    device const uint *masked_counts  [[buffer(1)]],
    device gpu_status_t *status       [[buffer(2)]],
    constant gpu_params_t &params     [[buffer(3)]],
    uint tid                          [[thread_position_in_grid]])
{
    if (tid != 0u) return;
    if (params.num_handles == 0u) {
        status->total_compacted = 0u;
    } else {
        uint last = params.num_handles - 1u;
        status->total_compacted = prefix_offsets[last] + masked_counts[last];
    }
}
