#include "metal_types.h"

static inline uchar compact_ascii_lower(uchar c) {
    return (c >= 'A' && c <= 'Z') ? (uchar)(c | 0x20u) : c;
}

kernel void k02_k03_compact_and_encode(
    device const uchar *input_bytes   [[buffer(0)]],
    device const handle_t *handles    [[buffer(1)]],
    device const token_span_t *spans  [[buffer(2)]],
    device const uint *token_counts   [[buffer(3)]],
    device const uint *training_mask  [[buffer(4)]],
    device const uint *prefix_offsets [[buffer(5)]],
    device gpu_key_t *keys_out        [[buffer(6)]],
    constant gpu_params_t &params     [[buffer(7)]],
    uint tid                          [[thread_position_in_grid]])
{
    if (tid >= params.num_handles) return;
    if (training_mask[tid] == 0u) return;

    uint cnt = token_counts[tid];
    if (cnt == 0u) return;

    uint dst_base = prefix_offsets[tid];
    uint src_base = handles[tid].output_offset;

    for (uint i = 0u; i < cnt; i++) {
        token_span_t sp = spans[src_base + i];
        gpu_key_t k;
        uint len = (sp.length <= 24u) ? sp.length : 24u;
        for (uint b = 0u; b < 24u; b++) {
            if (b < len) {
                k.bytes[b] = compact_ascii_lower(input_bytes[sp.offset + b]);
            } else {
                k.bytes[b] = 0u;
            }
        }
        keys_out[dst_base + i] = k;
    }
}
