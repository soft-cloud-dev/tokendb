#include "metal_types.h"

kernel void radix_histogram(
    device const gpu_key_t *keys_in   [[buffer(0)]],
    device uint *group_hist           [[buffer(1)]],
    constant gpu_params_t &params     [[buffer(2)]],
    uint lid                          [[thread_position_in_threadgroup]],
    uint group_id                     [[threadgroup_position_in_grid]],
    uint tg_size                      [[threads_per_threadgroup]])
{
    threadgroup atomic_uint local_hist[256];
    for (uint b = lid; b < 256u; b += tg_size) {
        atomic_store_explicit(&local_hist[b], 0u, memory_order_relaxed);
    }
    threadgroup_barrier(mem_flags::mem_threadgroup);

    uint tile_size = tg_size * 4u;
    uint slice_start = group_id * tile_size;
    uint slice_end = min(slice_start + tile_size, params.num_tokens);
    uint byte_idx = params.pass_byte;

    for (uint idx = slice_start + lid; idx < slice_end; idx += tg_size) {
        uint bucket = (uint)keys_in[idx].bytes[byte_idx];
        atomic_fetch_add_explicit(&local_hist[bucket], 1u, memory_order_relaxed);
    }
    threadgroup_barrier(mem_flags::mem_threadgroup);

    uint num_groups = params.num_groups;
    for (uint b = lid; b < 256u; b += tg_size) {
        group_hist[b * num_groups + group_id] =
            atomic_load_explicit(&local_hist[b], memory_order_relaxed);
    }
}

kernel void radix_scatter(
    device const gpu_key_t *keys_in   [[buffer(0)]],
    device gpu_key_t *keys_out        [[buffer(1)]],
    device const uint *group_offsets  [[buffer(2)]],
    constant gpu_params_t &params     [[buffer(3)]],
    uint lid                          [[thread_position_in_threadgroup]],
    uint group_id                     [[threadgroup_position_in_grid]],
    uint tg_size                      [[threads_per_threadgroup]])
{
    threadgroup uint local_base[256];
    threadgroup uint s_vals[256];

    uint num_groups = params.num_groups;
    for (uint b = lid; b < 256u; b += tg_size) {
        local_base[b] = group_offsets[b * num_groups + group_id];
    }
    threadgroup_barrier(mem_flags::mem_threadgroup);

    uint tile_size = tg_size * 4u;
    uint slice_start = group_id * tile_size;
    uint slice_end = min(slice_start + tile_size, params.num_tokens);
    uint byte_idx = params.pass_byte;

    for (uint chunk_start = slice_start; chunk_start < slice_end; chunk_start += tg_size) {
        uint chunk_n = min(tg_size, slice_end - chunk_start);
        uint idx = chunk_start + lid;
        bool valid = (lid < chunk_n);
        gpu_key_t k;
        uint my_val = 256u;
        if (valid) {
            k = keys_in[idx];
            my_val = (uint)k.bytes[byte_idx];
        }
        s_vals[lid] = my_val;
        threadgroup_barrier(mem_flags::mem_threadgroup);

        if (valid) {
            uint rank = 0u;
            for (uint j = 0u; j < lid; j++) {
                if (s_vals[j] == my_val) {
                    rank++;
                }
            }
            keys_out[local_base[my_val] + rank] = k;
        }
        threadgroup_barrier(mem_flags::mem_threadgroup);

        for (uint b = lid; b < 256u; b += tg_size) {
            uint cnt = 0u;
            for (uint j = 0u; j < chunk_n; j++) {
                if (s_vals[j] == b) {
                    cnt++;
                }
            }
            local_base[b] += cnt;
        }
        threadgroup_barrier(mem_flags::mem_threadgroup);
    }
}
